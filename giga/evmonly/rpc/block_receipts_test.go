package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/evmonly"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/rpc/coretypes"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
)

// floorReceiptStore overrides EarliestVersion on an otherwise real store,
// answering successive calls from floors and repeating the last one.
type floorReceiptStore struct {
	receiptdb.ReceiptStore
	floors []int64
}

func (s *floorReceiptStore) EarliestVersion() int64 {
	floor := s.floors[0]
	if len(s.floors) > 1 {
		s.floors = s.floors[1:]
	}
	return floor
}

// decodeBlockReceipts splits an eth_getBlockReceipts result into its receipts.
func decodeBlockReceipts(t *testing.T, encoded json.RawMessage) []json.RawMessage {
	t.Helper()
	var receipts []json.RawMessage
	require.NoError(t, json.Unmarshal(encoded, &receipts))
	return receipts
}

// receiptTxHashes returns the transactionHash of each encoded receipt, in order.
func receiptTxHashes(t *testing.T, encoded json.RawMessage) []common.Hash {
	t.Helper()
	var receipts []struct {
		TransactionHash common.Hash `json:"transactionHash"`
	}
	require.NoError(t, json.Unmarshal(encoded, &receipts))
	hashes := make([]common.Hash, len(receipts))
	for i, r := range receipts {
		hashes[i] = r.TransactionHash
	}
	return hashes
}

func TestGetBlockReceipts(t *testing.T) {
	blockHash := common.HexToHash("0xabcd")
	twoTxBlock, tx1, tx2, store := multiTxBlock(t, 9, blockHash, time.Unix(1_700_000_000, 0))
	emptyBlock := &abevm.EvmBlock{Hash: blockHash, Height: 4, Time: time.Unix(1_700_000_000, 0)}

	unindexedBlock := &abevm.EvmBlock{Hash: blockHash, Height: 10, Time: time.Unix(1_700_000_000, 0)}

	backendErr := errors.New("block store unavailable")
	byNumber := ethrpc.BlockNumberOrHashWithNumber
	byHash := ethrpc.BlockNumberOrHashWithHash(blockHash, false)
	heightOf := func(h int64) *coretypes.Int64 {
		height := coretypes.Int64(h)
		return &height
	}
	both := []common.Hash{tx1.Hash(), tx2.Hash()}

	for _, tc := range []struct {
		name       string
		arg        ethrpc.BlockNumberOrHash
		head       uint64
		floors     []int64
		wantHeight *coretypes.Int64
		block      *abevm.EvmBlock
		blockErr   error
		want       []common.Hash
		wantErr    error
	}{
		// Current-state tags all resolve to the latest block whose receipts are indexed.
		{name: "latest", arg: byNumber(ethrpc.LatestBlockNumber), wantHeight: heightOf(9), block: twoTxBlock, want: both},
		{name: "safe", arg: byNumber(ethrpc.SafeBlockNumber), wantHeight: heightOf(9), block: twoTxBlock, want: both},
		{name: "finalized", arg: byNumber(ethrpc.FinalizedBlockNumber), wantHeight: heightOf(9), block: twoTxBlock, want: both},
		{name: "pending", arg: byNumber(ethrpc.PendingBlockNumber), wantHeight: heightOf(9), block: twoTxBlock, want: both},
		{name: "tag behind a committed head the receipts have not reached", arg: byNumber(ethrpc.LatestBlockNumber), head: 12, wantHeight: heightOf(9), block: twoTxBlock, want: both},
		{name: "explicit height", arg: byNumber(9), wantHeight: heightOf(9), block: twoTxBlock, want: both},
		{name: "known hash", arg: byHash, wantHeight: heightOf(9), block: twoTxBlock, want: both},
		{name: "empty block is an empty list, not null", arg: byNumber(4), wantHeight: heightOf(4), block: emptyBlock, want: []common.Hash{}},
		// Requests with no block, or with receipts not yet indexed, answer null, not an error.
		{name: "height not yet indexed", arg: byNumber(10), wantHeight: heightOf(10), block: unindexedBlock},
		{name: "hash not yet indexed", arg: byHash, block: unindexedBlock},
		{name: "future height", arg: byNumber(100), wantHeight: heightOf(100)},
		// earliest and 0x0 resolve to the earliest block the receipt store retains.
		{name: "earliest", arg: byNumber(ethrpc.EarliestBlockNumber), floors: []int64{9}, wantHeight: heightOf(9), block: twoTxBlock, want: both},
		{name: "0x0", arg: byNumber(0), floors: []int64{9}, wantHeight: heightOf(9), block: twoTxBlock, want: both},
		{name: "nil block", arg: byNumber(9), wantHeight: heightOf(9)},
		{name: "unknown hash", arg: byHash},
		// A pruned height or receipts, a missing block selector, and any other backend failure are errors.
		{name: "pruned height", arg: byNumber(1), wantHeight: heightOf(1), blockErr: abevm.ErrPruned, wantErr: abevm.ErrPruned},
		{name: "pruned receipts", arg: byNumber(9), floors: []int64{10}, wantHeight: heightOf(9), block: twoTxBlock, wantErr: errBlockReceiptsPruned},
		{name: "neither number nor hash", wantErr: errBlockReceiptsNoBlock},
		{name: "unexpected backend error by number", arg: byNumber(9), wantHeight: heightOf(9), blockErr: backendErr, wantErr: backendErr},
		{name: "unexpected backend error by hash", arg: byHash, blockErr: backendErr, wantErr: backendErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			head := tc.head
			if head == 0 {
				head = 9
			}
			backend := &testBackend{
				block: func(_ context.Context, req *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
					require.Equal(t, tc.wantHeight, req.Height)
					return tc.block, tc.blockErr
				},
				blockByHash: func(_ context.Context, req *coretypes.RequestBlockByHash) (*abevm.EvmBlock, error) {
					require.Equal(t, blockHash.Bytes(), []byte(req.Hash))
					return tc.block, tc.blockErr
				},
				blockNumber: func() uint64 { return head },
			}
			receipts := store
			if tc.floors != nil {
				receipts = &floorReceiptStore{ReceiptStore: store, floors: tc.floors}
			}

			got, err := (&blockAPI{backend: backend, store: receipts}).GetBlockReceipts(t.Context(), tc.arg)

			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			if tc.want == nil {
				require.Nil(t, got)
				return
			}
			require.NotNil(t, got)
			require.Equal(t, tc.want, receiptTxHashes(t, got))
		})
	}
}

// TestGetBlockReceiptsMatchesGetTransactionReceipt pins that each block receipt
// equals eth_getTransactionReceipt's answer for its hash, and that the block
// lists only receipts stored at that block: a replayed transaction keeps its
// earlier receipt and a rejected one has none. Both the iterating store and
// the by-hash fallback must agree.
func TestGetBlockReceiptsMatchesGetTransactionReceipt(t *testing.T) {
	tx1, raw1 := testSignedTransaction(t)
	tx2, raw2 := secondSignedTransaction(t)
	receiptAt := func(hash common.Hash, blockNumber uint64, index uint32) receipttypes.ReceiptRecord {
		return receipttypes.ReceiptRecord{TxHash: hash, Receipt: &evmtypes.Receipt{
			TxHashHex: hash.Hex(), BlockNumber: blockNumber, TransactionIndex: index, GasUsed: 21_000, CumulativeGasUsed: 21_000,
		}}
	}
	blockHash := common.HexToHash("0x9")
	block := &abevm.EvmBlock{
		Hash:   blockHash,
		Height: 9,
		Time:   time.Unix(1_700_000_000, 0),
		Txs:    []abevm.RawTx{raw1, raw2},
	}

	for _, tc := range []struct {
		name        string
		records     []receipttypes.ReceiptRecord
		want        []common.Hash
		wantIndexes []hexutil.Uint64
	}{
		{
			name:        "every transaction has a receipt",
			records:     []receipttypes.ReceiptRecord{receiptAt(tx1.Hash(), 9, 0), receiptAt(tx2.Hash(), 9, 1)},
			want:        []common.Hash{tx1.Hash(), tx2.Hash()},
			wantIndexes: []hexutil.Uint64{0, 1},
		},
		{
			name:        "replay keeps its receipt at the earlier block",
			records:     []receipttypes.ReceiptRecord{receiptAt(tx1.Hash(), 9, 0), receiptAt(tx2.Hash(), 3, 7)},
			want:        []common.Hash{tx1.Hash()},
			wantIndexes: []hexutil.Uint64{0},
		},
		{
			name:        "rejected transaction has no receipt",
			records:     []receipttypes.ReceiptRecord{receiptAt(tx2.Hash(), 9, 1)},
			want:        []common.Hash{tx2.Hash()},
			wantIndexes: []hexutil.Uint64{1},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			memory := evmonly.NewMemoryReceiptStore()
			require.NoError(t, memory.SetReceipts(sdk.Context{}.WithContext(t.Context()).WithBlockHeight(9), tc.records))
			backend := &testBackend{
				block: func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
					return block, nil
				},
				blockNumber: func() uint64 { return 9 },
			}
			for _, store := range []receiptdb.ReceiptStore{memory, hashOnlyReceiptStore{ReceiptStore: memory}} {
				got, err := (&blockAPI{backend: backend, store: store}).GetBlockReceipts(t.Context(), ethrpc.BlockNumberOrHashWithNumber(9))
				require.NoError(t, err)
				require.Equal(t, tc.want, receiptTxHashes(t, got))
				for i, r := range decodeBlockReceipts(t, got) {
					byHash, err := (&txAPI{backend: backend, store: store}).GetTransactionReceipt(t.Context(), tc.want[i])
					require.NoError(t, err)
					require.Equal(t, tc.wantIndexes[i], byHash["transactionIndex"])
					want, err := json.Marshal(byHash)
					require.NoError(t, err)
					require.Equal(t, string(want), string(r))
				}
			}
		})
	}
}

func TestGetBlockReceiptsSurfacesStoreErrors(t *testing.T) {
	block, tx1, _, memory := multiTxBlock(t, 9, common.HexToHash("0xabcd"), time.Unix(1_700_000_000, 0))
	backend := &testBackend{
		block: func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
			return block, nil
		},
		blockNumber: func() uint64 { return 9 },
	}
	blockReadErr := errors.New("block receipts unavailable")
	readErr := errors.New("receipt read failed")

	for _, tc := range []struct {
		name    string
		store   receiptdb.ReceiptStore
		wantErr error
	}{
		{
			name: "block read error",
			store: stubBlockReceiptsStore{ReceiptStore: memory,
				blockReceipts: func(uint64) (utils.Option[[]receipttypes.ReceiptRecord], error) {
					return utils.None[[]receipttypes.ReceiptRecord](), blockReadErr
				}},
			wantErr: blockReadErr,
		},
		{
			name:    "by-hash fallback read error",
			store:   failingGasReceiptStore{ReceiptStore: hashOnlyReceiptStore{ReceiptStore: memory}, hash: tx1.Hash(), err: readErr},
			wantErr: readErr,
		},
		{
			name:    "receipts pruned during the read",
			store:   &floorReceiptStore{ReceiptStore: memory, floors: []int64{0, 10}},
			wantErr: errBlockReceiptsPruned,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := (&blockAPI{backend: backend, store: tc.store}).GetBlockReceipts(t.Context(), ethrpc.BlockNumberOrHashWithNumber(9))
			require.ErrorIs(t, err, tc.wantErr)
			require.Nil(t, got)
		})
	}
}

func TestGetBlockReceiptsEndToEnd(t *testing.T) {
	blockHash := common.HexToHash("0xabcd")
	block, tx1, tx2, store := multiTxBlock(t, 9, blockHash, time.Unix(1_700_000_000, 0))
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
		blockNumber: func() uint64 { return 9 },
	}
	handler, err := newHandler(backend, store, noRPCLimits)
	require.NoError(t, err)
	t.Cleanup(handler.Stop)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := ethrpc.DialHTTP(server.URL)
	require.NoError(t, err)
	t.Cleanup(client.Close)

	type encodedReceipt struct {
		BlockHash        common.Hash    `json:"blockHash"`
		TransactionHash  common.Hash    `json:"transactionHash"`
		TransactionIndex hexutil.Uint64 `json:"transactionIndex"`
	}
	want := []encodedReceipt{
		{BlockHash: blockHash, TransactionHash: tx1.Hash(), TransactionIndex: 0},
		{BlockHash: blockHash, TransactionHash: tx2.Hash(), TransactionIndex: 1},
	}
	for _, arg := range []any{"latest", "0x9", blockHash} {
		var got []encodedReceipt
		require.NoError(t, client.CallContext(t.Context(), &got, "eth_getBlockReceipts", arg))
		require.Equal(t, want, got)
	}

	var missing []encodedReceipt
	require.NoError(t, client.CallContext(t.Context(), &missing, "eth_getBlockReceipts", common.Hash{9}))
	require.Nil(t, missing)

	err = client.CallContext(t.Context(), &missing, "eth_getBlockReceipts", map[string]any{})
	var rpcErr ethrpc.Error
	require.ErrorAs(t, err, &rpcErr)
	require.Equal(t, -32602, rpcErr.ErrorCode())
}

// TestGetBlockReceiptsReadsEachBlockOnce checks that repeated requests for a block share one
// store read, that a failed read is retried, and that a retained block is still refused once
// its receipts are pruned.
func TestGetBlockReceiptsReadsEachBlockOnce(t *testing.T) {
	block, _, _, memory := multiTxBlock(t, 9, common.HexToHash("0xabcd"), time.Unix(1_700_000_000, 0))
	backend := &testBackend{
		block: func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
			return block, nil
		},
		blockNumber: func() uint64 { return 9 },
	}
	readErr := errors.New("block receipts unavailable")
	var reads int
	floors := &floorReceiptStore{ReceiptStore: memory, floors: []int64{0}}
	store := stubBlockReceiptsStore{ReceiptStore: floors,
		blockReceipts: func(blockNumber uint64) (utils.Option[[]receipttypes.ReceiptRecord], error) {
			reads++
			if reads == 1 {
				return utils.None[[]receipttypes.ReceiptRecord](), readErr
			}
			return memory.GetBlockReceipts(blockNumber)
		}}
	api := &blockAPI{backend: backend, store: store}
	arg := ethrpc.BlockNumberOrHashWithNumber(9)

	_, err := api.GetBlockReceipts(t.Context(), arg)
	require.ErrorIs(t, err, readErr)
	first, err := api.GetBlockReceipts(t.Context(), arg)
	require.NoError(t, err)
	require.Len(t, decodeBlockReceipts(t, first), 2)
	second, err := api.GetBlockReceipts(t.Context(), arg)
	require.NoError(t, err)
	require.Equal(t, string(first), string(second))
	require.Equal(t, 2, reads)

	floors.floors = []int64{10}
	_, err = api.GetBlockReceipts(t.Context(), arg)
	require.ErrorIs(t, err, errBlockReceiptsPruned)
	require.Equal(t, 2, reads)
}

// headerOnlyBackend answers block headers and fails any read of a block's transactions.
type headerOnlyBackend struct {
	*testBackend
	header abevm.EvmBlockHeader
}

var errBlockBodyRead = errors.New("block body read")

func (b headerOnlyBackend) BlockByNumber(context.Context, utils.Option[int64]) (utils.Option[*abevm.EvmBlock], error) {
	return utils.None[*abevm.EvmBlock](), errBlockBodyRead
}

func (b headerOnlyBackend) BlockByHash(context.Context, common.Hash) (utils.Option[*abevm.EvmBlock], error) {
	return utils.None[*abevm.EvmBlock](), errBlockBodyRead
}

func (b headerOnlyBackend) BlockHeaderByNumber(context.Context, utils.Option[int64]) (utils.Option[abevm.EvmBlockHeader], error) {
	return utils.Some(b.header), nil
}

func (b headerOnlyBackend) BlockHeaderByHash(hash common.Hash) (utils.Option[abevm.EvmBlockHeader], error) {
	if hash != b.header.Hash {
		return utils.None[abevm.EvmBlockHeader](), nil
	}
	return utils.Some(b.header), nil
}

func TestGetBlockReceiptsReadsOnlyTheBlockHeader(t *testing.T) {
	block, _, _, store := multiTxBlock(t, 9, common.HexToHash("0xabcd"), time.Unix(1_700_000_000, 0))
	backend := headerOnlyBackend{
		testBackend: &testBackend{blockNumber: func() uint64 { return 9 }},
		header:      block.Header(),
	}
	api := &blockAPI{backend: backend, store: store}

	for _, arg := range []ethrpc.BlockNumberOrHash{
		ethrpc.BlockNumberOrHashWithNumber(9),
		ethrpc.BlockNumberOrHashWithNumber(ethrpc.LatestBlockNumber),
		ethrpc.BlockNumberOrHashWithHash(block.Hash, false),
	} {
		encoded, err := api.GetBlockReceipts(t.Context(), arg)
		require.NoError(t, err)
		for _, raw := range decodeBlockReceipts(t, encoded) {
			var receipt struct{ BlockHash common.Hash }
			require.NoError(t, json.Unmarshal(raw, &receipt))
			require.Equal(t, block.Hash, receipt.BlockHash)
		}
		require.Len(t, decodeBlockReceipts(t, encoded), 2)
	}

	unknown, err := api.GetBlockReceipts(t.Context(), ethrpc.BlockNumberOrHashWithHash(common.HexToHash("0x01"), false))
	require.NoError(t, err)
	require.Nil(t, unknown)

	// A store that cannot read a block's receipts at once still needs the block's transactions.
	api = &blockAPI{backend: backend, store: stubBlockReceiptsStore{ReceiptStore: store,
		blockReceipts: func(uint64) (utils.Option[[]receipttypes.ReceiptRecord], error) {
			return utils.None[[]receipttypes.ReceiptRecord](), receiptdb.ErrRangeQueryNotSupported
		}}}
	_, err = api.GetBlockReceipts(t.Context(), ethrpc.BlockNumberOrHashWithNumber(9))
	require.ErrorIs(t, err, errBlockBodyRead)
}
