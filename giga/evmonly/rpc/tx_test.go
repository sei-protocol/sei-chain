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

	"github.com/sei-protocol/sei-chain/giga/evmonly"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-db/archive"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	gigatypes "github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/rpc/coretypes"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
)

// Current-state tags read the nonce after the head.
func TestGetTransactionCountCurrentState(t *testing.T) {
	address := common.HexToAddress("0x1000000000000000000000000000000000000001")
	backend := &testBackend{
		blockNumber: func() uint64 { return 9 },
		transactionCount: func(common.Address) uint64 {
			t.Fatal("a head tag read the latest state")
			return 0
		},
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
			transactionCount: func(common.Address) uint64 {
				t.Fatal("pending nonce read committed state")
				return 0
			},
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
			transactionCount: func(common.Address) uint64 {
				t.Fatal("failed pending nonce read committed state")
				return 0
			},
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
		transactionCount: func(common.Address) uint64 {
			t.Fatal("a numbered block read the latest state")
			return 0
		},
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
	txHash := common.HexToHash("0x1234")
	blockHash := common.HexToHash("0xabcd")
	sender := common.HexToAddress("0x1000000000000000000000000000000000000001")
	recipient := common.HexToAddress("0x2000000000000000000000000000000000000002")
	logAddress := common.HexToAddress("0x3000000000000000000000000000000000000003")
	topic := common.HexToHash("0x4567")
	bloom := ethtypes.Bloom{9}
	store := evmonly.NewMemoryReceiptStore()
	require.NoError(t, store.SetReceipts(sdk.Context{}.WithContext(t.Context()), []receipttypes.ReceiptRecord{{
		TxHash: txHash,
		Receipt: &evmtypes.Receipt{
			TxType:            uint32(ethtypes.DynamicFeeTxType),
			CumulativeGasUsed: 43_000,
			TxHashHex:         txHash.Hex(),
			GasUsed:           22_000,
			EffectiveGasPrice: 17,
			BlockNumber:       7,
			TransactionIndex:  2,
			Status:            uint32(ethtypes.ReceiptStatusSuccessful),
			From:              sender.Hex(),
			To:                recipient.Hex(),
			Logs: []*evmtypes.Log{{
				Address: logAddress.Hex(),
				Topics:  []string{topic.Hex()},
				Data:    []byte{4, 5, 6},
				Index:   3,
			}},
			LogsBloom: bloom.Bytes(),
		},
	}}))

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
	txHash := common.Hash{1}
	store := evmonly.NewMemoryReceiptStore()
	require.NoError(t, store.SetReceipts(sdk.Context{}.WithContext(t.Context()), []receipttypes.ReceiptRecord{{
		TxHash: txHash,
		Receipt: &evmtypes.Receipt{
			TxHashHex:   txHash.Hex(),
			BlockNumber: 7,
		},
	}}))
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
	require.NoError(t, store.SetReceipts(sdk.Context{}.WithContext(t.Context()), []receipttypes.ReceiptRecord{{
		TxHash: tx.Hash(),
		Receipt: &evmtypes.Receipt{
			TxHashHex:        tx.Hash().Hex(),
			BlockNumber:      9,
			TransactionIndex: 1,
			From:             sender.Hex(),
		},
	}}))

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
	require.NoError(t, store.SetReceipts(sdk.Context{}.WithContext(t.Context()), []receipttypes.ReceiptRecord{{
		TxHash: tx.Hash(),
		Receipt: &evmtypes.Receipt{
			TxHashHex:        tx.Hash().Hex(),
			BlockNumber:      3,
			TransactionIndex: 0,
			From:             sender.Hex(),
		},
	}}))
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
	txHash := common.Hash{1}
	store := evmonly.NewMemoryReceiptStore()
	require.NoError(t, store.SetReceipts(sdk.Context{}.WithContext(t.Context()), []receipttypes.ReceiptRecord{{
		TxHash: txHash,
		Receipt: &evmtypes.Receipt{
			TxHashHex:   txHash.Hex(),
			BlockNumber: 7,
		},
	}}))
	backend := &testBackend{
		block: func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
			return nil, nil
		},
	}

	got, err := (&txAPI{backend: withStore(backend, store)}).GetTransactionByHash(t.Context(), txHash)

	require.NoError(t, err)
	require.Nil(t, got)
}

// testHistory is a history holding txs and receipts, or failing every read with err when it is set. reads
// counts the reads it served.
type testHistory struct {
	archive.ArchivalReader
	txs      map[common.Hash]*archive.Transaction
	receipts map[common.Hash]*archive.Tx
	err      error
	reads    int
}

func (h *testHistory) ReceiptByHash(_ context.Context, hash common.Hash) (*archive.Tx, error) {
	h.reads++
	if h.err != nil {
		return nil, h.err
	}
	tx, ok := h.receipts[hash]
	if !ok {
		return nil, archive.ErrNotFound
	}
	return tx, nil
}

func (h *testHistory) TransactionByHash(_ context.Context, hash common.Hash) (*archive.Transaction, error) {
	h.reads++
	if h.err != nil {
		return nil, h.err
	}
	tx, ok := h.txs[hash]
	if !ok {
		return nil, archive.ErrNotFound
	}
	return tx, nil
}

// AccountAt, StorageAt and Code hold no state: state reads do not go through this API.
func (h *testHistory) AccountAt(context.Context, common.Address, uint64) (gigatypes.Account, uint64, error) {
	return gigatypes.Account{}, 0, archive.ErrNotFound
}

func (h *testHistory) StorageAt(context.Context, common.Address, common.Hash, uint64) (common.Hash, uint64, error) {
	return common.Hash{}, 0, archive.ErrNotFound
}

func (h *testHistory) Code(context.Context, common.Hash) ([]byte, error) {
	return nil, archive.ErrNotFound
}

func (h *testHistory) Close() error { return nil }

func TestGetTransactionByHashReadsHistoryForATransactionTheNodeDoesNotHold(t *testing.T) {
	tx, _ := testSignedTransaction(t)
	chainID := big.NewInt(713700)
	sender, err := ethtypes.Sender(ethtypes.LatestSignerForChainID(chainID), tx)
	require.NoError(t, err)
	blockHash := common.HexToHash("0xabcd")
	chainConfig := testChainConfig(chainID)
	api := &txAPI{
		backend: &testBackend{
			block: func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
				t.Fatal("block lookup reached for a hash the node does not hold")
				return nil, nil
			},
			blockNumber: func() uint64 { return 9 },
			chainConfig: func() *params.ChainConfig { return chainConfig },
			store:       evmonly.NewMemoryReceiptStore(),
		},
		history: &testHistory{txs: map[common.Hash]*archive.Transaction{tx.Hash(): {
			Tx: tx, Sender: sender, Index: 1, BlockNumber: 9, BlockHash: blockHash, BlockUnixNano: 1_700_000_000_000_000_000,
			BaseFee: big.NewInt(1_000_000_000),
		}}},
	}

	got, err := api.GetTransactionByHash(t.Context(), tx.Hash())
	require.NoError(t, err)
	require.Equal(t, export.NewRPCTransaction(tx, blockHash, 9, 1_700_000_000, 1, big.NewInt(1_000_000_000), chainConfig), got)
	require.Equal(t, sender, got.From)

	got, err = api.GetTransactionByHash(t.Context(), common.Hash{9})
	require.NoError(t, err)
	require.Nil(t, got, "a hash history does not hold either")
}

func TestGetTransactionByHashLeavesHistoryAloneForATransactionAwaitingFinalization(t *testing.T) {
	txHash := common.Hash{1}
	store := evmonly.NewMemoryReceiptStore()
	require.NoError(t, store.SetReceipts(sdk.Context{}.WithContext(t.Context()), []receipttypes.ReceiptRecord{{
		TxHash:  txHash,
		Receipt: &evmtypes.Receipt{TxHashHex: txHash.Hex(), BlockNumber: 7},
	}}))
	history := &testHistory{}
	api := &txAPI{
		backend: &testBackend{
			// No block at height 7 yet: it is above the committed head.
			block: func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
				return nil, nil
			},
			store: store,
		},
		history: history,
	}

	got, err := api.GetTransactionByHash(t.Context(), txHash)

	require.NoError(t, err)
	require.Nil(t, got)
	require.Zero(t, history.reads)
}

func TestGetTransactionByHashLeavesOutATransactionAboveTheCommittedHead(t *testing.T) {
	tx, _ := testSignedTransaction(t)
	chainConfig := testChainConfig(big.NewInt(713700))
	head := uint64(8)
	api := &txAPI{
		backend: &testBackend{
			blockNumber: func() uint64 { return head },
			chainConfig: func() *params.ChainConfig { return chainConfig },
			store:       evmonly.NewMemoryReceiptStore(),
		},
		history: &testHistory{txs: map[common.Hash]*archive.Transaction{tx.Hash(): {
			Tx: tx, Index: 0, BlockNumber: 9, BlockHash: common.Hash{0xb9}, BaseFee: big.NewInt(1_000_000_000),
		}}},
	}

	// A restarted node executes again blocks history already holds.
	got, err := api.GetTransactionByHash(t.Context(), tx.Hash())
	require.NoError(t, err)
	require.Nil(t, got)

	head = 9
	got, err = api.GetTransactionByHash(t.Context(), tx.Hash())
	require.NoError(t, err)
	require.NotNil(t, got, "once the node has executed the block again")
	require.Equal(t, big.NewInt(9), got.BlockNumber.ToInt())
}

func TestGetTransactionByHashReportsAHistoryFailure(t *testing.T) {
	down := errors.New("connection refused")
	api := &txAPI{backend: &testBackend{store: evmonly.NewMemoryReceiptStore()}, history: &testHistory{err: down}}

	got, err := api.GetTransactionByHash(t.Context(), common.Hash{9})

	require.ErrorIs(t, err, down)
	require.ErrorContains(t, err, "read transaction from history")
	require.Nil(t, got)
}

func TestGetTransactionByHashReturnsTheRequestErrorWhenTheRequestEnds(t *testing.T) {
	api := &txAPI{
		backend: &testBackend{store: evmonly.NewMemoryReceiptStore()},
		history: &testHistory{err: errors.New("use of closed network connection")},
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	got, err := api.GetTransactionByHash(ctx, common.Hash{9})

	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, got)
}

// archivedReceipt returns tx, sent by sender, as history holds it, at index 1 of block 9 with hash blockHash.
func archivedReceipt(tx *ethtypes.Transaction, sender common.Address, blockHash common.Hash) *archive.Tx {
	lg := &ethtypes.Log{Address: common.Address{0x30}, Topics: []common.Hash{{0x45}}, Data: []byte{4, 5, 6},
		BlockNumber: 9, BlockHash: blockHash, TxHash: tx.Hash(), TxIndex: 1, Index: 3}
	receipt := &ethtypes.Receipt{Type: tx.Type(), Status: ethtypes.ReceiptStatusSuccessful,
		CumulativeGasUsed: 43_000, GasUsed: 21_000, EffectiveGasPrice: big.NewInt(17), TxHash: tx.Hash(),
		BlockNumber: big.NewInt(9), BlockHash: blockHash, TransactionIndex: 1, Logs: []*ethtypes.Log{lg}}
	receipt.Bloom = ethtypes.CreateBloom(receipt)
	return &archive.Tx{Tx: tx, Sender: sender, Receipt: receipt}
}

func TestGetTransactionReceiptReadsHistoryForATransactionTheNodeDoesNotHold(t *testing.T) {
	tx, _ := testSignedTransaction(t)
	sender, err := ethtypes.Sender(ethtypes.LatestSignerForChainID(big.NewInt(713700)), tx)
	require.NoError(t, err)
	blockHash := common.HexToHash("0xabcd")
	archived := archivedReceipt(tx, sender, blockHash)
	api := &txAPI{
		backend: &testBackend{
			block: func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
				t.Fatal("block lookup reached for a hash the node does not hold")
				return nil, nil
			},
			blockNumber: func() uint64 { return 9 },
			store:       evmonly.NewMemoryReceiptStore(),
		},
		history: &testHistory{receipts: map[common.Hash]*archive.Tx{tx.Hash(): archived}},
	}

	got, err := api.GetTransactionReceipt(t.Context(), tx.Hash())
	require.NoError(t, err)
	require.Equal(t, map[string]any{
		"blockHash":         blockHash,
		"blockNumber":       hexutil.Uint64(9),
		"contractAddress":   (*common.Address)(nil),
		"cumulativeGasUsed": hexutil.Uint64(43_000),
		"effectiveGasPrice": (*hexutil.Big)(big.NewInt(17)),
		"from":              sender,
		"gasUsed":           hexutil.Uint64(21_000),
		"logs":              archived.Receipt.Logs,
		"logsBloom":         archived.Receipt.Bloom,
		"status":            hexutil.Uint64(ethtypes.ReceiptStatusSuccessful),
		"to":                tx.To(),
		"transactionHash":   tx.Hash(),
		"transactionIndex":  hexutil.Uint64(1),
		"type":              hexutil.Uint64(ethtypes.LegacyTxType),
	}, got)

	got, err = api.GetTransactionReceipt(t.Context(), common.Hash{9})
	require.NoError(t, err)
	require.Nil(t, got, "a hash history does not hold either")
}

func TestGetTransactionReceiptLeavesHistoryAloneForATransactionAwaitingFinalization(t *testing.T) {
	txHash := common.Hash{1}
	store := evmonly.NewMemoryReceiptStore()
	require.NoError(t, store.SetReceipts(sdk.Context{}.WithContext(t.Context()), []receipttypes.ReceiptRecord{{
		TxHash:  txHash,
		Receipt: &evmtypes.Receipt{TxHashHex: txHash.Hex(), BlockNumber: 7},
	}}))
	history := &testHistory{}
	api := &txAPI{
		backend: &testBackend{
			// No block at height 7 yet: it is above the committed head.
			block: func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
				return nil, nil
			},
			store: store,
		},
		history: history,
	}

	got, err := api.GetTransactionReceipt(t.Context(), txHash)

	require.NoError(t, err)
	require.Nil(t, got)
	require.Zero(t, history.reads)
}

func TestGetTransactionReceiptLeavesOutAReceiptAboveTheCommittedHead(t *testing.T) {
	tx, _ := testSignedTransaction(t)
	head := uint64(8)
	api := &txAPI{
		backend: &testBackend{blockNumber: func() uint64 { return head }, store: evmonly.NewMemoryReceiptStore()},
		history: &testHistory{receipts: map[common.Hash]*archive.Tx{
			tx.Hash(): archivedReceipt(tx, common.Address{0x5e}, common.Hash{0xb9}),
		}},
	}

	// A restarted node executes again blocks history already holds.
	got, err := api.GetTransactionReceipt(t.Context(), tx.Hash())
	require.NoError(t, err)
	require.Nil(t, got)

	head = 9
	got, err = api.GetTransactionReceipt(t.Context(), tx.Hash())
	require.NoError(t, err)
	require.Equal(t, hexutil.Uint64(9), got["blockNumber"], "once the node has executed the block again")
}

func TestGetTransactionReceiptReportsAHistoryFailure(t *testing.T) {
	down := errors.New("connection refused")
	api := &txAPI{backend: &testBackend{store: evmonly.NewMemoryReceiptStore()}, history: &testHistory{err: down}}

	got, err := api.GetTransactionReceipt(t.Context(), common.Hash{9})
	require.ErrorIs(t, err, down)
	require.ErrorContains(t, err, "read transaction receipt from history")
	require.Nil(t, got)

	api.history = &testHistory{err: errors.New("use of closed network connection")}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	got, err = api.GetTransactionReceipt(ctx, common.Hash{9})
	require.ErrorIs(t, err, context.Canceled, "a read the request ended reports the request's end")
	require.Nil(t, got)
}

func TestGetTransactionByHashEndToEnd(t *testing.T) {
	tx, raw := testSignedTransaction(t)
	sender, err := ethtypes.Sender(ethtypes.LatestSignerForChainID(big.NewInt(713700)), tx)
	require.NoError(t, err)
	blockHash := common.HexToHash("0xabcd")
	store := evmonly.NewMemoryReceiptStore()
	require.NoError(t, store.SetReceipts(sdk.Context{}.WithContext(t.Context()), []receipttypes.ReceiptRecord{{
		TxHash: tx.Hash(),
		Receipt: &evmtypes.Receipt{
			TxHashHex:        tx.Hash().Hex(),
			BlockNumber:      4,
			TransactionIndex: 0,
			From:             sender.Hex(),
		},
	}}))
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
	txHash := common.Hash{1}
	// Setup: one real receipt so overflow/lookup cases have something to find.
	store := evmonly.NewMemoryReceiptStore()
	require.NoError(t, store.SetReceipts(sdk.Context{}.WithContext(t.Context()), []receipttypes.ReceiptRecord{{
		TxHash: txHash,
		Receipt: &evmtypes.Receipt{
			TxHashHex:   txHash.Hex(),
			BlockNumber: 7,
		},
	}}))

	t.Run("store error", func(t *testing.T) {
		want := errors.New("receipt db closed")
		api := &txAPI{
			backend: &testBackend{store: stubReceiptStore{
				GigaReceiptStore: store,
				get: func(sdk.Context, common.Hash) (*evmtypes.Receipt, error) {
					return nil, want
				},
			}},
		}

		// Test: lookup hits a store failure that is not ErrNotFound.
		got, err := api.GetTransactionReceipt(t.Context(), txHash)

		// Verify: wrapped store error, no receipt.
		require.Nil(t, got)
		require.ErrorIs(t, err, want)
		require.ErrorContains(t, err, "read transaction receipt")
	})

	t.Run("nil receipt without ErrNotFound", func(t *testing.T) {
		api := &txAPI{
			backend: &testBackend{store: stubReceiptStore{
				GigaReceiptStore: store,
				get: func(sdk.Context, common.Hash) (*evmtypes.Receipt, error) {
					return nil, nil
				},
			}},
		}

		// Test: store returns a nil receipt with a nil error.
		got, err := api.GetTransactionReceipt(t.Context(), txHash)

		// Verify: that combination is treated as a store bug, not a miss.
		require.Nil(t, got)
		require.EqualError(t, err, "receipt store returned a nil receipt")
	})

	t.Run("block number exceeds int64", func(t *testing.T) {
		overflowHash := common.Hash{2}
		api := &txAPI{
			backend: &testBackend{store: stubReceiptStore{
				GigaReceiptStore: store,
				get: func(sdk.Context, common.Hash) (*evmtypes.Receipt, error) {
					return &evmtypes.Receipt{
						TxHashHex:   overflowHash.Hex(),
						BlockNumber: math.MaxInt64 + 1,
					}, nil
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
	require.NoError(t, store.SetReceipts(sdk.Context{}.WithContext(t.Context()), []receipttypes.ReceiptRecord{{
		TxHash: tx.Hash(),
		Receipt: &evmtypes.Receipt{
			TxHashHex:        tx.Hash().Hex(),
			BlockNumber:      4,
			TransactionIndex: 3,
			From:             common.HexToAddress("0x1000000000000000000000000000000000000001").Hex(),
		},
	}}))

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
	tx, raw := testSignedTransaction(t)
	store := evmonly.NewMemoryReceiptStore()
	require.NoError(t, store.SetReceipts(sdk.Context{}.WithContext(t.Context()), []receipttypes.ReceiptRecord{{
		TxHash: tx.Hash(),
		Receipt: &evmtypes.Receipt{
			TxHashHex:        tx.Hash().Hex(),
			BlockNumber:      4,
			TransactionIndex: 0,
		},
	}}))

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

func TestGetTransactionReceiptIncludesContractAddressAndSkipsNilLogs(t *testing.T) {
	txHash := common.Hash{1}
	blockHash := common.HexToHash("0xabcd")
	created := common.HexToAddress("0x4000000000000000000000000000000000000004")
	store := evmonly.NewMemoryReceiptStore()
	require.NoError(t, store.SetReceipts(sdk.Context{}.WithContext(t.Context()), []receipttypes.ReceiptRecord{{
		TxHash: txHash,
		Receipt: &evmtypes.Receipt{
			TxHashHex:        txHash.Hex(),
			BlockNumber:      7,
			ContractAddress:  created.Hex(),
			Logs:             []*evmtypes.Log{nil},
			TransactionIndex: 0,
		},
	}}))
	api := &txAPI{
		backend: &testBackend{
			block: func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
				return &abevm.EvmBlock{Hash: blockHash}, nil
			},
			store: store,
		},
	}

	// Test: receipt with a contract address and a nil log slot.
	got, err := api.GetTransactionReceipt(t.Context(), txHash)

	// Verify: contract address is set and the nil log is dropped.
	require.NoError(t, err)
	require.Equal(t, &created, got["contractAddress"])
	require.Empty(t, got["logs"])
}

func TestTransactionErrorMethods(t *testing.T) {
	failed, succeeded, unfinalized := common.Hash{1}, common.Hash{2}, common.Hash{3}
	store := evmonly.NewMemoryReceiptStore()
	require.NoError(t, store.SetReceipts(sdk.Context{}.WithContext(t.Context()), []receipttypes.ReceiptRecord{
		{TxHash: failed, Receipt: &evmtypes.Receipt{TxHashHex: failed.Hex(), BlockNumber: 7, VmError: "execution reverted"}},
		{TxHash: succeeded, Receipt: &evmtypes.Receipt{TxHashHex: succeeded.Hex(), BlockNumber: 7}},
		{TxHash: unfinalized, Receipt: &evmtypes.Receipt{TxHashHex: unfinalized.Hex(), BlockNumber: 8}},
	}))
	backend := &testBackend{
		block: func(_ context.Context, req *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
			if *req.Height > 7 {
				return nil, nil
			}
			return &abevm.EvmBlock{}, nil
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

	for _, tc := range []struct {
		name     string
		hash     common.Hash
		want     string
		notFound bool
	}{
		{name: "failed transaction", hash: failed, want: "execution reverted"},
		{name: "successful transaction", hash: succeeded, want: ""},
		{name: "unknown hash", hash: common.Hash{9}, notFound: true},
		{name: "block not finalized", hash: unfinalized, notFound: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var byHash string
			require.NoError(t, client.CallContext(t.Context(), &byHash, "eth_getTransactionErrorByHash", tc.hash))
			require.Equal(t, tc.want, byHash)

			var vmError string
			err := client.CallContext(t.Context(), &vmError, "eth_getVMError", tc.hash)
			if tc.notFound {
				require.ErrorContains(t, err, receiptdb.ErrNotFound.Error())
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.want, vmError)
		})
	}
}

func TestTransactionErrorMethodsSurfaceStoreErrors(t *testing.T) {
	storeErr := errors.New("store unavailable")
	api := &txAPI{backend: &testBackend{store: stubReceiptStore{
		get: func(sdk.Context, common.Hash) (*evmtypes.Receipt, error) { return nil, storeErr },
	}}}

	for _, tc := range []struct {
		name   string
		method func(context.Context, common.Hash) (string, error)
	}{
		{name: "eth_getVMError", method: api.GetVMError},
		{name: "eth_getTransactionErrorByHash", method: api.GetTransactionErrorByHash},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.method(t.Context(), common.Hash{1})
			require.ErrorIs(t, err, storeErr)
			require.Empty(t, got)
		})
	}
}

func TestGetRawTransactionByHash(t *testing.T) {
	tx, raw := testSignedTransaction(t)
	pendingHash := common.Hash{1}
	store := evmonly.NewMemoryReceiptStore()
	require.NoError(t, store.SetReceipts(sdk.Context{}.WithContext(t.Context()), []receipttypes.ReceiptRecord{
		{TxHash: tx.Hash(), Receipt: &evmtypes.Receipt{TxHashHex: tx.Hash().Hex(), BlockNumber: 4, TransactionIndex: 1}},
		{TxHash: pendingHash, Receipt: &evmtypes.Receipt{TxHashHex: pendingHash.Hex(), BlockNumber: 7}},
	}))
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

func TestGetRawTransactionByHashReadsHistoryForATransactionTheNodeDoesNotHold(t *testing.T) {
	tx, _ := testSignedTransaction(t)
	head := uint64(8)
	api := &txAPI{
		backend: &testBackend{
			block: func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
				t.Fatal("block lookup reached for a hash the node does not hold")
				return nil, nil
			},
			blockNumber: func() uint64 { return head },
			store:       evmonly.NewMemoryReceiptStore(),
		},
		history: &testHistory{txs: map[common.Hash]*archive.Transaction{tx.Hash(): {
			Tx: tx, Index: 1, BlockNumber: 9, BlockHash: common.Hash{0xb9}, BaseFee: big.NewInt(1_000_000_000),
		}}},
	}

	got, err := api.GetRawTransactionByHash(t.Context(), tx.Hash())
	require.NoError(t, err)
	require.Nil(t, got, "a transaction history holds above the committed head returns no bytes")

	head = 9
	got, err = api.GetRawTransactionByHash(t.Context(), tx.Hash())
	require.NoError(t, err)
	want, err := tx.MarshalBinary()
	require.NoError(t, err)
	require.Equal(t, hexutil.Bytes(want), got)

	got, err = api.GetRawTransactionByHash(t.Context(), common.Hash{9})
	require.NoError(t, err)
	require.Nil(t, got, "a hash history does not hold either returns no bytes")
}

func TestGetRawTransactionByHashLeavesHistoryAloneForATransactionAwaitingFinalization(t *testing.T) {
	txHash := common.Hash{1}
	store := evmonly.NewMemoryReceiptStore()
	require.NoError(t, store.SetReceipts(sdk.Context{}.WithContext(t.Context()), []receipttypes.ReceiptRecord{{
		TxHash:  txHash,
		Receipt: &evmtypes.Receipt{TxHashHex: txHash.Hex(), BlockNumber: 7},
	}}))
	history := &testHistory{}
	api := &txAPI{
		backend: &testBackend{
			// No block at height 7 yet: it is above the committed head.
			block: func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
				return nil, nil
			},
			store: store,
		},
		history: history,
	}

	got, err := api.GetRawTransactionByHash(t.Context(), txHash)

	require.NoError(t, err)
	require.Nil(t, got)
	require.Zero(t, history.reads)
}

func TestGetRawTransactionByHashReportsAHistoryFailure(t *testing.T) {
	down := errors.New("connection refused")
	api := &txAPI{backend: &testBackend{store: evmonly.NewMemoryReceiptStore()}, history: &testHistory{err: down}}

	got, err := api.GetRawTransactionByHash(t.Context(), common.Hash{9})

	require.ErrorIs(t, err, down)
	require.ErrorContains(t, err, "read transaction from history")
	require.Nil(t, got)
}

func TestHandlerEncodesRawTransactions(t *testing.T) {
	tx, raw := testSignedTransaction(t)
	store := evmonly.NewMemoryReceiptStore()
	require.NoError(t, store.SetReceipts(sdk.Context{}.WithContext(t.Context()), []receipttypes.ReceiptRecord{
		{TxHash: tx.Hash(), Receipt: &evmtypes.Receipt{TxHashHex: tx.Hash().Hex(), BlockNumber: 4}},
	}))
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
