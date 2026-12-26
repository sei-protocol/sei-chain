package rpc

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"net/http/httptest"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/eth/filters"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash"
	"github.com/sei-protocol/sei-chain/giga/evmonly"
	"github.com/sei-protocol/sei-chain/giga/evmonly/rpc/parity"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/logfilter"
	receiptmetrics "github.com/sei-protocol/sei-chain/sei-db/receipt_db/metrics"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	gigatypes "github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
)

// replayOCCWorkers runs the replay through the executor's optimistic parallel
// path, as an Autobahn validator does.
const replayOCCWorkers = 4

var errNotReplayed = errors.New("not served by a fixture replay")

// replayBackend serves a fixture's blocks, executed by the EVM-only executor
// from the fixture's prestate, to the EVM-only RPC.
type replayBackend struct {
	chainID     uint64
	chainConfig *params.ChainConfig
	executor    *evmonly.Executor
	store       *evmonly.MemoryStore
	receipts    *evmonly.MemoryReceiptStore
	blocks      []*abevm.EvmBlock
	byHash      map[common.Hash]*abevm.EvmBlock
	// baseFees is the base fee each replayed block ran at.
	baseFees map[uint64]*big.Int
	tip      evmonly.BlockContext
}

// serveFixture replays fixture and returns a Caller for an EVM-only RPC
// server over the result.
func serveFixture(t *testing.T, fixture *parity.Fixture) parity.Caller {
	t.Helper()
	backend := replayFixture(t, fixture)
	handler, err := newHandler(backend, noRPCLimits)
	require.NoError(t, err)
	server := httptest.NewServer(handler)
	t.Cleanup(func() {
		server.Close()
		handler.Stop()
	})
	return parity.HTTPCaller(server.Client(), server.URL)
}

// replayFixture executes fixture's blocks in order against its prestate under
// v2's chain configuration and the block contexts v2 executed them under.
func replayFixture(t *testing.T, fixture *parity.Fixture) *replayBackend {
	t.Helper()
	chainID := uint64(fixture.ChainID)
	store := evmonly.NewMemoryStore(prestateReader(fixture.Prestate))
	receipts := evmonly.NewMemoryReceiptStore()
	chainConfig := evmtypes.DefaultChainConfig().EthereumConfig(new(big.Int).SetUint64(chainID))
	executor := evmonly.NewExecutor(evmonly.Config{
		ChainConfig: chainConfig,
		// v2 admitted every fixture transaction; admission pricing is not compared.
		MinGasPrice: new(big.Int),
		OCCWorkers:  replayOCCWorkers,
	}, evmonly.WithStore(store), evmonly.WithReceiptStore(receipts))
	t.Cleanup(executor.Close)

	backend := &replayBackend{
		chainID:     chainID,
		chainConfig: chainConfig,
		executor:    executor,
		store:       store,
		receipts:    receipts,
		byHash:      map[common.Hash]*abevm.EvmBlock{},
		baseFees:    map[uint64]*big.Int{},
	}
	for _, block := range fixture.Blocks {
		resultBlock := fixtureBlock(block)
		blockCtx := replayBlockContext(chainID, block)
		result, err := executor.ExecuteBlock(t.Context(), evmonly.BlockRequest{
			Context:    blockCtx,
			Txs:        resultBlock.Txs,
			TxsOrdered: true,
		})
		require.NoError(t, err, "execute block %d", block.Header.Number)
		result.Release()
		resultBlock.BaseFee = blockCtx.BaseFee
		backend.blocks = append(backend.blocks, resultBlock)
		backend.byHash[block.Header.Hash] = resultBlock
		backend.baseFees[blockCtx.Number] = blockCtx.BaseFee
		backend.tip = blockCtx
	}
	require.NoError(t, executor.AwaitCommits())
	return backend
}

// prestateReader returns the fixture's prestate as executor-readable state.
func prestateReader(prestate map[common.Address]parity.Account) *evmonly.MemoryState {
	state := evmonly.NewMemoryState()
	for address, account := range prestate {
		state.SetBalance(address, account.Balance.ToInt())
		state.SetNonce(address, uint64(account.Nonce))
		if len(account.Code) > 0 {
			state.SetCode(address, account.Code)
		}
		for slot, value := range account.Storage {
			state.SetState(address, slot, value)
		}
	}
	return state
}

func replayBlockContext(chainID uint64, block parity.Block) evmonly.BlockContext {
	return evmonly.BlockContext{
		Number:      uint64(block.Header.Number),
		UnixNano:    uint64(block.Header.Time.UnixNano()), //nolint:gosec // fixture block times are positive.
		GasLimit:    uint64(block.Execution.GasLimit),
		ChainID:     new(big.Int).SetUint64(chainID),
		BaseFee:     block.Execution.BaseFee.ToInt(),
		BlobBaseFee: block.Execution.BlobBaseFee.ToInt(),
		Coinbase:    block.Execution.Coinbase,
		ParentHash:  block.Header.ParentHash,
		BlockHash:   block.Header.Hash,
		PrevRandao:  block.Execution.PrevRandao,
	}
}

// fixtureBlock returns the fixture's native EVM block.
func fixtureBlock(block parity.Block) *abevm.EvmBlock {
	txs := make([]abevm.RawTx, len(block.Txs))
	for i, tx := range block.Txs {
		txs[i] = abevm.RawTx(tx)
	}
	return &abevm.EvmBlock{
		Hash:       block.Header.Hash,
		ParentHash: block.Header.ParentHash,
		Height:     atypes.RoadHeight(block.Header.Number),
		Time:       block.Header.Time,
		Txs:        txs,
	}
}

func (*replayBackend) InsertTx(context.Context, abevm.RawTx) (common.Hash, error) {
	return common.Hash{}, errNotReplayed
}

func (b *replayBackend) BlockByNumber(ctx context.Context, height utils.Option[int64]) (utils.Option[*abevm.EvmBlock], error) {
	first, tip := b.blocks[0].Height, b.blocks[len(b.blocks)-1].Height
	resolved := height.Or(int64(tip)) //nolint:gosec // fixture heights fit int64.
	n, ok := utils.SafeCast[atypes.RoadHeight](resolved)
	if !ok || n == 0 || n < first {
		return utils.None[*abevm.EvmBlock](), abevm.ErrPruned
	}
	if n > tip {
		return utils.None[*abevm.EvmBlock](), nil
	}
	return utils.Some(b.blocks[n-first]), nil
}

func (b *replayBackend) BlockByHash(ctx context.Context, hash common.Hash) (utils.Option[*abevm.EvmBlock], error) {
	block, ok := b.byHash[hash]
	if !ok {
		return utils.None[*abevm.EvmBlock](), nil
	}
	return utils.Some(block), nil
}

func (b *replayBackend) EvmBalance(address common.Address) uint256.Int {
	view := b.store.OpenView()
	defer view.Close()
	balance := view.GetBalance(storeAddress(address))
	return *new(uint256.Int).SetBytes(balance[:])
}

// EvmHoldState holds nothing, since the replayed state of every block stays readable, and returns the
// receipt head.
func (b *replayBackend) EvmHoldState() (int64, func()) {
	return utils.Clamp[int64](b.EvmBlockNumber().Load()), func() {}
}

func (b *replayBackend) EvmBalanceAt(address common.Address, height int64) (uint256.Int, error) {
	view, err := b.stateAt(height)
	if err != nil {
		return uint256.Int{}, err
	}
	defer view.Close()
	balance := view.GetBalance(storeAddress(address))
	return *new(uint256.Int).SetBytes(balance[:]), nil
}

func (b *replayBackend) EvmBaseFee() *big.Int {
	return new(big.Int).Set(b.tip.BaseFee)
}

func (b *replayBackend) EvmNextBaseFee() *big.Int {
	return new(big.Int).Set(b.tip.BaseFee)
}

func (b *replayBackend) EvmBaseFeeAt(ctx context.Context, height uint64) (abevm.BaseFee, error) {
	fees, err := b.EvmBaseFeesAt(ctx, height, height)
	if err != nil {
		return abevm.BaseFee{}, fmt.Errorf("read the base fee of block %d: %w", height, err)
	}
	return fees[height], nil
}

// EvmBaseFeesAt answers the base fee each replayed block ran at, and EvmNextBaseFee() for the block after the tip.
func (b *replayBackend) EvmBaseFeesAt(_ context.Context, from uint64, to uint64) (map[uint64]abevm.BaseFee, error) {
	fees := make(map[uint64]abevm.BaseFee)
	for height := from; height <= to; height++ {
		fee, ok := b.baseFees[height]
		switch {
		case ok:
			fees[height] = abevm.BaseFee{Status: abevm.BlockFound, Fee: new(big.Int).Set(fee)}
		case height == b.tip.Number+1:
			fees[height] = abevm.BaseFee{Status: abevm.BlockFound, Fee: b.EvmNextBaseFee()}
		case height > b.tip.Number+1:
			fees[height] = abevm.BaseFee{Status: abevm.BlockAboveHead}
		default:
			fees[height] = abevm.BaseFee{Status: abevm.BlockPruned}
		}
	}
	return fees, nil
}

func (*replayBackend) EvmBlockContext(abevm.BlockRef, vm.StateDB) (vm.BlockContext, error) {
	return vm.BlockContext{}, errNotReplayed
}

func (b *replayBackend) EvmWaitForBlock(ctx context.Context, height int64) (*abevm.EvmBlock, error) {
	return loadBackendBlock(ctx, b, utils.Some(height))
}

func (b *replayBackend) EvmBlockNumber() utils.AtomicRecv[uint64] {
	return b.receipts.Head()
}

func (*replayBackend) GenesisInitialHeight() int64 {
	return 1
}

func (b *replayBackend) EvmCall(ctx context.Context, msg *core.Message, _ abevm.CallOverrides) (*core.ExecutionResult, error) {
	return b.executor.Call(ctx, b.tip, msg)
}

func (b *replayBackend) EvmCallAt(ctx context.Context, msg *core.Message, block abevm.BlockRef, overrides abevm.CallOverrides) (*core.ExecutionResult, error) {
	if !b.isTip(block) {
		return nil, errNotReplayed
	}
	return b.EvmCall(ctx, msg, overrides)
}

func (b *replayBackend) EvmEstimateGasAt(ctx context.Context, msg *core.Message, gasCap uint64, block abevm.BlockRef, overrides abevm.CallOverrides) (uint64, []byte, error) {
	if !b.isTip(block) {
		return 0, nil, errNotReplayed
	}
	return b.EvmEstimateGas(ctx, msg, gasCap, overrides)
}

// isTip reports whether block is the replay's last, the only block it keeps an execution context for.
func (b *replayBackend) isTip(block abevm.BlockRef) bool {
	return uint64(block.Height) == b.tip.Number
}

func (b *replayBackend) EvmChainConfig() *params.ChainConfig {
	return b.chainConfig
}

func (b *replayBackend) EvmChainID() uint64 {
	return b.chainID
}

func (b *replayBackend) EvmCode(address common.Address) ([]byte, error) {
	view := b.store.OpenView()
	defer view.Close()
	return append([]byte(nil), view.GetCode(storeAddress(address))...), nil
}

func (b *replayBackend) EvmCodeAt(address common.Address, height int64) ([]byte, error) {
	view, err := b.stateAt(height)
	if err != nil {
		return nil, err
	}
	defer view.Close()
	return append([]byte(nil), view.GetCode(storeAddress(address))...), nil
}

func (b *replayBackend) EvmStorageAt(address common.Address, key common.Hash, height int64) (common.Hash, error) {
	view, err := b.stateAt(height)
	if err != nil {
		return common.Hash{}, err
	}
	defer view.Close()
	return view.GetStorage(storeAddress(address), key), nil
}

func (b *replayBackend) EvmStorage(address common.Address, key common.Hash) (common.Hash, error) {
	view := b.store.OpenView()
	defer view.Close()
	return view.GetStorage(storeAddress(address), key), nil
}

func (b *replayBackend) EvmEstimateGas(ctx context.Context, msg *core.Message, gasCap uint64, _ abevm.CallOverrides) (uint64, []byte, error) {
	return b.executor.EstimateGas(ctx, b.tip, msg, gasCap)
}

func (b *replayBackend) EvmEstimateGasAfterCalls(ctx context.Context, calls []*core.Message, msg *core.Message, gasCap uint64, _ abevm.CallOverrides) (uint64, []byte, error) {
	return b.executor.EstimateGasAfterCalls(ctx, b.tip, calls, msg, gasCap)
}

func (b *replayBackend) EvmEstimateGasAfterCallsAt(ctx context.Context, calls []*core.Message, msg *core.Message, gasCap uint64, block abevm.BlockRef, overrides abevm.CallOverrides) (uint64, []byte, error) {
	if !b.isTip(block) {
		return 0, nil, errNotReplayed
	}
	return b.EvmEstimateGasAfterCalls(ctx, calls, msg, gasCap, overrides)
}

func (b *replayBackend) EvmCreateAccessList(ctx context.Context, msg *core.Message) (ethtypes.AccessList, *core.ExecutionResult, error) {
	return b.executor.CreateAccessList(ctx, b.tip, msg)
}

func (b *replayBackend) EvmCreateAccessListAt(ctx context.Context, msg *core.Message, block abevm.BlockRef) (ethtypes.AccessList, *core.ExecutionResult, error) {
	if !b.isTip(block) {
		return nil, nil, errNotReplayed
	}
	return b.EvmCreateAccessList(ctx, msg)
}

func (b *replayBackend) EvmGasLimit() uint64 {
	return b.tip.GasLimit
}

func (*replayBackend) EvmMinGasPrice() *big.Int {
	return new(big.Int)
}

func (*replayBackend) EvmStateAt(context.Context, int64) (vm.SeiStateDB, func(), error) {
	return nil, nil, errNotReplayed
}

func (*replayBackend) EvmStateBeforeTx(context.Context, abevm.BlockRef, []abevm.RawTx) (vm.SeiStateDB, func(), error) {
	return nil, nil, errNotReplayed
}

func (b *replayBackend) EvmTransactionCount(address common.Address) uint64 {
	view := b.store.OpenView()
	defer view.Close()
	return view.GetNonce(storeAddress(address))
}

// HighestFinalizedBlock is the replayed head, the last block the replay holds.
func (b *replayBackend) HighestFinalizedBlock() int64 {
	return utils.Clamp[int64](b.receipts.Head().Load())
}

// Epoch is an epoch with the default parameters, as the replay runs on no consensus.
func (*replayBackend) Epoch() *atypes.Epoch {
	return testEpoch(atypes.DefaultEpochParams())
}

// PeerCount is 0 because the replay runs on no network.
func (*replayBackend) PeerCount() int {
	return 0
}

// EvmPendingNonce is unavailable because the replay runs only executed blocks.
func (*replayBackend) EvmPendingNonce(context.Context, common.Address) (uint64, error) {
	return 0, abevm.ErrPendingNonceUnavailable
}

func (b *replayBackend) EvmNonceAt(address common.Address, height int64) (uint64, error) {
	view, err := b.stateAt(height)
	if err != nil {
		return 0, err
	}
	defer view.Close()
	return view.GetNonce(storeAddress(address)), nil
}

func (b *replayBackend) GetReceipt(
	ctx context.Context,
	txHash common.Hash,
) (utils.Option[receipthash.IndexedReceipt], error) {
	return b.receipts.GetReceipt(receiptContext(ctx), txHash)
}

func (b *replayBackend) GetBlockReceipts(
	_ context.Context,
	blockNumber uint64,
) (utils.Option[[]receipthash.IndexedReceipt], error) {
	return b.receipts.GetBlockReceipts(blockNumber)
}

func (b *replayBackend) BlockBloom(ctx context.Context, number uint64) (ethtypes.Bloom, error) {
	found, err := b.GetBlockReceipts(ctx, number)
	return receiptmetrics.LogsBloom(found.Or(nil)), err
}

func (b *replayBackend) BlockStatsRange(
	ctx context.Context,
	from uint64,
	to uint64,
	percentiles []float64,
) (map[uint64]receipttypes.BlockStats, error) {
	return receiptdb.BlockStatsRange(receiptContext(ctx), b.receipts, from, to, percentiles)
}

func (b *replayBackend) GetBlockStats(ctx context.Context, blockNumber uint64) (receipttypes.BlockStats, error) {
	return b.receipts.GetBlockStats(receiptContext(ctx), blockNumber)
}

func (b *replayBackend) TransactionByHash(ctx context.Context, hash common.Hash) (utils.Option[*receipttypes.Transaction], error) {
	return storedTransaction(ctx, b, hash)
}

func (b *replayBackend) TransactionReceipt(ctx context.Context, hash common.Hash) (utils.Option[*receipttypes.Receipt], error) {
	return storedTransactionReceipt(ctx, b, hash)
}

func (b *replayBackend) LatestReceiptVersion() uint64 { return b.receipts.LatestVersion() }

func (b *replayBackend) ReceiptHead() utils.AtomicRecv[uint64] { return b.receipts.Head() }

func (b *replayBackend) FilterLogs(
	ctx context.Context,
	fromBlock uint64,
	toBlock uint64,
	crit filters.FilterCriteria,
	budget *logfilter.LogBudget,
) ([]*ethtypes.Log, error) {
	return b.receipts.FilterLogs(receiptContext(ctx), fromBlock, toBlock, crit, budget)
}

// EarliestBlock answers the receipt store's floor: a replay serves fixture blocks only, so it has no archive.
func (b *replayBackend) EarliestBlock(context.Context) uint64 {
	return utils.Clamp[uint64](b.receipts.EarliestVersion())
}

// stateAt opens the replayed EVM state after the block at height.
func (b *replayBackend) stateAt(height int64) (gigatypes.StateView, error) {
	view, ok := b.store.OpenViewAt(height)
	if !ok {
		return nil, fmt.Errorf("the EVM state after block %d is not held by this node", height)
	}
	return view, nil
}

func storeAddress(address common.Address) gigatypes.Address {
	var stored gigatypes.Address
	copy(stored[:], address[:])
	return stored
}
