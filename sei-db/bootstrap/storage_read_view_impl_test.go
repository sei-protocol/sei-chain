package bootstrap

import (
	"context"
	"math/big"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/archive"
	"github.com/sei-protocol/sei-chain/sei-db/config"
	"github.com/sei-protocol/sei-chain/sei-db/controller"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/giga"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/giga/blockinfo"
	gigatypes "github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types"
)

// blockInfoArchive is a stateArchive that also holds the records of blocks, keyed by block.
type blockInfoArchive struct {
	*stateArchive
	blocks map[uint64]*archive.Block
}

func (a *blockInfoArchive) BlockHeader(_ context.Context, number uint64) (*archive.Block, error) {
	block, ok := a.blocks[number]
	if !ok {
		return nil, archive.ErrNotFound
	}
	return block, nil
}

func (a *blockInfoArchive) BlockStatsRange(
	_ context.Context,
	from uint64,
	to uint64,
	_ []float64,
) (map[uint64]receipttypes.BlockStats, error) {
	rows := make(map[uint64]receipttypes.BlockStats)
	for number, block := range a.blocks {
		if number >= from && number <= to {
			rows[number] = receipttypes.BlockStats{BaseFee: block.BaseFee}
		}
	}
	return rows, nil
}

// testBlockInfo is the block info block height records.
func testBlockInfo(height uint64) blockinfo.BlockInfo {
	return blockinfo.BlockInfo{
		BaseFee:  new(big.Int).SetUint64(100 + height),
		GasUsed:  1_000 * height,
		GasLimit: 30_000_000 + height,
		ScheduledBaseFees: []*big.Int{
			new(big.Int).SetUint64(200 + height),
			new(big.Int).SetUint64(300 + height),
		},
	}
}

// archivedBlockInfo is the archive's record of block height, holding the block info testBlockInfo() gives it.
func archivedBlockInfo(height uint64) *archive.Block {
	info := testBlockInfo(height)
	return &archive.Block{
		Number:            height,
		BaseFee:           info.BaseFee,
		GasUsed:           info.GasUsed,
		GasLimit:          info.GasLimit,
		ScheduledBaseFees: info.ScheduledBaseFees,
	}
}

// openBlockInfoStateDB opens a state DB over a fresh home, with tweak applied to its config, that has committed
// blocks 1 through through. Block n sets the nonce of common.Address{n} to n and records testBlockInfo(n).
func openBlockInfoStateDB(t *testing.T, tweak func(*config.GigaStorageConfig), through byte) *giga.StateDB {
	t.Helper()
	stateDB := openStandaloneStateDB(t, newHome(t, tweak))
	t.Cleanup(func() { require.NoError(t, stateDB.Close()) })
	for block := byte(1); block <= through; block++ {
		changes := evmBlock(block, block)
		info := testBlockInfo(uint64(block))
		misc, err := info.MiscChanges()
		require.NoError(t, err)
		changes.Misc = misc
		require.NoError(t, stateDB.CommitStateChanges(int64(block), changes))
	}
	if historical := stateDB.HistoricalStateDB(); historical != nil {
		historical.WaitForPendingWrites()
	}
	return stateDB
}

// newStateReadView returns a read view over [first, last] of stateDB that reads history for the state stateDB no
// longer holds. history may be nil. The view is closed when the test ends.
func newStateReadView(
	t *testing.T,
	first uint64,
	last uint64,
	stateDB *giga.StateDB,
	history archive.ArchivalReader,
) *storageReadView {
	t.Helper()
	counter := controller.NewViewReferenceCounter(time.Hour, first)
	serial, reserved := counter.Reserve(t.Name(), time.Now())
	require.Equal(t, first, reserved)
	view := newStorageReadView(first, last, serial, counter, stateDB, nil, nil, history)
	t.Cleanup(func() { require.NoError(t, view.Close()) })
	return view
}

// requireBlockInfo requires view to report the block info testBlockInfo() gives the block at height.
func requireBlockInfo(t *testing.T, view gigatypes.StateView, height uint64) {
	t.Helper()
	want := testBlockInfo(height)
	require.Equal(t, want.BaseFee, view.BaseFee(), "base fee at %d", height)
	require.Equal(t, want.GasUsed, view.GasUsed(), "gas used at %d", height)
	require.Equal(t, want.GasLimit, view.GasLimit(), "gas limit at %d", height)
	require.Equal(t, want.ScheduledBaseFees, view.ScheduledBaseFees(), "scheduled base fees at %d", height)
}

func TestHistoricalStateViewReadsTheStateThisNodeHolds(t *testing.T) {
	stateDB := openBlockInfoStateDB(t, nil, 3)
	view := newStateReadView(t, 1, 3, stateDB, nil).StateView()

	for height := uint64(1); height <= 3; height++ {
		state, err := view.ViewAt(t.Context(), height)
		require.NoError(t, err)
		require.Equal(t, int64(height), state.GetBlockHeight())
		require.Equal(t, height, state.GetNonce(common.Address{byte(height)}))
		requireBlockInfo(t, state, height)
		state.Close()
	}

	baseFees, err := view.BaseFees(t.Context(), 1, 3)
	require.NoError(t, err)
	require.Equal(t, map[uint64]*big.Int{
		1: testBlockInfo(1).BaseFee, 2: testBlockInfo(2).BaseFee, 3: testBlockInfo(3).BaseFee,
	}, baseFees)
}

func TestHistoricalStateViewReadsTheStateThisNodeNoLongerHoldsFromTheArchive(t *testing.T) {
	// The node holds the state after block 3 alone.
	stateDB := openBlockInfoStateDB(t, disableSS, 3)
	history := &blockInfoArchive{
		stateArchive: &stateArchive{accounts: map[uint64]gigatypes.Account{1: {Nonce: 7}}, newest: 3},
		blocks:       map[uint64]*archive.Block{1: archivedBlockInfo(1), 2: archivedBlockInfo(2)},
	}
	view := newStateReadView(t, 1, 3, stateDB, history).StateView()

	state, err := view.ViewAt(t.Context(), 1)
	require.NoError(t, err)
	require.Equal(t, uint64(7), state.GetNonce(common.Address{1}))
	requireBlockInfo(t, state, 1)
	state.Close()

	baseFees, err := view.BaseFees(t.Context(), 1, 3)
	require.NoError(t, err)
	require.Equal(t, map[uint64]*big.Int{
		1: testBlockInfo(1).BaseFee, 2: testBlockInfo(2).BaseFee, 3: testBlockInfo(3).BaseFee,
	}, baseFees, "the archive's base fees, then this node's")

	_, err = newStateReadView(t, 1, 3, stateDB, nil).StateView().ViewAt(t.Context(), 1)
	require.Error(t, err, "a height in range neither holds")
	_, err = newStateReadView(t, 1, 3, stateDB, nil).StateView().BaseFees(t.Context(), 1, 3)
	require.Error(t, err, "base fees in range neither holds")
}

func TestHistoricalStateViewRejectsHeightsOutsideItsRange(t *testing.T) {
	view := newStateReadView(t, 2, 3, openBlockInfoStateDB(t, nil, 4), nil).StateView()

	for _, height := range []uint64{0, 1, 4} {
		_, err := view.ViewAt(t.Context(), height)
		require.Error(t, err, "height %d", height)
	}
	for _, span := range [][2]uint64{{1, 3}, {2, 4}, {3, 2}} {
		_, err := view.BaseFees(t.Context(), span[0], span[1])
		require.Error(t, err, "blocks %v", span)
	}
}

func TestHistoricalStateViewServesTheEmptyStateAtHeightZero(t *testing.T) {
	view := newStateReadView(t, 0, 1, openBlockInfoStateDB(t, nil, 1), nil).StateView()

	state, err := view.ViewAt(t.Context(), 0)
	require.NoError(t, err)
	defer state.Close()
	require.Zero(t, state.GetBlockHeight())
	require.Zero(t, state.GetNonce(common.Address{1}))
	require.Zero(t, state.BaseFee().Sign())
	require.Zero(t, state.GasUsed())
	require.Zero(t, state.GasLimit())
	require.Empty(t, state.ScheduledBaseFees())

	_, err = view.BaseFees(t.Context(), 0, 1)
	require.Error(t, err, "block 0 has no base fee")
}

func TestStateViewPanicsOnABlockThatRecordedNoBlockInfo(t *testing.T) {
	stateDB := openStandaloneStateDB(t, newHome(t, nil))
	t.Cleanup(func() { require.NoError(t, stateDB.Close()) })
	require.NoError(t, stateDB.CommitStateChanges(1, evmBlock(1, 1)))
	state := stateDB.OpenView()
	defer state.Close()

	require.Panics(t, func() { state.BaseFee() })
	require.Panics(t, func() { state.GasUsed() })
	require.Panics(t, func() { state.GasLimit() })
	require.Panics(t, func() { state.ScheduledBaseFees() })
}

func TestStorageReadViewCloseReleasesItsReservation(t *testing.T) {
	counter := controller.NewViewReferenceCounter(time.Hour, 1)
	serial, reserved := counter.Reserve(t.Name(), time.Now())
	require.Equal(t, uint64(1), reserved)
	view := newStorageReadView(1, 3, serial, counter, openBlockInfoStateDB(t, nil, 3), nil, nil, nil)

	first, last := view.ViewRange()
	require.Equal(t, uint64(1), first)
	require.Equal(t, uint64(3), last)
	require.Equal(t, uint64(1), counter.RequestPrune(3), "the open view holds blocks 1 and above")
	require.NoError(t, view.Close())
	require.Equal(t, uint64(3), counter.RequestPrune(3), "the closed view holds nothing")
}
