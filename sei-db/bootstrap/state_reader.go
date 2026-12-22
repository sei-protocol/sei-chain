package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"math/big"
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

// ViewAt opens the local or archived state after height, or returns abevm.ErrPruned.
// The caller must close the view.
func (r *StateReader) ViewAt(ctx context.Context, height int64) (gigatypes.EVMStateView, error) {
	return r.openView(ctx, height, false)
}

// BlockStartView opens the state before block number and preloads recent changes for replay.
// The caller must close the view.
func (r *StateReader) BlockStartView(ctx context.Context, number int64) (gigatypes.EVMStateView, error) {
	return r.openView(ctx, number-1, true)
}

func (r *StateReader) openView(ctx context.Context, height int64, preload bool) (gigatypes.EVMStateView, error) {
	view, status := r.LocalViewAt(height)
	if status == abevm.BlockFound {
		return view, nil
	}
	if r.archive == nil {
		return nil, notHeldLocally(height)
	}
	block := tmutils.Clamp[uint64](height)
	if block < r.archive.FirstBlock() || block > r.archive.LatestBlock() {
		return nil, heldNeither(height, abevm.ErrPruned)
	}
	archived := &archiveView{ctx: ctx, reader: r, height: height}
	if !preload {
		return archived, nil
	}
	state, err := r.archive.BlockStart(ctx, block+1)
	switch {
	case errors.Is(err, archive.ErrNotFound):
		// The parent is committed but the block being replayed may still be in flight.
	case err != nil:
		return nil, fmt.Errorf("read the EVM state archived block %d executed against: %w", block+1, err)
	default:
		archived.accounts.preloaded = state.Accounts
		archived.slots.preloaded = state.Slots
		archived.codes.preloaded = state.Code
	}
	return archived, nil
}

// NonceAt returns address's nonce in the EVM state after height.
func (r *StateReader) NonceAt(ctx context.Context, address common.Address, height int64) (uint64, error) {
	return readAt(ctx, r, height, func(view gigatypes.EVMStateView) uint64 { return view.GetNonce(address) })
}

// BalanceAt returns address's balance in the EVM state after height.
func (r *StateReader) BalanceAt(ctx context.Context, address common.Address, height int64) (uint256.Int, error) {
	return readAt(ctx, r, height, func(view gigatypes.EVMStateView) uint256.Int { return balanceOf(view.GetBalance(address)) })
}

// CodeAt returns the contract code at address in the EVM state after height, or nil when the account held none.
func (r *StateReader) CodeAt(ctx context.Context, address common.Address, height int64) ([]byte, error) {
	return readAt(ctx, r, height, func(view gigatypes.EVMStateView) []byte { return slices.Clone(view.GetCode(address)) })
}

// StorageAt returns the value at key in address's storage in the EVM state after height, or the zero hash when the
// slot was unset.
func (r *StateReader) StorageAt(ctx context.Context, address common.Address, key common.Hash, height int64) (common.Hash, error) {
	return readAt(ctx, r, height, func(view gigatypes.EVMStateView) common.Hash { return view.GetStorage(address, key) })
}

// LocalViewAt opens this node's view of the EVM state after height, and says whether this node holds it. The view is
// set only when the status is abevm.BlockFound, and the caller must close it.
func (r *StateReader) LocalViewAt(height int64) (gigatypes.StateView, abevm.BlockStatus) {
	if r.held != nil {
		if view, ok := r.held(height); ok {
			return view, abevm.BlockFound
		}
	}
	// The newest block is read from the live state DB, since the historical state DB applies blocks behind it.
	view := r.stateDB.OpenView()
	tip := view.GetBlockHeight()
	if tip == height {
		return view, abevm.BlockFound
	}
	view.Close()
	if height > tip {
		return nil, abevm.BlockAboveHead
	}
	historical := r.stateDB.HistoricalStateDB()
	if historical == nil {
		return nil, abevm.DataTypeNotStored
	}
	// The tip is read before the view is opened, so a block the historical state DB writes in between does not read
	// as pruned.
	if height > historical.GetLatestVersion() {
		return nil, abevm.BlockAboveHead
	}
	view, ok := r.stateDB.OpenViewAt(height)
	if !ok {
		return nil, abevm.BlockPruned
	}
	return view, abevm.BlockFound
}

// HistoricalHead observes the newest block the historical state DB serves, or is None when this node runs none.
func (r *StateReader) HistoricalHead() tmutils.Option[tmutils.AtomicRecv[uint64]] {
	historical := r.stateDB.HistoricalStateDB()
	if historical == nil {
		return tmutils.None[tmutils.AtomicRecv[uint64]]()
	}
	return tmutils.Some(historical.Head())
}

// notHeldLocally returns the error for the state after height, which this node does not hold.
func notHeldLocally(height int64) error {
	return fmt.Errorf("the EVM state after block %d is not held by this node: %w", height, abevm.ErrPruned)
}

// ArchivedBaseFees looks up in the archive the base fee of each block in [from, to], returning an entry for every
// height.
func (r *StateReader) ArchivedBaseFees(ctx context.Context, from uint64, to uint64) (map[uint64]abevm.BaseFee, error) {
	var tip uint64
	var found map[uint64]*big.Int
	if r.archive != nil {
		// The tip is read before the base fees, so a block the archive commits in between does not read as pruned.
		tip = r.archive.LatestBlock()
		var err error
		found, err = r.archive.BaseFeeRange(ctx, from, to)
		if err != nil {
			message := fmt.Sprintf("read the base fees of blocks %d through %d from the archive", from, to)
			return nil, archiveError(ctx, err, message)
		}
	}
	fees := make(map[uint64]abevm.BaseFee)
	for height := from; height <= to; height++ {
		fee, ok := found[height]
		switch {
		case r.archive == nil:
			fees[height] = abevm.BaseFee{Status: abevm.DataTypeNotStored}
		case ok:
			fees[height] = abevm.BaseFee{Status: abevm.BlockFound, Fee: fee}
		case height > tip:
			fees[height] = abevm.BaseFee{Status: abevm.BlockAboveHead}
		default:
			fees[height] = abevm.BaseFee{Status: abevm.BlockPruned}
		}
		if height == to {
			// Stops before height wraps past the largest block number.
			break
		}
	}
	return fees, nil
}

// readAt returns what read reads from the view of the EVM state after height, or the error the view's read failed
// with.
func readAt[T any](ctx context.Context, r *StateReader, height int64, read func(gigatypes.EVMStateView) T) (_ T, err error) {
	view, err := r.ViewAt(ctx, height)
	if err != nil {
		var zero T
		return zero, err
	}
	defer view.Close()
	defer func() {
		if p := recover(); p != nil {
			failed, ok := p.(failedRead)
			if !ok {
				panic(p)
			}
			err = failed.err
		}
	}()
	return read(view), nil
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
