package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/export"
	"github.com/ethereum/go-ethereum/params"
	ethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash"
	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash/receipttest"
	"github.com/sei-protocol/sei-chain/giga/evmonly"
	"github.com/sei-protocol/sei-chain/giga/evmonly/rpc/rpcerr"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/rpc/coretypes"
)

// Current-state tags read the nonce after the head.
func TestGetTransactionCountCurrentState(t *testing.T) {
	address := common.HexToAddress("0x1000000000000000000000000000000000000001")
	backend := &testBackend{
		blockNumber: func() uint64 { return 9 },
		transactionCountAt: func(_ common.Address, height int64) (uint64, error) {
			require.Equal(t, int64(9), height)
			return 7, nil
		},
	}
	api := &txAPI{backend: backend}

	for _, tag := range []ethrpc.BlockNumberOrHash{
		ethrpc.BlockNumberOrHashWithNumber(ethrpc.LatestBlockNumber),
		ethrpc.BlockNumberOrHashWithNumber(ethrpc.SafeBlockNumber),
		ethrpc.BlockNumberOrHashWithNumber(ethrpc.FinalizedBlockNumber),
	} {
		got, err := api.GetTransactionCount(t.Context(), address, tag)
		require.NoError(t, err)
		require.Equal(t, hexutil.Uint64(7), *got)
	}
}

func TestGetTransactionCountPending(t *testing.T) {
	address := common.HexToAddress("0x1000000000000000000000000000000000000001")
	pending := ethrpc.BlockNumberOrHashWithNumber(ethrpc.PendingBlockNumber)
	t.Run("backend nonce", func(t *testing.T) {
		ctx := t.Context()
		api := &txAPI{backend: &testBackend{
			pendingNonce: func(gotCtx context.Context, got common.Address) (uint64, error) {
				require.Equal(t, ctx, gotCtx)
				require.Equal(t, address, got)
				return 5, nil
			},
		}}
		got, err := api.GetTransactionCount(ctx, address, pending)
		require.NoError(t, err)
		require.Equal(t, hexutil.Uint64(5), *got)
	})
	t.Run("backend error", func(t *testing.T) {
		want := errors.New("nonce unavailable")
		api := &txAPI{backend: &testBackend{
			pendingNonce: func(context.Context, common.Address) (uint64, error) { return 0, want },
		}}
		got, err := api.GetTransactionCount(t.Context(), address, pending)
		require.ErrorIs(t, err, want)
		require.Nil(t, got)
	})
}

func TestGetTransactionCountReadsNumberedBlocksFromHistory(t *testing.T) {
	address := common.HexToAddress("0x1000000000000000000000000000000000000001")
	api := &txAPI{backend: &testBackend{
		blockNumber: func() uint64 { return 9 },
		transactionCountAt: func(got common.Address, height int64) (uint64, error) {
			require.Equal(t, address, got)
			return uint64(height), nil //nolint:gosec // test heights are small
		},
	}}

	for height, want := range map[ethrpc.BlockNumber]hexutil.Uint64{ethrpc.EarliestBlockNumber: 1, 0: 1, 8: 8, 9: 9} {
		got, err := api.GetTransactionCount(t.Context(), address, ethrpc.BlockNumberOrHashWithNumber(height))
		require.NoError(t, err)
		require.Equal(t, want, *got, "block %d", height)
	}
	_, err := api.GetTransactionCount(t.Context(), address, ethrpc.BlockNumberOrHash{})
	require.ErrorIs(t, err, errBlockNotSpecified)
}

func TestGetTransactionCountEndToEnd(t *testing.T) {
	address := common.HexToAddress("0x1000000000000000000000000000000000000001")
	backend := &testBackend{transactionCountAt: func(common.Address, int64) (uint64, error) { return 3, nil }}
	handler, err := newHandler(withStore(backend, evmonly.NewMemoryReceiptStore()), noRPCLimits)
	require.NoError(t, err)
	t.Cleanup(handler.Stop)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := ethrpc.DialHTTP(server.URL)
	require.NoError(t, err)
	t.Cleanup(client.Close)

	var got hexutil.Uint64
	require.NoError(t, client.CallContext(t.Context(), &got, "eth_getTransactionCount", address, "latest"))
	require.Equal(t, hexutil.Uint64(3), got)
}

func TestGetTransactionReceipt(t *testing.T) {
	blockHash := common.HexToHash("0xabcd")
	sender := crypto.PubkeyToAddress(receipttest.DummyReceiptKey().PublicKey)
	recipient := common.HexToAddress("0x2000000000000000000000000000000000000002")
	logAddress := common.HexToAddress("0x3000000000000000000000000000000000000003")
	topic := common.HexToHash("0x4567")
	bloom := ethtypes.CreateBloom(&ethtypes.Receipt{
		Logs: []*ethtypes.Log{{Address: logAddress, Topics: []common.Hash{topic}}},
	})
	builder := receipttest.NewDummyReceiptBuilder(0)
	builder.TxType = ethtypes.DynamicFeeTxType
	builder.To = utils.Some(recipient)
	builder.GasUsed = 22_000
	builder.EffectiveGasPrice = big.NewInt(17)
	builder.Logs = []receipttest.DummyLog{
		{Address: logAddress, Topics: []common.Hash{topic}, Data: []byte{4, 5, 6}},
	}
	tx, receipt := builder.Build(t)
	txHash := tx.Hash()
	// Two receipts ahead of it put the receipt at index 2, after 21,000 gas and 3 logs.
	ahead1 := receipttest.NewDummyReceiptBuilder(1)
	ahead1.GasUsed = 10_000
	ahead1.Logs = []receipttest.DummyLog{{Address: logAddress}}
	ahead2 := receipttest.NewDummyReceiptBuilder(2)
	ahead2.GasUsed = 11_000
	ahead2.Logs = []receipttest.DummyLog{{Address: logAddress}, {Address: logAddress}}
	_, aheadReceipt1 := ahead1.Build(t)
	_, aheadReceipt2 := ahead2.Build(t)
	store := evmonly.NewMemoryReceiptStore()
	storeReceipts(t, store, 7, aheadReceipt1, aheadReceipt2, receipt)

	backend := &testBackend{
		block: func(_ context.Context, req *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
			require.NotNil(t, req.Height)
			require.Equal(t, coretypes.Int64(7), *req.Height)
			return &abevm.EvmBlock{Hash: blockHash}, nil
		},
	}
	handler, err := newHandler(withStore(backend, store), noRPCLimits)
	require.NoError(t, err)
	t.Cleanup(handler.Stop)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := ethrpc.DialHTTP(server.URL)
	require.NoError(t, err)
	t.Cleanup(client.Close)

	var got struct {
		BlockHash         common.Hash     `json:"blockHash"`
		BlockNumber       hexutil.Uint64  `json:"blockNumber"`
		ContractAddress   *common.Address `json:"contractAddress"`
		CumulativeGasUsed hexutil.Uint64  `json:"cumulativeGasUsed"`
		EffectiveGasPrice *hexutil.Big    `json:"effectiveGasPrice"`
		From              common.Address  `json:"from"`
		GasUsed           hexutil.Uint64  `json:"gasUsed"`
		Logs              []*ethtypes.Log `json:"logs"`
		LogsBloom         ethtypes.Bloom  `json:"logsBloom"`
		Status            hexutil.Uint64  `json:"status"`
		To                *common.Address `json:"to"`
		TransactionHash   common.Hash     `json:"transactionHash"`
		TransactionIndex  hexutil.Uint64  `json:"transactionIndex"`
		Type              hexutil.Uint64  `json:"type"`
	}
	require.NoError(t, client.CallContext(t.Context(), &got, "eth_getTransactionReceipt", txHash))
	require.Equal(t, blockHash, got.BlockHash)
	require.Equal(t, hexutil.Uint64(7), got.BlockNumber)
	require.Nil(t, got.ContractAddress)
	require.Equal(t, hexutil.Uint64(43_000), got.CumulativeGasUsed)
	require.Equal(t, big.NewInt(17), got.EffectiveGasPrice.ToInt())
	require.Equal(t, sender, got.From)
	require.Equal(t, hexutil.Uint64(22_000), got.GasUsed)
	require.Equal(t, bloom, got.LogsBloom)
	require.Equal(t, hexutil.Uint64(ethtypes.ReceiptStatusSuccessful), got.Status)
	require.NotNil(t, got.To)
	require.Equal(t, recipient, *got.To)
	require.Equal(t, txHash, got.TransactionHash)
	require.Equal(t, hexutil.Uint64(2), got.TransactionIndex)
	require.Equal(t, hexutil.Uint64(ethtypes.DynamicFeeTxType), got.Type)
	require.Len(t, got.Logs, 1)
	require.Equal(t, logAddress, got.Logs[0].Address)
	require.Equal(t, []common.Hash{topic}, got.Logs[0].Topics)
	require.Equal(t, []byte{4, 5, 6}, got.Logs[0].Data)
	require.Equal(t, uint64(7), got.Logs[0].BlockNumber)
	require.Equal(t, blockHash, got.Logs[0].BlockHash)
	require.Equal(t, txHash, got.Logs[0].TxHash)
	require.Equal(t, uint(2), got.Logs[0].TxIndex)
	require.Equal(t, uint(3), got.Logs[0].Index)

	var missing map[string]any
	require.NoError(t, client.CallContext(t.Context(), &missing, "eth_getTransactionReceipt", common.Hash{9}))
	require.Nil(t, missing)
}

func TestGetTransactionReceiptReturnsNullBeforeBlockCommit(t *testing.T) {
	tx, receipt := receipttest.NewDummyReceiptBuilder(0).Build(t)
	txHash := tx.Hash()
	store := evmonly.NewMemoryReceiptStore()
	storeReceipts(t, store, 7, receipt)
	backend := &testBackend{
		block: func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
			return nil, nil
		},
	}

	got, err := (&txAPI{backend: withStore(backend, store)}).GetTransactionReceipt(t.Context(), txHash)

	require.NoError(t, err)
	require.Nil(t, got)
}

// testChainConfig returns the chain configuration evmOnlyApplication builds:
// every fork active from genesis, chain ID set to chainID.
func testChainConfig(chainID *big.Int) *params.ChainConfig {
	cfg := *params.AllDevChainProtocolChanges
	cfg.ChainID = chainID
	return &cfg
}

func TestGetTransactionByHash(t *testing.T) {
	key, err := crypto.HexToECDSA("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	to := common.HexToAddress("0x2000000000000000000000000000000000000002")
	chainID := big.NewInt(713700)
	unsigned := ethtypes.NewTx(&ethtypes.DynamicFeeTx{
		ChainID:   chainID,
		Nonce:     5,
		GasTipCap: big.NewInt(1_500_000_000),
		GasFeeCap: big.NewInt(2_000_000_000),
		Gas:       50_000,
		To:        &to,
		Value:     big.NewInt(7),
		Data:      []byte{0xde, 0xad, 0xbe, 0xef},
	})
	tx, err := ethtypes.SignTx(unsigned, ethtypes.LatestSignerForChainID(chainID), key)
	require.NoError(t, err)
	raw, err := tx.MarshalBinary()
	require.NoError(t, err)

	blockHash := common.HexToHash("0xabcd")
	blockTime := time.Unix(1_700_000_000, 0)
	store := evmonly.NewMemoryReceiptStore()
	storeReceipts(t, store, 9, append(fillerReceipts(t, 1, 21_000), txReceipt(t, tx, sender, 21_000))...)

	chainConfig := testChainConfig(chainID)
	backend := &testBackend{
		block: func(_ context.Context, req *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
			require.NotNil(t, req.Height)
			require.Equal(t, coretypes.Int64(9), *req.Height)
			return &abevm.EvmBlock{
				Hash: blockHash,
				Time: blockTime,
				Txs:  []abevm.RawTx{abevm.RawTx("some other transaction"), raw},
			}, nil
		},
		chainConfig: func() *params.ChainConfig { return chainConfig },
		baseFee:     func() *big.Int { return new(big.Int) },
	}

	got, err := (&txAPI{backend: withStore(backend, store)}).GetTransactionByHash(t.Context(), tx.Hash())

	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, tx.Hash(), got.Hash)
	require.Equal(t, hexutil.Uint64(5), got.Nonce)
	require.Equal(t, hexutil.Uint64(50_000), got.Gas)
	require.Equal(t, sender, got.From)
	require.Equal(t, &to, got.To)
	require.Equal(t, big.NewInt(7), got.Value.ToInt())
	require.Equal(t, hexutil.Bytes{0xde, 0xad, 0xbe, 0xef}, got.Input)
	require.Equal(t, big.NewInt(2_000_000_000), got.GasFeeCap.ToInt())
	require.Equal(t, big.NewInt(1_500_000_000), got.GasTipCap.ToInt())
	require.NotNil(t, got.BlockHash)
	require.Equal(t, blockHash, *got.BlockHash)
	require.NotNil(t, got.BlockNumber)
	require.Equal(t, big.NewInt(9), got.BlockNumber.ToInt())
	require.NotNil(t, got.TransactionIndex)
	require.Equal(t, hexutil.Uint64(1), *got.TransactionIndex)
}

func TestGetTransactionByHashPatchesFromWhenSenderDoesNotRecover(t *testing.T) {
	sender := common.HexToAddress("0x1000000000000000000000000000000000000001")
	to := common.HexToAddress("0x2000000000000000000000000000000000000002")
	// A legacy transaction protected (EIP-155) for a different chain ID than
	// the backend's chain config fails sender recovery against that config's
	// signer, exercising the same edge case evmrpc's transaction API patches
	// from the receipt.
	unsigned := ethtypes.NewTx(&ethtypes.LegacyTx{
		Nonce:    1,
		GasPrice: big.NewInt(1_000_000_000),
		Gas:      21_000,
		To:       &to,
		Value:    big.NewInt(1),
	})
	key, err := crypto.HexToECDSA("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	require.NoError(t, err)
	tx, err := ethtypes.SignTx(unsigned, ethtypes.NewEIP155Signer(big.NewInt(999)), key)
	require.NoError(t, err)
	raw, err := tx.MarshalBinary()
	require.NoError(t, err)

	store := evmonly.NewMemoryReceiptStore()
	storeReceipts(t, store, 3, txReceipt(t, tx, sender, 21_000))
	chainConfig := testChainConfig(big.NewInt(713700))
	backend := &testBackend{
		block: func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
			return &abevm.EvmBlock{
				Hash: common.HexToHash("0xabcd"),
				Time: time.Unix(1_700_000_000, 0),
				Txs:  []abevm.RawTx{raw},
			}, nil
		},
		chainConfig: func() *params.ChainConfig { return chainConfig },
		baseFee:     func() *big.Int { return new(big.Int) },
	}

	got, err := (&txAPI{backend: withStore(backend, store)}).GetTransactionByHash(t.Context(), tx.Hash())

	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, sender, got.From)
}

func TestGetTransactionByHashReturnsNullForUnknownHash(t *testing.T) {
	backend := &testBackend{
		block: func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
			t.Fatal("block lookup reached for an unknown hash")
			return nil, nil
		},
	}
	got, err := (&txAPI{backend: withStore(backend, evmonly.NewMemoryReceiptStore())}).GetTransactionByHash(t.Context(), common.Hash{9})
	require.NoError(t, err)
	require.Nil(t, got)
}

func TestGetTransactionByHashReturnsNullBeforeBlockCommit(t *testing.T) {
	tx, receipt := receipttest.NewDummyReceiptBuilder(0).Build(t)
	txHash := tx.Hash()
	store := evmonly.NewMemoryReceiptStore()
	storeReceipts(t, store, 7, receipt)
	backend := &testBackend{
		block: func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
			return nil, nil
		},
	}

	got, err := (&txAPI{backend: withStore(backend, store)}).GetTransactionByHash(t.Context(), txHash)

	require.NoError(t, err)
	require.Nil(t, got)
}

// A transaction is answered by the status of its block's base fee: null while that base fee is above the head, and an
// error once it is pruned or when this node does not store it.
func TestGetTransactionByHashFollowsItsBlocksBaseFeeStatus(t *testing.T) {
	tx, receipt := receipttest.NewDummyReceiptBuilder(0).Build(t)
	raw, err := tx.MarshalBinary()
	require.NoError(t, err)
	store := evmonly.NewMemoryReceiptStore()
	storeReceipts(t, store, 7, receipt)
	tests := []struct {
		name    string
		status  abevm.BlockStatus
		wantErr string
	}{
		{name: "above head", status: abevm.BlockAboveHead},
		{name: "pruned", status: abevm.BlockPruned, wantErr: "height is not available (requested height: 7)"},
		{name: "not stored", status: abevm.DataTypeNotStored, wantErr: "this node does not store the base fee of block 7"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			backend := &testBackend{
				// The block carries its base fee, so only the transaction's own lookup reads baseFeesAt.
				block: func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
					return &abevm.EvmBlock{
						Height:  7,
						Time:    time.Unix(1_700_000_000, 0),
						Txs:     []abevm.RawTx{raw},
						BaseFee: new(big.Int),
					}, nil
				},
				baseFeesAt: map[uint64]abevm.BaseFee{7: {Status: tt.status}},
			}

			got, err := (&txAPI{backend: withStore(backend, store)}).GetTransactionByHash(t.Context(), tx.Hash())

			require.Nil(t, got)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			requireErrorCode(t, err, rpcerr.CodeResourceUnavailable)
			require.EqualError(t, err, tt.wantErr)
		})
	}
}

func TestGetTransactionByHashEndToEnd(t *testing.T) {
	tx, raw := testSignedTransaction(t)
	sender, err := ethtypes.Sender(ethtypes.LatestSignerForChainID(big.NewInt(713700)), tx)
	require.NoError(t, err)
	blockHash := common.HexToHash("0xabcd")
	store := evmonly.NewMemoryReceiptStore()
	storeReceipts(t, store, 4, txReceipt(t, tx, sender, 21_000))
	chainConfig := testChainConfig(big.NewInt(713700))
	backend := &testBackend{
		block: func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
			return &abevm.EvmBlock{
				Hash: blockHash,
				Time: time.Unix(1_700_000_000, 0),
				Txs:  []abevm.RawTx{raw},
			}, nil
		},
		chainConfig: func() *params.ChainConfig { return chainConfig },
		baseFee:     func() *big.Int { return new(big.Int) },
	}
	handler, err := newHandler(withStore(backend, store), noRPCLimits)
	require.NoError(t, err)
	t.Cleanup(handler.Stop)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := ethrpc.DialHTTP(server.URL)
	require.NoError(t, err)
	t.Cleanup(client.Close)

	var got export.RPCTransaction
	require.NoError(t, client.CallContext(t.Context(), &got, "eth_getTransactionByHash", tx.Hash()))
	require.Equal(t, tx.Hash(), got.Hash)
	require.Equal(t, sender, got.From)
	require.Equal(t, hexutil.Uint64(0), got.Nonce)
	require.Equal(t, hexutil.Uint64(21_000), got.Gas)
	require.Equal(t, big.NewInt(1_000_000_000), got.GasPrice.ToInt())
	require.Equal(t, big.NewInt(1), got.Value.ToInt())
	require.NotNil(t, got.BlockHash)
	require.Equal(t, blockHash, *got.BlockHash)

	var missing *export.RPCTransaction
	require.NoError(t, client.CallContext(t.Context(), &missing, "eth_getTransactionByHash", common.Hash{9}))
	require.Nil(t, missing)
}

func TestLookupFinalizedTxSurfacesStoreAndBlockErrors(t *testing.T) {
	tx, receipt := receipttest.NewDummyReceiptBuilder(0).Build(t)
	txHash := tx.Hash()
	// Setup: one real receipt so overflow/lookup cases have something to find.
	store := evmonly.NewMemoryReceiptStore()
	storeReceipts(t, store, 7, receipt)

	t.Run("store error", func(t *testing.T) {
		want := errors.New("receipt db closed")
		api := &txAPI{
			backend: &testBackend{store: stubReceiptStore{
				GigaReceiptStore: store,
				get: func(sdk.Context, common.Hash) (utils.Option[receipthash.IndexedReceipt], error) {
					return utils.None[receipthash.IndexedReceipt](), want
				},
			}},
		}

		// Test: lookup hits a store failure.
		got, err := api.GetTransactionReceipt(t.Context(), txHash)

		// Verify: wrapped store error, no receipt.
		require.Nil(t, got)
		require.ErrorIs(t, err, want)
		require.ErrorContains(t, err, "read transaction receipt")
	})

	t.Run("block number exceeds int64", func(t *testing.T) {
		overflowHash := common.Hash{2}
		api := &txAPI{
			backend: &testBackend{store: stubReceiptStore{
				GigaReceiptStore: store,
				get: func(sdk.Context, common.Hash) (utils.Option[receipthash.IndexedReceipt], error) {
					overflowing := receipthash.IndexedReceipt{BlockNumber: math.MaxInt64 + 1}
					return utils.Some(overflowing), nil
				},
			}},
		}

		// Test: receipt's height cannot be passed to Block().
		got, err := api.GetTransactionReceipt(t.Context(), overflowHash)

		// Verify: overflow is an error, not a null result.
		require.Nil(t, got)
		require.ErrorContains(t, err, "exceeds int64")
	})

	t.Run("block lookup error", func(t *testing.T) {
		want := errors.New("block store unavailable")
		api := &txAPI{
			backend: &testBackend{
				block: func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
					return nil, want
				},
				store: store,
			},
		}

		// Test: Block fails with an error other than height-exceeds-head.
		got, err := api.GetTransactionReceipt(t.Context(), txHash)

		// Verify: wrapped block-store error.
		require.Nil(t, got)
		require.ErrorIs(t, err, want)
		require.ErrorContains(t, err, "read receipt block 7")
	})

	t.Run("nil block", func(t *testing.T) {
		api := &txAPI{
			backend: &testBackend{
				block: func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
					return nil, nil
				},
				store: store,
			},
		}

		// Test: Block returns a nil result without error.
		got, err := api.GetTransactionReceipt(t.Context(), txHash)

		// Verify: treated as not-yet-finalized, same as a height miss.
		require.NoError(t, err)
		require.Nil(t, got)
	})
}

func TestGetTransactionByHashRejectsMismatchedIndexAndUndecodableTx(t *testing.T) {
	tx, raw := testSignedTransaction(t)
	store := evmonly.NewMemoryReceiptStore()
	sender := common.HexToAddress("0x1000000000000000000000000000000000000001")
	storeReceipts(t, store, 4, append(fillerReceipts(t, 3, 21_000), txReceipt(t, tx, sender, 21_000))...)

	t.Run("index exceeds block txs", func(t *testing.T) {
		api := &txAPI{
			backend: &testBackend{
				block: func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
					return &abevm.EvmBlock{Txs: []abevm.RawTx{raw}}, nil
				},
				store: store,
			},
		}

		// Test: receipt index 3 into a one-transaction block.
		got, err := api.GetTransactionByHash(t.Context(), tx.Hash())

		// Verify: index mismatch is an error, not a truncated decode.
		require.Nil(t, got)
		require.ErrorContains(t, err, "exceeds block 4 transaction count 1")
	})

	t.Run("undecodable tx bytes", func(t *testing.T) {
		api := &txAPI{
			backend: &testBackend{
				block: func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
					return &abevm.EvmBlock{
						Height: 4,
						Txs:    []abevm.RawTx{abevm.RawTx("not-an-rlp-tx"), abevm.RawTx("x"), abevm.RawTx("y"), abevm.RawTx("z")},
					}, nil
				},
				store: store,
			},
		}

		// Test: the bytes at the receipt index are not a transaction.
		got, err := api.GetTransactionByHash(t.Context(), tx.Hash())

		// Verify: decode error names the block and index.
		require.Nil(t, got)
		require.ErrorContains(t, err, "decode transaction at block 4 index 3")
	})
}

func TestGetTransactionByHashSurfacesBackendErrors(t *testing.T) {
	tx, raw, receipt := builtTransaction(t, receipttest.NewDummyReceiptBuilder(0))
	store := evmonly.NewMemoryReceiptStore()
	storeReceipts(t, store, 4, receipt)

	t.Run("negative block time", func(t *testing.T) {
		api := &txAPI{
			backend: &testBackend{
				block: func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
					return &abevm.EvmBlock{Time: time.Unix(-1, 0), Txs: []abevm.RawTx{raw}}, nil
				},
				chainConfig: func() *params.ChainConfig { return testChainConfig(big.NewInt(713700)) },
				store:       store,
			},
		}

		// Test: block timestamp cannot be a uint64.
		got, err := api.GetTransactionByHash(t.Context(), tx.Hash())

		// Verify: negative time is rejected.
		require.Nil(t, got)
		require.ErrorContains(t, err, "time is negative")
	})

}

func TestGetTransactionReceiptIncludesContractAddress(t *testing.T) {
	blockHash := common.HexToHash("0xabcd")
	created := common.HexToAddress("0x4000000000000000000000000000000000000004")
	builder := receipttest.NewDummyReceiptBuilder(0)
	builder.To = utils.None[common.Address]()
	builder.ContractAddress = utils.Some(created)
	tx, receipt := builder.Build(t)
	txHash := tx.Hash()
	store := evmonly.NewMemoryReceiptStore()
	storeReceipts(t, store, 7, receipt)
	api := &txAPI{
		backend: &testBackend{
			block: func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
				return &abevm.EvmBlock{Hash: blockHash}, nil
			},
			store: store,
		},
	}

	// Test: receipt of a contract creation.
	got, err := api.GetTransactionReceipt(t.Context(), txHash)

	// Verify: contract address is set.
	require.NoError(t, err)
	require.Equal(t, &created, got["contractAddress"])
	require.Empty(t, got["logs"])
}

func TestGetRawTransactionByHash(t *testing.T) {
	tx, raw, receipt := builtTransaction(t, receipttest.NewDummyReceiptBuilder(0))
	pending, pendingReceipt := receipttest.NewDummyReceiptBuilder(1).Build(t)
	pendingHash := pending.Hash()
	store := evmonly.NewMemoryReceiptStore()
	storeReceipts(t, store, 4, append(fillerReceipts(t, 1, 21_000), receipt)...)
	storeReceipts(t, store, 7, pendingReceipt)
	txs := []abevm.RawTx{abevm.RawTx("some other transaction"), raw}
	api := &txAPI{
		backend: &testBackend{
			block: func(_ context.Context, req *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
				if *req.Height == 7 {
					return nil, nil
				}
				return &abevm.EvmBlock{Height: 4, Txs: txs}, nil
			},
			store: store,
		},
	}

	got, err := api.GetRawTransactionByHash(t.Context(), tx.Hash())
	require.NoError(t, err)
	want, err := tx.MarshalBinary()
	require.NoError(t, err)
	require.Equal(t, hexutil.Bytes(want), got)

	got, err = api.GetRawTransactionByHash(t.Context(), common.Hash{9})
	require.NoError(t, err)
	require.Nil(t, got, "an unknown hash returns no bytes")

	got, err = api.GetRawTransactionByHash(t.Context(), pendingHash)
	require.NoError(t, err)
	require.Nil(t, got, "a transaction whose block is not finalized returns no bytes")

	txs = txs[:1]
	got, err = api.GetRawTransactionByHash(t.Context(), tx.Hash())
	require.Nil(t, got)
	require.ErrorContains(t, err, "exceeds block 4 transaction count 1")
}

func TestHandlerEncodesRawTransactions(t *testing.T) {
	tx, raw, receipt := builtTransaction(t, receipttest.NewDummyReceiptBuilder(0))
	store := evmonly.NewMemoryReceiptStore()
	storeReceipts(t, store, 4, receipt)
	backend := &testBackend{
		block: func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
			return &abevm.EvmBlock{Height: 4, Txs: []abevm.RawTx{raw}}, nil
		},
	}
	handler, err := newHandler(withStore(backend, store), noRPCLimits)
	require.NoError(t, err)
	t.Cleanup(handler.Stop)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := ethrpc.DialHTTP(server.URL)
	require.NoError(t, err)
	t.Cleanup(client.Close)

	var got json.RawMessage
	require.NoError(t, client.CallContext(t.Context(), &got, "eth_getRawTransactionByHash", tx.Hash()))
	require.JSONEq(t, `"`+hexutil.Encode(raw)+`"`, string(got))

	require.NoError(t, client.CallContext(t.Context(), &got, "eth_getRawTransactionByHash", common.Hash{9}))
	require.JSONEq(t, `"0x"`, string(got), "an unknown hash returns no bytes, as geth does")
}
