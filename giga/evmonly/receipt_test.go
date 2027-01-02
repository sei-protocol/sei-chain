package evmonly

import (
	"context"
	"math"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/apphash"
	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

func TestConvertBlockReceiptsConvertsExecutorResults(t *testing.T) {
	txHash := common.Hash{1}
	sender := common.Address{2}
	recipient := common.Address{3}
	contract := common.Address{4}
	topic := common.Hash{5}
	ethReceipt := &ethtypes.Receipt{
		Type:              ethtypes.DynamicFeeTxType,
		Status:            ethtypes.ReceiptStatusFailed,
		CumulativeGasUsed: 43_000,
		Bloom:             ethtypes.Bloom{6},
		Logs: []*ethtypes.Log{{
			Address: recipient,
			Topics:  []common.Hash{topic},
			Data:    []byte{7},
			Index:   8,
		}},
		TxHash:            txHash,
		BlockNumber:       big.NewInt(11),
		ContractAddress:   contract,
		GasUsed:           22_000,
		EffectiveGasPrice: big.NewInt(9),
		TransactionIndex:  10,
	}
	result := &BlockResult{
		Receipts: ethtypes.Receipts{ethReceipt},
		Txs: []TxResult{{
			Hash:            txHash,
			Sender:          sender,
			To:              &recipient,
			ContractAddress: contract,
			Err:             vm.ErrExecutionReverted,
		}},
	}

	receipts, err := convertBlockReceipts(finalizeReceiptTestBlock(t, 11, result))

	require.NoError(t, err)
	require.Len(t, receipts, 1)
	receipt := receipts[0]
	require.Equal(t, txHash, receipt.TxHash())
	require.False(t, receipt.Succeeded())
	require.Equal(t, uint8(ethtypes.DynamicFeeTxType), receipt.TxType())
	require.Equal(t, uint64(22_000), receipt.GasUsed())
	require.Equal(t, big.NewInt(9), receipt.EffectiveGasPrice())
	require.Equal(t, sender, receipt.From())
	require.Equal(t, recipient, receipt.To().OrPanic("recipient"))
	require.Equal(t, contract, receipt.ContractAddress().OrPanic("created contract"))
	require.Len(t, receipt.Logs(), 1)
	log := receipt.Logs()[0]
	require.Equal(t, recipient, log.Address())
	require.Equal(t, []common.Hash{topic}, log.Topics())
	require.Equal(t, []byte{7}, log.Data())
}

func TestConvertBlockReceiptsRejectAMissingEffectiveGasPrice(t *testing.T) {
	txHash := common.Hash{1}
	result := &BlockResult{
		Receipts: ethtypes.Receipts{{TxHash: txHash, GasUsed: 1}},
		Txs:      []TxResult{{Hash: txHash, Sender: common.Address{2}}},
	}

	_, err := convertBlockReceipts(finalizeReceiptTestBlock(t, 1, result))
	require.ErrorContains(t, err, "no effective gas price")
}

func TestConvertBlockReceiptsRejectInvalidStatus(t *testing.T) {
	block := finalizeReceiptTestBlock(t, 1, &BlockResult{
		Receipts: ethtypes.Receipts{{Status: uint64(math.MaxUint32) + 1, EffectiveGasPrice: big.NewInt(1)}},
		Txs:      []TxResult{{}},
	})
	_, err := convertBlockReceipts(block)
	require.ErrorContains(t, err, "status")
}

// The pooled and serial paths must convert the same finalized transactions.
func TestParallelReceiptConversionMatchesSerial(t *testing.T) {
	const txs = 3 * occParallelReceiptThreshold
	result := &BlockResult{}
	rejected := 0
	for i := range txs {
		hash := common.BigToHash(big.NewInt(int64(i) + 1))
		result.Receipts = append(result.Receipts, &ethtypes.Receipt{
			TxHash:            hash,
			Status:            ethtypes.ReceiptStatusSuccessful,
			EffectiveGasPrice: big.NewInt(1),
			TransactionIndex:  uint(i),
		})
		tx := TxResult{Hash: hash, Sender: common.Address{byte(i)}, Status: ethtypes.ReceiptStatusSuccessful}
		switch i % 3 {
		case 1:
			tx.Rejected, tx.Err = true, core.ErrNonceTooHigh
			rejected++
		case 2:
			tx.Rejected, tx.Err = true, core.ErrNonceTooLow
			rejected++
		}
		result.Txs = append(result.Txs, tx)
	}
	executor := NewExecutor(Config{OCCWorkers: 4})
	defer executor.Close()

	block := finalizeReceiptTestBlock(t, 7, result)
	serial, err := convertBlockReceipts(block)
	require.NoError(t, err)
	parallel, err := executor.convertBlockReceiptsParallel(t.Context(), block)
	require.NoError(t, err)

	require.Equal(t, serial, parallel)
	require.Len(t, parallel, txs-rejected, "rejected attempts must store no receipts")
	for i := range parallel {
		require.Equal(t, result.Txs[3*i].Hash, parallel[i].TxHash())
	}
}

// The receipt hash submitted for a block commits to the receipts of every transaction but the rejected ones.
func TestExecutorSubmitsTheReceiptsOfNonceConsumingTransactions(t *testing.T) {
	chainID := big.NewInt(testChainID)
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	recipient := testAddress(0xa6)
	state := NewMemoryState()
	state.SetBalance(sender, big.NewInt(testFundedBalanceWei))

	type report struct {
		blockHeight uint64
		receiptHash apphash.ReceiptHash
	}
	reported := make(chan report, 1)
	hasher, err := receipthash.NewReceiptHasher(t.Context(), receipthash.DefaultReceiptHasherConfig(),
		func(_ context.Context, blockHeight uint64, receiptHash apphash.ReceiptHash) error {
			reported <- report{blockHeight: blockHeight, receiptHash: receiptHash}
			return nil
		})
	require.NoError(t, err)
	executor := NewExecutor(Config{}, withTestState(state))
	executor.receiptHasher = hasher

	result, err := executor.ExecuteBlock(t.Context(), BlockRequest{
		Context:    blockContext(chainID),
		TxsOrdered: true,
		Txs: []abevm.RawTx{
			signLegacyTx(t, key, chainID, 0, &recipient, big.NewInt(5), nil),
			signLegacyTx(t, key, chainID, 0, &recipient, big.NewInt(9), nil),
			signLegacyTx(t, key, chainID, 1, &recipient, big.NewInt(6), nil),
		},
	})
	require.NoError(t, err)
	defer result.Release()
	require.NoError(t, hasher.Close())

	require.True(t, result.Txs[1].Rejected)
	first, err := receipthash.ConvertEthReceiptToHashableReceipt(result.Receipts[0], sender, utils.Some(recipient))
	require.NoError(t, err)
	second, err := receipthash.ConvertEthReceiptToHashableReceipt(result.Receipts[2], sender, utils.Some(recipient))
	require.NoError(t, err)
	want := receipthash.ComputeReceiptHash([]receipthash.HashableReceipt{first, second})
	require.Equal(t, report{blockHeight: 1, receiptHash: want}, <-reported)
}

// The receipts stored for a block reproduce the receipt hash submitted for it, so the hash can be recomputed from the
// receipt store.
func TestStoredReceiptsReproduceTheSubmittedReceiptHash(t *testing.T) {
	chainID := big.NewInt(testChainID)
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	recipient := testAddress(0xa6)
	state := NewMemoryState()
	state.SetBalance(sender, big.NewInt(testFundedBalanceWei))

	reported := make(chan apphash.ReceiptHash, 1)
	hasher, err := receipthash.NewReceiptHasher(t.Context(), receipthash.DefaultReceiptHasherConfig(),
		func(_ context.Context, _ uint64, receiptHash apphash.ReceiptHash) error {
			reported <- receiptHash
			return nil
		})
	require.NoError(t, err)
	store := NewMemoryReceiptStore()
	executor := NewExecutor(Config{}, withTestState(state))
	executor.receiptHasher = hasher
	executor.receiptStore = store

	result, err := executor.ExecuteBlock(t.Context(), BlockRequest{
		Context:    blockContext(chainID),
		TxsOrdered: true,
		Txs: []abevm.RawTx{
			signLegacyTx(t, key, chainID, 0, &recipient, big.NewInt(5), nil),
			signLegacyTx(t, key, chainID, 0, &recipient, big.NewInt(9), nil),
			signLegacyTx(t, key, chainID, 1, &recipient, big.NewInt(6), nil),
		},
	})
	require.NoError(t, err)
	defer result.Release()
	require.NoError(t, hasher.Close())

	found, err := store.GetBlockReceipts(1)
	require.NoError(t, err)
	stored := found.OrPanic("block 1 receipts")
	require.Len(t, stored, 2, "the rejected transaction stores no receipt")
	receipts := make([]receipthash.HashableReceipt, len(stored))
	for i := range stored {
		receipts[i] = stored[i].Receipt
	}
	require.Equal(t, <-reported, receipthash.ComputeReceiptHash(receipts))
}

func finalizeReceiptTestBlock(t *testing.T, number uint64, result *BlockResult) finalizedBlock {
	t.Helper()
	input := OrderedBlock{Context: BlockContext{Number: number}}
	for i, tx := range result.Txs {
		input.Txs = append(input.Txs, abevm.TestEvmTx(ethtypes.NewTx(&ethtypes.LegacyTx{Nonce: uint64(i), To: tx.To}), tx.Sender))
	}
	block, err := finalizeBlock(input, result)
	require.NoError(t, err)
	return block
}
