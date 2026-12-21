package evmrpc

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/semaphore"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/eth"
	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/ethereum/go-ethereum/eth/tracers/tracersutils"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/export"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/sei-protocol/sei-chain/app/legacyabci"
	"github.com/sei-protocol/sei-chain/precompiles/wasmd"
	"github.com/sei-protocol/sei-chain/sei-cosmos/baseapp"
	"github.com/sei-protocol/sei-chain/sei-cosmos/client"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	govkeeper "github.com/sei-protocol/sei-chain/sei-cosmos/x/gov/keeper"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	abci "github.com/sei-protocol/sei-chain/sei-tendermint/abci/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/rpc/coretypes"
	tmtypes "github.com/sei-protocol/sei-chain/sei-tendermint/types"
	"github.com/sei-protocol/sei-chain/utils"
	"github.com/sei-protocol/sei-chain/x/evm/keeper"
	"github.com/sei-protocol/sei-chain/x/evm/state"
	"github.com/sei-protocol/sei-chain/x/evm/types"
	"github.com/sei-protocol/sei-chain/x/evm/types/ethtx"
)

type CtxIsWasmdPrecompileCallKeyType string

const CtxIsWasmdPrecompileCallKey CtxIsWasmdPrecompileCallKeyType = "CtxIsWasmdPrecompileCallKey"

type SimulationAPI struct {
	backend        *Backend
	connectionType ConnectionType
	requestLimiter *semaphore.Weighted
}

func NewSimulationAPI(
	ctxProvider func(int64) sdk.Context,
	keeper *keeper.Keeper,
	beginBlockKeepers legacyabci.BeginBlockKeepers,
	txConfigProvider func(int64) client.TxConfig,
	tmClient client.LocalClient,
	config *SimulateConfig,
	app *baseapp.BaseApp,
	antehandler sdk.AnteHandler,
	connectionType ConnectionType,
	globalBlockCache BlockCache,
	cacheCreationMutex *sync.Mutex,
	watermarks *WatermarkManager,
) *SimulationAPI {
	api := &SimulationAPI{
		backend:        NewBackend(ctxProvider, keeper, beginBlockKeepers, txConfigProvider, tmClient, config, app, antehandler, globalBlockCache, cacheCreationMutex, watermarks),
		connectionType: connectionType,
	}
	if config.MaxConcurrentSimulationCalls > 0 {
		api.requestLimiter = semaphore.NewWeighted(int64(config.MaxConcurrentSimulationCalls))
	}
	return api
}

type AccessListResult struct {
	Accesslist *ethtypes.AccessList `json:"accessList"`
	Error      string               `json:"error,omitempty"`
	GasUsed    hexutil.Uint64       `json:"gasUsed"`
}

func (s *SimulationAPI) CreateAccessList(ctx context.Context, args export.TransactionArgs, blockNrOrHash *rpc.BlockNumberOrHash) (result *AccessListResult, returnErr error) {
	startTime := time.Now()
	defer func() {
		recordMetricsWithError(ctx, "eth_createAccessList", s.connectionType, startTime, returnErr, recover())
	}()
	/* ---------- fail‑fast limiter ---------- */
	if s.requestLimiter != nil {
		if !s.requestLimiter.TryAcquire(1) {
			returnErr = errors.New("eth_createAccessList rejected due to rate limit: server busy")
			return
		}
		defer s.requestLimiter.Release(1)
	}
	bNrOrHash := rpc.BlockNumberOrHashWithNumber(rpc.PendingBlockNumber)
	if blockNrOrHash != nil {
		bNrOrHash = *blockNrOrHash
	}
	ctx = context.WithValue(ctx, CtxIsWasmdPrecompileCallKey, wasmd.IsWasmdCall(args.To))
	acl, gasUsed, vmerr, err := export.AccessList(ctx, s.backend, bNrOrHash, args, nil)
	if err != nil {
		return nil, err
	}
	result = &AccessListResult{Accesslist: &acl, GasUsed: hexutil.Uint64(gasUsed)}
	if vmerr != nil {
		result.Error = vmerr.Error()
	}
	return result, nil
}

func (s *SimulationAPI) EstimateGas(ctx context.Context, args export.TransactionArgs, blockNrOrHash *rpc.BlockNumberOrHash, overrides *export.StateOverride) (result hexutil.Uint64, returnErr error) {
	startTime := time.Now()
	defer func() {
		recordMetricsWithError(ctx, "eth_estimateGas", s.connectionType, startTime, returnErr, recover())
	}()
	if returnErr = validateStateOverrides(overrides, s.backend.MaxStateOverrideAccounts(), s.backend.MaxStateOverrideSlots()); returnErr != nil {
		return
	}
	/* ---------- fail‑fast limiter ---------- */
	if s.requestLimiter != nil {
		if !s.requestLimiter.TryAcquire(1) {
			returnErr = errors.New("eth_estimateGas rejected due to rate limit: server busy")
			return
		}
		defer s.requestLimiter.Release(1)
	}
	bNrOrHash := rpc.BlockNumberOrHashWithNumber(rpc.LatestBlockNumber)
	if blockNrOrHash != nil {
		bNrOrHash = *blockNrOrHash
	}
	ctx = context.WithValue(ctx, CtxIsWasmdPrecompileCallKey, wasmd.IsWasmdCall(args.To))
	estimate, err := export.DoEstimateGas(ctx, s.backend, args, bNrOrHash, overrides, nil, s.backend.RPCGasCap())
	return estimate, err
}

func (s *SimulationAPI) EstimateGasAfterCalls(ctx context.Context, args export.TransactionArgs, calls []export.TransactionArgs, blockNrOrHash *rpc.BlockNumberOrHash, overrides *export.StateOverride) (result hexutil.Uint64, returnErr error) {
	startTime := time.Now()
	defer func() {
		recordMetricsWithError(ctx, "eth_estimateGasAfterCalls", s.connectionType, startTime, returnErr, recover())
	}()
	// Reject over-sized requests early, before any state wrapping or resource acquisition.
	if maxCalls := s.backend.MaxEstimateGasCalls(); maxCalls > 0 && len(calls) > maxCalls {
		returnErr = fmt.Errorf("eth_estimateGasAfterCalls: too many calls (%d > %d)", len(calls), maxCalls)
		return
	}
	if returnErr = validateStateOverrides(overrides, s.backend.MaxStateOverrideAccounts(), s.backend.MaxStateOverrideSlots()); returnErr != nil {
		return
	}
	/* ---------- fail‑fast limiter ---------- */
	if s.requestLimiter != nil {
		if !s.requestLimiter.TryAcquire(1) {
			returnErr = errors.New("eth_estimateGasAfterCalls rejected due to rate limit: server busy")
			return
		}
		defer s.requestLimiter.Release(1)
	}
	bNrOrHash := rpc.BlockNumberOrHashWithNumber(rpc.LatestBlockNumber)
	if blockNrOrHash != nil {
		bNrOrHash = *blockNrOrHash
	}
	ctx = context.WithValue(ctx, CtxIsWasmdPrecompileCallKey, wasmd.IsWasmdCall(args.To))
	// Overrides apply only through prior calls.
	if len(calls) == 0 {
		overrides = nil
	}
	estimate, err := export.DoEstimateGasAfterCalls(ctx, s.backend, args, calls, bNrOrHash, overrides, s.backend.RPCEVMTimeout(), s.backend.RPCGasCap())
	return estimate, err
}

func (s *SimulationAPI) Call(ctx context.Context, args export.TransactionArgs, blockNrOrHash *rpc.BlockNumberOrHash, overrides *export.StateOverride, blockOverrides *export.BlockOverrides) (result hexutil.Bytes, returnErr error) {
	startTime := time.Now()
	defer func() {
		recordMetricsWithError(ctx, "eth_call", s.connectionType, startTime, returnErr, recover())
	}()
	if returnErr = validateStateOverrides(overrides, s.backend.MaxStateOverrideAccounts(), s.backend.MaxStateOverrideSlots()); returnErr != nil {
		return
	}
	/* ---------- fail‑fast limiter ---------- */
	if s.requestLimiter != nil {
		if !s.requestLimiter.TryAcquire(1) {
			returnErr = errors.New("eth_call rejected due to rate limit: server busy")
			return
		}
		defer s.requestLimiter.Release(1)
	}
	defer func() {
		if r := recover(); r != nil {
			if strings.Contains(fmt.Sprintf("%s", r), "Int overflow") {
				returnErr = errors.New("error: balance override overflow")
			} else {
				returnErr = fmt.Errorf("something went wrong: %v", r)
			}
		}
	}()
	if blockNrOrHash == nil {
		latest := rpc.BlockNumberOrHashWithNumber(rpc.LatestBlockNumber)
		blockNrOrHash = &latest
	}
	ctx = context.WithValue(ctx, CtxIsWasmdPrecompileCallKey, wasmd.IsWasmdCall(args.To))
	callResult, err := export.DoCall(ctx, s.backend, args, *blockNrOrHash, overrides, blockOverrides, s.backend.RPCEVMTimeout(), s.backend.RPCGasCap())
	if err != nil {
		return nil, err
	}
	// If the result contains a revert reason, try to unpack and return it.
	if len(callResult.Revert()) > 0 {
		return nil, NewRevertError(callResult)
	}
	return callResult.Return(), callResult.Err
}

func NewRevertError(result *core.ExecutionResult) *RevertError {
	reason, errUnpack := abi.UnpackRevert(result.Revert())
	err := errors.New("execution reverted")
	if errUnpack == nil {
		err = fmt.Errorf("execution reverted: %v", reason)
	}
	return &RevertError{
		error:  err,
		reason: hexutil.Encode(result.Revert()),
	}
}

// RevertError is an API error that encompasses an EVM revertal with JSON error
// code and a binary data blob.
type RevertError struct {
	error
	reason string // revert reason hex encoded
}

// ErrorCode returns the JSON error code for a revertal.
// See: https://github.com/ethereum/wiki/wiki/JSON-RPC-Error-Codes-Improvement-Proposal
func (e *RevertError) ErrorCode() int {
	return 3
}

// ErrorData returns the hex encoded revert reason.
func (e *RevertError) ErrorData() any {
	return e.reason
}

type SimulateConfig struct {
	GasCap                       uint64
	EVMTimeout                   time.Duration
	MaxConcurrentSimulationCalls int
	MaxEstimateGasCalls          int
	MaxStateOverrideAccounts     int
	MaxStateOverrideSlots        int
}

var (
	_ tracers.Backend         = (*Backend)(nil)
	_ tracers.FailedTxBackend = (*Backend)(nil)
)

type Backend struct {
	*eth.EthAPIBackend
	ctxProvider        func(int64) sdk.Context
	traceCtxProvider   TraceContextProvider
	txConfigProvider   func(int64) client.TxConfig
	keeper             *keeper.Keeper
	tmClient           client.LocalClient
	config             *SimulateConfig
	app                *baseapp.BaseApp
	beginBlockKeepers  legacyabci.BeginBlockKeepers
	antehandler        sdk.AnteHandler
	globalBlockCache   BlockCache
	cacheCreationMutex *sync.Mutex
	watermarks         *WatermarkManager
}

type TraceContextProvider func(int64) (sdk.Context, func())

func NewBackend(
	ctxProvider func(int64) sdk.Context,
	keeper *keeper.Keeper,
	beginBlockKeepers legacyabci.BeginBlockKeepers,
	txConfigProvider func(int64) client.TxConfig,
	tmClient client.LocalClient,
	config *SimulateConfig,
	app *baseapp.BaseApp,
	antehandler sdk.AnteHandler,
	globalBlockCache BlockCache,
	cacheCreationMutex *sync.Mutex,
	watermarks *WatermarkManager,
) *Backend {
	return &Backend{
		ctxProvider:        ctxProvider,
		traceCtxProvider:   defaultTraceContextProvider(ctxProvider),
		keeper:             keeper,
		beginBlockKeepers:  beginBlockKeepers,
		txConfigProvider:   txConfigProvider,
		tmClient:           tmClient,
		config:             config,
		app:                app,
		antehandler:        antehandler,
		globalBlockCache:   globalBlockCache,
		cacheCreationMutex: cacheCreationMutex,
		watermarks:         watermarks,
	}
}

func defaultTraceContextProvider(ctxProvider func(int64) sdk.Context) TraceContextProvider {
	return func(height int64) (sdk.Context, func()) {
		return ctxProvider(height), func() {}
	}
}

// traceCtxAtHeight is ctxAtHeight for a TraceContextProvider: it also returns the context's release
// function, which is nil on error.
func traceCtxAtHeight(ctxProvider TraceContextProvider, height int64) (sdk.Context, func(), error) {
	var release func()
	ctx, err := ctxAtHeight(func(h int64) sdk.Context {
		ctx, r := ctxProvider(h)
		release = r
		return ctx
	}, height)
	return ctx, release, err
}

func (b *Backend) isV65ActiveAtHeight(height int64) bool {
	ctx := b.ctxProvider(LatestCtxHeight).WithGasMeter(sdk.NewInfiniteGasMeter(1, 1))
	return b.keeper.UpgradeKeeper().IsUpgradeActiveAtHeight(ctx, "v6.5", height)
}

func (b *Backend) isV67ActiveAtHeight(height int64) bool {
	ctx := b.ctxProvider(LatestCtxHeight).WithGasMeter(sdk.NewInfiniteGasMeter(1, 1))
	return b.keeper.UpgradeKeeper().IsUpgradeActiveAtHeight(ctx, "v6.7", height)
}

func (b *Backend) isV68ActiveAtHeight(height int64) bool {
	ctx := b.ctxProvider(LatestCtxHeight).WithGasMeter(sdk.NewInfiniteGasMeter(1, 1))
	return b.keeper.UpgradeKeeper().IsUpgradeActiveAtHeight(ctx, "v6.8", height)
}

func (b *Backend) SetTraceContextProvider(provider TraceContextProvider) {
	if provider != nil {
		b.traceCtxProvider = provider
	}
}

func (b *Backend) isLatest(ctx context.Context, x rpc.BlockNumberOrHash) (bool, error) {
	if x.BlockHash != nil {
		return false, nil
	}
	if x.BlockNumber == nil {
		return true, nil
	}
	resolved, err := getBlockNumber(ctx, b.tmClient, *x.BlockNumber)
	return resolved == nil, err
}

func (b *Backend) StateAndHeaderByNumber(ctx context.Context, number rpc.BlockNumber) (vm.SeiStateDB, *ethtypes.Header, error) {
	return b.StateAndHeaderByNumberOrHash(ctx, rpc.BlockNumberOrHashWithNumber(number))
}

func (b *Backend) StateAndHeaderByNumberOrHash(ctx context.Context, blockNrOrHash rpc.BlockNumberOrHash) (vm.SeiStateDB, *ethtypes.Header, error) {
	ctxProvider := withRequestContext(ctx, b.ctxProvider)
	sdkCtx := ctxProvider(LatestCtxHeight)
	zeroExcessBlobGas := uint64(0)
	header := &ethtypes.Header{
		Difficulty:    common.Big0,
		Number:        big.NewInt(sdkCtx.BlockHeight()),
		BaseFee:       b.keeper.GetNextBaseFeePerGas(sdkCtx).TruncateInt().BigInt(),
		GasLimit:      keeper.DefaultBlockGasLimit,
		Time:          toUint64(sdkCtx.BlockTime().Unix()), //nolint:gosec
		ExcessBlobGas: &zeroExcessBlobGas,
	}
	isLatest, err := b.isLatest(ctx, blockNrOrHash)
	if err != nil {
		return nil, nil, err
	}
	if !isLatest || sdkCtx.BlockHeight() > 0 {
		tmBlock, isLatest, err := b.getBlockByNumberOrHash(ctx, blockNrOrHash)
		if err != nil {
			return nil, nil, err
		}
		header.Number = big.NewInt(tmBlock.Block.Height)
		header.Time = toUint64(tmBlock.Block.Time.Unix())
		header.ParentHash = common.BytesToHash(tmBlock.BlockID.Hash)
		header.MixDigest = types.PrevRandao(tmBlock.Block.Time)
		// A call at a block runs at that block's own base fee, as go-ethereum does.
		header.BaseFee, err = pickHeadBaseFee(b.keeper.GetNextBaseFeePerGas, ctxProvider, tmBlock.Block.Height)
		if err != nil {
			return nil, nil, err
		}
		sdkCtx, err = ctxAtHeight(ctxProvider, tmBlock.Block.Height)
		if err != nil {
			return nil, nil, err
		}
		if !isLatest {
			if err := CheckVersion(sdkCtx, b.keeper); err != nil {
				return nil, nil, err
			}
		}
	}
	isWasmdCall, ok := ctx.Value(CtxIsWasmdPrecompileCallKey).(bool)
	sdkCtx = sdkCtx.WithIsEVM(true).WithEVMEntryViaWasmdPrecompile(ok && isWasmdCall)
	if cp := sdkCtx.ConsensusParams(); cp != nil && cp.Block != nil {
		header.GasLimit = uint64(cp.Block.MaxGas) //nolint:gosec
	}
	return state.NewDBImpl(sdkCtx, b.keeper, true), header, nil
}

func (b *Backend) GetTransaction(ctx context.Context, txHash common.Hash) (found bool, tx *ethtypes.Transaction, blockHash common.Hash, blockNumber uint64, index uint64, err error) {
	receipt, err := readStoreAtHeight(ctx, LatestCtxHeight, b.ctxProvider, func(sdkCtx sdk.Context) (*types.Receipt, error) {
		return b.keeper.GetReceipt(sdkCtx, txHash)
	})
	if errors.Is(err, receiptdb.ErrNotFound) {
		return false, nil, common.Hash{}, 0, 0, nil
	}
	if err != nil {
		return false, nil, common.Hash{}, 0, 0, err
	}
	if receipt.BlockNumber > uint64(math.MaxInt64) {
		return false, nil, common.Hash{}, 0, 0, errors.New("block number exceeds int64 max value")
	}

	txHeight := int64(receipt.BlockNumber)
	block, err := blockByNumberRespectingWatermarks(ctx, b.tmClient, b.watermarks, &txHeight, 1)
	if err != nil {
		return false, nil, common.Hash{}, 0, 0, err
	}
	if int(receipt.TransactionIndex) >= len(block.Block.Txs) {
		return false, nil, common.Hash{}, 0, 0, errors.New("transaction index out of range")
	}
	txIndex := hexutil.Uint(receipt.TransactionIndex)
	tmTx := block.Block.Txs[txIndex]
	tx = getEthTxForTxBz(tmTx, traceCompatTxDecoder(
		b.txConfigProvider(block.Block.Height),
		b.isV65ActiveAtHeight(block.Block.Height),
		b.isV67ActiveAtHeight(block.Block.Height),
	))
	// Use BlockID.Hash rather than Header.Hash(): under CometBFT they
	// are equal, but under Autobahn the Block.Header returned by /block
	// is sparse (the GigaRouter's translateGlobalBlock only populates
	// ChainID/Height/Time), so Header.Hash() recomputes a Merkle root
	// that doesn't match any stored value — and downstream
	// debug_traceTransaction fails with "block not found by hash" when
	// it tries to round-trip this value through BlockByHash.
	// BlockID.Hash carries the actual block hash that the EVM receipt
	// store recorded during FinalizeBlock: same on both engines,
	// correct under both.
	blockHash = common.BytesToHash(block.BlockID.Hash)
	return true, tx, blockHash, uint64(txHeight), uint64(txIndex), nil //nolint:gosec
}

// GetCanonicalTransaction returns the transaction with txHash and its location; lookup
// errors are reported as not found.
func (b *Backend) GetCanonicalTransaction(txHash common.Hash) (bool, *ethtypes.Transaction, common.Hash, uint64, uint64) {
	found, tx, blockHash, blockNumber, index, err := b.GetTransaction(context.Background(), txHash)
	if err != nil || !found {
		return false, nil, common.Hash{}, 0, 0
	}
	return true, tx, blockHash, blockNumber, index
}

// TxIndexDone reports true, so an unknown transaction hash reads as not found.
func (b *Backend) TxIndexDone() bool {
	return true
}

func (b *Backend) ChainDb() ethdb.Database {
	panic("implement me")
}

func (b Backend) BlockByNumber(ctx context.Context, bn rpc.BlockNumber) (*ethtypes.Block, error) {
	block, _, err := b.BlockWithTraceMetadataByNumber(ctx, bn)
	return block, err
}

func (b Backend) BlockByHash(ctx context.Context, hash common.Hash) (*ethtypes.Block, error) {
	block, _, err := b.BlockWithTraceMetadataByHash(ctx, hash)
	return block, err
}

func (b Backend) BlockWithTraceMetadataByNumber(ctx context.Context, bn rpc.BlockNumber) (*ethtypes.Block, []tracersutils.TraceBlockMetadata, error) {
	heightPtr, err := getBlockNumber(ctx, b.tmClient, bn)
	if err != nil {
		return nil, nil, err
	}
	tmBlock, err := blockByNumberRespectingWatermarks(ctx, b.tmClient, b.watermarks, heightPtr, 1)
	if err != nil {
		return nil, nil, err
	}
	ctxProvider := withRequestContext(ctx, b.ctxProvider)
	sdkCtx := ctxProvider(LatestCtxHeight)
	var txs []*ethtypes.Transaction
	var metadata []tracersutils.TraceBlockMetadata
	traceTxConfigProvider := traceCompatTxConfigProvider(b.txConfigProvider, b.isV65ActiveAtHeight, b.isV67ActiveAtHeight)
	msgs, err := filterTransactions(b.keeper, ctxProvider, traceTxConfigProvider, tmBlock, false, b.cacheCreationMutex, b.globalBlockCache)
	if err != nil {
		return nil, nil, err
	}
	idxToMsgs := make(map[int]sdk.Msg, len(msgs))
	for _, msg := range msgs {
		idxToMsgs[msg.index] = msg.msg
	}
	height := tmBlock.Block.Height
	decoder := traceCompatTxDecoder(
		b.txConfigProvider(height),
		b.isV65ActiveAtHeight(height),
		b.isV67ActiveAtHeight(height),
	)
	for i := range tmBlock.Block.Txs {
		decoded, err := decoder(tmBlock.Block.Txs[i])
		if err != nil {
			return nil, nil, err
		}
		isPrioritized := utils.IsTxPrioritized(decoded)
		if isPrioritized {
			continue
		}
		shouldTrace := false
		if msg, ok := idxToMsgs[i]; ok {
			switch m := msg.(type) {
			case *types.MsgEVMTransaction:
				if m.IsAssociateTx() {
					continue
				}
				ethtx, _ := m.AsTransaction()
				if ethtx == nil {
					// AsTransaction may return nil if it fails to unpack the tx data.
					continue
				}
				receipt, found := getOrSetCachedReceipt(b.cacheCreationMutex, b.globalBlockCache, sdkCtx, b.keeper, tmBlock, ethtx.Hash())
				if !found {
					continue
				}
				TraceReceiptIfApplicable(ctx, receipt)
				shouldTrace = true
				metadata = append(metadata, tracersutils.TraceBlockMetadata{
					ShouldIncludeInTraceResult: true,
					IdxInEthBlock:              len(txs),
				})
				txs = append(txs, ethtx)
			}
		}
		if !shouldTrace {
			txBytes := tmBlock.Block.Txs[i]
			txHash := sha256.Sum256(txBytes)
			metadata = append(metadata, tracersutils.TraceBlockMetadata{
				ShouldIncludeInTraceResult: false,
				IdxInEthBlock:              -1,
				TraceRunnable: func(sd vm.StateDB) {
					typedStateDB := state.GetDBImpl(sd)
					_ = b.app.DeliverTx(typedStateDB.Ctx(), abci.RequestDeliverTxV2{Tx: txBytes}, decoded, txHash)
				},
			})
		}
	}
	header, err := b.getHeader(tmBlock)
	if err != nil {
		return nil, nil, err
	}
	block := ethtypes.NewBlockWithHeader(header).WithBody(ethtypes.Body{Transactions: txs})
	block.OverwriteHash(common.BytesToHash(tmBlock.BlockID.Hash))
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, nil, ctxErr
	}
	return block, metadata, nil
}

func (b Backend) BlockWithTraceMetadataByHash(ctx context.Context, hash common.Hash) (*ethtypes.Block, []tracersutils.TraceBlockMetadata, error) {
	tmBlock, err := blockByHashRespectingWatermarks(ctx, b.tmClient, b.watermarks, hash.Bytes(), 1)
	if err != nil {
		return nil, nil, err
	}
	blockNumber := rpc.BlockNumber(tmBlock.Block.Height)
	return b.BlockWithTraceMetadataByNumber(ctx, blockNumber)
}

func (b *Backend) RPCGasCap() uint64 { return b.config.GasCap }

func (b *Backend) RPCEVMTimeout() time.Duration { return b.config.EVMTimeout }

func (b *Backend) MaxEstimateGasCalls() int { return b.config.MaxEstimateGasCalls }

func (b *Backend) MaxStateOverrideAccounts() int { return b.config.MaxStateOverrideAccounts }

func (b *Backend) MaxStateOverrideSlots() int { return b.config.MaxStateOverrideSlots }

// validateStateOverrides bounds the size of a state override to protect against
// requests that allocate unbounded overlay memory during simulation.
func validateStateOverrides(overrides *export.StateOverride, maxAccounts, maxSlots int) error {
	if overrides == nil {
		return nil
	}
	if maxAccounts > 0 && len(*overrides) > maxAccounts {
		return fmt.Errorf("state override has too many accounts (%d > %d)", len(*overrides), maxAccounts)
	}
	if maxSlots > 0 {
		for addr, account := range *overrides {
			if len(account.State) > maxSlots {
				return fmt.Errorf("state override for %s has too many slots (%d > %d)", addr.Hex(), len(account.State), maxSlots)
			}
			if len(account.StateDiff) > maxSlots {
				return fmt.Errorf("stateDiff override for %s has too many slots (%d > %d)", addr.Hex(), len(account.StateDiff), maxSlots)
			}
		}
	}
	return nil
}

func (b *Backend) chainConfigForHeight(height int64) *params.ChainConfig {
	ctx := b.ctxProvider(height)
	sstore := b.keeper.GetSstoreSetGasEIP2200(ctx)
	return b.keeper.ChainConfig(ctx).EthereumConfigWithSstore(b.keeper.ChainID(ctx), &sstore)
}

func (b *Backend) ChainConfig() *params.ChainConfig {
	return b.chainConfigForHeight(LatestCtxHeight)
}

func (b *Backend) ChainConfigAtHeight(height int64) *params.ChainConfig {
	return b.chainConfigForHeight(height)
}

func (b *Backend) GetPoolNonce(_ context.Context, addr common.Address) (uint64, error) {
	return state.NewDBImpl(b.ctxProvider(LatestCtxHeight), b.keeper, true).GetNonce(addr), nil
}

func (b *Backend) Engine() consensus.Engine {
	return &Engine{ctxProvider: b.ctxProvider, keeper: b.keeper}
}

func (b *Backend) HeaderByNumber(ctx context.Context, bn rpc.BlockNumber) (*ethtypes.Header, error) {
	tmBlock, _, err := b.getBlockByNumberOrHash(ctx, rpc.BlockNumberOrHashWithNumber(bn))
	if err != nil {
		return nil, err
	}
	return b.getHeader(tmBlock)
}

func (b *Backend) HeaderByHash(ctx context.Context, hash common.Hash) (*ethtypes.Header, error) {
	tmBlock, _, err := b.getBlockByNumberOrHash(ctx, rpc.BlockNumberOrHashWithHash(hash, false))
	if err != nil {
		return nil, err
	}
	return b.getHeader(tmBlock)
}

func (b *Backend) StateAtTransaction(ctx context.Context, block *ethtypes.Block, txIndex int) (*ethtypes.Transaction, vm.BlockContext, vm.SeiStateDB, tracers.StateReleaseFunc, error) {
	emptyRelease := func() {}
	stateDB, txs, release, err := b.replayTransactionTillIndex(ctx, block, txIndex-1, b.traceCtxProvider)
	if err != nil {
		return nil, vm.BlockContext{}, nil, emptyRelease, err
	}
	success := false
	defer func() {
		if !success {
			release()
		}
	}()
	blockContext, err := b.keeper.GetVMBlockContext(stateDB.(*state.DBImpl).Ctx(), b.keeper.GetGasPool())
	if err != nil {
		return nil, vm.BlockContext{}, nil, emptyRelease, err
	}
	if txIndex > len(txs)-1 {
		return nil, vm.BlockContext{}, nil, emptyRelease, errors.New("transaction not found")
	}
	tx := txs[txIndex]
	sdkTx, err := traceCompatTxDecoder(
		b.txConfigProvider(block.Number().Int64()),
		b.isV65ActiveAtHeight(block.Number().Int64()),
		b.isV67ActiveAtHeight(block.Number().Int64()),
	)(tx)
	if err != nil {
		panic(err)
	}
	if utils.IsTxPrioritized(sdkTx) {
		return nil, vm.BlockContext{}, nil, emptyRelease, errors.New("cannot trace oracle tx")
	}
	var evmMsg *types.MsgEVMTransaction
	if msgs := sdkTx.GetMsgs(); len(msgs) != 1 {
		return nil, vm.BlockContext{}, nil, emptyRelease, fmt.Errorf("cannot replay non-EVM transaction %d at block %d", txIndex, block.Number().Int64())
	} else if msg, ok := msgs[0].(*types.MsgEVMTransaction); !ok {
		return nil, vm.BlockContext{}, nil, emptyRelease, fmt.Errorf("cannot replay non-EVM transaction %d at block %d", txIndex, block.Number().Int64())
	} else {
		evmMsg = msg
	}
	ethTx, _ := evmMsg.AsTransaction()
	success = true
	return ethTx, *blockContext, stateDB, release, nil
}

func (b *Backend) ReplayTransactionTillIndex(ctx context.Context, block *ethtypes.Block, txIndex int) (vm.SeiStateDB, tmtypes.Txs, error) {
	stateDB, txs, _, err := b.replayTransactionTillIndex(ctx, block, txIndex, defaultTraceContextProvider(b.ctxProvider))
	return stateDB, txs, err
}

func (b *Backend) replayTransactionTillIndex(ctx context.Context, block *ethtypes.Block, txIndex int, ctxProvider TraceContextProvider) (vm.SeiStateDB, tmtypes.Txs, tracers.StateReleaseFunc, error) {
	emptyRelease := func() {}
	// Short circuit if it's genesis block.
	if block.Number().Int64() == 0 {
		return nil, nil, emptyRelease, errors.New("no transaction in genesis")
	}
	sdkCtx, tmBlock, release, err := b.initializeBlock(ctx, block, ctxProvider)
	if err != nil {
		return nil, nil, emptyRelease, err
	}
	success := false
	defer func() {
		if !success {
			release()
		}
	}()
	if txIndex > len(tmBlock.Block.Txs)-1 {
		return nil, nil, emptyRelease, errors.New("did not find transaction")
	}
	if txIndex < 0 {
		success = true
		return state.NewDBImpl(sdkCtx.WithIsEVM(true), b.keeper, true), tmBlock.Block.Txs, release, nil
	}
	height := block.Number().Int64()
	decoder := traceCompatTxDecoder(
		b.txConfigProvider(height),
		b.isV65ActiveAtHeight(height),
		b.isV67ActiveAtHeight(height),
	)
	for idx, tx := range tmBlock.Block.Txs {
		if idx > txIndex {
			break
		}
		if err := ctx.Err(); err != nil {
			return nil, nil, emptyRelease, err
		}
		sdkTx, err := decoder(tx)
		if err != nil {
			panic(err)
		}
		if utils.IsTxPrioritized(sdkTx) {
			continue
		}
		_ = b.app.DeliverTx(sdkCtx, abci.RequestDeliverTxV2{Tx: tx}, sdkTx, sha256.Sum256(tx))
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, emptyRelease, err
	}
	success = true
	return state.NewDBImpl(sdkCtx.WithIsEVM(true), b.keeper, true), tmBlock.Block.Txs, release, nil
}

func (b *Backend) StateAtBlock(ctx context.Context, block *ethtypes.Block, base vm.SeiStateDB, readOnly bool, preferDisk bool) (vm.SeiStateDB, tracers.StateReleaseFunc, error) {
	emptyRelease := func() {}
	sdkCtx, _, release, err := b.initializeBlock(ctx, block, b.traceCtxProvider)
	if err != nil {
		return nil, emptyRelease, err
	}
	statedb := state.NewDBImpl(sdkCtx, b.keeper, true)
	return statedb, release, nil
}

// traceCallBackend serves debug_traceCall, which runs on the committed state after a block, as
// eth_call does. Backend.StateAtBlock returns the state a block starts from: block tracing passes it
// the traced block itself, as Sei headers carry a block's own hash as their ParentHash.
type traceCallBackend struct{ *Backend }

func (b traceCallBackend) StateAtBlock(ctx context.Context, block *ethtypes.Block, _ vm.SeiStateDB, _ bool, _ bool) (vm.SeiStateDB, tracers.StateReleaseFunc, error) {
	height := block.Number().Int64()
	tmBlock, err := blockByNumberRespectingWatermarks(ctx, b.tmClient, b.watermarks, &height, 1)
	if err != nil {
		return nil, func() {}, fmt.Errorf("cannot find block %d from tendermint", height)
	}
	sdkCtx, release, err := traceCtxAtHeight(b.traceCtxProvider, height)
	if err != nil {
		return nil, func() {}, err
	}
	// A snapshot trace context carries the latest block's header.
	sdkCtx = sdkCtx.WithBlockHeight(height).WithBlockTime(tmBlock.Block.Time).WithIsEVM(true)
	if ctx != nil {
		sdkCtx = sdkCtx.WithContext(ctx)
	}
	return state.NewDBImpl(sdkCtx, b.keeper, true), release, nil
}

// GetBlockContext returns the EVM block context for block, carrying block's own base fee.
func (b traceCallBackend) GetBlockContext(ctx context.Context, block *ethtypes.Block, statedb vm.StateDB, backend export.ChainContextBackend) (vm.BlockContext, error) {
	blockCtx, err := b.Backend.GetBlockContext(ctx, block, statedb, backend)
	if err != nil {
		return vm.BlockContext{}, err
	}
	// The state is post-block, so the keeper's next base fee belongs to the following block;
	// the header carries the traced block's own.
	if baseFee := block.BaseFee(); baseFee != nil {
		blockCtx.BaseFee = new(big.Int).Set(baseFee)
	}
	return blockCtx, nil
}

func (b *Backend) initializeBlock(ctx context.Context, block *ethtypes.Block, ctxProvider TraceContextProvider) (sdkCtx sdk.Context, tmBlock *coretypes.ResultBlock, release tracers.StateReleaseFunc, err error) {
	emptyRelease := func() {}
	release = emptyRelease
	// get the parent block using block.parentHash
	prevBlockHeight := max(block.Number().Int64()-1, 0)

	blockNumber := block.Number().Int64()
	tmBlock, err = blockByNumberRespectingWatermarks(ctx, b.tmClient, b.watermarks, &blockNumber, 1)
	if err != nil {
		return sdk.Context{}, nil, emptyRelease, fmt.Errorf("cannot find block %d from tendermint", blockNumber)
	}
	validators, err := b.loadAllValidators(ctx, prevBlockHeight)
	if err != nil {
		return sdk.Context{}, nil, emptyRelease, err
	}
	reqBeginBlock := tmBlock.Block.ToReqBeginBlock(validators)
	baseCtx, baseRelease, err := traceCtxAtHeight(ctxProvider, prevBlockHeight)
	if err != nil {
		return sdk.Context{}, nil, emptyRelease, err
	}
	var nextRelease func()
	var released bool
	release = func() {
		if released {
			return
		}
		released = true
		if nextRelease != nil {
			nextRelease()
		}
		baseRelease()
	}
	defer func() {
		if r := recover(); r != nil {
			err = releaseOnContextPanic(release, r)
			release = emptyRelease
			sdkCtx = sdk.Context{}
			tmBlock = nil
		}
	}()
	sdkCtx = baseCtx.WithBlockHeight(blockNumber).WithBlockTime(tmBlock.Block.Time)
	if ctx != nil {
		// The RPC/trace deadline must be on the SDK context so KVStore
		// iteration can pass it into the SS MVCC skip loops.
		sdkCtx = sdkCtx.WithContext(ctx)
	}
	if err := b.activateIncrementalTallyForTrace(sdkCtx, blockNumber); err != nil {
		release()
		return sdk.Context{}, nil, emptyRelease, fmt.Errorf("activate incremental governance tally: %w", err)
	}
	runTraceBeginBlock(sdkCtx, blockNumber, reqBeginBlock.LastCommitInfo.Votes, tmBlock.Block.Evidence.ToABCI(), b.beginBlockKeepers)
	var nextCtx sdk.Context
	nextCtx, nextRelease, err = traceCtxAtHeight(ctxProvider, sdkCtx.BlockHeight())
	if err != nil {
		release()
		return sdk.Context{}, nil, emptyRelease, err
	}
	sdkCtx = sdkCtx.WithNextMs(
		nextCtx.MultiStore(),
		nil,
	)
	return sdkCtx, tmBlock, release, nil
}

// validatorsPerPage is the page size loadAllValidators requests from the validators RPC.
const validatorsPerPage = 100

// loadAllValidators returns the validator set at height in canonical order, reading it
// from the validators RPC validatorsPerPage at a time.
func (b *Backend) loadAllValidators(ctx context.Context, height int64) ([]*tmtypes.Validator, error) {
	var all []*tmtypes.Validator
	perPage := validatorsPerPage
	for page := 1; ; page++ {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		res, err := b.tmClient.Validators(ctx, &height, &page, &perPage)
		if err != nil {
			return nil, fmt.Errorf("failed to load validators for block %d from tendermint: %w", height, err)
		}
		TraceTendermintIfApplicable(ctx, "Validators", []string{stringifyInt64Ptr(&height), fmt.Sprintf("%d", page), fmt.Sprintf("%d", perPage)}, res)
		if len(res.Validators) == 0 {
			if res.Total > len(all) {
				return nil, fmt.Errorf("validator set at block %d ended after %d of %d", height, len(all), res.Total)
			}
			return all, nil
		}
		all = append(all, res.Validators...)
		if res.Total > 0 && len(all) > res.Total {
			return nil, fmt.Errorf("validator pages at block %d exceeded total %d", height, res.Total)
		}
		if res.Total <= len(all) {
			return all, nil
		}
		if page >= res.Total {
			return nil, fmt.Errorf("validator set at block %d did not converge after %d pages (have %d, total %d)", height, page, len(all), res.Total)
		}
	}
}

func (b *Backend) activateIncrementalTallyForTrace(ctx sdk.Context, height int64) error {
	if b.keeper == nil || b.beginBlockKeepers.GovKeeper == nil {
		return nil
	}
	govKeeper := *b.beginBlockKeepers.GovKeeper
	if govKeeper.IncrementalTallyEnabled(ctx) ||
		!b.isV68ActiveAtHeight(height) ||
		b.isV68ActiveAtHeight(height-1) {
		return nil
	}
	return govkeeper.NewMigrator(govKeeper).Migrate3to4(ctx)
}

// runTraceBeginBlock is the BeginBlock used when reconstructing historical
// state for traces.
var runTraceBeginBlock = legacyabci.BeginBlock

// releaseOnContextPanic releases leased snapshots and returns a cancel or
// deadline panic as an error. Other panics are re-raised after release.
func releaseOnContextPanic(release func(), recovered any) error {
	if release != nil {
		release()
	}
	err, ok := recovered.(error)
	if ok && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		return err
	}
	panic(recovered)
}

func (b *Backend) GetEVM(_ context.Context, msg *core.Message, stateDB vm.StateDB, h *ethtypes.Header, vmConfig *vm.Config, blockCtx *vm.BlockContext) *vm.EVM {
	txContext := core.NewEVMTxContext(msg)
	if blockCtx == nil {
		blockCtx, _ = b.keeper.GetVMBlockContext(b.ctxProvider(LatestCtxHeight).WithIsEVM(true).WithEVMEntryViaWasmdPrecompile(wasmd.IsWasmdCall(msg.To)), b.keeper.GetGasPool())
	}
	height := h.Number.Int64()
	chainCfg := b.chainConfigForHeight(height)
	evm := vm.NewEVMWithCustomPrecompiles(*blockCtx, stateDB, chainCfg, *vmConfig, b.keeper.CustomPrecompiles())
	evm.SetTxContext(txContext)
	return evm
}

func (b *Backend) CurrentHeader() *ethtypes.Header {
	height := b.ctxProvider(LatestCtxHeight).BlockHeight()
	ctx := context.Background()
	var header *ethtypes.Header
	if tmBlock, err := blockByNumberRespectingWatermarks(ctx, b.tmClient, b.watermarks, &height, 1); err == nil {
		header, err = b.getHeader(tmBlock)
		if err != nil {
			logger.Error("current header falls back to eth-only header: state unavailable", "height", height, "err", err)
			header = b.fallbackToEthHeaderOnly(height)
		}
	} else {
		header = b.fallbackToEthHeaderOnly(height)
	}
	header.BaseFee = b.keeper.GetNextBaseFeePerGas(b.ctxProvider(LatestCtxHeight)).TruncateInt().BigInt()
	return header
}

func (b *Backend) SuggestGasTipCap(context.Context) (*big.Int, error) {
	return utils.Big0, nil
}

// getBlockByNumberOrHash resolves blockNrOrHash to a Tendermint ResultBlock in one RPC path
// (by hash or by number, including latest). Callers pass the result to getHeader.
func (b *Backend) getBlockByNumberOrHash(ctx context.Context, blockNrOrHash rpc.BlockNumberOrHash) (*coretypes.ResultBlock, bool, error) {
	if blockNrOrHash.BlockHash != nil {
		block, err := blockByHashRespectingWatermarks(ctx, b.tmClient, b.watermarks, blockNrOrHash.BlockHash[:], 1)
		if err != nil {
			return nil, false, err
		}
		return block, false, nil
	}
	var blockNumberPtr *int64
	if blockNrOrHash.BlockNumber != nil {
		var err error
		blockNumberPtr, err = getBlockNumber(ctx, b.tmClient, *blockNrOrHash.BlockNumber)
		if err != nil {
			return nil, false, err
		}
	}
	block, err := blockByNumberRespectingWatermarks(ctx, b.tmClient, b.watermarks, blockNumberPtr, 1)
	if err != nil {
		return nil, false, err
	}
	return block, blockNumberPtr == nil, nil
}

// fallbackToEthHeaderOnly builds a minimal header when the block cannot be loaded
// (e.g. CurrentHeader when Block RPC fails). BaseFee is overwritten by CurrentHeader afterward.
func (b *Backend) fallbackToEthHeaderOnly(height int64) *ethtypes.Header {
	zeroExcessBlobGas := uint64(0)
	return &ethtypes.Header{
		Difficulty:    common.Big0,
		Number:        big.NewInt(height),
		GasLimit:      keeper.DefaultBlockGasLimit,
		Time:          toUint64(time.Now().Unix()), //nolint:gosec
		ExcessBlobGas: &zeroExcessBlobGas,
	}
}

func (b *Backend) getHeader(tmBlock *coretypes.ResultBlock) (*ethtypes.Header, error) {
	height := tmBlock.Block.Height
	zeroExcessBlobGas := uint64(0)
	parentCtx, err := ctxAtHeight(b.ctxProvider, height-1)
	if err != nil {
		return nil, err
	}
	baseFee := b.keeper.GetNextBaseFeePerGas(parentCtx).TruncateInt().BigInt()
	sdkCtx, err := ctxAtHeight(b.ctxProvider, height)
	if err != nil {
		return nil, err
	}
	if sdkCtx.ChainID() == "pacific-1" && sdkCtx.BlockHeight() < b.keeper.UpgradeKeeper().GetDoneHeight(sdkCtx.WithGasMeter(sdk.NewInfiniteGasMeter(1, 1)), "6.2.0") {
		baseFee = nil
	}
	var gasLimit uint64
	if cp := sdkCtx.ConsensusParams(); cp != nil && cp.Block != nil {
		gasLimit = uint64(cp.Block.MaxGas) //nolint:gosec
	} else {
		gasLimit = keeper.DefaultBlockGasLimit
	}

	header := &ethtypes.Header{
		Difficulty:    common.Big0,
		Number:        big.NewInt(height),
		BaseFee:       baseFee,
		GasLimit:      gasLimit,
		Time:          toUint64(tmBlock.Block.Time.Unix()), //nolint:gosec
		ExcessBlobGas: &zeroExcessBlobGas,
		ParentHash:    common.BytesToHash(tmBlock.BlockID.Hash),
		MixDigest:     types.PrevRandao(tmBlock.Block.Time),
	}
	return header, nil
}

func (b *Backend) GetCustomPrecompiles(int64) map[common.Address]vm.CustomPrecompiledContract {
	return b.keeper.CustomPrecompiles()
}

// KeepsFailedTxs reports that a block transaction that fails before execution stays in
// its block as a failed transaction that bumps the sender's nonce.
func (b *Backend) KeepsFailedTxs() bool { return true }

// FailedTxCharged reports whether the chain charged the block transaction txHash, which
// failed with err before execution, its gas limit. It does when the transaction fails
// after the ante handler charged its fee, which keeps the changes of the ante handler,
// such as the association of the sender, and marks the receipt PreExecutionFailure. A
// transaction that fails in the ante handler is charged nothing and keeps none of them,
// and its receipt charges no gas: one that does otherwise belongs to a transaction the
// chain executed, which FailedTxCharged reports as an error. Before v6.7 the receipts of
// both kinds of failure were alike, so a transaction from then, or one without a
// receipt, is told apart by where its replay failed.
func (b *Backend) FailedTxCharged(ctx context.Context, txHash common.Hash, err error) (bool, error) {
	receipt, receiptErr := b.keeper.GetReceipt(b.ctxProvider(LatestCtxHeight).WithContext(ctx), txHash)
	switch {
	case receiptErr == nil && receipt.PreExecutionFailure:
		return true, nil
	case receiptErr == nil && receipt.GasUsed > 0:
		return false, fmt.Errorf("the chain executed transaction %s, whose replay failed: %w", txHash.Hex(), err)
	case receiptErr == nil && b.isV67ActiveAtHeight(int64(receipt.BlockNumber)): //nolint:gosec
		return false, nil
	case receiptErr != nil && !errors.Is(receiptErr, receiptdb.ErrNotFound):
		return false, receiptErr
	}
	return failedAfterGasPurchase(err), nil
}

// failedAfterGasPurchase reports whether a state transition failed with err after it
// bought its gas, which the ante handler does before the message server runs it.
func failedAfterGasPurchase(err error) bool {
	for _, afterGasPurchase := range []error{
		core.ErrIntrinsicGas,
		core.ErrGasUintOverflow,
		core.ErrFloorDataGas,
		core.ErrInsufficientFundsForTransfer,
	} {
		if errors.Is(err, afterGasPurchase) {
			return true
		}
	}
	return false
}

func (b *Backend) PrepareTx(statedb vm.StateDB, tx *ethtypes.Transaction) error {
	typedStateDB := state.GetDBImpl(statedb)
	typedStateDB.CleanupForTracer()
	ctx, _ := b.keeper.PrepareCtxForEVMTransaction(typedStateDB.Ctx(), tx)
	ctx = ctx.WithIsEVM(true)
	if noSignatureSet(tx) {
		// skip ante if no signature is set
		return nil
	}
	txData, err := ethtx.NewTxDataFromTx(tx)
	if err != nil {
		return fmt.Errorf("transaction cannot be converted to TxData due to %s", err)
	}
	msg, err := types.NewMsgEVMTransaction(txData)
	if err != nil {
		return fmt.Errorf("transaction cannot be converted to MsgEVMTransaction due to %s", err)
	}
	tb := b.txConfigProvider(ctx.BlockHeight()).NewTxBuilder()
	_ = tb.SetMsgs(msg)
	newCtx, err := b.antehandler(ctx, tb.GetTx())
	if err != nil {
		return fmt.Errorf("transaction failed ante handler due to %s", err)
	}
	typedStateDB.WithCtx(newCtx)
	return nil
}

// PrepareTxNoFlush is like PrepareTx but uses ResetForTracer instead of
// CleanupForTracer, avoiding CacheMultiStore flushes. This is required in the
// parallel block trace path where copies of the statedb are concurrently read
// by worker goroutines; flushing would write to shared CacheMultiStore layers
// and cause data races. It returns the snapshot that reverts statedb to the
// state before tx, which is snapshot 0 after PrepareTx.
func (b *Backend) PrepareTxNoFlush(statedb vm.StateDB, tx *ethtypes.Transaction) (int, error) {
	typedStateDB := state.GetDBImpl(statedb)
	snapshot := typedStateDB.ResetForTracer()
	ctx, _ := b.keeper.PrepareCtxForEVMTransaction(typedStateDB.Ctx(), tx)
	ctx = ctx.WithIsEVM(true)
	if noSignatureSet(tx) {
		return snapshot, nil
	}
	txData, err := ethtx.NewTxDataFromTx(tx)
	if err != nil {
		return snapshot, fmt.Errorf("transaction cannot be converted to TxData due to %s", err)
	}
	msg, err := types.NewMsgEVMTransaction(txData)
	if err != nil {
		return snapshot, fmt.Errorf("transaction cannot be converted to MsgEVMTransaction due to %s", err)
	}
	tb := b.txConfigProvider(ctx.BlockHeight()).NewTxBuilder()
	_ = tb.SetMsgs(msg)
	newCtx, err := b.antehandler(ctx, tb.GetTx())
	if err != nil {
		return snapshot, fmt.Errorf("transaction failed ante handler due to %s", err)
	}
	typedStateDB.WithCtx(newCtx)
	return snapshot, nil
}

func (b *Backend) GetBlockContext(ctx context.Context, block *ethtypes.Block, statedb vm.StateDB, backend export.ChainContextBackend) (vm.BlockContext, error) {
	blockCtx, err := b.keeper.GetVMBlockContext(statedb.(*state.DBImpl).Ctx(), b.keeper.GetGasPool())
	if err != nil {
		return vm.BlockContext{}, nil
	}
	return *blockCtx, nil
}

func noSignatureSet(tx *ethtypes.Transaction) bool {
	isBigIntEmpty := func(b *big.Int) bool {
		return b == nil || b.Cmp(utils.Big0) == 0 || b.Cmp(&big.Int{}) == 0
	}
	v, r, s := tx.RawSignatureValues()
	return isBigIntEmpty(v) && isBigIntEmpty(r) && isBigIntEmpty(s)
}

type Engine struct {
	*ethash.Ethash
	ctxProvider func(int64) sdk.Context
	keeper      *keeper.Keeper
}

func (e *Engine) Author(*ethtypes.Header) (common.Address, error) {
	return e.keeper.GetFeeCollectorAddress(e.ctxProvider(LatestCtxHeight))
}
