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
	"github.com/sei-protocol/sei-chain/sei-db/state_db/giga"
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
		return readArchived(v, func() (gigatypes.Account, uint64, error) {
			return v.reader.archive.AccountAt(v.ctx, addr, tmutils.Clamp[uint64](v.height))
		}, func(local giga.ArchiveSnapshot) gigatypes.Account {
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
		return readArchived(v, func() (common.Hash, uint64, error) {
			return v.reader.archive.StorageAt(v.ctx, addr, key, tmutils.Clamp[uint64](v.height))
		}, func(local giga.ArchiveSnapshot) common.Hash { return local.GetStorage(addr, key) })
	})
}

// readArchived resolves an undo miss from a local snapshot covered by the search.
func readArchived[T any](v *archiveView, lookup func() (T, uint64, error), read func(giga.ArchiveSnapshot) T) (T, error) {
	value, checked, err := lookup()
	if errors.Is(err, archive.ErrUnchanged) {
		local, openErr := v.fallbackView(checked)
		if openErr != nil {
			return value, openErr
		}
		height := tmutils.Clamp[uint64](local.GetBlockHeight())
		value = func() T {
			defer local.Close()
			return read(local)
		}()
		if height <= checked {
			return value, nil
		}
		// The exporter advanced between the search and the snapshot. Its head
		// is monotonic, so one more search covers the copied value.
		var next T
		next, checked, err = lookup()
		if errors.Is(err, archive.ErrUnchanged) {
			if checked < height {
				return next, heldNeither(v.height, abevm.ErrPruned)
			}
			return value, nil
		}
		value = next
	}
	if err != nil {
		return value, v.archiveError(err)
	}
	return value, nil
}

// fallbackView opens a snapshot at or after the requested height and no later than the committed tip.
func (v *archiveView) fallbackView(checked uint64) (giga.ArchiveSnapshot, error) {
	db := v.reader.stateDB
	if local := db.OpenArchiveTip(v.height); local != nil {
		return local, nil
	}
	height := tmutils.Clamp[int64](checked)
	// Pebble may still be applying the last archived blocks.
	if history := db.HistoricalStateDB(); history != nil {
		if latest := history.GetLatestVersion(); latest >= v.height && latest < height {
			height = latest
		}
	}
	local, err := v.reader.localViewAt(height)
	if err == nil {
		return local, nil
	}
	// The asynchronous state commit can trail an archive commit.
	live := db.OpenView()
	if live.GetBlockHeight() >= v.height && live.GetBlockHeight() <= height {
		return live, nil
	}
	live.Close()
	return nil, heldNeither(v.height, err)
}

func (v *archiveView) code(addr common.Address) ([]byte, error) {
	account, err := v.account(addr)
	if err != nil || account.CodeHash == gigatypes.EmptyCodeHash {
		return nil, err
	}
	return v.codes.get(account.CodeHash, func() ([]byte, error) {
		// Bytecode may predate archival. Its hash verifies a local copy even
		// when the account has since changed balance or nonce.
		if code := v.localCode(addr, account.CodeHash); code != nil {
			return code, nil
		}
		code, err := v.reader.archive.Code(v.ctx, account.CodeHash)
		if errors.Is(err, archive.ErrNotFound) {
			return nil, heldNeither(v.height, abevm.ErrPruned)
		}
		if err != nil {
			return nil, fmt.Errorf("read the code of %s after block %d from the archive: %w", addr, v.height, err)
		}
		return code, nil
	})
}

func (v *archiveView) localCode(addr common.Address, hash common.Hash) []byte {
	local, err := v.fallbackView(v.reader.archive.LatestBlock())
	if err != nil {
		local = v.reader.stateDB.OpenView()
	}
	defer local.Close()
	code := local.GetCode(addr)
	if len(code) == 0 || crypto.Keccak256Hash(code) != hash {
		return nil
	}
	return slices.Clone(code)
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
