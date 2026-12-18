package littidx

import (
	"bytes"
	"encoding/binary"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/filters"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash"
	litttypes "github.com/sei-protocol/sei-chain/sei-db/db_engine/litt/types"
	dbtypes "github.com/sei-protocol/sei-chain/sei-db/db_engine/types"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	tmutils "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
)

func TestConvertToHashableReceiptsRefusesAReceiptOfAnotherTx(t *testing.T) {
	_, err := convertToHashableReceipts([]receipttypes.ReceiptRecord{{
		TxHash:  common.HexToHash("0xa1"),
		Receipt: &evmtypes.Receipt{TxHashHex: common.HexToHash("0xa2").Hex(), From: testSender.Hex()},
	}})
	require.ErrorContains(t, err, "holds the receipt of tx")
}

func TestConvertToReceiptProtoRefusesAPriceWiderThan64Bits(t *testing.T) {
	price := new(big.Int).Lsh(big.NewInt(1), 64)
	receipt, err := receipthash.NewHashableReceipt(true, common.HexToHash("0xaa"), 21_000, 2,
		common.HexToAddress("0x44"), tmutils.None[common.Address](), tmutils.None[common.Address](), price, nil)
	require.NoError(t, err)
	_, err = convertToReceiptProto(&receipthash.IndexedReceipt{Receipt: receipt, BlockNumber: 1})
	require.ErrorContains(t, err, "wider than 64 bits")
}

// legacyBlockProtos returns the receipt protos the executor stored for block 3 before records held hashable receipts:
// a succeeded call with one log, then a failed contract creation with two logs.
func legacyBlockProtos() []*evmtypes.Receipt {
	call := &evmtypes.Receipt{
		TxType:            2,
		CumulativeGasUsed: 21_000,
		TxHashHex:         common.HexToHash("0xa1").Hex(),
		GasUsed:           21_000,
		EffectiveGasPrice: 7,
		BlockNumber:       3,
		TransactionIndex:  0,
		Status:            1,
		From:              common.HexToAddress("0xf1").Hex(),
		To:                common.HexToAddress("0xc1").Hex(),
		Logs: []*evmtypes.Log{
			{Address: common.HexToAddress("0xc1").Hex(), Topics: []string{common.HexToHash("0x71").Hex()},
				Data: []byte{0x01}, Index: 0},
		},
	}
	creation := &evmtypes.Receipt{
		TxType:            0,
		CumulativeGasUsed: 71_000,
		TxHashHex:         common.HexToHash("0xa2").Hex(),
		GasUsed:           50_000,
		EffectiveGasPrice: 1<<64 - 1,
		BlockNumber:       3,
		TransactionIndex:  1,
		Status:            0,
		From:              common.HexToAddress("0xf2").Hex(),
		ContractAddress:   common.HexToAddress("0xc2").Hex(),
		Logs: []*evmtypes.Log{
			{Address: common.HexToAddress("0xc2").Hex(), Topics: []string{common.HexToHash("0x72").Hex()},
				Data: []byte{0x02}, Index: 1},
			{Address: common.HexToAddress("0xc2").Hex(),
				Topics: []string{common.HexToHash("0x72").Hex(), common.HexToHash("0x73").Hex()},
				Data:   []byte{0x03}, Index: 2},
		},
	}
	for _, receipt := range []*evmtypes.Receipt{call, creation} {
		receipt.LogsBloom = testReceiptBloom(receipt.Logs)
	}
	return []*evmtypes.Receipt{call, creation}
}

// plantBlock puts a block value holding records into LittDB, with the secondary keys a write gives it, stages the
// block's tag keys, and moves the head to the block, so the block reads as one an earlier version wrote.
func plantBlock(t *testing.T, s *littReceiptStore, blockNumber uint64, hashes []common.Hash, records [][]byte) {
	t.Helper()
	entries := make([]blockReceipt, len(records))
	indexed := make([]receipthash.IndexedReceipt, len(records))
	for i := range records {
		entries[i] = blockReceipt{txHash: hashes[i], record: records[i]}
		var err error
		indexed[i], err = decodeReceiptRecord(records[i])
		require.NoError(t, err)
	}
	value, recordOffsets := serializeBlockValue(entries)
	secondaryKeys := []*litttypes.SecondaryKey{
		{Key: blockTxHashesKey(blockNumber), Offset: 0, Length: blockTxHashesLen(len(entries))},
	}
	for i, entry := range entries {
		secondaryKeys = append(secondaryKeys, &litttypes.SecondaryKey{
			Key:    bytes.Clone(entry.txHash[:]),
			Offset: recordOffsets[i],
			Length: uint32(len(entry.record)), //nolint:gosec // small test records
		})
	}
	require.NoError(t, s.receipts.Put(littBlockKey(blockNumber), value, secondaryKeys...))
	require.NoError(t, s.receipts.Flush())

	batch := s.index.NewBatch()
	require.NoError(t, s.stageTagKeys(batch, indexed))
	require.NoError(t, batch.Commit(dbtypes.WriteOptions{}))
	require.NoError(t, batch.Close())
	require.NoError(t, s.SetLatestVersion(int64(blockNumber))) //nolint:gosec // small test heights
}

// A block an earlier version wrote, one receipt as a version 1 record and the other as a bare proto, reads back
// through every read path as the protos it was written from.
func TestLegacyRecordsReadBackUnchanged(t *testing.T) {
	s, closeFn := setupLittCtxStore(t)
	defer closeFn()
	protos := legacyBlockProtos()
	hashes := []common.Hash{common.HexToHash(protos[0].TxHashHex), common.HexToHash(protos[1].TxHashHex)}

	v1Record := []byte{receiptRecordV1}
	v1Record = binary.BigEndian.AppendUint64(v1Record, 3)
	v1Record = binary.BigEndian.AppendUint32(v1Record, 0)
	v1Record = binary.BigEndian.AppendUint32(v1Record, 0)
	v1Record = append(v1Record, marshalReceiptProto(t, protos[0])...)
	bareRecord := marshalReceiptProto(t, protos[1])
	plantBlock(t, s, 3, hashes, [][]byte{v1Record, bareRecord})

	ctx := newTestCtxAtHeight(3)
	for i, hash := range hashes {
		got, err := s.GetReceipt(ctx, hash)
		require.NoError(t, err)
		require.Equal(t, protos[i], got)
	}

	found, err := s.GetBlockReceipts(3)
	require.NoError(t, err)
	require.Equal(t, []receipttypes.ReceiptRecord{
		{TxHash: hashes[0], Receipt: protos[0]},
		{TxHash: hashes[1], Receipt: protos[1]},
	}, found.OrPanic("planted block"))

	wantLogs := []*ethtypes.Log{
		{
			Address:     common.HexToAddress("0xc1"),
			Topics:      []common.Hash{common.HexToHash("0x71")},
			Data:        []byte{0x01},
			BlockNumber: 3,
			TxHash:      hashes[0],
			TxIndex:     0,
			Index:       0,
		},
		{
			Address:     common.HexToAddress("0xc2"),
			Topics:      []common.Hash{common.HexToHash("0x72")},
			Data:        []byte{0x02},
			BlockNumber: 3,
			TxHash:      hashes[1],
			TxIndex:     1,
			Index:       1,
		},
		{
			Address:     common.HexToAddress("0xc2"),
			Topics:      []common.Hash{common.HexToHash("0x72"), common.HexToHash("0x73")},
			Data:        []byte{0x03},
			BlockNumber: 3,
			TxHash:      hashes[1],
			TxIndex:     1,
			Index:       2,
		},
	}
	unfiltered, err := s.FilterLogs(ctx, 3, 3, filters.FilterCriteria{}, nil)
	require.NoError(t, err)
	require.Equal(t, wantLogs, unfiltered)
	filtered, err := s.FilterLogs(ctx, 3, 3,
		filters.FilterCriteria{Topics: [][]common.Hash{{common.HexToHash("0x72")}}}, nil)
	require.NoError(t, err)
	require.Equal(t, wantLogs[1:], filtered)

	_, err = s.GetReceipt(ctx, common.HexToHash("0xa3"))
	require.ErrorIs(t, err, receiptdb.ErrNotFound)
}

// A block whose records hold the fields its receipts derive passes, and one whose records hold any other
// transaction index, cumulative gas used, logs bloom or log index is refused.
func TestRequireRecordsMatchIndexedReceipts(t *testing.T) {
	require.NoError(t, checkBlockOfProtos(t, legacyBlockProtos()))

	protos := legacyBlockProtos()
	protos[1].TransactionIndex = 2
	require.ErrorContains(t, checkBlockOfProtos(t, protos), "has transaction index 2")

	protos = legacyBlockProtos()
	protos[1].CumulativeGasUsed = 50_000
	require.ErrorContains(t, checkBlockOfProtos(t, protos), "has cumulative gas used 50000")

	protos = legacyBlockProtos()
	protos[1].LogsBloom = testReceiptBloom(protos[0].Logs)
	require.ErrorContains(t, checkBlockOfProtos(t, protos), "has a logs bloom other than")

	protos = legacyBlockProtos()
	protos[1].Logs[1].Index = 1
	require.ErrorContains(t, checkBlockOfProtos(t, protos), "log 1 of tx")
}

// checkBlockOfProtos returns what requireRecordsMatchIndexedReceipts() reports for block 3 holding the given receipt
// protos, in order.
func checkBlockOfProtos(t *testing.T, protos []*evmtypes.Receipt) error {
	t.Helper()
	records := make([]receipttypes.ReceiptRecord, len(protos))
	for i, proto := range protos {
		records[i] = receipttypes.ReceiptRecord{TxHash: common.HexToHash(proto.TxHashHex), Receipt: proto}
	}
	hashable, err := convertToHashableReceipts(records)
	require.NoError(t, err)
	indexed, err := receipthash.NewIndexedReceipts(3, hashable)
	require.NoError(t, err)
	return requireRecordsMatchIndexedReceipts(records, indexed)
}
