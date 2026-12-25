package evmonly

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"sync"
	"sync/atomic"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/tracing"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"

	"github.com/sei-protocol/sei-chain/giga/apphash/receipthash"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
	"github.com/sei-protocol/sei-chain/sei-db/archive"
	seidbmetrics "github.com/sei-protocol/sei-chain/sei-db/common/metrics"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"
	gigatypes "github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	abevmmetrics "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm/metrics"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// Executor runs raw EVM transactions against snapshots from a giga store.
type Executor struct {
	cfg             Config
	resultSink      ResultSink
	occPool         *occWorkerPool
	resultPool      *blockResultPool
	stateDBPool     sync.Pool
	beginBlockers   []beginBlocker
	endBlockers     []endBlocker
	customContracts map[common.Address]vm.CustomPrecompiledContract
	storeMu         sync.Mutex
	stateStore      gigatypes.StateDB
	receiptStore    receiptdb.GigaReceiptStore
	receiptHasher   *receipthash.ReceiptHasher
	archive         archive.ArchivalStore
	// Optional: nil commits only the block's EVM state changes.
	blockChangeSetEncoder BlockChangeSetEncoder
	// blockEncoderReadsStore is false only for an encoder registered as
	// store-independent, which lets encoding overlap the previous commit.
	blockEncoderReadsStore bool
	missingState           StateReader
	genesis                genesisAlloc
	closed                 atomic.Bool

	// speculationSlots bounds how many early-speculation transactions run at once, across blocks.
	// Nil when early speculation is off.
	speculationSlots *utils.Semaphore
	speculation      utils.Mutex[*speculationState]
	// lastExecuted is the number of the last block whose commit has started.
	lastExecuted atomic.Uint64

	// Breaks a store-backed block into its stages. That path is serialized by storeMu, so one timer
	// serves the executor.
	blockPhases *seidbmetrics.PhaseTimer

	// The commit running behind the current block, and what it will write. A block reads the latter
	// through an overlay so it need not wait for the former.
	pipelineMu    sync.Mutex
	pipelineDone  chan struct{}
	pipelineErr   error
	pipelineIndex *pendingIndex
	// The first commit that failed, kept so no caller can miss it.
	pipelineFailure error
}

type Option func(*Executor)

func WithResultSink(sink ResultSink) Option {
	return func(e *Executor) {
		e.resultSink = sink
	}
}

// WithMissingAccountState supplies the balance, nonce and code of accounts
// absent from the persistent state snapshot. Storage is always read from the
// snapshot.
func WithMissingAccountState(state StateReader) Option {
	return func(e *Executor) {
		e.missingState = state
	}
}

// WithGenesisAlloc sets up each account in alloc, and every protocol account,
// at the start of block height, the chain's initial height. NewExecutor panics
// if alloc sets a protocol account, or credits a balance and is combined with
// WithMissingAccountState, whose balances it would be credited on top of.
func WithGenesisAlloc(height uint64, alloc map[common.Address]GenesisAccount) Option {
	return func(e *Executor) {
		e.genesis = newGenesisAlloc(height, alloc)
	}
}

// WithStoreIndependentBlockChangeSetEncoder registers an encoder that reads only
// its arguments. Encoding then overlaps the previous block's commit. An encoder
// that touches the store must use WithBlockChangeSetEncoder.
func WithStoreIndependentBlockChangeSetEncoder(encoder BlockChangeSetEncoder) Option {
	return func(e *Executor) {
		e.blockChangeSetEncoder = encoder
		e.blockEncoderReadsStore = false
	}
}

// WithBlockChangeSetEncoder commits the encoder's changesets alongside every
// block's state changes.
func WithBlockChangeSetEncoder(encoder BlockChangeSetEncoder) Option {
	return func(e *Executor) {
		e.blockChangeSetEncoder = encoder
		e.blockEncoderReadsStore = true
	}
}

// NewExecutor constructs an EVM-only executor. Call Close to disable future OCC
// execution on this executor. It panics if a custom precompile is registered at a
// protocol account.
func NewExecutor(cfg Config, opts ...Option) *Executor {
	e := &Executor{
		cfg:             cfg.WithDefaults(),
		resultPool:      newBlockResultPool(cfg.BlockResultPoolSize),
		blockPhases:     newBlockPhases(),
		beginBlockers:   customBeginBlockers(cfg.CustomPrecompiles),
		endBlockers:     customEndBlockers(cfg.CustomPrecompiles),
		customContracts: customPrecompileMap(cfg.CustomPrecompiles),
	}
	if e.cfg.OCCWorkers > 1 {
		e.occPool = newOCCWorkerPool(e.cfg.OCCWorkers)
	}
	for _, opt := range opts {
		opt(e)
	}
	if e.genesis.creditsBalance() && e.missingState != nil {
		panic("a genesis alloc that credits a balance cannot be combined with a missing account state")
	}
	for addr := range ProtocolAccounts() {
		if _, ok := e.customContracts[addr]; ok {
			panic(fmt.Sprintf("custom precompile registered at protocol account %s", addr))
		}
	}
	if e.cfg.EarlySpeculationWorkers > 0 && e.stateStore != nil && e.occPool != nil {
		e.speculationSlots = utils.NewSemaphore(e.cfg.EarlySpeculationWorkers)
		e.speculation = utils.NewMutex(&speculationState{
			blocks:        map[uint64]*earlySpeculation{},
			recentChanges: map[uint64]*pendingIndex{},
		})
	}
	return e
}

// Close disables OCC for later blocks and returns once any block in flight and its state commit
// have landed. Blocks executed after Close commit synchronously.
func (e *Executor) Close() {
	if e == nil {
		return
	}
	e.closed.Store(true)
	e.stopEarlySpeculation()
	// A block holding storeMu may still start a background commit, so wait it out before awaiting.
	// A commit failure is kept for the next AwaitCommits rather than reported here.
	e.storeMu.Lock()
	_ = e.awaitPipelineCommit()
	e.storeMu.Unlock()
	if e.occPool != nil {
		e.occPool.Close()
	}
}

func (e *Executor) Config() Config {
	return e.cfg
}

func (e *Executor) ResultPoolStats() BlockResultPoolStats {
	if e == nil {
		return BlockResultPoolStats{}
	}
	return e.resultPool.stats()
}

// MarkWaitingForBlock records that the caller's loop is about to block waiting for a block to
// arrive. The next ExecutePreparedBlock ends the phase.
//
// Without it the phase totals only cover time inside a block, and so describe a share of the work
// rather than a share of the clock.
//
// An executor keeps one phase timer, and that timer is not safe for concurrent use: calling this
// from any goroutine other than the one that drives ExecutePreparedBlock is a data race, not just
// a muddled measurement.
func (e *Executor) MarkWaitingForBlock() {
	if e == nil {
		return
	}
	e.blockPhases.SetPhase(phaseWaitingForBlock)
}

// WarmAccounts reads the committed accounts of the senders and recipients in txs.
func (e *Executor) WarmAccounts(ctx context.Context, txs []abevm.EvmTx) {
	if e.stateStore == nil || len(txs) == 0 {
		return
	}
	view := e.stateStore.OpenView()
	if view == nil {
		return
	}
	defer view.Close()
	workers := min(len(txs), max(1, e.cfg.ParseWorkers))
	chunk := (len(txs) + workers - 1) / workers
	var wg sync.WaitGroup
	for start := 0; start < len(txs); start += chunk {
		wg.Go(func() {
			for _, tx := range txs[start:min(start+chunk, len(txs))] {
				if ctx.Err() != nil {
					return
				}
				view.ReadAccount(tx.Sender())
				if to := tx.To(); to != nil {
					view.ReadAccount(*to)
				}
			}
		})
	}
	wg.Wait()
}

// ExecuteBlock prepares and executes a block, and returns once its state is committed.
//
// It is the synchronous entry point. A caller feeding blocks continuously should prepare and
// execute in separate stages instead, where ExecutePreparedBlock leaves the commit running behind
// the next block rather than waiting for it here.
func (e *Executor) ExecuteBlock(ctx context.Context, req BlockRequest) (*BlockResult, error) {
	prepared, err := e.PrepareBlock(req)
	if err != nil {
		return nil, err
	}
	result, err := e.ExecutePreparedBlock(ctx, prepared)
	if err != nil {
		return nil, err
	}
	if err := e.AwaitCommits(); err != nil {
		result.Release()
		return nil, err
	}
	return result, nil
}

// PrepareBlock decodes and validates req's transactions and resolves their senders.
func (e *Executor) PrepareBlock(req BlockRequest) (PreparedBlock, error) {
	if err := validateBlockContext(e.chainConfig(req.Context), req.Context); err != nil {
		return PreparedBlock{}, err
	}
	signer := ethtypes.MakeSigner(e.chainConfig(req.Context), new(big.Int).SetUint64(req.Context.Number), req.Context.Unix())
	resolved, err := abevm.NewSigner(signer, 0, e.cfg.ParseWorkers).ParseTxs(req.Txs)
	if err != nil {
		return PreparedBlock{}, err
	}
	return PreparedBlock{Context: req.Context, Txs: resolved, TxsOrdered: req.TxsOrdered}, nil
}

// PrepareDecodedBlock prepares transactions with verified senders for execution in block. It drops
// each transaction that the fork rules of block do not admit, and returns the dropped ones with their
// index in txs. It fails only when block itself is invalid.
func (e *Executor) PrepareDecodedBlock(ctx context.Context, block BlockContext, txs []abevm.EvmTx) (PreparedBlock, []abevm.DroppedTx, error) {
	if err := validateBlockContext(e.chainConfig(block), block); err != nil {
		return PreparedBlock{}, nil, err
	}
	signer := abevm.NewSigner(ethtypes.MakeSigner(e.chainConfig(block), new(big.Int).SetUint64(block.Number), block.Unix()), 0, e.cfg.ParseWorkers)
	admitted := txs
	var dropped []abevm.DroppedTx
	for i, tx := range txs {
		// The check depends only on the transaction and the block's fork rules, so every node drops the
		// same transactions and executes the rest of the block.
		if err := admitsAtFork(signer, tx.Transaction()); err != nil {
			if dropped == nil {
				// A block that drops nothing keeps txs as it is, so only the first drop copies.
				admitted = append(make([]abevm.EvmTx, 0, len(txs)-1), txs[:i]...)
			}
			dropped = append(dropped, abevm.DroppedTx{Index: i, Err: err})
			continue
		}
		if dropped != nil {
			admitted = append(admitted, tx)
		}
	}
	return PreparedBlock{Context: block, Txs: admitted}, dropped, nil
}

// admitsAtFork checks tx against the transaction types the executor supports and against signer, the
// signer of a block's fork rules. Its result is part of consensus, so a change to these checks needs
// a coordinated upgrade.
func admitsAtFork(signer *abevm.Signer, tx *ethtypes.Transaction) error {
	if err := validateSupportedTx(tx); err != nil {
		return err
	}
	return signer.Admits(tx)
}

// occParallelNoncePrefetchThreshold is the unique-sender count below which fanning nonce
// prefetch out across workers costs more than sequential reads.
const occParallelNoncePrefetchThreshold = 64

func (b PreparedBlock) orderTxs(source StateReader) OrderedBlock {
	if b.TxsOrdered {
		return OrderedBlock{Context: b.Context, Txs: b.Txs}
	}
	order, ok := b.canonicalOrder()
	if !ok {
		return OrderedBlock{Context: b.Context, Txs: []abevm.EvmTx{}}
	}
	order.Nonces = readSenderNonces(b.Txs, source)
	return OrderedBlock{Context: b.Context, Txs: order.Run()}
}

func (b PreparedBlock) canonicalOrder() (abevm.CanonicalOrder, bool) {
	baseFee, ok := utils.Uint256FromBig(b.Context.BaseFee)
	if !ok {
		abevmmetrics.TxsRejectedInvalidFee.Add(int64(len(b.Txs)))
		return abevm.CanonicalOrder{}, false
	}
	return abevm.CanonicalOrder{BaseFee: baseFee, Txs: b.Txs}, true
}

// orderTxs puts req's transactions in canonical execution order against source,
// prefetching unique sender nonces across the executor's worker pool when the
// block has enough distinct senders to amortize the fan-out.
func (e *Executor) orderTxs(ctx context.Context, req PreparedBlock, source StateReader) (OrderedBlock, error) {
	if req.TxsOrdered || len(req.Txs) == 0 {
		return OrderedBlock{Context: req.Context, Txs: req.Txs}, nil
	}
	order, ok := req.canonicalOrder()
	if !ok {
		return OrderedBlock{Context: req.Context, Txs: []abevm.EvmTx{}}, nil
	}
	order.OnPhase = utils.Some(func(phase abevm.OrderPhase) {
		e.blockPhases.SetPhase(string(phase))
	})
	if e.occPool == nil || e.closed.Load() || len(req.Txs) < occParallelNoncePrefetchThreshold {
		e.blockPhases.SetPhase(phaseOrderNonceFetch)
		order.Nonces = readSenderNonces(req.Txs, source)
		return OrderedBlock{Context: req.Context, Txs: order.Run()}, nil
	}
	e.blockPhases.SetPhase(phaseOrderSenders)
	order.Nonces = make(map[common.Address]uint64, len(req.Txs))
	senders := make([]common.Address, 0, len(req.Txs))
	for _, tx := range req.Txs {
		s := tx.Sender()
		if _, ok := order.Nonces[s]; !ok {
			order.Nonces[s] = 0
			senders = append(senders, s)
		}
	}
	e.blockPhases.SetPhase(phaseOrderNonceFetch)
	nonces, err := e.prefetchNonces(ctx, senders, source)
	if err != nil {
		return OrderedBlock{}, err
	}
	for i, sender := range senders {
		order.Nonces[sender] = nonces[i]
	}
	return OrderedBlock{Context: req.Context, Txs: order.Run()}, nil
}

func readSenderNonces(txs []abevm.EvmTx, source StateReader) map[common.Address]uint64 {
	nonces := make(map[common.Address]uint64, len(txs))
	for _, tx := range txs {
		sender := tx.Sender()
		if _, ok := nonces[sender]; !ok {
			nonces[sender] = source.GetNonce(sender)
		}
	}
	return nonces
}

func (e *Executor) prefetchNonces(ctx context.Context, senders []common.Address, source StateReader) ([]uint64, error) {
	nonces := make([]uint64, len(senders))
	if len(senders) < occParallelNoncePrefetchThreshold {
		for i, sender := range senders {
			nonces[i] = source.GetNonce(sender)
		}
		return nonces, nil
	}
	chunk := occChunkSize(len(senders), e.cfg.OCCWorkers)
	ranges := occRanges(len(senders), chunk)
	err := e.occPool.Run(ctx, len(ranges), func(workerCtx context.Context, workerID int, workers int) error {
		for rangeIndex := workerID; rangeIndex < len(ranges); rangeIndex += workers {
			if err := workerCtx.Err(); err != nil {
				return err
			}
			r := ranges[rangeIndex]
			for i := r.start; i < r.end; i++ {
				nonces[i] = source.GetNonce(senders[i])
			}
		}
		return nil
	})
	if errors.Is(err, errOCCWorkerPoolClosed) {
		for i, sender := range senders {
			nonces[i] = source.GetNonce(sender)
		}
		return nonces, nil
	}
	if err != nil {
		return nil, err
	}
	return nonces, nil
}

func (e *Executor) ExecutePreparedBlock(ctx context.Context, req PreparedBlock) (*BlockResult, error) {
	if err := validateBlockContext(e.chainConfig(req.Context), req.Context); err != nil {
		return nil, err
	}
	result, err := e.executePreparedBlockWithStore(ctx, req)
	if err != nil {
		return nil, err
	}
	recordOCCStats(ctx, len(req.Txs), result.OCCStats)
	recordTxExecutionStats(ctx, result.Txs)
	if err := e.sinkBlockResult(ctx, req.Context.Number, result); err != nil {
		result.Release()
		return nil, err
	}
	return result, nil
}

func (e *Executor) executeOrderedBlock(ctx context.Context, req OrderedBlock, source StateReader) (*BlockResult, error) {
	e.blockPhases.SetPhase(phaseBeginBlock)
	begin, err := e.runBlockStart(req.Context, source, false)
	if err != nil {
		return nil, err
	}
	sourceWithBegin := newPendingOverlay(source, &begin)
	e.blockPhases.SetPhase(phaseExecute)
	result, err := e.executeBlockTxs(ctx, req, sourceWithBegin, &begin)
	if err != nil {
		return nil, err
	}
	e.blockPhases.SetPhase(phaseMergeBeginBlock)
	mergeEarlierChangeSet(&result.ChangeSet, begin)
	e.blockPhases.SetPhase(phaseEndBlock)
	if err := e.runEndBlockers(req.Context, source, result); err != nil {
		result.Release()
		return nil, err
	}
	return result, nil
}

// executeBlockTxs executes req's transactions against source, which already holds begin, the
// writes the block's begin blockers made.
func (e *Executor) executeBlockTxs(ctx context.Context, req OrderedBlock, source StateReader, begin *StateChangeSet) (*BlockResult, error) {
	if len(req.Txs) == 0 {
		return e.acquireBlockResult(ctx, 0)
	}
	if e.useOCC(len(req.Txs)) {
		return e.executeBlockOCC(ctx, req, source, begin)
	}
	return e.executeBlockSequential(ctx, req, source)
}

func (e *Executor) acquireBlockResult(ctx context.Context, txCapacity int) (*BlockResult, error) {
	if e.resultPool == nil {
		result := &BlockResult{}
		result.prepareForBlock(txCapacity)
		return result, nil
	}
	return e.resultPool.acquire(ctx, txCapacity)
}

func (e *Executor) sinkBlockResult(ctx context.Context, height uint64, result *BlockResult) error {
	if e.resultSink == nil || result == nil {
		return nil
	}
	release := result.retain()
	if err := e.resultSink.StoreBlockResult(ctx, height, result, release); err != nil {
		release()
		return fmt.Errorf("store block result for block %d: %w", height, err)
	}
	return nil
}

func (e *Executor) useOCC(txCount int) bool {
	return !e.closed.Load() && e.cfg.OCCWorkers > 1 && txCount > 1
}

func (e *Executor) acquireStateDB(source StateReader) *nativeStateDB {
	if source == nil {
		source = NewMemoryState()
	}
	if v := e.stateDBPool.Get(); v != nil {
		stateDB := v.(*nativeStateDB)
		stateDB.reset(source)
		return stateDB
	}
	return newNativeStateDB(source)
}

func (e *Executor) releaseStateDB(stateDB *nativeStateDB) {
	if stateDB == nil {
		return
	}
	stateDB.reset(nil)
	e.stateDBPool.Put(stateDB)
}

func (e *Executor) executeBlockSequential(ctx context.Context, req OrderedBlock, source StateReader) (*BlockResult, error) {
	chainConfig := e.chainConfig(req.Context)

	stateDB := e.acquireStateDB(source)
	defer e.releaseStateDB(stateDB)
	blockCtx := EVMBlockContext(req.Context, source)
	evm := vm.NewEVMWithCustomPrecompiles(blockCtx, stateDB, chainConfig, vm.Config{}, e.customContracts)
	stateDB.SetEVM(evm)

	gasPool := core.NewGasPool(req.Context.GasLimit)
	baseFee := cloneOptionalBig(req.Context.BaseFee)

	result, err := e.acquireBlockResult(ctx, len(req.Txs))
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			result.Release()
		}
	}()
	var txIndexUint uint
	for txIndex, p := range req.Txs {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}
		txResult, receipt, err := e.executeTx(evm, stateDB, gasPool, req.Context, p, txIndex, txIndexUint, baseFee)
		if err != nil {
			return nil, fmt.Errorf("execute tx %d %s: %w", txIndex, p.Transaction().Hash(), err)
		}
		txResult.CumulativeGasUsed = result.GasUsed + txResult.GasUsed
		receipt.CumulativeGasUsed = txResult.CumulativeGasUsed
		result.Txs = append(result.Txs, txResult)
		result.Receipts = append(result.Receipts, receipt)
		result.GasUsed += txResult.GasUsed
		txIndexUint++
	}
	stateDB.clearSnapshots()
	stateDB.Finalise(evm.GetRules())
	stateDB.ChangeSetInto(&result.ChangeSet)
	ok = true
	return result, nil
}

func (e *Executor) executeTx(
	evm *vm.EVM,
	stateDB *nativeStateDB,
	gasPool *core.GasPool,
	block BlockContext,
	p abevm.EvmTx,
	txIndex int,
	txIndexUint uint,
	baseFee *big.Int,
) (TxResult, *ethtypes.Receipt, error) {
	tx := p.Transaction()
	if err := validateSupportedTx(tx); err != nil {
		return TxResult{Hash: tx.Hash(), Sender: p.Sender(), To: tx.To(), Err: err}, nil, err
	}
	if !e.cfg.DisableGasPriceCheck && e.cfg.MinGasPrice != nil {
		// MinGasPrice is block-validity policy; unlike EVM call failures, it
		// does not produce a receipt for an otherwise invalid block.
		if EffectiveGasPrice(tx, baseFee).Cmp(e.cfg.MinGasPrice) < 0 {
			return TxResult{Hash: tx.Hash(), Sender: p.Sender(), To: tx.To(), Err: errInsufficientGasPrice},
				nil,
				errInsufficientGasPrice
		}
	}

	msg, err := transactionToPreparedMessage(p, baseFee)
	if err != nil {
		txResult, receipt := rejectedTx(p, block, txIndexUint, baseFee, err)
		return txResult, receipt, nil
	}
	if e.cfg.DisableNonceCheck {
		msg.SkipNonceCheck()
	}

	stateDB.setTxContext(tx.Hash(), txIndex, txIndexUint)
	logStart := len(stateDB.logs)
	snapshot := stateDB.Snapshot()
	// ApplyMessage debits the pool in buyGas before later pre-checks can fail.
	poolSnapshot := gasPool.Snapshot()
	evm.SetTxContext(core.NewEVMTxContext(msg))
	execResult, err := core.ApplyMessage(evm, msg, gasPool)
	// Read before any revert: RevertToSnapshot restores the recorded error too.
	if stateErr := stateDB.Error(); stateErr != nil {
		return TxResult{Hash: tx.Hash(), Sender: p.Sender(), To: tx.To(), Err: stateErr}, nil, stateErr
	}
	if err != nil {
		stateDB.RevertToSnapshot(snapshot)
		stateDB.clearSnapshots()
		gasPool.Set(poolSnapshot)
		txResult, receipt := rejectedTx(p, block, txIndexUint, baseFee, err)
		return txResult, receipt, nil
	}
	stateDB.clearSnapshots()
	stateDB.Finalise(evm.GetRules())

	txLogs := append([]*ethtypes.Log(nil), stateDB.logs[logStart:]...)
	for _, log := range txLogs {
		log.BlockNumber = block.Number
		log.BlockHash = block.BlockHash
		log.TxHash = tx.Hash()
		log.TxIndex = txIndexUint
	}

	status := ethtypes.ReceiptStatusSuccessful
	if execResult.Failed() {
		status = ethtypes.ReceiptStatusFailed
	}
	receipt := &ethtypes.Receipt{
		Type:              tx.Type(),
		Status:            status,
		Logs:              txLogs,
		TxHash:            tx.Hash(),
		GasUsed:           execResult.UsedGas,
		EffectiveGasPrice: EffectiveGasPrice(tx, baseFee),
		BlockHash:         block.BlockHash,
		BlockNumber:       new(big.Int).SetUint64(block.Number),
		TransactionIndex:  txIndexUint,
	}
	if tx.To() == nil {
		receipt.ContractAddress = crypto.CreateAddress(p.Sender(), tx.Nonce())
	}
	if tx.Type() == ethtypes.BlobTxType {
		// Currently unreachable because blob txs are rejected until block-level
		// blob gas accounting is wired.
		receipt.BlobGasUsed = tx.BlobGas()
		receipt.BlobGasPrice = cloneOptionalBig(block.BlobBaseFee)
	}
	receipt.Bloom = ethtypes.CreateBloom(receipt)

	txResult := TxResult{
		Hash:              tx.Hash(),
		Sender:            p.Sender(),
		To:                tx.To(),
		ContractAddress:   receipt.ContractAddress,
		Status:            status,
		GasUsed:           execResult.UsedGas,
		EffectiveGasPrice: new(big.Int).Set(receipt.EffectiveGasPrice),
		Logs:              txLogs,
		Err:               execResult.Err,
	}
	return txResult, receipt, nil
}

// rejectedTx builds the failed, zero-gas receipt and result for a transaction the
// executor did not run.
func rejectedTx(
	p abevm.EvmTx,
	block BlockContext,
	txIndexUint uint,
	baseFee *big.Int,
	cause error,
) (TxResult, *ethtypes.Receipt) {
	tx := p.Transaction()
	receipt := &ethtypes.Receipt{
		Type:              tx.Type(),
		Status:            ethtypes.ReceiptStatusFailed,
		TxHash:            tx.Hash(),
		EffectiveGasPrice: EffectiveGasPrice(tx, baseFee),
		BlockHash:         block.BlockHash,
		BlockNumber:       new(big.Int).SetUint64(block.Number),
		TransactionIndex:  txIndexUint,
	}
	receipt.Bloom = ethtypes.CreateBloom(receipt)
	return TxResult{
		Hash:              tx.Hash(),
		Sender:            p.Sender(),
		To:                tx.To(),
		Status:            ethtypes.ReceiptStatusFailed,
		EffectiveGasPrice: new(big.Int).Set(receipt.EffectiveGasPrice),
		Err:               cause,
		Rejected:          true,
	}, receipt
}

func transactionToPreparedMessage(p abevm.EvmTx, baseFee *big.Int) (*core.Message, error) {
	tx := p.Transaction()
	gasPrice, overflow := uint256.FromBig(tx.GasPrice())
	if overflow {
		return nil, fmt.Errorf("%w: address %v, gasPrice bit length: %d", core.ErrFeeCapVeryHigh, p.Sender().Hex(), tx.GasPrice().BitLen())
	}
	gasFeeCap, overflow := uint256.FromBig(tx.GasFeeCap())
	if overflow {
		return nil, fmt.Errorf("%w: address %v, maxFeePerGas bit length: %d", core.ErrFeeCapVeryHigh, p.Sender().Hex(), tx.GasFeeCap().BitLen())
	}
	gasTipCap, overflow := uint256.FromBig(tx.GasTipCap())
	if overflow {
		return nil, fmt.Errorf("%w: address %v, maxPriorityFeePerGas bit length: %d", core.ErrTipVeryHigh, p.Sender().Hex(), tx.GasTipCap().BitLen())
	}
	value, overflow := uint256.FromBig(tx.Value())
	if overflow {
		return nil, fmt.Errorf("%w: address %v, value exceeds 256 bits", core.ErrInsufficientFunds, p.Sender().Hex())
	}
	blobGasFeeCap, overflow := uint256.FromBig(tx.BlobGasFeeCap())
	if overflow {
		return nil, fmt.Errorf("%w: address %v, blobGasFeeCap exceeds 256 bits", core.ErrFeeCapVeryHigh, p.Sender().Hex())
	}
	msg := &core.Message{
		From:                  p.Sender(),
		Nonce:                 tx.Nonce(),
		GasLimit:              tx.Gas(),
		GasPrice:              gasPrice,
		GasFeeCap:             gasFeeCap,
		GasTipCap:             gasTipCap,
		To:                    tx.To(),
		Value:                 value,
		Data:                  tx.Data(),
		AccessList:            tx.AccessList(),
		SetCodeAuthorizations: tx.SetCodeAuthorizations(),
		BlobHashes:            tx.BlobHashes(),
		BlobGasFeeCap:         blobGasFeeCap,
	}
	if baseFee != nil {
		msg.GasPrice = uint256.MustFromBig(EffectiveGasPrice(tx, baseFee))
	}
	return msg, nil
}

// HistoryReader reads the EIP-2935 history storage contract's slots.
type HistoryReader interface {
	GetState(common.Address, common.Hash) common.Hash
}

// EVMBlockContext returns the go-ethereum block context the executor runs a block with context ctx
// at. BLOCKHASH answers from ctx.ParentHash and the EIP-2935 history storage history holds; a nil
// history answers only the parent.
func EVMBlockContext(ctx BlockContext, history HistoryReader) vm.BlockContext {
	prevRandao := ctx.PrevRandao
	baseFee := cloneOptionalBig(ctx.BaseFee)
	blobBaseFee := cloneOptionalBig(ctx.BlobBaseFee)
	return vm.BlockContext{
		CanTransfer: core.CanTransfer,
		Transfer:    core.Transfer,
		GetHash:     newBlockHashes(ctx, history).get,
		Coinbase:    ctx.Coinbase,
		GasLimit:    ctx.GasLimit,
		BlockNumber: new(big.Int).SetUint64(ctx.Number),
		Time:        ctx.Unix(),
		SeiTimeNano: ctx.UnixNano,
		Difficulty:  new(big.Int),
		BaseFee:     baseFee,
		BlobBaseFee: blobBaseFee,
		Random:      &prevRandao,
	}
}

// blockHashWindow is how many blocks back BLOCKHASH answers, as on V2 and Ethereum.
const blockHashWindow = 256

// blockHashes answers BLOCKHASH for the block with context ctx, reading each hash from history at
// most once. It is safe for concurrent use.
type blockHashes struct {
	ctx     BlockContext
	history HistoryReader
	read    [blockHashWindow]atomic.Pointer[common.Hash]
}

func newBlockHashes(ctx BlockContext, history HistoryReader) *blockHashes {
	return &blockHashes{ctx: ctx, history: history}
}

// get returns the hash of block n: zero unless n is one of the blockHashWindow blocks before ctx's.
func (b *blockHashes) get(n uint64) common.Hash {
	if n >= b.ctx.Number || b.ctx.Number-n > blockHashWindow {
		return common.Hash{}
	}
	read := &b.read[b.ctx.Number-n-1]
	if hash := read.Load(); hash != nil {
		return *hash
	}
	hash := b.lookup(n)
	read.Store(&hash)
	return hash
}

// lookup returns the hash of block n, a block within blockHashWindow before ctx's. The parent comes
// from ctx when ctx sets it, every other block from history. A block's history is fixed from its
// start: only the system call at block start writes the contract's storage.
func (b *blockHashes) lookup(n uint64) common.Hash {
	if n == b.ctx.Number-1 && b.ctx.ParentHash != (common.Hash{}) {
		return b.ctx.ParentHash
	}
	if b.history == nil {
		return common.Hash{}
	}
	return b.history.GetState(params.HistoryStorageAddress, historySlot(n))
}

// historySlot returns the EIP-2935 history storage slot holding the hash of block n.
func historySlot(n uint64) common.Hash {
	var slot common.Hash
	binary.BigEndian.PutUint64(slot[common.HashLength-8:], n%params.HistoryServeWindow)
	return slot
}

type unresolvedCustomPrecompile struct{}

func (unresolvedCustomPrecompile) RequiredGas([]byte) uint64 {
	return 0
}

func (unresolvedCustomPrecompile) Run(*vm.EVM, common.Address, common.Address, []byte, *big.Int, bool, bool, *tracing.Hooks) ([]byte, error) {
	return nil, precompiles.ErrCustomPrecompilesOpen
}

func customPrecompileMap(registry precompiles.Registry) map[common.Address]vm.CustomPrecompiledContract {
	if registry == nil {
		return nil
	}
	addresses := registry.Addresses()
	if len(addresses) == 0 {
		return nil
	}
	contracts := make(map[common.Address]vm.CustomPrecompiledContract, len(addresses))
	for _, addr := range addresses {
		contract, ok := registry.Get(addr)
		if !ok || contract == nil {
			contracts[addr] = unresolvedCustomPrecompile{}
			continue
		}
		contracts[addr] = registeredCustomPrecompile{address: addr, contract: contract}
	}
	return contracts
}

func (e *Executor) chainConfig(ctx BlockContext) *params.ChainConfig {
	var cfg params.ChainConfig
	if e.cfg.ChainConfig != nil {
		cfg = *e.cfg.ChainConfig
	} else {
		cfg = *DefaultChainConfig()
	}
	if ctx.ChainID != nil {
		cfg.ChainID = new(big.Int).Set(ctx.ChainID)
	} else if cfg.ChainID != nil {
		cfg.ChainID = new(big.Int).Set(cfg.ChainID)
	} else {
		cfg.ChainID = big.NewInt(1)
	}
	applySeiRules(&cfg)
	return &cfg
}

func validateSupportedTx(tx *ethtypes.Transaction) error {
	if tx.Type() == ethtypes.BlobTxType {
		return errUnsupportedBlobTx
	}
	return nil
}

func validateBlockContext(chainConfig *params.ChainConfig, ctx BlockContext) error {
	if ctx.GasLimit == 0 {
		return errInvalidBlockGasLimit
	}
	if !chainConfig.IsCancun(new(big.Int).SetUint64(ctx.Number), ctx.Unix()) {
		return errPreCancunBlock
	}
	if ctx.BaseFee == nil {
		return errMissingBaseFee
	}
	if ctx.BlobBaseFee == nil {
		return errMissingBlobBaseFee
	}
	return nil
}

// EffectiveGasPrice is what a transaction actually pays per gas at this base
// fee. Exported because admission has to price on the same quantity block
// validity does; comparing tx.GasPrice() instead admits a dynamic-fee tx on its
// fee cap, and the executor then refuses it fatally.
func EffectiveGasPrice(tx *ethtypes.Transaction, baseFee *big.Int) *big.Int {
	if baseFee == nil {
		return tx.GasPrice()
	}
	if tx.Type() == ethtypes.DynamicFeeTxType || tx.Type() == ethtypes.BlobTxType || tx.Type() == ethtypes.SetCodeTxType {
		return new(big.Int).Add(baseFee, tx.EffectiveGasTipValue(baseFee))
	}
	return tx.GasPrice()
}

var (
	errInsufficientGasPrice = fmt.Errorf("insufficient gas price")
	errInvalidBlockGasLimit = fmt.Errorf("block gas limit must be non-zero")
	errPreCancunBlock       = fmt.Errorf("pre-Cancun blocks are not supported")
	errMissingBaseFee       = fmt.Errorf("missing base fee")
	errMissingBlobBaseFee   = fmt.Errorf("missing blob base fee")
	errUnsupportedBlobTx    = fmt.Errorf("blob transactions require block-level blob gas accounting")
)
