package rpc

import (
	"context"
	"fmt"
	"math"
	"math/big"
	"sync"

	"github.com/sei-protocol/sei-chain/sei-db/archive"

	ethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/sei-protocol/sei-chain/giga/evmonly"

	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"

	gigaconfig "github.com/sei-protocol/sei-chain/giga/config"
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
	fixtureMu          *sync.Mutex
	fixtureBlocks      map[abevm.EvmHeight]*abevm.EvmBlock
	transactions       func(context.Context, atypes.RoadHeight, []common.Hash) ([]abevm.RawTx, error)
	blockNumberUpdates func() utils.AtomicRecv[abevm.EvmHeight]
	metadataByHeight   func(context.Context, abevm.EvmHeight) (*abevm.EvmBlock, error)
	balance            func(common.Address) uint256.Int
	baseFee            func() *big.Int
	block              func(context.Context, *coretypes.RequestBlockInfo) (*abevm.EvmBlock, error)
	blockByHash        func(context.Context, *coretypes.RequestBlockByHash) (*abevm.EvmBlock, error)
	blockNumber        func() uint64
	insertTx           func(context.Context, abevm.RawTx) (common.Hash, error)
	call               func(context.Context, *core.Message) (*core.ExecutionResult, error)
	chainConfig        func() *params.ChainConfig
	chainID            func() abevm.ChainID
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
	// syncStatus is the local synchronization progress.
	syncStatus atypes.SyncStatus

	balanceAt          func(common.Address, abevm.EvmHeight) (uint256.Int, error)
	codeAt             func(common.Address, abevm.EvmHeight) ([]byte, error)
	storageAt          func(common.Address, common.Hash, abevm.EvmHeight) (common.Hash, error)
	transactionCountAt func(common.Address, abevm.EvmHeight) (uint64, error)

	// gotOverrides is the overrides the last call or estimate ran with.
	gotOverrides abevm.CallOverrides

	callAt                  func(context.Context, *core.Message, abevm.EvmBlockHeader) (*core.ExecutionResult, error)
	estimateGasAt           func(context.Context, *core.Message, uint64, abevm.EvmBlockHeader) (uint64, []byte, error)
	estimateGasAfterCalls   func(context.Context, []*core.Message, *core.Message, uint64) (uint64, []byte, error)
	estimateGasAfterCallsAt func(context.Context, []*core.Message, *core.Message, uint64, abevm.EvmBlockHeader) (uint64, []byte, error)
	createAccessList        func(context.Context, *core.Message) (ethtypes.AccessList, *core.ExecutionResult, error)
	createAccessListAt      func(context.Context, *core.Message, abevm.EvmBlockHeader) (ethtypes.AccessList, *core.ExecutionResult, error)

	blockContext  func(abevm.EvmBlockHeader, vm.StateDB) (vm.BlockContext, error)
	stateAt       func(context.Context, utils.Option[abevm.EvmHeight]) (vm.SeiStateDB, func(), error)
	stateBeforeTx func(context.Context, abevm.EvmBlockHeader, []abevm.RawTx) (vm.SeiStateDB, func(), error)
}

func (b *testBackend) EvmTransactions(ctx context.Context, height atypes.RoadHeight, hashes []common.Hash) ([]abevm.RawTx, error) {
	if b.transactions != nil {
		return b.transactions(ctx, height, hashes)
	}
	block := b.fixtureBlock(abevm.EvmHeight(height))
	if block == nil {
		value := coretypes.Int64(height)
		var err error
		block, err = b.block(ctx, &coretypes.RequestBlockInfo{Height: &value})
		if err != nil {
			return nil, err
		}
		if block == nil {
			return nil, fmt.Errorf("RoadBlock %d is unavailable", height)
		}
	}
	byHash := make(map[common.Hash]abevm.RawTx, len(block.Txs))
	for _, raw := range block.Txs {
		byHash[raw.Hash()] = raw
	}
	txs := make([]abevm.RawTx, len(hashes))
	for i, hash := range hashes {
		txs[i] = byHash[hash]
	}
	return txs, nil
}

func (b *testBackend) EvmBlockContext(block abevm.EvmBlockHeader, state vm.StateDB) (vm.BlockContext, error) {
	return b.blockContext(block, state)
}

func (b *testBackend) EvmStateAt(ctx context.Context, height utils.Option[abevm.EvmHeight]) (vm.SeiStateDB, func(), error) {
	return b.stateAt(ctx, height)
}

func (b *testBackend) EvmStateBeforeTx(ctx context.Context, block abevm.EvmBlockHeader, txs []abevm.RawTx) (vm.SeiStateDB, func(), error) {
	return b.stateBeforeTx(ctx, block, txs)
}

func (b *testBackend) InsertTx(ctx context.Context, tx abevm.RawTx) (common.Hash, error) {
	return b.insertTx(ctx, tx)
}

func (b *testBackend) EvmBalance(address common.Address) uint256.Int {
	return b.balance(address)
}

func (b *testBackend) EvmBalanceAt(address common.Address, height abevm.EvmHeight) (uint256.Int, error) {
	return b.balanceAt(address, height)
}

func (b *testBackend) EvmCodeAt(address common.Address, height abevm.EvmHeight) ([]byte, error) {
	return b.codeAt(address, height)
}

func (b *testBackend) EvmStorageAt(address common.Address, key common.Hash, height abevm.EvmHeight) (common.Hash, error) {
	return b.storageAt(address, key, height)
}

func (b *testBackend) EvmNonceAt(address common.Address, height abevm.EvmHeight) (uint64, error) {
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

func (b *testBackend) SyncStatus() atypes.SyncStatus {
	return b.syncStatus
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
	blockReceipts func(blockNumber abevm.EvmHeight) (utils.Option[[]receipttypes.ReceiptRecord], error)
}

func (s stubBlockReceiptsStore) GetBlockReceipts(
	blockNumber abevm.EvmHeight,
) (utils.Option[[]receipttypes.ReceiptRecord], error) {
	return s.blockReceipts(blockNumber)
}

// blockFixtureStore supplies metadata for RPC tests whose block fixtures are callbacks.
type blockFixtureStore struct {
	receiptdb.GigaReceiptStore
	backend *testBackend
}

func fixtureStore(backend Backend, store receiptdb.GigaReceiptStore) receiptdb.GigaReceiptStore {
	if store == nil {
		store = evmonly.NewMemoryReceiptStore()
	}
	if _, ok := store.(*blockFixtureStore); ok {
		return store
	}
	if b, ok := backend.(*testBackend); ok {
		if b.fixtureMu == nil {
			b.fixtureMu = new(sync.Mutex)
		}
		if b.blockNumber == nil && b.blockNumberUpdates == nil {
			b.blockNumber = func() uint64 {
				head := uint64(store.LatestVersion())
				if b.block != nil || b.blockByHash != nil {
					head = max(head, 9, uint64(b.initialHeight))
				}
				return head
			}
		}
		return &blockFixtureStore{GigaReceiptStore: store, backend: b}
	}
	return store
}

func (s *blockFixtureStore) GetBlockMetadata(ctx context.Context, height abevm.EvmHeight) (utils.Option[receiptdb.BlockMetadata], error) {
	if s.backend.metadataByHeight != nil {
		block, err := s.backend.metadataByHeight(ctx, height)
		return s.metadata(ctx, block, err)
	}
	if s.backend.block == nil {
		return s.GigaReceiptStore.GetBlockMetadata(ctx, height)
	}
	value := coretypes.Int64(height)
	block, err := s.backend.block(ctx, &coretypes.RequestBlockInfo{Height: &value})
	return s.metadata(ctx, block, err)
}

func (s *blockFixtureStore) GetBlockMetadataByHash(ctx context.Context, hash common.Hash) (utils.Option[receiptdb.BlockMetadata], error) {
	if s.backend.blockByHash == nil {
		return s.GigaReceiptStore.GetBlockMetadataByHash(ctx, hash)
	}
	block, err := s.backend.blockByHash(ctx, &coretypes.RequestBlockByHash{Hash: hash.Bytes()})
	return s.metadata(ctx, block, err)
}

func (s *blockFixtureStore) metadata(ctx context.Context, block *abevm.EvmBlock, err error) (utils.Option[receiptdb.BlockMetadata], error) {
	if err != nil || block == nil {
		return utils.None[receiptdb.BlockMetadata](), err
	}
	if block.Height > math.MaxInt64 {
		return utils.None[receiptdb.BlockMetadata](), fmt.Errorf("block height %d exceeds int64 range", block.Height)
	}
	fee, err := blockBaseFee(ctx, s.backend, s.GigaReceiptStore, block.Height)
	if err != nil {
		return utils.None[receiptdb.BlockMetadata](), err
	}
	baseFee, overflow := uint256.FromBig(fee)
	if overflow || fee.Sign() < 0 {
		return utils.None[receiptdb.BlockMetadata](), fmt.Errorf("block %d base fee must fit in an unsigned 256-bit integer", block.Height)
	}
	gasUsed, bloom, err := blockTotals(ctx, s.GigaReceiptStore, block)
	if err != nil {
		return utils.None[receiptdb.BlockMetadata](), err
	}
	s.backend.fixtureMu.Lock()
	if s.backend.fixtureBlocks == nil {
		s.backend.fixtureBlocks = make(map[abevm.EvmHeight]*abevm.EvmBlock)
	}
	s.backend.fixtureBlocks[block.Height] = block
	s.backend.fixtureMu.Unlock()
	header := block.EvmBlockHeader
	header.BaseFee = *baseFee
	header.GasLimit = math.MaxUint64
	if s.backend.gasLimit != nil {
		header.GasLimit = s.backend.gasLimit()
	}
	header.GasUsed = gasUsed
	header.LogsBloom = bloom
	return utils.Some(receiptdb.BlockMetadata{EvmBlockHeader: header, Hash: block.Hash, RoadHeight: atypes.RoadHeight(block.Height)}), nil
}

func newFixtureHandler(backend Backend, store receiptdb.GigaReceiptStore, limits gigaconfig.RPCConfig, opts ...Option) (*ethrpc.Server, error) {
	return newHandler(backend, fixtureStore(backend, store), limits, opts...)
}

func (s *blockFixtureStore) GetBlockTxHashes(height abevm.EvmHeight) (utils.Option[[]common.Hash], error) {
	block := s.backend.fixtureBlock(height)
	if block == nil {
		return s.GigaReceiptStore.GetBlockTxHashes(height)
	}
	hashes := make([]common.Hash, len(block.Txs))
	for i, raw := range block.Txs {
		hashes[i] = raw.Hash()
	}
	return utils.Some(hashes), nil
}

func (b *testBackend) fixtureBlock(height abevm.EvmHeight) *abevm.EvmBlock {
	if b.fixtureMu == nil {
		return nil
	}
	b.fixtureMu.Lock()
	defer b.fixtureMu.Unlock()
	return b.fixtureBlocks[height]
}

func fixtureTxAPI(backend *testBackend, store receiptdb.GigaReceiptStore, history archive.ArchivalReader) *txAPI {
	return &txAPI{backend: backend, store: fixtureStore(backend, store), history: history}
}
