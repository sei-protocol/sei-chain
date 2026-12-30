package bootstrap

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/archive"
	"github.com/sei-protocol/sei-chain/sei-db/config"
	autobahn "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// spanArchive is an archive that reports holding every block in [first, latest] and serves no reads.
type spanArchive struct {
	archive.ArchivalReader
	first  uint64
	latest uint64
}

func (a *spanArchive) FirstBlock() uint64 { return a.first }

func (a *spanArchive) LatestBlock() uint64 { return a.latest }

func (a *spanArchive) Close() error { return nil }

// openReadViewManager opens a manager whose block store, receipt store and historical state DB all hold blocks 1
// through through.
func openReadViewManager(t *testing.T, through byte) *GigaStorageManager {
	t.Helper()
	manager, _ := openManager(t, nil)
	commitBlocks(t, manager, through)
	rng := utils.TestRng()
	for height := autobahn.RoadHeight(1); height <= autobahn.RoadHeight(through); height++ {
		writeLedgerBlock(t, rng, manager.blockStore, height)
	}
	require.NoError(t, manager.ReceiptDB().Flush())
	historicalStateDB(manager).WaitForPendingWrites()
	return manager
}

// requireReadViewRange opens a view over [first, last] and requires it to come back with status. When the view
// opens, it requires the view's range to be [wantFirst, wantLast] and closes it.
func requireReadViewRange(
	t *testing.T,
	manager *GigaStorageManager,
	first uint64,
	last uint64,
	status BlockStatus,
	wantFirst uint64,
	wantLast uint64,
) {
	t.Helper()
	view, gotStatus, err := manager.GetReadViewRange(t.Name(), first, last)
	require.NoError(t, err)
	require.Equal(t, status, gotStatus)
	if status != BlockFound {
		require.Nil(t, view)
		return
	}
	gotFirst, gotLast := view.ViewRange()
	require.Equal(t, [2]uint64{wantFirst, wantLast}, [2]uint64{gotFirst, gotLast})
	require.NoError(t, view.Close())
}

func TestReadViewOnAFreshHomeIsAboveHead(t *testing.T) {
	manager, _ := openManager(t, nil)

	requireReadViewRange(t, manager, FirstBlockHeightAvailable, LatestBlockHeightAvailable, BlockAboveHead, 0, 0)
	view, err := manager.GetReadView(t.Name())
	require.Error(t, err)
	require.Nil(t, view)
}

func TestReadViewRangeResolvesTheAvailableBlocks(t *testing.T) {
	manager := openReadViewManager(t, 3)

	requireReadViewRange(t, manager, FirstBlockHeightAvailable, LatestBlockHeightAvailable, BlockFound, 1, 3)
	requireReadViewRange(t, manager, 2, LatestBlockHeightAvailable, BlockFound, 2, 3)
	requireReadViewRange(t, manager, FirstBlockHeightAvailable, 2, BlockFound, 1, 2)
	requireReadViewRange(t, manager, 0, 3, BlockFound, 0, 3)
}

func TestReadViewRangeAboveTheHeadIsRefused(t *testing.T) {
	manager := openReadViewManager(t, 3)

	requireReadViewRange(t, manager, 2, 4, BlockAboveHead, 0, 0)
	requireReadViewRange(t, manager, 4, LatestBlockHeightAvailable, BlockAboveHead, 0, 0)
}

func TestReadViewRangeThatIsEmptyIsAnError(t *testing.T) {
	manager := openReadViewManager(t, 3)

	_, _, err := manager.GetReadViewRange(t.Name(), 3, 2)
	require.Error(t, err)
}

func TestReadViewRangeBelowThePruningHeightNeedsTheArchive(t *testing.T) {
	manager := openReadViewManager(t, 3)
	manager.localViewReferenceCounter.RequestPrune(3)

	requireReadViewRange(t, manager, 2, 3, BlockPruned, 0, 0)
	requireReadViewRange(t, manager, FirstBlockHeightAvailable, LatestBlockHeightAvailable, BlockFound, 3, 3)

	manager.archiveReader = &spanArchive{first: 1, latest: 2}
	requireReadViewRange(t, manager, 1, 3, BlockFound, 1, 3)
	requireReadViewRange(t, manager, FirstBlockHeightAvailable, LatestBlockHeightAvailable, BlockFound, 1, 3)

	manager.archiveReader = &spanArchive{first: 2, latest: 2}
	requireReadViewRange(t, manager, 1, 3, BlockPruned, 0, 0)
	requireReadViewRange(t, manager, FirstBlockHeightAvailable, LatestBlockHeightAvailable, BlockFound, 2, 3)

	manager.archiveReader = &spanArchive{first: 1, latest: 1}
	requireReadViewRange(t, manager, 1, 3, BlockPruned, 0, 0)
	requireReadViewRange(t, manager, FirstBlockHeightAvailable, LatestBlockHeightAvailable, BlockFound, 3, 3)
}

func TestOpenReadViewHoldsBackPruningUntilClosed(t *testing.T) {
	manager := openReadViewManager(t, 3)

	view, status, err := manager.GetReadViewRange(t.Name(), 2, 3)
	require.NoError(t, err)
	require.Equal(t, BlockFound, status)
	require.Equal(t, uint64(1), manager.localViewReferenceCounter.RequestPrune(3))
	require.NoError(t, view.Close())
	require.Equal(t, uint64(3), manager.localViewReferenceCounter.RequestPrune(3))
}

func TestReadViewNeedsTheReceiptStore(t *testing.T) {
	manager, _ := openManager(t, func(cfg *config.GigaStorageConfig) {
		cfg.ReceiptDBConfig.Enable = false
	})

	_, err := manager.GetReadView(t.Name())
	require.Error(t, err)
}

func TestReadViewNeedsTheHistoricalStateDB(t *testing.T) {
	manager, _ := openManager(t, disableSS)

	_, err := manager.GetReadView(t.Name())
	require.Error(t, err)
}
