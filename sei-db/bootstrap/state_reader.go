package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"

	"github.com/sei-protocol/sei-chain/sei-db/archive"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/giga"
	gigatypes "github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	tmutils "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// StateReader serves the EVM state after a committed block: from a view held of it, this node's state DB, and from
// the archive the blocks this node no longer holds.
type StateReader struct {
	stateDB *giga.StateDB
	// archive is nil when no archive is configured.
	archive archive.ArchivalReader
	// held opens a view held of the state after a height, reporting false when none is; nil holds none.
	held func(height int64) (gigatypes.StateView, bool)
}

// NewStateReader returns a reader of the EVM state from stateDB, that reads from archiveReader the blocks stateDB no
// longer holds. archiveReader is nil when no archive is configured.
func NewStateReader(stateDB *giga.StateDB, archiveReader archive.ArchivalReader) *StateReader {
	return &StateReader{stateDB: stateDB, archive: archiveReader}
}

// WithHeld returns a reader like r that reads the state after a height from the view held opens of it, when held
// holds one.
func (r *StateReader) WithHeld(held func(height int64) (gigatypes.StateView, bool)) *StateReader {
	return &StateReader{stateDB: r.stateDB, archive: r.archive, held: held}
}

// ViewAt opens this node's view of the EVM state after height. It fails with abevm.ErrPruned when this node no
// longer holds height.
func (r *StateReader) ViewAt(height int64) (gigatypes.StateView, error) {
	if r.held != nil {
		if view, ok := r.held(height); ok {
			return view, nil
		}
	}
	// The newest block is read from the live state DB, since the historical state DB applies blocks behind it.
	view := r.stateDB.OpenView()
	if view.GetBlockHeight() == height {
		return view, nil
	}
	view.Close()
	view, ok := r.stateDB.OpenViewAt(height)
	if !ok {
		return nil, fmt.Errorf("the EVM state after block %d is not held by this node: %w", height, abevm.ErrPruned)
	}
	return view, nil
}

// NonceAt returns address's nonce in the EVM state after height.
func (r *StateReader) NonceAt(ctx context.Context, address common.Address, height int64) (uint64, error) {
	local := func(view gigatypes.StateView) uint64 { return view.GetNonce(address) }
	nonce, err := readLocalAt(r, height, local)
	if !r.archiveServes(err) {
		return nonce, err
	}
	account, newest, err := r.archive.AccountAt(ctx, address, tmutils.Clamp[uint64](height))
	return resolveArchived(r, height, local, account.Nonce, newest, err)
}

// BalanceAt returns address's balance in the EVM state after height.
func (r *StateReader) BalanceAt(ctx context.Context, address common.Address, height int64) (uint256.Int, error) {
	local := func(view gigatypes.StateView) uint256.Int { return balanceOf(view.GetBalance(address)) }
	balance, err := readLocalAt(r, height, local)
	if !r.archiveServes(err) {
		return balance, err
	}
	account, newest, err := r.archive.AccountAt(ctx, address, tmutils.Clamp[uint64](height))
	return resolveArchived(r, height, local, balanceOf(account.Balance), newest, err)
}

// CodeAt returns the contract code at address in the EVM state after height, or nil when the account held none.
func (r *StateReader) CodeAt(ctx context.Context, address common.Address, height int64) ([]byte, error) {
	local := func(view gigatypes.StateView) []byte { return slices.Clone(view.GetCode(address)) }
	code, err := readLocalAt(r, height, local)
	if !r.archiveServes(err) {
		return code, err
	}
	account, newest, err := r.archive.AccountAt(ctx, address, tmutils.Clamp[uint64](height))
	if err != nil || account.CodeHash == gigatypes.EmptyCodeHash {
		return resolveArchived(r, height, local, nil, newest, err)
	}
	code, err = r.archive.Code(ctx, account.CodeHash)
	if err != nil {
		return nil, fmt.Errorf("read the code of %s after block %d from the archive: %w", address, height, err)
	}
	return code, nil
}

// StorageAt returns the value at key in address's storage in the EVM state after height, or the zero hash when the
// slot was unset.
func (r *StateReader) StorageAt(ctx context.Context, address common.Address, key common.Hash, height int64) (common.Hash, error) {
	local := func(view gigatypes.StateView) common.Hash { return view.GetStorage(address, key) }
	value, err := readLocalAt(r, height, local)
	if !r.archiveServes(err) {
		return value, err
	}
	value, newest, err := r.archive.StorageAt(ctx, address, key, tmutils.Clamp[uint64](height))
	return resolveArchived(r, height, local, value, newest, err)
}

// archiveServes reports whether the archive serves a state read that failed on this node with err: an archive is
// configured and this node no longer holds the height read.
func (r *StateReader) archiveServes(err error) bool {
	return r.archive != nil && errors.Is(err, abevm.ErrPruned)
}

// readLocalAt returns what read reads from this node's view of the EVM state after height.
func readLocalAt[T any](r *StateReader, height int64, read func(gigatypes.StateView) T) (T, error) {
	view, err := r.ViewAt(height)
	if err != nil {
		var zero T
		return zero, err
	}
	defer view.Close()
	return read(view), nil
}

// resolveArchived returns value, read from the archive for the state after height with err, as callers see it.
// archive.ErrUnchanged makes it read the state after newest, the archive's newest block, from this node with local.
func resolveArchived[T any](
	r *StateReader,
	height int64,
	local func(gigatypes.StateView) T,
	value T,
	newest uint64,
	err error,
) (T, error) {
	var zero T
	switch {
	case errors.Is(err, archive.ErrUnchanged):
		// The state holds after height what it holds after the archive's newest block.
		value, err := readLocalAt(r, tmutils.Clamp[int64](newest), local)
		if err != nil {
			return zero, heldNeither(height, err)
		}
		return value, nil
	case errors.Is(err, archive.ErrNotFound):
		return zero, heldNeither(height, abevm.ErrPruned)
	case err != nil:
		return zero, fmt.Errorf("read the EVM state after block %d from the archive: %w", height, err)
	}
	return value, nil
}

// heldNeither returns the error for the state after height, which neither this node nor the archive holds, with
// cause.
func heldNeither(height int64, cause error) error {
	return fmt.Errorf("the EVM state after block %d is held neither by this node nor by the archive: %w", height, cause)
}

// balanceOf returns balance, a 256-bit big-endian value, as an integer.
func balanceOf(balance gigatypes.Hash) uint256.Int {
	return *new(uint256.Int).SetBytes(balance[:])
}
