package bootstrap

import (
	"fmt"

	"github.com/sei-protocol/sei-chain/sei-db/archive"
	"github.com/sei-protocol/sei-chain/sei-db/controller"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/giga"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
)

var _ StorageReadView = (*storageReadView)(nil)

// storageReadView is a read view over a range of blocks whose local reservation it holds until it is closed.
//
// Its readers duplicate logic from ChainReader and StateReader. The duplication is temporary: those types are deleted
// once every reader of storage goes through read views.
type storageReadView struct {
	firstBlockHeight uint64
	lastBlockHeight  uint64
	// The serial number of the view's local reservation in localViewReferenceCounter.
	localReservationSerial uint64
	// Holds the view's local reservation.
	localViewReferenceCounter *controller.ViewReferenceCounter
	state                     *historicalStateView
	receipt                   *receiptView
	block                     *blockView
}

// newStorageReadView returns a read view over every block from firstBlockHeight through lastBlockHeight, inclusive,
// each of which the local stores or the archive hold. The caller already holds the view's local reservation in
// localViewReferenceCounter, under localReservationSerial, which the view releases on Close().
func newStorageReadView(
	// The first block of the view, inclusive.
	firstBlockHeight uint64,
	// The last block of the view, inclusive.
	lastBlockHeight uint64,
	// The serial number localViewReferenceCounter returned for the view's local reservation.
	localReservationSerial uint64,
	// Holds the view's local reservation.
	localViewReferenceCounter *controller.ViewReferenceCounter,
	// The state DB, whose historical state DB serves past blocks.
	stateDB *giga.StateDB,
	// The receipt store.
	receipts receiptdb.GigaReceiptStore,
	// The block store.
	blocks *blockstore.Store,
	// The archive, or nil when none is configured.
	archiveReader archive.ArchivalReader,
) *storageReadView {
	return &storageReadView{
		firstBlockHeight:          firstBlockHeight,
		lastBlockHeight:           lastBlockHeight,
		localReservationSerial:    localReservationSerial,
		localViewReferenceCounter: localViewReferenceCounter,
		state: &historicalStateView{
			firstBlockHeight: firstBlockHeight,
			lastBlockHeight:  lastBlockHeight,
			stateDB:          stateDB,
			archive:          archiveReader,
		},
		receipt: &receiptView{
			firstBlockHeight: firstBlockHeight,
			lastBlockHeight:  lastBlockHeight,
			receipts:         receipts,
			archive:          archiveReader,
		},
		block: &blockView{
			firstBlockHeight: firstBlockHeight,
			lastBlockHeight:  lastBlockHeight,
			blocks:           blocks,
			receipts:         receipts,
			archive:          archiveReader,
		},
	}
}

func (v *storageReadView) StateView() HistoricalStateView { return v.state }

func (v *storageReadView) ReceiptView() ReceiptView { return v.receipt }

func (v *storageReadView) BlockView() BlockView { return v.block }

func (v *storageReadView) ViewRange() (uint64, uint64) { return v.firstBlockHeight, v.lastBlockHeight }

// Close releases the view's local reservation. It must be called exactly once.
func (v *storageReadView) Close() error {
	v.localViewReferenceCounter.Release(v.localReservationSerial)
	return nil
}

// checkViewRange returns an error when height lies outside the view's range, firstBlockHeight through lastBlockHeight
// inclusive.
func checkViewRange(firstBlockHeight uint64, lastBlockHeight uint64, height uint64) error {
	if height < firstBlockHeight || height > lastBlockHeight {
		return fmt.Errorf("block %d is outside the read view's range [%d, %d]", height, firstBlockHeight,
			lastBlockHeight)
	}
	return nil
}

// checkViewSpan returns an error when the inclusive range from through to is empty or does not lie within the view's
// inclusive range firstBlockHeight through lastBlockHeight.
func checkViewSpan(firstBlockHeight uint64, lastBlockHeight uint64, from uint64, to uint64) error {
	if from > to {
		return fmt.Errorf("block range [%d, %d] is empty", from, to)
	}
	if from < firstBlockHeight || to > lastBlockHeight {
		return fmt.Errorf("block range [%d, %d] is outside the read view's range [%d, %d]", from, to,
			firstBlockHeight, lastBlockHeight)
	}
	return nil
}
