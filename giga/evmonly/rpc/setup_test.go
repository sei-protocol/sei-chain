package rpc

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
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
	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash/receipttest"
	gigaconfig "github.com/sei-protocol/sei-chain/giga/config"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	"github.com/sei-protocol/sei-chain/sei-db/receipt_db/logfilter"
	receiptmetrics "github.com/sei-protocol/sei-chain/sei-db/receipt_db/metrics"
	receipttypes "github.com/sei-protocol/sei-chain/sei-db/receipt_db/types"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/rpc/coretypes"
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
	blockNumberUpdates func() utils.AtomicRecv[uint64]
	waitForEvmBlock    func(context.Context, int64) (*abevm.EvmBlock, error)
	baseFee            func() *big.Int
	block              func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error)
	blockByHash        func(context.Context, *coretypes.RequestBlockByHash) (*abevm.EvmBlock, error)
	blockNumber        func() uint64
	insertTx           func(context.Context, abevm.RawTx) (common.Hash, error)
	chainConfig        func() *params.ChainConfig
	chainID            func() uint64
	gasLimit           func() uint64
	minGasPrice        func() *big.Int
	nextBaseFee        func() *big.Int
	// baseFeesAt holds the outcome of looking up the base fee of each block EvmBaseFeesAt() reports, with every
	// other block pruned. Unset, every block runs at EvmBaseFee()'s.
	baseFeesAt   map[uint64]abevm.BaseFee
	pendingNonce func(context.Context, common.Address) (uint64, error)
	// initialHeight is the genesis InitialHeight GenesisInitialHeight reports.
	initialHeight int64
	// peerCount is the count PeerCount reports.
	peerCount int
	// highestFinalizedBlock is the height HighestFinalizedBlock reports.
	highestFinalizedBlock int64
	// epoch is what Epoch reports; nil reports an epoch with the default parameters.
	epoch *atypes.Epoch

	// holdState answers EvmHoldState; unset, it holds nothing and returns the block head.
	holdState func() (int64, func())

	balanceAt          func(common.Address, int64) (uint256.Int, error)
	codeAt             func(common.Address, int64) ([]byte, error)
	storageAt          func(common.Address, common.Hash, int64) (common.Hash, error)
	transactionCountAt func(common.Address, int64) (uint64, error)

	// gotOverrides is the overrides the last call or estimate ran with.
	gotOverrides abevm.CallOverrides

	callAt                  func(context.Context, *core.Message, abevm.BlockRef) (*core.ExecutionResult, error)
	estimateGasAt           func(context.Context, *core.Message, uint64, abevm.BlockRef) (uint64, []byte, error)
	estimateGasAfterCallsAt func(context.Context, []*core.Message, *core.Message, uint64, abevm.BlockRef) (uint64, []byte, error)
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

// storeReceipts writes receipts to store as block height, indexed in the given order.
func storeReceipts(
	t *testing.T,
	store receiptdb.GigaReceiptStore,
	height uint64,
	receipts ...receipthash.HashableReceipt,
) {
	t.Helper()
	require.NoError(t, store.SetReceipts(receiptContext(t.Context()), height, receipts))
}

// builtTransaction returns the signed transaction builder builds, its encoding, and its receipt.
func builtTransaction(
	t *testing.T,
	builder receipttest.DummyReceiptBuilder,
) (*ethtypes.Transaction, abevm.RawTx, receipthash.HashableReceipt) {
	t.Helper()
	tx, receipt := builder.Build(t)
	raw, err := tx.MarshalBinary()
	require.NoError(t, err)
	return tx, raw, receipt
}

// fillerReceipts returns count receipts of transfers that each used gasUsed gas and emitted no logs, for a test to
// write ahead of the receipt it reads. Their nonces lie above any other test transaction's, so their hashes are
// distinct.
func fillerReceipts(t *testing.T, count int, gasUsed uint64) []receipthash.HashableReceipt {
	t.Helper()
	receipts := make([]receipthash.HashableReceipt, count)
	for i := range receipts {
		//nolint:gosec // G115: small test counts.
		builder := receipttest.NewDummyReceiptBuilder(1_000_000 + uint64(i))
		builder.GasLimit, builder.GasUsed = max(builder.GasLimit, gasUsed), gasUsed
		_, receipts[i] = builder.Build(t)
	}
	return receipts
}

// txReceipt returns the receipt of a successful tx sent by from that used gasUsed gas and emitted no logs.
func txReceipt(
	t *testing.T,
	tx *ethtypes.Transaction,
	from common.Address,
	gasUsed uint64,
) receipthash.HashableReceipt {
	t.Helper()
	to := utils.None[common.Address]()
	if recipient := tx.To(); recipient != nil {
		to = utils.Some(*recipient)
	}
	receipt, err := receipthash.NewHashableReceipt(true, tx.Hash(), gasUsed, tx.Type(), from, to,
		utils.None[common.Address](), big.NewInt(0), nil)
	require.NoError(t, err)
	return receipt
}

// withStore sets backend's store and returns backend, for a one-line API construction.
func withStore(backend *testBackend, store receiptdb.GigaReceiptStore) *testBackend {
	backend.store = store
	return backend
}

func (b *testBackend) GetReceipt(
	ctx context.Context,
	txHash common.Hash,
) (utils.Option[receipthash.IndexedReceipt], error) {
	if b.store == nil {
		return utils.None[receipthash.IndexedReceipt](), receiptdb.ErrNotConfigured
	}
	return b.store.GetReceipt(receiptContext(ctx), txHash)
}

func (b *testBackend) GetBlockReceipts(
	_ context.Context,
	blockNumber uint64,
) (utils.Option[[]receipthash.IndexedReceipt], error) {
	if b.store == nil {
		return utils.None[[]receipthash.IndexedReceipt](), receiptdb.ErrNotConfigured
	}
	return b.store.GetBlockReceipts(blockNumber)
}

func (b *testBackend) BlockBloom(ctx context.Context, number uint64) (ethtypes.Bloom, error) {
	found, err := b.GetBlockReceipts(ctx, number)
	return receiptmetrics.LogsBloom(found.Or(nil)), err
}

func (b *testBackend) BlockStatsRange(
	ctx context.Context,
	from uint64,
	to uint64,
	percentiles []float64,
) (map[uint64]receipttypes.BlockStats, error) {
	return receiptdb.BlockStatsRange(receiptContext(ctx), b.store, from, to, percentiles)
}

func (b *testBackend) GetBlockStats(ctx context.Context, blockNumber uint64) (receipttypes.BlockStats, error) {
	if b.store == nil {
		return receipttypes.BlockStats{}, receiptdb.ErrNotFound
	}
	return b.store.GetBlockStats(receiptContext(ctx), blockNumber)
}

// LatestReceiptVersion answers 0 when store is unset, so a store-less backend always resolves
// as having nothing indexed.
func (b *testBackend) LatestReceiptVersion() uint64 {
	if b.store == nil {
		return 0
	}
	return b.store.LatestVersion()
}

// EarliestBlock answers the receipt store's floor: a testBackend has no archive.
func (b *testBackend) EarliestBlock(context.Context) uint64 {
	if b.store == nil {
		return 0
	}
	return b.store.EarliestVersion()
}

func (b *testBackend) ReceiptHead() utils.AtomicRecv[uint64] {
	if b.store == nil {
		send := utils.NewAtomicSend(uint64(0))
		return send.Subscribe()
	}
	return b.store.Head()
}

func (b *testBackend) FilterLogs(
	ctx context.Context,
	fromBlock uint64,
	toBlock uint64,
	crit filters.FilterCriteria,
	budget *logfilter.LogBudget,
) ([]*ethtypes.Log, error) {
	if b.store == nil {
		return nil, receiptdb.ErrNotConfigured
	}
	return b.store.FilterLogs(receiptContext(ctx), fromBlock, toBlock, crit, budget)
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
	GetReceipt(ctx context.Context, txHash common.Hash) (utils.Option[receipthash.IndexedReceipt], error)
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
		Sender:      stored.Receipt.From(),
		Index:       stored.TransactionIndex,
		BlockNumber: stored.BlockNumber,
		BlockHash:   block.Hash,
		BlockTime:   block.Time,
	}), nil
}

// storedTransactionReceipt returns hash's receipt from backend's receipt store and blocks, as a node without an
// archive serves it.
func storedTransactionReceipt(ctx context.Context, backend receiptStoreBackend, hash common.Hash) (utils.Option[*receipttypes.Receipt], error) {
	stored, block, err := lookupFinalizedTx(ctx, backend, hash)
	if err != nil || stored == nil {
		return utils.None[*receipttypes.Receipt](), err
	}
	return utils.Some(&receipttypes.Receipt{Receipt: *stored, BlockHash: block.Hash}), nil
}

// lookupFinalizedTx returns hash's stored receipt and the finalized block holding it, or a nil receipt when hash is
// unknown or its block is not yet finalized.
func lookupFinalizedTx(
	ctx context.Context,
	backend receiptStoreBackend,
	hash common.Hash,
) (*receipthash.IndexedReceipt, *abevm.EvmBlock, error) {
	found, err := backend.GetReceipt(ctx, hash)
	if err != nil {
		return nil, nil, fmt.Errorf("read transaction receipt: %w", err)
	}
	stored, ok := found.Get()
	switch {
	case !ok:
		return nil, nil, nil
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
	return &stored, block, nil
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
	return b.withTestBaseFee(ctx, result, err)
}

func (b *testBackend) BlockByHash(ctx context.Context, hash common.Hash) (utils.Option[*abevm.EvmBlock], error) {
	result, err := b.blockByHash(ctx, &coretypes.RequestBlockByHash{Hash: hash.Bytes()})
	return b.withTestBaseFee(ctx, result, err)
}

// withTestBaseFee returns a copy of block with its base fee set from EvmBaseFeeAt() when it carries none, as the
// node's backend does: None when that base fee is above the head, and an error when it is not held.
func (b *testBackend) withTestBaseFee(
	ctx context.Context,
	block *abevm.EvmBlock,
	err error,
) (utils.Option[*abevm.EvmBlock], error) {
	if err != nil || block == nil {
		return utils.None[*abevm.EvmBlock](), err
	}
	withFee := *block
	if withFee.BaseFee != nil {
		return utils.Some(&withFee), nil
	}
	baseFee, err := b.EvmBaseFeeAt(ctx, uint64(block.Height))
	if err != nil {
		return utils.None[*abevm.EvmBlock](), err
	}
	switch baseFee.Status {
	case abevm.BlockFound:
		withFee.BaseFee = baseFee.Fee
		return utils.Some(&withFee), nil
	case abevm.BlockAboveHead:
		return utils.None[*abevm.EvmBlock](), nil
	case abevm.BlockPruned:
		return utils.None[*abevm.EvmBlock](), &abevm.PrunedError{Height: utils.Clamp[int64](block.Height)}
	default:
		return utils.None[*abevm.EvmBlock](), fmt.Errorf("this node does not store the base fee of block %d",
			block.Height)
	}
}

func (b *testBackend) EvmHoldState() (int64, func()) {
	if b.holdState != nil {
		return b.holdState()
	}
	return utils.Clamp[int64](b.EvmBlockNumber().Load()), func() {}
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

// EvmBaseFeeAt answers the base fee EvmBaseFeesAt() reports for height.
func (b *testBackend) EvmBaseFeeAt(ctx context.Context, height uint64) (abevm.BaseFee, error) {
	fees, err := b.EvmBaseFeesAt(ctx, height, height)
	if err != nil {
		return abevm.BaseFee{}, fmt.Errorf("read the base fee of block %d: %w", height, err)
	}
	return fees[height], nil
}

// EvmBaseFeesAt answers what baseFeesAt holds for each block in [from, to], or EvmBaseFee() for each when it is unset.
func (b *testBackend) EvmBaseFeesAt(_ context.Context, from uint64, to uint64) (map[uint64]abevm.BaseFee, error) {
	fees := make(map[uint64]abevm.BaseFee)
	for height := from; height <= to; height++ {
		fee, ok := b.baseFeesAt[height]
		switch {
		case b.baseFeesAt == nil:
			fees[height] = foundBaseFee(b.EvmBaseFee())
		case ok:
			fees[height] = fee
		default:
			fees[height] = abevm.BaseFee{Status: abevm.BlockPruned}
		}
	}
	return fees, nil
}

// foundBaseFee returns the outcome of a base fee lookup that found fee.
func foundBaseFee(fee *big.Int) abevm.BaseFee {
	return abevm.BaseFee{Status: abevm.BlockFound, Fee: fee}
}

func (b *testBackend) EvmWaitForBlock(ctx context.Context, height int64) (*abevm.EvmBlock, error) {
	if b.waitForEvmBlock != nil {
		return b.waitForEvmBlock(ctx, height)
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func (b *testBackend) EvmBlockNumber() utils.AtomicRecv[uint64] {
	if b.blockNumberUpdates != nil {
		return b.blockNumberUpdates()
	}
	var height uint64
	if b.blockNumber != nil {
		height = b.blockNumber()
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

func (b *testBackend) Epoch() *atypes.Epoch {
	if b.epoch == nil {
		return testEpoch(atypes.DefaultEpochParams())
	}
	return b.epoch
}

// testEpoch returns the first epoch of a one-validator committee, with params.
func testEpoch(params *atypes.EpochParams) *atypes.Epoch {
	committee, _ := atypes.GenCommittee(utils.TestRng(), 1)
	return atypes.NewEpoch(0, 0, committee, params)
}

func (b *testBackend) PeerCount() int {
	return b.peerCount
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

func (b *testBackend) EvmEstimateGasAfterCallsAt(ctx context.Context, calls []*core.Message, msg *core.Message, gasCap uint64, block abevm.BlockRef, overrides abevm.CallOverrides) (uint64, []byte, error) {
	b.gotOverrides = overrides
	return b.estimateGasAfterCallsAt(ctx, calls, msg, gasCap, block)
}

func (b *testBackend) EvmCreateAccessListAt(ctx context.Context, msg *core.Message, block abevm.BlockRef) (ethtypes.AccessList, *core.ExecutionResult, error) {
	return b.createAccessListAt(ctx, msg, block)
}

func (b *testBackend) EvmGasLimit() uint64 {
	return b.gasLimit()
}

func (b *testBackend) EvmMinGasPrice() *big.Int {
	return b.minGasPrice()
}

func (b *testBackend) EvmPendingNonce(ctx context.Context, address common.Address) (uint64, error) {
	if b.pendingNonce == nil {
		return 0, abevm.ErrPendingNonceUnavailable
	}
	return b.pendingNonce(ctx, address)
}

// stubReceiptStore overrides GetReceipt on an otherwise real store so tests can inject a store error.
type stubReceiptStore struct {
	receiptdb.GigaReceiptStore
	get func(sdk.Context, common.Hash) (utils.Option[receipthash.IndexedReceipt], error)
}

func (s stubReceiptStore) GetReceipt(
	ctx sdk.Context,
	hash common.Hash,
) (utils.Option[receipthash.IndexedReceipt], error) {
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
	blockReceipts func(blockNumber uint64) (utils.Option[[]receipthash.IndexedReceipt], error)
}

func (s stubBlockReceiptsStore) GetBlockReceipts(
	blockNumber uint64,
) (utils.Option[[]receipthash.IndexedReceipt], error) {
	return s.blockReceipts(blockNumber)
}
