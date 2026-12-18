package rpc

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/eth/filters"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"

	ethrpc "github.com/ethereum/go-ethereum/rpc"
	gigaconfig "github.com/sei-protocol/sei-chain/giga/config"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-db/bootstrap"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/logfilter"
	receiptmetrics "github.com/sei-protocol/sei-chain/sei-db/receipt_db/metrics"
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

type testBlock = bootstrap.Block

type testBackend struct {
	blockNumberUpdates func() utils.AtomicRecv[int64]
	waitForEvmBlock    func(context.Context, int64) (*testBlock, error)
	balance            func(common.Address) uint256.Int
	baseFee            func() *big.Int
	block              func(context.Context, *coretypes.RequestBlockInfo) (*testBlock, error)
	blockByHash        func(context.Context, *coretypes.RequestBlockByHash) (*testBlock, error)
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

	// store serves the receipt and log methods Backend requires; nil answers as an unconfigured
	// receipt store would.
	store receiptdb.GigaReceiptStore
}

// receiptContext returns ctx as the receipt store reads it.
func receiptContext(ctx context.Context) sdk.Context {
	return sdk.Context{}.WithContext(ctx)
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
	return b.store.GetReceipt(receiptContext(ctx), txHash)
}

func (b *testBackend) GetBlockReceipts(_ context.Context, blockNumber abevm.EvmHeight) (utils.Option[[]receipttypes.ReceiptRecord], error) {
	if b.store == nil {
		return utils.None[[]receipttypes.ReceiptRecord](), receiptdb.ErrNotConfigured
	}
	return b.store.GetBlockReceipts(uint64(blockNumber))
}

func (b *testBackend) BlockBloom(ctx context.Context, number abevm.EvmHeight) (ethtypes.Bloom, error) {
	found, err := b.GetBlockReceipts(ctx, number)
	return receiptmetrics.LogsBloom(found.Or(nil)), err
}

func (b *testBackend) BlockStatsRange(ctx context.Context, from, to uint64, percentiles []float64, fallback *big.Int) (map[uint64]receipttypes.BlockStats, error) {
	return receiptdb.BlockStatsRange(receiptContext(ctx), b.store, from, to, percentiles, fallback)
}

func (b *testBackend) GetBlockStats(ctx context.Context, blockNumber abevm.EvmHeight) (receipttypes.BlockStats, error) {
	if b.store == nil {
		return receipttypes.BlockStats{}, receiptdb.ErrBlockStatsNotSupported
	}
	return b.store.GetBlockStats(receiptContext(ctx), uint64(blockNumber))
}

// LatestReceiptVersion answers -1 when store is unset, so a store-less backend always resolves
// as having nothing indexed.
func (b *testBackend) LatestReceiptVersion() utils.Option[abevm.EvmHeight] {
	if b.store == nil {
		return utils.None[abevm.EvmHeight]()
	}
	return utils.Some(utils.Clamp[abevm.EvmHeight](b.store.LatestVersion()))
}

// EarliestBlock answers the receipt store's floor: a testBackend has no archive.
func (b *testBackend) EarliestBlock(context.Context) abevm.EvmHeight {
	if b.store == nil {
		return 0
	}
	return utils.Clamp[abevm.EvmHeight](b.store.EarliestVersion())
}

func (b *testBackend) ReceiptHead() utils.AtomicRecv[abevm.EvmHeight] {
	if b.store == nil {
		send := utils.NewAtomicSend(abevm.EvmHeight(0))
		return send.Subscribe()
	}
	return utils.MapAtomicRecv(b.store.Head(), utils.Clamp[abevm.EvmHeight])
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
	return b.store.FilterLogs(receiptContext(ctx), uint64(fromBlock), uint64(toBlock), crit, budget)
}

func (b *testBackend) TransactionByHash(ctx context.Context, hash common.Hash) (utils.Option[*receipttypes.Transaction], error) {
	return storedTransaction(ctx, b, hash)
}

func (b *testBackend) TransactionReceipt(ctx context.Context, hash common.Hash) (utils.Option[*receipttypes.Receipt], error) {
	return storedTransactionReceipt(ctx, b, hash)
}

// receiptStoreBackend is a test backend that serves its transactions from a receipt store and its blocks.
type receiptStoreBackend interface {
	Backend
	GetReceipt(ctx context.Context, txHash common.Hash) (*evmtypes.Receipt, error)
}

// storedTransaction returns hash's transaction from backend's receipt store and blocks, as a node without an
// archive serves it.
func storedTransaction(ctx context.Context, backend receiptStoreBackend, hash common.Hash) (utils.Option[*receipttypes.Transaction], error) {
	stored, block, err := lookupFinalizedTx(ctx, backend, hash)
	if err != nil || stored == nil {
		return utils.None[*receipttypes.Transaction](), err
	}
	if int(stored.TransactionIndex) >= len(block.Txs) {
		return utils.None[*receipttypes.Transaction](), fmt.Errorf("receipt transaction index %d exceeds block %d transaction count %d",
			stored.TransactionIndex, stored.BlockNumber, len(block.Txs))
	}
	tx, err := decodeBlockTx(block.Txs[stored.TransactionIndex], int64(block.Height), int(stored.TransactionIndex)) //nolint:gosec // test heights fit int64
	if err != nil {
		return utils.None[*receipttypes.Transaction](), err
	}
	return utils.Some(&receipttypes.Transaction{
		Tx:          tx,
		Sender:      common.HexToAddress(stored.From),
		Index:       stored.TransactionIndex,
		BlockNumber: stored.BlockNumber,
		BlockHash:   block.Hash(),
		BlockTime:   block.Timestamp.ToTime(),
	}), nil
}

// storedTransactionReceipt returns hash's receipt from backend's receipt store and blocks, as a node without an
// archive serves it.
func storedTransactionReceipt(ctx context.Context, backend receiptStoreBackend, hash common.Hash) (utils.Option[*receipttypes.Receipt], error) {
	stored, block, err := lookupFinalizedTx(ctx, backend, hash)
	if err != nil || stored == nil {
		return utils.None[*receipttypes.Receipt](), err
	}
	return utils.Some(&receipttypes.Receipt{Receipt: stored, BlockHash: block.Hash()}), nil
}

// lookupFinalizedTx returns hash's stored receipt and the finalized block holding it, or a nil receipt when hash is
// unknown or its block is not yet finalized.
func lookupFinalizedTx(ctx context.Context, backend receiptStoreBackend, hash common.Hash) (*evmtypes.Receipt, *abevm.EvmBlock, error) {
	stored, err := backend.GetReceipt(ctx, hash)
	switch {
	case errors.Is(err, receiptdb.ErrNotFound):
		return nil, nil, nil
	case err != nil:
		return nil, nil, fmt.Errorf("read transaction receipt: %w", err)
	case stored == nil:
		return nil, nil, errors.New("receipt store returned a nil receipt")
	case stored.BlockNumber > math.MaxInt64:
		return nil, nil, fmt.Errorf("receipt block number %d exceeds int64", stored.BlockNumber)
	}
	block, err := loadBackendBlock(ctx, backend, utils.Some(int64(stored.BlockNumber)))
	switch {
	case errors.Is(err, errBlockAboveHead):
		return nil, nil, nil
	case err != nil:
		return nil, nil, fmt.Errorf("read receipt block %d: %w", stored.BlockNumber, err)
	case block == nil:
		return nil, nil, nil
	}
	return stored, block, nil
}

func (b *testBackend) EvmBlockContext(block abevm.EvmBlockHeader, state vm.StateDB) (vm.BlockContext, error) {
	return b.blockContext(block.BlockRef(), state)
}

func (b *testBackend) EvmStateAt(ctx context.Context, height utils.Option[abevm.EvmHeight]) (vm.SeiStateDB, func(), error) {
	return b.stateAt(ctx, height.Map(utils.Clamp[int64]).Or(ethrpc.LatestBlockNumber.Int64()))
}

func (b *testBackend) EvmStateBeforeTx(ctx context.Context, block abevm.EvmBlockHeader, txs []abevm.RawTx) (vm.SeiStateDB, func(), error) {
	return b.stateBeforeTx(ctx, block.BlockRef(), txs)
}

func (b *testBackend) InsertTx(ctx context.Context, tx abevm.RawTx) (common.Hash, error) {
	return b.insertTx(ctx, tx)
}

func (b *testBackend) BlockByNumber(ctx context.Context, height utils.Option[abevm.EvmHeight]) (utils.Option[*abevm.EvmBlock], error) {
	req := &coretypes.RequestBlockInfo{}
	if h, ok := height.Get(); ok {
		value := coretypes.Int64(utils.Clamp[int64](h))
		req.Height = &value
	}
	result, err := b.block(ctx, req)
	return optionalTestBlock(result, err)
}

func (b *testBackend) BlockByHash(ctx context.Context, hash common.Hash) (utils.Option[*abevm.EvmBlock], error) {
	result, err := b.blockByHash(ctx, &coretypes.RequestBlockByHash{Hash: hash.Bytes()})
	return optionalTestBlock(result, err)
}

func optionalTestBlock(block *testBlock, err error) (utils.Option[*abevm.EvmBlock], error) {
	if err != nil || block == nil {
		return utils.None[*abevm.EvmBlock](), err
	}
	if !block.Time.IsZero() && block.Time.Before(time.Unix(0, 0)) {
		return utils.None[*abevm.EvmBlock](), fmt.Errorf("block %d time is negative: %s", block.Height, block.Time)
	}

	return utils.Some(testRPCBlock(block)), nil
}

func testRPCBlock(block *testBlock) *abevm.EvmBlock {
	header := abevm.EvmBlockHeader{
		Height: abevm.EvmHeight(block.Height), ParentHash: block.ParentHash,
		FinalizedHash: utils.Some(block.Hash), Timestamp: abevm.EvmTimestamp(utils.Clamp[uint64](block.Time.UnixNano())),
	}
	return &abevm.EvmBlock{EvmBlockHeader: header, Txs: block.Txs}
}

func (b *testBackend) EvmBalance(address common.Address) uint256.Int {
	return b.balance(address)
}

func (b *testBackend) EvmBalanceAt(address common.Address, height abevm.EvmHeight) (uint256.Int, error) {
	return b.balanceAt(address, utils.Clamp[int64](height))
}

func (b *testBackend) EvmCodeAt(address common.Address, height abevm.EvmHeight) ([]byte, error) {
	return b.codeAt(address, utils.Clamp[int64](height))
}

func (b *testBackend) EvmStorageAt(address common.Address, key common.Hash, height abevm.EvmHeight) (common.Hash, error) {
	return b.storageAt(address, key, utils.Clamp[int64](height))
}

func (b *testBackend) EvmNonceAt(address common.Address, height abevm.EvmHeight) (uint64, error) {
	return b.transactionCountAt(address, utils.Clamp[int64](height))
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
		found, err := testHeader(optionalTestBlock(b.waitForEvmBlock(ctx, utils.Clamp[int64](height))))
		return found.Or(abevm.EvmBlockHeader{}), err
	}
	<-ctx.Done()
	return abevm.EvmBlockHeader{}, ctx.Err()
}

func (b *testBackend) EvmBlockNumber() utils.AtomicRecv[abevm.EvmHeight] {
	if b.blockNumberUpdates != nil {
		return utils.MapAtomicRecv(b.blockNumberUpdates(), utils.Clamp[abevm.EvmHeight])
	}
	var height abevm.EvmHeight
	if b.blockNumber != nil {
		height = utils.Clamp[abevm.EvmHeight](b.blockNumber())
	}
	head := utils.NewAtomicSend(height)
	return head.Subscribe()
}

func (b *testBackend) GenesisInitialHeight() abevm.EvmHeight {
	return utils.Clamp[abevm.EvmHeight](b.initialHeight)
}

func (b *testBackend) HighestFinalizedBlock() abevm.EvmHeight {
	return utils.Clamp[abevm.EvmHeight](b.highestFinalizedBlock)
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
	return b.callAt(ctx, msg, block.BlockRef())
}

func (b *testBackend) EvmEstimateGasAt(ctx context.Context, msg *core.Message, gasCap uint64, block abevm.EvmBlockHeader, overrides abevm.CallOverrides) (uint64, []byte, error) {
	b.gotOverrides = overrides
	return b.estimateGasAt(ctx, msg, gasCap, block.BlockRef())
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
	return b.estimateGasAfterCallsAt(ctx, calls, msg, gasCap, block.BlockRef())
}

func (b *testBackend) EvmCreateAccessList(ctx context.Context, msg *core.Message) (ethtypes.AccessList, *core.ExecutionResult, error) {
	return b.createAccessList(ctx, msg)
}

func (b *testBackend) EvmCreateAccessListAt(ctx context.Context, msg *core.Message, block abevm.EvmBlockHeader) (ethtypes.AccessList, *core.ExecutionResult, error) {
	return b.createAccessListAt(ctx, msg, block.BlockRef())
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
	get func(sdk.Context, common.Hash) (*evmtypes.Receipt, error)
}

func (s stubReceiptStore) GetReceipt(ctx sdk.Context, hash common.Hash) (*evmtypes.Receipt, error) {
	return s.get(ctx, hash)
}

// stubBlockStatsStore overrides GetBlockStats to answer ErrNotFound for each height in
// holeHeights, regardless of the wrapped store's real data.
type stubBlockStatsStore struct {
	receiptdb.GigaReceiptStore
	holeHeights map[uint64]bool
}

func (s stubBlockStatsStore) GetBlockStats(ctx sdk.Context, blockNumber uint64) (receipttypes.BlockStats, error) {
	if s.holeHeights[blockNumber] {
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
	blockNumber uint64,
) (utils.Option[[]receipttypes.ReceiptRecord], error) {
	return s.blockReceipts(blockNumber)
}

func testHeader(found utils.Option[*abevm.EvmBlock], err error) (utils.Option[abevm.EvmBlockHeader], error) {
	return found.Map(func(block *abevm.EvmBlock) abevm.EvmBlockHeader { return block.EvmBlockHeader }), err
}

func testTransactionCount(found utils.Option[*abevm.EvmBlock], err error) (utils.Option[uint], error) {
	return found.Map(func(block *abevm.EvmBlock) uint { return uint(len(block.Txs)) }), err
}

func testBlockSummary(found utils.Option[*abevm.EvmBlock], err error) (utils.Option[abevm.EvmBlockHeaderWithTxHashes], error) {
	if err != nil {
		return utils.None[abevm.EvmBlockHeaderWithTxHashes](), err
	}
	block, ok := found.Get()
	if !ok {
		return utils.None[abevm.EvmBlockHeaderWithTxHashes](), nil
	}
	summary := abevm.EvmBlockHeaderWithTxHashes{EvmBlockHeader: block.EvmBlockHeader, TxHashes: make([]common.Hash, len(block.Txs))}
	for i, tx := range block.Txs {
		decoded, err := decodeBlockTx(tx, utils.Clamp[int64](block.Height), i)
		if err != nil {
			return utils.None[abevm.EvmBlockHeaderWithTxHashes](), err
		}
		summary.TxHashes[i] = decoded.Hash()
		summary.TxBytes += uint64(len(tx))
	}
	return utils.Some(summary), nil
}

func (b *testBackend) HeaderByNumber(ctx context.Context, height utils.Option[abevm.EvmHeight]) (utils.Option[abevm.EvmBlockHeader], error) {
	return testHeader(b.BlockByNumber(ctx, height))
}

func (b *testBackend) BlockTxCountByNumber(ctx context.Context, height utils.Option[abevm.EvmHeight]) (utils.Option[uint], error) {
	return testTransactionCount(b.BlockByNumber(ctx, height))
}

func (b *testBackend) BlockHeaderWithTxHashesByNumber(ctx context.Context, height utils.Option[abevm.EvmHeight]) (utils.Option[abevm.EvmBlockHeaderWithTxHashes], error) {
	return testBlockSummary(b.BlockByNumber(ctx, height))
}

func (b *testBackend) HeaderByHash(ctx context.Context, hash common.Hash) (utils.Option[abevm.EvmBlockHeader], error) {
	return testHeader(b.BlockByHash(ctx, hash))
}

func (b *testBackend) BlockTxCountByHash(ctx context.Context, hash common.Hash) (utils.Option[uint], error) {
	return testTransactionCount(b.BlockByHash(ctx, hash))
}

func (b *testBackend) BlockHeaderWithTxHashesByHash(ctx context.Context, hash common.Hash) (utils.Option[abevm.EvmBlockHeaderWithTxHashes], error) {
	return testBlockSummary(b.BlockByHash(ctx, hash))
}
