package bootstrap_test

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/eth/filters"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/evmonly"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-db/archive"
	"github.com/sei-protocol/sei-chain/sei-db/bootstrap"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/logfilter"
	receiptmetrics "github.com/sei-protocol/sei-chain/sei-db/receipt_db/metrics"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
)

var testSender = common.Address{0x5e}

// archivedBlockTime is the time the archive records for the blocks it holds.
var archivedBlockTime = time.Unix(0, 1_700_000_000_123_456_789)

// archivedBlockHash is the hash the archive names for block 1, so an answer shows which source it came from.
var archivedBlockHash = common.Hash{0xa1}

// testArchive is an archive holding blocks, transactions, receipts, block headers and the logs of blocks first
// through head, or failing every read with err when it is set. reads counts the reads it served.
type testArchive struct {
	archive.ArchivalReader
	blocks   []*archive.Block
	txs      map[common.Hash]*archive.Transaction
	receipts map[common.Hash]*archive.Tx
	logs     []*ethtypes.Log
	first    uint64
	head     uint64
	err      error
	reads    int
}

func (a *testArchive) BlockByNumber(_ context.Context, number uint64) (*archive.Block, error) {
	return a.find(func(b *archive.Block) bool { return b.Number == number })
}

func (a *testArchive) BlockByHash(_ context.Context, hash common.Hash) (*archive.Block, error) {
	return a.find(func(b *archive.Block) bool { return b.Hash == hash })
}

func (a *testArchive) BlockHeader(_ context.Context, number uint64) (*archive.Block, error) {
	return a.find(func(b *archive.Block) bool { return b.Number == number })
}

func (a *testArchive) BlockStatsRange(_ context.Context, from, to uint64, percentiles []float64) (map[uint64]receipttypes.BlockStats, error) {
	a.reads++
	if a.err != nil {
		return nil, a.err
	}
	rows := make(map[uint64]receipttypes.BlockStats)
	for _, b := range a.blocks {
		if b.Number < from || b.Number > to {
			continue
		}
		var builder receiptmetrics.BlockStatsBuilder
		for _, tx := range a.receipts {
			if tx.Receipt.BlockNumber.Uint64() == b.Number {
				builder.Add(tx.Receipt.GasUsed, receiptmetrics.PriorityFee(tx.Receipt.EffectiveGasPrice, b.BaseFee))
			}
		}
		stats := builder.Stats(percentiles)
		stats.BaseFee = b.BaseFee
		rows[b.Number] = stats
	}
	return rows, nil
}

func (a *testArchive) TransactionByHash(_ context.Context, hash common.Hash) (*archive.Transaction, error) {
	return archivedByHash(a, a.txs, hash)
}

func (a *testArchive) ReceiptByHash(_ context.Context, hash common.Hash) (*archive.Tx, error) {
	return archivedByHash(a, a.receipts, hash)
}

// BlockReceipts returns the receipts it holds of block number in index order, or archive.ErrNotFound when it holds
// neither a receipt nor a block numbered number.
func (a *testArchive) BlockReceipts(_ context.Context, number uint64) ([]*archive.Tx, error) {
	a.reads++
	if a.err != nil {
		return nil, a.err
	}
	var txs []*archive.Tx
	for _, tx := range a.receipts {
		if tx.Receipt.BlockNumber.Uint64() == number {
			txs = append(txs, tx)
		}
	}
	if len(txs) == 0 && !slices.ContainsFunc(a.blocks, func(b *archive.Block) bool { return b.Number == number }) {
		return nil, archive.ErrNotFound
	}
	slices.SortFunc(txs, func(x, y *archive.Tx) int {
		return cmp.Compare(x.Receipt.TransactionIndex, y.Receipt.TransactionIndex)
	})
	return txs, nil
}

// FilterLogs yields every log it holds in range, whatever crit asks for, so the reader's own matching is what
// filters them.
func (a *testArchive) FilterLogs(_ context.Context, from, to uint64, _ filters.FilterCriteria, yield func(*ethtypes.Log) error) error {
	a.reads++
	if a.err != nil {
		return a.err
	}
	for _, lg := range a.logs {
		if lg.BlockNumber < from || lg.BlockNumber > min(to, a.head) {
			continue
		}
		if err := yield(lg); err != nil {
			return fmt.Errorf("scan logs: %w", err)
		}
	}
	return nil
}

func (a *testArchive) FirstBlock() uint64 { return a.first }

func (a *testArchive) LatestBlock() uint64 { return a.head }

// archivedByHash returns the record held keyed by hash, counting the read against a.
func archivedByHash[T any](a *testArchive, held map[common.Hash]*T, hash common.Hash) (*T, error) {
	a.reads++
	if a.err != nil {
		return nil, a.err
	}
	if record, ok := held[hash]; ok {
		return record, nil
	}
	return nil, archive.ErrNotFound
}

// find returns the block that match selects.
func (a *testArchive) find(match func(*archive.Block) bool) (*archive.Block, error) {
	a.reads++
	if a.err != nil {
		return nil, a.err
	}
	for _, b := range a.blocks {
		if match(b) {
			return b, nil
		}
	}
	return nil, archive.ErrNotFound
}

// archiveTx records tx in a as transaction index of block number, whose hash is blockHash.
func archiveTx(a *testArchive, tx *ethtypes.Transaction, number uint64, blockHash common.Hash, index uint32) {
	if a.txs == nil {
		a.txs = make(map[common.Hash]*archive.Transaction)
		a.receipts = make(map[common.Hash]*archive.Tx)
	}
	a.txs[tx.Hash()] = &archive.Transaction{Tx: tx, Sender: testSender, Index: index, BlockNumber: number,
		BlockHash: blockHash, BlockUnixNano: uint64(archivedBlockTime.UnixNano())} //nolint:gosec // positive
	receipt := &ethtypes.Receipt{Type: tx.Type(), Status: ethtypes.ReceiptStatusSuccessful, CumulativeGasUsed: 21_000,
		GasUsed: 21_000, EffectiveGasPrice: big.NewInt(9), TxHash: tx.Hash(), BlockNumber: new(big.Int).SetUint64(number),
		BlockHash: blockHash, TransactionIndex: uint(index)}
	receipt.Bloom = ethtypes.CreateBloom(receipt)
	a.receipts[tx.Hash()] = &archive.Tx{Tx: tx, Sender: testSender, Receipt: receipt}
}

// transfer returns a legacy transaction with nonce.
func transfer(nonce uint64) *ethtypes.Transaction {
	return ethtypes.NewTx(&ethtypes.LegacyTx{Nonce: nonce, GasPrice: big.NewInt(9), Gas: 21_000})
}

// encoded returns the binary encoding of tx.
func encoded(tx *ethtypes.Transaction) []byte {
	return utils.OrPanic1(tx.MarshalBinary())
}

// storedReceipt returns tx's receipt as transaction index of block number.
func storedReceipt(tx *ethtypes.Transaction, number uint64, index uint32) *evmtypes.Receipt {
	return &evmtypes.Receipt{TxHashHex: tx.Hash().Hex(), BlockNumber: number, TransactionIndex: index,
		From: testSender.Hex(), Status: 1, GasUsed: 21_000, CumulativeGasUsed: 21_000, EffectiveGasPrice: 9}
}

// storeReceipts records receipts as block height's in store.
func storeReceipts(t *testing.T, store *evmonly.MemoryReceiptStore, height int64, receipts ...*evmtypes.Receipt) {
	t.Helper()
	records := make([]receipttypes.ReceiptRecord, len(receipts))
	for i, receipt := range receipts {
		records[i] = receipttypes.ReceiptRecord{TxHash: common.HexToHash(receipt.TxHashHex), Receipt: receipt}
	}
	require.NoError(t, store.SetReceipts(sdk.Context{}.WithContext(t.Context()).WithBlockHeight(height), records))
}

// writeBlock writes the road block of height, which carries txs, to blocks and returns it.
func writeBlock(t *testing.T, blocks *blockstore.Store, height atypes.RoadHeight, txs ...[]byte) *atypes.RoadBlock {
	t.Helper()
	rng := utils.TestRng()
	payload := utils.OrPanic1((atypes.PayloadBuilder{CreatedAt: time.Unix(1, 0), Txs: txs}).Build())
	lane := atypes.NewLaneBlock(atypes.TestChainID, atypes.GenLaneID(rng), 0, atypes.LaneBlockHeaderHash{}, payload)
	qc := atypes.NewFullCommitQC(atypes.GenFullCommitQCAt(rng, height, 1).QC(), []*atypes.LaneBlockHeader{lane.Header()})
	block := atypes.NewRoadBlock(qc, []*atypes.LaneBlock{lane})
	require.NoError(t, blocks.WriteBlock(t.Context(), block))
	return block
}

// evmBlockOf returns block, holding txs, as the reader serves it.
func evmBlockOf(block *atypes.RoadBlock, txs ...[]byte) *abevm.EvmBlock {
	header := block.Header()
	served := make([]abevm.RawTx, len(txs))
	for i, tx := range txs {
		served[i] = tx
	}
	return &abevm.EvmBlock{
		Hash:       common.Hash(header.Hash()),
		ParentHash: common.Hash(header.ParentHash().Or(atypes.RoadBlockHeaderHash{})),
		Height:     header.Height(),
		Time:       blockTime(block),
		Txs:        served,
	}
}

// blockTime returns block's time as the block store reads it back.
func blockTime(block *atypes.RoadBlock) time.Time { return block.Header().Timestamp().UTC() }

// writeLinkedBlocks writes road blocks 1 through n, each certified on top of the one before, to blocks.
func writeLinkedBlocks(t *testing.T, blocks *blockstore.Store, n int) {
	t.Helper()
	committee, keys := atypes.GenCommittee(utils.TestRng(), n)
	ep := atypes.NewEpoch(0, 1, committee, atypes.TestEpochParams(10))
	prev := utils.None[*atypes.CommitQC]()
	for i := range n {
		lane := committee.Lanes().At(i)
		laneBlock := atypes.NewLaneBlock(committee.ChainID(), lane, atypes.LaneRangeOpt(prev, lane).Next(), atypes.LaneBlockHeaderHash{}, &atypes.Payload{})
		vote := atypes.NewLaneVote(ep.EpochIndex(), laneBlock.Header())
		votes := make([]*atypes.Signed[*atypes.LaneVote], len(keys))
		for j, key := range keys {
			votes[j] = key.Sign(vote)
		}
		qc := atypes.BuildCommitQC(ep, keys, prev, map[atypes.LaneID]*atypes.LaneQC{lane: atypes.NewLaneQC(votes)})
		full := atypes.NewFullCommitQC(qc, []*atypes.LaneBlockHeader{laneBlock.Header()})
		require.NoError(t, blocks.WriteBlock(t.Context(), atypes.NewRoadBlock(full, []*atypes.LaneBlock{laneBlock})))
		prev = utils.Some(qc)
	}
}

func TestChainReaderServesABlockWithTheTransactionsItExecuted(t *testing.T) {
	blocks := blockstore.NewTestStore(t)
	receipts := evmonly.NewMemoryReceiptStore()
	txs := []*ethtypes.Transaction{transfer(0), transfer(1), transfer(2)}
	raw := [][]byte{encoded(txs[0]), encoded(txs[1]), encoded(txs[2])}
	executed := writeBlock(t, blocks, 1, raw...)
	finalized := writeBlock(t, blocks, 2, raw...)
	// Block 1 executed its third transaction, then its second, and not its first.
	storeReceipts(t, receipts, 1, storedReceipt(txs[2], 1, 0), storedReceipt(txs[1], 1, 1))
	reader := bootstrap.NewChainReader(blocks, receipts, nil)
	want := evmBlockOf(executed, raw[2], raw[1])

	byNumber, err := reader.BlockByNumber(t.Context(), utils.Some[int64](1))
	require.NoError(t, err)
	require.Equal(t, utils.Some(want), byNumber)
	latest, err := reader.BlockByNumber(t.Context(), utils.None[int64]())
	require.NoError(t, err)
	require.Equal(t, utils.Some(want), latest)
	byHash, err := reader.BlockByHash(t.Context(), want.Hash)
	require.NoError(t, err)
	require.Equal(t, utils.Some(want), byHash)

	future, err := reader.BlockByNumber(t.Context(), utils.Some[int64](2))
	require.NoError(t, err)
	require.False(t, future.IsPresent(), "a block above the head")
	futureByHash, err := reader.BlockByHash(t.Context(), common.Hash(finalized.Header().Hash()))
	require.NoError(t, err)
	require.False(t, futureByHash.IsPresent(), "a finalized block is not served until it is executed")
	unknown, err := reader.BlockByHash(t.Context(), common.Hash{0xee})
	require.NoError(t, err)
	require.False(t, unknown.IsPresent())
	for _, height := range []int64{-1, 0} {
		found, err := reader.BlockByNumber(t.Context(), utils.Some(height))
		require.ErrorIs(t, err, abevm.ErrPruned)
		require.False(t, found.IsPresent())
	}
}

func TestChainReaderLinksEachBlockToItsParent(t *testing.T) {
	blocks := blockstore.NewTestStore(t)
	receipts := evmonly.NewMemoryReceiptStore()
	writeLinkedBlocks(t, blocks, 2)
	storeReceipts(t, receipts, 1)
	storeReceipts(t, receipts, 2)
	reader := bootstrap.NewChainReader(blocks, receipts, nil)

	first, err := reader.BlockByNumber(t.Context(), utils.Some[int64](1))
	require.NoError(t, err)
	second, err := reader.BlockByNumber(t.Context(), utils.Some[int64](2))
	require.NoError(t, err)
	require.Equal(t, common.Hash{}, first.OrPanic("block 1").ParentHash)
	require.Equal(t, first.OrPanic("block 1").Hash, second.OrPanic("block 2").ParentHash)
}

func TestChainReaderServesABlockThatExecutedNoTransactions(t *testing.T) {
	blocks := blockstore.NewTestStore(t)
	receipts := evmonly.NewMemoryReceiptStore()
	block := writeBlock(t, blocks, 1, encoded(transfer(0)))
	storeReceipts(t, receipts, 1)

	found, err := bootstrap.NewChainReader(blocks, receipts, nil).BlockByNumber(t.Context(), utils.Some[int64](1))
	require.NoError(t, err)
	require.Equal(t, utils.Some(evmBlockOf(block)), found)
}

func TestChainReaderRefusesAReceiptItsBlockDoesNotCarry(t *testing.T) {
	blocks := blockstore.NewTestStore(t)
	receipts := evmonly.NewMemoryReceiptStore()
	writeBlock(t, blocks, 1, encoded(transfer(0)))
	storeReceipts(t, receipts, 1, storedReceipt(transfer(1), 1, 0))

	_, err := bootstrap.NewChainReader(blocks, receipts, nil).BlockByNumber(t.Context(), utils.Some[int64](1))
	require.ErrorContains(t, err, fmt.Sprintf("receipt transaction %s is missing from road block 1", transfer(1).Hash()))
}

// failingTxHashes is a receipt store whose reads of a block's transaction hashes fail with err.
type failingTxHashes struct {
	*evmonly.MemoryReceiptStore
	err error
}

func (s failingTxHashes) GetBlockTxHashes(int64) (utils.Option[[]common.Hash], error) {
	return utils.None[[]common.Hash](), s.err
}

func TestChainReaderReportsAReceiptStoreFailure(t *testing.T) {
	blocks := blockstore.NewTestStore(t)
	receipts := evmonly.NewMemoryReceiptStore()
	block := writeBlock(t, blocks, 1)
	storeReceipts(t, receipts, 1)
	failure := errors.New("receipt store failure")
	reader := bootstrap.NewChainReader(blocks, failingTxHashes{MemoryReceiptStore: receipts, err: failure}, nil)

	_, err := reader.BlockByNumber(t.Context(), utils.Some[int64](1))
	require.ErrorIs(t, err, failure)
	_, err = reader.BlockByHash(t.Context(), common.Hash(block.Header().Hash()))
	require.ErrorIs(t, err, failure)
}

func TestChainReaderReportsABlockItsStoresNoLongerHold(t *testing.T) {
	t.Run("pruned receipts", func(t *testing.T) {
		blocks := blockstore.NewTestStore(t)
		receipts := evmonly.NewMemoryReceiptStore()
		block := writeBlock(t, blocks, 1)
		writeBlock(t, blocks, 2)
		storeReceipts(t, receipts, 1)
		storeReceipts(t, receipts, 2)
		require.NoError(t, receipts.PruneHistory(2))
		reader := bootstrap.NewChainReader(blocks, receipts, nil)

		_, err := reader.BlockByNumber(t.Context(), utils.Some[int64](1))
		var pruned *abevm.PrunedError
		require.ErrorAs(t, err, &pruned)
		require.Equal(t, int64(1), pruned.Height)
		_, err = reader.BlockByHash(t.Context(), common.Hash(block.Header().Hash()))
		require.ErrorIs(t, err, abevm.ErrPruned)
	})
	t.Run("pruned block", func(t *testing.T) {
		blocks := blockstore.NewTestStore(t)
		receipts := evmonly.NewMemoryReceiptStore()
		// The block store starts at block 2, as it does once it has pruned block 1.
		writeBlock(t, blocks, 2)
		storeReceipts(t, receipts, 1)
		storeReceipts(t, receipts, 2)

		_, err := bootstrap.NewChainReader(blocks, receipts, nil).BlockByNumber(t.Context(), utils.Some[int64](1))
		var pruned *abevm.PrunedError
		require.ErrorAs(t, err, &pruned)
		require.Equal(t, int64(1), pruned.Height)
	})
}

func TestChainReaderReadsTheBlocksThisNodeNoLongerHoldsFromTheArchive(t *testing.T) {
	raw := encoded(transfer(7))
	blocks := blockstore.NewTestStore(t)
	receipts := evmonly.NewMemoryReceiptStore()
	block := writeBlock(t, blocks, 1, raw)
	writeBlock(t, blocks, 2)
	// The node has executed blocks 1 and 2, and no block after them.
	storeReceipts(t, receipts, 1, storedReceipt(transfer(7), 1, 0))
	storeReceipts(t, receipts, 2)
	hash := common.Hash(block.Header().Hash())
	archived := &archive.Block{Number: 1, Hash: hash, ParentHash: common.Hash{0xa0}, UnixNano: 1_700_000_000_123_456_789,
		GasUsed: 21_000, BaseFee: big.NewInt(7), Txs: [][]byte{raw}}
	// The archive holds block 3 as well, as it does when a restarted node executes again blocks it holds.
	ahead := &archive.Block{Number: 3, Hash: common.Hash{0xa3}, BaseFee: new(big.Int)}
	history := &testArchive{blocks: []*archive.Block{archived, ahead}}
	reader := bootstrap.NewChainReader(blocks, receipts, history)

	held, err := reader.BlockByNumber(t.Context(), utils.Some[int64](1))
	require.NoError(t, err)
	require.Equal(t, utils.Some(evmBlockOf(block, raw)), held)
	future, err := reader.BlockByNumber(t.Context(), utils.Some[int64](3))
	require.NoError(t, err)
	require.False(t, future.IsPresent())
	_, err = reader.BlockByNumber(t.Context(), utils.Some[int64](0))
	require.ErrorIs(t, err, abevm.ErrPruned)
	require.Zero(t, history.reads, "held, future and non-positive heights are not read from the archive")

	// The node no longer holds block 1.
	require.NoError(t, receipts.PruneHistory(2))
	want := &abevm.EvmBlock{
		ParentHash: archived.ParentHash,
		Hash:       hash,
		Height:     1,
		Time:       time.Unix(0, 1_700_000_000_123_456_789),
		Execution:  utils.Some(abevm.BlockExecution{BaseFee: big.NewInt(7), GasUsed: 21_000}),
		Txs:        []abevm.RawTx{raw},
	}
	byNumber, err := reader.BlockByNumber(t.Context(), utils.Some[int64](1))
	require.NoError(t, err)
	require.Equal(t, utils.Some(want), byNumber)
	byHash, err := reader.BlockByHash(t.Context(), hash)
	require.NoError(t, err)
	require.Equal(t, utils.Some(want), byHash)

	unknown, err := reader.BlockByHash(t.Context(), common.Hash{0xee})
	require.NoError(t, err)
	require.False(t, unknown.IsPresent(), "a hash neither holds")
	aboveHead, err := reader.BlockByHash(t.Context(), ahead.Hash)
	require.NoError(t, err)
	require.False(t, aboveHead.IsPresent(), "an archived block above the node's head")

	history.blocks = nil
	_, err = reader.BlockByNumber(t.Context(), utils.Some[int64](1))
	require.ErrorIs(t, err, abevm.ErrPruned, "a block neither holds")
	_, err = reader.BlockByHash(t.Context(), hash)
	require.ErrorIs(t, err, abevm.ErrPruned, "a block by hash neither holds")

	history.err = errors.New("archive unreachable")
	_, err = reader.BlockByNumber(t.Context(), utils.Some[int64](1))
	require.ErrorIs(t, err, history.err)
	require.NotErrorIs(t, err, abevm.ErrPruned, "a failed archive read is not reported as pruned")
	_, err = reader.BlockByHash(t.Context(), common.Hash{0xee})
	require.ErrorIs(t, err, history.err)

	// A read cut short by the request can fail with a connection error rather than the request's own.
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = reader.BlockByNumber(cancelled, utils.Some[int64](1))
	require.ErrorIs(t, err, context.Canceled)
}

func TestChainReaderBlockHeaders(t *testing.T) {
	blocks := blockstore.NewTestStore(t)
	receipts := evmonly.NewMemoryReceiptStore()
	block1 := writeBlock(t, blocks, 1)
	block2 := writeBlock(t, blocks, 2)
	storeReceipts(t, receipts, 1)

	want1 := abevm.EvmBlockHeader{
		ParentHash: common.Hash(block1.Header().ParentHash().Or(types.RoadBlockHeaderHash{})),
		Hash:       common.Hash(block1.Header().Hash()),
		Height:     1,
		Time:       block1.Header().Timestamp().UTC(),
	}
	reader := bootstrap.NewChainReader(blocks, receipts, nil)

	byNumber, err := reader.BlockHeaderByNumber(t.Context(), utils.Some[int64](1))
	require.NoError(t, err)
	require.Equal(t, utils.Some(want1), byNumber)

	latest, err := reader.BlockHeaderByNumber(t.Context(), utils.None[int64]())
	require.NoError(t, err)
	require.Equal(t, utils.Some(want1), latest)

	byHash, err := reader.BlockHeaderByHash(t.Context(), want1.Hash)
	require.NoError(t, err)
	require.Equal(t, utils.Some(want1), byHash)

	aboveHead, err := reader.BlockHeaderByNumber(t.Context(), utils.Some[int64](2))
	require.NoError(t, err)
	require.False(t, aboveHead.IsPresent())

	aboveHeadByHash, err := reader.BlockHeaderByHash(t.Context(), common.Hash(block2.Header().Hash()))
	require.NoError(t, err)
	require.False(t, aboveHeadByHash.IsPresent())

	unknown, err := reader.BlockHeaderByHash(t.Context(), common.Hash{0xee})
	require.NoError(t, err)
	require.False(t, unknown.IsPresent())

	_, err = reader.BlockHeaderByNumber(t.Context(), utils.Some[int64](0))
	require.ErrorIs(t, err, abevm.ErrPruned)

	// Prune block 1's receipts and verify archive fallback serves its header.
	storeReceipts(t, receipts, 2)
	require.NoError(t, receipts.PruneHistory(2))

	_, err = reader.BlockHeaderByNumber(t.Context(), utils.Some[int64](1))
	require.ErrorIs(t, err, abevm.ErrPruned)
	_, err = reader.BlockHeaderByHash(t.Context(), want1.Hash)
	require.ErrorIs(t, err, abevm.ErrPruned)

	history := &testArchive{blocks: []*archive.Block{{
		Number:     1,
		Hash:       want1.Hash,
		ParentHash: want1.ParentHash,
		UnixNano:   uint64(want1.Time.UnixNano()), //nolint:gosec // test timestamp is positive.
	}}}
	withArchive := bootstrap.NewChainReader(blocks, receipts, history)

	wantArchived := want1
	wantArchived.Time = time.Unix(0, want1.Time.UnixNano())

	archivedByNum, err := withArchive.BlockHeaderByNumber(t.Context(), utils.Some[int64](1))
	require.NoError(t, err)
	require.Equal(t, utils.Some(wantArchived), archivedByNum)

	archivedByHash, err := withArchive.BlockHeaderByHash(t.Context(), want1.Hash)
	require.NoError(t, err)
	require.Equal(t, utils.Some(wantArchived), archivedByHash)
}

func TestChainReaderWaitsForABlockToBeExecuted(t *testing.T) {
	blocks := blockstore.NewTestStore(t)
	receipts := evmonly.NewMemoryReceiptStore()
	writeBlock(t, blocks, 1)
	block := writeBlock(t, blocks, 2)
	storeReceipts(t, receipts, 1)
	reader := bootstrap.NewChainReader(blocks, receipts, nil)

	waiting, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	_, err := reader.EvmWaitForBlock(waiting, 2)
	require.ErrorIs(t, err, context.DeadlineExceeded, "block 2 is not executed")

	type result struct {
		block *abevm.EvmBlock
		err   error
	}
	done := make(chan result, 1)
	go func() {
		block, err := reader.EvmWaitForBlock(t.Context(), 2)
		done <- result{block, err}
	}()
	storeReceipts(t, receipts, 2)
	got := <-done
	require.NoError(t, got.err)
	require.Equal(t, evmBlockOf(block), got.block)

	_, err = reader.EvmWaitForBlock(t.Context(), -1)
	require.ErrorIs(t, err, abevm.ErrPruned)
}

// txFixture is a node that has executed block 1, which carries held, and no block after it. Its archive holds held
// under another block hash, and also pruned, in block 1, and ahead, in block 2.
type txFixture struct {
	reader   *bootstrap.ChainReader
	blocks   *blockstore.Store
	receipts *evmonly.MemoryReceiptStore
	archive  *testArchive
	block    *atypes.RoadBlock
	held     *ethtypes.Transaction
	pruned   *ethtypes.Transaction
	ahead    *ethtypes.Transaction
}

func newTxFixture(t *testing.T) *txFixture {
	f := &txFixture{
		blocks:   blockstore.NewTestStore(t),
		receipts: evmonly.NewMemoryReceiptStore(),
		archive:  &testArchive{},
		held:     transfer(1),
		pruned:   transfer(3),
		ahead:    transfer(4),
	}
	f.block = writeBlock(t, f.blocks, 1, encoded(f.held))
	storeReceipts(t, f.receipts, 1, storedReceipt(f.held, 1, 0))
	archiveTx(f.archive, f.held, 1, archivedBlockHash, 0)
	archiveTx(f.archive, f.pruned, 1, archivedBlockHash, 2)
	archiveTx(f.archive, f.ahead, 2, common.Hash{0xa2}, 0)
	f.reader = bootstrap.NewChainReader(f.blocks, f.receipts, f.archive)
	return f
}

// blockHash returns the hash of the block the fixture's node holds.
func (f *txFixture) blockHash() common.Hash { return common.Hash(f.block.Header().Hash()) }

// lookup reads a transaction by hash through reader, reduced to the hash of the block it reports holding it.
type lookup func(ctx context.Context, reader *bootstrap.ChainReader, hash common.Hash) (utils.Option[common.Hash], error)

// lookups are the reader's reads of a transaction by hash, which answer from the same source.
var lookups = map[string]lookup{
	"TransactionByHash": func(ctx context.Context, reader *bootstrap.ChainReader, hash common.Hash) (utils.Option[common.Hash], error) {
		found, err := reader.TransactionByHash(ctx, hash)
		return found.Map(func(tx *receipttypes.Transaction) common.Hash { return tx.BlockHash }), err
	},
	"TransactionReceipt": func(ctx context.Context, reader *bootstrap.ChainReader, hash common.Hash) (utils.Option[common.Hash], error) {
		found, err := reader.TransactionReceipt(ctx, hash)
		return found.Map(func(receipt *receipttypes.Receipt) common.Hash { return receipt.BlockHash }), err
	},
}

func TestTransactionLookupsReadTheReceiptStoreBeforeTheArchive(t *testing.T) {
	for name, lookup := range lookups {
		t.Run(name, func(t *testing.T) {
			f := newTxFixture(t)

			got, err := lookup(t.Context(), f.reader, f.held.Hash())
			require.NoError(t, err)
			require.Equal(t, utils.Some(f.blockHash()), got, "the node's block hash, not the archive's")
			require.Zero(t, f.archive.reads)
		})
	}
}

func TestTransactionLookupsReadTheArchiveForWhatTheReceiptStoreLacks(t *testing.T) {
	for name, lookup := range lookups {
		t.Run(name, func(t *testing.T) {
			f := newTxFixture(t)

			got, err := lookup(t.Context(), f.reader, f.pruned.Hash())
			require.NoError(t, err)
			require.Equal(t, utils.Some(archivedBlockHash), got)

			got, err = lookup(t.Context(), f.reader, f.ahead.Hash())
			require.NoError(t, err)
			require.False(t, got.IsPresent(), "an archived block above the head is not found")

			got, err = lookup(t.Context(), f.reader, common.Hash{0xee})
			require.NoError(t, err)
			require.False(t, got.IsPresent(), "a transaction neither holds is not found")

			withoutArchive := bootstrap.NewChainReader(f.blocks, f.receipts, nil)
			got, err = lookup(t.Context(), withoutArchive, f.pruned.Hash())
			require.NoError(t, err)
			require.False(t, got.IsPresent(), "a node without an archive finds only what its store holds")
		})
	}
}

func TestTransactionLookupsReportFailures(t *testing.T) {
	for name, lookup := range lookups {
		t.Run(name, func(t *testing.T) {
			f := newTxFixture(t)
			// The node holds the receipt of a transaction of block 2, and neither it nor the archive holds block 2.
			late := transfer(2)
			storeReceipts(t, f.receipts, 2, storedReceipt(late, 2, 0))
			_, err := lookup(t.Context(), f.reader, late.Hash())
			require.ErrorIs(t, err, abevm.ErrPruned)
			require.ErrorContains(t, err, "read receipt block 2: ")

			boom := errors.New("connection refused")
			f.archive.err = boom
			_, err = lookup(t.Context(), f.reader, f.pruned.Hash())
			require.ErrorIs(t, err, boom)
			require.ErrorContains(t, err, "from history")
		})
	}
}

func TestTransactionLookupsReportARequestsCancellation(t *testing.T) {
	for name, lookup := range lookups {
		t.Run(name, func(t *testing.T) {
			f := newTxFixture(t)
			// A cancelled read can fail in the client as a connection error rather than the request's own.
			f.archive.err = errors.New("write: connection reset by peer")
			cancelled, cancel := context.WithCancel(t.Context())
			cancel()

			_, err := lookup(cancelled, f.reader, f.pruned.Hash())
			require.ErrorIs(t, err, context.Canceled)
		})
	}
}

func TestTransactionByHashReportsTheTransactionsPlaceInTheChain(t *testing.T) {
	f := newTxFixture(t)
	for _, tc := range []struct {
		name string
		tx   *ethtypes.Transaction
		want receipttypes.Transaction
	}{
		{"stored", f.held, receipttypes.Transaction{Sender: testSender, Index: 0, BlockNumber: 1, BlockHash: f.blockHash(),
			BlockTime: blockTime(f.block)}},
		{"archived", f.pruned, receipttypes.Transaction{Sender: testSender, Index: 2, BlockNumber: 1,
			BlockHash: archivedBlockHash, BlockTime: archivedBlockTime}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			found, err := f.reader.TransactionByHash(t.Context(), tc.tx.Hash())
			require.NoError(t, err)
			got, ok := found.Get()
			require.True(t, ok)
			require.Equal(t, tc.tx.Hash(), got.Tx.Hash())
			tc.want.Tx = got.Tx
			require.Equal(t, tc.want, *got)
		})
	}
}

func TestTransactionByHashRefusesAReceiptItsBlockDoesNotHold(t *testing.T) {
	blocks := blockstore.NewTestStore(t)
	receipts := evmonly.NewMemoryReceiptStore()
	held := transfer(1)
	writeBlock(t, blocks, 1, encoded(held))
	storeReceipts(t, receipts, 1, storedReceipt(held, 1, 5))

	_, err := bootstrap.NewChainReader(blocks, receipts, nil).TransactionByHash(t.Context(), held.Hash())
	require.EqualError(t, err, "receipt transaction index 5 exceeds block 1 transaction count 1")
}

func TestTransactionByHashRefusesUndecodableBytes(t *testing.T) {
	blocks := blockstore.NewTestStore(t)
	receipts := evmonly.NewMemoryReceiptStore()
	raw := []byte("not-an-rlp-tx")
	hash := crypto.Keccak256Hash(raw)
	writeBlock(t, blocks, 1, raw)
	storeReceipts(t, receipts, 1, &evmtypes.Receipt{TxHashHex: hash.Hex(), BlockNumber: 1})

	_, err := bootstrap.NewChainReader(blocks, receipts, nil).TransactionByHash(t.Context(), hash)
	require.ErrorContains(t, err, "decode transaction at block 1 index 0")
}

func TestTransactionReceiptReturnsTheReceiptAsItsSourceHoldsIt(t *testing.T) {
	f := newTxFixture(t)

	found, err := f.reader.TransactionReceipt(t.Context(), f.held.Hash())
	require.NoError(t, err)
	want, err := f.receipts.GetReceipt(sdk.Context{}.WithContext(t.Context()), f.held.Hash())
	require.NoError(t, err)
	require.Equal(t, utils.Some(&receipttypes.Receipt{Receipt: want, BlockHash: f.blockHash()}), found)

	found, err = f.reader.TransactionReceipt(t.Context(), f.pruned.Hash())
	require.NoError(t, err)
	archived := bootstrap.StoreReceipt(f.archive.receipts[f.pruned.Hash()])
	require.Equal(t, utils.Some(&receipttypes.Receipt{Receipt: archived, BlockHash: archivedBlockHash}), found)
}

// newBlockReceiptsFixture returns a reader whose receipt store holds block 3, its head, and whose archive holds
// blocks 1 and 4, with one receipt each.
func newBlockReceiptsFixture(t *testing.T) (*bootstrap.ChainReader, *testArchive) {
	t.Helper()
	receipts := evmonly.NewMemoryReceiptStore()
	storeReceipts(t, receipts, 3, storedReceipt(transfer(3), 3, 0))
	history := &testArchive{}
	archiveTx(history, transfer(1), 1, archivedBlockHash, 0)
	archiveTx(history, transfer(4), 4, common.Hash{0xa4}, 0)
	return logReader(t, receipts, history), history
}

func TestGetBlockReceiptsReadsTheReceiptStoreBeforeTheArchive(t *testing.T) {
	reader, history := newBlockReceiptsFixture(t)

	found, err := reader.GetBlockReceipts(t.Context(), 3)
	require.NoError(t, err)
	require.Equal(t, []common.Hash{transfer(3).Hash()}, recordHashes(found.OrPanic("block 3")))
	require.Zero(t, history.reads)
}

func TestGetBlockReceiptsReadsTheArchiveForTheBlocksTheReceiptStoreDoesNotHold(t *testing.T) {
	reader, history := newBlockReceiptsFixture(t)

	found, err := reader.GetBlockReceipts(t.Context(), 1)
	require.NoError(t, err)
	archived := history.receipts[transfer(1).Hash()]
	require.Equal(t, utils.Some([]receipttypes.ReceiptRecord{{TxHash: transfer(1).Hash(), Receipt: bootstrap.StoreReceipt(archived)}}), found)

	found, err = reader.GetBlockReceipts(t.Context(), 2)
	require.NoError(t, err)
	require.False(t, found.IsPresent(), "a block neither holds")

	reads := history.reads
	found, err = reader.GetBlockReceipts(t.Context(), 4)
	require.NoError(t, err)
	require.False(t, found.IsPresent(), "an archived block above the head")
	require.Equal(t, reads, history.reads, "a block above the head is not read from the archive")
}

func TestGetBlockReceiptsReportsArchiveFailures(t *testing.T) {
	reader, history := newBlockReceiptsFixture(t)
	history.err = errors.New("archive down")

	_, err := reader.GetBlockReceipts(t.Context(), 1)
	require.ErrorIs(t, err, history.err)
	require.ErrorContains(t, err, "read the receipts of block 1 from the archive")

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = reader.GetBlockReceipts(ctx, 1)
	require.ErrorIs(t, err, context.Canceled, "a cancelled request reports its own error")
}

// recordHashes returns the transaction hashes of records.
func recordHashes(records []receipttypes.ReceiptRecord) []common.Hash {
	hashes := make([]common.Hash, len(records))
	for i, record := range records {
		hashes[i] = record.TxHash
	}
	return hashes
}

var (
	contractA = common.Address{0xaa}
	contractB = common.Address{0xbb}
	everyLog  = filters.FilterCriteria{}
)

// logFloor is the lowest block the log fixture's receipt store holds.
const logFloor = 6

// emittingReceipt returns the receipt of a transaction of block number that emitted one log from each of addresses.
func emittingReceipt(number uint64, addresses ...common.Address) *evmtypes.Receipt {
	logs := make([]*evmtypes.Log, len(addresses))
	for i, address := range addresses {
		logs[i] = &evmtypes.Log{Address: address.Hex(), Index: uint32(i)} //nolint:gosec // small
	}
	return &evmtypes.Receipt{TxHashHex: transfer(number).Hash().Hex(), BlockNumber: number, Logs: logs}
}

// archivedLog returns the log at index of block number the archive holds, emitted by address.
func archivedLog(number uint64, index uint, address common.Address) *ethtypes.Log {
	return &ethtypes.Log{Address: address, BlockNumber: number, BlockHash: common.Hash{0xa0, byte(number)}, Index: index}
}

// logReader returns a reader of the logs receipts holds that reads history for the rest.
func logReader(t *testing.T, receipts receiptdb.GigaReceiptStore, history archive.ArchivalReader) *bootstrap.ChainReader {
	return bootstrap.NewChainReader(blockstore.NewTestStore(t), receipts, history)
}

// newLogFixture returns a reader whose receipt store holds blocks logFloor through 9, with a log from contractA in
// blocks 6 and 8 and one from contractB in block 8, and whose archive holds blocks 1 through head, with a log from
// contractA in blocks 3 and 5 and one from contractB in block 3.
func newLogFixture(t *testing.T, head uint64) (*bootstrap.ChainReader, *evmonly.MemoryReceiptStore, *testArchive) {
	t.Helper()
	store := evmonly.NewMemoryReceiptStore()
	storeReceipts(t, store, 3, emittingReceipt(3, contractA))
	storeReceipts(t, store, 6, emittingReceipt(6, contractA))
	storeReceipts(t, store, 8, emittingReceipt(8, contractA, contractB))
	require.NoError(t, store.SetLatestVersion(9))
	require.NoError(t, store.SetEarliestVersion(logFloor))
	archived := &testArchive{first: 1, head: head, logs: []*ethtypes.Log{
		archivedLog(3, 0, contractA), archivedLog(3, 1, contractB), archivedLog(5, 0, contractA),
	}}
	return logReader(t, store, archived), store, archived
}

// blocksOf returns the block number of each of logs.
func blocksOf(logs []*ethtypes.Log) []uint64 {
	numbers := make([]uint64, len(logs))
	for i, lg := range logs {
		numbers[i] = lg.BlockNumber
	}
	return numbers
}

func TestFilterLogsReadsTheReceiptStoreAtAndAboveItsFloor(t *testing.T) {
	reader, _, archived := newLogFixture(t, 9)

	got, err := reader.FilterLogs(t.Context(), logFloor, 9, everyLog, nil)
	require.NoError(t, err)
	require.Equal(t, []uint64{6, 8, 8}, blocksOf(got))
	require.Zero(t, archived.reads)
}

func TestFilterLogsReadsAStoreThatHasPrunedNothingWhole(t *testing.T) {
	store := evmonly.NewMemoryReceiptStore()
	storeReceipts(t, store, 1, emittingReceipt(1, contractA))
	archived := &testArchive{first: 1, head: 9}

	got, err := logReader(t, store, archived).FilterLogs(t.Context(), 1, 9, everyLog, nil)
	require.NoError(t, err)
	require.Equal(t, []uint64{1}, blocksOf(got))
	require.Zero(t, archived.reads)
}

func TestFilterLogsReadsARangeBelowTheFloorFromTheArchive(t *testing.T) {
	reader, _, archived := newLogFixture(t, 9)

	got, err := reader.FilterLogs(t.Context(), 1, 5, filters.FilterCriteria{Addresses: []common.Address{contractA}}, nil)
	require.NoError(t, err)
	require.Equal(t, []*ethtypes.Log{archivedLog(3, 0, contractA), archivedLog(5, 0, contractA)}, got,
		"the archive's logs, as it holds them, that the criteria match")
	require.Equal(t, 1, archived.reads)
}

func TestFilterLogsSplitsARangeAtTheArchivesHead(t *testing.T) {
	reader, _, _ := newLogFixture(t, logFloor-1)

	got, err := reader.FilterLogs(t.Context(), 1, 9, everyLog, nil)
	require.NoError(t, err)
	require.Equal(t, []uint64{3, 3, 5, 6, 8, 8}, blocksOf(got), "the archive's blocks, then the receipt store's")
}

func TestFilterLogsPrefersRetainedBlocksInAnOverlap(t *testing.T) {
	reader, _, archived := newLogFixture(t, 9)
	archived.logs = append(archived.logs, archivedLog(6, 0, contractB))
	got, err := reader.FilterLogs(t.Context(), 5, 9, everyLog, nil)
	require.NoError(t, err)
	require.Equal(t, []uint64{5, 6, 8, 8}, blocksOf(got))
	require.Equal(t, contractA, got[1].Address)
}

func TestFilterLogsRejectsAMissingPrefixBeforeReading(t *testing.T) {
	reader, _, archived := newLogFixture(t, 9)
	archived.first = 3
	for _, end := range []uint64{2, 5, 9} {
		got, err := reader.FilterLogs(t.Context(), 1, end, everyLog, nil)
		require.ErrorIs(t, err, receiptdb.ErrLogRangePruned)
		require.Nil(t, got)
	}
	require.Zero(t, archived.reads)
}

func TestFilterLogsRefusesABlockNeitherSourceHolds(t *testing.T) {
	reader, store, _ := newLogFixture(t, 3)

	_, err := reader.FilterLogs(t.Context(), 1, 9, everyLog, nil)
	require.ErrorIs(t, err, receiptdb.ErrLogRangeNotIndexed)
	require.EqualError(t, err, "eth_getLogs block is not yet indexed: blocks 4 through 5 are neither archived nor retained")

	got, err := reader.FilterLogs(t.Context(), 1, 3, everyLog, nil)
	require.NoError(t, err, "a range the archive holds in full is still read")
	require.Equal(t, []uint64{3, 3}, blocksOf(got))

	_, err = logReader(t, store, nil).FilterLogs(t.Context(), 1, 9, everyLog, nil)
	require.ErrorIs(t, err, receiptdb.ErrLogRangePruned)
	require.EqualError(t, err, "eth_getLogs block is pruned: block 1; earliest available block is 6")
}

// pruningReceiptStore prunes the store through pruneTo the moment FilterLogs is called, after the caller resolved
// the range.
type pruningReceiptStore struct {
	*evmonly.MemoryReceiptStore
	pruneTo uint64
}

func (s pruningReceiptStore) FilterLogs(
	ctx sdk.Context,
	fromBlock, toBlock uint64,
	crit filters.FilterCriteria,
	budget *logfilter.LogBudget,
) ([]*ethtypes.Log, error) {
	if err := s.PruneHistory(s.pruneTo); err != nil {
		return nil, err
	}
	return s.MemoryReceiptStore.FilterLogs(ctx, fromBlock, toBlock, crit, budget)
}

func TestFilterLogsRefusesARangePrunedDuringTheRead(t *testing.T) {
	store := evmonly.NewMemoryReceiptStore()
	storeReceipts(t, store, 5, emittingReceipt(5, contractA))
	storeReceipts(t, store, 8, emittingReceipt(8, contractA))
	reader := logReader(t, pruningReceiptStore{MemoryReceiptStore: store, pruneTo: 7}, nil)

	_, err := reader.FilterLogs(t.Context(), 5, 9, everyLog, nil)
	require.ErrorIs(t, err, receiptdb.ErrLogRangePruned)

	got, err := reader.FilterLogs(t.Context(), 7, 9, everyLog, nil)
	require.NoError(t, err)
	require.Equal(t, []uint64{8}, blocksOf(got))
}

func TestFilterLogsChargesOneBudgetAcrossBothSources(t *testing.T) {
	reader, _, _ := newLogFixture(t, logFloor-1)

	// The archive's three logs fit; the receipt store's three overrun the budget.
	_, err := reader.FilterLogs(t.Context(), 1, 9, everyLog, logfilter.NewLogBudget(5, logfilter.DefaultMaxLogBytes))
	require.ErrorIs(t, err, logfilter.ErrTooManyLogs)
	require.ErrorContains(t, err, "filter logs: ")

	got, err := reader.FilterLogs(t.Context(), 1, 9, everyLog, logfilter.NewLogBudget(6, logfilter.DefaultMaxLogBytes))
	require.NoError(t, err)
	require.Len(t, got, 6)
}

func TestFilterLogsReportsAnArchiveOverrunAsTheReceiptStoreDoes(t *testing.T) {
	reader, _, _ := newLogFixture(t, 9)

	_, err := reader.FilterLogs(t.Context(), 1, 5, everyLog, logfilter.NewLogBudget(1, logfilter.DefaultMaxLogBytes))
	require.ErrorIs(t, err, logfilter.ErrTooManyLogs)
	require.EqualError(t, err, "filter logs: "+logfilter.NewTooManyLogsError(1).Error())
}

func TestFilterLogsReportsArchiveFailures(t *testing.T) {
	reader, _, archived := newLogFixture(t, 9)
	boom := errors.New("write: connection reset by peer")
	archived.err = boom

	_, err := reader.FilterLogs(t.Context(), 1, 5, everyLog, nil)
	require.ErrorIs(t, err, boom)
	require.EqualError(t, err, "filter logs from the archive: write: connection reset by peer")

	// A cancelled scan can fail in the client as a connection error rather than the request's own.
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = reader.FilterLogs(cancelled, 1, 5, everyLog, nil)
	require.ErrorIs(t, err, context.Canceled)
}

func TestEarliestBlock(t *testing.T) {
	for _, tc := range []struct {
		name   string
		source archive.ArchivalReader
		want   uint64
	}{
		{"without an archive", nil, logFloor},
		{"an archive that starts below the floor", &testArchive{first: 2, head: 2}, 2},
		{"an archive that starts at the floor", &testArchive{first: logFloor}, logFloor},
		{"an archive that starts above the floor", &testArchive{first: logFloor + 1}, logFloor},
		{"an archive that recorded no start", &testArchive{first: 0}, logFloor},
		{"an empty archive", &testArchive{first: 2, head: 1}, logFloor},
		{"an unreachable archive retains its start", &testArchive{first: 2, head: 3, err: errors.New("connection refused")}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, store, _ := newLogFixture(t, 9)
			require.Equal(t, tc.want, logReader(t, store, tc.source).EarliestBlock(t.Context()))
		})
	}
}

func TestEarliestBlockOfAStoreThatHasPrunedNothing(t *testing.T) {
	reader := logReader(t, evmonly.NewMemoryReceiptStore(), &testArchive{first: 2})
	require.Zero(t, reader.EarliestBlock(t.Context()), "every block the store holds is read from the store")
}

func TestEarliestBlockSurvivesACancelledRequest(t *testing.T) {
	reader, _, _ := newLogFixture(t, 9)
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()

	require.Equal(t, uint64(1), reader.EarliestBlock(cancelled), "the read is not bound to the request")
}

// localStats is a receipt store holding block stats, answering a read of any other block with notFound.
type localStats struct {
	receiptdb.GigaReceiptStore
	stats    map[uint64]receipttypes.BlockStats
	notFound error
}

func (s *localStats) GetBlockStats(_ sdk.Context, n uint64) (receipttypes.BlockStats, error) {
	if stats, ok := s.stats[n]; ok {
		return stats, nil
	}
	return receipttypes.BlockStats{}, s.notFound
}

func TestBlockStatsRangeReadsOnlyThePrunedPrefix(t *testing.T) {
	store := evmonly.NewMemoryReceiptStore()
	storeReceipts(t, store, 1025)
	require.NoError(t, store.SetEarliestVersion(1025))
	history := &testArchive{first: 1, head: 1025}
	for n := uint64(1); n <= history.head; n++ {
		history.blocks = append(history.blocks, &archive.Block{Number: n, BaseFee: big.NewInt(7)})
	}
	archiveTx(history, transfer(1), 1024, common.Hash{1}, 0)
	archiveTx(history, transfer(2), 1025, common.Hash{2}, 0)
	reader := logReader(t, store, history)

	rows, err := reader.BlockStatsRange(t.Context(), 1, 1025, []float64{42}, big.NewInt(1))
	require.NoError(t, err)
	require.Len(t, rows, 1025)
	require.Equal(t, 1, history.reads, "the archived range is one read")
	reward, ok := rows[1024].RewardAt(42)
	require.True(t, ok)
	require.Equal(t, uint64(2), reward)
	require.Zero(t, rows[1025].TxCount, "the retained block wins in the overlap")

	history.err = errors.New("unavailable")
	_, err = reader.BlockStatsRange(t.Context(), 1025, 1025, nil, nil)
	require.NoError(t, err)
	rows, err = reader.BlockStatsRange(t.Context(), 1024, 1025, nil, nil)
	require.ErrorIs(t, err, history.err)
	require.Nil(t, rows)
}

func TestGetBlockStatsReadsTheArchiveForTheStatsTheReceiptStoreDoesNotHold(t *testing.T) {
	local := &localStats{
		stats:    map[uint64]receipttypes.BlockStats{9: {TotalGasUsed: 1}},
		notFound: receiptdb.ErrNotFound,
	}
	history := &testArchive{blocks: []*archive.Block{
		{Number: 5, GasUsed: 21_000, BaseFee: big.NewInt(7)},
		{Number: 6, BaseFee: big.NewInt(7)},
	}}
	// The archived transaction paid 9 a unit of gas against a base fee of 7.
	archiveTx(history, transfer(1), 5, common.Hash{0xa5}, 0)
	reader := logReader(t, local, history)

	stats, err := reader.GetBlockStats(t.Context(), 9)
	require.NoError(t, err)
	require.Equal(t, receipttypes.BlockStats{TotalGasUsed: 1}, stats)
	require.Zero(t, history.reads, "what the receipt store holds is not read from the archive")

	stats, err = reader.GetBlockStats(t.Context(), 5)
	require.NoError(t, err)
	require.Equal(t, uint64(21_000), stats.TotalGasUsed)
	require.Equal(t, uint32(1), stats.TxCount)
	require.Equal(t, uint64(21_000), stats.RewardGasUsed)
	require.Equal(t, big.NewInt(7), stats.BaseFee)
	for _, p := range receiptmetrics.DefaultRewardPercentiles {
		reward, ok := stats.RewardAt(p)
		require.True(t, ok, "percentile %v", p)
		require.Equal(t, uint64(2), reward, "percentile %v", p)
	}
	stats, err = reader.GetBlockStats(t.Context(), 6)
	require.NoError(t, err)
	require.Equal(t, receipttypes.BlockStats{BaseFee: big.NewInt(7)}, stats, "a block that executed no transactions")
	_, err = reader.GetBlockStats(t.Context(), 4)
	require.ErrorIs(t, err, receiptdb.ErrNotFound, "a block neither holds")

	_, err = logReader(t, local, nil).GetBlockStats(t.Context(), 5)
	require.ErrorIs(t, err, receiptdb.ErrNotFound, "a node without an archive")
}

func TestGetBlockStatsReadsTheArchiveOnlyForTheStatsTheReceiptStoreDoesNotRetain(t *testing.T) {
	failure := errors.New("receipt store failed")
	history := &testArchive{}
	for _, err := range []error{failure, receiptdb.ErrBlockStatsNotSupported} {
		_, gotErr := logReader(t, &localStats{notFound: err}, history).GetBlockStats(t.Context(), 1)
		require.ErrorIs(t, gotErr, err)
	}
	require.Zero(t, history.reads)
}

func TestGetBlockStatsReportsAnArchiveFailure(t *testing.T) {
	history := &testArchive{err: errors.New("archive unreachable")}
	reader := logReader(t, &localStats{notFound: receiptdb.ErrNotFound}, history)

	_, err := reader.GetBlockStats(t.Context(), 1)
	require.ErrorIs(t, err, history.err)
	require.NotErrorIs(t, err, receiptdb.ErrNotFound)

	ended, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = reader.GetBlockStats(ended, 1)
	require.ErrorIs(t, err, context.Canceled, "a read the request ended reports the request's end")
}
