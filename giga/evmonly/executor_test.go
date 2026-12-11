package evmonly

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"math"
	"math/big"
	"slices"
	"sync"
	"testing"
	"time"

	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/tracing"
	tmutils "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"

	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
	"github.com/stretchr/testify/require"

	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
)

const (
	testChainID          = 713700
	testFundedBalanceWei = 200_000_000_000_000
	testGasPriceWei      = 1_000_000_000
)

type recordingResultSink struct {
	heights  []uint64
	results  []*BlockResult
	releases []func()
}

type failingReceiptStore struct {
	*MemoryReceiptStore
	err error
}

func (s *failingReceiptStore) SetBlock(ctx context.Context, block receiptdb.BlockMetadata, records []receipttypes.ReceiptRecord) error {
	if s.err != nil {
		return s.err
	}
	return s.MemoryReceiptStore.SetBlock(ctx, block, records)
}

func (s *recordingResultSink) StoreBlockResult(_ context.Context, height abevm.EvmHeight, result *BlockResult, release func()) error {
	s.heights = append(s.heights, uint64(height))
	s.results = append(s.results, result)
	s.releases = append(s.releases, release)
	return nil
}

func TestExecutorEmptyBlock(t *testing.T) {
	executor := NewExecutor(Config{}, withTestState(NewMemoryState()))

	result, err := executor.ExecuteBlock(t.Context(), BlockRequest{
		Context: blockContext(big.NewInt(testChainID)),
	})

	require.NoError(t, err)
	require.NotNil(t, result)
}

func TestExecutorTransferTx(t *testing.T) {
	chainID := big.NewInt(testChainID)
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	recipient := common.HexToAddress("0x00000000000000000000000000000000000000a1")

	state := NewMemoryState()
	state.SetBalance(sender, big.NewInt(testFundedBalanceWei))

	rawTx := signLegacyTx(t, key, chainID, 0, &recipient, big.NewInt(7), nil)
	executor := NewExecutor(Config{}, withTestState(state))

	result, err := executor.ExecuteBlock(t.Context(), BlockRequest{
		Context: blockContext(chainID),
		Txs:     []abevm.RawTx{rawTx},
	})

	require.NoError(t, err)
	require.Len(t, result.Txs, 1)
	require.Len(t, result.Receipts, 1)
	require.Equal(t, ethtypes.ReceiptStatusSuccessful, result.Txs[0].Status)
	require.Equal(t, uint64(21_000), result.GasUsed)
	require.NotEmpty(t, result.ChangeSet.Accounts)

	state.ApplyChangeSet(result.ChangeSet)
	require.Equal(t, big.NewInt(7), state.GetBalance(recipient))
	require.Equal(t, uint64(1), state.GetNonce(sender))
}

func TestExecutorInvokesResultSink(t *testing.T) {
	chainID := big.NewInt(testChainID)
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	recipient := common.HexToAddress("0x00000000000000000000000000000000000000a7")

	state := NewMemoryState()
	state.SetBalance(sender, big.NewInt(testFundedBalanceWei))
	sink := &recordingResultSink{}

	rawTx := signLegacyTx(t, key, chainID, 0, &recipient, big.NewInt(7), nil)
	executor := NewExecutor(Config{}, withTestState(state), WithResultSink(sink))
	ctx := blockContext(chainID)
	ctx.Number = 77

	result, err := executor.ExecuteBlock(t.Context(), BlockRequest{
		Context: ctx,
		Txs:     []abevm.RawTx{rawTx},
	})

	require.NoError(t, err)
	require.Len(t, sink.results, 1)
	require.Len(t, sink.releases, 1)
	require.Equal(t, []uint64{uint64(ctx.Number)}, sink.heights)
	require.Same(t, result, sink.results[0])
	sink.releases[0]()
}

func TestExecutorStoresReceipts(t *testing.T) {
	chainID := big.NewInt(testChainID)
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	recipient := common.HexToAddress("0x00000000000000000000000000000000000000a9")

	state := NewMemoryState()
	state.SetBalance(sender, big.NewInt(testFundedBalanceWei))
	receiptStore := NewMemoryReceiptStore()
	rawTx := signLegacyTx(t, key, chainID, 0, &recipient, big.NewInt(7), nil)
	stateStore := NewMemoryStore(state)
	executor := NewExecutor(Config{}, withTestStores(stateStore, receiptStore))
	ctx := blockContext(chainID)
	ctx.Number = 77
	ctx.RoadHeight = 42
	ctx.BaseFee = big.NewInt(3)

	result, err := executor.ExecuteBlock(t.Context(), BlockRequest{
		Context: ctx,
		Txs:     []abevm.RawTx{rawTx},
	})

	require.NoError(t, err)
	require.Len(t, result.Receipts, 1)
	stored, err := receiptStore.GetReceipt(t.Context(), result.Receipts[0].TxHash)
	require.NoError(t, err)
	require.Equal(t, result.Receipts[0].TxHash.Hex(), stored.TxHashHex)
	require.Equal(t, uint64(ctx.Number), stored.BlockNumber)
	require.Equal(t, sender.Hex(), stored.From)
	require.Equal(t, recipient.Hex(), stored.To)
	require.Equal(t, uint64(ethtypes.ReceiptStatusSuccessful), uint64(stored.Status))
	metadata, err := receiptStore.GetBlockMetadata(t.Context(), ctx.Number)
	require.NoError(t, err)
	block, ok := metadata.Get()
	require.True(t, ok)
	require.Equal(t, ctx.RoadHeight, block.RoadHeight)
	require.Equal(t, ctx.Number, block.Height)
	require.Equal(t, ctx.UnixNano, block.Timestamp)
	require.Equal(t, ctx.GasLimit, block.GasLimit)
	require.Equal(t, result.GasUsed, block.GasUsed)
	require.Equal(t, result.Receipts[0].Bloom, block.LogsBloom)
	require.Equal(t, *uint256.MustFromBig(ctx.BaseFee), block.BaseFee)
	// The block's stats record the base fee it ran at.
	stats, err := receiptStore.GetBlockStats(t.Context(), ctx.Number)
	require.NoError(t, err)
	require.Equal(t, ctx.BaseFee.String(), stats.BaseFee.String())
}

func TestExecutorReturnsReceiptStoreError(t *testing.T) {
	storeErr := errors.New("receipt write failed")
	receiptStore := &failingReceiptStore{MemoryReceiptStore: NewMemoryReceiptStore(), err: storeErr}
	stateStore := NewMemoryStore(NewMemoryState())
	sink := &recordingResultSink{}
	executor := NewExecutor(
		Config{BlockResultPoolSize: 1},
		withTestStores(stateStore, receiptStore),
		WithResultSink(sink),
	)
	request := BlockRequest{Context: blockContext(big.NewInt(testChainID))}

	result, err := executor.ExecuteBlock(t.Context(), request)

	require.ErrorIs(t, err, storeErr)
	require.Nil(t, result)
	require.Empty(t, sink.results)
	require.Equal(t, BlockResultPoolStats{Capacity: 1, Available: 1}, executor.ResultPoolStats())
	view := stateStore.OpenView()
	require.Zero(t, view.GetBlockHeight())
	view.Close()

	receiptStore.err = nil
	result, err = executor.ExecuteBlock(t.Context(), request)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Len(t, sink.results, 1)
	result.Release()
	sink.releases[0]()
}

func TestExecutorPooledResultRelease(t *testing.T) {
	chainID := big.NewInt(testChainID)
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	recipient := common.HexToAddress("0x00000000000000000000000000000000000000a8")

	state := NewMemoryState()
	state.SetBalance(sender, big.NewInt(testFundedBalanceWei))
	sink := &recordingResultSink{}
	executor := NewExecutor(Config{BlockResultPoolSize: 1}, withTestState(state), WithResultSink(sink))
	rawTx := signLegacyTx(t, key, chainID, 0, &recipient, big.NewInt(7), nil)
	req := BlockRequest{Context: blockContext(chainID), Txs: []abevm.RawTx{rawTx}}

	first, err := executor.ExecuteBlock(t.Context(), req)
	require.NoError(t, err)
	require.Same(t, first, sink.results[0])
	require.NotNil(t, sink.releases[0])
	sink.releases[0]()
	first.Release()

	req.Context.Number = 2
	second, err := executor.ExecuteBlock(t.Context(), req)
	require.NoError(t, err)
	require.Same(t, first, second)
	sink.releases[1]()
	second.Release()
}

// A block's change set is handed to its commit, which can outlive the block result, so reusing the pooled
// result for the next block must leave the set it held as it was.
func TestExecutorPooledResultLeavesAReleasedChangeSetIntact(t *testing.T) {
	chainID := big.NewInt(testChainID)
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)

	state := NewMemoryState()
	state.SetBalance(sender, big.NewInt(testFundedBalanceWei))
	executor := NewExecutor(Config{BlockResultPoolSize: 1}, withTestState(state))
	transfer := func(recipient byte, value int64) BlockRequest {
		to := common.BytesToAddress([]byte{recipient})
		rawTx := signLegacyTx(t, key, chainID, 0, &to, big.NewInt(value), nil)
		return BlockRequest{Context: blockContext(chainID), Txs: []abevm.RawTx{rawTx}}
	}

	first, err := executor.ExecuteBlock(t.Context(), transfer(0xa8, 7))
	require.NoError(t, err)
	held := first.ChangeSet
	require.NotEmpty(t, held.Accounts)
	want := StateChangeSet{Accounts: slices.Clone(held.Accounts), Storage: slices.Clone(held.Storage)}
	first.Release()

	next := transfer(0xa9, 11)
	next.Context.Number = 2
	second, err := executor.ExecuteBlock(t.Context(), next)
	require.NoError(t, err)
	require.Same(t, first, second, "the second block must reuse the pooled result")
	require.Equal(t, want, held)
	second.Release()
}

func TestExecutorPooledResultReleaseIsConcurrentIdempotent(t *testing.T) {
	chainID := big.NewInt(testChainID)
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	recipient := testAddress(0xd1)

	state := NewMemoryState()
	state.SetBalance(sender, big.NewInt(testFundedBalanceWei))
	executor := NewExecutor(Config{BlockResultPoolSize: 1}, withTestState(state))
	rawTx := signLegacyTx(t, key, chainID, 0, &recipient, big.NewInt(7), nil)
	req := BlockRequest{Context: blockContext(chainID), Txs: []abevm.RawTx{rawTx}}

	result, err := executor.ExecuteBlock(t.Context(), req)
	require.NoError(t, err)

	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			result.Release()
		}()
	}
	wg.Wait()

	req.Context.Number = 2
	next, err := executor.ExecuteBlock(t.Context(), req)
	require.NoError(t, err)
	require.Same(t, result, next)
	next.Release()
}

func TestExecutorPooledResultExhaustionAllocatesWithoutBlocking(t *testing.T) {
	chainID := big.NewInt(testChainID)
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	recipient := testAddress(0xd3)

	state := NewMemoryState()
	state.SetBalance(sender, big.NewInt(testFundedBalanceWei))
	executor := NewExecutor(Config{BlockResultPoolSize: 1}, withTestState(state))
	rawTx := signLegacyTx(t, key, chainID, 0, &recipient, big.NewInt(7), nil)
	req := BlockRequest{Context: blockContext(chainID), Txs: []abevm.RawTx{rawTx}}

	pooled, err := executor.ExecuteBlock(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, BlockResultPoolStats{Capacity: 1}, executor.ResultPoolStats())

	req.Context.Number = 2
	overflow, err := executor.ExecuteBlock(t.Context(), req)
	require.NoError(t, err)
	require.NotSame(t, pooled, overflow)
	require.Equal(t, BlockResultPoolStats{
		Capacity:            1,
		OverflowAllocations: 1,
	}, executor.ResultPoolStats())

	overflow.Release()
	pooled.Release()
	require.Equal(t, BlockResultPoolStats{
		Capacity:            1,
		Available:           1,
		OverflowAllocations: 1,
	}, executor.ResultPoolStats())
}

func TestExecutorCloseDisablesOCC(t *testing.T) {
	chainID := big.NewInt(testChainID)
	rawTxs := make([]abevm.RawTx, 0, 2)
	state := NewMemoryState()
	for i := range 2 {
		key, err := crypto.GenerateKey()
		require.NoError(t, err)
		sender := crypto.PubkeyToAddress(key.PublicKey)
		recipient := testAddress(byte(0xd2 + i))
		state.SetBalance(sender, big.NewInt(1_000_000_000))
		rawTxs = append(rawTxs, signLegacyTxWithGasPrice(t, key, chainID, 0, &recipient, big.NewInt(1), nil, 100_000, big.NewInt(0)))
	}
	executor := NewExecutor(Config{MinGasPrice: big.NewInt(0), OCCWorkers: 2}, withTestState(state))
	executor.Close()

	result, err := executor.ExecuteBlock(t.Context(), BlockRequest{
		Context: blockContext(chainID),
		Txs:     rawTxs,
	})

	require.NoError(t, err)
	require.False(t, result.OCCStats.Attempted)
}

func TestExecutorOCCFallsBackWhenSharedWorkerPoolClosesAfterOCCSelection(t *testing.T) {
	chainID := big.NewInt(testChainID)
	rawTxs := make([]abevm.RawTx, 0, 2)
	recipients := make([]common.Address, 0, 2)
	seqState := NewMemoryState()
	occState := NewMemoryState()
	for i := range 2 {
		key, err := crypto.GenerateKey()
		require.NoError(t, err)
		sender := crypto.PubkeyToAddress(key.PublicKey)
		recipient := testAddress(byte(0xd4 + i))
		recipients = append(recipients, recipient)
		seqState.SetBalance(sender, big.NewInt(1_000_000_000))
		occState.SetBalance(sender, big.NewInt(1_000_000_000))
		rawTxs = append(rawTxs, signLegacyTxWithGasPrice(t, key, chainID, 0, &recipient, big.NewInt(3), nil, 100_000, big.NewInt(0)))
	}

	req := BlockRequest{Context: blockContext(chainID), Txs: rawTxs}
	seqResult, err := NewExecutor(Config{MinGasPrice: big.NewInt(0)}, withTestState(seqState)).ExecuteBlock(t.Context(), req)
	require.NoError(t, err)

	executor := NewExecutor(Config{MinGasPrice: big.NewInt(0), OCCWorkers: 2}, withTestState(occState))
	require.NotNil(t, executor.occPool)
	executor.occPool.Close()
	occResult, err := executor.ExecuteBlock(t.Context(), req)
	require.NoError(t, err)
	require.True(t, occResult.OCCStats.Attempted)
	require.True(t, occResult.OCCStats.Fallback)
	require.Equal(t, occFallbackReasonWorkerPoolClosed, occResult.OCCStats.FallbackReason)
	require.Equal(t, seqResult.GasUsed, occResult.GasUsed)

	seqState.ApplyChangeSet(seqResult.ChangeSet)
	occState.ApplyChangeSet(occResult.ChangeSet)
	for _, recipient := range recipients {
		require.Equal(t, seqState.GetBalance(recipient), occState.GetBalance(recipient))
	}
}

type overflowingBalanceState struct {
	*MemoryState
}

func (s *overflowingBalanceState) GetBalance(common.Address) *big.Int {
	return new(big.Int).Lsh(big.NewInt(1), 256)
}

func TestOCCWorkerPoolCloseWaitsForInFlightRun(t *testing.T) {
	pool := newOCCWorkerPool(2)
	started := make(chan struct{})
	var startedOnce sync.Once
	release := make(chan struct{})
	runDone := make(chan error, 1)

	go func() {
		runDone <- pool.Run(t.Context(), 2, func(context.Context, int, int) error {
			startedOnce.Do(func() {
				close(started)
			})
			<-release
			return nil
		})
	}()

	<-started
	closeDone := make(chan struct{})
	go func() {
		pool.Close()
		close(closeDone)
	}()

	select {
	case <-closeDone:
		t.Fatal("Close returned before the in-flight Run completed")
	default:
	}

	close(release)
	require.NoError(t, <-runDone)
	select {
	case <-closeDone:
	case <-time.After(time.Second):
		t.Fatal("Close did not return after Run completed")
	}
	require.ErrorIs(t, pool.Run(t.Context(), 1, func(context.Context, int, int) error {
		return nil
	}), errOCCWorkerPoolClosed)
}

func TestOCCWorkerPoolAllowsConcurrentRunsAndClampsFanOut(t *testing.T) {
	t.Run("concurrent runs", func(t *testing.T) {
		pool := newOCCWorkerPool(1)
		firstStarted := make(chan struct{})
		secondStarted := make(chan struct{})
		release := make(chan struct{})
		firstDone := make(chan error, 1)
		secondDone := make(chan error, 1)

		go func() {
			firstDone <- pool.Run(t.Context(), 1, func(context.Context, int, int) error {
				close(firstStarted)
				<-release
				return nil
			})
		}()
		<-firstStarted

		go func() {
			secondDone <- pool.Run(t.Context(), 1, func(context.Context, int, int) error {
				close(secondStarted)
				<-release
				return nil
			})
		}()

		select {
		case <-secondStarted:
		case <-time.After(time.Second):
			t.Fatal("second Run was serialized behind the first Run")
		}

		close(release)
		require.NoError(t, <-firstDone)
		require.NoError(t, <-secondDone)
	})

	t.Run("fanout", func(t *testing.T) {
		pool := newOCCWorkerPool(64)
		workerIDs := make(chan int, 64)
		err := pool.Run(t.Context(), 2, func(_ context.Context, workerID int, workers int) error {
			if workers != 2 {
				return errors.New("worker fanout was not clamped")
			}
			workerIDs <- workerID
			return nil
		})

		require.NoError(t, err)
		require.Len(t, workerIDs, 2)
	})
}

func TestOCCChunkSizeSplitsSmallBlocks(t *testing.T) {
	require.Equal(t, 1, occChunkSize(2, 64))
	require.Equal(t, 1, occChunkSize(16, 4))
	require.Equal(t, 256, occChunkSize(10_000, 1))
}

func TestPrepareBlockParallelParsePreservesOrderAndReturnsIndexedError(t *testing.T) {
	chainID := big.NewInt(testChainID)
	validRaw := make([]abevm.RawTx, 4)
	expectedSenders := make([]common.Address, 4)
	for i := range validRaw {
		key, err := crypto.GenerateKey()
		require.NoError(t, err)
		expectedSenders[i] = crypto.PubkeyToAddress(key.PublicKey)
		recipient := testAddress(byte(0xe0 + i))
		validRaw[i] = signLegacyTx(t, key, chainID, uint64(i), &recipient, big.NewInt(1), nil)
	}

	executor := NewExecutor(Config{ParseWorkers: 4})
	prepared, err := executor.PrepareBlock(BlockRequest{
		Context: blockContext(chainID),
		Txs:     validRaw,
	})
	require.NoError(t, err)
	for i := range expectedSenders {
		require.Equal(t, expectedSenders[i], prepared.Txs[i].Sender())
	}

	malformed := append([]abevm.RawTx(nil), validRaw...)
	malformed[1] = []byte{0x01}
	_, err = executor.PrepareBlock(BlockRequest{
		Context: blockContext(chainID),
		Txs:     malformed,
	})
	require.ErrorContains(t, err, "parse tx 1")
}

func TestExecutorDynamicFeeTx(t *testing.T) {
	chainID := big.NewInt(testChainID)
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	recipient := common.HexToAddress("0x00000000000000000000000000000000000000a2")

	state := NewMemoryState()
	state.SetBalance(sender, big.NewInt(testFundedBalanceWei))

	rawTx := signDynamicFeeTx(t, key, chainID, 0, &recipient, big.NewInt(11), nil)
	executor := NewExecutor(Config{}, withTestState(state))

	result, err := executor.ExecuteBlock(t.Context(), BlockRequest{
		Context: blockContext(chainID),
		Txs:     []abevm.RawTx{rawTx},
	})

	require.NoError(t, err)
	require.Len(t, result.Txs, 1)
	require.Equal(t, uint8(ethtypes.DynamicFeeTxType), result.Receipts[0].Type)

	state.ApplyChangeSet(result.ChangeSet)
	require.Equal(t, big.NewInt(11), state.GetBalance(recipient))
}

func TestExecutorRejectsBlobTxUntilBlockAccountingIsWired(t *testing.T) {
	chainID := big.NewInt(testChainID)
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	recipient := testAddress(0xb5)
	blobBaseFee := big.NewInt(3)
	blobHash := common.Hash{0x01}

	state := NewMemoryState()
	state.SetBalance(sender, big.NewInt(1_000_000_000_000_000))
	rawTx := signBlobTxWithFees(
		t,
		key,
		chainID,
		0,
		recipient,
		big.NewInt(1),
		nil,
		big.NewInt(1),
		big.NewInt(3),
		big.NewInt(3),
		100_000,
		[]common.Hash{blobHash},
	)
	ctx := blockContext(chainID)
	ctx.BaseFee = big.NewInt(2)
	ctx.BlobBaseFee = blobBaseFee

	executor := NewExecutor(Config{MinGasPrice: big.NewInt(0)}, withTestState(state))
	result, err := executor.ExecuteBlock(t.Context(), BlockRequest{
		Context: ctx,
		Txs:     []abevm.RawTx{rawTx},
	})

	require.ErrorIs(t, err, ethtypes.ErrTxTypeNotSupported)
	require.Nil(t, result)
	require.Equal(t, big.NewInt(0), state.GetBalance(recipient))

	tx := decodeTx(t, rawTx)
	sender, err = ethtypes.Sender(ethtypes.LatestSignerForChainID(chainID), tx)
	require.NoError(t, err)
	result, err = executor.ExecutePreparedBlock(t.Context(), PreparedBlock{
		Context: ctx,
		Txs:     []abevm.EvmTx{abevm.TestEvmTx(tx, sender)},
	})

	require.ErrorIs(t, err, errUnsupportedBlobTx)
	require.Nil(t, result)
	require.Equal(t, big.NewInt(0), state.GetBalance(recipient))
}

func TestExecutorRequiresBaseFeeAfterLondon(t *testing.T) {
	chainID := big.NewInt(testChainID)
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	recipient := testAddress(0xb4)

	state := NewMemoryState()
	state.SetBalance(sender, big.NewInt(testFundedBalanceWei))
	rawTx := signLegacyTx(t, key, chainID, 0, &recipient, big.NewInt(1), nil)
	ctx := blockContext(chainID)
	ctx.BaseFee = nil

	result, err := NewExecutor(Config{}, withTestState(state)).ExecuteBlock(t.Context(), BlockRequest{
		Context: ctx,
		Txs:     []abevm.RawTx{rawTx},
	})

	require.ErrorIs(t, err, abevm.ErrMissingBaseFee)
	require.Nil(t, result)
	require.Equal(t, big.NewInt(0), state.GetBalance(recipient))
}

func TestExecutorRequiresNonZeroBlockGasLimit(t *testing.T) {
	ctx := blockContext(big.NewInt(testChainID))
	ctx.GasLimit = 0
	executor := NewExecutor(Config{})

	_, err := executor.PrepareBlock(BlockRequest{Context: ctx})
	require.ErrorIs(t, err, errInvalidBlockGasLimit)

	result, err := executor.ExecutePreparedBlock(t.Context(), PreparedBlock{Context: ctx})
	require.ErrorIs(t, err, errInvalidBlockGasLimit)
	require.Nil(t, result)
}

func TestExecutorRequiresBlobBaseFeeAfterCancun(t *testing.T) {
	chainID := big.NewInt(testChainID)
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	recipient := testAddress(0xb6)

	state := NewMemoryState()
	state.SetBalance(sender, big.NewInt(testFundedBalanceWei))
	rawTx := signLegacyTx(t, key, chainID, 0, &recipient, big.NewInt(1), nil)
	ctx := blockContext(chainID)
	ctx.BlobBaseFee = nil

	result, err := NewExecutor(Config{}, withTestState(state)).ExecuteBlock(t.Context(), BlockRequest{
		Context: ctx,
		Txs:     []abevm.RawTx{rawTx},
	})

	require.ErrorIs(t, err, errMissingBlobBaseFee)
	require.Nil(t, result)
	require.Equal(t, big.NewInt(0), state.GetBalance(recipient))
}

func TestExecutorRejectsPreCancunBlocks(t *testing.T) {
	chainID := big.NewInt(testChainID)
	preCancun := *params.AllDevChainProtocolChanges
	preCancun.CancunTime = nil
	preCancun.PragueTime = nil
	executor := NewExecutor(Config{ChainConfig: &preCancun})

	_, err := executor.PrepareBlock(BlockRequest{Context: blockContext(chainID)})
	require.ErrorIs(t, err, errPreCancunBlock)

	result, err := executor.ExecutePreparedBlock(t.Context(), PreparedBlock{Context: blockContext(chainID)})
	require.ErrorIs(t, err, errPreCancunBlock)
	require.Nil(t, result)
}

func TestExecutorOCCNonConflictingTransfersMatchSequential(t *testing.T) {
	chainID := big.NewInt(testChainID)
	txCount := 12
	rawTxs := make([]abevm.RawTx, 0, txCount)
	senders := make([]common.Address, 0, txCount)
	recipients := make([]common.Address, 0, txCount)
	seqState := NewMemoryState()
	occState := NewMemoryState()

	for i := 0; i < txCount; i++ {
		key, err := crypto.GenerateKey()
		require.NoError(t, err)
		sender := crypto.PubkeyToAddress(key.PublicKey)
		recipient := common.BigToAddress(big.NewInt(int64(10_000 + i)))
		senders = append(senders, sender)
		recipients = append(recipients, recipient)
		seqState.SetBalance(sender, big.NewInt(1_000_000))
		occState.SetBalance(sender, big.NewInt(1_000_000))
		rawTxs = append(rawTxs, signLegacyTxWithGasPrice(t, key, chainID, 0, &recipient, big.NewInt(7), nil, 100_000, big.NewInt(0)))
	}

	cfg := Config{MinGasPrice: big.NewInt(0)}
	seqExecutor := NewExecutor(cfg, withTestState(seqState))
	occExecutor := NewExecutor(Config{MinGasPrice: big.NewInt(0), OCCWorkers: 4}, withTestState(occState))
	req := BlockRequest{Context: blockContext(chainID), Txs: rawTxs}

	seqResult, err := seqExecutor.ExecuteBlock(t.Context(), req)
	require.NoError(t, err)
	occResult, err := occExecutor.ExecuteBlock(t.Context(), req)
	require.NoError(t, err)

	require.Equal(t, seqResult.GasUsed, occResult.GasUsed)
	require.Len(t, occResult.Txs, txCount)
	require.Len(t, occResult.Receipts, txCount)
	require.True(t, occResult.OCCStats.Attempted)
	require.False(t, occResult.OCCStats.Fallback)
	require.Zero(t, occResult.OCCStats.ConflictCount)
	for i := range txCount {
		require.Equal(t, seqResult.Txs[i].Hash, occResult.Txs[i].Hash)
		require.Equal(t, seqResult.Txs[i].Status, occResult.Txs[i].Status)
		require.Equal(t, seqResult.Receipts[i].CumulativeGasUsed, occResult.Receipts[i].CumulativeGasUsed)
	}

	seqState.ApplyChangeSet(seqResult.ChangeSet)
	occState.ApplyChangeSet(occResult.ChangeSet)
	for i := range txCount {
		require.Equal(t, seqState.GetBalance(senders[i]), occState.GetBalance(senders[i]))
		require.Equal(t, seqState.GetNonce(senders[i]), occState.GetNonce(senders[i]))
		require.Equal(t, seqState.GetBalance(recipients[i]), occState.GetBalance(recipients[i]))
	}
}

func TestExecutorOCCConflictingTransfersMatchSequential(t *testing.T) {
	chainID := big.NewInt(testChainID)
	txCount := 8
	recipient := testAddress(0xdd)
	rawTxs := make([]abevm.RawTx, 0, txCount)
	seqState := NewMemoryState()
	occState := NewMemoryState()

	for i := 0; i < txCount; i++ {
		key, err := crypto.GenerateKey()
		require.NoError(t, err)
		sender := crypto.PubkeyToAddress(key.PublicKey)
		seqState.SetBalance(sender, big.NewInt(1_000_000))
		occState.SetBalance(sender, big.NewInt(1_000_000))
		rawTxs = append(rawTxs, signLegacyTxWithGasPrice(t, key, chainID, 0, &recipient, big.NewInt(3), nil, 100_000, big.NewInt(0)))
	}

	req := BlockRequest{Context: blockContext(chainID), Txs: rawTxs}
	seqResult, err := NewExecutor(Config{MinGasPrice: big.NewInt(0)}, withTestState(seqState)).ExecuteBlock(t.Context(), req)
	require.NoError(t, err)
	occResult, err := NewExecutor(Config{MinGasPrice: big.NewInt(0), OCCWorkers: 4}, withTestState(occState)).ExecuteBlock(t.Context(), req)
	require.NoError(t, err)

	seqState.ApplyChangeSet(seqResult.ChangeSet)
	occState.ApplyChangeSet(occResult.ChangeSet)
	require.Equal(t, seqResult.GasUsed, occResult.GasUsed)
	require.True(t, occResult.OCCStats.Attempted)
	require.False(t, occResult.OCCStats.Fallback)
	require.Empty(t, occResult.OCCStats.FallbackReason)
	require.Greater(t, occResult.OCCStats.RerunCount, uint64(0))
	require.Greater(t, occResult.OCCStats.ConflictCount, uint64(0))
	require.NotEmpty(t, occResult.OCCStats.ConflictSamples)
	foundRecipientBalanceConflict := false
	for _, conflict := range occResult.OCCStats.ConflictSamples {
		if conflict.Kind == "balance" && conflict.Address == recipient {
			foundRecipientBalanceConflict = true
			require.Greater(t, conflict.Count, uint64(0))
		}
	}
	require.True(t, foundRecipientBalanceConflict)
	require.Equal(t, seqState.GetBalance(recipient), occState.GetBalance(recipient))
	require.Equal(t, big.NewInt(int64(txCount*3)), occState.GetBalance(recipient))
}

// A block large enough for the parallel validation pass and the sharded merge, mixing independent
// transfers, nonce chains from one sender, and a hot recipient, must produce the sequential result
// exactly: transaction results, receipts, cumulative gas and the canonical changeset.
func TestExecutorOCCLargeMixedBlockMatchesSequential(t *testing.T) {
	chainID := big.NewInt(testChainID)
	hot := testAddress(0xaa)
	seqState := NewMemoryState()
	occState := NewMemoryState()
	var rawTxs []abevm.RawTx
	sign := func(key *ecdsa.PrivateKey, nonce uint64, to common.Address, value int64) {
		rawTxs = append(rawTxs, signLegacyTxWithGasPrice(t, key, chainID, nonce, &to, big.NewInt(value), nil, 100_000, big.NewInt(1)))
	}
	fund := func(key *ecdsa.PrivateKey) {
		sender := crypto.PubkeyToAddress(key.PublicKey)
		seqState.SetBalance(sender, big.NewInt(1_000_000_000))
		occState.SetBalance(sender, big.NewInt(1_000_000_000))
	}
	for i := range 300 {
		key, err := crypto.GenerateKey()
		require.NoError(t, err)
		fund(key)
		switch {
		case i%7 == 0:
			sign(key, 0, hot, 3)
		case i%29 == 0:
			for nonce := range 3 {
				sign(key, uint64(nonce), common.BigToAddress(big.NewInt(int64(50_000+i))), 5) //nolint:gosec // nonce is non-negative.
			}
		default:
			sign(key, 0, common.BigToAddress(big.NewInt(int64(50_000+i))), 7)
		}
	}
	// A late transaction reads the hot balance that the earlier ones credit, so it is rerun after the
	// parallel pass has accepted the run before it.
	hotKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	hotSender := crypto.PubkeyToAddress(hotKey.PublicKey)
	seqState.SetBalance(hotSender, big.NewInt(1_000_000_000))
	occState.SetBalance(hotSender, big.NewInt(1_000_000_000))
	seqState.SetBalance(hot, big.NewInt(1))
	occState.SetBalance(hot, big.NewInt(1))
	sign(hotKey, 0, hot, 1)

	req := BlockRequest{Context: blockContext(chainID), Txs: rawTxs}
	seqResult, err := NewExecutor(Config{MinGasPrice: big.NewInt(0)}, withTestState(seqState)).ExecuteBlock(t.Context(), req)
	require.NoError(t, err)
	occResult, err := NewExecutor(Config{MinGasPrice: big.NewInt(0), OCCWorkers: 4}, withTestState(occState)).ExecuteBlock(t.Context(), req)
	require.NoError(t, err)

	require.True(t, occResult.OCCStats.Attempted)
	require.False(t, occResult.OCCStats.Fallback, occResult.OCCStats.FallbackReason)
	require.Greater(t, occResult.OCCStats.RerunCount, uint64(0))
	require.Equal(t, seqResult.GasUsed, occResult.GasUsed)
	require.Equal(t, seqResult.Txs, occResult.Txs)
	require.Equal(t, seqResult.Receipts, occResult.Receipts)
	require.Equal(t, canonicalChangeSet(seqResult.ChangeSet), canonicalChangeSet(occResult.ChangeSet))
}

func TestExecutorOCCFeePayingTransfersDoNotConflictOnCoinbase(t *testing.T) {
	chainID := big.NewInt(testChainID)
	txCount := 4
	rawTxs := make([]abevm.RawTx, 0, txCount)
	senders := make([]common.Address, 0, txCount)
	recipients := make([]common.Address, 0, txCount)
	seqState := NewMemoryState()
	occState := NewMemoryState()

	for i := 0; i < txCount; i++ {
		key, err := crypto.GenerateKey()
		require.NoError(t, err)
		sender := crypto.PubkeyToAddress(key.PublicKey)
		recipient := common.BigToAddress(big.NewInt(int64(30_000 + i)))
		senders = append(senders, sender)
		recipients = append(recipients, recipient)
		seqState.SetBalance(sender, big.NewInt(1_000_000_000))
		occState.SetBalance(sender, big.NewInt(1_000_000_000))
		rawTxs = append(rawTxs, signLegacyTxWithGasPrice(t, key, chainID, 0, &recipient, big.NewInt(7), nil, 100_000, big.NewInt(1)))
	}

	cfg := Config{MinGasPrice: big.NewInt(0)}
	req := BlockRequest{Context: blockContext(chainID), Txs: rawTxs}
	seqResult, err := NewExecutor(cfg, withTestState(seqState)).ExecuteBlock(t.Context(), req)
	require.NoError(t, err)
	occResult, err := NewExecutor(Config{MinGasPrice: big.NewInt(0), OCCWorkers: 4}, withTestState(occState)).ExecuteBlock(t.Context(), req)
	require.NoError(t, err)

	require.True(t, occResult.OCCStats.Attempted)
	require.False(t, occResult.OCCStats.Fallback)
	require.Equal(t, seqResult.GasUsed, occResult.GasUsed)

	seqState.ApplyChangeSet(seqResult.ChangeSet)
	occState.ApplyChangeSet(occResult.ChangeSet)
	require.Equal(t, seqState.GetBalance(req.Context.Coinbase), occState.GetBalance(req.Context.Coinbase))
	for i := range txCount {
		require.Equal(t, seqState.GetBalance(senders[i]), occState.GetBalance(senders[i]))
		require.Equal(t, seqState.GetBalance(recipients[i]), occState.GetBalance(recipients[i]))
	}
}

func TestExecutorOCCRerunsWhenLaterTxReadsFeeCreditedCoinbase(t *testing.T) {
	chainID := big.NewInt(testChainID)
	feePayerKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	readerKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	feePayer := crypto.PubkeyToAddress(feePayerKey.PublicKey)
	reader := crypto.PubkeyToAddress(readerKey.PublicKey)
	recipient := testAddress(0xbe)
	contract := testAddress(0xcf)
	storageKey := testHash(0x0b)

	seqState := NewMemoryState()
	occState := NewMemoryState()
	for _, state := range []*MemoryState{seqState, occState} {
		state.SetBalance(feePayer, big.NewInt(1_000_000_000))
		state.SetBalance(reader, big.NewInt(1_000_000_000))
		state.SetCode(contract, balanceStoreCode(blockContext(chainID).Coinbase, storageKey))
	}

	feeTx := signLegacyTxWithGasPrice(t, feePayerKey, chainID, 0, &recipient, big.NewInt(1), nil, 100_000, big.NewInt(1))
	readCoinbaseTx := signLegacyTxWithGasPrice(t, readerKey, chainID, 0, &contract, big.NewInt(0), nil, 100_000, big.NewInt(0))
	req := BlockRequest{Context: blockContext(chainID), Txs: []abevm.RawTx{feeTx, readCoinbaseTx}}
	seqResult, err := NewExecutor(Config{MinGasPrice: big.NewInt(0)}, withTestState(seqState)).ExecuteBlock(t.Context(), req)
	require.NoError(t, err)
	occResult, err := NewExecutor(Config{MinGasPrice: big.NewInt(0), OCCWorkers: 2}, withTestState(occState)).ExecuteBlock(t.Context(), req)
	require.NoError(t, err)

	require.True(t, occResult.OCCStats.Attempted)
	require.False(t, occResult.OCCStats.Fallback)
	require.Empty(t, occResult.OCCStats.FallbackReason)
	require.Equal(t, uint64(1), occResult.OCCStats.RerunCount)
	foundCoinbaseBalanceRead := false
	for _, conflict := range occResult.OCCStats.ConflictSamples {
		if conflict.Access == "read" && conflict.Kind == "balance" && conflict.Address == req.Context.Coinbase {
			foundCoinbaseBalanceRead = true
		}
	}
	require.True(t, foundCoinbaseBalanceRead)

	seqState.ApplyChangeSet(seqResult.ChangeSet)
	occState.ApplyChangeSet(occResult.ChangeSet)
	require.Equal(t, seqState.GetState(contract, storageKey), occState.GetState(contract, storageKey))
	require.Equal(t, common.BigToHash(big.NewInt(21_000)), occState.GetState(contract, storageKey))
}

func TestExecutorOCCRerunsWhenLaterTxWritesFeeCreditedCoinbase(t *testing.T) {
	chainID := big.NewInt(testChainID)
	feePayerKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	transferKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	feePayer := crypto.PubkeyToAddress(feePayerKey.PublicKey)
	transferSender := crypto.PubkeyToAddress(transferKey.PublicKey)
	coinbase := testAddress(0xd6)
	feeRecipient := testAddress(0xd7)

	seqState := NewMemoryState()
	occState := NewMemoryState()
	for _, state := range []*MemoryState{seqState, occState} {
		state.SetBalance(feePayer, big.NewInt(1_000_000_000))
		state.SetBalance(transferSender, big.NewInt(1_000_000_000))
	}

	feeTx := signLegacyTxWithGasPrice(t, feePayerKey, chainID, 0, &feeRecipient, big.NewInt(0), nil, 100_000, big.NewInt(1))
	transferToCoinbaseTx := signLegacyTxWithGasPrice(t, transferKey, chainID, 0, &coinbase, big.NewInt(5), nil, 100_000, big.NewInt(0))
	ctx := blockContext(chainID)
	ctx.Coinbase = coinbase
	req := BlockRequest{Context: ctx, Txs: []abevm.RawTx{feeTx, transferToCoinbaseTx}}

	seqResult, err := NewExecutor(Config{MinGasPrice: big.NewInt(0)}, withTestState(seqState)).ExecuteBlock(t.Context(), req)
	require.NoError(t, err)
	occResult, err := NewExecutor(Config{MinGasPrice: big.NewInt(0), OCCWorkers: 2}, withTestState(occState)).ExecuteBlock(t.Context(), req)
	require.NoError(t, err)

	require.True(t, occResult.OCCStats.Attempted)
	require.False(t, occResult.OCCStats.Fallback)
	require.Equal(t, uint64(1), occResult.OCCStats.RerunCount)
	foundCoinbaseBalanceWrite := false
	for _, conflict := range occResult.OCCStats.ConflictSamples {
		if conflict.Access == "write" && conflict.Kind == "balance" && conflict.Address == coinbase {
			foundCoinbaseBalanceWrite = true
		}
	}
	require.True(t, foundCoinbaseBalanceWrite)

	seqState.ApplyChangeSet(seqResult.ChangeSet)
	occState.ApplyChangeSet(occResult.ChangeSet)
	require.Equal(t, seqState.GetBalance(coinbase), occState.GetBalance(coinbase))
	require.Equal(t, big.NewInt(21_005), occState.GetBalance(coinbase))
}

func TestExecutorOCCRerunsCoinbaseSpendFundedByPriorFeeCredit(t *testing.T) {
	chainID := big.NewInt(testChainID)
	feePayerKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	coinbaseKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	feePayer := crypto.PubkeyToAddress(feePayerKey.PublicKey)
	coinbase := crypto.PubkeyToAddress(coinbaseKey.PublicKey)
	feeRecipient := testAddress(0xd8)
	spendRecipient := testAddress(0xd9)

	seqState := NewMemoryState()
	occState := NewMemoryState()
	for _, state := range []*MemoryState{seqState, occState} {
		state.SetBalance(feePayer, big.NewInt(1_000_000_000))
	}

	feeTx := signLegacyTxWithGasPrice(t, feePayerKey, chainID, 0, &feeRecipient, big.NewInt(0), nil, 100_000, big.NewInt(1))
	spendFeeCreditTx := signLegacyTxWithGasPrice(t, coinbaseKey, chainID, 0, &spendRecipient, big.NewInt(21_000), nil, 100_000, big.NewInt(0))
	ctx := blockContext(chainID)
	ctx.Coinbase = coinbase
	req := BlockRequest{Context: ctx, Txs: []abevm.RawTx{feeTx, spendFeeCreditTx}}

	seqResult, err := NewExecutor(Config{MinGasPrice: big.NewInt(0)}, withTestState(seqState)).ExecuteBlock(t.Context(), req)
	require.NoError(t, err)
	occResult, err := NewExecutor(Config{MinGasPrice: big.NewInt(0), OCCWorkers: 2}, withTestState(occState)).ExecuteBlock(t.Context(), req)
	require.NoError(t, err)

	require.True(t, occResult.OCCStats.Attempted)
	require.False(t, occResult.OCCStats.Fallback)
	require.Equal(t, uint64(1), occResult.OCCStats.RerunCount)

	seqState.ApplyChangeSet(seqResult.ChangeSet)
	occState.ApplyChangeSet(occResult.ChangeSet)
	require.Equal(t, seqState.GetBalance(coinbase), occState.GetBalance(coinbase))
	require.Equal(t, big.NewInt(0), occState.GetBalance(coinbase))
	require.Equal(t, big.NewInt(21_000), occState.GetBalance(spendRecipient))
}

func TestExecutorOCCRerunsCoinbaseReadAfterNormalAndCommutativeWrite(t *testing.T) {
	chainID := big.NewInt(testChainID)
	coinbaseKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	readerKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	coinbase := crypto.PubkeyToAddress(coinbaseKey.PublicKey)
	reader := crypto.PubkeyToAddress(readerKey.PublicKey)
	recipient := testAddress(0xda)
	contract := testAddress(0xdb)
	storageKey := testHash(0x3b)
	initialCoinbaseBalance := big.NewInt(1_000_000_000)

	seqState := NewMemoryState()
	occState := NewMemoryState()
	for _, state := range []*MemoryState{seqState, occState} {
		state.SetBalance(coinbase, initialCoinbaseBalance)
		state.SetBalance(reader, big.NewInt(1_000_000_000))
		state.SetCode(contract, balanceStoreCode(coinbase, storageKey))
	}

	coinbaseTransferTx := signLegacyTxWithGasPrice(t, coinbaseKey, chainID, 0, &recipient, big.NewInt(7), nil, 100_000, big.NewInt(1))
	readCoinbaseTx := signLegacyTxWithGasPrice(t, readerKey, chainID, 0, &contract, big.NewInt(0), nil, 100_000, big.NewInt(0))
	ctx := blockContext(chainID)
	ctx.Coinbase = coinbase
	req := BlockRequest{Context: ctx, Txs: []abevm.RawTx{coinbaseTransferTx, readCoinbaseTx}}

	seqResult, err := NewExecutor(Config{MinGasPrice: big.NewInt(0)}, withTestState(seqState)).ExecuteBlock(t.Context(), req)
	require.NoError(t, err)
	occResult, err := NewExecutor(Config{MinGasPrice: big.NewInt(0), OCCWorkers: 2}, withTestState(occState)).ExecuteBlock(t.Context(), req)
	require.NoError(t, err)

	require.True(t, occResult.OCCStats.Attempted)
	require.False(t, occResult.OCCStats.Fallback)
	require.Equal(t, uint64(1), occResult.OCCStats.RerunCount)

	seqState.ApplyChangeSet(seqResult.ChangeSet)
	occState.ApplyChangeSet(occResult.ChangeSet)
	expectedReadBalance := new(big.Int).Sub(initialCoinbaseBalance, big.NewInt(7))
	require.Equal(t, common.BigToHash(expectedReadBalance), occState.GetState(contract, storageKey))
	require.Equal(t, seqState.GetState(contract, storageKey), occState.GetState(contract, storageKey))
	require.Equal(t, seqState.GetBalance(coinbase), occState.GetBalance(coinbase))
}

func TestExecutorOCCMergesCoinbaseSenderFeeWithoutDoubleCount(t *testing.T) {
	chainID := big.NewInt(testChainID)
	coinbaseKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	otherKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	coinbase := crypto.PubkeyToAddress(coinbaseKey.PublicKey)
	other := crypto.PubkeyToAddress(otherKey.PublicKey)
	coinbaseRecipient := testAddress(0xba)
	otherRecipient := testAddress(0xbb)
	initialCoinbaseBalance := big.NewInt(1_000_000_000)

	seqState := NewMemoryState()
	occState := NewMemoryState()
	for _, state := range []*MemoryState{seqState, occState} {
		state.SetBalance(coinbase, initialCoinbaseBalance)
		state.SetBalance(other, big.NewInt(1_000_000_000))
	}

	coinbaseTx := signLegacyTxWithGasPrice(t, coinbaseKey, chainID, 0, &coinbaseRecipient, big.NewInt(0), nil, 100_000, big.NewInt(1))
	otherTx := signLegacyTxWithGasPrice(t, otherKey, chainID, 0, &otherRecipient, big.NewInt(0), nil, 100_000, big.NewInt(1))
	ctx := blockContext(chainID)
	ctx.Coinbase = coinbase
	req := BlockRequest{Context: ctx, Txs: []abevm.RawTx{coinbaseTx, otherTx}}
	seqResult, err := NewExecutor(Config{MinGasPrice: big.NewInt(0)}, withTestState(seqState)).ExecuteBlock(t.Context(), req)
	require.NoError(t, err)
	occResult, err := NewExecutor(Config{MinGasPrice: big.NewInt(0), OCCWorkers: 2}, withTestState(occState)).ExecuteBlock(t.Context(), req)
	require.NoError(t, err)

	require.True(t, occResult.OCCStats.Attempted)
	require.False(t, occResult.OCCStats.Fallback)

	seqState.ApplyChangeSet(seqResult.ChangeSet)
	occState.ApplyChangeSet(occResult.ChangeSet)
	require.Equal(t, seqState.GetBalance(coinbase), occState.GetBalance(coinbase))
	require.Equal(t, new(big.Int).Add(initialCoinbaseBalance, big.NewInt(21_000)), occState.GetBalance(coinbase))
}

func TestExecutorOCCSelfDestructedCoinbaseFeeDoesNotResurrectBalance(t *testing.T) {
	chainID := big.NewInt(testChainID)
	selfDestructKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	otherKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	selfDestructSender := crypto.PubkeyToAddress(selfDestructKey.PublicKey)
	otherSender := crypto.PubkeyToAddress(otherKey.PublicKey)
	coinbase := testAddress(0xbc)
	beneficiary := testAddress(0xbd)
	otherRecipient := testAddress(0xbf)
	initialCoinbaseBalance := big.NewInt(1_000_000)

	seqState := NewMemoryState()
	occState := NewMemoryState()
	for _, state := range []*MemoryState{seqState, occState} {
		state.SetBalance(selfDestructSender, big.NewInt(1_000_000_000))
		state.SetBalance(otherSender, big.NewInt(1_000_000_000))
		state.SetBalance(coinbase, initialCoinbaseBalance)
		state.SetCode(coinbase, selfDestructCode(beneficiary))
	}

	selfDestructTx := signLegacyTxWithGasPrice(t, selfDestructKey, chainID, 0, &coinbase, big.NewInt(0), nil, 100_000, big.NewInt(1))
	otherTx := signLegacyTxWithGasPrice(t, otherKey, chainID, 0, &otherRecipient, big.NewInt(1), nil, 100_000, big.NewInt(0))
	ctx := blockContext(chainID)
	ctx.Coinbase = coinbase
	req := BlockRequest{Context: ctx, Txs: []abevm.RawTx{selfDestructTx, otherTx}}
	cfg := Config{MinGasPrice: big.NewInt(0)}

	seqResult, err := NewExecutor(cfg, withTestState(seqState)).ExecuteBlock(t.Context(), req)
	require.NoError(t, err)
	occExecutor := NewExecutor(Config{MinGasPrice: big.NewInt(0), OCCWorkers: 2}, withTestState(occState))
	occResult, err := occExecutor.ExecuteBlock(t.Context(), req)
	require.NoError(t, err)
	require.True(t, occResult.OCCStats.Attempted)
	require.False(t, occResult.OCCStats.Fallback)
	require.Empty(t, occResult.OCCStats.FallbackReason)

	seqState.ApplyChangeSet(seqResult.ChangeSet)
	occState.ApplyChangeSet(occResult.ChangeSet)
	require.Equal(t, seqState.GetBalance(coinbase), occState.GetBalance(coinbase))
	require.Equal(t, seqState.GetBalance(beneficiary), occState.GetBalance(beneficiary))
	require.Equal(t, new(big.Int).SetUint64(seqResult.Txs[0].GasUsed), occState.GetBalance(coinbase))
	require.Equal(t, initialCoinbaseBalance, occState.GetBalance(beneficiary))
}

func TestExecutorOCCRerunsSameSenderNonceChain(t *testing.T) {
	chainID := big.NewInt(testChainID)
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	firstRecipient := testAddress(0xb6)
	secondRecipient := testAddress(0xb7)

	state := NewMemoryState()
	state.SetBalance(sender, big.NewInt(1_000_000))
	firstTx := signLegacyTxWithGasPrice(t, key, chainID, 0, &firstRecipient, big.NewInt(1), nil, 100_000, big.NewInt(0))
	secondTx := signLegacyTxWithGasPrice(t, key, chainID, 1, &secondRecipient, big.NewInt(1), nil, 100_000, big.NewInt(0))
	executor := NewExecutor(Config{MinGasPrice: big.NewInt(0), OCCWorkers: 2}, withTestState(state))

	result, err := executor.ExecuteBlock(t.Context(), BlockRequest{
		Context: blockContext(chainID),
		Txs:     []abevm.RawTx{firstTx, secondTx},
	})

	require.NoError(t, err)
	require.True(t, result.OCCStats.Attempted)
	require.False(t, result.OCCStats.Fallback)
	require.Equal(t, uint64(1), result.OCCStats.RerunCount)

	state.ApplyChangeSet(result.ChangeSet)
	require.Equal(t, uint64(2), state.GetNonce(sender))
	require.Equal(t, big.NewInt(1), state.GetBalance(firstRecipient))
	require.Equal(t, big.NewInt(1), state.GetBalance(secondRecipient))
}

func TestExecutorOCCSkipsWhenDeclaredGasExceedsRemainingLimit(t *testing.T) {
	chainID := big.NewInt(testChainID)
	rawTxs := make([]abevm.RawTx, 0, 2)
	state := NewMemoryState()

	for i := 0; i < 2; i++ {
		key, err := crypto.GenerateKey()
		require.NoError(t, err)
		sender := crypto.PubkeyToAddress(key.PublicKey)
		recipient := common.BigToAddress(big.NewInt(int64(20_000 + i)))
		state.SetBalance(sender, big.NewInt(1_000_000))
		rawTxs = append(rawTxs, signLegacyTxWithGasPrice(t, key, chainID, 0, &recipient, big.NewInt(1), nil, 90_000, big.NewInt(0)))
	}

	ctx := blockContext(chainID)
	ctx.GasLimit = 100_000
	executor := NewExecutor(Config{MinGasPrice: big.NewInt(0), OCCWorkers: 2}, withTestState(state))

	result, err := executor.ExecuteBlock(t.Context(), BlockRequest{
		Context: ctx,
		Txs:     rawTxs,
	})

	require.NoError(t, err)
	defer result.Release()
	require.Len(t, result.Txs, 2)
	require.False(t, result.Txs[0].Rejected)
	require.True(t, result.Txs[1].Rejected)
	require.ErrorIs(t, result.Txs[1].Err, core.ErrGasLimitReached)
	require.Equal(t, uint64(21_000), result.GasUsed)
}

func TestExecutorOCCAllowsDeclaredGasSumAboveBlockLimitWhenUsedGasFits(t *testing.T) {
	chainID := big.NewInt(testChainID)
	rawTxs := make([]abevm.RawTx, 0, 2)
	state := NewMemoryState()

	for i := 0; i < 2; i++ {
		key, err := crypto.GenerateKey()
		require.NoError(t, err)
		sender := crypto.PubkeyToAddress(key.PublicKey)
		recipient := common.BigToAddress(big.NewInt(int64(21_000 + i)))
		state.SetBalance(sender, big.NewInt(1_000_000))
		rawTxs = append(rawTxs, signLegacyTxWithGasPrice(t, key, chainID, 0, &recipient, big.NewInt(1), nil, 60_000, big.NewInt(0)))
	}

	ctx := blockContext(chainID)
	ctx.GasLimit = 100_000
	executor := NewExecutor(Config{MinGasPrice: big.NewInt(0), OCCWorkers: 2}, withTestState(state))

	result, err := executor.ExecuteBlock(t.Context(), BlockRequest{
		Context: ctx,
		Txs:     rawTxs,
	})

	require.NoError(t, err)
	require.True(t, result.OCCStats.Attempted)
	require.False(t, result.OCCStats.Fallback)
	require.Equal(t, uint64(42_000), result.GasUsed)
}

func TestExecutorOCCCreateThenCallRerunsDependentTx(t *testing.T) {
	chainID := big.NewInt(testChainID)
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	storageKey := testHash(0x31)
	storageValue := testHash(0x32)
	runtime := storeCode(storageKey, storageValue)
	contractAddr := crypto.CreateAddress(sender, 0)

	seqState := NewMemoryState()
	occState := NewMemoryState()
	for _, state := range []*MemoryState{seqState, occState} {
		state.SetBalance(sender, big.NewInt(2_000_000_000_000_000))
	}

	createContract := signLegacyTxWithGas(t, key, chainID, 0, nil, big.NewInt(0), initCode(runtime), 300_000)
	callContract := signLegacyTx(t, key, chainID, 1, &contractAddr, big.NewInt(0), nil)
	req := BlockRequest{Context: blockContext(chainID), Txs: []abevm.RawTx{createContract, callContract}}

	seqResult, err := NewExecutor(Config{}, withTestState(seqState)).ExecuteBlock(t.Context(), req)
	require.NoError(t, err)
	occResult, err := NewExecutor(Config{OCCWorkers: 2}, withTestState(occState)).ExecuteBlock(t.Context(), req)
	require.NoError(t, err)

	require.True(t, occResult.OCCStats.Attempted)
	require.False(t, occResult.OCCStats.Fallback)
	require.GreaterOrEqual(t, occResult.OCCStats.RerunCount, uint64(1))
	require.Equal(t, seqResult.GasUsed, occResult.GasUsed)

	seqState.ApplyChangeSet(seqResult.ChangeSet)
	occState.ApplyChangeSet(occResult.ChangeSet)
	require.Equal(t, seqState.GetCode(contractAddr), occState.GetCode(contractAddr))
	require.Equal(t, storageValue, occState.GetState(contractAddr, storageKey))
	require.Equal(t, seqState.GetNonce(sender), occState.GetNonce(sender))
}

func TestExecutorReceiptAndLogMetadata(t *testing.T) {
	chainID := big.NewInt(testChainID)
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	recipient := testAddress(0xa5)
	logContract := testAddress(0xc2)

	state := NewMemoryState()
	state.SetBalance(sender, big.NewInt(1_000_000_000_000_000))
	state.SetCode(logContract, log0Code())

	transfer := signLegacyTx(t, key, chainID, 0, &recipient, big.NewInt(3), nil)
	emitLog := signLegacyTx(t, key, chainID, 1, &logContract, big.NewInt(0), nil)
	transferTx := decodeTx(t, transfer)
	emitLogTx := decodeTx(t, emitLog)
	ctx := blockContext(chainID)
	ctx.Number = 42
	ctx.BlockHash = testHash(0x42)
	executor := NewExecutor(Config{}, withTestState(state))

	result, err := executor.ExecuteBlock(t.Context(), BlockRequest{
		Context: ctx,
		Txs:     []abevm.RawTx{transfer, emitLog},
	})

	require.NoError(t, err)
	require.Len(t, result.Txs, 2)
	require.Len(t, result.Receipts, 2)

	require.Equal(t, transferTx.Hash(), result.Receipts[0].TxHash)
	require.Equal(t, uint(0), result.Receipts[0].TransactionIndex)
	require.Equal(t, ctx.BlockHash, result.Receipts[0].BlockHash)
	require.Equal(t, new(big.Int).SetUint64(uint64(ctx.Number)), result.Receipts[0].BlockNumber)
	require.Equal(t, result.Txs[0].GasUsed, result.Receipts[0].CumulativeGasUsed)
	require.Len(t, result.Receipts[0].Logs, 1, "EIP-7708 transfer log")

	require.Equal(t, emitLogTx.Hash(), result.Receipts[1].TxHash)
	require.Equal(t, uint(1), result.Receipts[1].TransactionIndex)
	require.Equal(t, result.GasUsed, result.Receipts[1].CumulativeGasUsed)
	require.Len(t, result.Receipts[1].Logs, 1)
	log := result.Receipts[1].Logs[0]
	require.Equal(t, logContract, log.Address)
	require.Equal(t, uint64(ctx.Number), log.BlockNumber)
	require.Equal(t, ctx.BlockHash, log.BlockHash)
	require.Equal(t, emitLogTx.Hash(), log.TxHash)
	require.Equal(t, uint(1), log.TxIndex)
	require.Equal(t, uint(1), log.Index)

	state.ApplyChangeSet(result.ChangeSet)
	require.Equal(t, big.NewInt(3), state.GetBalance(recipient))
	require.Equal(t, uint64(2), state.GetNonce(sender))
}

func TestExecutorEVMFailureProducesReceiptAndContinues(t *testing.T) {
	chainID := big.NewInt(testChainID)
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	oogContract := testAddress(0xc3)
	recipient := testAddress(0xa6)
	keySlot := testHash(0x01)
	value := testHash(0x02)

	state := NewMemoryState()
	state.SetBalance(sender, big.NewInt(1_000_000_000_000_000))
	state.SetCode(oogContract, storeCode(keySlot, value))

	oogCall := signLegacyTxWithGas(t, key, chainID, 0, &oogContract, big.NewInt(0), nil, 22_000)
	laterTransfer := signLegacyTx(t, key, chainID, 1, &recipient, big.NewInt(5), nil)
	executor := NewExecutor(Config{}, withTestState(state))

	result, err := executor.ExecuteBlock(t.Context(), BlockRequest{
		Context: blockContext(chainID),
		Txs:     []abevm.RawTx{oogCall, laterTransfer},
	})

	require.NoError(t, err)
	require.Len(t, result.Txs, 2)
	require.Equal(t, ethtypes.ReceiptStatusFailed, result.Txs[0].Status)
	require.True(t, errors.Is(result.Txs[0].Err, vm.ErrOutOfGas))
	require.Equal(t, uint64(22_000), result.Txs[0].GasUsed)
	require.Equal(t, ethtypes.ReceiptStatusSuccessful, result.Txs[1].Status)
	require.Equal(t, result.GasUsed, result.Receipts[1].CumulativeGasUsed)

	state.ApplyChangeSet(result.ChangeSet)
	require.Equal(t, common.Hash{}, state.GetState(oogContract, keySlot))
	require.Equal(t, big.NewInt(5), state.GetBalance(recipient))
	require.Equal(t, uint64(2), state.GetNonce(sender))
}

func TestExecutorHandlesValidationFailures(t *testing.T) {
	chainID := big.NewInt(testChainID)
	recipient := testAddress(0xa7)

	t.Run("nonce too high", func(t *testing.T) {
		key, err := crypto.GenerateKey()
		require.NoError(t, err)
		sender := crypto.PubkeyToAddress(key.PublicKey)

		state := NewMemoryState()
		state.SetBalance(sender, big.NewInt(1_000_000_000_000_000))
		rawTx := signLegacyTx(t, key, chainID, 1, &recipient, big.NewInt(1), nil)
		executor := NewExecutor(Config{}, withTestState(state))

		result, err := executor.ExecuteBlock(t.Context(), BlockRequest{
			TxsOrdered: true,
			Context:    blockContext(chainID),
			Txs:        []abevm.RawTx{rawTx},
		})

		require.NoError(t, err)
		defer result.Release()
		require.Len(t, result.Txs, 1)
		require.True(t, result.Txs[0].Rejected)
		require.ErrorIs(t, result.Txs[0].Err, core.ErrNonceTooHigh)
		require.True(t, result.ChangeSet.IsEmpty())
		require.Zero(t, result.GasUsed)
		require.Equal(t, uint64(0), state.GetNonce(sender))
		require.Equal(t, big.NewInt(0), state.GetBalance(recipient))
	})

	t.Run("insufficient balance", func(t *testing.T) {
		key, err := crypto.GenerateKey()
		require.NoError(t, err)
		sender := crypto.PubkeyToAddress(key.PublicKey)

		state := NewMemoryState()
		state.SetBalance(sender, big.NewInt(1))
		rawTx := signLegacyTx(t, key, chainID, 0, &recipient, big.NewInt(1), nil)
		executor := NewExecutor(Config{}, withTestState(state))

		result, err := executor.ExecuteBlock(t.Context(), BlockRequest{
			TxsOrdered: true,
			Context:    blockContext(chainID),
			Txs:        []abevm.RawTx{rawTx},
		})

		require.NoError(t, err)
		defer result.Release()
		require.Len(t, result.Txs, 1)
		require.True(t, result.Txs[0].Rejected)
		require.ErrorIs(t, result.Txs[0].Err, core.ErrInsufficientFunds)
		require.True(t, result.ChangeSet.IsEmpty())
		require.Zero(t, result.GasUsed)
		require.Equal(t, uint64(0), state.GetNonce(sender))
		require.Equal(t, big.NewInt(0), state.GetBalance(recipient))
	})

	t.Run("min gas price", func(t *testing.T) {
		key, err := crypto.GenerateKey()
		require.NoError(t, err)
		sender := crypto.PubkeyToAddress(key.PublicKey)

		state := NewMemoryState()
		state.SetBalance(sender, big.NewInt(1_000_000_000_000_000))
		rawTx := signLegacyTxWithGasPrice(t, key, chainID, 0, &recipient, big.NewInt(1), nil, 100_000, big.NewInt(1))
		executor := NewExecutor(Config{
			MinGasPrice: big.NewInt(2),
		}, withTestState(state))

		result, err := executor.ExecuteBlock(t.Context(), BlockRequest{
			TxsOrdered: true,
			Context:    blockContext(chainID),
			Txs:        []abevm.RawTx{rawTx},
		})

		require.Error(t, err)
		require.True(t, errors.Is(err, errInsufficientGasPrice))
		require.Nil(t, result)
		require.Equal(t, uint64(0), state.GetNonce(sender))
		require.Equal(t, big.NewInt(0), state.GetBalance(recipient))
	})

	t.Run("fee cap below base fee", func(t *testing.T) {
		key, err := crypto.GenerateKey()
		require.NoError(t, err)
		sender := crypto.PubkeyToAddress(key.PublicKey)

		state := NewMemoryState()
		state.SetBalance(sender, big.NewInt(1_000_000_000_000_000))
		rawTx := signDynamicFeeTxWithFees(
			t,
			key,
			chainID,
			0,
			&recipient,
			big.NewInt(1),
			nil,
			big.NewInt(testGasPriceWei),
			big.NewInt(testGasPriceWei),
			100_000,
		)
		executor := NewExecutor(Config{
			DisableGasPriceCheck: true,
		}, withTestState(state))
		ctx := blockContext(chainID)
		ctx.BaseFee = big.NewInt(2 * testGasPriceWei)

		result, err := executor.ExecuteBlock(t.Context(), BlockRequest{
			TxsOrdered: true,
			Context:    ctx,
			Txs:        []abevm.RawTx{rawTx},
		})

		require.NoError(t, err)
		defer result.Release()
		require.Len(t, result.Txs, 1)
		require.True(t, result.Txs[0].Rejected)
		require.ErrorIs(t, result.Txs[0].Err, core.ErrFeeCapTooLow)
		require.True(t, result.ChangeSet.IsEmpty())
		require.Zero(t, result.GasUsed)
		require.Equal(t, uint64(0), state.GetNonce(sender))
		require.Equal(t, big.NewInt(0), state.GetBalance(recipient))
	})

	t.Run("intrinsic gas too low", func(t *testing.T) {
		key, err := crypto.GenerateKey()
		require.NoError(t, err)
		sender := crypto.PubkeyToAddress(key.PublicKey)

		state := NewMemoryState()
		state.SetBalance(sender, big.NewInt(1_000_000_000_000_000))
		rawTx := signLegacyTxWithGas(t, key, chainID, 0, &recipient, big.NewInt(1), nil, 20_000)
		executor := NewExecutor(Config{}, withTestState(state))

		result, err := executor.ExecuteBlock(t.Context(), BlockRequest{
			TxsOrdered: true,
			Context:    blockContext(chainID),
			Txs:        []abevm.RawTx{rawTx},
		})

		require.NoError(t, err)
		defer result.Release()
		require.Len(t, result.Txs, 1)
		require.True(t, result.Txs[0].Rejected)
		require.ErrorIs(t, result.Txs[0].Err, core.ErrIntrinsicGas)
		require.True(t, result.ChangeSet.IsEmpty())
		require.Zero(t, result.GasUsed)
		require.Equal(t, uint64(0), state.GetNonce(sender))
		require.Equal(t, big.NewInt(0), state.GetBalance(recipient))
	})

	t.Run("block gas exhausted", func(t *testing.T) {
		key, err := crypto.GenerateKey()
		require.NoError(t, err)
		sender := crypto.PubkeyToAddress(key.PublicKey)

		state := NewMemoryState()
		state.SetBalance(sender, big.NewInt(1_000_000_000_000_000))
		firstTransfer := signLegacyTxWithGas(t, key, chainID, 0, &recipient, big.NewInt(1), nil, 21_000)
		secondTransfer := signLegacyTxWithGas(t, key, chainID, 1, &recipient, big.NewInt(1), nil, 21_000)
		executor := NewExecutor(Config{}, withTestState(state))
		ctx := blockContext(chainID)
		ctx.GasLimit = 30_000

		result, err := executor.ExecuteBlock(t.Context(), BlockRequest{
			TxsOrdered: true,
			Context:    ctx,
			Txs:        []abevm.RawTx{firstTransfer, secondTransfer},
		})

		require.NoError(t, err)
		defer result.Release()
		require.Len(t, result.Txs, 2)
		require.False(t, result.Txs[0].Rejected)
		require.True(t, result.Txs[1].Rejected)
		require.ErrorIs(t, result.Txs[1].Err, core.ErrGasLimitReached)
		require.Equal(t, uint64(21_000), result.GasUsed)
		require.Equal(t, uint64(0), state.GetNonce(sender))
		require.Equal(t, big.NewInt(0), state.GetBalance(recipient))
	})
}

func TestExecutorRejectsBadSignatureBeforeExecution(t *testing.T) {
	chainID := big.NewInt(testChainID)
	recipient := testAddress(0xa8)

	t.Run("wrong chain id", func(t *testing.T) {
		wrongChainID := big.NewInt(1)
		key, err := crypto.GenerateKey()
		require.NoError(t, err)
		sender := crypto.PubkeyToAddress(key.PublicKey)

		state := NewMemoryState()
		state.SetBalance(sender, big.NewInt(1_000_000_000_000_000))
		rawTx := signLegacyTx(t, key, wrongChainID, 0, &recipient, big.NewInt(1), nil)
		executor := NewExecutor(Config{}, withTestState(state))

		result, err := executor.ExecuteBlock(t.Context(), BlockRequest{
			Context: blockContext(chainID),
			Txs:     []abevm.RawTx{rawTx},
		})

		require.Error(t, err)
		require.True(t, errors.Is(err, ethtypes.ErrInvalidChainId))
		require.Nil(t, result)
		require.Equal(t, uint64(0), state.GetNonce(sender))
		require.Equal(t, big.NewInt(0), state.GetBalance(recipient))
	})

	t.Run("invalid signature values", func(t *testing.T) {
		state := NewMemoryState()
		rawTx := legacyTxWithSignatureValues(
			t,
			0,
			&recipient,
			big.NewInt(1),
			nil,
			100_000,
			big.NewInt(testGasPriceWei),
			new(big.Int).Add(big.NewInt(35), new(big.Int).Mul(big.NewInt(2), chainID)),
			new(big.Int),
			new(big.Int),
		)
		executor := NewExecutor(Config{}, withTestState(state))

		result, err := executor.ExecuteBlock(t.Context(), BlockRequest{
			Context: blockContext(chainID),
			Txs:     []abevm.RawTx{rawTx},
		})

		require.Error(t, err)
		require.True(t, errors.Is(err, ethtypes.ErrInvalidSig))
		require.Nil(t, result)
		require.Equal(t, big.NewInt(0), state.GetBalance(recipient))
	})
}

func TestExecutorCreatesContractThenUpdatesStorage(t *testing.T) {
	chainID := big.NewInt(testChainID)
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	storageKey := testHash(0x11)
	storageValue := testHash(0x22)
	runtime := storeCode(storageKey, storageValue)
	contractAddr := crypto.CreateAddress(sender, 0)

	state := NewMemoryState()
	state.SetBalance(sender, big.NewInt(2_000_000_000_000_000))

	createContract := signLegacyTxWithGas(t, key, chainID, 0, nil, big.NewInt(0), initCode(runtime), 300_000)
	callContract := signLegacyTx(t, key, chainID, 1, &contractAddr, big.NewInt(0), nil)
	executor := NewExecutor(Config{}, withTestState(state))

	result, err := executor.ExecuteBlock(t.Context(), BlockRequest{
		Context: blockContext(chainID),
		Txs:     []abevm.RawTx{createContract, callContract},
	})

	require.NoError(t, err)
	require.Len(t, result.Receipts, 2)
	require.Equal(t, ethtypes.ReceiptStatusSuccessful, result.Txs[0].Status)
	require.Equal(t, contractAddr, result.Txs[0].ContractAddress)
	require.Equal(t, contractAddr, result.Receipts[0].ContractAddress)
	require.Equal(t, ethtypes.ReceiptStatusSuccessful, result.Txs[1].Status)

	state.ApplyChangeSet(result.ChangeSet)
	require.Equal(t, runtime, state.GetCode(contractAddr))
	require.Equal(t, storageValue, state.GetState(contractAddr, storageKey))
	require.Equal(t, uint64(2), state.GetNonce(sender))
}

func TestExecutorEIP6780CreateFlagExpiresAfterTx(t *testing.T) {
	chainID := big.NewInt(testChainID)
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	beneficiary := testAddress(0xb3)
	runtime := selfDestructCode(beneficiary)
	contractAddr := crypto.CreateAddress(sender, 0)

	state := NewMemoryState()
	state.SetBalance(sender, big.NewInt(2_000_000_000_000_000))

	createContract := signLegacyTxWithGas(t, key, chainID, 0, nil, big.NewInt(0), initCode(runtime), 300_000)
	selfDestructAfterCreateTx := signLegacyTx(t, key, chainID, 1, &contractAddr, big.NewInt(0), nil)
	executor := NewExecutor(Config{}, withTestState(state))

	result, err := executor.ExecuteBlock(t.Context(), BlockRequest{
		Context: blockContext(chainID),
		Txs:     []abevm.RawTx{createContract, selfDestructAfterCreateTx},
	})

	require.NoError(t, err)
	require.Len(t, result.Receipts, 2)
	for _, txResult := range result.Txs {
		require.Equal(t, ethtypes.ReceiptStatusSuccessful, txResult.Status)
	}

	state.ApplyChangeSet(result.ChangeSet)
	require.Equal(t, runtime, state.GetCode(contractAddr))
	require.Equal(t, uint64(1), state.GetNonce(contractAddr))
	require.Equal(t, big.NewInt(0), state.GetBalance(beneficiary))
}

func TestStateDBSelfDestructMarksBalanceWrite(t *testing.T) {
	contract := testAddress(0xc3)
	stateDB := newNativeStateDB(NewMemoryState())
	stateDB.enableAccessTracking()

	stateDB.SelfDestruct(contract)

	_, writes := stateDB.takeAccessSets()
	require.Contains(t, writes, stateAccessKey{kind: stateAccessAccount, address: contract})
	require.Contains(t, writes, stateAccessKey{kind: stateAccessBalance, address: contract})
}

func TestStateDBSelfDestructKeepsBalance(t *testing.T) {
	contract := testAddress(0xc4)
	stateDB := newNativeStateDB(NewMemoryState())
	stateDB.AddBalance(contract, uint256.NewInt(7), tracing.BalanceChangeUnspecified)

	stateDB.SelfDestruct(contract)
	require.Equal(t, uint256.NewInt(7), stateDB.GetBalance(contract))

	stateDB.Finalise(params.Rules{IsEIP158: true})
	require.Equal(t, uint256.NewInt(7), stateDB.GetBalance(contract))
}

// Executing a block reports, for every balance, nonce, code and storage change, the value its key held
// before the block: for a slot written twice, a slot deleted, a contract created and a fresh account.
func TestExecuteBlockChangeSetCarriesPriorValues(t *testing.T) {
	chainID := big.NewInt(testChainID)
	key, err := crypto.HexToECDSA("45a915e4d060149eb4365960e6a7a45f334393093061116b197e3240065ff2d8")
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	counter, clearer, fresh := testAddress(0xc8), testAddress(0xc9), testAddress(0xca)
	coinbase := blockContext(chainID).Coinbase
	created := crypto.CreateAddress(sender, 2)
	slot := testHash(0x01)
	runtime := storeCode(slot, testHash(0x2a))
	funded := big.NewInt(10 * testFundedBalanceWei)

	state := NewMemoryState()
	state.SetBalance(sender, funded)
	state.SetBalance(counter, big.NewInt(1_000))
	state.SetCode(counter, counterRuntime(slot))
	state.SetState(counter, slot, testHash(0x05))
	state.SetCode(clearer, storeCode(slot, common.Hash{}))
	state.SetState(clearer, slot, testHash(0x09))
	executor := NewExecutor(Config{}, withTestState(state))
	defer executor.Close()
	result, err := executor.ExecuteBlock(t.Context(), BlockRequest{Context: blockContext(chainID), Txs: []abevm.RawTx{
		signLegacyTx(t, key, chainID, 0, &counter, big.NewInt(10), nil),
		signLegacyTx(t, key, chainID, 1, &counter, big.NewInt(10), nil),
		signLegacyTx(t, key, chainID, 2, nil, big.NewInt(0), initCode(runtime)),
		signLegacyTx(t, key, chainID, 3, &clearer, big.NewInt(0), nil),
		signLegacyTx(t, key, chainID, 4, &fresh, big.NewInt(5), nil),
	}})
	require.NoError(t, err)
	require.False(t, result.OCCStats.Attempted)
	for _, tx := range result.Txs {
		require.Equal(t, uint64(1), tx.Status)
	}

	fees := new(big.Int).SetUint64(result.GasUsed * testGasPriceWei)
	spent := new(big.Int).Add(fees, big.NewInt(25))
	want := StateChangeSet{
		Accounts: []AccountChange{
			{
				Address: counter,
				Account: AccountState{Balance: big.NewInt(1_020), Code: counterRuntime(slot)},
				Prior:   AccountState{Balance: big.NewInt(1_000), Code: counterRuntime(slot)},
			},
			{Address: fresh, Account: AccountState{Balance: big.NewInt(5)}, Prior: AccountState{Balance: big.NewInt(0)}},
			{Address: coinbase, Account: AccountState{Balance: fees}, Prior: AccountState{Balance: big.NewInt(0)}},
			{
				Address: created,
				Account: AccountState{Balance: big.NewInt(0), Nonce: 1, Code: runtime},
				Prior:   AccountState{Balance: big.NewInt(0)},
			},
			{
				Address: sender,
				Account: AccountState{Balance: new(big.Int).Sub(funded, spent), Nonce: 5},
				Prior:   AccountState{Balance: funded},
			},
		},
		Storage: []StorageChange{
			{Address: counter, Key: slot, Value: testHash(0x07), PriorValue: testHash(0x05)},
			{Address: clearer, Key: slot, Delete: true, PriorValue: testHash(0x09)},
		},
	}
	require.Equal(t, canonicalChangeSet(want), canonicalChangeSet(result.ChangeSet))
}

// Under OCC, where every transaction after the first reruns on what the earlier ones wrote, executing
// a block still reports each change beside the value its key held before the block.
func TestExecuteBlockOCCChangeSetCarriesPriorValues(t *testing.T) {
	chainID := big.NewInt(testChainID)
	key, err := crypto.HexToECDSA("45a915e4d060149eb4365960e6a7a45f334393093061116b197e3240065ff2d8")
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	counter, clearer, fresh := testAddress(0xc8), testAddress(0xc9), testAddress(0xca)
	coinbase := blockContext(chainID).Coinbase
	created := crypto.CreateAddress(sender, 2)
	slot := testHash(0x01)
	runtime := storeCode(slot, testHash(0x2a))
	funded := big.NewInt(10 * testFundedBalanceWei)

	state := NewMemoryState()
	state.SetBalance(sender, funded)
	state.SetBalance(counter, big.NewInt(1_000))
	state.SetCode(counter, counterRuntime(slot))
	state.SetState(counter, slot, testHash(0x05))
	state.SetCode(clearer, storeCode(slot, common.Hash{}))
	state.SetState(clearer, slot, testHash(0x09))
	executor := NewExecutor(Config{OCCWorkers: 4}, withTestState(state))
	defer executor.Close()
	result, err := executor.ExecuteBlock(t.Context(), BlockRequest{Context: blockContext(chainID), Txs: []abevm.RawTx{
		signLegacyTx(t, key, chainID, 0, &counter, big.NewInt(10), nil),
		signLegacyTx(t, key, chainID, 1, &counter, big.NewInt(10), nil),
		signLegacyTx(t, key, chainID, 2, nil, big.NewInt(0), initCode(runtime)),
		signLegacyTx(t, key, chainID, 3, &clearer, big.NewInt(0), nil),
		signLegacyTx(t, key, chainID, 4, &fresh, big.NewInt(5), nil),
	}})
	require.NoError(t, err)
	require.True(t, result.OCCStats.Attempted)
	require.False(t, result.OCCStats.Fallback, result.OCCStats.FallbackReason)
	require.Positive(t, result.OCCStats.RerunCount)
	for _, tx := range result.Txs {
		require.Equal(t, uint64(1), tx.Status)
	}

	fees := new(big.Int).SetUint64(result.GasUsed * testGasPriceWei)
	spent := new(big.Int).Add(fees, big.NewInt(25))
	want := StateChangeSet{
		Accounts: []AccountChange{
			{
				Address: counter,
				Account: AccountState{Balance: big.NewInt(1_020), Code: counterRuntime(slot)},
				Prior:   AccountState{Balance: big.NewInt(1_000), Code: counterRuntime(slot)},
			},
			{Address: fresh, Account: AccountState{Balance: big.NewInt(5)}, Prior: AccountState{Balance: big.NewInt(0)}},
			{Address: coinbase, Account: AccountState{Balance: fees}, Prior: AccountState{Balance: big.NewInt(0)}},
			{
				Address: created,
				Account: AccountState{Balance: big.NewInt(0), Nonce: 1, Code: runtime},
				Prior:   AccountState{Balance: big.NewInt(0)},
			},
			{
				Address: sender,
				Account: AccountState{Balance: new(big.Int).Sub(funded, spent), Nonce: 5},
				Prior:   AccountState{Balance: funded},
			},
		},
		Storage: []StorageChange{
			{Address: counter, Key: slot, Value: testHash(0x07), PriorValue: testHash(0x05)},
			{Address: clearer, Key: slot, Delete: true, PriorValue: testHash(0x09)},
		},
	}
	require.Equal(t, canonicalChangeSet(want), canonicalChangeSet(result.ChangeSet))
}

func TestStateDBGetCommittedStateAdvancesAtFinalise(t *testing.T) {
	addr := testAddress(0xc7)
	key := testHash(0x01)
	first := testHash(0x11)
	second := testHash(0x22)
	third := testHash(0x33)

	state := NewMemoryState()
	state.SetState(addr, key, first)
	stateDB := newNativeStateDB(state)

	require.Equal(t, first, stateDB.GetCommittedState(addr, key))
	require.Equal(t, first, stateDB.SetState(addr, key, second))
	require.Equal(t, first, stateDB.GetCommittedState(addr, key))
	stateDB.Finalise(params.Rules{IsEIP158: true})
	require.Equal(t, second, stateDB.GetCommittedState(addr, key))
	require.Equal(t, second, stateDB.SetState(addr, key, third))
	require.Equal(t, second, stateDB.GetCommittedState(addr, key))
}

func TestPrepareClearsTransientStorage(t *testing.T) {
	stateDB := newNativeStateDB(NewMemoryState())
	addr := common.HexToAddress("0x00000000000000000000000000000000000000a3")
	key := common.HexToHash("0x01")
	value := common.HexToHash("0x02")

	stateDB.SetTransientState(addr, key, value)
	require.Equal(t, value, stateDB.GetTransientState(addr, key))

	stateDB.Prepare(params.Rules{}, addr, common.Address{}, nil, nil, nil)

	require.Equal(t, common.Hash{}, stateDB.GetTransientState(addr, key))
}

func TestPrepareHonorsForkRulesForAccessLists(t *testing.T) {
	sender := testAddress(0xa3)
	coinbase := testAddress(0xa4)
	dest := testAddress(0xa5)
	precompile := testAddress(0xa6)
	accessAddr := testAddress(0xa7)
	slot := testHash(0x08)
	accesses := ethtypes.AccessList{{
		Address:     accessAddr,
		StorageKeys: []common.Hash{slot},
	}}

	t.Run("pre Berlin leaves access list empty", func(t *testing.T) {
		stateDB := newNativeStateDB(NewMemoryState())
		stateDB.Prepare(params.Rules{}, sender, coinbase, &dest, []common.Address{precompile}, accesses)

		require.False(t, stateDB.AddressInAccessList(sender))
		require.False(t, stateDB.AddressInAccessList(coinbase))
		require.False(t, stateDB.AddressInAccessList(dest))
		require.False(t, stateDB.AddressInAccessList(precompile))
		addressPresent, slotPresent := stateDB.SlotInAccessList(accessAddr, slot)
		require.False(t, addressPresent)
		require.False(t, slotPresent)
	})

	t.Run("Berlin warms transaction access list but not coinbase", func(t *testing.T) {
		stateDB := newNativeStateDB(NewMemoryState())
		stateDB.Prepare(params.Rules{IsBerlin: true}, sender, coinbase, &dest, []common.Address{precompile}, accesses)

		require.True(t, stateDB.AddressInAccessList(sender))
		require.False(t, stateDB.AddressInAccessList(coinbase))
		require.True(t, stateDB.AddressInAccessList(dest))
		require.True(t, stateDB.AddressInAccessList(precompile))
		addressPresent, slotPresent := stateDB.SlotInAccessList(accessAddr, slot)
		require.True(t, addressPresent)
		require.True(t, slotPresent)
	})

	t.Run("Shanghai warms coinbase", func(t *testing.T) {
		stateDB := newNativeStateDB(NewMemoryState())
		stateDB.Prepare(params.Rules{IsBerlin: true, IsShanghai: true}, sender, coinbase, nil, nil, nil)

		require.True(t, stateDB.AddressInAccessList(sender))
		require.True(t, stateDB.AddressInAccessList(coinbase))
	})
}

func TestStateDBBalanceErrorsAreSurfaced(t *testing.T) {
	t.Run("insufficient sub balance", func(t *testing.T) {
		addr := testAddress(0xc0)
		stateDB := newNativeStateDB(NewMemoryState())

		stateDB.SubBalance(addr, uint256.NewInt(1), 0)

		require.ErrorIs(t, stateDB.Error(), errInsufficientBalance)
	})

	t.Run("source overflow", func(t *testing.T) {
		addr := testAddress(0xc1)
		stateDB := newNativeStateDB(&overflowingBalanceState{MemoryState: NewMemoryState()})

		require.True(t, stateDB.GetBalance(addr).IsZero())
		require.ErrorIs(t, stateDB.Error(), errStateBalanceOverflow)
	})
}

// A fee credit that a balance write in the same block takes back leaves the account unchanged, so the
// account is not reported.
func TestStateDBChangeSetOmitsACreditThatNetsOut(t *testing.T) {
	addr := testAddress(0xc4)
	state := NewMemoryState()
	state.SetBalance(addr, big.NewInt(10))
	stateDB := newNativeStateDB(state)

	stateDB.AddBalance(addr, uint256.NewInt(5), tracing.BalanceIncreaseRewardTransactionFee)
	stateDB.SubBalance(addr, uint256.NewInt(5), tracing.BalanceChangeTransfer)
	stateDB.Finalise(params.Rules{IsEIP158: true})

	require.Empty(t, stateDB.ChangeSet().Accounts)
}

// Folding a credit onto an account's prior must leave the prior as the transaction reported it.
func TestBlockSTMCommutativeBalanceApplyDoesNotMutatePrior(t *testing.T) {
	addr := testAddress(0xc3)
	prior := big.NewInt(10)
	state := newBlockSTMState(NewMemoryState())
	state.apply(occTxExecution{
		changeSet: StateChangeSet{Accounts: []AccountChange{{
			Address: addr,
			Account: AccountState{Balance: big.NewInt(15)},
			Prior:   AccountState{Balance: prior},
		}}},
		writeSet: map[stateAccessKey]struct{}{},
		commutativeBalanceDeltas: map[common.Address]*big.Int{
			addr: big.NewInt(5),
		},
	})

	require.Equal(t, big.NewInt(10), prior)
	require.Equal(t, big.NewInt(15), state.GetBalance(addr))
	require.Equal(t, big.NewInt(10), state.ChangeSet().Accounts[0].Prior.Balance)
}

func TestSnapshotRevertRestoresBaseState(t *testing.T) {
	addr := common.HexToAddress("0x00000000000000000000000000000000000000a4")
	key := common.HexToHash("0x01")
	value := common.HexToHash("0x02")

	state := NewMemoryState()
	state.SetState(addr, key, value)
	stateDB := newNativeStateDB(state)
	stateDB.GetBalance(addr)

	snapshot := stateDB.Snapshot()
	require.Equal(t, value, stateDB.GetState(addr, key))
	stateDB.RevertToSnapshot(snapshot)

	require.Empty(t, stateDB.ChangeSet().Storage)
}

func TestStateDBCopyPreservesSnapshotCommutativeBalanceDeltas(t *testing.T) {
	coinbase := testAddress(0xc9)
	stateDB := newNativeStateDB(NewMemoryState())
	stateDB.addCommutativeBalance(coinbase, uint256.NewInt(5))
	snapshot := stateDB.Snapshot()
	stateDB.addCommutativeBalance(coinbase, uint256.NewInt(7))

	copied := stateDB.Copy().(*nativeStateDB)
	copied.RevertToSnapshot(snapshot)

	require.Equal(t, map[common.Address]*big.Int{
		coinbase: big.NewInt(5),
	}, copied.commutativeBalanceDeltasBig())
}

func TestSnapshotRevertRestoresJournaledSideState(t *testing.T) {
	addr := testAddress(0xca)
	nextAddr := testAddress(0xcb)
	key := testHash(0x01)
	nextKey := testHash(0x02)
	value := testHash(0x03)
	nextValue := testHash(0x04)
	preimageHash := testHash(0x05)
	nextPreimageHash := testHash(0x06)

	stateDB := newNativeStateDB(NewMemoryState())
	stateDB.AddAddressToAccessList(addr)
	stateDB.SetTransientState(addr, key, value)
	stateDB.addCommutativeBalance(addr, uint256.NewInt(5))
	stateDB.AddPreimage(preimageHash, []byte{0x01})
	stateDB.markForFinalise(addr)
	stateDB.markTxStorageWrite(addr, key)

	snapshot := stateDB.Snapshot()
	stateDB.AddAddressToAccessList(nextAddr)
	stateDB.AddSlotToAccessList(addr, nextKey)
	stateDB.SetTransientState(addr, key, nextValue)
	stateDB.SetTransientState(nextAddr, key, nextValue)
	stateDB.addCommutativeBalance(addr, uint256.NewInt(7))
	stateDB.AddPreimage(preimageHash, []byte{0x02})
	stateDB.AddPreimage(nextPreimageHash, []byte{0x03})
	stateDB.markForFinalise(nextAddr)
	stateDB.markTxStorageWrite(addr, nextKey)

	stateDB.RevertToSnapshot(snapshot)

	require.True(t, stateDB.AddressInAccessList(addr))
	require.False(t, stateDB.AddressInAccessList(nextAddr))
	_, slotPresent := stateDB.SlotInAccessList(addr, nextKey)
	require.False(t, slotPresent)
	require.Equal(t, value, stateDB.GetTransientState(addr, key))
	require.Equal(t, common.Hash{}, stateDB.GetTransientState(nextAddr, key))
	require.Equal(t, map[common.Address]*big.Int{addr: big.NewInt(5)}, stateDB.commutativeBalanceDeltasBig())
	require.Equal(t, []byte{0x01}, stateDB.Preimages()[preimageHash])
	_, hasNextPreimage := stateDB.Preimages()[nextPreimageHash]
	require.False(t, hasNextPreimage)
	require.Contains(t, stateDB.finaliseAddrs, addr)
	require.NotContains(t, stateDB.finaliseAddrs, nextAddr)
	require.Contains(t, stateDB.txStorageWrites[addr], key)
	require.NotContains(t, stateDB.txStorageWrites[addr], nextKey)
}

func TestStateDBFirstStorageReadPreservesBase(t *testing.T) {
	addr := testAddress(0xa9)
	key := testHash(0x01)
	value := testHash(0x02)
	nextValue := testHash(0x03)

	t.Run("get state", func(t *testing.T) {
		state := NewMemoryState()
		state.SetState(addr, key, value)
		stateDB := newNativeStateDB(state)

		require.Equal(t, value, stateDB.GetState(addr, key))
		require.Empty(t, stateDB.ChangeSet().Storage)
	})

	t.Run("get committed state", func(t *testing.T) {
		state := NewMemoryState()
		state.SetState(addr, key, value)
		stateDB := newNativeStateDB(state)

		require.Equal(t, value, stateDB.GetCommittedState(addr, key))
		require.Empty(t, stateDB.ChangeSet().Storage)
	})

	t.Run("set state returns persisted previous value", func(t *testing.T) {
		state := NewMemoryState()
		state.SetState(addr, key, value)
		stateDB := newNativeStateDB(state)

		require.Equal(t, value, stateDB.SetState(addr, key, nextValue))
		changes := stateDB.ChangeSet()
		require.Len(t, changes.Storage, 1)
		require.Equal(t, nextValue, changes.Storage[0].Value)
	})
}

func TestStateDBZeroStorageWriteStaysDirty(t *testing.T) {
	addr := testAddress(0xaa)
	key := testHash(0x01)
	value := testHash(0x02)

	state := NewMemoryState()
	state.SetState(addr, key, value)
	stateDB := newNativeStateDB(state)

	require.Equal(t, value, stateDB.GetState(addr, key))
	require.Equal(t, value, stateDB.SetState(addr, key, common.Hash{}))
	require.Equal(t, common.Hash{}, stateDB.GetState(addr, key))

	changes := stateDB.ChangeSet()
	require.Len(t, changes.Storage, 1)
	require.Equal(t, addr, changes.Storage[0].Address)
	require.Equal(t, key, changes.Storage[0].Key)
	require.True(t, changes.Storage[0].Delete)

	state.ApplyChangeSet(changes)
	require.Equal(t, common.Hash{}, state.GetState(addr, key))
}

func TestStateDBGetCodeHashDistinguishesExistingCodelessAccounts(t *testing.T) {
	missing := testAddress(0xab)
	eoa := testAddress(0xac)
	contract := testAddress(0xad)
	code := []byte{0x60, 0x00, 0x00}

	state := NewMemoryState()
	state.SetBalance(eoa, big.NewInt(1))
	state.SetCode(contract, code)
	stateDB := newNativeStateDB(state)

	require.Equal(t, common.Hash{}, stateDB.GetCodeHash(missing))
	require.Equal(t, ethtypes.EmptyCodeHash, stateDB.GetCodeHash(eoa))
	require.Equal(t, crypto.Keccak256Hash(code), stateDB.GetCodeHash(contract))
}

func TestStateDBCachesCodeHashAndReturnsImmutableCodeView(t *testing.T) {
	addr := testAddress(0xe8)
	code := []byte{0x60, 0x01, 0x60, 0x02}
	state := NewMemoryState()
	state.SetCode(addr, code)
	stateDB := newNativeStateDB(state)

	acct := stateDB.account(addr)
	require.Equal(t, common.Hash{}, acct.CodeHash)
	require.Equal(t, crypto.Keccak256Hash(code), stateDB.GetCodeHash(addr))
	require.Equal(t, crypto.Keccak256Hash(code), acct.CodeHash)

	first := stateDB.GetCode(addr)
	second := stateDB.GetCode(addr)
	require.NotEmpty(t, first)
	require.Equal(t, &first[0], &second[0])
}

func TestStateDBSnapshotJournalStoresAccountMetadataWithoutStorage(t *testing.T) {
	addr := testAddress(0xe9)
	code := []byte{0x60, 0x03, 0x60, 0x04}
	state := NewMemoryState()
	state.SetCode(addr, code)
	state.SetBalance(addr, big.NewInt(10))
	for i := range 128 {
		state.SetState(addr, testHash(byte(i)), testHash(byte(i+1)))
	}
	stateDB := newNativeStateDB(state)
	original := stateDB.account(addr)
	for i := range 128 {
		require.Equal(t, testHash(byte(i+1)), stateDB.GetState(addr, testHash(byte(i))))
	}
	snapshot := stateDB.Snapshot()

	stateDB.SetBalance(addr, uint256.NewInt(9), tracing.BalanceChangeUnspecified)
	require.Len(t, stateDB.journal, 1)
	saved := stateDB.journal[0].account
	require.Equal(t, &original.Code[0], &saved.Code[0])
	require.Nil(t, saved.Storage)

	stateDB.RevertToSnapshot(snapshot)
	require.Same(t, original, stateDB.accounts[addr])
	require.Equal(t, uint256.NewInt(10), stateDB.GetBalance(addr))
	require.Equal(t, testHash(2), stateDB.GetState(addr, testHash(1)))
}

func TestStateDBSnapshotRevertsIncrementalStorageJournal(t *testing.T) {
	addr := testAddress(0xea)
	key := testHash(0x01)
	otherKey := testHash(0x02)
	original := testHash(0x03)
	first := testHash(0x04)
	second := testHash(0x05)

	state := NewMemoryState()
	state.SetState(addr, key, original)
	stateDB := newNativeStateDB(state)
	outer := stateDB.Snapshot()
	require.Equal(t, original, stateDB.SetState(addr, key, first))
	require.Equal(t, common.Hash{}, stateDB.SetState(addr, otherKey, first))

	inner := stateDB.Snapshot()
	require.Equal(t, first, stateDB.SetState(addr, key, second))
	stateDB.RevertToSnapshot(inner)
	require.Equal(t, first, stateDB.GetState(addr, key))
	require.Equal(t, first, stateDB.GetState(addr, otherKey))

	stateDB.RevertToSnapshot(outer)
	require.Equal(t, original, stateDB.GetState(addr, key))
	require.Equal(t, common.Hash{}, stateDB.GetState(addr, otherKey))
}

// A contract created and destroyed in one transaction leaves the address's stored storage as it
// was, both for later reads in the block and in the changeset.
func TestStateDBCreatedAndDestroyedAccountKeepsStoredStorage(t *testing.T) {
	addr := testAddress(0xed)
	written := testHash(0x01)
	untouched := testHash(0x02)
	writtenStored := testHash(0x03)
	untouchedStored := testHash(0x04)

	state := NewMemoryState()
	state.SetState(addr, written, writtenStored)
	state.SetState(addr, untouched, untouchedStored)
	stateDB := newNativeStateDB(state)

	stateDB.CreateAccount(addr)
	stateDB.CreateContract(addr)
	stateDB.SetState(addr, written, testHash(0x05))
	require.True(t, stateDB.IsNewContract(addr))
	stateDB.SelfDestruct(addr)
	stateDB.Finalise(params.Rules{IsEIP158: true})

	require.Equal(t, writtenStored, stateDB.GetState(addr, written))
	require.Equal(t, untouchedStored, stateDB.GetState(addr, untouched))
	require.Equal(t, writtenStored, stateDB.GetCommittedState(addr, written))
	require.Equal(t, untouchedStored, stateDB.GetCommittedState(addr, untouched))
	require.Empty(t, stateDB.ChangeSet().Storage)
}

func TestStateDBSnapshotRevertsStorageMapReplacement(t *testing.T) {
	addr := testAddress(0xeb)
	key := testHash(0x01)
	otherKey := testHash(0x02)
	original := testHash(0x03)
	replacement := testHash(0x04)

	state := NewMemoryState()
	state.SetState(addr, key, original)
	stateDB := newNativeStateDB(state)
	require.Equal(t, original, stateDB.GetState(addr, key))
	snapshot := stateDB.Snapshot()

	stateDB.SetStorage(addr, map[common.Hash]common.Hash{otherKey: replacement})
	require.Equal(t, common.Hash{}, stateDB.GetState(addr, key))
	require.Equal(t, replacement, stateDB.GetState(addr, otherKey))

	stateDB.RevertToSnapshot(snapshot)
	require.Equal(t, original, stateDB.GetState(addr, key))
	require.Equal(t, common.Hash{}, stateDB.GetState(addr, otherKey))
	require.False(t, stateDB.account(addr).StorageCleared)
}

func TestStateDBCopyRevertsIncrementalStorageJournal(t *testing.T) {
	addr := testAddress(0xec)
	key := testHash(0x01)
	otherKey := testHash(0x02)
	original := testHash(0x03)
	first := testHash(0x04)
	replacement := testHash(0x05)
	second := testHash(0x06)

	state := NewMemoryState()
	state.SetState(addr, key, original)
	stateDB := newNativeStateDB(state)
	require.Equal(t, original, stateDB.GetState(addr, key))
	snapshot := stateDB.Snapshot()
	stateDB.SetState(addr, key, first)
	stateDB.SetStorage(addr, map[common.Hash]common.Hash{otherKey: replacement})
	stateDB.SetState(addr, otherKey, second)

	copied := stateDB.Copy().(*nativeStateDB)
	copied.RevertToSnapshot(snapshot)

	require.Equal(t, original, copied.GetState(addr, key))
	require.Equal(t, common.Hash{}, copied.GetState(addr, otherKey))
	require.False(t, copied.account(addr).StorageCleared)
	require.Equal(t, common.Hash{}, stateDB.GetState(addr, key))
	require.Equal(t, second, stateDB.GetState(addr, otherKey))
}

func TestStateDBChangeSetPanicsAfterStorageReplacement(t *testing.T) {
	addr := testAddress(0xed)
	stateDB := newNativeStateDB(NewMemoryState())
	stateDB.SetStorage(addr, map[common.Hash]common.Hash{testHash(0x01): testHash(0x02)})

	require.Panics(t, func() { stateDB.ChangeSet() })
}

func TestStateDBGetCodeHashTracksCodelessAccountExistenceReads(t *testing.T) {
	eoa := testAddress(0xbd)
	state := NewMemoryState()
	state.SetBalance(eoa, big.NewInt(1))
	stateDB := newNativeStateDB(state)
	stateDB.enableAccessTracking()

	require.Equal(t, ethtypes.EmptyCodeHash, stateDB.GetCodeHash(eoa))
	readSet, _ := stateDB.takeAccessSets()
	require.Contains(t, readSet, stateAccessKey{kind: stateAccessCode, address: eoa})
	require.Contains(t, readSet, stateAccessKey{kind: stateAccessBalance, address: eoa})
	require.Contains(t, readSet, stateAccessKey{kind: stateAccessNonce, address: eoa})

	writes := newStateAccessIndex()
	writes.addAll(map[stateAccessKey]struct{}{
		{kind: stateAccessBalance, address: eoa}: {},
	})
	validation := occValidationResult{}
	accepted := validateSTMResultAgainstPrefix(&validation, writes, occTxExecution{gasLimit: 1, readSet: readSet}, 0, 10, 0, math.MaxInt)
	require.False(t, accepted)
	require.Equal(t, occFallbackReasonConflict, validation.fallbackReason)
}

func TestValidateSTMConflictMatrix(t *testing.T) {
	addr := testAddress(0xe0)
	otherAddr := testAddress(0xe1)
	slot := testHash(0x01)
	otherSlot := testHash(0x02)
	accesses := []struct {
		name string
		key  stateAccessKey
	}{
		{name: "account", key: stateAccessKey{kind: stateAccessAccount, address: addr}},
		{name: "balance", key: stateAccessKey{kind: stateAccessBalance, address: addr}},
		{name: "nonce", key: stateAccessKey{kind: stateAccessNonce, address: addr}},
		{name: "code", key: stateAccessKey{kind: stateAccessCode, address: addr}},
		{name: "storage_same_slot", key: stateAccessKey{kind: stateAccessStorage, address: addr, slot: slot}},
		{name: "storage_other_slot", key: stateAccessKey{kind: stateAccessStorage, address: addr, slot: otherSlot}},
		{name: "account_other_address", key: stateAccessKey{kind: stateAccessAccount, address: otherAddr}},
		{name: "balance_other_address", key: stateAccessKey{kind: stateAccessBalance, address: otherAddr}},
		{name: "nonce_other_address", key: stateAccessKey{kind: stateAccessNonce, address: otherAddr}},
		{name: "code_other_address", key: stateAccessKey{kind: stateAccessCode, address: otherAddr}},
		{name: "storage_other_address", key: stateAccessKey{kind: stateAccessStorage, address: otherAddr, slot: slot}},
	}
	priorWrites := []struct {
		name          string
		add           func(*stateAccessIndex)
		wantConflicts func(stateAccessKey) bool
	}{
		{
			name: "account_write",
			add: func(writes *stateAccessIndex) {
				writes.addAllAt(0, map[stateAccessKey]struct{}{
					{kind: stateAccessAccount, address: addr}: {},
				})
			},
			wantConflicts: func(key stateAccessKey) bool {
				return key.address == addr
			},
		},
		{
			name: "balance_write",
			add: func(writes *stateAccessIndex) {
				writes.addAllAt(0, map[stateAccessKey]struct{}{
					{kind: stateAccessBalance, address: addr}: {},
				})
			},
			wantConflicts: func(key stateAccessKey) bool {
				return key.address == addr && (key.kind == stateAccessAccount || key.kind == stateAccessBalance)
			},
		},
		{
			name: "nonce_write",
			add: func(writes *stateAccessIndex) {
				writes.addAllAt(0, map[stateAccessKey]struct{}{
					{kind: stateAccessNonce, address: addr}: {},
				})
			},
			wantConflicts: func(key stateAccessKey) bool {
				return key.address == addr && (key.kind == stateAccessAccount || key.kind == stateAccessNonce)
			},
		},
		{
			name: "code_write",
			add: func(writes *stateAccessIndex) {
				writes.addAllAt(0, map[stateAccessKey]struct{}{
					{kind: stateAccessCode, address: addr}: {},
				})
			},
			wantConflicts: func(key stateAccessKey) bool {
				return key.address == addr && (key.kind == stateAccessAccount || key.kind == stateAccessCode)
			},
		},
		{
			name: "storage_write",
			add: func(writes *stateAccessIndex) {
				writes.addAllAt(0, map[stateAccessKey]struct{}{
					{kind: stateAccessStorage, address: addr, slot: slot}: {},
				})
			},
			wantConflicts: func(key stateAccessKey) bool {
				return key.address == addr && key.kind == stateAccessStorage && key.slot == slot
			},
		},
		{
			name: "commutative_balance_delta",
			add: func(writes *stateAccessIndex) {
				writes.addCommutativeBalanceDeltasAt(0, map[common.Address]*big.Int{
					addr: big.NewInt(1),
				})
			},
			wantConflicts: func(key stateAccessKey) bool {
				return key.address == addr && (key.kind == stateAccessAccount || key.kind == stateAccessBalance)
			},
		},
	}
	validate := func(t *testing.T, prior func(*stateAccessIndex), access string, key stateAccessKey) (bool, occValidationResult) {
		t.Helper()
		writes := newStateAccessIndex()
		prior(writes)
		result := occTxExecution{gasLimit: 1, gasUsed: 1}
		switch access {
		case "read":
			result.readSet = map[stateAccessKey]struct{}{key: {}}
		case "write":
			result.writeSet = map[stateAccessKey]struct{}{key: {}}
		default:
			t.Fatalf("unknown access mode %q", access)
		}
		validation := occValidationResult{}
		accepted := validateSTMResultAgainstPrefix(&validation, writes, result, 0, 10, 0, math.MaxInt)
		return accepted, validation
	}

	for _, prior := range priorWrites {
		for _, current := range accesses {
			for _, access := range []string{"read", "write"} {
				t.Run(prior.name+"/"+access+"/"+current.name, func(t *testing.T) {
					accepted, validation := validate(t, prior.add, access, current.key)
					if !prior.wantConflicts(current.key) {
						require.True(t, accepted)
						require.Empty(t, validation.fallbackReason)
						require.Zero(t, validation.conflictCount)
						return
					}
					require.False(t, accepted)
					require.Equal(t, occFallbackReasonConflict, validation.fallbackReason)
					require.Equal(t, uint64(1), validation.conflictCount)
					require.Equal(t, uint64(1), validation.conflicts[occConflictAggregationKey{
						access:  access,
						kind:    current.key.kind,
						address: current.key.address,
						slot:    current.key.slot,
					}])
				})
			}
		}
	}
}

func TestValidateSTMConflictSourcePrefix(t *testing.T) {
	addr := testAddress(0xe2)
	key := stateAccessKey{kind: stateAccessBalance, address: addr}
	validate := func(t *testing.T, add func(*stateAccessIndex), sourcePrefix int) (bool, occValidationResult) {
		t.Helper()
		writes := newStateAccessIndex()
		add(writes)
		validation := occValidationResult{}
		accepted := validateSTMResultAgainstPrefix(&validation, writes, occTxExecution{
			readSet:  map[stateAccessKey]struct{}{key: {}},
			gasLimit: 1,
			gasUsed:  1,
		}, 0, 10, sourcePrefix, math.MaxInt)
		return accepted, validation
	}
	cases := []struct {
		name         string
		add          func(*stateAccessIndex)
		sourcePrefix int
		wantConflict bool
	}{
		{
			name: "normal_write_before_source_prefix",
			add: func(writes *stateAccessIndex) {
				writes.addAllAt(0, map[stateAccessKey]struct{}{key: {}})
			},
			sourcePrefix: 1,
		},
		{
			name: "normal_write_at_source_prefix",
			add: func(writes *stateAccessIndex) {
				writes.addAllAt(1, map[stateAccessKey]struct{}{key: {}})
			},
			sourcePrefix: 1,
			wantConflict: true,
		},
		{
			name: "commutative_delta_before_source_prefix",
			add: func(writes *stateAccessIndex) {
				writes.addCommutativeBalanceDeltasAt(0, map[common.Address]*big.Int{addr: big.NewInt(1)})
			},
			sourcePrefix: 1,
		},
		{
			name: "commutative_delta_at_source_prefix",
			add: func(writes *stateAccessIndex) {
				writes.addCommutativeBalanceDeltasAt(1, map[common.Address]*big.Int{addr: big.NewInt(1)})
			},
			sourcePrefix: 1,
			wantConflict: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			accepted, validation := validate(t, tc.add, tc.sourcePrefix)
			if !tc.wantConflict {
				require.True(t, accepted)
				require.Zero(t, validation.conflictCount)
				return
			}
			require.False(t, accepted)
			require.Equal(t, occFallbackReasonConflict, validation.fallbackReason)
			require.Equal(t, uint64(1), validation.conflictCount)
		})
	}
}

func TestNeedsSTMRerunReturnsGasLimitErrorAfterValidatedPrefix(t *testing.T) {
	result := occTxExecution{gasLimit: 90_000, gasUsed: 21_000}
	validation := occValidationResult{}

	rerun, err := needsSTMRerun(&validation, newStateAccessIndex(), result, 21_000, 100_000, 1, 1, 1)

	require.False(t, rerun)
	require.ErrorIs(t, err, core.ErrGasLimitReached)
	require.Equal(t, occFallbackReasonGasLimit, validation.fallbackReason)
}

func TestNeedsSTMRerunQueuesGasLimitRerunBeforeValidatedPrefix(t *testing.T) {
	result := occTxExecution{gasLimit: 90_000, gasUsed: 21_000}
	validation := occValidationResult{}

	rerun, err := needsSTMRerun(&validation, newStateAccessIndex(), result, 21_000, 100_000, 0, 1, 1)

	require.NoError(t, err)
	require.True(t, rerun)
	require.Equal(t, occFallbackReasonGasLimit, validation.fallbackReason)
}

func TestExecutorOCCHotRecipientChainDoesNotExhaustIncarnations(t *testing.T) {
	chainID := big.NewInt(testChainID)
	txCount := occMaxTxIncarnations + 1
	recipient := testAddress(0xce)
	rawTxs := make([]abevm.RawTx, 0, txCount)
	state := NewMemoryState()

	for i := 0; i < txCount; i++ {
		key, err := crypto.GenerateKey()
		require.NoError(t, err)
		sender := crypto.PubkeyToAddress(key.PublicKey)
		state.SetBalance(sender, big.NewInt(1_000_000))
		rawTxs = append(rawTxs, signLegacyTxWithGasPrice(t, key, chainID, 0, &recipient, big.NewInt(1), nil, 100_000, big.NewInt(0)))
	}

	result, err := NewExecutor(Config{MinGasPrice: big.NewInt(0), OCCWorkers: 4}, withTestState(state)).ExecuteBlock(t.Context(), BlockRequest{
		Context: blockContext(chainID),
		Txs:     rawTxs,
	})
	require.NoError(t, err)
	require.True(t, result.OCCStats.Attempted)
	require.False(t, result.OCCStats.Fallback)
	require.Empty(t, result.OCCStats.FallbackReason)
	require.Equal(t, uint64(txCount-1), result.OCCStats.RerunCount)
	require.Equal(t, uint64(2*txCount-1), result.OCCStats.ValidationCount)

	state.ApplyChangeSet(result.ChangeSet)
	require.Equal(t, big.NewInt(int64(txCount)), state.GetBalance(recipient))
}

func TestExecutorOCCSameSenderChainDoesNotExhaustIncarnations(t *testing.T) {
	chainID := big.NewInt(testChainID)
	txCount := occMaxTxIncarnations + 5
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	state := NewMemoryState()
	state.SetBalance(sender, big.NewInt(1_000_000))
	rawTxs := make([]abevm.RawTx, 0, txCount)
	for i := range txCount {
		recipient := common.BigToAddress(big.NewInt(int64(50_000 + i)))
		rawTxs = append(rawTxs, signLegacyTxWithGasPrice(
			t,
			key,
			chainID,
			uint64(i), //nolint:gosec // bounded by the test transaction count.
			&recipient,
			big.NewInt(1),
			nil,
			100_000,
			big.NewInt(0),
		))
	}

	result, err := NewExecutor(
		Config{MinGasPrice: big.NewInt(0), OCCWorkers: 4},
		withTestState(state),
	).ExecuteBlock(t.Context(), BlockRequest{
		Context: blockContext(chainID),
		Txs:     rawTxs,
	})

	require.NoError(t, err)
	require.True(t, result.OCCStats.Attempted)
	require.False(t, result.OCCStats.Fallback)
	require.Equal(t, uint64(txCount-1), result.OCCStats.RerunCount)
	require.Equal(t, uint64(2*txCount-1), result.OCCStats.ValidationCount)
	state.ApplyChangeSet(result.ChangeSet)
	require.Equal(t, uint64(txCount), state.GetNonce(sender))
}

func TestNewSTMRerunTaskEnforcesPerTransactionIncarnationLimit(t *testing.T) {
	validation := occValidationResult{}
	_, err := newSTMRerunTask(
		&validation,
		occTxExecution{incarnation: occMaxTxIncarnations - 1},
		3,
		3,
		NewMemoryState(),
		100_000,
	)

	require.ErrorIs(t, err, errOCCMaxIncarnation)
	require.Equal(t, occFallbackReasonMaxIncarnation, validation.fallbackReason)
	require.Zero(t, validation.rerunCount)
}

func TestFinaliseClearsRefund(t *testing.T) {
	stateDB := newNativeStateDB(NewMemoryState())
	stateDB.AddRefund(12)

	stateDB.Finalise(params.Rules{IsEIP158: true})

	require.Zero(t, stateDB.GetRefund())
}

func TestExecutorCustomPrecompilePlaceholder(t *testing.T) {
	chainID := big.NewInt(testChainID)
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	customAddr := common.HexToAddress("0x0000000000000000000000000000000000001001")

	state := NewMemoryState()
	state.SetBalance(sender, big.NewInt(testFundedBalanceWei))

	rawTx := signLegacyTx(t, key, chainID, 0, &customAddr, big.NewInt(0), []byte{0x01})
	executor := NewExecutor(Config{
		CustomPrecompiles: staticPrecompileRegistry{addr: customAddr},
	}, withTestState(state))

	result, err := executor.ExecuteBlock(t.Context(), BlockRequest{
		Context: blockContext(chainID),
		Txs:     []abevm.RawTx{rawTx},
	})

	require.NoError(t, err)
	require.Len(t, result.Txs, 1)
	require.Len(t, result.Receipts, 1)
	require.Equal(t, ethtypes.ReceiptStatusFailed, result.Txs[0].Status)
	require.True(t, errors.Is(result.Txs[0].Err, precompiles.ErrCustomPrecompilesOpen))
}

func signLegacyTx(t testing.TB, key *ecdsa.PrivateKey, chainID *big.Int, nonce uint64, to *common.Address, value *big.Int, data []byte) []byte {
	t.Helper()
	return signLegacyTxWithGas(t, key, chainID, nonce, to, value, data, 100_000)
}

func signLegacyTxWithGas(t testing.TB, key *ecdsa.PrivateKey, chainID *big.Int, nonce uint64, to *common.Address, value *big.Int, data []byte, gas uint64) []byte {
	t.Helper()
	return signLegacyTxWithGasPrice(t, key, chainID, nonce, to, value, data, gas, big.NewInt(testGasPriceWei))
}

func signLegacyTxWithGasPrice(t testing.TB, key *ecdsa.PrivateKey, chainID *big.Int, nonce uint64, to *common.Address, value *big.Int, data []byte, gas uint64, gasPrice *big.Int) []byte {
	t.Helper()
	tx := ethtypes.NewTx(&ethtypes.LegacyTx{
		Nonce:    nonce,
		GasPrice: new(big.Int).Set(gasPrice),
		Gas:      gas,
		To:       to,
		Value:    value,
		Data:     data,
	})
	signed, err := ethtypes.SignTx(tx, ethtypes.LatestSignerForChainID(chainID), key)
	require.NoError(t, err)
	raw, err := signed.MarshalBinary()
	require.NoError(t, err)
	return raw
}

func legacyTxWithSignatureValues(t *testing.T, nonce uint64, to *common.Address, value *big.Int, data []byte, gas uint64, gasPrice *big.Int, v *big.Int, r *big.Int, s *big.Int) []byte {
	t.Helper()
	tx := ethtypes.NewTx(&ethtypes.LegacyTx{
		Nonce:    nonce,
		GasPrice: new(big.Int).Set(gasPrice),
		Gas:      gas,
		To:       to,
		Value:    value,
		Data:     data,
		V:        new(big.Int).Set(v),
		R:        new(big.Int).Set(r),
		S:        new(big.Int).Set(s),
	})
	raw, err := tx.MarshalBinary()
	require.NoError(t, err)
	return raw
}

func decodeTx(t *testing.T, raw []byte) *ethtypes.Transaction {
	t.Helper()
	var tx ethtypes.Transaction
	require.NoError(t, tx.UnmarshalBinary(raw))
	return &tx
}

func signDynamicFeeTx(t *testing.T, key *ecdsa.PrivateKey, chainID *big.Int, nonce uint64, to *common.Address, value *big.Int, data []byte) []byte {
	t.Helper()
	return signDynamicFeeTxWithFees(
		t,
		key,
		chainID,
		nonce,
		to,
		value,
		data,
		big.NewInt(testGasPriceWei),
		big.NewInt(testGasPriceWei),
		100_000,
	)
}

func signDynamicFeeTxWithFees(t *testing.T, key *ecdsa.PrivateKey, chainID *big.Int, nonce uint64, to *common.Address, value *big.Int, data []byte, gasTipCap *big.Int, gasFeeCap *big.Int, gas uint64) []byte {
	t.Helper()
	tx := ethtypes.NewTx(&ethtypes.DynamicFeeTx{
		ChainID:   chainID,
		Nonce:     nonce,
		GasTipCap: new(big.Int).Set(gasTipCap),
		GasFeeCap: new(big.Int).Set(gasFeeCap),
		Gas:       gas,
		To:        to,
		Value:     value,
		Data:      data,
	})
	signed, err := ethtypes.SignTx(tx, ethtypes.LatestSignerForChainID(chainID), key)
	require.NoError(t, err)
	raw, err := signed.MarshalBinary()
	require.NoError(t, err)
	return raw
}

func signBlobTxWithFees(
	t *testing.T,
	key *ecdsa.PrivateKey,
	chainID *big.Int,
	nonce uint64,
	to common.Address,
	value *big.Int,
	data []byte,
	gasTipCap *big.Int,
	gasFeeCap *big.Int,
	blobFeeCap *big.Int,
	gas uint64,
	blobHashes []common.Hash,
) []byte {
	t.Helper()
	tx := ethtypes.NewTx(&ethtypes.BlobTx{
		ChainID:    uint256.MustFromBig(chainID),
		Nonce:      nonce,
		GasTipCap:  uint256.MustFromBig(gasTipCap),
		GasFeeCap:  uint256.MustFromBig(gasFeeCap),
		Gas:        gas,
		To:         to,
		Value:      uint256.MustFromBig(value),
		Data:       data,
		BlobFeeCap: uint256.MustFromBig(blobFeeCap),
		BlobHashes: append([]common.Hash(nil), blobHashes...),
	})
	signed, err := ethtypes.SignTx(tx, ethtypes.LatestSignerForChainID(chainID), key)
	require.NoError(t, err)
	raw, err := signed.MarshalBinary()
	require.NoError(t, err)
	return raw
}

func blockContext(chainID *big.Int) BlockContext {
	return BlockContext{
		Number:      1,
		UnixNano:    1_000_000_000,
		GasLimit:    30_000_000,
		ChainID:     tmutils.Some(tmutils.OrPanic1(abevm.ChainIDFromBig(chainID))),
		BaseFee:     big.NewInt(0),
		BlobBaseFee: big.NewInt(0),
		Coinbase:    common.HexToAddress("0x00000000000000000000000000000000000000cb"),
	}
}

func selfDestructCode(beneficiary common.Address) []byte {
	code := append([]byte{0x73}, beneficiary.Bytes()...)
	return append(code, 0xff)
}

func log0Code() []byte {
	return []byte{0x60, 0x00, 0x60, 0x00, 0xa0, 0x00}
}

func storeCode(key, value common.Hash) []byte {
	code := append([]byte{0x7f}, value.Bytes()...)
	code = append(code, 0x7f)
	code = append(code, key.Bytes()...)
	return append(code, 0x55, 0x00)
}

func balanceStoreCode(addr common.Address, key common.Hash) []byte {
	code := append([]byte{0x73}, addr.Bytes()...)
	code = append(code, 0x31, 0x7f)
	code = append(code, key.Bytes()...)
	return append(code, 0x55, 0x00)
}

func initCode(runtime []byte) []byte {
	if len(runtime) > 255 {
		panic("test runtime too large")
	}
	runtimeLen := byte(len(runtime)) //nolint:gosec // bounded by the check above.
	code := []byte{
		0x60, runtimeLen,
		0x60, 0x0c,
		0x60, 0x00,
		0x39,
		0x60, runtimeLen,
		0x60, 0x00,
		0xf3,
	}
	return append(code, runtime...)
}

func testAddress(suffix byte) common.Address {
	return common.BytesToAddress([]byte{suffix})
}

func testHash(suffix byte) common.Hash {
	return common.BytesToHash([]byte{suffix})
}

type staticPrecompileRegistry struct {
	addr common.Address
}

func (r staticPrecompileRegistry) Get(addr common.Address) (precompiles.Contract, bool) {
	return nil, addr == r.addr
}

func (r staticPrecompileRegistry) Addresses() []common.Address {
	return []common.Address{r.addr}
}

func (staticPrecompileRegistry) BeginBlockers() []common.Address {
	return nil
}

func (staticPrecompileRegistry) EndBlockers() []common.Address {
	return nil
}

func TestBlockContextChainIDFallback(t *testing.T) {
	for _, tc := range []struct {
		name       string
		configured *big.Int
		override   tmutils.Option[abevm.ChainID]
		want       uint64
	}{
		{name: "configured", configured: big.NewInt(1329), want: 1329},
		{name: "default", want: 1},
		{name: "explicit zero", configured: big.NewInt(1329), override: tmutils.Some(abevm.ChainID(0))},
		{name: "maximum override", configured: big.NewInt(1329), override: tmutils.Some(abevm.ChainID(math.MaxUint64)), want: math.MaxUint64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := *DefaultChainConfig()
			cfg.ChainID = tc.configured
			executor := Executor{cfg: Config{ChainConfig: &cfg}}
			block := blockContext(big.NewInt(testChainID))
			block.ChainID = tc.override
			resolved := executor.chainConfig(block)
			require.NoError(t, validateBlockContext(resolved, block))
			require.Equal(t, tc.want, resolved.ChainID.Uint64())
			if tc.configured != nil {
				require.NotSame(t, tc.configured, resolved.ChainID)
			}
		})
	}
	cfg := *DefaultChainConfig()
	cfg.ChainID = new(big.Int).Lsh(big.NewInt(1), 64)
	executor := Executor{cfg: Config{ChainConfig: &cfg}}
	block := blockContext(big.NewInt(testChainID))
	block.ChainID = tmutils.None[abevm.ChainID]()
	require.Error(t, validateBlockContext(executor.chainConfig(block), block))
}
