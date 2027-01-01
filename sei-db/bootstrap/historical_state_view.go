package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/sei-protocol/sei-chain/sei-db/archive"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/giga"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/giga/stateview"
	gigatypes "github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

var _ HistoricalStateView = (*historicalStateView)(nil)

// historicalStateView reads the state after each block in a read view's range, from the local state DB or the
// archive.
type historicalStateView struct {
	firstBlockHeight uint64
	lastBlockHeight  uint64
	stateDB          *giga.StateDB
	// archive is nil when no archive is configured.
	archive archive.ArchivalReader
}

func (v *historicalStateView) ViewAt(ctx context.Context, height uint64) (gigatypes.StateView, error) {
	if err := checkViewRange(v.firstBlockHeight, v.lastBlockHeight, height); err != nil {
		return nil, fmt.Errorf("open the state after block %d: %w", height, err)
	}
	if height == 0 {
		return stateview.Empty(0), nil
	}
	local, err := v.LocalViewAt(utils.Clamp[int64](height))
	if err == nil {
		return local, nil
	}
	if v.archive != nil && height >= v.archive.FirstBlock() && height <= v.archive.LatestBlock() {
		return newArchiveView(ctx, v.archive, v, utils.Clamp[int64](height)), nil
	}
	return nil, fmt.Errorf("open the state after block %d: %w", height,
		heldNeither(utils.Clamp[int64](height), err))
}

func (v *historicalStateView) BaseFees(ctx context.Context, from uint64, to uint64) (map[uint64]*big.Int, error) {
	if err := checkViewSpan(v.firstBlockHeight, v.lastBlockHeight, from, to); err != nil {
		return nil, fmt.Errorf("read base fees: %w", err)
	}
	if from == 0 {
		return nil, errors.New("read base fees: block 0 does not exist")
	}
	baseFees := make(map[uint64]*big.Int, to-from+1)
	// The local stores hold a suffix of the range and the archive the rest, so the blocks are read newest first
	// until the local stores no longer hold one.
	archivedTo := uint64(0)
	for height := to; height >= from; height-- {
		view, err := v.LocalViewAt(utils.Clamp[int64](height))
		if errors.Is(err, abevm.ErrPruned) {
			archivedTo = height
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read the base fee of block %d: %w", height, err)
		}
		baseFees[height] = view.BaseFee()
		view.Close()
	}
	if archivedTo == 0 {
		return baseFees, nil
	}
	if v.archive == nil || from < v.archive.FirstBlock() || archivedTo > v.archive.LatestBlock() {
		return nil, fmt.Errorf("read the base fees of blocks [%d, %d]: %w", from, archivedTo,
			heldNeither(utils.Clamp[int64](archivedTo), abevm.ErrPruned))
	}
	rows, err := v.archive.BlockStatsRange(ctx, from, archivedTo, nil)
	if err != nil {
		return nil, archiveError(ctx, err, fmt.Sprintf("read the base fees of blocks [%d, %d] from the archive",
			from, archivedTo))
	}
	for height := from; height <= archivedTo; height++ {
		row, ok := rows[height]
		if !ok || row.BaseFee == nil {
			return nil, fmt.Errorf("the archive records no base fee for block %d", height)
		}
		baseFees[height] = row.BaseFee
	}
	return baseFees, nil
}

// LocalViewAt opens the local state DB's view of the state after height. It fails with abevm.ErrPruned when the
// local state DB no longer holds height.
func (v *historicalStateView) LocalViewAt(height int64) (gigatypes.StateView, error) {
	// The newest block is read from the live state DB, since the historical state DB applies blocks behind it.
	view := v.stateDB.OpenView()
	if view.GetBlockHeight() == height {
		return view, nil
	}
	view.Close()
	view, ok := v.stateDB.OpenViewAt(height)
	if !ok {
		return nil, fmt.Errorf("the EVM state after block %d is not held by the local state DB: %w", height,
			abevm.ErrPruned)
	}
	return view, nil
}

// LatestLocalView opens the local state DB's view of the state after its latest committed block.
func (v *historicalStateView) LatestLocalView() gigatypes.StateView {
	return v.stateDB.OpenView()
}
