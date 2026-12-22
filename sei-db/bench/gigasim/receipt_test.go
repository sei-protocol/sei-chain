package gigasim

import (
	"encoding/binary"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	crand "github.com/sei-protocol/sei-chain/sei-db/common/rand"
	tmutils "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// The receipt store refuses a block carrying one transaction hash twice, so a hash has to be unique
// for every position in the chain, not merely random-looking. Seeding a draw from the canned buffer is
// not enough on its own: two positions can hash to the same offset in it.
func TestSyntheticTxHashesAreUniqueAcrossPositions(t *testing.T) {
	t.Parallel()

	rand := crand.NewCannedRandom(1<<20, 1337)

	const (
		blocks               = 40
		transactionsPerBlock = int(2000)
	)
	seen := make(map[[hashLen]byte]struct{}, blocks*transactionsPerBlock)
	for block := range int64(blocks) {
		for txIndex := range transactionsPerBlock {
			var hash [hashLen]byte
			writeSyntheticTxHash(hash[:], rand, block, txIndex)

			_, duplicate := seen[hash]
			require.False(t, duplicate,
				"block %d transaction %d repeats a hash already used at another position", block, txIndex)
			seen[hash] = struct{}{}
		}
	}
}

// TestBuiltReceiptCarriesItsPositionsHash pins a built receipt to the synthetic hash of its position, and to the
// gas and the Transfer log of an ERC20 transfer.
func TestBuiltReceiptCarriesItsPositionsHash(t *testing.T) {
	t.Parallel()

	const count = 8
	buffer := newReceiptBuffer(count, 50_000)
	rand := crand.NewCannedRandom(1<<20, 1337)
	txn := testErc20Transfer(1, 2, 9)

	for index := range count {
		require.NoError(t, buffer.build(index, rand, txn, 3))

		var want common.Hash
		writeSyntheticTxHash(want[:], rand, 3, index)
		receipt := &buffer.receipts[index]
		require.Equal(t, want, receipt.TxHash())
		require.Equal(t, uint64(50_000), receipt.GasUsed())
		require.Len(t, receipt.Logs(), 1)
		require.Len(t, receipt.Logs()[0].Topics(), 3)
	}
}

// TestReceiptRecordsItsDrawnFields pins a receipt to the type, gas price, and amount drawn for it, and to the
// parties of the transfer.
func TestReceiptRecordsItsDrawnFields(t *testing.T) {
	t.Parallel()

	rand := crand.NewCannedRandom(1<<20, 1337)
	native := &transaction{kind: nativeTransfer, srcAccount: testAccountKey(1), dstAccount: testAccountKey(2)}
	native.drawn = drawReceiptInputs(rand, nativeTransfer)
	erc20 := testErc20Transfer(4, 5, 6)
	erc20.drawn = drawReceiptInputs(rand, erc20Transfer)

	buffer := newReceiptBuffer(2, 21_000)
	require.NoError(t, buffer.build(0, rand, native, 3))
	require.NoError(t, buffer.build(1, rand, erc20, 3))

	gotNative := &buffer.receipts[0]
	require.Equal(t, native.drawn.txType, gotNative.TxType())
	require.Equal(t, new(big.Int).SetUint64(native.drawn.gasPrice), gotNative.EffectiveGasPrice())
	require.Equal(t, common.BytesToAddress(addressFromKey(native.srcAccount)), gotNative.From())
	require.Equal(t, tmutils.Some(common.BytesToAddress(addressFromKey(native.dstAccount))), gotNative.To())
	require.False(t, gotNative.ContractAddress().IsPresent())
	require.Empty(t, gotNative.Logs())

	got := &buffer.receipts[1]
	require.Equal(t, erc20.drawn.txType, got.TxType())
	require.Equal(t, new(big.Int).SetUint64(erc20.drawn.gasPrice), got.EffectiveGasPrice())
	require.Equal(t, common.BytesToAddress(addressFromKey(erc20.srcAccount)), got.From())
	contract := common.BytesToAddress(addressFromKey(erc20.erc20Contract))
	require.Equal(t, tmutils.Some(contract), got.To())
	require.Equal(t, tmutils.Some(contract), got.ContractAddress())

	var amount [hashLen]byte
	binary.BigEndian.PutUint64(amount[hashLen-8:], erc20.drawn.amount)
	require.Equal(t, amount[:], got.Logs()[0].Data())
}

// TestNativeTransferReceiptRecordsTheFixedGas pins a native transfer's receipt to the fixed 21,000 gas.
func TestNativeTransferReceiptRecordsTheFixedGas(t *testing.T) {
	t.Parallel()

	config := DefaultGigasimConfig()
	config.TransactionType = transactionTypeTransfer
	buffer := newReceiptBuffer(2, uint64(config.gasUsedBy(1)))
	rand := crand.NewCannedRandom(1<<20, 1337)
	txn := &transaction{kind: nativeTransfer, srcAccount: testAccountKey(1), dstAccount: testAccountKey(2)}

	for index := range 2 {
		require.NoError(t, buffer.build(index, rand, txn, 3))

		built := &buffer.receipts[index]
		require.Equal(t, uint64(21_000), built.GasUsed())
		require.Empty(t, built.Logs())
	}
}

// TestErc20ReceiptRecordsTheConfiguredGas pins an ERC20 transfer's receipt to Erc20GasPerTransaction,
// the gas the block's totals and gigasim_gas_used_total count, and to its Transfer log.
func TestErc20ReceiptRecordsTheConfiguredGas(t *testing.T) {
	t.Parallel()

	config := DefaultGigasimConfig()
	config.Erc20GasPerTransaction = 43_210
	const count = 3
	buffer := newReceiptBuffer(count, uint64(config.gasUsedBy(1)))
	rand := crand.NewCannedRandom(1<<20, 1337)

	for index := range count {
		txn := testErc20Transfer(index+1, index+100, index+1000)
		require.NoError(t, buffer.build(index, rand, txn, 3))

		built := &buffer.receipts[index]
		require.Equal(t, uint64(43_210), built.GasUsed())
		require.Len(t, built.Logs(), 1)
		log := &built.Logs()[0]
		require.Equal(t, common.BytesToAddress(addressFromKey(txn.erc20Contract)), log.Address())
		require.Equal(t, []common.Hash{
			transferEventTopic,
			indexedAddressTopic(addressFromKey(txn.srcAccount)),
			indexedAddressTopic(addressFromKey(txn.dstAccount)),
		}, log.Topics())
	}
	first, second := &buffer.receipts[0].Logs()[0], &buffer.receipts[1].Logs()[0]
	require.NotEqual(t, first.Address(), second.Address())
	require.NotEqual(t, first.Topics()[1], second.Topics()[1])
	require.NotEqual(t, first.Topics()[2], second.Topics()[2])
}

// testErc20Transfer is an ERC20 transfer between the numbered accounts of the numbered contract.
func testErc20Transfer(src, dst, contract int) *transaction {
	return &transaction{
		kind:          erc20Transfer,
		srcAccount:    testAccountKey(src),
		dstAccount:    testAccountKey(dst),
		erc20Contract: testAccountKey(contract),
	}
}

// TestReceiptDrawsStayInTheBlockSequence pins the draws a receipt takes from the block's random
// sequence: two for a native transfer, three for an ERC20 transfer. Building the body takes none.
func TestReceiptDrawsStayInTheBlockSequence(t *testing.T) {
	t.Parallel()

	for _, kind := range []transactionKind{nativeTransfer, erc20Transfer} {
		got := crand.NewCannedRandom(1<<20, 1337)
		drawReceiptInputs(got, kind)
		txn := &transaction{kind: nativeTransfer, srcAccount: testAccountKey(1), dstAccount: testAccountKey(2)}
		if kind != nativeTransfer {
			txn = testErc20Transfer(1, 2, 3)
		}
		require.NoError(t, newReceiptBuffer(1, 1).build(0, got, txn, 1))

		want := crand.NewCannedRandom(1<<20, 1337)
		_ = want.Int64Range(0, receiptTxTypeSpan)
		_ = want.Int64Range(0, receiptGasPriceSpan)
		if kind != nativeTransfer {
			_ = want.Int64Range(0, receiptTransferSpan)
		}
		require.Equal(t, want.Int64(), got.Int64())
	}
}

// A hash is recomputable from its position alone, which is what lets a run's transaction hashes be
// derived rather than stored.
func TestSyntheticTxHashDependsOnlyOnItsPosition(t *testing.T) {
	t.Parallel()

	first := crand.NewCannedRandom(1<<20, 1337)
	second := crand.NewCannedRandom(1<<20, 1337)

	// Advance one source, so that a hash that depended on the buffer cursor would differ.
	second.Bytes(1024)

	var fromFirst, fromSecond [hashLen]byte
	writeSyntheticTxHash(fromFirst[:], first, 7, 11)
	writeSyntheticTxHash(fromSecond[:], second, 7, 11)
	require.Equal(t, fromFirst, fromSecond)
}
