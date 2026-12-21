package receipttest

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

func TestBuildSignsATransactionWhoseReceiptMatchesIt(t *testing.T) {
	for _, txType := range []uint8{ethtypes.LegacyTxType, ethtypes.DynamicFeeTxType} {
		builder := NewDummyReceiptBuilder(3)
		builder.TxType = txType
		tx, receipt := builder.Build(t)

		sender, err := ethtypes.Sender(ethtypes.LatestSignerForChainID(big.NewInt(DummyChainID)), tx)
		require.NoError(t, err)
		require.Equal(t, crypto.PubkeyToAddress(DummyReceiptKey().PublicKey), sender)
		require.Equal(t, sender, receipt.From())
		require.Equal(t, tx.Hash(), receipt.TxHash())
		require.Equal(t, txType, tx.Type())
		require.Equal(t, txType, receipt.TxType())
		require.Equal(t, *tx.To(), receipt.To().OrPanic("recipient"))
		require.Equal(t, uint64(3), tx.Nonce())
	}
}

func TestBuildGivesDistinctNoncesDistinctHashes(t *testing.T) {
	first, _ := NewDummyReceiptBuilder(1).Build(t)
	second, _ := NewDummyReceiptBuilder(2).Build(t)
	require.NotEqual(t, first.Hash(), second.Hash())
}

func TestBuildDescribesAContractCreation(t *testing.T) {
	builder := NewDummyReceiptBuilder(0)
	builder.To = utils.None[common.Address]()
	builder.ContractAddress = utils.Some(common.HexToAddress("0xc0"))
	tx, receipt := builder.Build(t)
	require.Nil(t, tx.To())
	require.False(t, receipt.To().IsPresent())
	require.Equal(t, common.HexToAddress("0xc0"), receipt.ContractAddress().OrPanic("created contract"))
}

// The records of a block convert back to exactly the receipts they were built from, indexed within the block.
func TestNewReceiptRecordsRoundTripThroughTheStrictConversion(t *testing.T) {
	failed := NewDummyReceiptBuilder(1)
	failed.Succeeded = false
	failed.GasUsed = 30_000
	emitting := NewDummyReceiptBuilder(2)
	emitting.Logs = []DummyLog{
		{Address: common.HexToAddress("0xa1"), Topics: []common.Hash{{0x01}}, Data: []byte{0x02}},
		{Address: common.HexToAddress("0xa2"), Topics: []common.Hash{{0x03}, {0x04}}, Data: []byte{}},
	}
	var receipts []receipthash.HashableReceipt
	for _, builder := range []DummyReceiptBuilder{NewDummyReceiptBuilder(0), failed, emitting} {
		_, receipt := builder.Build(t)
		receipts = append(receipts, receipt)
	}
	want, err := receipthash.NewIndexedReceipts(9, receipts)
	require.NoError(t, err)

	records := NewReceiptRecords(t, 9, receipts)
	require.Len(t, records, len(receipts))
	for i, record := range records {
		require.Equal(t, receipts[i].TxHash(), record.TxHash)
		hashable, err := receipthash.ConvertToHashableReceipt(record.Receipt)
		require.NoError(t, err)
		require.Equal(t, receipts[i], hashable)
		require.Equal(t, want[i].BlockNumber, record.Receipt.BlockNumber)
		require.Equal(t, want[i].TransactionIndex, record.Receipt.TransactionIndex)
		require.Equal(t, want[i].CumulativeGasUsed, record.Receipt.CumulativeGasUsed)
		require.Equal(t, want[i].LogsBloom.Bytes(), record.Receipt.LogsBloom)
		for j, log := range record.Receipt.Logs {
			require.Equal(t, want[i].FirstLogIndex+uint32(j), log.Index) //nolint:gosec // small test values
		}
	}
	require.Len(t, records[2].Receipt.Logs, 2)
}
