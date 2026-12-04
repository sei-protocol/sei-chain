package evmrpc_test

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"sync"
	"testing"
	"time"

	tmutils "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"

	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/filters"
	"github.com/sei-protocol/sei-chain/app"
	"github.com/sei-protocol/sei-chain/evmrpc"
	"github.com/sei-protocol/sei-chain/sei-cosmos/client"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/logfilter"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	abci "github.com/sei-protocol/sei-chain/sei-tendermint/abci/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/bytes"
	"github.com/sei-protocol/sei-chain/sei-tendermint/rpc/coretypes"
	tmtypes "github.com/sei-protocol/sei-chain/sei-tendermint/types"
	testkeeper "github.com/sei-protocol/sei-chain/testutil/keeper"
	evmkeeper "github.com/sei-protocol/sei-chain/x/evm/keeper"
	"github.com/sei-protocol/sei-chain/x/evm/types"
	"github.com/sei-protocol/sei-chain/x/evm/types/ethtx"
	"github.com/stretchr/testify/require"
)

const (
	rangeCapTestHeight = int64(42)
	rangeCapBlockHash  = "cacacacacacacacacacacacacacacacacacacacacacacacacacacacacacaca"
)

// rangeCapReceiptStore simulates a litt-style range-query backend: FilterLogs
// returns preconfigured candidate logs (optionally over-counting tag-index
// matches) while GetReceipt serves canonical receipts for normalization.
type rangeCapReceiptStore struct {
	mu         sync.Mutex
	receipts   map[common.Hash]*types.Receipt
	candidates []*ethtypes.Log
	latest     int64
	earliest   int64
	// windowCalls records the (fromBlock, toBlock) bounds of every FilterLogs
	// call, so tests can assert how tryFilterLogsRange split a range into
	// rangeQueryWindowBlocks-sized windows.
	windowCalls [][2]uint64
	// onFilterLogs, if set, runs at the start of each FilterLogs call
	// (after recording the window), letting a test cancel the caller's
	// context mid-scan to exercise the between-windows ctx.Err() check.
	onFilterLogs func(callIndex int)
}

func newRangeCapReceiptStore() *rangeCapReceiptStore {
	return &rangeCapReceiptStore{
		receipts: make(map[common.Hash]*types.Receipt),
		latest:   rangeCapTestHeight,
		earliest: 1,
	}
}

func (s *rangeCapReceiptStore) LatestVersion() int64   { return s.latest }
func (s *rangeCapReceiptStore) EarliestVersion() int64 { return s.earliest }

func (s *rangeCapReceiptStore) SetLatestVersion(version int64) error {
	s.latest = version
	return nil
}

func (s *rangeCapReceiptStore) SetEarliestVersion(version int64) error {
	s.earliest = version
	return nil
}

func (s *rangeCapReceiptStore) GetReceipt(_ sdk.Context, txHash common.Hash) (*types.Receipt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rcpt, ok := s.receipts[txHash]
	if !ok {
		return nil, receiptdb.ErrNotFound
	}
	return rcpt, nil
}

func (s *rangeCapReceiptStore) GetReceiptFromStore(ctx sdk.Context, txHash common.Hash) (*types.Receipt, error) {
	return s.GetReceipt(ctx, txHash)
}

func (s *rangeCapReceiptStore) Flush() error { return nil }

func (s *rangeCapReceiptStore) SetReceipts(_ sdk.Context, records []receipttypes.ReceiptRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, record := range records {
		s.receipts[record.TxHash] = record.Receipt
	}
	return nil
}

func (s *rangeCapReceiptStore) GetBlockStats(sdk.Context, uint64) (receipttypes.BlockStats, error) {
	return receipttypes.BlockStats{}, receiptdb.ErrBlockStatsNotSupported
}

func (s *rangeCapReceiptStore) FilterLogs(_ sdk.Context, fromBlock, toBlock uint64, crit filters.FilterCriteria, budget *logfilter.LogBudget) ([]*ethtypes.Log, error) {
	s.mu.Lock()
	candidates := append([]*ethtypes.Log(nil), s.candidates...)
	s.windowCalls = append(s.windowCalls, [2]uint64{fromBlock, toBlock})
	callIndex := len(s.windowCalls) - 1
	onFilterLogs := s.onFilterLogs
	s.mu.Unlock()

	if onFilterLogs != nil {
		onFilterLogs(callIndex)
	}

	out := make([]*ethtypes.Log, 0, len(candidates))
	for _, lg := range candidates {
		if lg.BlockNumber < fromBlock || lg.BlockNumber > toBlock {
			continue
		}
		if len(crit.Addresses) > 0 || len(crit.Topics) > 0 {
			if !evmrpc.MatchesCriteriaForTest(lg, crit) {
				continue
			}
		}
		if budget != nil {
			if err := budget.Reserve(lg); err != nil {
				return nil, err
			}
		}
		out = append(out, lg)
	}
	return out, nil
}

func (s *rangeCapReceiptStore) GetBlockReceipts(uint64) (tmutils.Option[[]receipttypes.ReceiptRecord], error) {
	return tmutils.None[[]receipttypes.ReceiptRecord](), receiptdb.ErrRangeQueryNotSupported
}

func (s *rangeCapReceiptStore) Close() error { return nil }

func (s *rangeCapReceiptStore) Name() string                    { return "range-cap-receipts" }
func (s *rangeCapReceiptStore) PruneHistory(uint64) error       { return nil }
func (s *rangeCapReceiptStore) PruneSnapshots(uint64) error     { return nil }
func (s *rangeCapReceiptStore) ExternalPruning() bool           { return false }
func (s *rangeCapReceiptStore) GetRollbackFloor(uint64) uint64  { return 0 }
func (s *rangeCapReceiptStore) GetLatestBlock() (uint64, error) { return 0, nil }

func (s *rangeCapReceiptStore) setCandidates(candidates []*ethtypes.Log) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.candidates = candidates
}

func (s *rangeCapReceiptStore) getWindowCalls() [][2]uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][2]uint64(nil), s.windowCalls...)
}

type rangeCapTMClient struct {
	client.LocalClient
	block *coretypes.ResultBlock
}

func (*rangeCapTMClient) GenesisInitialHeight() int64 { return 1 }

func (c *rangeCapTMClient) EvmNextPendingNonce(common.Address) uint64 { return 0 }

func (c *rangeCapTMClient) EvmTxByHash(common.Hash) (tmtypes.Tx, bool) { return nil, false }

func (c *rangeCapTMClient) Block(_ context.Context, _ *int64) (*coretypes.ResultBlock, error) {
	return c.block, nil
}

func (c *rangeCapTMClient) BlockResults(_ context.Context, _ *int64) (*coretypes.ResultBlockResults, error) {
	txResults := make([]*abci.ExecTxResult, len(c.block.Block.Txs))
	for i := range txResults {
		txResults[i] = &abci.ExecTxResult{}
	}
	return &coretypes.ResultBlockResults{
		Height:     c.block.Block.Height,
		TxsResults: txResults,
	}, nil
}

func (c *rangeCapTMClient) Status(_ context.Context) (*coretypes.ResultStatus, error) {
	return &coretypes.ResultStatus{
		SyncInfo: coretypes.SyncInfo{
			LatestBlockHeight:   c.block.Block.Height,
			EarliestBlockHeight: 1,
		},
	}, nil
}

type rangeCapFixture struct {
	fetcher  *evmrpc.LogFetcher
	keeper   *evmkeeper.Keeper
	store    *rangeCapReceiptStore
	sdkCtx   sdk.Context
	ctx      context.Context
	match    common.Address
	ethTx    *ethtypes.Transaction
	blockNum uint64
}

func setupRangeCapFixture(t *testing.T, receiptLogCount int, candidates []*ethtypes.Log, filterCfg evmrpc.FilterConfigTest) *rangeCapFixture {
	t.Helper()

	testApp := app.Setup(t, false, false, false)
	txConfig := testApp.GetTxConfig()
	sdkCtx := testApp.GetContextForDeliverTx([]byte{}).
		WithBlockHeight(rangeCapTestHeight).
		WithBlockTime(time.Unix(1700000000, 0)).
		WithClosestUpgradeName("v6.0.0")

	_, toAddr := testkeeper.MockAddressPair()
	gp := sdk.NewInt(1)
	amt := sdk.NewInt(1)
	builder := txConfig.NewTxBuilder()
	msg, err := types.NewMsgEVMTransaction(&ethtx.LegacyTx{
		Nonce:    0,
		GasPrice: &gp,
		GasLimit: 21000,
		To:       toAddr.Hex(),
		Amount:   &amt,
	})
	require.NoError(t, err)
	require.NoError(t, builder.SetMsgs(msg))
	txBz, err := txConfig.TxEncoder()(builder.GetTx())
	require.NoError(t, err)

	ethTx, _ := msg.AsTransaction()
	require.NotNil(t, ethTx)

	matchAddr := common.HexToAddress(LogCapAddr)
	topic := common.HexToHash(LogCapBlockHash)
	receiptLogs, ethLogs := buildRangeCapLogs(receiptLogCount, matchAddr, topic)
	bloom := ethtypes.CreateBloom(&ethtypes.Receipt{Logs: ethLogs})

	store := newRangeCapReceiptStore()
	store.setCandidates(candidates)
	testApp.EvmKeeper.SetReceiptStoreForTesting(store)
	require.NoError(t, testApp.EvmKeeper.MockReceipt(sdkCtx, ethTx.Hash(), &types.Receipt{
		BlockNumber:       uint64(rangeCapTestHeight),
		TransactionIndex:  0,
		TxHashHex:         ethTx.Hash().Hex(),
		LogsBloom:         bloom[:],
		Logs:              receiptLogs,
		GasUsed:           21000,
		EffectiveGasPrice: 100,
	}))

	blockHashBytes, err := hex.DecodeString(rangeCapBlockHash)
	require.NoError(t, err)
	block := &coretypes.ResultBlock{
		BlockID: tmtypes.BlockID{Hash: bytes.HexBytes(blockHashBytes)},
		Block: &tmtypes.Block{
			Header: tmtypes.Header{
				ChainID: "test",
				Height:  rangeCapTestHeight,
				Time:    time.Unix(1700000000, 0),
			},
			Data:       tmtypes.Data{Txs: []tmtypes.Tx{txBz}},
			LastCommit: &tmtypes.Commit{Height: rangeCapTestHeight - 1},
		},
	}

	tmClient := &rangeCapTMClient{block: block}
	ctxProvider := func(height int64) sdk.Context {
		if height == evmrpc.LatestCtxHeight {
			return sdkCtx
		}
		return sdkCtx.WithBlockHeight(height)
	}
	watermarks := evmrpc.NewWatermarkManager(tmClient, ctxProvider, nil, store)
	fetcher := evmrpc.NewLogFetcherForTest(evmrpc.LogFetcherTestDeps{
		TmClient:         tmClient,
		K:                &testApp.EvmKeeper,
		TxConfigProvider: func(int64) client.TxConfig { return txConfig },
		CtxProvider:      ctxProvider,
		FilterConfig:     evmrpc.NewFilterConfigForTest(filterCfg),
		Watermarks:       watermarks,
	})

	return &rangeCapFixture{
		fetcher:  fetcher,
		keeper:   &testApp.EvmKeeper,
		store:    store,
		sdkCtx:   sdkCtx,
		ctx:      context.Background(),
		match:    matchAddr,
		ethTx:    ethTx,
		blockNum: uint64(rangeCapTestHeight),
	}
}

func buildRangeCapLogs(count int, addr common.Address, topic common.Hash) ([]*types.Log, []*ethtypes.Log) {
	receiptLogs := make([]*types.Log, 0, count)
	ethLogs := make([]*ethtypes.Log, 0, count)
	for i := 0; i < count; i++ {
		receiptLogs = append(receiptLogs, &types.Log{
			Address: addr.Hex(),
			Topics:  []string{topic.Hex()},
		})
		ethLogs = append(ethLogs, &ethtypes.Log{
			Address: addr,
			Topics:  []common.Hash{topic},
		})
	}
	return receiptLogs, ethLogs
}

func buildRangeCapCandidates(count int, blockNum uint64, addr common.Address, topic common.Hash, data []byte) []*ethtypes.Log {
	out := make([]*ethtypes.Log, 0, count)
	for i := 0; i < count; i++ {
		out = append(out, &ethtypes.Log{
			Address:     addr,
			Topics:      []common.Hash{topic},
			Data:        data,
			BlockNumber: blockNum,
		})
	}
	return out
}

func rangeCapCriteria(match common.Address) filters.FilterCriteria {
	return filters.FilterCriteria{Addresses: []common.Address{match}}
}

func rangeCapBlockCriteria(match common.Address) filters.FilterCriteria {
	return filters.FilterCriteria{
		FromBlock: big.NewInt(rangeCapTestHeight),
		ToBlock:   big.NewInt(rangeCapTestHeight),
		Addresses: []common.Address{match},
	}
}

func TestTryFilterLogsRangeCountCap(t *testing.T) {
	t.Parallel()

	match := common.HexToAddress(LogCapAddr)
	topic := common.HexToHash(LogCapBlockHash)
	candidates := buildRangeCapCandidates(20, uint64(rangeCapTestHeight), match, topic, nil)
	fixture := setupRangeCapFixture(t, 11, candidates, evmrpc.FilterConfigTest{
		MaxLog:   10,
		MaxBlock: evmrpc.DefaultMaxBlockRange,
	})

	logs, err := fixture.fetcher.TryFilterLogsRangeForTest(
		fixture.ctx,
		fixture.blockNum,
		fixture.blockNum,
		rangeCapCriteria(fixture.match),
		10,
	)
	require.Error(t, err)
	require.Nil(t, logs)
	require.True(t, errors.Is(err, logfilter.ErrTooManyLogs))
}

func TestTryFilterLogsRangeSyntheticFalsePositiveGuard(t *testing.T) {
	t.Parallel()

	match := common.HexToAddress(LogCapAddr)
	topic := common.HexToHash(LogCapBlockHash)
	candidates := buildRangeCapCandidates(50, uint64(rangeCapTestHeight), match, topic, nil)
	fixture := setupRangeCapFixture(t, 5, candidates, evmrpc.FilterConfigTest{
		MaxLog:   10,
		MaxBlock: evmrpc.DefaultMaxBlockRange,
	})

	logs, err := fixture.fetcher.TryFilterLogsRangeForTest(
		fixture.ctx,
		fixture.blockNum,
		fixture.blockNum,
		rangeCapCriteria(fixture.match),
		10,
	)
	require.NoError(t, err)
	require.Len(t, logs, 5)
	for i, lg := range logs {
		require.Equal(t, fixture.blockNum, lg.BlockNumber)
		require.Equal(t, uint(i), lg.Index)
		require.Equal(t, uint(0), lg.TxIndex)
		require.NotZero(t, lg.BlockHash)
	}
}

func TestTryFilterLogsRangeByteCapAtStore(t *testing.T) {
	t.Parallel()

	match := common.HexToAddress(LogCapAddr)
	topic := common.HexToHash(LogCapBlockHash)
	huge := make([]byte, 128<<10)
	single := buildRangeCapCandidates(1, uint64(rangeCapTestHeight), match, topic, huge)
	maxBytes := logfilter.EstimateLogHeapBytes(single[0]) - 1
	fixture := setupRangeCapFixture(t, 1, single, evmrpc.FilterConfigTest{
		MaxLog:      1000,
		MaxLogBytes: maxBytes,
		MaxBlock:    evmrpc.DefaultMaxBlockRange,
	})

	logs, err := fixture.fetcher.TryFilterLogsRangeForTest(
		fixture.ctx,
		fixture.blockNum,
		fixture.blockNum,
		rangeCapCriteria(fixture.match),
		1000,
	)
	require.Error(t, err)
	require.Nil(t, logs)
	require.True(t, errors.Is(err, logfilter.ErrTooManyLogBytes))
}

func TestTryFilterLogsRangeByteCapAtNormalize(t *testing.T) {
	t.Parallel()

	match := common.HexToAddress(LogCapAddr)
	topic := common.HexToHash(LogCapBlockHash)
	huge := make([]byte, 128<<10)
	receiptLogs, ethLogs := buildRangeCapLogs(3, match, topic)
	for i := range receiptLogs {
		receiptLogs[i].Data = huge
		ethLogs[i].Data = huge
	}
	bloom := ethtypes.CreateBloom(&ethtypes.Receipt{Logs: ethLogs})
	maxBytes := logfilter.EstimateLogHeapBytes(ethLogs[0])*2 + logfilter.EstimateLogHeapBytes(ethLogs[1]) - 1

	candidates := buildRangeCapCandidates(1, uint64(rangeCapTestHeight), match, topic, nil)
	fixture := setupRangeCapFixture(t, 0, candidates, evmrpc.FilterConfigTest{
		MaxLog:      1000,
		MaxLogBytes: maxBytes,
		MaxBlock:    evmrpc.DefaultMaxBlockRange,
	})
	require.NoError(t, fixture.keeper.MockReceipt(
		fixture.sdkCtx,
		fixture.ethTx.Hash(),
		&types.Receipt{
			BlockNumber:       uint64(rangeCapTestHeight),
			TransactionIndex:  0,
			TxHashHex:         fixture.ethTx.Hash().Hex(),
			LogsBloom:         bloom[:],
			Logs:              receiptLogs,
			GasUsed:           21000,
			EffectiveGasPrice: 100,
		},
	))

	logs, err := fixture.fetcher.TryFilterLogsRangeForTest(
		fixture.ctx,
		fixture.blockNum,
		fixture.blockNum,
		rangeCapCriteria(fixture.match),
		1000,
	)
	require.Error(t, err)
	require.Nil(t, logs)
	require.True(t, errors.Is(err, logfilter.ErrTooManyLogBytes))
}

// TestTryFilterLogsRangeWindowsMultiBlockRange verifies tryFilterLogsRange
// walks a range wider than rangeQueryWindowBlocks in successive
// rangeQueryWindowBlocks-sized windows.
func TestTryFilterLogsRangeWindowsMultiBlockRange(t *testing.T) {
	t.Parallel()

	match := common.HexToAddress(LogCapAddr)
	topic := common.HexToHash(LogCapBlockHash)
	// Candidates only exist at rangeCapTestHeight, the last block of the range.
	candidates := buildRangeCapCandidates(20, uint64(rangeCapTestHeight), match, topic, nil)
	fixture := setupRangeCapFixture(t, 5, candidates, evmrpc.FilterConfigTest{
		MaxLog:   10,
		MaxBlock: evmrpc.DefaultMaxBlockRange,
	})

	const window = uint64(evmrpc.RangeQueryWindowBlocksForTest)
	fromBlock := fixture.blockNum - 2*window
	toBlock := fixture.blockNum

	logs, err := fixture.fetcher.TryFilterLogsRangeForTest(
		fixture.ctx,
		fromBlock,
		toBlock,
		rangeCapCriteria(fixture.match),
		10,
	)
	require.NoError(t, err)
	require.Len(t, logs, 5)

	require.Equal(t, [][2]uint64{
		{fromBlock, fromBlock + window - 1},
		{fromBlock + window, fromBlock + 2*window - 1},
		{fromBlock + 2*window, toBlock},
	}, fixture.store.getWindowCalls())
}

// TestTryFilterLogsRangeCancelsBetweenWindows verifies tryFilterLogsRange
// checks ctx.Err() before requesting the next window: canceling the context
// from inside the first window's store.FilterLogs call must stop the walk
// before a second window is ever requested.
func TestTryFilterLogsRangeCancelsBetweenWindows(t *testing.T) {
	t.Parallel()

	match := common.HexToAddress(LogCapAddr)
	topic := common.HexToHash(LogCapBlockHash)
	candidates := buildRangeCapCandidates(20, uint64(rangeCapTestHeight), match, topic, nil)
	fixture := setupRangeCapFixture(t, 5, candidates, evmrpc.FilterConfigTest{
		MaxLog:   10,
		MaxBlock: evmrpc.DefaultMaxBlockRange,
	})

	ctx, cancel := context.WithCancel(context.Background())
	fixture.store.onFilterLogs = func(callIndex int) {
		if callIndex == 0 {
			cancel()
		}
	}

	fromBlock := fixture.blockNum - 8
	toBlock := fixture.blockNum

	logs, err := fixture.fetcher.TryFilterLogsRangeForTest(
		ctx,
		fromBlock,
		toBlock,
		rangeCapCriteria(fixture.match),
		10,
	)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, logs)
	require.Len(t, fixture.store.getWindowCalls(), 1, "only the first window should have been requested before cancellation stopped the walk")
}

func TestGetLogsByFiltersRangePathUsesNormalizeBudget(t *testing.T) {
	t.Parallel()

	match := common.HexToAddress(LogCapAddr)
	topic := common.HexToHash(LogCapBlockHash)
	candidates := buildRangeCapCandidates(30, uint64(rangeCapTestHeight), match, topic, nil)
	fixture := setupRangeCapFixture(t, 5, candidates, evmrpc.FilterConfigTest{
		MaxLog:   10,
		MaxBlock: evmrpc.DefaultMaxBlockRange,
	})

	logs, _, err := fixture.fetcher.GetLogsByFilters(fixture.ctx, rangeCapBlockCriteria(match))
	require.NoError(t, err)
	require.Len(t, logs, 5)
}

// Cap overflow must narrow the window and advance the cursor, not wedge polling filters forever.
func TestPollLogsAdvancesOnOverflow(t *testing.T) {
	t.Parallel()

	match := common.HexToAddress(LogCapAddr)
	topic := common.HexToHash(LogCapBlockHash)
	// All matching candidates sit at the last block of the range; every
	// earlier window is empty and skipped without needing real per-block data.
	candidates := buildRangeCapCandidates(5, uint64(rangeCapTestHeight), match, topic, nil)
	fixture := setupRangeCapFixture(t, 5, candidates, evmrpc.FilterConfigTest{
		MaxLog:   1,
		MaxBlock: evmrpc.DefaultMaxBlockRange,
	})

	crit := filters.FilterCriteria{
		FromBlock: big.NewInt(1),
		Addresses: []common.Address{match},
	}

	// The first poll of a filter with fromBlock 1 starts its cursor at 1.
	logs, cursor, err := fixture.fetcher.PollLogsForTest(fixture.ctx, crit, 1)
	require.NoError(t, err, "backoff must narrow past the overflowing tail instead of erroring")
	require.Empty(t, logs)
	require.Greater(t, cursor, int64(1), "cursor must advance so the next poll doesn't re-scan the same wedged window")
	require.LessOrEqual(t, cursor, rangeCapTestHeight, "the narrowed window must stop short of the overflowing block")

	calls := fixture.store.getWindowCalls()
	var narrowedFrom uint64
	for _, call := range calls {
		if call[1] < uint64(rangeCapTestHeight) {
			narrowedFrom = call[0]
			break
		}
	}
	require.Equal(t, uint64(1), narrowedFrom, "narrowed scan must start at the overflow window begin, not collapse to mid")
}

// Halving must keep the poll cursor as the window start, not collapse to
// [mid, mid] when only the end of the window is narrowed.
func TestPollLogsNarrowsFromTheCursor(t *testing.T) {
	t.Parallel()

	match := common.HexToAddress(LogCapAddr)
	topic := common.HexToHash(LogCapBlockHash)
	candidates := buildRangeCapCandidates(5, uint64(rangeCapTestHeight), match, topic, nil)
	fixture := setupRangeCapFixture(t, 5, candidates, evmrpc.FilterConfigTest{
		MaxLog:   1,
		MaxBlock: evmrpc.DefaultMaxBlockRange,
	})

	crit := filters.FilterCriteria{
		FromBlock: big.NewInt(1),
		Addresses: []common.Address{match},
	}
	// An open-ended filter already polled through block 9: this poll scans [10, 42].
	cursor := int64(10)

	logs, next, err := fixture.fetcher.PollLogsForTest(fixture.ctx, crit, cursor)
	require.NoError(t, err)
	require.Empty(t, logs)
	require.LessOrEqual(t, next, rangeCapTestHeight)

	calls := fixture.store.getWindowCalls()
	var narrowedFrom uint64
	for _, call := range calls {
		if call[1] < uint64(rangeCapTestHeight) {
			narrowedFrom = call[0]
			break
		}
	}
	require.Equal(t, uint64(cursor), narrowedFrom, "narrowed scan must start at the cursor, not collapse to mid")
}

// TestPollLogsPropagatesSingleBlockOverflow proves the backoff does not mask
// a genuine overflow: when even a single block exceeds the cap there is
// nothing left to narrow, and the real error must reach the caller along with
// a cursor past that block.
func TestPollLogsPropagatesSingleBlockOverflow(t *testing.T) {
	t.Parallel()

	match := common.HexToAddress(LogCapAddr)
	topic := common.HexToHash(LogCapBlockHash)
	candidates := buildRangeCapCandidates(5, uint64(rangeCapTestHeight), match, topic, nil)
	fixture := setupRangeCapFixture(t, 5, candidates, evmrpc.FilterConfigTest{
		MaxLog:   1,
		MaxBlock: evmrpc.DefaultMaxBlockRange,
	})

	crit := filters.FilterCriteria{
		FromBlock: big.NewInt(rangeCapTestHeight),
		Addresses: []common.Address{match},
	}

	logs, cursor, err := fixture.fetcher.PollLogsForTest(fixture.ctx, crit, rangeCapTestHeight)
	require.Error(t, err)
	require.Nil(t, logs)
	require.True(t, errors.Is(err, logfilter.ErrTooManyLogs))
	require.ErrorContains(t, err, fmt.Sprintf("block %d", rangeCapTestHeight), "the error must name the skipped block")
	require.Equal(t, rangeCapTestHeight+1, cursor)
}

// A block that alone exceeds the caps fails the poll that reaches it, after the
// polls before it return the blocks that fit, and the next poll continues from
// the block after it instead of failing on it again.
func TestPollLogsSkipsAnOverflowingBlock(t *testing.T) {
	t.Parallel()

	match := common.HexToAddress(LogCapAddr)
	topic := common.HexToHash(LogCapBlockHash)
	overflowing := rangeCapTestHeight - 1
	candidates := buildRangeCapCandidates(5, uint64(overflowing), match, topic, nil)
	fixture := setupRangeCapFixture(t, 5, candidates, evmrpc.FilterConfigTest{
		MaxLog:   1,
		MaxBlock: evmrpc.DefaultMaxBlockRange,
	})

	crit := filters.FilterCriteria{
		FromBlock: big.NewInt(1),
		Addresses: []common.Address{match},
	}

	logs, cursor, err := fixture.fetcher.PollLogsForTest(fixture.ctx, crit, overflowing-1)
	require.NoError(t, err, "the block before the overflowing one fits the caps and must be returned")
	require.Empty(t, logs)
	require.Equal(t, overflowing, cursor)

	logs, cursor, err = fixture.fetcher.PollLogsForTest(fixture.ctx, crit, cursor)
	require.ErrorIs(t, err, logfilter.ErrTooManyLogs)
	require.Nil(t, logs)
	require.Equal(t, overflowing+1, cursor, "a poll failing on the overflowing block must move the cursor past it")

	logs, cursor, err = fixture.fetcher.PollLogsForTest(fixture.ctx, crit, cursor)
	require.NoError(t, err, "the poll after the overflowing block must not fail on it again")
	require.Empty(t, logs)
	require.Equal(t, rangeCapTestHeight+1, cursor)
}

// setupAdjacentOverflowFixture returns a fixture whose last two blocks each
// match 3 logs, under a cap of 5: either block fits alone, both together
// overflow. The fixture serves its one block at every height, so a candidate
// at either height normalizes to that block's 3 receipt logs.
func setupAdjacentOverflowFixture(t *testing.T) *rangeCapFixture {
	t.Helper()
	match := common.HexToAddress(LogCapAddr)
	topic := common.HexToHash(LogCapBlockHash)
	tip := uint64(rangeCapTestHeight)
	candidates := append(
		buildRangeCapCandidates(1, tip-1, match, topic, nil),
		buildRangeCapCandidates(1, tip, match, topic, nil)...,
	)
	return setupRangeCapFixture(t, 3, candidates, evmrpc.FilterConfigTest{
		MaxLog:   5,
		MaxBlock: evmrpc.DefaultMaxBlockRange,
	})
}

// Two blocks that overflow the caps only together are returned one poll at a
// time, starting with the block at the cursor, instead of failing every poll.
func TestPollLogsNarrowsToTheCursorBlock(t *testing.T) {
	t.Parallel()

	fixture := setupAdjacentOverflowFixture(t)
	crit := filters.FilterCriteria{Addresses: []common.Address{fixture.match}}

	cursor := rangeCapTestHeight - 1
	for _, wantBlock := range []int64{rangeCapTestHeight - 1, rangeCapTestHeight} {
		logs, next, err := fixture.fetcher.PollLogsForTest(fixture.ctx, crit, cursor)
		require.NoError(t, err)
		require.Len(t, logs, 3)
		for _, lg := range logs {
			require.Equal(t, uint64(wantBlock), lg.BlockNumber)
		}
		require.Equal(t, wantBlock+1, next)
		cursor = next
	}
}

// A narrowed poll that stops short of a numeric toBlock leaves toBlock for the
// next poll, and the filter is exhausted only after toBlock has been returned.
func TestPollLogsReturnsToBlockAfterNarrowing(t *testing.T) {
	t.Parallel()

	fixture := setupAdjacentOverflowFixture(t)
	crit := filters.FilterCriteria{
		FromBlock: big.NewInt(rangeCapTestHeight - 2),
		ToBlock:   big.NewInt(rangeCapTestHeight),
		Addresses: []common.Address{fixture.match},
	}

	// The full range overflows, so the first poll is narrowed to its first two blocks.
	logs, cursor, err := fixture.fetcher.PollLogsForTest(fixture.ctx, crit, rangeCapTestHeight-2)
	require.NoError(t, err)
	require.Len(t, logs, 3)
	require.Equal(t, rangeCapTestHeight, cursor)

	logs, cursor, err = fixture.fetcher.PollLogsForTest(fixture.ctx, crit, cursor)
	require.NoError(t, err)
	require.Len(t, logs, 3, "toBlock must still be returned after a narrowed poll")
	for _, lg := range logs {
		require.Equal(t, uint64(rangeCapTestHeight), lg.BlockNumber)
	}

	logs, _, err = fixture.fetcher.PollLogsForTest(fixture.ctx, crit, cursor)
	require.NoError(t, err)
	require.Empty(t, logs, "the filter is exhausted once toBlock has been returned")
}

func (s *rangeCapReceiptStore) Head() tmutils.AtomicRecv[int64] {
	head := tmutils.NewAtomicSend(s.LatestVersion())
	return head.Subscribe()
}

func (s *rangeCapReceiptStore) GetBlockTxHashes(int64) (tmutils.Option[[]common.Hash], error) {
	return tmutils.None[[]common.Hash](), nil
}
