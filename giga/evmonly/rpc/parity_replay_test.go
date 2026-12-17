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

	"github.com/sei-protocol/sei-chain/giga/evmonly"
	"github.com/sei-protocol/sei-chain/giga/evmonly/rpc/parity"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/logfilter"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	gigatypes "github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types"
	abapp "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/app"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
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
	tip         evmonly.BlockContext
}

// serveFixture replays fixture and returns a Caller for an EVM-only RPC
// server over the result.
func serveFixture(t *testing.T, fixture *parity.Fixture) (parity.Caller, map[string]string) {
	t.Helper()
	backend := replayFixture(t, fixture)
	handler, err := newHandler(backend, noRPCLimits)
	require.NoError(t, err)
	server := httptest.NewServer(handler)
	t.Cleanup(func() {
		server.Close()
		handler.Stop()
	})
	hashes := make(map[string]string, len(fixture.Blocks))
	for i, block := range fixture.Blocks {
		hashes[block.Header.Hash.Hex()] = backend.blocks[i].Hash().Hex()
	}
	return parity.HTTPCaller(server.Client(), server.URL), hashes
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
	}
	for _, block := range fixture.Blocks {
		txs := fixtureTransactions(block)
		blockCtx := replayBlockContext(chainID, block)
		result, err := executor.ExecuteBlock(t.Context(), evmonly.BlockRequest{
			Context:    blockCtx,
			Txs:        txs,
			TxsOrdered: true,
		})
		require.NoError(t, err, "execute block %d", block.Header.Number)
		result.Release()
		resultBlock := &abevm.EvmBlock{
			EvmBlockHeader: fixtureHeader(t, receipts, blockCtx.Number),
			Txs:            txs,
		}
		backend.blocks = append(backend.blocks, resultBlock)
		backend.byHash[resultBlock.Hash()] = resultBlock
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
		Number:      abevm.EvmHeight(block.Header.Number),
		Timestamp:   abevm.EvmTimestamp(block.Header.Time.UnixNano()), //nolint:gosec // fixture block times are positive.
		GasLimit:    uint64(block.Execution.GasLimit),
		ChainID:     utils.Some(utils.OrPanic1(abevm.ChainIDFromBig(new(big.Int).SetUint64(chainID)))),
		BaseFee:     *uint256.MustFromBig(block.Execution.BaseFee.ToInt()),
		BlobBaseFee: block.Execution.BlobBaseFee.ToInt(),
		Coinbase:    block.Execution.Coinbase,
		ParentHash:  block.Header.ParentHash,
		BlockHash:   block.Header.Hash,
		PrevRandao:  block.Execution.PrevRandao,
	}
}

// fixtureTransactions returns the fixture's transactions as encoded EVM transactions.
func fixtureTransactions(block parity.Block) []abevm.RawTx {
	txs := make([]abevm.RawTx, len(block.Txs))
	for i, tx := range block.Txs {
		txs[i] = abevm.RawTx(tx)
	}
	return txs
}

// fixtureHeader returns the header written when replay finalized the block.
func fixtureHeader(t *testing.T, receipts *evmonly.MemoryReceiptStore, height abevm.EvmHeight) abevm.EvmBlockHeader {
	t.Helper()
	header, err := receipts.GetBlockHeader(t.Context(), height)
	require.NoError(t, err)
	return header.OrPanic("replayed block header")
}

func (*replayBackend) InsertTx(context.Context, abevm.RawTx) (common.Hash, error) {
	return common.Hash{}, errNotReplayed
}

func (b *replayBackend) BlockByNumber(ctx context.Context, height utils.Option[abevm.EvmHeight]) (utils.Option[*abevm.EvmBlock], error) {
	first, tip := b.blocks[0].Height, b.blocks[len(b.blocks)-1].Height
	n := height.Or(tip)
	if n == 0 || n < first {
		return utils.None[*abevm.EvmBlock](), &abapp.PrunedError{Height: n}
	}
	if n > tip {
		return utils.None[*abevm.EvmBlock](), nil
	}
	return optionalTestBlock(b.blocks[n-first], nil)
}

func (b *replayBackend) BlockByHash(ctx context.Context, hash common.Hash) (utils.Option[*abevm.EvmBlock], error) {
	block, ok := b.byHash[hash]
	if !ok {
		return utils.None[*abevm.EvmBlock](), nil
	}
	return optionalTestBlock(block, nil)
}

func (b *replayBackend) EvmBalance(address common.Address) uint256.Int {
	view := b.store.OpenView()
	defer view.Close()
	balance := view.GetBalance(storeAddress(address))
	return *new(uint256.Int).SetBytes(balance[:])
}

func (b *replayBackend) EvmBalanceAt(address common.Address, height abevm.EvmHeight) (uint256.Int, error) {
	view, err := b.stateAt(height)
	if err != nil {
		return uint256.Int{}, err
	}
	defer view.Close()
	balance := view.GetBalance(storeAddress(address))
	return *new(uint256.Int).SetBytes(balance[:]), nil
}

func (b *replayBackend) EvmBaseFee() *big.Int {
	return b.tip.BaseFee.ToBig()
}

func (b *replayBackend) EvmNextBaseFee() *big.Int {
	return b.tip.BaseFee.ToBig()
}

func (*replayBackend) EvmBlockContext(abevm.EvmBlockHeader, vm.StateDB) (vm.BlockContext, error) {
	return vm.BlockContext{}, errNotReplayed
}

func (b *replayBackend) BlockTxCountByNumber(ctx context.Context, height utils.Option[abevm.EvmHeight]) (utils.Option[uint], error) {
	return testBlockTxCount(b.BlockByNumber(ctx, height))
}

func (b *replayBackend) BlockTxCountByHash(ctx context.Context, hash common.Hash) (utils.Option[uint], error) {
	return testBlockTxCount(b.BlockByHash(ctx, hash))
}

func (b *replayBackend) BlockHeaderWithTxHashesByNumber(ctx context.Context, height utils.Option[abevm.EvmHeight]) (utils.Option[receiptdb.EvmBlockHeaderWithTxHashes], error) {
	return testBlockWithTxHashes(b.BlockByNumber(ctx, height))
}

func (b *replayBackend) BlockHeaderWithTxHashesByHash(ctx context.Context, hash common.Hash) (utils.Option[receiptdb.EvmBlockHeaderWithTxHashes], error) {
	return testBlockWithTxHashes(b.BlockByHash(ctx, hash))
}

func (b *replayBackend) HeaderByNumber(ctx context.Context, height utils.Option[abevm.EvmHeight]) (utils.Option[abevm.EvmBlockHeader], error) {
	return testBlockHeader(b.BlockByNumber(ctx, height))
}

func (b *replayBackend) HeaderByHash(ctx context.Context, hash common.Hash) (utils.Option[abevm.EvmBlockHeader], error) {
	return testBlockHeader(b.BlockByHash(ctx, hash))
}

func (b *replayBackend) EvmWaitForHeader(ctx context.Context, height abevm.EvmHeight) (abevm.EvmBlockHeader, error) {
	requested := utils.Some(height)
	if err := validateBlockLookupHeight(requested); err != nil {
		return abevm.EvmBlockHeader{}, err
	}
	found, err := b.HeaderByNumber(ctx, requested)
	if err != nil {
		return abevm.EvmBlockHeader{}, translateBlockError(err, requested)
	}
	header, ok := found.Get()
	if !ok {
		return abevm.EvmBlockHeader{}, errBlockAboveHead
	}
	return header, nil
}

func (b *replayBackend) EvmBlockNumber() utils.AtomicRecv[abevm.EvmHeight] {
	return b.receipts.Head()
}

func (*replayBackend) GenesisInitialHeight() abevm.EvmHeight {
	return 1
}

func (b *replayBackend) EvmCall(ctx context.Context, msg *core.Message, _ abevm.CallOverrides) (*core.ExecutionResult, error) {
	return b.executor.Call(ctx, b.tip, msg)
}

func (*replayBackend) EvmCallAt(context.Context, *core.Message, abevm.EvmBlockHeader, abevm.CallOverrides) (*core.ExecutionResult, error) {
	return nil, errNotReplayed
}

func (*replayBackend) EvmEstimateGasAt(context.Context, *core.Message, uint64, abevm.EvmBlockHeader, abevm.CallOverrides) (uint64, []byte, error) {
	return 0, nil, errNotReplayed
}

func (b *replayBackend) EvmChainConfig() *params.ChainConfig {
	return b.chainConfig
}

func (b *replayBackend) EvmChainID() abevm.ChainID {
	return abevm.ChainID(b.chainID)
}

func (b *replayBackend) EvmCode(address common.Address) ([]byte, error) {
	view := b.store.OpenView()
	defer view.Close()
	return append([]byte(nil), view.GetCode(storeAddress(address))...), nil
}

func (b *replayBackend) EvmCodeAt(address common.Address, height abevm.EvmHeight) ([]byte, error) {
	view, err := b.stateAt(height)
	if err != nil {
		return nil, err
	}
	defer view.Close()
	return append([]byte(nil), view.GetCode(storeAddress(address))...), nil
}

func (b *replayBackend) EvmStorageAt(address common.Address, key common.Hash, height abevm.EvmHeight) (common.Hash, error) {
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

func (*replayBackend) EvmEstimateGasAfterCallsAt(context.Context, []*core.Message, *core.Message, uint64, abevm.EvmBlockHeader, abevm.CallOverrides) (uint64, []byte, error) {
	return 0, nil, errNotReplayed
}

func (b *replayBackend) EvmCreateAccessList(ctx context.Context, msg *core.Message) (ethtypes.AccessList, *core.ExecutionResult, error) {
	return b.executor.CreateAccessList(ctx, b.tip, msg)
}

func (*replayBackend) EvmCreateAccessListAt(context.Context, *core.Message, abevm.EvmBlockHeader) (ethtypes.AccessList, *core.ExecutionResult, error) {
	return nil, nil, errNotReplayed
}

func (b *replayBackend) EvmGasLimit() uint64 {
	return b.tip.GasLimit
}

func (*replayBackend) EvmMinGasPrice() *big.Int {
	return new(big.Int)
}

func (*replayBackend) EvmStateAt(context.Context, utils.Option[abevm.EvmHeight]) (vm.SeiStateDB, func(), error) {
	return nil, nil, errNotReplayed
}

func (*replayBackend) EvmStateBeforeTx(context.Context, abevm.EvmBlockHeader, []abevm.RawTx) (vm.SeiStateDB, func(), error) {
	return nil, nil, errNotReplayed
}

func (b *replayBackend) EvmTransactionCount(address common.Address) uint64 {
	view := b.store.OpenView()
	defer view.Close()
	return view.GetNonce(storeAddress(address))
}

// HighestFinalizedBlock is the replayed head, the last block the replay holds.
func (b *replayBackend) HighestFinalizedBlock() abevm.EvmHeight {
	return b.receipts.LatestVersion()
}

// PeerCount is 0 because the replay runs on no network.
func (*replayBackend) PeerCount() int {
	return 0
}

// EvmPendingNonce is unavailable because the replay runs only executed blocks.
func (*replayBackend) EvmPendingNonce(context.Context, common.Address) (uint64, error) {
	return 0, abevm.ErrPendingNonceUnavailable
}

func (b *replayBackend) EvmNonceAt(address common.Address, height abevm.EvmHeight) (uint64, error) {
	view, err := b.stateAt(height)
	if err != nil {
		return 0, err
	}
	defer view.Close()
	return view.GetNonce(storeAddress(address)), nil
}

func (b *replayBackend) GetReceipt(ctx context.Context, txHash common.Hash) (*evmtypes.Receipt, error) {
	return b.receipts.GetReceipt(ctx, txHash)
}

func (b *replayBackend) GetBlockReceipts(blockNumber abevm.EvmHeight) (utils.Option[[]receipttypes.ReceiptRecord], error) {
	return b.receipts.GetBlockReceipts(blockNumber)
}

func (b *replayBackend) GetBlockStats(ctx context.Context, blockNumber abevm.EvmHeight) (receipttypes.BlockStats, error) {
	return b.receipts.GetBlockStats(ctx, blockNumber)
}

func (b *replayBackend) LatestReceiptVersion() utils.Option[abevm.EvmHeight] {
	return utils.Some(b.receipts.LatestVersion())
}

func (b *replayBackend) EarliestReceiptVersion() abevm.EvmHeight { return b.receipts.EarliestVersion() }

func (b *replayBackend) ReceiptHead() utils.AtomicRecv[abevm.EvmHeight] { return b.receipts.Head() }

func (b *replayBackend) FilterLogs(
	ctx context.Context,
	fromBlock abevm.EvmHeight,
	toBlock abevm.EvmHeight,
	crit filters.FilterCriteria,
	budget *logfilter.LogBudget,
) ([]*ethtypes.Log, error) {
	return b.receipts.FilterLogs(ctx, fromBlock, toBlock, crit, budget)
}

// stateAt opens the replayed EVM state after the block at height.
func (b *replayBackend) stateAt(height abevm.EvmHeight) (gigatypes.StateView, error) {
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
