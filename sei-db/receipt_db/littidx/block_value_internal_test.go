package littidx

import (
	"context"
	"errors"
	"testing"

	"github.com/holiman/uint256"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"

	"github.com/ethereum/go-ethereum/common"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/litt"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/stretchr/testify/require"
)

// iteratorRefusingTable fails any attempt to open a LittDB iterator.
type iteratorRefusingTable struct {
	litt.Table
}

func (iteratorRefusingTable) Iterator(bool) (litt.Iterator, error) {
	return nil, errors.New("a LittDB iterator must not be opened")
}

func (iteratorRefusingTable) IteratorAt([]byte, bool) (litt.Iterator, bool, error) {
	return nil, false, errors.New("a LittDB iterator must not be opened")
}

// absentValuesTable reports every key as absent.
type absentValuesTable struct {
	litt.Table
}

func (absentValuesTable) Get([]byte) ([]byte, bool, error) {
	return nil, false, nil
}

func testBlockReceipts(count int) []blockReceipt {
	receipts := make([]blockReceipt, count)
	for i := range receipts {
		record := make([]byte, 1+i*7)
		for j := range record {
			record[j] = byte(i + j)
		}
		receipts[i] = blockReceipt{txHash: common.BytesToHash([]byte{0xaa, byte(i + 1)}), record: record}
	}
	return receipts
}

func blockReceiptHashes(receipts []blockReceipt) []common.Hash {
	hashes := make([]common.Hash, len(receipts))
	for i, receipt := range receipts {
		hashes[i] = receipt.txHash
	}
	return hashes
}

func TestBlockValueRoundTrip(t *testing.T) {
	for _, count := range []int{0, 1, 3, 200} {
		receipts := testBlockReceipts(count)
		value, recordOffsets := serializeBlockValue(receipts)

		decoded, err := deserializeBlockValue(value)
		require.NoError(t, err, "count %d", count)
		require.Equal(t, receipts, decoded, "count %d", count)

		hashes, err := deserializeBlockTxHashes(value[:blockTxHashesLen(count)])
		require.NoError(t, err, "count %d", count)
		require.Equal(t, blockReceiptHashes(receipts), hashes, "count %d", count)

		require.Len(t, recordOffsets, count)
		for i, receipt := range receipts {
			end := recordOffsets[i] + uint32(len(receipt.record)) //nolint:gosec // small test records
			require.Equal(t, receipt.record, value[recordOffsets[i]:end], "count %d record %d", count, i)
		}
	}
}

func TestDeserializeBlockValueRejectsUnknownVersion(t *testing.T) {
	value, _ := serializeBlockValue(testBlockReceipts(2))
	value[0] = blockValueV1 + 1
	_, err := deserializeBlockValue(value)
	require.Error(t, err)
	_, err = deserializeBlockTxHashes(value[:blockTxHashesLen(2)])
	require.Error(t, err)
}

func TestDeserializeBlockValueRejectsMalformedLengths(t *testing.T) {
	value, _ := serializeBlockValue(testBlockReceipts(3))
	hashList := value[:blockTxHashesLen(3)]

	values := map[string][]byte{
		"empty":            {},
		"version only":     value[:1],
		"truncated header": value[:blockValueHeaderLen+common.HashLength],
		"truncated record": value[:len(value)-1],
		"trailing byte":    append(append([]byte{}, value...), 0x00),
	}
	for name, bz := range values {
		_, err := deserializeBlockValue(bz)
		require.Error(t, err, name)
	}

	hashLists := map[string][]byte{
		"empty":          {},
		"version only":   hashList[:1],
		"truncated hash": hashList[:len(hashList)-1],
		"trailing byte":  append(append([]byte{}, hashList...), 0x00),
	}
	for name, bz := range hashLists {
		_, err := deserializeBlockTxHashes(bz)
		require.Error(t, err, name)
	}
}

// readerOver returns a store that reads s's receipts through table, so a test can intercept the reads without
// disturbing s, whose background flusher also uses its table.
func readerOver(s *littReceiptStore, table litt.Table) *littReceiptStore {
	reader := &littReceiptStore{
		receipts:      table,
		latestVersion: utils.NewAtomicSend(s.LatestVersion()),
	}
	reader.earliestVersion.Store(uint64(s.EarliestVersion()))
	return reader
}

func TestBlockReadsOpenNoLittIterator(t *testing.T) {
	s, _ := setupLittCtxStore(t)
	defer func() { require.NoError(t, s.Close()) }()
	addr, topic := common.HexToAddress("0x1"), common.Hash{2}
	firstHash, first := littCtxTestReceipt(7, 0, addr, topic, 1)
	lastHash, last := littCtxTestReceipt(7, 1, addr, topic, 2)
	// Handed over out of order: both reads follow the receipts' transaction indexes.
	require.NoError(t, receiptdb.SetBlockForTesting(context.Background(), s, 7, uint256.Int{}, []receipttypes.ReceiptRecord{
		{TxHash: lastHash, Receipt: last},
		{TxHash: firstHash, Receipt: first},
	}))
	require.NoError(t, s.Flush())
	reader := readerOver(s, iteratorRefusingTable{Table: s.receipts})

	hashes, err := reader.GetBlockTxHashes(7)
	require.NoError(t, err)
	require.Equal(t, []common.Hash{firstHash, lastHash}, hashes.OrPanic("stored block"))

	found, err := reader.GetBlockReceipts(7)
	require.NoError(t, err)
	records := found.OrPanic("stored block")
	require.Len(t, records, 2)
	require.Equal(t, firstHash, records[0].TxHash)
	require.Equal(t, first, records[0].Receipt)
	require.Equal(t, lastHash, records[1].TxHash)
	require.Equal(t, last, records[1].Receipt)
}

func TestBlockReadsEmptyBlock(t *testing.T) {
	s, _ := setupLittCtxStore(t)
	defer func() { require.NoError(t, s.Close()) }()
	require.NoError(t, receiptdb.SetBlockForTesting(context.Background(), s, 5, uint256.Int{}, nil))
	require.NoError(t, s.Flush())

	hashes, err := s.GetBlockTxHashes(5)
	require.NoError(t, err)
	require.Equal(t, []common.Hash{}, hashes.OrPanic("stored empty block"))

	found, err := s.GetBlockReceipts(5)
	require.NoError(t, err)
	require.Equal(t, []receipttypes.ReceiptRecord{}, found.OrPanic("stored empty block"))
}

func TestBlockReadsReturnNoneOutsideTheRetainedRange(t *testing.T) {
	s, _ := setupLittCtxStore(t)
	defer func() { require.NoError(t, s.Close()) }()
	addr, topic := common.HexToAddress("0x1"), common.Hash{2}
	for block := uint64(1); block <= 3; block++ {
		hash, rcpt := littCtxTestReceipt(block, 0, addr, topic, 1)
		require.NoError(t, receiptdb.SetBlockForTesting(context.Background(), s, abevm.EvmHeight(block), uint256.Int{}, []receipttypes.ReceiptRecord{{TxHash: hash, Receipt: rcpt}}))
	}
	require.NoError(t, s.Flush())
	require.NoError(t, s.pruneBlocksBelow(2))

	for _, block := range []uint64{1, 4} {
		hashes, err := s.GetBlockTxHashes(abevm.EvmHeight(block)) //nolint:gosec // small test heights
		require.NoError(t, err)
		require.False(t, hashes.IsPresent(), "block %d", block)
		found, err := s.GetBlockReceipts(abevm.EvmHeight(block))
		require.NoError(t, err)
		require.False(t, found.IsPresent(), "block %d", block)
	}
	for _, block := range []uint64{2, 3} {
		found, err := s.GetBlockReceipts(abevm.EvmHeight(block))
		require.NoError(t, err)
		require.Len(t, found.OrPanic("retained block"), 1, "block %d", block)
	}
}

func TestBlockReadsReturnNoneForAnAbsentBlock(t *testing.T) {
	s, _ := setupLittCtxStore(t)
	defer func() { require.NoError(t, s.Close()) }()
	addr, topic := common.HexToAddress("0x1"), common.Hash{2}
	hash, rcpt := littCtxTestReceipt(1, 0, addr, topic, 1)
	require.NoError(t, receiptdb.SetBlockForTesting(context.Background(), s, 1, uint256.Int{}, []receipttypes.ReceiptRecord{{TxHash: hash, Receipt: rcpt}}))
	require.NoError(t, s.Flush())
	reader := readerOver(s, absentValuesTable{Table: s.receipts})

	hashes, err := reader.GetBlockTxHashes(1)
	require.NoError(t, err)
	require.False(t, hashes.IsPresent())
	found, err := reader.GetBlockReceipts(1)
	require.NoError(t, err)
	require.False(t, found.IsPresent())
}
