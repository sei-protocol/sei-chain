package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/sei-protocol/sei-chain/sei-db/archive"
	gigatypes "github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	tmutils "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// EVMView is a read-only view of the EVM state after a block. A read the view cannot answer panics with an error
// that wraps the cause, such as abevm.ErrPruned for a state neither this node nor the archive holds.
type EVMView interface {
	gigatypes.EVMStateView
	// GetBlockHeight returns the height of the block the view holds the state after.
	GetBlockHeight() int64
	// Close releases the view. It must not be read afterward.
	Close()
}

// failedRead is the panic value of a read of an archiveView that failed with err.
type failedRead struct{ err error }

func (f failedRead) Error() string { return f.err.Error() }

func (f failedRead) Unwrap() error { return f.err }

// mustRead returns value, or panics with err as a failedRead when it is set.
func mustRead[T any](value T, err error) T {
	if err != nil {
		panic(failedRead{err: err})
	}
	return value
}

// viewCache serves an immutable preload and coalesces concurrent misses for the same key.
type viewCache[K comparable, V any] struct {
	preloaded map[K]V
	mu        sync.Mutex
	reads     map[K]func() (V, error)
}

func (c *viewCache[K, V]) get(key K, load func() (V, error)) (V, error) {
	if value, ok := c.preloaded[key]; ok {
		return value, nil
	}
	c.mu.Lock()
	read := c.reads[key]
	if read == nil {
		if c.reads == nil {
			c.reads = make(map[K]func() (V, error))
		}
		read = sync.OnceValues(load)
		c.reads[key] = read
	}
	c.mu.Unlock()
	return read()
}

// archiveView is a concurrent, read-only view of archived EVM state after height.
type archiveView struct {
	ctx      context.Context
	reader   *StateReader
	height   int64
	accounts viewCache[common.Address, gigatypes.Account]
	slots    viewCache[archive.Slot, common.Hash]
	codes    viewCache[common.Hash, []byte]

	mu sync.Mutex
	// unchanged holds the local snapshot at the archive tip for keys the archive never changed.
	unchanged gigatypes.StateView
}

var _ EVMView = (*archiveView)(nil)

func (v *archiveView) GetBlockHeight() int64 { return v.height }

func (v *archiveView) Close() {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.unchanged != nil {
		v.unchanged.Close()
		v.unchanged = nil
	}
}

func (v *archiveView) AccountExists(addr common.Address) bool {
	return exists(mustRead(v.account(addr)))
}

func (v *archiveView) GetStorage(addr common.Address, key common.Hash) common.Hash {
	return mustRead(v.storage(addr, key))
}

func (v *archiveView) GetBalance(addr common.Address) common.Hash {
	return mustRead(v.account(addr)).Balance
}

func (v *archiveView) GetNonce(addr common.Address) uint64 {
	return mustRead(v.account(addr)).Nonce
}

func (v *archiveView) GetCodeSize(addr common.Address) int {
	return len(mustRead(v.code(addr)))
}

func (v *archiveView) GetCodeHash(addr common.Address) common.Hash {
	account := mustRead(v.account(addr))
	if !exists(account) {
		return common.Hash{}
	}
	return account.CodeHash
}

func (v *archiveView) GetCode(addr common.Address) []byte {
	return mustRead(v.code(addr))
}

func (v *archiveView) ReadAccount(addr common.Address) (gigatypes.Account, bool) {
	account := mustRead(v.account(addr))
	if !exists(account) {
		return gigatypes.Account{}, false
	}
	return account, true
}

func (v *archiveView) account(addr common.Address) (gigatypes.Account, error) {
	return v.accounts.get(addr, func() (gigatypes.Account, error) {
		account, newest, err := v.reader.archive.AccountAt(v.ctx, addr, tmutils.Clamp[uint64](v.height))
		switch {
		case err == nil:
			return account, nil
		case !errors.Is(err, archive.ErrUnchanged):
			return gigatypes.Account{}, v.archiveError(err)
		}
		v.mu.Lock()
		defer v.mu.Unlock()
		local, err := v.unchangedView(newest)
		if err != nil {
			return gigatypes.Account{}, err
		}
		account, ok := local.ReadAccount(addr)
		if !ok {
			return gigatypes.Account{CodeHash: gigatypes.EmptyCodeHash}, nil
		}
		return account, nil
	})
}

func (v *archiveView) storage(addr common.Address, key common.Hash) (common.Hash, error) {
	return v.slots.get(archive.Slot{Address: addr, Key: key}, func() (common.Hash, error) {
		value, newest, err := v.reader.archive.StorageAt(v.ctx, addr, key, tmutils.Clamp[uint64](v.height))
		switch {
		case err == nil:
			return value, nil
		case !errors.Is(err, archive.ErrUnchanged):
			return common.Hash{}, v.archiveError(err)
		}
		v.mu.Lock()
		defer v.mu.Unlock()
		local, err := v.unchangedView(newest)
		if err != nil {
			return common.Hash{}, err
		}
		return local.GetStorage(addr, key), nil
	})
}

func (v *archiveView) code(addr common.Address) ([]byte, error) {
	account, err := v.account(addr)
	if err != nil || account.CodeHash == gigatypes.EmptyCodeHash {
		return nil, err
	}
	return v.codes.get(account.CodeHash, func() ([]byte, error) {
		code, err := v.reader.archive.Code(v.ctx, account.CodeHash)
		if errors.Is(err, archive.ErrNotFound) {
			return v.localCode(addr, account.CodeHash)
		}
		if err != nil {
			return nil, fmt.Errorf("read the code of %s after block %d from the archive: %w", addr, v.height, err)
		}
		return code, nil
	})
}

// localCode returns bytecode deployed before archival began, verified against the historical hash.
func (v *archiveView) localCode(addr common.Address, hash common.Hash) ([]byte, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	local := v.unchanged
	if local == nil {
		local = v.reader.stateDB.OpenView()
		defer local.Close()
	}
	code := local.GetCode(addr)
	if len(code) == 0 || crypto.Keccak256Hash(code) != hash {
		return nil, heldNeither(v.height, abevm.ErrPruned)
	}
	return slices.Clone(code), nil
}

// unchangedView returns the local snapshot at the archive tip. v.mu must be held.
func (v *archiveView) unchangedView(newest uint64) (gigatypes.StateView, error) {
	height := tmutils.Clamp[int64](newest)
	if v.unchanged != nil && v.unchanged.GetBlockHeight() == height {
		return v.unchanged, nil
	}
	local, err := v.reader.localViewAt(height)
	if err != nil {
		return nil, heldNeither(v.height, err)
	}
	if v.unchanged != nil {
		v.unchanged.Close()
	}
	v.unchanged = local
	return local, nil
}

// archiveError returns the error for a read of the view's state that the archive failed with err.
func (v *archiveView) archiveError(err error) error {
	if errors.Is(err, archive.ErrNotFound) {
		return heldNeither(v.height, abevm.ErrPruned)
	}
	return fmt.Errorf("read the EVM state after block %d from the archive: %w", v.height, err)
}

// exists reports whether account is one the EVM state holds: one with a balance, a nonce or code.
func exists(account gigatypes.Account) bool {
	return account.Balance != (common.Hash{}) || account.Nonce != 0 || account.CodeHash != gigatypes.EmptyCodeHash
}
