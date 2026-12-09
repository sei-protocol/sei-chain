package rpc

import (
	"context"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"

	gigaconfig "github.com/sei-protocol/sei-chain/giga/config"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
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
	blockNumberUpdates func() utils.AtomicRecv[int64]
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
	initialHeight int64
	// peerCount is the count PeerCount reports.
	peerCount int
	// highestFinalizedBlock is the height HighestFinalizedBlock reports.
	highestFinalizedBlock int64

	balanceAt          func(common.Address, int64) (uint256.Int, error)
	codeAt             func(common.Address, int64) ([]byte, error)
	storageAt          func(common.Address, common.Hash, int64) (common.Hash, error)
	transactionCountAt func(common.Address, int64) (uint64, error)

	// gotOverrides is the overrides the last call or estimate ran with.
	gotOverrides abevm.CallOverrides

	callAt                  func(context.Context, *core.Message, abevm.BlockRef) (*core.ExecutionResult, error)
	estimateGasAt           func(context.Context, *core.Message, uint64, abevm.BlockRef) (uint64, []byte, error)
	estimateGasAfterCalls   func(context.Context, []*core.Message, *core.Message, uint64) (uint64, []byte, error)
	estimateGasAfterCallsAt func(context.Context, []*core.Message, *core.Message, uint64, abevm.BlockRef) (uint64, []byte, error)
	createAccessList        func(context.Context, *core.Message) (ethtypes.AccessList, *core.ExecutionResult, error)
	createAccessListAt      func(context.Context, *core.Message, abevm.BlockRef) (ethtypes.AccessList, *core.ExecutionResult, error)

	blockContext  func(abevm.BlockRef, vm.StateDB) (vm.BlockContext, error)
	stateAt       func(context.Context, int64) (vm.SeiStateDB, func(), error)
	stateBeforeTx func(context.Context, abevm.BlockRef, []abevm.RawTx) (vm.SeiStateDB, func(), error)
}

func (b *testBackend) EvmBlockContext(block abevm.BlockRef, state vm.StateDB) (vm.BlockContext, error) {
	return b.blockContext(block, state)
}

func (b *testBackend) EvmStateAt(ctx context.Context, height int64) (vm.SeiStateDB, func(), error) {
	return b.stateAt(ctx, height)
}

func (b *testBackend) EvmStateBeforeTx(ctx context.Context, block abevm.BlockRef, txs []abevm.RawTx) (vm.SeiStateDB, func(), error) {
	return b.stateBeforeTx(ctx, block, txs)
}

func (b *testBackend) InsertTx(ctx context.Context, tx abevm.RawTx) (common.Hash, error) {
	return b.insertTx(ctx, tx)
}

func (b *testBackend) BlockByNumber(ctx context.Context, height utils.Option[int64]) (utils.Option[*abevm.EvmBlock], error) {
	req := &coretypes.RequestBlockInfo{}
	if h, ok := height.Get(); ok {
		value := coretypes.Int64(h)
		req.Height = &value
	}
	result, err := b.block(ctx, req)
	return optionalTestBlock(result, err)
}

func (b *testBackend) BlockByHash(ctx context.Context, hash common.Hash) (utils.Option[*abevm.EvmBlock], error) {
	result, err := b.blockByHash(ctx, &coretypes.RequestBlockByHash{Hash: hash.Bytes()})
	return optionalTestBlock(result, err)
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

func (b *testBackend) EvmBalanceAt(address common.Address, height int64) (uint256.Int, error) {
	return b.balanceAt(address, height)
}

func (b *testBackend) EvmCodeAt(address common.Address, height int64) ([]byte, error) {
	return b.codeAt(address, height)
}

func (b *testBackend) EvmStorageAt(address common.Address, key common.Hash, height int64) (common.Hash, error) {
	return b.storageAt(address, key, height)
}

func (b *testBackend) EvmNonceAt(address common.Address, height int64) (uint64, error) {
	return b.transactionCountAt(address, height)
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

func (b *testBackend) EvmWaitForBlock(ctx context.Context, height int64) (*abevm.EvmBlock, error) {
	if b.waitForEvmBlock != nil {
		return b.waitForEvmBlock(ctx, height)
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func (b *testBackend) EvmBlockNumber() utils.AtomicRecv[int64] {
	if b.blockNumberUpdates != nil {
		return b.blockNumberUpdates()
	}
	var height int64
	if b.blockNumber != nil {
		height = utils.Clamp[int64](b.blockNumber())
	}
	head := utils.NewAtomicSend(height)
	return head.Subscribe()
}

func (b *testBackend) GenesisInitialHeight() int64 {
	return b.initialHeight
}

func (b *testBackend) HighestFinalizedBlock() int64 {
	return b.highestFinalizedBlock
}

func (b *testBackend) PeerCount() int {
	return b.peerCount
}

func (b *testBackend) EvmCall(ctx context.Context, msg *core.Message, overrides abevm.CallOverrides) (*core.ExecutionResult, error) {
	b.gotOverrides = overrides
	return b.call(ctx, msg)
}

func (b *testBackend) EvmCallAt(ctx context.Context, msg *core.Message, block abevm.BlockRef, overrides abevm.CallOverrides) (*core.ExecutionResult, error) {
	b.gotOverrides = overrides
	return b.callAt(ctx, msg, block)
}

func (b *testBackend) EvmEstimateGasAt(ctx context.Context, msg *core.Message, gasCap uint64, block abevm.BlockRef, overrides abevm.CallOverrides) (uint64, []byte, error) {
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

func (b *testBackend) EvmChainID() uint64 {
	if b.chainID == nil {
		return testChainID
	}
	return b.chainID()
}

func (b *testBackend) EvmEstimateGas(ctx context.Context, msg *core.Message, gasCap uint64, overrides abevm.CallOverrides) (uint64, []byte, error) {
	b.gotOverrides = overrides
	return b.estimateGas(ctx, msg, gasCap)
}

func (b *testBackend) EvmEstimateGasAfterCalls(ctx context.Context, calls []*core.Message, msg *core.Message, gasCap uint64, overrides abevm.CallOverrides) (uint64, []byte, error) {
	b.gotOverrides = overrides
	return b.estimateGasAfterCalls(ctx, calls, msg, gasCap)
}

func (b *testBackend) EvmEstimateGasAfterCallsAt(ctx context.Context, calls []*core.Message, msg *core.Message, gasCap uint64, block abevm.BlockRef, overrides abevm.CallOverrides) (uint64, []byte, error) {
	b.gotOverrides = overrides
	return b.estimateGasAfterCallsAt(ctx, calls, msg, gasCap, block)
}

func (b *testBackend) EvmCreateAccessList(ctx context.Context, msg *core.Message) (ethtypes.AccessList, *core.ExecutionResult, error) {
	return b.createAccessList(ctx, msg)
}

func (b *testBackend) EvmCreateAccessListAt(ctx context.Context, msg *core.Message, block abevm.BlockRef) (ethtypes.AccessList, *core.ExecutionResult, error) {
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
	receiptdb.ReceiptStore
	get func(sdk.Context, common.Hash) (*evmtypes.Receipt, error)
}

func (s stubReceiptStore) GetReceipt(ctx sdk.Context, hash common.Hash) (*evmtypes.Receipt, error) {
	return s.get(ctx, hash)
}

// stubBlockStatsStore overrides GetBlockStats to answer ErrNotFound for each height in
// holeHeights, regardless of the wrapped store's real data.
type stubBlockStatsStore struct {
	receiptdb.ReceiptStore
	holeHeights map[uint64]bool
}

func (s stubBlockStatsStore) GetBlockStats(ctx sdk.Context, blockNumber uint64) (receipttypes.BlockStats, error) {
	if s.holeHeights[blockNumber] {
		return receipttypes.BlockStats{}, receiptdb.ErrNotFound
	}
	return s.ReceiptStore.GetBlockStats(ctx, blockNumber)
}

// hashOnlyReceiptStore answers ErrBlockStatsNotSupported and ErrRangeQueryNotSupported on an
// otherwise real store, so tests can exercise the by-hash recompute path pebble takes.
type hashOnlyReceiptStore struct {
	receiptdb.ReceiptStore
}

func (hashOnlyReceiptStore) GetBlockStats(sdk.Context, uint64) (receipttypes.BlockStats, error) {
	return receipttypes.BlockStats{}, receiptdb.ErrBlockStatsNotSupported
}

func (hashOnlyReceiptStore) GetBlockReceipts(uint64) (utils.Option[[]receipttypes.ReceiptRecord], error) {
	return utils.None[[]receipttypes.ReceiptRecord](), receiptdb.ErrRangeQueryNotSupported
}

// stubBlockReceiptsStore overrides GetBlockReceipts on an otherwise real store, so tests can control
// the one-block read.
type stubBlockReceiptsStore struct {
	receiptdb.ReceiptStore
	blockReceipts func(blockNumber uint64) (utils.Option[[]receipttypes.ReceiptRecord], error)
}

func (s stubBlockReceiptsStore) GetBlockReceipts(
	blockNumber uint64,
) (utils.Option[[]receipttypes.ReceiptRecord], error) {
	return s.blockReceipts(blockNumber)
}
