package rpc

import (
	"context"
	"errors"
	"math"
	"math/big"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	receiptfixture "github.com/sei-protocol/sei-chain/sei-db/receipt_db/testutil"

	"github.com/holiman/uint256"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/export"
	"github.com/ethereum/go-ethereum/params"
	ethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/evmonly"
	"github.com/sei-protocol/sei-chain/giga/evmonly/rpc/rpcerr"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/rpc/coretypes"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
)

// secondSignedTransaction returns a transaction distinct from
// testSignedTransaction's: a different sender and a legacy tx with a
// different nonce/recipient, so multi-tx block tests can tell the two apart.
func secondSignedTransaction(t *testing.T) (*ethtypes.Transaction, abevm.RawTx) {
	t.Helper()
	key, err := crypto.HexToECDSA("00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff")
	require.NoError(t, err)
	to := common.HexToAddress("0x3000000000000000000000000000000000000003")
	tx := ethtypes.NewTx(&ethtypes.LegacyTx{
		Nonce:    2,
		GasPrice: big.NewInt(1_000_000_000),
		Gas:      21_000,
		To:       &to,
		Value:    big.NewInt(2),
	})
	tx, err = ethtypes.SignTx(tx, ethtypes.LatestSignerForChainID(big.NewInt(713700)), key)
	require.NoError(t, err)
	raw, err := tx.MarshalBinary()
	require.NoError(t, err)
	return tx, raw
}

// fixedGasLimitBackend returns a testBackend with a fixed EvmGasLimit and
// EvmChainConfig, wired with block as its Block lookup.
func fixedGasLimitBackend(t *testing.T, gasLimit uint64, block func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error)) *testBackend {
	t.Helper()
	return &testBackend{
		block:       block,
		gasLimit:    func() uint64 { return gasLimit },
		chainConfig: func() *params.ChainConfig { return testChainConfig(big.NewInt(713700)) },
		baseFee:     func() *big.Int { return new(big.Int) },
	}
}

func TestGetBlockByNumberCurrentStateTagsPassNilHeight(t *testing.T) {
	blockTime := time.Unix(1_700_000_000, 0)
	for _, tag := range []ethrpc.BlockNumber{
		ethrpc.LatestBlockNumber, ethrpc.SafeBlockNumber, ethrpc.FinalizedBlockNumber, ethrpc.PendingBlockNumber,
	} {
		backend := fixedGasLimitBackend(t, 35_000_000, func(_ context.Context, req *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
			require.Nil(t, req.Height)
			return &abevm.EvmBlock{
				EvmBlockHeader: abevm.EvmBlockHeader{
					Height:    9,
					Timestamp: utils.OrPanic1(abevm.EvmTimestampFromTime(blockTime)),
				},
			}, nil
		})
		got, err := (&blockAPI{backend: withStore(backend, evmonly.NewMemoryReceiptStore())}).GetBlockByNumber(t.Context(), tag, false)
		require.NoError(t, err)
		require.NotNil(t, got)
		require.Equal(t, (*hexutil.Big)(big.NewInt(9)), got["number"])
	}
}

func TestGetBlockByNumberAcceptsAnExplicitHistoricalHeight(t *testing.T) {
	backend := fixedGasLimitBackend(t, 35_000_000, func(_ context.Context, req *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
		require.NotNil(t, req.Height)
		require.Equal(t, coretypes.Int64(3), *req.Height)
		return &abevm.EvmBlock{
			EvmBlockHeader: abevm.EvmBlockHeader{
				Height:    3,
				Timestamp: utils.OrPanic1(abevm.EvmTimestampFromTime(time.Unix(1_700_000_000, 0))),
			},
		}, nil
	})

	got, err := (&blockAPI{backend: withStore(backend, evmonly.NewMemoryReceiptStore())}).GetBlockByNumber(t.Context(), ethrpc.BlockNumber(3), false)

	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, (*hexutil.Big)(big.NewInt(3)), got["number"])
}

func TestBlockHeightOverflow(t *testing.T) {
	api := &blockAPI{backend: &testBackend{}}
	block := &abevm.EvmBlock{
		EvmBlockHeader: abevm.EvmBlockHeader{
			Height:    abevm.EvmHeight(math.MaxInt64 + 1),
			Timestamp: utils.OrPanic1(abevm.EvmTimestampFromTime(time.Unix(1, 0))),
		},
		Txs: []abevm.RawTx{{}},
	}
	wantErr := "block height 9223372036854775808 exceeds int64 range"
	header, err := executionHeader(t.Context(), api.backend, block.EvmBlockHeader)
	require.Nil(t, header)
	require.EqualError(t, err, wantErr)

	encoded, err := api.encodeBlock(t.Context(), block, false)
	require.Nil(t, encoded)
	require.EqualError(t, err, wantErr)

	tx, err := api.rpcTransaction(t.Context(), block, block.Hash(), 0, 1, nil, nil)
	require.Nil(t, tx)
	require.EqualError(t, err, wantErr)

	gasUsed, logsBloom, err := blockTotals(t.Context(), api.backend, block.Height)
	require.Zero(t, gasUsed)
	require.Zero(t, logsBloom)
	require.EqualError(t, err, wantErr)

	fields := headerFields(block.EvmBlockHeader, block.Hash())
	require.Equal(t, (*hexutil.Big)(new(big.Int).SetUint64(math.MaxInt64+1)), fields["number"])
}

func TestLoadBackendBlockRejectsZeroHeight(t *testing.T) {
	block, err := loadBackendBlock(t.Context(), &testBackend{}, utils.Some[abevm.EvmHeight](0))
	require.Nil(t, block)
	require.ErrorIs(t, err, errZeroOrNegativeHeight)
	requireErrorCode(t, err, rpcerr.CodeInvalidParams)
}

func TestGetBlockByNumberReturnsNullForAFutureHeight(t *testing.T) {
	backend := fixedGasLimitBackend(t, 35_000_000, func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
		return nil, nil
	})

	got, err := (&blockAPI{backend: withStore(backend, evmonly.NewMemoryReceiptStore())}).GetBlockByNumber(t.Context(), ethrpc.BlockNumber(100), false)

	require.NoError(t, err)
	require.Nil(t, got)
}

// earliest and 0x0 name the earliest block the receipt store retains, never below the chain's first.
func TestGetBlockByNumberEarliestNamesTheEarliestRetainedBlock(t *testing.T) {
	for _, tc := range []struct {
		name          string
		number        ethrpc.BlockNumber
		initialHeight abevm.EvmHeight
		pruneTo       uint64
		wantHeight    coretypes.Int64
	}{
		{name: "earliest", number: ethrpc.EarliestBlockNumber, wantHeight: 1},
		{name: "0x0", number: 0, wantHeight: 1},
		{name: "after pruning", number: ethrpc.EarliestBlockNumber, pruneTo: 3, wantHeight: 3},
		{name: "on a chain starting later", number: ethrpc.EarliestBlockNumber, initialHeight: 4, wantHeight: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := fixedGasLimitBackend(t, 35_000_000, func(_ context.Context, req *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
				require.NotNil(t, req.Height)
				require.Equal(t, tc.wantHeight, *req.Height)
				return nil, nil
			})
			backend.initialHeight = tc.initialHeight
			store := evmonly.NewMemoryReceiptStore()
			require.NoError(t, store.SetLatestVersion(5))
			require.NoError(t, store.PruneHistory(tc.pruneTo))

			got, err := (&blockAPI{backend: withStore(backend, store)}).GetBlockByNumber(t.Context(), tc.number, false)

			require.NoError(t, err)
			require.Nil(t, got)
		})
	}
}

// A block number below zero that is not a tag is invalid params.
func TestGetBlockByNumberRejectsAnUnknownTag(t *testing.T) {
	got, err := (&blockAPI{backend: withStore(&testBackend{}, evmonly.NewMemoryReceiptStore())}).GetBlockByNumber(t.Context(), ethrpc.BlockNumber(-6), false)

	requireErrorCode(t, err, rpcerr.CodeInvalidParams)
	require.ErrorIs(t, err, errBlockTagUnsupported)
	require.Nil(t, got)
}

func TestGetBlockByNumberReturnsErrorForAPrunedHeight(t *testing.T) {
	backend := fixedGasLimitBackend(t, 35_000_000, func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
		return nil, abevm.ErrPruned
	})

	got, err := (&blockAPI{backend: withStore(backend, evmonly.NewMemoryReceiptStore())}).GetBlockByNumber(t.Context(), ethrpc.BlockNumber(1), false)

	require.ErrorIs(t, err, abevm.ErrPruned)
	require.Nil(t, got)
}

func TestGetBlockByHashReturnsNullForUnknownHash(t *testing.T) {
	backend := &testBackend{
		blockByHash: func(context.Context, *coretypes.RequestBlockByHash) (*abevm.EvmBlock, error) {
			return nil, nil
		},
	}

	got, err := (&blockAPI{backend: withStore(backend, evmonly.NewMemoryReceiptStore())}).GetBlockByHash(t.Context(), common.Hash{9}, false)

	require.NoError(t, err)
	require.Nil(t, got)
}

type indexedTestBlockBackend struct {
	Backend
	summary utils.Option[receiptdb.EvmBlockHeaderWithTxHashes]
}

func (b indexedTestBlockBackend) IndexedBlockHeaderByNumber(context.Context, utils.Option[abevm.EvmHeight]) (utils.Option[abevm.EvmBlockHeader], error) {
	return b.summary.Map(func(block receiptdb.EvmBlockHeaderWithTxHashes) abevm.EvmBlockHeader { return block.EvmBlockHeader }), nil
}

func (b indexedTestBlockBackend) IndexedBlockHeaderByHash(context.Context, common.Hash) (utils.Option[abevm.EvmBlockHeader], error) {
	return b.summary.Map(func(block receiptdb.EvmBlockHeaderWithTxHashes) abevm.EvmBlockHeader { return block.EvmBlockHeader }), nil
}

func (b indexedTestBlockBackend) BlockTxCount(context.Context, abevm.EvmBlockHeader) (utils.Option[uint32], error) {
	return b.summary.Map(func(block receiptdb.EvmBlockHeaderWithTxHashes) uint32 { return uint32(len(block.TxHashes)) }), nil
}

func (b indexedTestBlockBackend) BlockHeaderWithTxHashes(context.Context, abevm.EvmBlockHeader) (utils.Option[receiptdb.EvmBlockHeaderWithTxHashes], error) {
	return b.summary, nil
}

func TestBlockHashListAndCountUseTheIndex(t *testing.T) {
	header := abevm.EvmBlockHeader{Height: 5, GasLimit: 35_000_000}
	hashes := []common.Hash{{1}, {2}}
	// Only header and index reads are implemented by this backend.
	api := &blockAPI{backend: indexedTestBlockBackend{
		summary: utils.Some(receiptdb.EvmBlockHeaderWithTxHashes{EvmBlockHeader: header, TxHashes: hashes, TxBytes: 321}),
	}}
	byNumber, err := api.GetBlockByNumber(t.Context(), 5, false)
	require.NoError(t, err)
	require.Equal(t, hashes, byNumber["transactions"])
	require.Equal(t, hexutil.Uint64(321), byNumber["size"])
	byHash, err := api.GetBlockByHash(t.Context(), header.Hash(), false)
	require.NoError(t, err)
	require.Equal(t, byNumber, byHash)

	countByNumber, err := api.GetBlockTransactionCountByNumber(t.Context(), 5)
	require.NoError(t, err)
	require.Equal(t, hexutil.Uint(2), *countByNumber)
	countByHash, err := api.GetBlockTransactionCountByHash(t.Context(), header.Hash())
	require.NoError(t, err)
	require.Equal(t, countByNumber, countByHash)
}

func TestBlockHashListAndCountUseTheBodyWithoutALocalHeader(t *testing.T) {
	block, first, second, _ := multiTxBlock(t, 5, time.Unix(1_700_000_000, 0))
	block.GasLimit = 35_000_000
	backend := &testBackend{
		block: func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
			return block, nil
		},
		blockByHash: func(context.Context, *coretypes.RequestBlockByHash) (*abevm.EvmBlock, error) {
			return block, nil
		},
	}
	api := &blockAPI{backend: indexedTestBlockBackend{Backend: backend}}
	byNumber, err := api.GetBlockByNumber(t.Context(), 5, false)
	require.NoError(t, err)
	require.Equal(t, []any{first.Hash(), second.Hash()}, byNumber["transactions"])
	require.Equal(t, hexutil.Uint64(len(block.Txs[0])+len(block.Txs[1])), byNumber["size"])
	byHash, err := api.GetBlockByHash(t.Context(), block.Hash(), false)
	require.NoError(t, err)
	require.Equal(t, byNumber, byHash)

	countByNumber, err := api.GetBlockTransactionCountByNumber(t.Context(), 5)
	require.NoError(t, err)
	require.Equal(t, hexutil.Uint(2), *countByNumber)
	countByHash, err := api.GetBlockTransactionCountByHash(t.Context(), block.Hash())
	require.NoError(t, err)
	require.Equal(t, countByNumber, countByHash)
}

func TestGetBlockByHashReturnsTheMatchingBlock(t *testing.T) {
	block := &abevm.EvmBlock{EvmBlockHeader: abevm.EvmBlockHeader{
		Height:    5,
		Timestamp: utils.OrPanic1(abevm.EvmTimestampFromTime(time.Unix(1_700_000_000, 0))),
	}}
	blockHash := block.Hash()
	var gotHash []byte
	backend := fixedGasLimitBackend(t, 35_000_000, nil)
	backend.blockByHash = func(_ context.Context, req *coretypes.RequestBlockByHash) (*abevm.EvmBlock, error) {
		gotHash = req.Hash
		return block, nil
	}

	got, err := (&blockAPI{backend: withStore(backend, evmonly.NewMemoryReceiptStore())}).GetBlockByHash(t.Context(), blockHash, false)

	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, blockHash.Bytes(), gotHash)
	require.Equal(t, blockHash, got["hash"])
	require.Equal(t, (*hexutil.Big)(big.NewInt(5)), got["number"])
}

func TestEncodeBlockEmptyBlockHasZeroGasUsedAndNoTransactions(t *testing.T) {
	backend := fixedGasLimitBackend(t, 35_000_000, func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
		return &abevm.EvmBlock{
			EvmBlockHeader: abevm.EvmBlockHeader{
				Height:    4,
				Timestamp: utils.OrPanic1(abevm.EvmTimestampFromTime(time.Unix(1_700_000_000, 0))),
			},
		}, nil
	})

	got, err := (&blockAPI{backend: withStore(backend, evmonly.NewMemoryReceiptStore())}).GetBlockByNumber(t.Context(), ethrpc.LatestBlockNumber, false)

	require.NoError(t, err)
	require.Equal(t, hexutil.Uint64(0), got["gasUsed"])
	require.Equal(t, []any{}, got["transactions"])
	require.Equal(t, hexutil.Uint64(35_000_000), got["gasLimit"])
}

// multiTxBlock builds a two-transaction EvmBlock and the matching receipt
// store entries, returning the block, its two decoded transactions in order,
// and the store.
func multiTxBlock(t *testing.T, height int64, blockTime time.Time) (*abevm.EvmBlock, *ethtypes.Transaction, *ethtypes.Transaction, receiptdb.GigaReceiptStore) {
	t.Helper()
	tx1, raw1 := testSignedTransaction(t)
	sender1, err := ethtypes.Sender(ethtypes.LatestSignerForChainID(big.NewInt(713700)), tx1)
	require.NoError(t, err)
	tx2, raw2 := secondSignedTransaction(t)
	sender2, err := ethtypes.Sender(ethtypes.LatestSignerForChainID(big.NewInt(713700)), tx2)
	require.NoError(t, err)

	store := evmonly.NewMemoryReceiptStore()
	require.NoError(t, receiptfixture.SetReceipts(store, sdk.Context{}.WithContext(t.Context()), []receipttypes.ReceiptRecord{
		{
			TxHash: tx1.Hash(),
			Receipt: &evmtypes.Receipt{
				TxHashHex:         tx1.Hash().Hex(),
				BlockNumber:       uint64(height), //nolint:gosec // G115: test height is positive.
				TransactionIndex:  0,
				From:              sender1.Hex(),
				GasUsed:           21_000,
				CumulativeGasUsed: 21_000,
			},
		},
		{
			TxHash: tx2.Hash(),
			Receipt: &evmtypes.Receipt{
				TxHashHex:         tx2.Hash().Hex(),
				BlockNumber:       uint64(height), //nolint:gosec // G115: test height is positive.
				TransactionIndex:  1,
				From:              sender2.Hex(),
				GasUsed:           22_500,
				CumulativeGasUsed: 43_500,
			},
		},
	}))

	block := &abevm.EvmBlock{
		EvmBlockHeader: abevm.EvmBlockHeader{
			Height:    abevm.EvmHeight(height),
			Timestamp: utils.OrPanic1(abevm.EvmTimestampFromTime(blockTime)),
		},

		Txs: []abevm.RawTx{raw1, raw2},
	}

	return block, tx1, tx2, store
}

func TestEncodeBlockHashOnlyListMatchesGetTransactionByHash(t *testing.T) {
	blockTime := time.Unix(1_700_000_000, 0)
	block, tx1, tx2, store := multiTxBlock(t, 9, blockTime)
	backend := fixedGasLimitBackend(t, 35_000_000, func(_ context.Context, req *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
		require.NotNil(t, req.Height)
		require.Equal(t, coretypes.Int64(9), *req.Height)
		return block, nil
	})

	got, err := (&blockAPI{backend: withStore(backend, store)}).GetBlockByNumber(t.Context(), ethrpc.BlockNumber(9), false)
	require.NoError(t, err)
	gotTxs, ok := got["transactions"].([]any)
	require.True(t, ok)
	require.Equal(t, []any{tx1.Hash(), tx2.Hash()}, gotTxs)
	// The last transaction's receipt already carries the block's total gas used.
	require.Equal(t, hexutil.Uint64(43_500), got["gasUsed"])

	txAPI := &txAPI{backend: withStore(backend, store)}
	byHash1, err := txAPI.GetTransactionByHash(t.Context(), tx1.Hash())
	require.NoError(t, err)
	require.Equal(t, tx1.Hash(), byHash1.Hash)
	byHash2, err := txAPI.GetTransactionByHash(t.Context(), tx2.Hash())
	require.NoError(t, err)
	require.Equal(t, tx2.Hash(), byHash2.Hash)
}

func TestEncodeBlockFullTxIncludesDecodedTransactionsInOrder(t *testing.T) {
	blockTime := time.Unix(1_700_000_000, 0)
	block, tx1, tx2, store := multiTxBlock(t, 9, blockTime)
	backend := fixedGasLimitBackend(t, 35_000_000, func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
		return block, nil
	})

	got, err := (&blockAPI{backend: withStore(backend, store)}).GetBlockByNumber(t.Context(), ethrpc.LatestBlockNumber, true)

	require.NoError(t, err)
	gotTxs, ok := got["transactions"].([]any)
	require.True(t, ok)
	require.Len(t, gotTxs, 2)
	first, ok := gotTxs[0].(*export.RPCTransaction)
	require.True(t, ok)
	require.Equal(t, tx1.Hash(), first.Hash)
	require.Equal(t, hexutil.Uint64(0), *first.TransactionIndex)
	second, ok := gotTxs[1].(*export.RPCTransaction)
	require.True(t, ok)
	require.Equal(t, tx2.Hash(), second.Hash)
	require.Equal(t, hexutil.Uint64(1), *second.TransactionIndex)
	require.Equal(t, hexutil.Uint64(43_500), got["gasUsed"])
	require.Equal(t, (*hexutil.Big)(big.NewInt(0)), got["totalDifficulty"])
}

// TestEncodeBlockDocumentedHeaderGaps pins zero-valued header fields absent from EvmBlock.
func TestEncodeBlockDocumentedHeaderGaps(t *testing.T) {
	backend := fixedGasLimitBackend(t, 35_000_000, func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
		return &abevm.EvmBlock{
			EvmBlockHeader: abevm.EvmBlockHeader{
				Height:    4,
				Timestamp: utils.OrPanic1(abevm.EvmTimestampFromTime(time.Unix(1_700_000_000, 0))),
			},
		}, nil
	})

	got, err := (&blockAPI{backend: withStore(backend, evmonly.NewMemoryReceiptStore())}).GetBlockByNumber(t.Context(), ethrpc.LatestBlockNumber, false)

	require.NoError(t, err)
	require.Equal(t, common.Hash{}, got["stateRoot"])
	require.Equal(t, common.Hash{}, got["transactionsRoot"])
	require.Equal(t, common.Hash{}, got["receiptsRoot"])
	require.Equal(t, common.Address{}, got["miner"])
}

func TestEncodeBlockReturnsParentHash(t *testing.T) {
	for _, parentHash := range []common.Hash{{}, common.HexToHash("0x1234")} {
		t.Run(parentHash.Hex(), func(t *testing.T) {
			backend := fixedGasLimitBackend(t, 35_000_000, func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
				return &abevm.EvmBlock{
					EvmBlockHeader: abevm.EvmBlockHeader{
						ParentHash: parentHash,
						Height:     4,
						Timestamp:  utils.OrPanic1(abevm.EvmTimestampFromTime(time.Unix(1_700_000_000, 0))),
					},
				}, nil
			})
			got, err := (&blockAPI{backend: withStore(backend, evmonly.NewMemoryReceiptStore())}).GetBlockByNumber(t.Context(), ethrpc.LatestBlockNumber, false)
			require.NoError(t, err)
			require.Equal(t, parentHash, got["parentHash"])
		})
	}
}

func TestGetBlockByNumberEndToEnd(t *testing.T) {
	blockTime := time.Unix(1_700_000_000, 0)
	block, tx1, _, store := multiTxBlock(t, 9, blockTime)
	blockHash := block.Hash()
	backend := fixedGasLimitBackend(t, 35_000_000, func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
		return block, nil
	})
	backend.blockByHash = func(context.Context, *coretypes.RequestBlockByHash) (*abevm.EvmBlock, error) {
		return block, nil
	}
	handler, err := newHandler(withStore(backend, store), noRPCLimits)
	require.NoError(t, err)
	t.Cleanup(handler.Stop)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := ethrpc.DialHTTP(server.URL)
	require.NoError(t, err)
	t.Cleanup(client.Close)

	var byNumber map[string]any
	require.NoError(t, client.CallContext(t.Context(), &byNumber, "eth_getBlockByNumber", "latest", false))
	require.Equal(t, "0x9", byNumber["number"])
	txHashes, ok := byNumber["transactions"].([]any)
	require.True(t, ok)
	require.Equal(t, tx1.Hash().Hex(), txHashes[0])

	var byHash map[string]any
	require.NoError(t, client.CallContext(t.Context(), &byHash, "eth_getBlockByHash", blockHash, false))
	require.Equal(t, "0x9", byHash["number"])

	var missing map[string]any
	backend.blockByHash = func(context.Context, *coretypes.RequestBlockByHash) (*abevm.EvmBlock, error) {
		return nil, nil
	}
	require.NoError(t, client.CallContext(t.Context(), &missing, "eth_getBlockByHash", common.Hash{9}, false))
	require.Nil(t, missing)
}

func TestGetBlockByNumberPropagatesUnexpectedBackendError(t *testing.T) {
	want := errors.New("block store unavailable")
	backend := fixedGasLimitBackend(t, 35_000_000, func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
		return nil, want
	})

	// Test: Block fails with an error other than the zero/negative or future sentinels.
	got, err := (&blockAPI{backend: withStore(backend, evmonly.NewMemoryReceiptStore())}).GetBlockByNumber(t.Context(), ethrpc.BlockNumber(3), false)

	// Verify: that error is returned as-is, not mapped to null.
	require.Nil(t, got)
	require.ErrorIs(t, err, want)
}

func TestGetBlockByNumberReturnsNullForANilBlock(t *testing.T) {
	backend := fixedGasLimitBackend(t, 35_000_000, func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
		return nil, nil
	})

	// Test: Block returns a nil result without error.
	got, err := (&blockAPI{backend: withStore(backend, evmonly.NewMemoryReceiptStore())}).GetBlockByNumber(t.Context(), ethrpc.LatestBlockNumber, false)

	// Verify: treated as a miss.
	require.NoError(t, err)
	require.Nil(t, got)
}

func TestGetBlockByHashPropagatesBackendError(t *testing.T) {
	want := errors.New("hash index unavailable")
	backend := &testBackend{
		blockByHash: func(context.Context, *coretypes.RequestBlockByHash) (*abevm.EvmBlock, error) {
			return nil, want
		},
	}

	// Test: BlockByHash fails.
	got, err := (&blockAPI{backend: withStore(backend, evmonly.NewMemoryReceiptStore())}).GetBlockByHash(t.Context(), common.Hash{9}, false)

	// Verify: that error is returned as-is.
	require.Nil(t, got)
	require.ErrorIs(t, err, want)
}

func TestEncodeBlockRejectsUndecodableTransactions(t *testing.T) {
	garbage := abevm.RawTx("not-an-rlp-tx")
	backend := fixedGasLimitBackend(t, 35_000_000, func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
		return &abevm.EvmBlock{
			EvmBlockHeader: abevm.EvmBlockHeader{
				Height:    4,
				Timestamp: utils.OrPanic1(abevm.EvmTimestampFromTime(time.Unix(1_700_000_000, 0))),
			},
			Txs: []abevm.RawTx{garbage},
		}, nil
	})
	api := &blockAPI{backend: withStore(backend, evmonly.NewMemoryReceiptStore())}

	t.Run("hash only", func(t *testing.T) {
		// Test: hash-only encoding still has to decode each tx to hash it.
		got, err := api.GetBlockByNumber(t.Context(), ethrpc.LatestBlockNumber, false)

		// Verify: decode error names the block and index.
		require.Nil(t, got)
		require.ErrorContains(t, err, "decode transaction at block 4 index 0")
	})

	t.Run("full tx", func(t *testing.T) {
		// Test: full-tx encoding hits the same bad bytes.
		got, err := api.GetBlockByNumber(t.Context(), ethrpc.LatestBlockNumber, true)

		// Verify: same decode error.
		require.Nil(t, got)
		require.ErrorContains(t, err, "decode transaction at block 4 index 0")
	})
}

func TestEncodeBlockReceiptReadError(t *testing.T) {
	_, raw := testSignedTransaction(t)
	want := errors.New("receipt db closed")
	memory := evmonly.NewMemoryReceiptStore()
	require.NoError(t, memory.SetLatestVersion(4))
	store := stubReceiptStore{
		GigaReceiptStore: memory,
		get: func(context.Context, common.Hash) (*evmtypes.Receipt, error) {
			return nil, want
		},
	}
	backend := fixedGasLimitBackend(t, 35_000_000, func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
		return &abevm.EvmBlock{
			EvmBlockHeader: abevm.EvmBlockHeader{
				Height:    4,
				Timestamp: utils.OrPanic1(abevm.EvmTimestampFromTime(time.Unix(1_700_000_000, 0))),
			},
			Txs: []abevm.RawTx{raw},
		}, nil
	})
	api := &blockAPI{backend: withStore(backend, store)}

	t.Run("full tx", func(t *testing.T) {
		// Test: full-tx encoding reads a receipt per transaction.
		got, err := api.GetBlockByNumber(t.Context(), ethrpc.LatestBlockNumber, true)

		// Verify: wrapped receipt error names the index.
		require.Nil(t, got)
		require.ErrorIs(t, err, want)
		require.ErrorContains(t, err, "read transaction receipt at block 4 index 0")
	})
}

func TestEncodeBlockMissingReceiptLeavesGasUsedZero(t *testing.T) {
	_, raw := testSignedTransaction(t)
	backend := fixedGasLimitBackend(t, 35_000_000, func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
		return &abevm.EvmBlock{
			EvmBlockHeader: abevm.EvmBlockHeader{
				Height:    4,
				Timestamp: utils.OrPanic1(abevm.EvmTimestampFromTime(time.Unix(1_700_000_000, 0))),
			},
			Txs: []abevm.RawTx{raw},
		}, nil
	})

	// Test: the last tx has no stored receipt.
	got, err := (&blockAPI{backend: withStore(backend, evmonly.NewMemoryReceiptStore())}).GetBlockByNumber(t.Context(), ethrpc.LatestBlockNumber, false)

	// Verify: block is still returned, with gasUsed left at zero.
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, hexutil.Uint64(0), got["gasUsed"])
}

func TestGetBlockTransactionCountByNumber(t *testing.T) {
	twoTxBlock, _, _, _ := multiTxBlock(t, 9, time.Unix(1_700_000_000, 0))
	emptyBlock := &abevm.EvmBlock{
		EvmBlockHeader: abevm.EvmBlockHeader{
			Height:    4,
			Timestamp: utils.OrPanic1(abevm.EvmTimestampFromTime(time.Unix(1_700_000_000, 0))),
		},
	}

	backendErr := errors.New("block store unavailable")
	heightOf := func(h int64) *coretypes.Int64 {
		height := coretypes.Int64(h)
		return &height
	}
	countOf := func(n uint) *hexutil.Uint {
		count := hexutil.Uint(n)
		return &count
	}

	for _, tc := range []struct {
		name       string
		number     ethrpc.BlockNumber
		wantHeight *coretypes.Int64
		block      *abevm.EvmBlock
		blockErr   error
		want       *hexutil.Uint
		wantErr    error
	}{
		// Current-state tags all resolve to the committed block, requested with a nil height.
		{name: "latest", number: ethrpc.LatestBlockNumber, block: twoTxBlock, want: countOf(2)},
		{name: "safe", number: ethrpc.SafeBlockNumber, block: twoTxBlock, want: countOf(2)},
		{name: "finalized", number: ethrpc.FinalizedBlockNumber, block: twoTxBlock, want: countOf(2)},
		{name: "pending", number: ethrpc.PendingBlockNumber, block: twoTxBlock, want: countOf(2)},
		{name: "explicit historical height", number: ethrpc.BlockNumber(3), wantHeight: heightOf(3), block: twoTxBlock, want: countOf(2)},
		{name: "empty block is zero, not null", number: ethrpc.LatestBlockNumber, block: emptyBlock, want: countOf(0)},
		// Heights with no block answer null, not an error.
		{name: "future height", number: ethrpc.BlockNumber(100), wantHeight: heightOf(100)},
		{name: "nil block", number: ethrpc.LatestBlockNumber},
		// earliest and 0x0 name the chain's first block in an unpruned store.
		{name: "earliest", number: ethrpc.EarliestBlockNumber, wantHeight: heightOf(1), block: twoTxBlock, want: countOf(2)},
		{name: "0x0", number: ethrpc.BlockNumber(0), wantHeight: heightOf(1), block: twoTxBlock, want: countOf(2)},
		// A pruned height and any other backend failure are errors.
		{name: "pruned height", number: ethrpc.BlockNumber(1), wantHeight: heightOf(1), blockErr: abevm.ErrPruned, wantErr: abevm.ErrPruned},
		{name: "unexpected backend error", number: ethrpc.BlockNumber(3), wantHeight: heightOf(3), blockErr: backendErr, wantErr: backendErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &testBackend{
				block: func(_ context.Context, req *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
					require.Equal(t, tc.wantHeight, req.Height)
					return tc.block, tc.blockErr
				},
			}

			got, err := (&blockAPI{backend: withStore(backend, evmonly.NewMemoryReceiptStore())}).GetBlockTransactionCountByNumber(t.Context(), tc.number)

			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.want, got)
		})
	}
}

func TestGetBlockTransactionCountByHash(t *testing.T) {
	twoTxBlock, _, _, _ := multiTxBlock(t, 5, time.Unix(1_700_000_000, 0))
	blockHash := twoTxBlock.Hash()
	backendErr := errors.New("hash index unavailable")
	two := hexutil.Uint(2)

	for _, tc := range []struct {
		name     string
		block    *abevm.EvmBlock
		blockErr error
		want     *hexutil.Uint
		wantErr  error
	}{
		{name: "known hash", block: twoTxBlock, want: &two},
		// An unknown hash answers null.
		{name: "unknown hash"},
		{name: "backend error", blockErr: backendErr, wantErr: backendErr},
		// A hash answers as its height does: null for a finalized block not yet executed, and an
		// error for a pruned one.
		{name: "block above the executed head"},
		{name: "pruned block", blockErr: &abevm.PrunedError{Height: 5}, wantErr: abevm.ErrPruned},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := &testBackend{
				blockByHash: func(_ context.Context, req *coretypes.RequestBlockByHash) (*abevm.EvmBlock, error) {
					require.Equal(t, blockHash.Bytes(), []byte(req.Hash))
					return tc.block, tc.blockErr
				},
			}

			got, err := (&blockAPI{backend: withStore(backend, evmonly.NewMemoryReceiptStore())}).GetBlockTransactionCountByHash(t.Context(), blockHash)

			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			require.Equal(t, tc.want, got)
		})
	}
}

// TestGetBlockTransactionCountMatchesGetBlockTransactions pins that both count
// methods equal the length of eth_getBlockByNumber's transactions list, which
// covers every transaction in the block body, including one whose receipt is
// not stored in this block.
func TestGetBlockTransactionCountMatchesGetBlockTransactions(t *testing.T) {
	twoTxBlock, _, _, twoTxStore := multiTxBlock(t, 9, time.Unix(1_700_000_000, 0))
	blockHash := twoTxBlock.Hash()
	_, raw := testSignedTransaction(t)
	noReceiptBlock := &abevm.EvmBlock{
		EvmBlockHeader: abevm.EvmBlockHeader{
			Height:    4,
			Timestamp: utils.OrPanic1(abevm.EvmTimestampFromTime(time.Unix(1_700_000_000, 0))),
		},

		Txs: []abevm.RawTx{raw},
	}

	for _, tc := range []struct {
		name  string
		block *abevm.EvmBlock
		store receiptdb.GigaReceiptStore
		want  hexutil.Uint
	}{
		{name: "transactions with receipts", block: twoTxBlock, store: twoTxStore, want: 2},
		{name: "transaction without a receipt", block: noReceiptBlock, store: evmonly.NewMemoryReceiptStore(), want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := fixedGasLimitBackend(t, 35_000_000, func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
				return tc.block, nil
			})
			backend.blockByHash = func(context.Context, *coretypes.RequestBlockByHash) (*abevm.EvmBlock, error) {
				return tc.block, nil
			}
			api := &blockAPI{backend: withStore(backend, tc.store)}

			byNumber, err := api.GetBlockTransactionCountByNumber(t.Context(), ethrpc.LatestBlockNumber)
			require.NoError(t, err)
			byHash, err := api.GetBlockTransactionCountByHash(t.Context(), blockHash)
			require.NoError(t, err)
			encoded, err := api.GetBlockByNumber(t.Context(), ethrpc.LatestBlockNumber, false)
			require.NoError(t, err)

			require.NotNil(t, byNumber)
			require.NotNil(t, byHash)
			require.Equal(t, tc.want, *byNumber)
			require.Equal(t, tc.want, *byHash)
			require.Len(t, encoded["transactions"], int(tc.want))
		})
	}
}

func TestGetBlockTransactionCountEndToEnd(t *testing.T) {
	block, _, _, store := multiTxBlock(t, 9, time.Unix(1_700_000_000, 0))
	blockHash := block.Hash()
	backend := &testBackend{
		block: func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
			return block, nil
		},
		blockByHash: func(_ context.Context, req *coretypes.RequestBlockByHash) (*abevm.EvmBlock, error) {
			if common.BytesToHash(req.Hash) != blockHash {
				return nil, nil
			}
			return block, nil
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

	var byNumber string
	require.NoError(t, client.CallContext(t.Context(), &byNumber, "eth_getBlockTransactionCountByNumber", "latest"))
	require.Equal(t, "0x2", byNumber)

	var byHash string
	require.NoError(t, client.CallContext(t.Context(), &byHash, "eth_getBlockTransactionCountByHash", blockHash))
	require.Equal(t, "0x2", byHash)

	var missing *hexutil.Uint
	require.NoError(t, client.CallContext(t.Context(), &missing, "eth_getBlockTransactionCountByHash", common.Hash{9}))
	require.Nil(t, missing)
}

func TestGetTransactionByBlockNumberAndIndex(t *testing.T) {
	twoTxBlock, tx1, tx2, store := multiTxBlock(t, 9, time.Unix(1_700_000_000, 0))
	blockHash := twoTxBlock.Hash()
	emptyBlock := &abevm.EvmBlock{
		EvmBlockHeader: abevm.EvmBlockHeader{
			Height:    4,
			Timestamp: utils.OrPanic1(abevm.EvmTimestampFromTime(time.Unix(1_700_000_000, 0))),
		},
	}

	backendErr := errors.New("block store unavailable")
	heightOf := func(h int64) *coretypes.Int64 {
		height := coretypes.Int64(h)
		return &height
	}

	for _, tc := range []struct {
		name       string
		number     ethrpc.BlockNumber
		index      hexutil.Uint
		wantHeight *coretypes.Int64
		block      *abevm.EvmBlock
		blockErr   error
		want       *ethtypes.Transaction
		wantErr    error
	}{
		// Current-state tags all resolve to the committed block, requested with a nil height.
		{name: "latest", number: ethrpc.LatestBlockNumber, index: 0, block: twoTxBlock, want: tx1},
		{name: "safe", number: ethrpc.SafeBlockNumber, index: 1, block: twoTxBlock, want: tx2},
		{name: "finalized", number: ethrpc.FinalizedBlockNumber, index: 0, block: twoTxBlock, want: tx1},
		{name: "pending", number: ethrpc.PendingBlockNumber, index: 1, block: twoTxBlock, want: tx2},
		{name: "explicit historical height", number: ethrpc.BlockNumber(9), index: 1, wantHeight: heightOf(9), block: twoTxBlock, want: tx2},
		// An index with no transaction answers null.
		{name: "index past the end", number: ethrpc.LatestBlockNumber, index: 2, block: twoTxBlock},
		{name: "index beyond int range", number: ethrpc.LatestBlockNumber, index: hexutil.Uint(^uint(0)), block: twoTxBlock},
		{name: "empty block", number: ethrpc.LatestBlockNumber, index: 0, block: emptyBlock},
		// Heights with no block answer null, not an error.
		{name: "future height", number: ethrpc.BlockNumber(100), wantHeight: heightOf(100)},
		{name: "earliest", number: ethrpc.EarliestBlockNumber, index: 0, wantHeight: heightOf(1), block: twoTxBlock, want: tx1},
		{name: "0x0", number: ethrpc.BlockNumber(0), index: 1, wantHeight: heightOf(1), block: twoTxBlock, want: tx2},
		{name: "nil block", number: ethrpc.LatestBlockNumber},
		// A pruned height and any other backend failure are errors.
		{name: "pruned height", number: ethrpc.BlockNumber(1), wantHeight: heightOf(1), blockErr: abevm.ErrPruned, wantErr: abevm.ErrPruned},
		{name: "unexpected backend error", number: ethrpc.BlockNumber(3), wantHeight: heightOf(3), blockErr: backendErr, wantErr: backendErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := fixedGasLimitBackend(t, 35_000_000, func(_ context.Context, req *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
				require.Equal(t, tc.wantHeight, req.Height)
				return tc.block, tc.blockErr
			})

			got, err := (&blockAPI{backend: withStore(backend, store)}).GetTransactionByBlockNumberAndIndex(t.Context(), tc.number, tc.index)

			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				require.Nil(t, got)
				return
			}
			require.NoError(t, err)
			if tc.want == nil {
				require.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			require.Equal(t, tc.want.Hash(), got.Hash)
			require.Equal(t, hexutil.Uint64(tc.index), *got.TransactionIndex)
			require.Equal(t, blockHash, *got.BlockHash)
			require.Equal(t, (*hexutil.Big)(big.NewInt(9)), got.BlockNumber)
		})
	}
}

func TestGetTransactionByBlockHashAndIndex(t *testing.T) {
	twoTxBlock, tx1, tx2, store := multiTxBlock(t, 5, time.Unix(1_700_000_000, 0))
	blockHash := twoTxBlock.Hash()
	backendErr := errors.New("hash index unavailable")

	for _, tc := range []struct {
		name     string
		index    hexutil.Uint
		block    *abevm.EvmBlock
		blockErr error
		want     *ethtypes.Transaction
		wantErr  error
	}{
		{name: "first transaction", index: 0, block: twoTxBlock, want: tx1},
		{name: "second transaction", index: 1, block: twoTxBlock, want: tx2},
		{name: "index past the end", index: 2, block: twoTxBlock},
		// An unknown hash answers null.
		{name: "unknown hash"},
		{name: "backend error", blockErr: backendErr, wantErr: backendErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := fixedGasLimitBackend(t, 35_000_000, nil)
			backend.blockByHash = func(_ context.Context, req *coretypes.RequestBlockByHash) (*abevm.EvmBlock, error) {
				require.Equal(t, blockHash.Bytes(), []byte(req.Hash))
				return tc.block, tc.blockErr
			}

			got, err := (&blockAPI{backend: withStore(backend, store)}).GetTransactionByBlockHashAndIndex(t.Context(), blockHash, tc.index)

			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				require.Nil(t, got)
				return
			}
			require.NoError(t, err)
			if tc.want == nil {
				require.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			require.Equal(t, tc.want.Hash(), got.Hash)
			require.Equal(t, hexutil.Uint64(tc.index), *got.TransactionIndex)
			require.Equal(t, blockHash, *got.BlockHash)
			require.Equal(t, (*hexutil.Big)(big.NewInt(5)), got.BlockNumber)
		})
	}
}

// TestGetTransactionByBlockAndIndexMatchesGetBlockFullTransactions pins that
// both index lookups return exactly the entry eth_getBlockByNumber with full
// transactions lists at that index, including for a replayed transaction whose
// stored receipt belongs to an earlier block and for one with no stored receipt.
func TestGetTransactionByBlockAndIndexMatchesGetBlockFullTransactions(t *testing.T) {
	blockTime := time.Unix(1_700_000_000, 0)
	twoTxBlock, _, _, twoTxStore := multiTxBlock(t, 9, blockTime)
	blockHash := twoTxBlock.Hash()
	tx, raw := testSignedTransaction(t)
	sender, err := ethtypes.Sender(ethtypes.LatestSignerForChainID(big.NewInt(713700)), tx)
	require.NoError(t, err)
	oneTxBlock := &abevm.EvmBlock{
		EvmBlockHeader: abevm.EvmBlockHeader{
			Height:    9,
			Timestamp: utils.OrPanic1(abevm.EvmTimestampFromTime(blockTime)),
		},

		Txs: []abevm.RawTx{raw},
	}

	replayStore := evmonly.NewMemoryReceiptStore()
	require.NoError(t, receiptfixture.SetReceipts(replayStore, sdk.Context{}.WithContext(t.Context()), []receipttypes.ReceiptRecord{{
		TxHash:  tx.Hash(),
		Receipt: &evmtypes.Receipt{TxHashHex: tx.Hash().Hex(), BlockNumber: 3, TransactionIndex: 7, From: sender.Hex()},
	}}))

	for _, tc := range []struct {
		name  string
		block *abevm.EvmBlock
		store receiptdb.GigaReceiptStore
	}{
		{name: "transactions with receipts", block: twoTxBlock, store: twoTxStore},
		{name: "replayed transaction with an earlier block's receipt", block: oneTxBlock, store: replayStore},
		{name: "transaction without a receipt", block: oneTxBlock, store: evmonly.NewMemoryReceiptStore()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := fixedGasLimitBackend(t, 35_000_000, func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
				return tc.block, nil
			})
			backend.blockByHash = func(context.Context, *coretypes.RequestBlockByHash) (*abevm.EvmBlock, error) {
				return tc.block, nil
			}
			api := &blockAPI{backend: withStore(backend, tc.store)}
			encoded, err := api.GetBlockByNumber(t.Context(), ethrpc.LatestBlockNumber, true)
			require.NoError(t, err)
			fullTxs, ok := encoded["transactions"].([]any)
			require.True(t, ok)
			require.Len(t, fullTxs, len(tc.block.Txs))

			for i, want := range fullTxs {
				byNumber, err := api.GetTransactionByBlockNumberAndIndex(t.Context(), ethrpc.LatestBlockNumber, hexutil.Uint(i))
				require.NoError(t, err)
				byHash, err := api.GetTransactionByBlockHashAndIndex(t.Context(), blockHash, hexutil.Uint(i))
				require.NoError(t, err)

				require.Equal(t, want, byNumber)
				require.Equal(t, want, byHash)
				// The block's own position wins over a stored receipt from another block.
				require.Equal(t, (*hexutil.Big)(big.NewInt(9)), byNumber.BlockNumber)
				require.Equal(t, hexutil.Uint64(i), *byNumber.TransactionIndex)
			}
		})
	}
}

func TestGetTransactionByBlockAndIndexSurfacesRenderErrors(t *testing.T) {
	_, raw := testSignedTransaction(t)
	blockWith := func(txs []abevm.RawTx, blockTime time.Time) *abevm.EvmBlock {
		return &abevm.EvmBlock{
			EvmBlockHeader: abevm.EvmBlockHeader{
				Height:    4,
				Timestamp: utils.OrPanic1(abevm.EvmTimestampFromTime(blockTime)),
			},

			Txs: txs,
		}

	}
	validTime := time.Unix(1_700_000_000, 0)
	receiptErr := errors.New("receipt db closed")
	failingReceipts := stubReceiptStore{
		GigaReceiptStore: evmonly.NewMemoryReceiptStore(),
		get: func(context.Context, common.Hash) (*evmtypes.Receipt, error) {
			return nil, receiptErr
		},
	}

	for _, tc := range []struct {
		name            string
		block           *abevm.EvmBlock
		store           receiptdb.GigaReceiptStore
		wantErr         error
		wantErrContains string
	}{
		{name: "undecodable transaction", block: blockWith([]abevm.RawTx{abevm.RawTx("not-an-rlp-tx")}, validTime), wantErrContains: "decode transaction at block 4 index 0"},
		{name: "receipt read error", block: blockWith([]abevm.RawTx{raw}, validTime), store: failingReceipts, wantErr: receiptErr, wantErrContains: "read transaction receipt at block 4 index 0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend := fixedGasLimitBackend(t, 35_000_000, func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
				return tc.block, nil
			})
			store := tc.store
			if store == nil {
				store = evmonly.NewMemoryReceiptStore()
			}

			got, err := (&blockAPI{backend: withStore(backend, store)}).GetTransactionByBlockNumberAndIndex(t.Context(), ethrpc.LatestBlockNumber, 0)

			require.Nil(t, got)
			require.Error(t, err)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			}
			if tc.wantErrContains != "" {
				require.ErrorContains(t, err, tc.wantErrContains)
			}
		})
	}
}

func TestGetTransactionByBlockAndIndexEndToEnd(t *testing.T) {
	block, tx1, tx2, store := multiTxBlock(t, 9, time.Unix(1_700_000_000, 0))
	blockHash := block.Hash()
	backend := fixedGasLimitBackend(t, 35_000_000, func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
		return block, nil
	})
	backend.blockByHash = func(_ context.Context, req *coretypes.RequestBlockByHash) (*abevm.EvmBlock, error) {
		if common.BytesToHash(req.Hash) != blockHash {
			return nil, nil
		}
		return block, nil
	}
	handler, err := newHandler(withStore(backend, store), noRPCLimits)
	require.NoError(t, err)
	t.Cleanup(handler.Stop)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := ethrpc.DialHTTP(server.URL)
	require.NoError(t, err)
	t.Cleanup(client.Close)

	var byNumber map[string]any
	require.NoError(t, client.CallContext(t.Context(), &byNumber, "eth_getTransactionByBlockNumberAndIndex", "latest", "0x1"))
	require.Equal(t, tx2.Hash().Hex(), byNumber["hash"])
	require.Equal(t, "0x1", byNumber["transactionIndex"])
	require.Equal(t, "0x9", byNumber["blockNumber"])
	require.Equal(t, blockHash.Hex(), byNumber["blockHash"])

	var byHash map[string]any
	require.NoError(t, client.CallContext(t.Context(), &byHash, "eth_getTransactionByBlockHashAndIndex", blockHash, "0x0"))
	require.Equal(t, tx1.Hash().Hex(), byHash["hash"])
	require.Equal(t, "0x0", byHash["transactionIndex"])

	var pastEnd map[string]any
	require.NoError(t, client.CallContext(t.Context(), &pastEnd, "eth_getTransactionByBlockNumberAndIndex", "latest", "0x2"))
	require.Nil(t, pastEnd)

	var unknownHash map[string]any
	require.NoError(t, client.CallContext(t.Context(), &unknownHash, "eth_getTransactionByBlockHashAndIndex", common.Hash{9}, "0x0"))
	require.Nil(t, unknownHash)
}

// prevRandaoCode is runtime bytecode that returns PREVRANDAO as a 32-byte word.
var prevRandaoCode = []byte{
	0x44, 0x60, 0x00, 0x52, // PREVRANDAO, PUSH1 0, MSTORE
	0x60, 0x20, 0x60, 0x00, 0xf3, // PUSH1 32, PUSH1 0, RETURN
}

// A block's mixHash is its PREVRANDAO, derived from its time: what a call at that block reads from
// opcode 0x44. eth_getBlockByNumber, eth_getBlockByHash and newHeads all report it.
func TestBlockMixHashIsThePrevRandaoACallReads(t *testing.T) {
	const head = 3
	contract := common.HexToAddress("0x2000000000000000000000000000000000000002")
	chainConfig := *params.AllDevChainProtocolChanges
	chainConfig.ChainID = big.NewInt(traceChainID)
	executor := evmonly.NewExecutor(evmonly.Config{ChainConfig: &chainConfig})
	t.Cleanup(executor.Close)
	state := evmonly.NewMemoryState()
	state.SetCode(contract, prevRandaoCode)
	store := evmonly.NewMemoryStore(state)
	// The context a call at header's block runs at, taking PREVRANDAO from the mix digest as the
	// application does.
	blockContext := func(ref abevm.EvmBlockHeader) evmonly.BlockContext {
		return evmonly.BlockContext{
			Number:      ref.Height,
			UnixNano:    ref.Timestamp,
			GasLimit:    traceGasLimit,
			ChainID:     utils.Some[abevm.ChainID](traceChainID),
			BaseFee:     uint256.Int{},
			BlobBaseFee: new(big.Int),
			ParentHash:  ref.ParentHash,
			PrevRandao:  ref.PrevRandao(),
		}
	}
	receipts := evmonly.NewMemoryReceiptStore()
	require.NoError(t, receipts.SetLatestVersion(head-1))
	subscribed := make(chan struct{}, 1)
	backend := pastBlocksBackend(head)
	backend.chainConfig = func() *params.ChainConfig { return &chainConfig }
	backend.callAt = func(ctx context.Context, msg *core.Message, ref abevm.EvmBlockHeader) (*core.ExecutionResult, error) {
		view := store.OpenView()
		defer view.Close()
		return executor.CallAt(ctx, view, blockContext(ref), msg, abevm.CallOverrides{})
	}
	backend.blockNumberUpdates = receipts.Head
	backend.waitForEvmBlock = func(ctx context.Context, height int64) (*abevm.EvmBlock, error) {
		select {
		case subscribed <- struct{}{}:
		default:
		}
		if _, err := receipts.Head().Wait(ctx, func(latest abevm.EvmHeight) bool { return latest >= abevm.EvmHeight(height) }); err != nil {
			return nil, err
		}
		return loadBackendBlock(ctx, backend, utils.Some(abevm.EvmHeight(height)))
	}
	handler, err := newHandler(withStore(backend, receipts), noRPCLimits)
	require.NoError(t, err)
	t.Cleanup(handler.Stop)
	server := httptest.NewServer(websocketHandler(handler))
	t.Cleanup(server.Close)
	client, err := ethrpc.DialContext(t.Context(), "ws"+strings.TrimPrefix(server.URL, "http"))
	require.NoError(t, err)
	t.Cleanup(client.Close)

	headers := make(chan *ethtypes.Header, 1)
	sub, err := client.EthSubscribe(t.Context(), headers, "newHeads")
	require.NoError(t, err)
	defer sub.Unsubscribe()
	<-subscribed
	require.NoError(t, receiptfixture.SetReceipts(receipts, sdk.Context{}.WithContext(t.Context()).WithBlockHeight(head), nil))

	mixHashes := map[common.Hash]int64{}
	for number := int64(1); number <= head; number++ {
		var byNumber, byHash struct{ MixHash common.Hash }
		require.NoError(t, client.CallContext(t.Context(), &byNumber, "eth_getBlockByNumber", hexutil.EncodeBig(big.NewInt(number)), false))
		require.NoError(t, client.CallContext(t.Context(), &byHash, "eth_getBlockByHash", traceBlockHash(number), false))
		var called hexutil.Bytes
		require.NoError(t, client.CallContext(t.Context(), &called, "eth_call", map[string]any{"to": contract}, hexutil.EncodeBig(big.NewInt(number))))

		// Verify: the block responses report the block's PREVRANDAO, which the call at the block read.
		blockTime := traceBlockTime.Add(time.Duration(number) * time.Second)
		require.Equal(t, abevm.PrevRandao(blockTime), byNumber.MixHash, "block %d", number)
		require.Equal(t, common.BytesToHash(called), byNumber.MixHash, "block %d", number)
		require.Equal(t, byNumber.MixHash, byHash.MixHash, "block %d", number)
		mixHashes[byNumber.MixHash] = number
	}
	require.Len(t, mixHashes, head, "each block reports its own PREVRANDAO")

	select {
	case header := <-headers:
		// Verify: newHeads reports the head's PREVRANDAO as eth_getBlockByNumber does.
		require.Equal(t, big.NewInt(head), header.Number)
		require.Equal(t, int64(head), mixHashes[header.MixDigest])
	case err := <-sub.Err():
		t.Fatalf("subscription failed: %v", err)
	}
}

// The logsBloom of eth_getBlockBy* and of a newHeads header is the union of the block's receipt
// blooms.
func TestBlockLogsBloomIsUnionOfReceiptBlooms(t *testing.T) {
	tx1, raw1 := testSignedTransaction(t)
	tx2, raw2 := secondSignedTransaction(t)
	contract1 := common.HexToAddress("0x1000000000000000000000000000000000000011")
	contract2 := common.HexToAddress("0x1000000000000000000000000000000000000022")
	topic := common.HexToHash("0x2a")
	receiptBloom := func(address common.Address) ethtypes.Bloom {
		return ethtypes.CreateBloom(&ethtypes.Receipt{Logs: []*ethtypes.Log{{Address: address, Topics: []common.Hash{topic}}}})
	}
	bloom1, bloom2 := receiptBloom(contract1), receiptBloom(contract2)
	records := []receipttypes.ReceiptRecord{
		{TxHash: tx1.Hash(), Receipt: &evmtypes.Receipt{
			TxHashHex: tx1.Hash().Hex(), BlockNumber: 9, GasUsed: 21_000, LogsBloom: bloom1[:],
		}},
		{TxHash: tx2.Hash(), Receipt: &evmtypes.Receipt{
			TxHashHex: tx2.Hash().Hex(), BlockNumber: 9, TransactionIndex: 1, GasUsed: 22_500, LogsBloom: bloom2[:],
		}},
	}
	var want ethtypes.Bloom
	for i := range want {
		want[i] = bloom1[i] | bloom2[i]
	}
	require.True(t, ethtypes.BloomLookup(want, contract1))
	require.True(t, ethtypes.BloomLookup(want, contract2))

	blockHash := common.HexToHash("0x9")
	block := &abevm.EvmBlock{
		EvmBlockHeader: abevm.EvmBlockHeader{
			Height:    9,
			Timestamp: utils.OrPanic1(abevm.EvmTimestampFromTime(time.Unix(1_700_000_000, 0))),
		},

		Txs: []abevm.RawTx{raw1, raw2},
	}
	backend := fixedGasLimitBackend(t, 100_000, func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
		return block, nil
	})
	backend.blockByHash = func(context.Context, *coretypes.RequestBlockByHash) (*abevm.EvmBlock, error) {
		return block, nil
	}
	backend.minGasPrice = func() *big.Int { return big.NewInt(1_000_000_000) }

	store := evmonly.NewMemoryReceiptStore()
	require.NoError(t, store.SetLatestVersion(8))
	headers, sub, _ := subscribeTestHeads(t, backend, store)
	require.NoError(t, receiptfixture.SetReceipts(store, sdk.Context{}.WithContext(t.Context()).WithBlockHeight(9), records))
	select {
	case header := <-headers:
		require.Equal(t, want, header.Bloom)
	case err := <-sub.Err():
		t.Fatalf("subscription failed: %v", err)
	}
	// The subscription's background goroutine keeps reading backend for as long as it runs, so the
	// blockAPI instances below get their own backend copy instead of mutating the one it holds.
	sub.Unsubscribe()

	// Stored block stats and recomputation from block receipts must agree.
	for _, bloomStore := range []receiptdb.GigaReceiptStore{store, &statslessCountingStore{GigaReceiptStore: store}} {
		blockBackend := *backend
		blocks := &blockAPI{backend: withStore(&blockBackend, bloomStore)}
		for _, fullTx := range []bool{false, true} {
			byNumber, err := blocks.GetBlockByNumber(t.Context(), 9, fullTx)
			require.NoError(t, err)
			require.Equal(t, want, byNumber["logsBloom"])
			byHash, err := blocks.GetBlockByHash(t.Context(), blockHash, fullTx)
			require.NoError(t, err)
			require.Equal(t, want, byHash["logsBloom"])
		}
	}

	// A block without stored stats reads its receipts once for both its gas total and its bloom.
	counting := &statslessCountingStore{GigaReceiptStore: store}
	countingBackend := *backend
	byNumber, err := (&blockAPI{backend: withStore(&countingBackend, counting)}).GetBlockByNumber(t.Context(), 9, false)
	require.NoError(t, err)
	require.Equal(t, hexutil.Uint64(43_500), byNumber["gasUsed"])
	require.Equal(t, want, byNumber["logsBloom"])
	require.Equal(t, 1, counting.blockReads)
}

// statslessCountingStore records no block stats and counts its one-block receipt reads.
type statslessCountingStore struct {
	receiptdb.GigaReceiptStore
	blockReads int
}

func (*statslessCountingStore) GetBlockStats(context.Context, abevm.EvmHeight) (receipttypes.BlockStats, error) {
	return receipttypes.BlockStats{}, receiptdb.ErrBlockStatsNotSupported
}

func (s *statslessCountingStore) GetBlockReceipts(blockNumber abevm.EvmHeight) (utils.Option[[]receipttypes.ReceiptRecord], error) {
	s.blockReads++
	return s.GigaReceiptStore.GetBlockReceipts(blockNumber)
}
