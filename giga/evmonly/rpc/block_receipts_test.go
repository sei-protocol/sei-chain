package rpc

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"

	ethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/sei-protocol/sei-chain/giga/evmonly"
	"github.com/stretchr/testify/require"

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
	receiptdb.GigaReceiptStore
	floors []int64
}

func (s *floorReceiptStore) EarliestVersion() abevm.EvmHeight {
	floor := s.floors[0]
	if len(s.floors) > 1 {
		s.floors = s.floors[1:]
	}
	return abevm.EvmHeight(floor)
}

// receiptTxHashes returns the transactionHash of each encoded receipt, in order.
func receiptTxHashes(receipts []map[string]any) []common.Hash {
	hashes := make([]common.Hash, len(receipts))
	for i, r := range receipts {
		hashes[i] = r["transactionHash"].(common.Hash)
	}
	return hashes
}

func TestGetBlockReceipts(t *testing.T) {
	blockHash := common.HexToHash("0xabcd")
	twoTxBlock, tx1, tx2, store := multiTxBlock(t, 9, blockHash, time.Unix(1_700_000_000, 0), 0)
	emptyBlock := &abevm.EvmBlock{EvmBlockHeader: abevm.EvmBlockHeader{Height: 4, Timestamp: utils.OrPanic1(abevm.EvmTimestampFromTime(time.Unix(1_700_000_000, 0)))}, Hash: blockHash}

	unindexedBlock := &abevm.EvmBlock{EvmBlockHeader: abevm.EvmBlockHeader{Height: 10, Timestamp: utils.OrPanic1(abevm.EvmTimestampFromTime(time.Unix(1_700_000_000, 0)))}, Hash: blockHash}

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
		{name: "pruned receipts", arg: byNumber(9), floors: []int64{10}, wantHeight: heightOf(9), block: twoTxBlock, wantErr: abevm.ErrPruned},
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
					if tc.wantHeight == nil {
						require.Equal(t, coretypes.Int64(9), *req.Height)
					} else {
						require.Equal(t, tc.wantHeight, req.Height)
					}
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
				receipts = &floorReceiptStore{GigaReceiptStore: store, floors: tc.floors}
			}

			got, err := (&blockAPI{backend: backend, store: fixtureStore(backend, receipts)}).GetBlockReceipts(t.Context(), tc.arg)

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
			require.Equal(t, tc.want, receiptTxHashes(got))
		})
	}
}

// TestGetBlockReceiptsMatchesGetTransactionReceipt pins that each block receipt
// equals eth_getTransactionReceipt's answer for its hash, and that the block
// lists only receipts stored at that block: a replayed transaction keeps its
// earlier receipt and a rejected one has none.
func TestGetBlockReceiptsMatchesGetTransactionReceipt(t *testing.T) {
	tx1, raw1 := testSignedTransaction(t)
	tx2, raw2 := secondSignedTransaction(t)
	receiptAt := func(hash common.Hash, blockNumber uint64, index uint32) receipttypes.ReceiptRecord {
		return receipttypes.ReceiptRecord{TxHash: hash, Receipt: &evmtypes.Receipt{
			TxHashHex: hash.Hex(), BlockNumber: blockNumber, TransactionIndex: index, GasUsed: 21_000, CumulativeGasUsed: 21_000,
		}}
	}
	blockHash := common.HexToHash("0x9")
	block := &abevm.EvmBlock{EvmBlockHeader: abevm.EvmBlockHeader{Height: 9, Timestamp: utils.OrPanic1(abevm.EvmTimestampFromTime(time.Unix(1_700_000_000, 0)))}, Hash: blockHash, Txs: []abevm.RawTx{raw1, raw2}}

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
			require.NoError(t, receiptdb.SetBlocksForTesting(t.Context(), memory, tc.records))
			backend := &testBackend{
				block: func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
					return block, nil
				},
				blockNumber: func() uint64 { return 9 },
			}
			got, err := (&blockAPI{backend: backend, store: fixtureStore(backend, memory)}).GetBlockReceipts(t.Context(), ethrpc.BlockNumberOrHashWithNumber(9))
			require.NoError(t, err)
			require.Equal(t, tc.want, receiptTxHashes(got))
			for i, r := range got {
				require.Equal(t, tc.wantIndexes[i], r["transactionIndex"])
				byHash, err := (&txAPI{backend: backend, store: fixtureStore(backend, memory)}).GetTransactionReceipt(t.Context(), tc.want[i])
				require.NoError(t, err)
				require.Equal(t, byHash, r)
			}
		})
	}
}

func TestGetBlockReceiptsSurfacesStoreErrors(t *testing.T) {
	block, _, _, memory := multiTxBlock(t, 9, common.HexToHash("0xabcd"), time.Unix(1_700_000_000, 0), 0)
	backend := &testBackend{
		block: func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
			return block, nil
		},
		blockNumber: func() uint64 { return 9 },
	}
	blockReadErr := errors.New("block receipts unavailable")

	for _, tc := range []struct {
		name    string
		store   receiptdb.GigaReceiptStore
		wantErr error
	}{
		{
			name: "block read error",
			store: stubBlockReceiptsStore{GigaReceiptStore: memory,
				blockReceipts: func(abevm.EvmHeight) (utils.Option[[]receipttypes.ReceiptRecord], error) {
					return utils.None[[]receipttypes.ReceiptRecord](), blockReadErr
				}},
			wantErr: blockReadErr,
		},
		{
			name:    "receipts pruned during the read",
			store:   &floorReceiptStore{GigaReceiptStore: memory, floors: []int64{0, 10}},
			wantErr: errBlockReceiptsPruned,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := (&blockAPI{backend: backend, store: fixtureStore(backend, tc.store)}).GetBlockReceipts(t.Context(), ethrpc.BlockNumberOrHashWithNumber(9))
			require.ErrorIs(t, err, tc.wantErr)
			require.Nil(t, got)
		})
	}
}

func TestGetBlockReceiptsEndToEnd(t *testing.T) {
	blockHash := common.HexToHash("0xabcd")
	block, tx1, tx2, store := multiTxBlock(t, 9, blockHash, time.Unix(1_700_000_000, 0), 0)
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
	handler, err := newFixtureHandler(backend, store, noRPCLimits)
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
