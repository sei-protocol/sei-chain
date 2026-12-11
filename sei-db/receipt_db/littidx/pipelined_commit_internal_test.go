package littidx

import (
	"context"
	"testing"
	"time"

	"github.com/holiman/uint256"

	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"

	"github.com/ethereum/go-ethereum/common"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/stretchr/testify/require"

	dbtypes "github.com/sei-protocol/sei-chain/sei-db/db_engine/types"

	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
)

// heldIndex is the store's log index with each batch commit held until release closes.
type heldIndex struct {
	dbtypes.KeyValueDB
	entered chan struct{} // receives once per commit that reaches the hold
	release chan struct{}
}

func (h *heldIndex) NewBatch() dbtypes.Batch {
	return &heldBatch{Batch: h.KeyValueDB.NewBatch(), index: h}
}

type heldBatch struct {
	dbtypes.Batch
	index *heldIndex
}

func (b *heldBatch) Commit(opts dbtypes.WriteOptions) error {
	b.index.entered <- struct{}{}
	<-b.index.release
	return b.Batch.Commit(opts)
}

func openPipelinedStore(t *testing.T, dir string) *littReceiptStore {
	t.Helper()
	cfg := littIdxCfg(dir)
	store, err := NewReceiptStore(cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store.(*littReceiptStore)
}

// TestPipelinedWriteRefusesTheBlockInFlight covers a second write of a block whose first write's index commit
// is still in flight: it is refused at once, and the first write still lands.
func TestPipelinedWriteRefusesTheBlockInFlight(t *testing.T) {
	s := openPipelinedStore(t, t.TempDir())
	addr := common.HexToAddress("0xfb11")
	topic := common.HexToHash("0xfb12")
	writeOneReceipt(t, s, 1, addr, topic)
	requireReceiptVersion(t, s, 1)

	index := &heldIndex{KeyValueDB: s.index, entered: make(chan struct{}, 2), release: make(chan struct{})}
	s.index = index

	txHash, rcpt := littCtxTestReceipt(2, 0, addr, topic, 1)
	_, err := s.writeBlockReceipts(receiptdb.BlockMetadata{EvmBlockHeader: abevm.EvmBlockHeader{Height: 2, GasLimit: 100_000}, RoadHeight: 2}, []receipttypes.ReceiptRecord{{TxHash: txHash, Receipt: rcpt}})
	require.NoError(t, err)
	<-index.entered

	txHash, rcpt = littCtxTestReceipt(2, 1, addr, topic, 1)
	_, err = s.writeBlockReceipts(receiptdb.BlockMetadata{EvmBlockHeader: abevm.EvmBlockHeader{Height: 2, GasLimit: 100_000}, RoadHeight: 2}, []receipttypes.ReceiptRecord{{TxHash: txHash, Receipt: rcpt}})
	require.ErrorContains(t, err, "receipt block 2 was already written")

	close(index.release)
	require.NoError(t, s.Close())
	require.Equal(t, abevm.EvmHeight(2), s.LatestVersion())
}

// TestPipelinedCommitFailureHoldsTheHead covers a background index commit that fails: the next block is
// refused, Close reports the failure, and neither the in-memory nor the persisted head passes the
// failed block.
func TestPipelinedCommitFailureHoldsTheHead(t *testing.T) {
	dir := t.TempDir()
	s := openPipelinedStore(t, dir)
	addr := common.HexToAddress("0xfb21")
	topic := common.HexToHash("0xfb22")
	writeOneReceipt(t, s, 1, addr, topic)
	requireReceiptVersion(t, s, 1)

	index := &failingIndex{
		KeyValueDB: s.index,
		entered:    make(chan struct{}),
		release:    make(chan struct{}),
	}
	s.index = index
	close(index.release)

	index.failing.Store(true)
	writeOneReceipt(t, s, 2, addr, topic)
	require.Eventually(t, func() bool { return s.writeFailure() != nil }, 5*time.Second, time.Millisecond)

	index.failing.Store(false)
	txHash, rcpt := littCtxTestReceipt(3, 0, addr, topic, 1)
	require.ErrorIs(t, receiptdb.SetBlockForTesting(context.Background(), s, 3, uint256.Int{}, []receipttypes.ReceiptRecord{{TxHash: txHash, Receipt: rcpt}}), errIndexCommit)
	require.ErrorIs(t, s.Close(), errIndexCommit)
	require.Equal(t, abevm.EvmHeight(1), s.LatestVersion())

	require.Equal(t, abevm.EvmHeight(1), openPipelinedStore(t, dir).LatestVersion())
}

// Flush returns only once every write queued before it has landed, its index commit included, so the
// head it leaves behind is the last block written.
func TestFlushWaitsForEveryQueuedWrite(t *testing.T) {
	s := openPipelinedStore(t, t.TempDir())
	require.NotNil(t, s.writes, "the store applies writes in the background")
	index := &heldIndex{KeyValueDB: s.index, entered: make(chan struct{}, 4), release: make(chan struct{})}
	s.index = index
	addr := common.HexToAddress("0xfb21")
	topic := common.HexToHash("0xfb22")

	writeOneReceipt(t, s, 1, addr, topic)
	writeOneReceipt(t, s, 2, addr, topic)
	<-index.entered
	close(index.release)

	require.NoError(t, s.Flush())
	require.Equal(t, abevm.EvmHeight(2), s.LatestVersion())
}
