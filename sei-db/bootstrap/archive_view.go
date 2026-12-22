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
// Failed reads panic with an error wrapping the cause, including abevm.ErrPruned for unavailable state.
type archiveView struct {
	ctx      context.Context
	reader   *StateReader
	height   int64
	accounts viewCache[common.Address, gigatypes.Account]
	slots    viewCache[archive.Slot, common.Hash]
	codes    viewCache[common.Hash, []byte]
}

var _ gigatypes.EVMStateView = (*archiveView)(nil)

func (v *archiveView) GetBlockHeight() int64 { return v.height }

func (v *archiveView) Close() {}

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
		return readArchived(v, func(after, through uint64) (gigatypes.Account, error) {
			return v.reader.archive.AccountAt(v.ctx, addr, after, through)
		}, func(local gigatypes.EVMStateView) gigatypes.Account {
			account, ok := local.ReadAccount(addr)
			if !ok {
				return gigatypes.Account{CodeHash: gigatypes.EmptyCodeHash}
			}
			return account
		})
	})
}

func (v *archiveView) storage(addr common.Address, key common.Hash) (common.Hash, error) {
	return v.slots.get(archive.Slot{Address: addr, Key: key}, func() (common.Hash, error) {
		return readArchived(v, func(after, through uint64) (common.Hash, error) {
			return v.reader.archive.StorageAt(v.ctx, addr, key, after, through)
		}, func(local gigatypes.EVMStateView) common.Hash { return local.GetStorage(addr, key) })
	})
}

// readArchived resolves the first change after the requested height, falling back to local state.
func readArchived[T any](v *archiveView, lookup func(after, through uint64) (T, error), read func(gigatypes.EVMStateView) T) (T, error) {
	block := tmutils.Clamp[uint64](v.height)
	head := v.reader.archive.LatestBlock()
	value, err := lookup(block, head)
	if !errors.Is(err, archive.ErrUnchanged) {
		return value, v.archiveError(err)
	}

	value, height := readLive(v, read)
	if height < block {
		return value, heldNeither(v.height, abevm.ErrPruned)
	}
	if height > head {
		// Check only the gap, after releasing the live view. A concurrent batch
		// commit can move some or all of these blocks into ClickHouse.
		prior, err := lookup(head, height)
		if !errors.Is(err, archive.ErrUnchanged) {
			return prior, v.archiveError(err)
		}
	}
	return value, nil
}

// readLive copies a value and its height from the same live snapshot.
func readLive[T any](v *archiveView, read func(gigatypes.EVMStateView) T) (T, uint64) {
	local := v.reader.stateDB.OpenView()
	defer local.Close()
	return read(local), tmutils.Clamp[uint64](local.GetBlockHeight())
}

func (v *archiveView) code(addr common.Address) ([]byte, error) {
	account, err := v.account(addr)
	if err != nil || account.CodeHash == gigatypes.EmptyCodeHash {
		return nil, err
	}
	return v.codes.get(account.CodeHash, func() ([]byte, error) {
		// Bytecode may predate archival. Its hash verifies a local copy even
		// when the account has since changed balance or nonce.
		code, height := readLive(v, func(local gigatypes.EVMStateView) []byte {
			code := local.GetCode(addr)
			if len(code) == 0 || crypto.Keccak256Hash(code) != account.CodeHash {
				return nil
			}
			return slices.Clone(code)
		})
		if code != nil {
			return code, nil
		}
		code, err := v.reader.archive.Code(v.ctx, account.CodeHash, height)
		if errors.Is(err, archive.ErrNotFound) {
			return nil, heldNeither(v.height, abevm.ErrPruned)
		}
		if err != nil {
			return nil, fmt.Errorf("read the code of %s after block %d from the archive: %w", addr, v.height, err)
		}
		return code, nil
	})
}

// archiveError returns the error for a read of the view's state that the archive failed with err.
func (v *archiveView) archiveError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, archive.ErrNotFound) {
		return heldNeither(v.height, abevm.ErrPruned)
	}
	return fmt.Errorf("read the EVM state after block %d from the archive: %w", v.height, err)
}

// exists reports whether account is one the EVM state holds: one with a balance, a nonce or code.
func exists(account gigatypes.Account) bool {
	return account.Balance != (common.Hash{}) || account.Nonce != 0 || account.CodeHash != gigatypes.EmptyCodeHash
}
