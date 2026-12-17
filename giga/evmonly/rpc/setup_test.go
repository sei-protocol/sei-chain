package rpc

import (
	"context"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/eth/filters"
	"github.com/ethereum/go-ethereum/params"
	ethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/holiman/uint256"

	gigaconfig "github.com/sei-protocol/sei-chain/giga/config"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/logfilter"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/rpc/coretypes"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
)

// testRequestBodyBytes is the request size limit the handler runs under in tests. Unlike the other
// limits it cannot be disabled.
var testRequestBodyBytes = gigaconfig.DefaultConfig.RPC.MaxRequestBodyBytes

// noRPCLimits disables every limit the handler can run without.
var noRPCLimits = gigaconfig.RPCConfig{
	MaxRequestBodyBytes:    testRequestBodyBytes,
	MaxConcurrentSendCalls: gigaconfig.DefaultConfig.RPC.MaxConcurrentSendCalls,
}

type testBackend struct {
	blockNumberUpdates func() utils.AtomicRecv[abevm.EvmHeight]
	waitForEvmBlock    func(context.Context, int64) (*abevm.EvmBlock, error)
	balance            func(common.Address) uint256.Int
	baseFee            func() *big.Int
	block              func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error)
	blockByHash        func(context.Context, *coretypes.RequestBlockByHash) (*abevm.EvmBlock, error)
	blockNumber        func() uint64
	insertTx           func(context.Context, abevm.RawTx) (common.Hash, error)
	call               func(context.Context, *core.Message) (*core.ExecutionResult, error)
	chainConfig        func() *params.ChainConfig
	chainID            func() uint64
	code               func(common.Address) ([]byte, error)
	estimateGas        func(context.Context, *core.Message, uint64) (uint64, []byte, error)
	gasLimit           func() uint64
	minGasPrice        func() *big.Int
	nextBaseFee        func() *big.Int
	storage            func(common.Address, common.Hash) (common.Hash, error)
	transactionCount   func(common.Address) uint64
	pendingNonce       func(context.Context, common.Address) (uint64, error)
	// initialHeight is the genesis InitialHeight GenesisInitialHeight reports.
	initialHeight abevm.EvmHeight
	// peerCount is the count PeerCount reports.
	peerCount int
	// highestFinalizedBlock is the height HighestFinalizedBlock reports.
	highestFinalizedBlock abevm.EvmHeight

	balanceAt          func(common.Address, int64) (uint256.Int, error)
	codeAt             func(common.Address, int64) ([]byte, error)
	storageAt          func(common.Address, common.Hash, int64) (common.Hash, error)
	transactionCountAt func(common.Address, int64) (uint64, error)

	// gotOverrides is the overrides the last call or estimate ran with.
	gotOverrides abevm.CallOverrides

	callAt                  func(context.Context, *core.Message, abevm.EvmBlockHeader) (*core.ExecutionResult, error)
	estimateGasAt           func(context.Context, *core.Message, uint64, abevm.EvmBlockHeader) (uint64, []byte, error)
	estimateGasAfterCalls   func(context.Context, []*core.Message, *core.Message, uint64) (uint64, []byte, error)
	estimateGasAfterCallsAt func(context.Context, []*core.Message, *core.Message, uint64, abevm.EvmBlockHeader) (uint64, []byte, error)
	createAccessList        func(context.Context, *core.Message) (ethtypes.AccessList, *core.ExecutionResult, error)
	createAccessListAt      func(context.Context, *core.Message, abevm.EvmBlockHeader) (ethtypes.AccessList, *core.ExecutionResult, error)

	blockContext  func(abevm.EvmBlockHeader, vm.StateDB) (vm.BlockContext, error)
	stateAt       func(context.Context, int64) (vm.SeiStateDB, func(), error)
	stateBeforeTx func(context.Context, abevm.EvmBlockHeader, []abevm.RawTx) (vm.SeiStateDB, func(), error)

	// store serves the receipt and log methods Backend requires; nil answers as an unconfigured
	// receipt store would.
	store receiptdb.GigaReceiptStore
}

// withStore sets backend's store and returns backend, for a one-line API construction.
func withStore(backend *testBackend, store receiptdb.GigaReceiptStore) *testBackend {
	backend.store = store
	return backend
}

func (b *testBackend) GetReceipt(ctx context.Context, txHash common.Hash) (*evmtypes.Receipt, error) {
	if b.store == nil {
		return nil, receiptdb.ErrNotConfigured
	}
	return b.store.GetReceipt(ctx, txHash)
}

func (b *testBackend) GetBlockReceipts(blockNumber abevm.EvmHeight) (utils.Option[[]receipttypes.ReceiptRecord], error) {
	if b.store == nil {
		return utils.None[[]receipttypes.ReceiptRecord](), receiptdb.ErrNotConfigured
	}
	return b.store.GetBlockReceipts(blockNumber)
}

func (b *testBackend) GetBlockStats(ctx context.Context, blockNumber abevm.EvmHeight) (receipttypes.BlockStats, error) {
	if b.store == nil {
		return receipttypes.BlockStats{}, receiptdb.ErrBlockStatsNotSupported
	}
	return b.store.GetBlockStats(ctx, blockNumber)
}

// LatestReceiptVersion returns None when the store is unset, so a store-less backend always resolves
// as having nothing indexed.
func (b *testBackend) LatestReceiptVersion() utils.Option[abevm.EvmHeight] {
	if b.store == nil {
		return utils.None[abevm.EvmHeight]()
	}
	return utils.Some(b.store.LatestVersion())
}

func (b *testBackend) EarliestReceiptVersion() abevm.EvmHeight {
	if b.store == nil {
		return 0
	}
	return b.store.EarliestVersion()
}

func (b *testBackend) ReceiptHead() utils.AtomicRecv[abevm.EvmHeight] {
	if b.store == nil {
		send := utils.NewAtomicSend[abevm.EvmHeight](0)
		return send.Subscribe()
	}
	return b.store.Head()
}

func (b *testBackend) FilterLogs(
	ctx context.Context,
	fromBlock abevm.EvmHeight,
	toBlock abevm.EvmHeight,
	crit filters.FilterCriteria,
	budget *logfilter.LogBudget,
) ([]*ethtypes.Log, error) {
	if b.store == nil {
		return nil, receiptdb.ErrNotConfigured
	}
	return b.store.FilterLogs(ctx, fromBlock, toBlock, crit, budget)
}

func (b *testBackend) EvmBlockContext(block abevm.EvmBlockHeader, state vm.StateDB) (vm.BlockContext, error) {
	return b.blockContext(block, state)
}

func (b *testBackend) EvmStateAt(ctx context.Context, height utils.Option[abevm.EvmHeight]) (vm.SeiStateDB, func(), error) {
	if number, ok := height.Get(); ok {
		return b.stateAt(ctx, int64(number))
	}
	return b.stateAt(ctx, ethrpc.LatestBlockNumber.Int64())
}

func (b *testBackend) EvmStateBeforeTx(ctx context.Context, block abevm.EvmBlockHeader, txs []abevm.RawTx) (vm.SeiStateDB, func(), error) {
	return b.stateBeforeTx(ctx, block, txs)
}

func (b *testBackend) InsertTx(ctx context.Context, tx abevm.RawTx) (common.Hash, error) {
	return b.insertTx(ctx, tx)
}

func (b *testBackend) BlockByNumber(ctx context.Context, height utils.Option[abevm.EvmHeight]) (utils.Option[*abevm.EvmBlock], error) {
	req := &coretypes.RequestBlockInfo{}
	if h, ok := height.Get(); ok {
		value := coretypes.Int64(h)
		req.Height = &value
	}
	return optionalTestBlock(b.block(ctx, req))
}

func (b *testBackend) BlockByHash(ctx context.Context, hash common.Hash) (utils.Option[*abevm.EvmBlock], error) {
	return optionalTestBlock(b.blockByHash(ctx, &coretypes.RequestBlockByHash{Hash: hash.Bytes()}))
}

func (b *testBackend) BlockTxCountByNumber(ctx context.Context, height utils.Option[abevm.EvmHeight]) (utils.Option[uint], error) {
	return testBlockTxCount(b.BlockByNumber(ctx, height))
}

func (b *testBackend) BlockTxCountByHash(ctx context.Context, hash common.Hash) (utils.Option[uint], error) {
	return testBlockTxCount(b.BlockByHash(ctx, hash))
}

func (b *testBackend) BlockHeaderWithTxHashesByNumber(ctx context.Context, height utils.Option[abevm.EvmHeight]) (utils.Option[receiptdb.EvmBlockHeaderWithTxHashes], error) {
	return testBlockWithTxHashes(b.BlockByNumber(ctx, height))
}

func (b *testBackend) BlockHeaderWithTxHashesByHash(ctx context.Context, hash common.Hash) (utils.Option[receiptdb.EvmBlockHeaderWithTxHashes], error) {
	return testBlockWithTxHashes(b.BlockByHash(ctx, hash))
}

func (b *testBackend) HeaderByNumber(ctx context.Context, height utils.Option[abevm.EvmHeight]) (utils.Option[abevm.EvmBlockHeader], error) {
	return testBlockHeader(b.BlockByNumber(ctx, height))
}

func (b *testBackend) HeaderByHash(ctx context.Context, hash common.Hash) (utils.Option[abevm.EvmBlockHeader], error) {
	return testBlockHeader(b.BlockByHash(ctx, hash))
}

func testBlockTxCount(found utils.Option[*abevm.EvmBlock], err error) (utils.Option[uint], error) {
	block, ok := found.Get()
	if err != nil || !ok {
		return utils.None[uint](), err
	}
	return utils.Some(uint(len(block.Txs))), nil
}

func testBlockWithTxHashes(found utils.Option[*abevm.EvmBlock], err error) (utils.Option[receiptdb.EvmBlockHeaderWithTxHashes], error) {
	block, ok := found.Get()
	if err != nil || !ok {
		return utils.None[receiptdb.EvmBlockHeaderWithTxHashes](), err
	}
	summary, err := receiptdb.BlockHeaderWithTxHashes(block)
	if err != nil {
		return utils.None[receiptdb.EvmBlockHeaderWithTxHashes](), err
	}
	return utils.Some(summary), nil
}

func testBlockHeader(block utils.Option[*abevm.EvmBlock], err error) (utils.Option[abevm.EvmBlockHeader], error) {
	b, ok := block.Get()
	if err != nil || !ok {
		return utils.None[abevm.EvmBlockHeader](), err
	}
	return utils.Some(b.EvmBlockHeader), nil
}

func optionalTestBlock(block *abevm.EvmBlock, err error) (utils.Option[*abevm.EvmBlock], error) {
	if err != nil || block == nil {
		return utils.None[*abevm.EvmBlock](), err
	}
	return utils.Some(block), nil
}

func (b *testBackend) EvmBalance(address common.Address) uint256.Int {
	return b.balance(address)
}

func (b *testBackend) EvmBalanceAt(address common.Address, height abevm.EvmHeight) (uint256.Int, error) {
	return b.balanceAt(address, int64(height))
}

func (b *testBackend) EvmCodeAt(address common.Address, height abevm.EvmHeight) ([]byte, error) {
	return b.codeAt(address, int64(height))
}

func (b *testBackend) EvmStorageAt(address common.Address, key common.Hash, height abevm.EvmHeight) (common.Hash, error) {
	return b.storageAt(address, key, int64(height))
}

func (b *testBackend) EvmNonceAt(address common.Address, height abevm.EvmHeight) (uint64, error) {
	return b.transactionCountAt(address, int64(height))
}

// EvmBaseFee answers baseFee, or zero when the test sets none.
func (b *testBackend) EvmBaseFee() *big.Int {
	if b.baseFee == nil {
		return new(big.Int)
	}
	return b.baseFee()
}

// EvmNextBaseFee answers nextBaseFee, or EvmBaseFee when the test sets none.
func (b *testBackend) EvmNextBaseFee() *big.Int {
	if b.nextBaseFee == nil {
		return b.EvmBaseFee()
	}
	return b.nextBaseFee()
}

func (b *testBackend) EvmWaitForHeader(ctx context.Context, height abevm.EvmHeight) (abevm.EvmBlockHeader, error) {
	if b.waitForEvmBlock != nil {
		block, err := b.waitForEvmBlock(ctx, int64(height))
		if err != nil {
			return abevm.EvmBlockHeader{}, err
		}
		return block.EvmBlockHeader, nil
	}
	<-ctx.Done()
	return abevm.EvmBlockHeader{}, ctx.Err()
}

func (b *testBackend) EvmBlockNumber() utils.AtomicRecv[abevm.EvmHeight] {
	if b.blockNumberUpdates != nil {
		return b.blockNumberUpdates()
	}
	var height abevm.EvmHeight
	if b.blockNumber != nil {
		height = abevm.EvmHeight(b.blockNumber())
	}
	head := utils.NewAtomicSend(height)
	return head.Subscribe()
}

func (b *testBackend) GenesisInitialHeight() abevm.EvmHeight {
	return b.initialHeight
}

func (b *testBackend) HighestFinalizedBlock() abevm.EvmHeight {
	return b.highestFinalizedBlock
}

func (b *testBackend) PeerCount() int {
	return b.peerCount
}

func (b *testBackend) EvmCall(ctx context.Context, msg *core.Message, overrides abevm.CallOverrides) (*core.ExecutionResult, error) {
	b.gotOverrides = overrides
	return b.call(ctx, msg)
}

func (b *testBackend) EvmCallAt(ctx context.Context, msg *core.Message, block abevm.EvmBlockHeader, overrides abevm.CallOverrides) (*core.ExecutionResult, error) {
	b.gotOverrides = overrides
	return b.callAt(ctx, msg, block)
}

func (b *testBackend) EvmEstimateGasAt(ctx context.Context, msg *core.Message, gasCap uint64, block abevm.EvmBlockHeader, overrides abevm.CallOverrides) (uint64, []byte, error) {
	b.gotOverrides = overrides
	return b.estimateGasAt(ctx, msg, gasCap, block)
}

// EvmChainConfig returns chainConfig's config, or testChainConfig's for testChainID when
// chainConfig is unset.
func (b *testBackend) EvmChainConfig() *params.ChainConfig {
	if b.chainConfig == nil {
		return testChainConfig(big.NewInt(testChainID))
	}
	return b.chainConfig()
}

// testChainID is the EVM chain ID testBackend reports when chainID is unset.
const testChainID = 713700

func (b *testBackend) EvmChainID() abevm.ChainID {
	if b.chainID == nil {
		return testChainID
	}
	return abevm.ChainID(b.chainID())
}

func (b *testBackend) EvmEstimateGas(ctx context.Context, msg *core.Message, gasCap uint64, overrides abevm.CallOverrides) (uint64, []byte, error) {
	b.gotOverrides = overrides
	return b.estimateGas(ctx, msg, gasCap)
}

func (b *testBackend) EvmEstimateGasAfterCalls(ctx context.Context, calls []*core.Message, msg *core.Message, gasCap uint64, overrides abevm.CallOverrides) (uint64, []byte, error) {
	b.gotOverrides = overrides
	return b.estimateGasAfterCalls(ctx, calls, msg, gasCap)
}

func (b *testBackend) EvmEstimateGasAfterCallsAt(ctx context.Context, calls []*core.Message, msg *core.Message, gasCap uint64, block abevm.EvmBlockHeader, overrides abevm.CallOverrides) (uint64, []byte, error) {
	b.gotOverrides = overrides
	return b.estimateGasAfterCallsAt(ctx, calls, msg, gasCap, block)
}

func (b *testBackend) EvmCreateAccessList(ctx context.Context, msg *core.Message) (ethtypes.AccessList, *core.ExecutionResult, error) {
	return b.createAccessList(ctx, msg)
}

func (b *testBackend) EvmCreateAccessListAt(ctx context.Context, msg *core.Message, block abevm.EvmBlockHeader) (ethtypes.AccessList, *core.ExecutionResult, error) {
	return b.createAccessListAt(ctx, msg, block)
}

func (b *testBackend) EvmCode(address common.Address) ([]byte, error) {
	return b.code(address)
}

func (b *testBackend) EvmGasLimit() uint64 {
	return b.gasLimit()
}

func (b *testBackend) EvmMinGasPrice() *big.Int {
	return b.minGasPrice()
}

func (b *testBackend) EvmStorage(address common.Address, key common.Hash) (common.Hash, error) {
	return b.storage(address, key)
}

func (b *testBackend) EvmTransactionCount(address common.Address) uint64 {
	return b.transactionCount(address)
}

func (b *testBackend) EvmPendingNonce(ctx context.Context, address common.Address) (uint64, error) {
	if b.pendingNonce == nil {
		return 0, abevm.ErrPendingNonceUnavailable
	}
	return b.pendingNonce(ctx, address)
}

// stubReceiptStore overrides GetReceipt on an otherwise real store so tests can
// inject a store error or a nil receipt without ErrNotFound.
type stubReceiptStore struct {
	receiptdb.GigaReceiptStore
	get func(context.Context, common.Hash) (*evmtypes.Receipt, error)
}

func (s stubReceiptStore) GetReceipt(ctx context.Context, hash common.Hash) (*evmtypes.Receipt, error) {
	return s.get(ctx, hash)
}

// stubBlockStatsStore overrides GetBlockStats to answer ErrNotFound for each height in
// holeHeights, regardless of the wrapped store's real data.
type stubBlockStatsStore struct {
	receiptdb.GigaReceiptStore
	holeHeights map[uint64]bool
}

func (s stubBlockStatsStore) GetBlockStats(ctx context.Context, blockNumber abevm.EvmHeight) (receipttypes.BlockStats, error) {
	if s.holeHeights[uint64(blockNumber)] {
		return receipttypes.BlockStats{}, receiptdb.ErrNotFound
	}
	return s.GigaReceiptStore.GetBlockStats(ctx, blockNumber)
}

// stubBlockReceiptsStore overrides GetBlockReceipts on an otherwise real store, so tests can control
// the one-block read.
type stubBlockReceiptsStore struct {
	receiptdb.GigaReceiptStore
	blockReceipts func(blockNumber uint64) (utils.Option[[]receipttypes.ReceiptRecord], error)
}

func (s stubBlockReceiptsStore) GetBlockReceipts(
	blockNumber abevm.EvmHeight,
) (utils.Option[[]receipttypes.ReceiptRecord], error) {
	return s.blockReceipts(uint64(blockNumber))
}
