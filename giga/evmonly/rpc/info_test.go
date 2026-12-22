package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http/httptest"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash"
	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash/receipttest"
	"github.com/sei-protocol/sei-chain/giga/evmonly"
	"github.com/sei-protocol/sei-chain/giga/evmonly/rpc/rpcerr"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/rpc/coretypes"
)

func TestBlockNumber(t *testing.T) {
	backend := &testBackend{blockNumber: func() uint64 { return 42 }}
	api := &infoAPI{backend: backend}
	number, err := api.BlockNumber(t.Context())
	require.NoError(t, err)
	require.Equal(t, hexutil.Uint64(42), number)
}

func TestBlockNumberEndToEnd(t *testing.T) {
	backend := &testBackend{blockNumber: func() uint64 { return 42 }}
	handler, err := newHandler(withStore(backend, evmonly.NewMemoryReceiptStore()), noRPCLimits)
	require.NoError(t, err)
	t.Cleanup(handler.Stop)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := ethrpc.DialHTTP(server.URL)
	require.NoError(t, err)
	t.Cleanup(client.Close)

	var got hexutil.Uint64
	require.NoError(t, client.CallContext(t.Context(), &got, "eth_blockNumber"))
	require.Equal(t, hexutil.Uint64(42), got)
}

func TestChainId(t *testing.T) {
	backend := &testBackend{chainID: func() uint64 { return 713700 }}
	api := &infoAPI{backend: backend}
	require.Equal(t, (*hexutil.Big)(big.NewInt(713700)), api.ChainId(t.Context()))
}

func TestChainIdEndToEnd(t *testing.T) {
	backend := &testBackend{chainID: func() uint64 { return 713700 }}
	handler, err := newHandler(withStore(backend, evmonly.NewMemoryReceiptStore()), noRPCLimits)
	require.NoError(t, err)
	t.Cleanup(handler.Stop)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := ethrpc.DialHTTP(server.URL)
	require.NoError(t, err)
	t.Cleanup(client.Close)

	var got hexutil.Big
	require.NoError(t, client.CallContext(t.Context(), &got, "eth_chainId"))
	require.Equal(t, *big.NewInt(713700), big.Int(got))
}

// headBlockProducedAgo serves block head as produced age before now, and no block when age is None.
func headBlockProducedAgo(head int64, age utils.Option[time.Duration]) func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
	return func(_ context.Context, req *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
		if req.Height == nil || int64(*req.Height) != head {
			return nil, fmt.Errorf("read block %v, want head %d", req.Height, head)
		}
		producedAgo, ok := age.Get()
		if !ok {
			return nil, abevm.ErrPruned
		}
		return &abevm.EvmBlock{Height: atypes.RoadHeight(head), Time: time.Now().Add(-producedAgo)}, nil
	}
}

// testEpochWithTimings returns an epoch with the default parameters but viewTimeout and roadInterval.
func testEpochWithTimings(t *testing.T, viewTimeout, roadInterval time.Duration) *atypes.Epoch {
	t.Helper()
	builder := atypes.DefaultEpochParams().ToBuilder()
	builder.ViewTimeout = viewTimeout
	builder.RoadInterval = roadInterval
	params, err := builder.Build()
	require.NoError(t, err)
	return testEpoch(params)
}

func TestSyncing(t *testing.T) {
	const head = 100
	// The default epoch parameters have a 1.5s view timeout and a 150ms road interval, so the node may
	// be 3s, or 20 blocks, behind the chain.
	for _, tc := range []struct {
		name             string
		epoch            *atypes.Epoch
		age              utils.Option[time.Duration]
		highestFinalized int64
		want             any
	}{
		{name: "head produced just now", age: utils.Some(time.Duration(0)), highestFinalized: head, want: false},
		{name: "head two view timeouts old", age: utils.Some(3 * time.Second), highestFinalized: head, want: false},
		{
			name:             "head just over two view timeouts old",
			age:              utils.Some(3*time.Second + time.Nanosecond),
			highestFinalized: head,
			want:             &syncProgress{StartingBlock: 40, CurrentBlock: head, HighestBlock: head},
		},
		{
			name:             "node cut off from the chain's blocks",
			age:              utils.Some(79 * time.Second),
			highestFinalized: head + 2,
			want:             &syncProgress{StartingBlock: 40, CurrentBlock: head, HighestBlock: head + 2},
		},
		{
			name:             "recent head behind the finalized blocks the node holds",
			age:              utils.Some(200 * time.Millisecond),
			highestFinalized: head + 2,
			want:             false,
		},
		{
			name:             "head two view timeouts of blocks behind finality",
			age:              utils.Some(time.Duration(0)),
			highestFinalized: head + 20,
			want:             false,
		},
		{
			name:             "head further behind finality",
			age:              utils.Some(time.Duration(0)),
			highestFinalized: head + 21,
			want:             &syncProgress{StartingBlock: 40, CurrentBlock: head, HighestBlock: head + 21},
		},
		{
			name:             "slower epoch keeps an older head current",
			epoch:            testEpochWithTimings(t, 10*time.Second, time.Second),
			age:              utils.Some(20 * time.Second),
			highestFinalized: head,
			want:             false,
		},
		{
			name:             "slower epoch reports a head staler than two of its view timeouts",
			epoch:            testEpochWithTimings(t, 10*time.Second, time.Second),
			age:              utils.Some(25 * time.Second),
			highestFinalized: head,
			want:             &syncProgress{StartingBlock: 40, CurrentBlock: head, HighestBlock: head},
		},
		{
			name:             "shorter road interval keeps a longer backlog current",
			epoch:            testEpochWithTimings(t, 1500*time.Millisecond, 50*time.Millisecond),
			age:              utils.Some(time.Duration(0)),
			highestFinalized: head + 60,
			want:             false,
		},
		{
			name:             "no head block",
			age:              utils.None[time.Duration](),
			highestFinalized: 0,
			want:             &syncProgress{StartingBlock: 40, CurrentBlock: head, HighestBlock: head},
		},
		{
			name:             "no head block, with finality for later blocks",
			age:              utils.None[time.Duration](),
			highestFinalized: head + 7,
			want:             &syncProgress{StartingBlock: 40, CurrentBlock: head, HighestBlock: head + 7},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				api := &infoAPI{
					backend: &testBackend{
						blockNumber:           func() uint64 { return head },
						block:                 headBlockProducedAgo(head, tc.age),
						highestFinalizedBlock: tc.highestFinalized,
						epoch:                 tc.epoch,
					},
					startingBlock: 40,
				}

				got, err := api.Syncing(t.Context())

				require.NoError(t, err)
				require.Equal(t, tc.want, got)
			})
		})
	}
}

// A head whose block timestamp runs ahead of this node's clock is still reported stale once it has
// not advanced for two view timeouts, and current again once it advances.
func TestSyncingReportsAStalledHeadAheadOfTheLocalClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		head := int64(100)
		produced := time.Now().Add(time.Hour)
		api := &infoAPI{
			backend: &testBackend{
				blockNumber: func() uint64 { return uint64(head) },
				block: func(_ context.Context, req *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
					return &abevm.EvmBlock{Height: atypes.RoadHeight(*req.Height), Time: produced}, nil
				},
				highestFinalizedBlock: head,
			},
			startingBlock: 40,
		}
		syncing := func() any {
			got, err := api.Syncing(t.Context())
			require.NoError(t, err)
			return got
		}

		require.Equal(t, false, syncing())
		time.Sleep(3 * time.Second)
		require.Equal(t, false, syncing(), "a head unchanged for two view timeouts is current")
		time.Sleep(150 * time.Millisecond)
		require.Equal(t, &syncProgress{StartingBlock: 40, CurrentBlock: 100, HighestBlock: 100}, syncing())
		head++
		require.Equal(t, false, syncing(), "an advancing head is current")
	})
}

// A node that is catching up reports progress while its backlog of finalized blocks is long, even
// though its advancing head keeps it from going idle and its block timestamps run ahead of its clock.
func TestSyncingReportsABacklogWhileTheHeadAdvances(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		head := int64(100)
		produced := time.Now().Add(time.Hour)
		api := &infoAPI{
			backend: &testBackend{
				blockNumber: func() uint64 { return uint64(head) },
				block: func(_ context.Context, req *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
					return &abevm.EvmBlock{Height: atypes.RoadHeight(*req.Height), Time: produced}, nil
				},
				highestFinalizedBlock: 150,
			},
			startingBlock: 40,
		}

		for ; head <= 105; head++ {
			got, err := api.Syncing(t.Context())
			require.NoError(t, err)
			require.Equal(t, &syncProgress{StartingBlock: 40, CurrentBlock: hexutil.Uint64(head), HighestBlock: 150}, got)
			time.Sleep(time.Second)
		}
	})
}

// Time spent reading the head block neither ages it nor counts the blocks the node finalizes
// meanwhile as a backlog.
func TestSyncingExcludesTheHeadBlockReadFromItsLag(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		live := int64(100)
		backend := &testBackend{
			blockNumber:           func() uint64 { return uint64(live) },
			highestFinalizedBlock: live,
		}
		backend.block = func(_ context.Context, req *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
			produced := time.Now()
			time.Sleep(4 * time.Second)
			live += 40
			backend.highestFinalizedBlock = live
			return &abevm.EvmBlock{Height: atypes.RoadHeight(*req.Height), Time: produced}, nil
		}
		api := &infoAPI{backend: backend}

		got, err := api.Syncing(t.Context())

		require.NoError(t, err)
		require.Equal(t, false, got)
	})
}

// A request whose pinned head the node has since moved past is judged on the node's live head.
func TestSyncingMeasuresIdlenessOnTheLiveHead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		live := int64(100)
		produced := time.Now().Add(time.Hour)
		backend := &testBackend{
			blockNumber: func() uint64 { return uint64(live) },
			block: func(_ context.Context, req *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
				return &abevm.EvmBlock{Height: atypes.RoadHeight(*req.Height), Time: produced}, nil
			},
			highestFinalizedBlock: live,
			holdState:             func() (int64, func()) { return 100, func() {} },
		}
		api := &infoAPI{backend: backend}
		got, err := api.Syncing(t.Context())
		require.NoError(t, err)
		require.Equal(t, false, got)

		time.Sleep(3*time.Second + 150*time.Millisecond)
		live++
		got, err = api.Syncing(newHeadPins(backend).attach(t.Context()))

		require.NoError(t, err)
		require.Equal(t, false, got)
	})
}

func TestHeadSightingIdle(t *testing.T) {
	var seen headSighting
	start := time.Now()

	require.Equal(t, time.Duration(0), seen.idle(100, start), "the first call starts the clock")
	require.Equal(t, 2*time.Second, seen.idle(100, start.Add(2*time.Second)))
	require.Equal(t, 3*time.Second, seen.idle(99, start.Add(3*time.Second)), "a lower head does not restart the clock")
	require.Equal(t, time.Duration(0), seen.idle(101, start.Add(4*time.Second)), "a higher head restarts the clock")
	require.Equal(t, time.Second, seen.idle(101, start.Add(5*time.Second)))
}

func TestSyncingFailsWhenTheHeadBlockCannotBeRead(t *testing.T) {
	errRead := errors.New("block store unavailable")
	api := &infoAPI{backend: &testBackend{
		blockNumber: func() uint64 { return 100 },
		block: func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
			return nil, errRead
		},
	}}

	_, err := api.Syncing(t.Context())

	require.ErrorIs(t, err, errRead)
}

func TestSyncingEndToEnd(t *testing.T) {
	for _, tc := range []struct {
		age  time.Duration
		want string
	}{
		{age: 0, want: `false`},
		{age: time.Minute, want: `{"startingBlock":"0x64","currentBlock":"0x64","highestBlock":"0x69"}`},
	} {
		backend := &testBackend{
			blockNumber:           func() uint64 { return 100 },
			block:                 headBlockProducedAgo(100, utils.Some(tc.age)),
			highestFinalizedBlock: 105,
		}
		handler, err := newHandler(withStore(backend, evmonly.NewMemoryReceiptStore()), noRPCLimits)
		require.NoError(t, err)
		t.Cleanup(handler.Stop)
		server := httptest.NewServer(handler)
		t.Cleanup(server.Close)
		client, err := ethrpc.DialHTTP(server.URL)
		require.NoError(t, err)
		t.Cleanup(client.Close)

		var got json.RawMessage
		require.NoError(t, client.CallContext(t.Context(), &got, "eth_syncing"))
		require.JSONEq(t, tc.want, string(got))
	}
}

func TestBlobsAndProofsAreNotSupported(t *testing.T) {
	handler, err := newHandler(withStore(&testBackend{}, evmonly.NewMemoryReceiptStore()), noRPCLimits)
	require.NoError(t, err)
	t.Cleanup(handler.Stop)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := ethrpc.DialHTTP(server.URL)
	require.NoError(t, err)
	t.Cleanup(client.Close)

	for _, tc := range []struct {
		method  string
		params  []any
		message string
	}{
		{method: "eth_blobBaseFee", message: "blobs not supported on this chain"},
		{
			method:  "eth_getProof",
			params:  []any{common.Address{}, []string{}, "latest"},
			message: "eth_getProof is not supported yet; please reach out to the Sei Labs if you need this endpoint",
		},
	} {
		t.Run(tc.method, func(t *testing.T) {
			var got any
			err := client.CallContext(t.Context(), &got, tc.method, tc.params...)
			requireErrorCode(t, err, rpcerr.CodeMethodNotSupported)
			require.Equal(t, tc.message, err.Error())
		})
	}
}

func testInfoBackend(gasLimit uint64, minGasPrice int64) *testBackend {
	return &testBackend{
		gasLimit:    func() uint64 { return gasLimit },
		minGasPrice: func() *big.Int { return big.NewInt(minGasPrice) },
	}
}

// testGasPriceBackend is testInfoBackend whose next block's base fee is the admission floor.
func testGasPriceBackend(gasLimit uint64, minGasPrice int64) *testBackend {
	backend := testInfoBackend(gasLimit, minGasPrice)
	backend.nextBaseFee = func() *big.Int { return big.NewInt(minGasPrice) }
	return backend
}

type uncachedMedianBlockStatsStore struct {
	receiptdb.GigaReceiptStore
	stats receipttypes.BlockStats
}

func (s uncachedMedianBlockStatsStore) GetBlockStats(sdk.Context, uint64) (receipttypes.BlockStats, error) {
	return s.stats, nil
}

// setBlockReceipt writes one block with a single priced tx, so its stored BlockStats has GasUsed=gasUsed and every
// default percentile equal to price.
func setBlockReceipt(t *testing.T, store receiptdb.GigaReceiptStore, blockNumber, gasUsed uint64, price int64) {
	t.Helper()
	storeRewardedBlock(t, store, blockNumber, rewardedReceipt{gasUsed: gasUsed, effectiveGasPrice: price})
}

// rewardedReceipt describes a transaction rewardedReceipts() builds.
type rewardedReceipt struct {
	// The gas the transaction used.
	gasUsed uint64

	// The price per unit of gas the transaction paid, in wei. Its reward is this price above the block's base fee,
	// and a price of 0 makes it not reward-eligible.
	effectiveGasPrice int64
}

// storeRewardedBlock writes block blockNumber holding one transaction per receipt, and returns the transactions.
func storeRewardedBlock(
	t *testing.T,
	store receiptdb.GigaReceiptStore,
	blockNumber uint64,
	receipts ...rewardedReceipt,
) []abevm.RawTx {
	t.Helper()
	hashables, txs := rewardedReceipts(t, blockNumber, receipts...)
	require.NoError(t, store.SetReceipts(receiptContext(t.Context()), blockNumber, hashables))
	return txs
}

// rewardedReceipts returns the receipts of block blockNumber holding one transaction per receipt, and the
// transactions.
func rewardedReceipts(
	t *testing.T,
	blockNumber uint64,
	receipts ...rewardedReceipt,
) ([]receipthash.HashableReceipt, []abevm.RawTx) {
	t.Helper()
	hashables := make([]receipthash.HashableReceipt, len(receipts))
	txs := make([]abevm.RawTx, len(receipts))
	for i, receipt := range receipts {
		builder := receipttest.NewDummyReceiptBuilder(blockNumber<<32 | uint64(i))
		builder.GasUsed = receipt.gasUsed
		builder.EffectiveGasPrice = big.NewInt(receipt.effectiveGasPrice)
		tx, hashable := builder.Build(t)
		raw, err := tx.MarshalBinary()
		require.NoError(t, err)
		hashables[i] = hashable
		txs[i] = raw
	}
	return hashables, txs
}

func TestGasPriceScalesFloorUp(t *testing.T) {
	// No latest block at all: congestionReward has nothing to escalate from, so GasPrice falls
	// back to the fixed margin over the admission floor.
	api := &infoAPI{backend: withStore(testGasPriceBackend(0, 1_000_000_000), evmonly.NewMemoryReceiptStore())}
	price, err := api.GasPrice(t.Context())
	require.NoError(t, err)
	require.Equal(t, big.NewInt(1_100_000_000), price.ToInt())
}

func TestGasPriceEscalatesWithCongestion(t *testing.T) {
	store := evmonly.NewMemoryReceiptStore()
	// gasLimit 1000, TotalGasUsed 900 -> 90% > the 80% congestion threshold -> the next base fee
	// plus the median priority fee, which is above the margin here so the escalation is what's
	// under test.
	storeRewardedBlock(t, store, 1, rewardedReceipt{gasUsed: 900, effectiveGasPrice: 500})
	api := &infoAPI{backend: withStore(testGasPriceBackend(1000, 100), store)}

	price, err := api.GasPrice(t.Context())
	require.NoError(t, err)
	require.Equal(t, big.NewInt(600), price.ToInt())
}

// TestGasPriceAddsTheMedianToTheBaseFeeNotTheFloor verifies a node MinGasPrice above the base fee
// raises only the margin, and is not counted again under the median priority fee.
func TestGasPriceAddsTheMedianToTheBaseFeeNotTheFloor(t *testing.T) {
	store := evmonly.NewMemoryReceiptStore()
	// gasLimit 1000, TotalGasUsed 900 -> congested; the base fee (0) plus the one included tx's
	// priority fee (2000) clears the margin (1100) over the MinGasPrice floor (1000).
	storeRewardedBlock(t, store, 1, rewardedReceipt{gasUsed: 900, effectiveGasPrice: 2000})
	backend := testGasPriceBackend(1000, 1000)
	backend.nextBaseFee = func() *big.Int { return new(big.Int) }
	api := &infoAPI{backend: withStore(backend, store)}

	price, err := api.GasPrice(t.Context())
	require.NoError(t, err)
	require.Equal(t, big.NewInt(2000), price.ToInt())
}

// TestGasPriceFallsBackWhenTheMedianIsBelowTheMargin verifies GasPrice falls back to the margin
// when the next base fee plus the congested-block median is below it.
func TestGasPriceFallsBackWhenTheMedianIsBelowTheMargin(t *testing.T) {
	store := evmonly.NewMemoryReceiptStore()
	// gasLimit 1000, TotalGasUsed 900 -> congested, but the base fee (100) plus the one included
	// tx's priority fee (5) is below the floor's 10% margin (110).
	storeRewardedBlock(t, store, 1, rewardedReceipt{gasUsed: 900, effectiveGasPrice: 5})
	api := &infoAPI{backend: withStore(testGasPriceBackend(1000, 100), store)}

	price, err := api.GasPrice(t.Context())
	require.NoError(t, err)
	require.Equal(t, big.NewInt(110), price.ToInt())
}

// TestGasPriceCongestionNeverAnswersBelowTheMargin verifies a congested suggestion one wei short
// of the margin falls back to the margin instead of answering below it.
func TestGasPriceCongestionNeverAnswersBelowTheMargin(t *testing.T) {
	store := evmonly.NewMemoryReceiptStore()
	// gasLimit 1000, TotalGasUsed 900 -> congested; the base fee (1000) plus the one included tx's
	// priority fee (99) is one below the floor's own 10% margin (1100).
	storeRewardedBlock(t, store, 1, rewardedReceipt{gasUsed: 900, effectiveGasPrice: 99})
	api := &infoAPI{backend: withStore(testGasPriceBackend(1000, 1000), store)}

	price, err := api.GasPrice(t.Context())
	require.NoError(t, err)
	require.Equal(t, big.NewInt(1100), price.ToInt())
}

// TestGasPriceNotCongestedAtExactlyTheThreshold verifies a block exactly at the 80% threshold
// is not treated as congested.
func TestGasPriceNotCongestedAtExactlyTheThreshold(t *testing.T) {
	store := evmonly.NewMemoryReceiptStore()
	// gasLimit 1000, TotalGasUsed 800 -> exactly 80%, not > the threshold.
	storeRewardedBlock(t, store, 1, rewardedReceipt{gasUsed: 800, effectiveGasPrice: 500})
	api := &infoAPI{backend: withStore(testGasPriceBackend(1000, 1_000_000_000), store)}

	price, err := api.GasPrice(t.Context())
	require.NoError(t, err)
	require.Equal(t, big.NewInt(1_100_000_000), price.ToInt())
}

func TestGasPriceFallsBackWhenTheMedianIsntStored(t *testing.T) {
	store := evmonly.NewMemoryReceiptStore()
	// A congested block (90% > the 80% threshold) with no reward-eligible tx, so no percentile
	// was ever computed for it: GasPrice must fall back rather than guess at one.
	storeRewardedBlock(t, store, 1, rewardedReceipt{gasUsed: 900})
	api := &infoAPI{backend: withStore(testGasPriceBackend(1000, 1_000_000_000), store)}

	price, err := api.GasPrice(t.Context())
	require.NoError(t, err)
	require.Equal(t, big.NewInt(1_100_000_000), price.ToInt())
}

func TestMaxPriorityFeePerGas(t *testing.T) {
	tests := []struct {
		name    string
		receipt rewardedReceipt
		want    int64
	}{
		{
			name:    "not congested",
			receipt: rewardedReceipt{gasUsed: 800, effectiveGasPrice: 500},
			want:    defaultPriorityFeePerGas,
		},
		{
			name:    "congested",
			receipt: rewardedReceipt{gasUsed: 900, effectiveGasPrice: 500},
			want:    500,
		},
		{
			name:    "congested without reward data",
			receipt: rewardedReceipt{gasUsed: 900},
			want:    0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := evmonly.NewMemoryReceiptStore()
			storeRewardedBlock(t, store, 1, tt.receipt)
			api := &infoAPI{backend: withStore(testInfoBackend(1000, 1), store)}

			got, err := api.MaxPriorityFeePerGas(t.Context())
			require.NoError(t, err)
			require.Equal(t, big.NewInt(tt.want), got.ToInt())
		})
	}
}

// A congested block's suggestion falls back to the default while its base fee is above the head, and fails once that
// base fee is pruned or when this node does not store it.
func TestMaxPriorityFeePerGasFollowsTheBaseFeeStatus(t *testing.T) {
	tests := []struct {
		name    string
		status  abevm.BlockStatus
		wantErr string
	}{
		{name: "above head", status: abevm.BlockAboveHead},
		{name: "pruned", status: abevm.BlockPruned, wantErr: "height is not available (requested height: 1)"},
		{name: "not stored", status: abevm.DataTypeNotStored, wantErr: "this node does not store the base fee of block 1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := evmonly.NewMemoryReceiptStore()
			storeRewardedBlock(t, store, 1, rewardedReceipt{gasUsed: 900, effectiveGasPrice: 500})
			backend := testInfoBackend(1000, 1)
			backend.baseFeesAt = map[uint64]abevm.BaseFee{1: {Status: tt.status}}
			api := &infoAPI{backend: withStore(backend, store)}

			got, err := api.MaxPriorityFeePerGas(t.Context())
			if tt.wantErr == "" {
				require.NoError(t, err)
				require.Equal(t, big.NewInt(defaultPriorityFeePerGas), got.ToInt())
				return
			}
			requireErrorCode(t, err, rpcerr.CodeResourceUnavailable)
			require.EqualError(t, err, tt.wantErr)
		})
	}
}

func TestMaxPriorityFeePerGasRecomputesUnstoredMedian(t *testing.T) {
	store := evmonly.NewMemoryReceiptStore()
	storeRewardedBlock(t, store, 1, rewardedReceipt{gasUsed: 900, effectiveGasPrice: 500})
	api := &infoAPI{
		backend: withStore(testInfoBackend(1000, 1), uncachedMedianBlockStatsStore{
			GigaReceiptStore: store,
			stats: receipttypes.BlockStats{
				TotalGasUsed: 900,
				PricePercentiles: []receipttypes.PricePercentile{
					{Percentile: 25, Price: big.NewInt(500)},
				},
			},
		}),
	}

	got, err := api.MaxPriorityFeePerGas(t.Context())
	require.NoError(t, err)
	require.Equal(t, big.NewInt(500), got.ToInt())
}

func TestFeeHistoryEmptyBlockCountReturnsEmptyResult(t *testing.T) {
	api := &infoAPI{backend: withStore(testInfoBackend(1000, 1), evmonly.NewMemoryReceiptStore())}
	result, err := api.FeeHistory(t.Context(), 0, ethrpc.LatestBlockNumber, nil)
	require.NoError(t, err)
	require.Equal(t, big.NewInt(0), result.OldestBlock.ToInt())
	require.Empty(t, result.GasUsedRatio)
	require.Nil(t, result.Reward)
}

func TestFeeHistoryValidatesRewardPercentiles(t *testing.T) {
	api := &infoAPI{backend: withStore(testInfoBackend(1000, 1), evmonly.NewMemoryReceiptStore())}
	_, err := api.FeeHistory(t.Context(), 1, ethrpc.LatestBlockNumber, []float64{50, 25})
	require.ErrorContains(t, err, "ascending")
	_, err = api.FeeHistory(t.Context(), 1, ethrpc.LatestBlockNumber, []float64{-1})
	require.ErrorContains(t, err, "ascending")
	_, err = api.FeeHistory(t.Context(), 1, ethrpc.LatestBlockNumber, []float64{101})
	require.ErrorContains(t, err, "ascending")
}

func TestFeeHistoryRejectsAnUncommittedExplicitHeight(t *testing.T) {
	store := evmonly.NewMemoryReceiptStore()
	setBlockReceipt(t, store, 1, 10, 100)
	api := &infoAPI{backend: withStore(testInfoBackend(1000, 1), store)}
	_, err := api.FeeHistory(t.Context(), 1, ethrpc.BlockNumber(5), nil)
	require.ErrorContains(t, err, "not yet available")
}

// eth_feeHistory at a head tag ends at the head its request pins, even when the receipt store
// indexes that head's block while the request waits for it.
func TestFeeHistoryEndsAtAPinnedHeadIndexedDuringItsWait(t *testing.T) {
	store := evmonly.NewMemoryReceiptStore()
	setBlockReceipt(t, store, 6, 10, 100)
	backend := withStore(testInfoBackend(1000, 1), store)
	backend.holdState = func() (int64, func()) { return 7, func() {} }
	indexHeldBlock := sync.OnceFunc(func() { setBlockReceipt(t, store, 7, 20, 100) })
	backend.blockNumberUpdates = func() utils.AtomicRecv[uint64] {
		indexHeldBlock()
		return store.Head()
	}
	api := &infoAPI{backend: backend}

	result, err := api.FeeHistory(newHeadPins(backend).attach(t.Context()), 1, ethrpc.LatestBlockNumber, nil)
	require.NoError(t, err)
	require.Equal(t, big.NewInt(7), result.OldestBlock.ToInt())
	require.Equal(t, []float64{0.02}, result.GasUsedRatio)
}

// eth_maxPriorityFeePerGas and eth_gasPrice read the block at the head their request pins, not a
// newer one the receipt store has indexed since.
func TestFeeSuggestionsReadThePinnedHead(t *testing.T) {
	store := evmonly.NewMemoryReceiptStore()
	// gasLimit 1000: block 7 is congested at 90%, and block 8 is not at 10%.
	setBlockReceipt(t, store, 7, 900, 500)
	setBlockReceipt(t, store, 8, 100, 300)
	backend := withStore(testGasPriceBackend(1000, 100), store)
	backend.holdState = func() (int64, func()) { return 7, func() {} }
	backend.blockNumberUpdates = store.Head
	api := &infoAPI{backend: backend}
	ctx := newHeadPins(backend).attach(t.Context())

	fee, err := api.MaxPriorityFeePerGas(ctx)
	require.NoError(t, err)
	require.Equal(t, big.NewInt(500), fee.ToInt())
	price, err := api.GasPrice(ctx)
	require.NoError(t, err)
	require.Equal(t, big.NewInt(600), price.ToInt())
}

func TestFeeHistoryUsesStoredGasUsedRatio(t *testing.T) {
	store := evmonly.NewMemoryReceiptStore()
	setBlockReceipt(t, store, 1, 10, 100)
	setBlockReceipt(t, store, 2, 20, 100)
	api := &infoAPI{backend: withStore(testInfoBackend(1000, 1), store)}

	result, err := api.FeeHistory(t.Context(), 2, ethrpc.LatestBlockNumber, nil)
	require.NoError(t, err)
	require.Equal(t, big.NewInt(1), result.OldestBlock.ToInt())
	require.Equal(t, []float64{0.01, 0.02}, result.GasUsedRatio)
	// One base fee entry more than gasUsedRatio, each the backend's, zero here.
	require.Len(t, result.BaseFee, 3)
	for _, bf := range result.BaseFee {
		require.Equal(t, big.NewInt(0), bf.ToInt())
	}
	require.Nil(t, result.Reward)
}

// eth_feeHistory reports each block's base fee, then the base fee of the block after the newest one.
func TestFeeHistoryReportsEachBlocksBaseFee(t *testing.T) {
	store := evmonly.NewMemoryReceiptStore()
	storeReceipts(t, store, 1)
	storeReceipts(t, store, 2)
	backend := testInfoBackend(1000, 1)
	backend.blockNumber = func() uint64 { return 2 }
	backend.baseFeesAt = map[uint64]abevm.BaseFee{
		1: foundBaseFee(big.NewInt(7)),
		2: foundBaseFee(big.NewInt(8)),
		3: foundBaseFee(big.NewInt(9)),
	}
	api := &infoAPI{backend: withStore(backend, store)}

	latest, err := api.FeeHistory(t.Context(), 2, ethrpc.LatestBlockNumber, nil)
	require.NoError(t, err)
	require.Equal(t, []*big.Int{big.NewInt(7), big.NewInt(8), big.NewInt(9)}, toBigInts(latest.BaseFee))

	past, err := api.FeeHistory(t.Context(), 1, ethrpc.BlockNumber(1), nil)
	require.NoError(t, err)
	require.Equal(t, []*big.Int{big.NewInt(7), big.NewInt(8)}, toBigInts(past.BaseFee))
}

// A block whose base fee is above the head ends the range two blocks before it, since the block before it is reported
// with its base fee.
func TestFeeHistoryEndsBeforeABaseFeeAboveTheHead(t *testing.T) {
	store := evmonly.NewMemoryReceiptStore()
	for height := uint64(1); height <= 4; height++ {
		storeReceipts(t, store, height)
	}
	backend := testInfoBackend(1000, 1)
	backend.blockNumber = func() uint64 { return 4 }
	backend.baseFeesAt = map[uint64]abevm.BaseFee{
		1: foundBaseFee(big.NewInt(7)),
		2: foundBaseFee(big.NewInt(8)),
		3: foundBaseFee(big.NewInt(9)),
		4: {Status: abevm.BlockAboveHead},
		5: {Status: abevm.BlockAboveHead},
	}
	api := &infoAPI{backend: withStore(backend, store)}

	result, err := api.FeeHistory(t.Context(), 4, ethrpc.LatestBlockNumber, nil)
	require.NoError(t, err)
	require.Equal(t, big.NewInt(1), result.OldestBlock.ToInt())
	require.Len(t, result.GasUsedRatio, 2)
	require.Equal(t, []*big.Int{big.NewInt(7), big.NewInt(8), big.NewInt(9)}, toBigInts(result.BaseFee))

	_, err = api.FeeHistory(t.Context(), 1, ethrpc.BlockNumber(4), nil)
	requireErrorCode(t, err, rpcerr.CodeResourceUnavailable)
	require.EqualError(t, err, "the base fee of block 4 is not yet available")
}

// The base fee of the block after the newest one reported fails the request when this node does not store it.
func TestFeeHistoryFailsWhenTheNextBaseFeeIsNotStored(t *testing.T) {
	store := evmonly.NewMemoryReceiptStore()
	storeReceipts(t, store, 1)
	backend := testInfoBackend(1000, 1)
	backend.blockNumber = func() uint64 { return 1 }
	backend.baseFeesAt = map[uint64]abevm.BaseFee{
		1: foundBaseFee(big.NewInt(7)),
		2: {Status: abevm.DataTypeNotStored},
	}
	api := &infoAPI{backend: withStore(backend, store)}

	_, err := api.FeeHistory(t.Context(), 1, ethrpc.LatestBlockNumber, nil)
	requireErrorCode(t, err, rpcerr.CodeResourceUnavailable)
	require.EqualError(t, err, "this node does not store the base fee of block 2")
}

func TestFeeHistorySkipsPrunedHeights(t *testing.T) {
	store := evmonly.NewMemoryReceiptStore()
	setBlockReceipt(t, store, 3, 10, 100)
	require.NoError(t, store.SetPruningHeight(3)) // blocks 1-2 pruned; 3 is the oldest retained
	api := &infoAPI{backend: withStore(testInfoBackend(1000, 1), store)}

	result, err := api.FeeHistory(t.Context(), 3, ethrpc.BlockNumber(3), nil)
	require.NoError(t, err)
	require.Equal(t, big.NewInt(3), result.OldestBlock.ToInt(), "the earliest retained height, not the earliest requested")
	require.Equal(t, []float64{0.01}, result.GasUsedRatio)
}

// TestFeeHistoryEarliestRespectsThePruneFloor verifies "earliest" resolves to the oldest
// retained height, not a hardcoded 1, once history has been pruned.
func TestFeeHistoryEarliestRespectsThePruneFloor(t *testing.T) {
	store := evmonly.NewMemoryReceiptStore()
	for h := uint64(1); h <= 5; h++ {
		setBlockReceipt(t, store, h, 10, 100)
	}
	require.NoError(t, store.SetPruningHeight(3)) // blocks 1-2 pruned; 3 is the oldest retained

	api := &infoAPI{backend: withStore(testInfoBackend(1000, 1), store)}
	result, err := api.FeeHistory(t.Context(), 1, ethrpc.EarliestBlockNumber, nil)
	require.NoError(t, err)
	require.Equal(t, big.NewInt(3), result.OldestBlock.ToInt())
}

// TestFeeHistoryZeroIsEarliest pins that 0x0 resolves like "earliest".
func TestFeeHistoryZeroIsEarliest(t *testing.T) {
	store := evmonly.NewMemoryReceiptStore()
	for h := uint64(1); h <= 5; h++ {
		setBlockReceipt(t, store, h, 10, 100)
	}
	require.NoError(t, store.SetPruningHeight(3))

	api := &infoAPI{backend: withStore(testInfoBackend(1000, 1), store)}
	result, err := api.FeeHistory(t.Context(), 1, ethrpc.BlockNumber(0), nil)
	require.NoError(t, err)
	require.Equal(t, big.NewInt(3), result.OldestBlock.ToInt())
}

// TestFeeHistoryEarliestIsTheChainsFirstBlock verifies "earliest" on a chain starting above
// block 1 resolves to its first block.
func TestFeeHistoryEarliestIsTheChainsFirstBlock(t *testing.T) {
	store := evmonly.NewMemoryReceiptStore()
	for h := uint64(3); h <= 5; h++ {
		setBlockReceipt(t, store, h, 10, 100)
	}
	backend := testInfoBackend(1000, 1)
	backend.initialHeight = 3

	api := &infoAPI{backend: withStore(backend, store)}
	result, err := api.FeeHistory(t.Context(), 1, ethrpc.EarliestBlockNumber, nil)
	require.NoError(t, err)
	require.Equal(t, big.NewInt(3), result.OldestBlock.ToInt())
}

// TestFeeHistoryRestartsAfterAGenuineInteriorHole verifies an interior ErrNotFound hole restarts
// the accumulation instead of misattributing a later block's data.
func TestFeeHistoryRestartsAfterAGenuineInteriorHole(t *testing.T) {
	store := evmonly.NewMemoryReceiptStore()
	for h := uint64(1); h <= 4; h++ {
		setBlockReceipt(t, store, h, h*10, 100)
	}
	holeStore := stubBlockStatsStore{GigaReceiptStore: store, holeHeights: map[uint64]bool{3: true}}
	api := &infoAPI{backend: withStore(testInfoBackend(1000, 1), holeStore)}

	result, err := api.FeeHistory(t.Context(), 4, ethrpc.BlockNumber(4), nil)
	require.NoError(t, err)
	require.Equal(t, big.NewInt(4), result.OldestBlock.ToInt(),
		"the run must restart after the hole, not report block 4's data as block 3's")
	require.Equal(t, []float64{0.04}, result.GasUsedRatio)
}

// TestFeeHistoryFallsBackToLastGoodRunOnAGenuineTrailingHole verifies a trailing ErrNotFound
// hole through end falls back to the last good prefix instead of erroring.
func TestFeeHistoryFallsBackToLastGoodRunOnAGenuineTrailingHole(t *testing.T) {
	store := evmonly.NewMemoryReceiptStore()
	for h := uint64(1); h <= 4; h++ {
		setBlockReceipt(t, store, h, h*10, 100)
	}
	holeStore := stubBlockStatsStore{GigaReceiptStore: store, holeHeights: map[uint64]bool{3: true, 4: true}}
	api := &infoAPI{backend: withStore(testInfoBackend(1000, 1), holeStore)}

	result, err := api.FeeHistory(t.Context(), 4, ethrpc.BlockNumber(4), nil)
	require.NoError(t, err, "a trailing hole through end must fall back to the prefix, not error")
	require.Equal(t, big.NewInt(1), result.OldestBlock.ToInt())
	require.Equal(t, []float64{0.01, 0.02}, result.GasUsedRatio)
}

func TestFeeHistoryPropagatesBlockReceiptReadErrors(t *testing.T) {
	store := evmonly.NewMemoryReceiptStore()
	setBlockReceipt(t, store, 1, 20, 100)
	readErr := errors.New("block receipts unavailable")
	api := &infoAPI{backend: withStore(testInfoBackend(1000, 1), stubBlockReceiptsStore{
		GigaReceiptStore: store,
		blockReceipts: func(uint64) (utils.Option[[]receipthash.IndexedReceipt], error) {
			return utils.None[[]receipthash.IndexedReceipt](), readErr
		},
	})}

	// 33 is not in receiptmetrics.DefaultRewardPercentiles, so this reads the block's receipts.
	_, err := api.FeeHistory(t.Context(), 1, ethrpc.BlockNumber(1), []float64{33})
	require.ErrorIs(t, err, readErr)
}

func TestFeeHistoryRewardFromStoredPercentiles(t *testing.T) {
	store := evmonly.NewMemoryReceiptStore()
	// A single reward-eligible tx: every default percentile (0,10,25,50,75,90,100) equals its
	// one reward value.
	setBlockReceipt(t, store, 1, 10, 100)
	api := &infoAPI{backend: withStore(testInfoBackend(1000, 1), store)}

	result, err := api.FeeHistory(t.Context(), 1, ethrpc.LatestBlockNumber, []float64{0, 50, 100})
	require.NoError(t, err)
	require.Len(t, result.Reward, 1)
	require.Equal(t, []*big.Int{big.NewInt(100), big.NewInt(100), big.NewInt(100)}, toBigInts(result.Reward[0]))
}

// TestFeeHistoryRecomputesViaBlockRead verifies recomputation uses stored block receipts.
func TestFeeHistoryRecomputesViaBlockRead(t *testing.T) {
	baseStore := evmonly.NewMemoryReceiptStore()
	storeRewardedBlock(t, baseStore, 1,
		rewardedReceipt{gasUsed: 10, effectiveGasPrice: 999})
	stored, err := baseStore.GetBlockReceipts(1)
	require.NoError(t, err)
	store := stubBlockReceiptsStore{
		GigaReceiptStore: baseStore,
		blockReceipts: func(uint64) (utils.Option[[]receipthash.IndexedReceipt], error) {
			return stored, nil
		},
	}
	api := &infoAPI{backend: withStore(testInfoBackend(1000, 1_000_000_000), store)}

	// 33 is not in receiptmetrics.DefaultRewardPercentiles, so this recomputes.
	result, err := api.FeeHistory(t.Context(), 1, ethrpc.LatestBlockNumber, []float64{33})
	require.NoError(t, err)
	require.Len(t, result.Reward, 1)
	require.Equal(t, []*big.Int{big.NewInt(999)}, toBigInts(result.Reward[0]))
}

// TestFeeHistoryRecomputesAnUncachedPercentileFromReceipts guards the feeHistory contract: a
// percentile the cache doesn't cover must be recomputed from receipts, never guessed.
func TestFeeHistoryRecomputesAnUncachedPercentileFromReceipts(t *testing.T) {
	store := evmonly.NewMemoryReceiptStore()
	txs := storeRewardedBlock(t, store, 1,
		rewardedReceipt{gasUsed: 10, effectiveGasPrice: 999})
	backend := testInfoBackend(1000, 1_000_000_000)
	backend.block = func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
		return &abevm.EvmBlock{Txs: txs}, nil
	}
	api := &infoAPI{backend: withStore(backend, store)}

	// 33 is not in receiptmetrics.DefaultRewardPercentiles, so this recomputes from receipts.
	result, err := api.FeeHistory(t.Context(), 1, ethrpc.LatestBlockNumber, []float64{33})
	require.NoError(t, err)
	require.Len(t, result.Reward, 1)
	require.Equal(t, []*big.Int{big.NewInt(999)}, toBigInts(result.Reward[0]))
}

// A recomputed reward is a receipt's price above its block's base fee.
func TestFeeHistoryRecomputesRewardsAboveTheBaseFee(t *testing.T) {
	store := evmonly.NewMemoryReceiptStore()
	receipts, txs := rewardedReceipts(t, 1, rewardedReceipt{gasUsed: 10, effectiveGasPrice: 999})
	require.NoError(t, store.SetReceipts(receiptContext(t.Context()), 1, receipts))
	backend := testInfoBackend(1000, 1)
	backend.baseFeesAt = map[uint64]abevm.BaseFee{1: foundBaseFee(big.NewInt(400)), 2: foundBaseFee(big.NewInt(401))}
	backend.block = func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
		return &abevm.EvmBlock{Txs: txs}, nil
	}
	api := &infoAPI{backend: withStore(backend, store)}

	// 33 is not in receiptmetrics.DefaultRewardPercentiles, so this recomputes from receipts.
	result, err := api.FeeHistory(t.Context(), 1, ethrpc.LatestBlockNumber, []float64{33})
	require.NoError(t, err)
	require.Equal(t, []*big.Int{big.NewInt(599)}, toBigInts(result.Reward[0]))
	require.Equal(t, big.NewInt(400), result.BaseFee[0].ToInt())
}

// A stored percentile rewards its price above the block's base fee.
func TestFeeHistoryRewardsAStoredPercentileAboveTheBaseFee(t *testing.T) {
	store := evmonly.NewMemoryReceiptStore()
	txs := storeRewardedBlock(t, store, 1,
		rewardedReceipt{gasUsed: 10, effectiveGasPrice: 999})
	backend := testInfoBackend(1000, 1)
	backend.baseFeesAt = map[uint64]abevm.BaseFee{1: foundBaseFee(big.NewInt(400)), 2: foundBaseFee(big.NewInt(401))}
	backend.block = func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
		return &abevm.EvmBlock{Txs: txs}, nil
	}
	api := &infoAPI{backend: withStore(backend, store)}

	// 50 is in receiptmetrics.DefaultRewardPercentiles, so the block's stats cache it.
	result, err := api.FeeHistory(t.Context(), 1, ethrpc.LatestBlockNumber, []float64{50})
	require.NoError(t, err)
	require.Equal(t, []*big.Int{big.NewInt(599)}, toBigInts(result.Reward[0]))
	require.Equal(t, big.NewInt(400), result.BaseFee[0].ToInt())
}

// TestFeeHistoryRecomputesWholeRowWhenOnePercentileIsUncached guards the coverage rule: a miss on
// one percentile recomputes the whole row from receipts, not a mix of cached and guessed values.
func TestFeeHistoryRecomputesWholeRowWhenOnePercentileIsUncached(t *testing.T) {
	store := evmonly.NewMemoryReceiptStore()
	txs := storeRewardedBlock(t, store, 1,
		rewardedReceipt{gasUsed: 10, effectiveGasPrice: 100},
		rewardedReceipt{gasUsed: 10, effectiveGasPrice: 300},
	)
	backend := testInfoBackend(1000, 1_000_000_000)
	backend.block = func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error) {
		return &abevm.EvmBlock{Txs: txs}, nil
	}
	api := &infoAPI{backend: withStore(backend, store)}

	// 0 and 100 are cached (min/max); 33 is not, so the whole row recomputes from receipts.
	result, err := api.FeeHistory(t.Context(), 1, ethrpc.LatestBlockNumber, []float64{0, 33, 100})
	require.NoError(t, err)
	require.Len(t, result.Reward, 1)
	require.Equal(t,
		[]*big.Int{big.NewInt(100), big.NewInt(100), big.NewInt(300)},
		toBigInts(result.Reward[0]))
}

// TestFeeHistoryEmptyBlockReturnsZeros verifies an empty block answers zero gasUsedRatio and
// zero reward for every requested percentile.
func TestFeeHistoryEmptyBlockReturnsZeros(t *testing.T) {
	store := evmonly.NewMemoryReceiptStore()
	storeReceipts(t, store, 1)
	api := &infoAPI{backend: withStore(testInfoBackend(1000, 1_000_000_000), store)}

	result, err := api.FeeHistory(t.Context(), 1, ethrpc.LatestBlockNumber, []float64{25, 50, 75})
	require.NoError(t, err)
	require.Equal(t, big.NewInt(1), result.OldestBlock.ToInt())
	require.Equal(t, []float64{0}, result.GasUsedRatio)
	require.Len(t, result.Reward, 1)
	require.Equal(t, []*big.Int{big.NewInt(0), big.NewInt(0), big.NewInt(0)}, toBigInts(result.Reward[0]))
}

func toBigInts(row []*hexutil.Big) []*big.Int {
	out := make([]*big.Int, len(row))
	for i, v := range row {
		out[i] = v.ToInt()
	}
	return out
}
