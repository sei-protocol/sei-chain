package rpc

import (
	"context"
	"crypto/ecdsa"
	"fmt"
	"math/big"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	ethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/evmonly"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/rpc/coretypes"
)

// TestBlockGasUsedMatchesListedReceipts checks that a block whose lane transactions are duplicated,
// reordered, gapped and rejected reports a gasUsed equal to the sum of the receipts of the
// transactions it lists, each at its receipt's index.
func TestBlockGasUsedMatchesListedReceipts(t *testing.T) {
	for _, workers := range []int{1, 4} {
		t.Run(fmt.Sprintf("workers=%d", workers), func(t *testing.T) {
			chainID := big.NewInt(713700)
			chainConfig := evmonly.DefaultChainConfig()
			chainConfig.ChainID = chainID
			a, b, unfunded := testKey(t), testKey(t), testKey(t)
			a0, rawA0 := signedTransfer(t, chainID, a, 0, 1_000_000_000, big.NewInt(1))
			a1, rawA1 := signedTransfer(t, chainID, a, 1, 1_000_000_000, big.NewInt(1))
			a3, rawA3 := signedTransfer(t, chainID, a, 3, 1_000_000_000, big.NewInt(1))
			b0, rawB0 := signedTransfer(t, chainID, b, 0, 3_000_000_000, big.NewInt(1))
			broke, rawBroke := signedTransfer(t, chainID, unfunded, 0, 2_000_000_000, new(big.Int).Lsh(big.NewInt(1), 200))
			// Lane order: a0 twice (two lanes carried it), a3 after a nonce gap, and b0 and broke
			// outbidding a0, so canonical ordering moves them ahead. broke cannot pay and is rejected.
			lanes := []abevm.RawTx{rawA0, rawA1, rawA0, rawA3, rawBroke, rawB0}
			executed := []*ethtypes.Transaction{b0, a0, a1}

			initial := evmonly.NewMemoryState()
			for _, key := range []*ecdsa.PrivateKey{a, b} {
				initial.SetBalance(crypto.PubkeyToAddress(key.PublicKey), big.NewInt(1_000_000_000_000_000_000))
			}
			receipts := evmonly.NewMemoryReceiptStore()
			executor := evmonly.NewExecutor(evmonly.Config{ChainConfig: chainConfig, OCCWorkers: workers},
				evmonly.WithStore(evmonly.NewMemoryStore(initial)), evmonly.WithReceiptStore(receipts))
			defer executor.Close()
			blockCtx := evmonly.BlockContext{Number: 1, Time: 1_700_000_000, GasLimit: 1_000_000, ChainID: chainID,
				BaseFee: new(big.Int), BlobBaseFee: big.NewInt(1), BlockHash: common.Hash{1}}
			result, err := executor.ExecuteBlock(t.Context(), evmonly.BlockRequest{Context: blockCtx, Txs: lanes})
			require.NoError(t, err)
			result.Release()

			block := &abevm.EvmBlock{Height: 1, Hash: blockCtx.BlockHash, Time: time.Unix(int64(blockCtx.Time), 0), Txs: executedBody(t, receipts, lanes)}
			backend := fixedGasLimitBackend(t, blockCtx.GasLimit, func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) { return block, nil })
			backend.blockNumber = func() uint64 { return 1 }
			backend.chainConfig = func() *params.ChainConfig { return chainConfig }
			handler, err := newHandler(backend, receipts, noRPCLimits)
			require.NoError(t, err)
			defer handler.Stop()
			server := httptest.NewServer(pinHeadPerRequest(backend, handler))
			defer server.Close()
			client, err := ethrpc.DialHTTP(server.URL)
			require.NoError(t, err)
			defer client.Close()

			var header struct {
				GasUsed      hexutil.Uint64 `json:"gasUsed"`
				Transactions []struct {
					Hash             common.Hash    `json:"hash"`
					TransactionIndex hexutil.Uint64 `json:"transactionIndex"`
				} `json:"transactions"`
			}
			require.NoError(t, client.CallContext(t.Context(), &header, "eth_getBlockByNumber", "0x1", true))
			require.Len(t, header.Transactions, len(executed))
			var sum uint64
			for i, listed := range header.Transactions {
				require.Equal(t, executed[i].Hash(), listed.Hash)
				require.Equal(t, hexutil.Uint64(i), listed.TransactionIndex)
				var receipt struct {
					GasUsed          hexutil.Uint64 `json:"gasUsed"`
					TransactionIndex hexutil.Uint64 `json:"transactionIndex"`
				}
				require.NoError(t, client.CallContext(t.Context(), &receipt, "eth_getTransactionReceipt", listed.Hash))
				require.Equal(t, hexutil.Uint64(i), receipt.TransactionIndex)
				sum += uint64(receipt.GasUsed)
				var byHash struct {
					Hash common.Hash `json:"hash"`
				}
				require.NoError(t, client.CallContext(t.Context(), &byHash, "eth_getTransactionByHash", listed.Hash))
				require.Equal(t, listed.Hash, byHash.Hash)
				var atIndex struct {
					Hash common.Hash `json:"hash"`
				}
				require.NoError(t, client.CallContext(t.Context(), &atIndex, "eth_getTransactionByBlockNumberAndIndex", "0x1", hexutil.Uint(i)))
				require.Equal(t, listed.Hash, atIndex.Hash)
			}
			require.Equal(t, uint64(3*21_000), sum)
			require.Equal(t, hexutil.Uint64(sum), header.GasUsed)

			var count hexutil.Uint
			require.NoError(t, client.CallContext(t.Context(), &count, "eth_getBlockTransactionCountByNumber", "0x1"))
			require.Equal(t, hexutil.Uint(len(executed)), count)
			var blockReceipts []struct {
				GasUsed hexutil.Uint64 `json:"gasUsed"`
			}
			require.NoError(t, client.CallContext(t.Context(), &blockReceipts, "eth_getBlockReceipts", "0x1"))
			require.Len(t, blockReceipts, len(executed))
			var receiptsSum uint64
			for _, receipt := range blockReceipts {
				receiptsSum += uint64(receipt.GasUsed)
			}
			require.Equal(t, sum, receiptsSum)

			for _, dropped := range []*ethtypes.Transaction{a3, broke} {
				var missing map[string]any
				require.NoError(t, client.CallContext(t.Context(), &missing, "eth_getTransactionByHash", dropped.Hash()))
				require.Nil(t, missing)
			}
		})
	}
}

// executedBody returns the block body the router serves: the stored transaction hashes in execution
// order, each resolved to its bytes in the lane transactions.
func executedBody(t *testing.T, receipts *evmonly.MemoryReceiptStore, lanes []abevm.RawTx) []abevm.RawTx {
	t.Helper()
	hashes, err := receipts.GetBlockTxHashes(1)
	require.NoError(t, err)
	byHash := make(map[common.Hash]abevm.RawTx, len(lanes))
	for _, raw := range lanes {
		byHash[raw.Hash()] = raw
	}
	var body []abevm.RawTx
	for _, hash := range hashes.OrPanic("executed block") {
		raw, ok := byHash[hash]
		require.True(t, ok, "receipt transaction %s is missing from the lanes", hash)
		body = append(body, raw)
	}
	return body
}

func testKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	return key
}

func signedTransfer(t *testing.T, chainID *big.Int, key *ecdsa.PrivateKey, nonce uint64, gasPrice int64, value *big.Int) (*ethtypes.Transaction, abevm.RawTx) {
	t.Helper()
	to := common.HexToAddress("0x1000000000000000000000000000000000000001")
	tx, err := ethtypes.SignTx(ethtypes.NewTx(&ethtypes.LegacyTx{
		Nonce: nonce, GasPrice: big.NewInt(gasPrice), Gas: 21_000, To: &to, Value: value,
	}), ethtypes.LatestSignerForChainID(chainID), key)
	require.NoError(t, err)
	raw, err := tx.MarshalBinary()
	require.NoError(t, err)
	return tx, raw
}
