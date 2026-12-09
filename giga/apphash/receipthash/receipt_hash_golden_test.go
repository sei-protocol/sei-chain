package receipthash

import (
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// recordReceiptHashGolden rewrites the current versions' golden file from this build instead of verifying against it.
// Refused on CI: see writeReceiptHashGoldenFile().
var recordReceiptHashGolden = flag.Bool("receipt-hash-golden-record", false,
	"rewrite the current versions' receipt hash golden file from this build instead of verifying against it")

// receiptHashGoldenCounts are the receipt counts of the recorded blocks, in record order.
var receiptHashGoldenCounts = []int{0, 1, 2, 3, 5, 8, 17}

const (
	// receiptHashGoldenSeed drives the random receipts of the recorded blocks.
	receiptHashGoldenSeed = 0x2ece_1b75_5eed

	// receiptHashGoldenDir holds one golden file per combination of receipt hash and serialization versions.
	receiptHashGoldenDir = "testdata/golden"
)

// receiptHashGoldenFile is the contents of one golden file.
type receiptHashGoldenFile struct {
	// The receipt hash version every record in this file was produced under.
	ReceiptHashVersion uint8 `json:"receiptHashVersion"`

	// The SerializeReceipt() version every record in this file was produced under.
	ReceiptSerializationVersion uint8 `json:"receiptSerializationVersion"`

	// The SerializeReceipts() version every record in this file was produced under.
	ReceiptsSerializationVersion uint8 `json:"receiptsSerializationVersion"`

	// The recorded blocks.
	Records []receiptHashGoldenRecord `json:"records"`
}

// receiptHashGoldenRecord is one recorded block: its receipts, its receipt hash and its serialization. Byte fields are
// lowercase hex.
type receiptHashGoldenRecord struct {
	// The block's receipts, in block order.
	Receipts []receiptHashGoldenReceipt `json:"receipts"`

	// The block's receipt hash.
	ReceiptHash string `json:"receiptHash"`

	// The block's receipts as SerializeReceipts() encodes them.
	Serialization string `json:"serialization"`
}

// receiptHashGoldenReceipt is one recorded receipt. Integers are decimal strings, so readers without exact 64-bit
// JSON numbers keep every digit, and byte fields are lowercase hex.
type receiptHashGoldenReceipt struct {
	// The receipt's status.
	Status string `json:"status"`

	// The hash of the receipt's transaction.
	TxHash string `json:"txHash"`

	// The transaction's position in the block, counting every transaction.
	BlockIndex string `json:"blockIndex"`

	// The gas used by the transaction alone.
	GasUsed string `json:"gasUsed"`

	// The logs the transaction emitted, in emission order.
	Logs []receiptHashGoldenLog `json:"logs"`

	// The type of the transaction.
	TxType string `json:"txType"`

	// The account that sent the transaction.
	From string `json:"from"`

	// The transaction's recipient. Empty for a contract creation.
	To string `json:"to,omitempty"`

	// The contract the transaction created. Empty unless it created one.
	ContractAddress string `json:"contractAddress,omitempty"`

	// The price per unit of gas the transaction paid.
	EffectiveGasPrice string `json:"effectiveGasPrice"`

	// The error the EVM stopped the transaction with, as text.
	VMError string `json:"vmError,omitempty"`
}

// receiptHashGoldenLog is one recorded log. Byte fields are lowercase hex.
type receiptHashGoldenLog struct {
	// The account that emitted the log.
	Address string `json:"address"`

	// The log's topics.
	Topics []string `json:"topics"`

	// The log's data.
	Data string `json:"data"`
}

// TestReceiptHashGolden requires the current versions' golden file to verify against this build: each block's receipts
// produce its recorded receipt hash and serialization, and its recorded serialization decodes to its receipts.
func TestReceiptHashGolden(t *testing.T) {
	path := receiptHashGoldenFilePath()
	if *recordReceiptHashGolden {
		recordReceiptHashGoldenFile(t, path)
		return
	}

	content, err := os.ReadFile(path)
	require.NoError(t, err,
		"no golden file for the current versions; record %s with -receipt-hash-golden-record", path)
	var file receiptHashGoldenFile
	require.NoError(t, json.Unmarshal(content, &file), "parsing %s", path)
	require.Equal(t, receiptHashVersion, file.ReceiptHashVersion)
	require.Equal(t, receiptSerializationVersion, file.ReceiptSerializationVersion)
	require.Equal(t, receiptsSerializationVersion, file.ReceiptsSerializationVersion)
	require.Len(t, file.Records, len(receiptHashGoldenCounts))

	for i, record := range file.Records {
		receipts := make([]HashableReceipt, 0, len(record.Receipts))
		for j, recorded := range record.Receipts {
			receipts = append(receipts, decodeReceiptHashGoldenReceipt(t, recorded, i, j))
		}
		receiptHash := receiptHashOf(t, receipts)
		require.Equal(t, record.ReceiptHash, hex.EncodeToString(receiptHash[:]), "record %d", i)

		serialization := decodeReceiptHashGoldenHex(t, record.Serialization, fmt.Sprintf("record %d", i))
		require.Equal(t, serialization, serializeReceipts(t, receipts), "record %d", i)
		decoded, err := DeserializeReceipts(serialization)
		require.NoError(t, err, "record %d", i)
		require.Equal(t, receipts, decoded, "record %d", i)
	}
}

// decodeReceiptHashGoldenReceipt decodes one recorded receipt, failing the test if a field does not parse.
func decodeReceiptHashGoldenReceipt(
	t *testing.T,
	// The recorded receipt.
	recorded receiptHashGoldenReceipt,
	// The position of the receipt's record in the golden file.
	recordIndex int,
	// The position of the receipt in its record.
	receiptIndex int,
) HashableReceipt {
	t.Helper()

	context := fmt.Sprintf("record %d receipt %d", recordIndex, receiptIndex)
	status := decodeReceiptHashGoldenUint(t, recorded.Status, 1, context)
	receipt := HashableReceipt{
		Succeeded:         status == 1,
		TxHash:            common.BytesToHash(decodeReceiptHashGoldenHex(t, recorded.TxHash, context)),
		BlockIndex:        uint32(decodeReceiptHashGoldenUint(t, recorded.BlockIndex, 32, context)),
		GasUsed:           decodeReceiptHashGoldenUint(t, recorded.GasUsed, 64, context),
		Logs:              make([]HashableLog, 0, len(recorded.Logs)),
		TxType:            uint8(decodeReceiptHashGoldenUint(t, recorded.TxType, 8, context)),
		From:              common.BytesToAddress(decodeReceiptHashGoldenHex(t, recorded.From, context)),
		To:                decodeReceiptHashGoldenAddress(t, recorded.To, context),
		ContractAddress:   decodeReceiptHashGoldenAddress(t, recorded.ContractAddress, context),
		EffectiveGasPrice: decodeReceiptHashGoldenUint(t, recorded.EffectiveGasPrice, 64, context),
		VMError:           recorded.VMError,
	}
	for _, recordedLog := range recorded.Logs {
		log := HashableLog{
			Address: common.BytesToAddress(decodeReceiptHashGoldenHex(t, recordedLog.Address, context)),
			Topics:  make([]common.Hash, 0, len(recordedLog.Topics)),
			Data:    decodeReceiptHashGoldenHex(t, recordedLog.Data, context),
		}
		for _, topic := range recordedLog.Topics {
			topicBytes := decodeReceiptHashGoldenHex(t, topic, context)
			log.Topics = append(log.Topics, common.BytesToHash(topicBytes))
		}
		receipt.Logs = append(receipt.Logs, log)
	}
	return receipt
}

// decodeReceiptHashGoldenUint decodes one recorded integer of at most bits bits, failing the test if it does not
// parse.
func decodeReceiptHashGoldenUint(t *testing.T, recorded string, bits int, context string) uint64 {
	t.Helper()

	decoded, err := strconv.ParseUint(recorded, 10, bits)
	require.NoError(t, err, "%s: %q", context, recorded)
	return decoded
}

// decodeReceiptHashGoldenAddress decodes one recorded optional address, failing the test if it does not parse.
func decodeReceiptHashGoldenAddress(t *testing.T, recorded string, context string) utils.Option[common.Address] {
	t.Helper()

	if recorded == "" {
		return utils.None[common.Address]()
	}
	return utils.Some(common.BytesToAddress(decodeReceiptHashGoldenHex(t, recorded, context)))
}

// decodeReceiptHashGoldenHex decodes one recorded byte field, failing the test if it does not parse.
func decodeReceiptHashGoldenHex(t *testing.T, recorded string, context string) []byte {
	t.Helper()

	decoded, err := hex.DecodeString(recorded)
	require.NoError(t, err, "%s: %q", context, recorded)
	return decoded
}

// receiptHashGoldenFilePath returns the path of the golden file for the current receipt hash and serialization
// versions.
func receiptHashGoldenFilePath() string {
	return filepath.Join(receiptHashGoldenDir, fmt.Sprintf("receipt-hash-v%d-serialization-v%d.json",
		receiptHashVersion, receiptsSerializationVersion))
}

// recordReceiptHashGoldenFile rewrites the current versions' golden file from seeded random blocks.
func recordReceiptHashGoldenFile(t *testing.T, path string) {
	t.Helper()

	rng := rand.New(rand.NewSource(receiptHashGoldenSeed))
	file := receiptHashGoldenFile{
		ReceiptHashVersion:           receiptHashVersion,
		ReceiptSerializationVersion:  receiptSerializationVersion,
		ReceiptsSerializationVersion: receiptsSerializationVersion,
		Records:                      make([]receiptHashGoldenRecord, 0, len(receiptHashGoldenCounts)),
	}
	for _, count := range receiptHashGoldenCounts {
		file.Records = append(file.Records, newReceiptHashGoldenRecord(t, randomReceipts(rng, count)))
	}
	writeReceiptHashGoldenFile(t, path, file)
}

// newReceiptHashGoldenRecord returns the golden record of one block's receipts.
func newReceiptHashGoldenRecord(t *testing.T, receipts []HashableReceipt) receiptHashGoldenRecord {
	t.Helper()

	receiptHash := receiptHashOf(t, receipts)
	record := receiptHashGoldenRecord{
		Receipts:      make([]receiptHashGoldenReceipt, 0, len(receipts)),
		ReceiptHash:   hex.EncodeToString(receiptHash[:]),
		Serialization: hex.EncodeToString(serializeReceipts(t, receipts)),
	}
	for _, receipt := range receipts {
		status := "0"
		if receipt.Succeeded {
			status = "1"
		}
		recorded := receiptHashGoldenReceipt{
			Status:            status,
			TxHash:            hex.EncodeToString(receipt.TxHash[:]),
			BlockIndex:        strconv.FormatUint(uint64(receipt.BlockIndex), 10),
			GasUsed:           strconv.FormatUint(receipt.GasUsed, 10),
			Logs:              make([]receiptHashGoldenLog, 0, len(receipt.Logs)),
			TxType:            strconv.FormatUint(uint64(receipt.TxType), 10),
			From:              hex.EncodeToString(receipt.From[:]),
			To:                goldenAddressHex(receipt.To),
			ContractAddress:   goldenAddressHex(receipt.ContractAddress),
			EffectiveGasPrice: strconv.FormatUint(receipt.EffectiveGasPrice, 10),
			VMError:           receipt.VMError,
		}
		for _, log := range receipt.Logs {
			recordedLog := receiptHashGoldenLog{
				Address: hex.EncodeToString(log.Address[:]),
				Topics:  make([]string, 0, len(log.Topics)),
				Data:    hex.EncodeToString(log.Data),
			}
			for _, topic := range log.Topics {
				recordedLog.Topics = append(recordedLog.Topics, hex.EncodeToString(topic[:]))
			}
			recorded.Logs = append(recorded.Logs, recordedLog)
		}
		record.Receipts = append(record.Receipts, recorded)
	}
	return record
}

// goldenAddressHex returns the lowercase hex of an optional address, without the 0x prefix, or "" for an absent one.
func goldenAddressHex(address utils.Option[common.Address]) string {
	value, ok := address.Get()
	if !ok {
		return ""
	}
	return hex.EncodeToString(value[:])
}

// writeReceiptHashGoldenFile writes a golden file. It refuses to run on CI.
func writeReceiptHashGoldenFile(t *testing.T, path string, file receiptHashGoldenFile) {
	t.Helper()

	if os.Getenv("CI") != "" {
		t.Fatal("refusing to rewrite a receipt hash golden file on CI: " +
			"the recorded values are the expected values, so a build that rewrites them verifies nothing")
	}
	content, err := json.MarshalIndent(file, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, append(content, '\n'), 0o644))
	t.Logf("recorded %d records into %s; review the diff before committing", len(file.Records), path)
}
