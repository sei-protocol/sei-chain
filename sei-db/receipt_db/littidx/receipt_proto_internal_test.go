package littidx

import (
	"bytes"
	"encoding/binary"
	"math/big"
	"math/rand"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/filters"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash"
	litttypes "github.com/sei-protocol/sei-chain/sei-db/db_engine/litt/types"
	dbtypes "github.com/sei-protocol/sei-chain/sei-db/db_engine/types"
	tmutils "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
)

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
		receipt.LogsBloom = legacyProtoBloom(receipt.Logs)
	}
	return []*evmtypes.Receipt{call, creation}
}

// legacyProtoBloom returns the bloom of logs, as the executor stored it on a receipt proto.
func legacyProtoBloom(logs []*evmtypes.Log) []byte {
	ethLogs := make([]*ethtypes.Log, len(logs))
	for i, log := range logs {
		topics := make([]common.Hash, len(log.Topics))
		for j, topic := range log.Topics {
			topics[j] = common.HexToHash(topic)
		}
		ethLogs[i] = &ethtypes.Log{Address: common.HexToAddress(log.Address), Topics: topics}
	}
	bloom := ethtypes.CreateBloom(&ethtypes.Receipt{Logs: ethLogs})
	return bloom[:]
}

// indexedReceiptOfProto returns the receipt the store reads back for a record holding receipt.
func indexedReceiptOfProto(t *testing.T, receipt *evmtypes.Receipt) receipthash.IndexedReceipt {
	t.Helper()
	hashable, err := convertToHashableReceipt(receipt)
	require.NoError(t, err)
	var firstLogIndex uint32
	if len(receipt.Logs) > 0 {
		firstLogIndex = receipt.Logs[0].Index
	}
	return receipthash.NewIndexedReceipt(hashable, receipt.BlockNumber, receipt.TransactionIndex,
		receipt.CumulativeGasUsed, firstLogIndex)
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
	require.NoError(t, s.SetLatestVersion(blockNumber))
}

// A block an earlier version wrote, one receipt as a version 1 record and the other as a bare proto, reads back
// through every read path as the receipts its protos index to.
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

	want := []receipthash.IndexedReceipt{indexedReceiptOfProto(t, protos[0]), indexedReceiptOfProto(t, protos[1])}
	ctx := newTestCtxAtHeight(3)
	for i, hash := range hashes {
		got, err := s.GetReceipt(ctx, hash)
		require.NoError(t, err)
		require.Equal(t, want[i], got.OrPanic("planted receipt"))
	}

	found, err := s.GetBlockReceipts(3)
	require.NoError(t, err)
	require.Equal(t, want, found.OrPanic("planted block"))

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

	unknown, err := s.GetReceipt(ctx, common.HexToHash("0xa3"))
	require.NoError(t, err)
	require.False(t, unknown.IsPresent())
}

// protoReceiptLog returns a log for a receipt that convertToHashableReceipt() round-trips.
func protoReceiptLog(t *testing.T, address byte, topics []common.Hash, data []byte) receipthash.HashableLog {
	t.Helper()
	log, err := receipthash.NewHashableLog(common.BytesToAddress([]byte{address}), topics, data)
	require.NoError(t, err)
	return log
}

// protoReceipt returns a receipt that convertToHashableReceipt() round-trips: its logs are non-nil, as are each log's
// topics and data, and its price fits in 64 bits.
func protoReceipt(
	t *testing.T,
	succeeded bool,
	txHash common.Hash,
	gasUsed uint64,
	txType uint8,
	from common.Address,
	to tmutils.Option[common.Address],
	contractAddress tmutils.Option[common.Address],
	effectiveGasPrice uint64,
	logs []receipthash.HashableLog,
) receipthash.HashableReceipt {
	t.Helper()
	receipt, err := receipthash.NewHashableReceipt(succeeded, txHash, gasUsed, txType, from, to, contractAddress,
		new(big.Int).SetUint64(effectiveGasPrice), logs)
	require.NoError(t, err)
	return receipt
}

// specProtoReceipts returns three fixed receipts: a call with two logs, a reverted call, and a contract creation.
func specProtoReceipts(t *testing.T) []receipthash.HashableReceipt {
	t.Helper()
	none := tmutils.None[common.Address]()
	return []receipthash.HashableReceipt{
		protoReceipt(t, true, common.HexToHash("0xaa"), 21000, 2, common.HexToAddress("0x44"),
			tmutils.Some(common.HexToAddress("0x55")), none, 1_000_000_000, []receipthash.HashableLog{
				protoReceiptLog(t, 0x11, []common.Hash{common.HexToHash("0x22")}, []byte{0xbe, 0xef}),
				protoReceiptLog(t, 0x33, []common.Hash{}, []byte{}),
			}),
		protoReceipt(t, false, common.HexToHash("0xbb"), 250000, 0, common.HexToAddress("0x66"),
			tmutils.Some(common.HexToAddress("0x55")), none, 7, []receipthash.HashableLog{}),
		protoReceipt(t, true, common.HexToHash("0xcc"), 50000, 2, common.HexToAddress("0x44"),
			none, tmutils.Some(common.HexToAddress("0x77")), 1_000_000_000, []receipthash.HashableLog{
				protoReceiptLog(t, 0x33, []common.Hash{}, []byte{}),
			}),
	}
}

// randomProtoReceipts returns count random receipts that convertToHashableReceipt() round-trips. About a quarter of
// them create a contract and have no recipient.
func randomProtoReceipts(t *testing.T, rng *rand.Rand, count int) []receipthash.HashableReceipt {
	t.Helper()
	receipts := make([]receipthash.HashableReceipt, count)
	for i := range receipts {
		logs := make([]receipthash.HashableLog, rng.Intn(5))
		for j := range logs {
			topics := make([]common.Hash, rng.Intn(5))
			for k := range topics {
				_, _ = rng.Read(topics[k][:])
			}
			data := make([]byte, rng.Intn(65))
			_, _ = rng.Read(data)
			//nolint:gosec // G115 - below 256
			logs[j] = protoReceiptLog(t, byte(rng.Intn(256)), topics, data)
		}
		var txHash common.Hash
		_, _ = rng.Read(txHash[:])
		var from, other common.Address
		_, _ = rng.Read(from[:])
		_, _ = rng.Read(other[:])
		to, contractAddress := tmutils.Some(other), tmutils.None[common.Address]()
		if rng.Intn(4) == 0 {
			to, contractAddress = contractAddress, to
		}
		//nolint:gosec // G115
		receipts[i] = protoReceipt(t, rng.Intn(2) == 1, txHash, rng.Uint64()>>rng.Intn(64),
			uint8(rng.Intn(5)), from, to, contractAddress, rng.Uint64()>>rng.Intn(64), logs)
	}
	return receipts
}

// convertToReceiptProto returns receipt as the receipt proto the executor wrote before version 2, with the fields
// HashableReceipt leaves out zero. The result shares each log's data with receipt.
func convertToReceiptProto(receipt receipthash.HashableReceipt) *evmtypes.Receipt {
	proto := &evmtypes.Receipt{
		TxHashHex:         receipt.TxHash().Hex(),
		GasUsed:           receipt.GasUsed(),
		TxType:            uint32(receipt.TxType()),
		From:              receipt.From().Hex(),
		EffectiveGasPrice: receipt.EffectiveGasPrice().Uint64(),
		Logs:              make([]*evmtypes.Log, len(receipt.Logs())),
	}
	if receipt.Succeeded() {
		proto.Status = 1
	}
	if to, ok := receipt.To().Get(); ok {
		proto.To = to.Hex()
	}
	if contractAddress, ok := receipt.ContractAddress().Get(); ok {
		proto.ContractAddress = contractAddress.Hex()
	}
	for i, log := range receipt.Logs() {
		topics := make([]string, len(log.Topics()))
		for j, topic := range log.Topics() {
			topics[j] = topic.Hex()
		}
		proto.Logs[i] = &evmtypes.Log{Address: log.Address().Hex(), Topics: topics, Data: log.Data()}
	}
	return proto
}

// convertToHashableReceiptOf returns convertToHashableReceipt(), failing the test on an error.
func convertToHashableReceiptOf(t *testing.T, receipt *evmtypes.Receipt) receipthash.HashableReceipt {
	t.Helper()
	hashable, err := convertToHashableReceipt(receipt)
	require.NoError(t, err)
	return hashable
}

func TestHashableReceiptRoundTripsThroughReceiptProto(t *testing.T) {
	receipts := specProtoReceipts(t)
	rng := rand.New(rand.NewSource(11))
	for count := range 18 {
		receipts = append(receipts, randomProtoReceipts(t, rng, count)...)
	}
	for i, receipt := range receipts {
		converted := convertToHashableReceiptOf(t, convertToReceiptProto(receipt))
		require.Equal(t, receipt, converted, "receipt %d", i)
	}
}

func TestConvertToHashableReceiptRejectsMalformedReceipts(t *testing.T) {
	testCases := map[string]func(receipt *evmtypes.Receipt){
		"status above 1":     func(receipt *evmtypes.Receipt) { receipt.Status = 2 },
		"tx type above 255":  func(receipt *evmtypes.Receipt) { receipt.TxType = 256 },
		"tx hash without 0x": func(receipt *evmtypes.Receipt) { receipt.TxHashHex = receipt.TxHashHex[2:] },
		"short tx hash":      func(receipt *evmtypes.Receipt) { receipt.TxHashHex = receipt.TxHashHex[:64] },
		"empty tx hash":      func(receipt *evmtypes.Receipt) { receipt.TxHashHex = "" },
		"empty from":         func(receipt *evmtypes.Receipt) { receipt.From = "" },
		"short from":         func(receipt *evmtypes.Receipt) { receipt.From = receipt.From[:40] },
		"to not hex":         func(receipt *evmtypes.Receipt) { receipt.To = "0xzz" },
		"contract too long": func(receipt *evmtypes.Receipt) {
			receipt.ContractAddress = common.HexToHash("0x01").Hex()
		},
		"log address not hex": func(receipt *evmtypes.Receipt) {
			receipt.Logs[0].Address = "0x" + strings.Repeat("z", 40)
		},
		"nil log":            func(receipt *evmtypes.Receipt) { receipt.Logs[0] = nil },
		"log topic too long": func(receipt *evmtypes.Receipt) { receipt.Logs[0].Topics[0] += "00" },
		"five topics": func(receipt *evmtypes.Receipt) {
			receipt.Logs[0].Topics = make([]string, 5)
			for i := range receipt.Logs[0].Topics {
				receipt.Logs[0].Topics[i] = common.HexToHash("0x22").Hex()
			}
		},
	}
	for name, corrupt := range testCases {
		t.Run(name, func(t *testing.T) {
			receipt := convertToReceiptProto(specProtoReceipts(t)[0])
			corrupt(receipt)
			_, err := convertToHashableReceipt(receipt)
			require.Error(t, err)
		})
	}
	t.Run("nil receipt", func(t *testing.T) {
		_, err := convertToHashableReceipt(nil)
		require.Error(t, err)
	})
}

func TestConvertToHashableReceiptIgnoresHexCase(t *testing.T) {
	want := specProtoReceipts(t)[0]
	receipt := convertToReceiptProto(want)
	receipt.TxHashHex = "0x" + strings.ToUpper(receipt.TxHashHex[2:])
	receipt.From = strings.ToLower(receipt.From)
	require.Equal(t, want, convertToHashableReceiptOf(t, receipt))
}

// convertToHashableReceipt() drops every protobuf field that HashableReceipt does not hold.
func TestConvertToHashableReceiptIgnoresFieldsTheHashLeavesOut(t *testing.T) {
	want := specProtoReceipts(t)[0]
	receipt := convertToReceiptProto(want)
	receipt.VmError = "execution reverted"
	receipt.CumulativeGasUsed = 1 << 40
	receipt.BlockNumber = 9
	receipt.TransactionIndex = 4
	receipt.LogsBloom = []byte{0xff}
	receipt.PreExecutionFailure = true
	for _, log := range receipt.Logs {
		log.Index = 11
		log.Synthetic = true
	}
	require.Equal(t, want, convertToHashableReceiptOf(t, receipt))
}
