package evmonly

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"

	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/holiman/uint256"
	receiptdb "github.com/sei-protocol/sei-chain/sei-db/receipt_db"

	"github.com/ethereum/go-ethereum/common"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"

	gigametrics "github.com/sei-protocol/sei-chain/giga/metrics"

	gigatypes "github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
)

var errMissingStateStore = errors.New("executor requires a state store")

var _ StateReader = gigaSnapshotStateReader{}

// BlockChangeSetEncoder contributes non-EVM writes that are committed in the
// same CommitStateChanges call as the block's EVM state changes, so they are
// durable, rolled back and replayed together with that state. It is called
// after execution with the block's context, execState, the state the block
// executed against, and the block's result, all of which it must treat as
// immutable. after opens read-only state as the block left it, and may be
// called only during the call. A write to the EVM module fails the commit.
//
// What it returns must not alias the result, since the commit outlives the block.
type BlockChangeSetEncoder func(block BlockContext, execState StateReader, result *BlockResult, after func() precompiles.State) ([]gigatypes.MiscChange, error)

func (e *Executor) executePreparedBlockWithStore(ctx context.Context, req PreparedBlock, chunkRoad bool) (*BlockResult, error) {
	stateStore := e.stateStore
	if stateStore == nil {
		return nil, errMissingStateStore
	}

	if req.Context.Number > math.MaxInt64 {
		return nil, fmt.Errorf("giga store block number %d exceeds int64", req.Context.Number)
	}

	// Store-backed execution is serialized so two blocks cannot share a stale
	// snapshot or overlap CommitStateChanges. Callers still submit block heights
	// in order.
	e.storeMu.Lock()
	defer e.storeMu.Unlock()
	// Closes the stage in flight, so the gap until the next block is charged to neither.
	defer e.blockPhases.Reset()

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	gigametrics.SetPhase(gigametrics.PhaseExecution)
	// Taken before the view, never after. Another goroutine may retire the previous commit at any
	// moment, and reading second would let it clear these changes after a view was opened that
	// predates them, leaving nothing to supply them. Read first, the worst case is a view that
	// already holds them and an overlay that replays the same values over the top.
	pending := e.pipelinePending()
	e.blockPhases.SetPhase(phaseOpenView)
	snapshot := stateStore.OpenView()
	if snapshot == nil {
		return nil, errors.New("giga store returned a nil snapshot")
	}
	defer snapshot.Close()

	// The previous block's commit may still be running, and this view cannot see it: a view "never
	// observes writes made after the view was opened". The overlay supplies exactly that block's
	// changes, so execution reads the state its predecessor produced without waiting for the write.
	source := pending.overlay(gigaSnapshotStateReader{
		snapshot:     snapshot,
		missingState: e.missingState,
	})

	e.blockPhases.SetPhase(phaseExecute)
	roadHeight := abevm.RoadHeight(req.Context.Number)
	var blocks []finalizedBlock
	var result *BlockResult
	var err error
	if chunkRoad {
		roadHeight = req.Context.RoadHeight
		blocks, result, err = e.executeRoadChunks(ctx, req, source)
	} else {
		blocks, result, err = e.executeSingleBlock(ctx, req.orderTxs(source), source)
	}
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			result.Release()
		}
	}()
	last := blocks[len(blocks)-1].context

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	gigametrics.SetPhase(gigametrics.PhaseStorage)
	// Encoding that reads the store has to see a store holding every earlier block and none of
	// this one, so the previous commit lands first. Encoding that reads only this block's own
	// changes runs while that commit is still going, and waits below instead.
	settleBeforeEncoding := e.encodingReadsTheStore()
	if settleBeforeEncoding {
		e.blockPhases.SetPhase(phaseAwaitCommit)
		if err := e.awaitPipelineCommit(); err != nil {
			return nil, err
		}
	}
	var misc []gigatypes.MiscChange
	if e.blockChangeSetEncoder != nil {
		e.blockPhases.SetPhase(phaseEncodeChangesets)
		// Built on demand: indexing the block's changes costs a pass over them, and most
		// encodings never read state.
		after := func() precompiles.State {
			return &precompileState{db: newNativeStateDB(newPendingOverlay(source, &result.ChangeSet)), readOnly: true}
		}
		misc, err = e.blockChangeSetEncoder(last, source, result, after)
		if err != nil {
			return nil, fmt.Errorf("encode block changes for block %d: %w", req.Context.Number, err)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for i, block := range blocks {
		if err := e.storeChunkReceipts(ctx, block, i+1 < len(blocks)); err != nil {
			return nil, err
		}
	}
	if receiptHasher := e.receiptHasher; receiptHasher != nil {
		e.blockPhases.SetPhase(phaseSubmitReceiptHash)
		if err := receiptHasher.Submit(ctx, roadHeight, roadReceipts(blocks)); err != nil {
			return nil, fmt.Errorf("submit receipts to be hashed for block %d: %w", roadHeight, err)
		}
	}
	// One commit is in flight at a time, so the previous one lands before this block starts its
	// own. It has had this block's whole execution to run, so it rarely still holds.
	if !settleBeforeEncoding {
		e.blockPhases.SetPhase(phaseAwaitCommit)
		if err := e.awaitPipelineCommit(); err != nil {
			return nil, err
		}
	}
	e.blockPhases.SetPhase(phaseCommitState)
	if err := e.startPipelineCommit(roadHeight, last.Number, misc, &result.ChangeSet); err != nil {
		return nil, fmt.Errorf("commit state changes for block %d: %w", roadHeight, err)
	}
	// A restart replays blocks the archive may already hold.
	if store := e.archive; store != nil {
		for _, block := range blocks {
			if block.context.Number > store.LatestBlock() {
				if err := store.ArchiveBlock(ctx, archiveBlock(block)); err != nil {
					return nil, fmt.Errorf("archive block %d: %w", block.context.Number, err)
				}
			}
		}
	}
	ok = true
	return result, nil
}

func (e *Executor) storeChunkReceipts(ctx context.Context, block finalizedBlock, more bool) error {
	if e.receiptStore == nil {
		return nil
	}
	e.blockPhases.SetPhase(phaseEncodeReceipts)
	records, err := e.receiptRecordsParallel(ctx, block)
	if err != nil {
		return fmt.Errorf("encode receipts for block %d: %w", block.context.Number, err)
	}
	e.blockPhases.SetPhase(phaseWriteReceipts)
	metadata := receiptdb.BlockMetadata{
		EvmBlockHeader: abevm.EvmBlockHeader{
			Height: block.context.Number, Timestamp: block.context.UnixNano,
			ParentHash: block.context.ParentHash, BaseFee: *uint256.MustFromBig(block.context.BaseFee),
			GasLimit: block.context.GasLimit, GasUsed: block.gasUsed,
			LogsBloom: ethtypes.MergeBloom(block.receipts),
		},
		RoadHeight:      block.context.RoadHeight,
		Hash:            block.context.BlockHash,
		MoreInRoadBlock: more,
	}
	if err := e.receiptStore.SetBlock(ctx, metadata, records); err != nil {
		return fmt.Errorf("store receipts for block %d: %w", block.context.Number, err)
	}
	return nil
}

// encodingReadsTheStore reports whether encoding a block's changesets reads the store as well as
// the block's own changes, which decides whether encoding may overlap the previous block's commit.
//
// A block encoder is caller-supplied and free to read whatever it likes, so one is assumed to read
// the store unless it was registered as store-independent: assuming otherwise would surrender the
// receipt-stage slack on every block.
func (e *Executor) encodingReadsTheStore() bool {
	return e.blockChangeSetEncoder != nil && e.blockEncoderReadsStore
}

// AwaitCommits blocks until every block this executor has run is committed, and reports the first
// commit that failed.
//
// A block's commit runs behind the block that follows it, so the state a block produced is not in
// the store when ExecutePreparedBlock returns. A caller that reads the store directly — rather than
// through the next block's execution, which sees it regardless — has to wait here first. A run has
// to call it before reporting success, or a failed final commit goes unnoticed.
//
// A failure is remembered, so every later call reports it too, and it is safe to call from several
// goroutines at once.
func (e *Executor) AwaitCommits() error {
	if e == nil {
		return nil
	}
	return e.awaitPipelineCommit()
}

// pipelinePending returns the indexed changes of a block whose commit has not been waited on yet, or
// nil when the store is caught up.
func (e *Executor) pipelinePending() *pendingIndex {
	e.pipelineMu.Lock()
	defer e.pipelineMu.Unlock()
	return e.pipelineIndex
}

// awaitPipelineCommit blocks until the in-flight commit has landed, reporting the first commit that
// failed. After it returns the store holds every block this executor has run, so the next view
// opens on a known height and needs no overlay.
//
// The commit closes its channel rather than sending on it, so however many goroutines wait here
// they are all released.
func (e *Executor) awaitPipelineCommit() error {
	// Looped because a commit may have started while this waiter was blocked on the last one, and
	// the promise is that every block is committed when this returns, not merely the one in flight
	// when it was called.
	for {
		e.pipelineMu.Lock()
		done := e.pipelineDone
		e.pipelineMu.Unlock()
		if done == nil {
			break
		}
		<-done
		e.pipelineMu.Lock()
		// Only the waiters on this commit retire it; a later one owns its own state.
		if e.pipelineDone == done {
			if e.pipelineErr != nil && e.pipelineFailure == nil {
				e.pipelineFailure = fmt.Errorf("commit state changes: %w", e.pipelineErr)
			}
			e.pipelineDone = nil
			e.pipelineIndex = nil
			e.pipelineErr = nil
		}
		e.pipelineMu.Unlock()
	}
	e.pipelineMu.Lock()
	defer e.pipelineMu.Unlock()
	return e.pipelineFailure
}

// startPipelineCommit writes the block in the background and records what it changed, so the next
// block reads those changes through an overlay rather than waiting for the write. On a closed
// executor it commits synchronously instead.
//
// Commits stay ordered because only one is ever in flight: awaitPipelineCommit lands the previous
// one before this is called.
func (e *Executor) startPipelineCommit(roadHeight abevm.RoadHeight, evmHeight abevm.EvmHeight, misc []gigatypes.MiscChange, changes *StateChangeSet) error {
	// A produced set is never modified, so the commit shares its arrays with the block result rather
	// than copying them. Clipped so the misc writes cannot land in capacity the result still holds.
	pending := &StateChangeSet{
		Accounts: changes.Accounts,
		Storage:  changes.Storage,
		Misc:     append(slices.Clip(changes.Misc), misc...),
	}
	// Close sets closed before taking storeMu, which the caller holds, so a block that sees it
	// unset is one Close waits for.
	if e.closed.Load() {
		if err := e.awaitPipelineCommit(); err != nil {
			return err
		}
		return e.stateStore.CommitStateChanges(roadHeight, pending)
	}
	done := make(chan struct{})
	e.pipelineMu.Lock()
	if failure := e.pipelineFailure; failure != nil {
		e.pipelineMu.Unlock()
		return failure
	}
	index := newPendingIndex(pending)
	e.pipelineIndex = index
	e.pipelineDone = done
	e.pipelineErr = nil
	e.pipelineMu.Unlock()
	e.recordExecutedChanges(evmHeight, index)

	go func() {
		err := e.stateStore.CommitStateChanges(roadHeight, pending)
		e.pipelineMu.Lock()
		e.pipelineErr = err
		e.pipelineMu.Unlock()
		close(done)
	}()
	return nil
}

type gigaSnapshotStateReader struct {
	snapshot     gigatypes.EVMStateView
	missingState StateReader
}

// A non-zero balance, nonce, or code proves the account exists in the snapshot,
// so the getters below only pay for the AccountExists probe when the field read
// back zero and a missingState fallback could change the answer.

func (r gigaSnapshotStateReader) GetBalance(addr common.Address) *big.Int {
	balance := r.snapshot.GetBalance(addr)
	if balance == (common.Hash{}) && r.useMissingState(addr) {
		return cloneBig(r.missingState.GetBalance(addr))
	}
	return new(big.Int).SetBytes(balance[:])
}

func (r gigaSnapshotStateReader) GetNonce(addr common.Address) uint64 {
	nonce := r.snapshot.GetNonce(addr)
	if nonce == 0 && r.useMissingState(addr) {
		return r.missingState.GetNonce(addr)
	}
	return nonce
}

func (r gigaSnapshotStateReader) GetCode(addr common.Address) []byte {
	code := r.snapshot.GetCode(addr)
	if len(code) == 0 && r.useMissingState(addr) {
		return cloneBytes(r.missingState.GetCode(addr))
	}
	return cloneBytes(code)
}

// ReadAccount returns addr's balance, nonce, code and stored code hash in one row read, and fetches
// code only for an account that has some. It declines an account the snapshot lacks when
// missingState must answer for it. Satisfies baseAccountReader.
func (r gigaSnapshotStateReader) ReadAccount(addr common.Address) (AccountState, common.Hash, bool) {
	row, exists := r.snapshot.ReadAccount(addr)
	if !exists {
		return AccountState{}, common.Hash{}, r.missingState == nil
	}
	account := AccountState{
		Balance: new(big.Int).SetBytes(row.Balance[:]),
		Nonce:   row.Nonce,
	}
	// An account with the empty-code hash has no code, so the code store need not be asked.
	if row.CodeHash != gigatypes.EmptyCodeHash {
		account.Code = cloneBytes(r.snapshot.GetCode(addr))
	}
	return account, row.CodeHash, true
}

// GetState reads addr's slot from the snapshot, whether or not addr has an account there.
func (r gigaSnapshotStateReader) GetState(addr common.Address, key common.Hash) common.Hash {
	return r.snapshot.GetStorage(addr, key)
}

// StoredBalance returns addr's balance in the snapshot, 0 when it has no account row.
func (r gigaSnapshotStateReader) StoredBalance(addr common.Address) *big.Int {
	balance := r.snapshot.GetBalance(addr)
	return new(big.Int).SetBytes(balance[:])
}

// useMissingState reports whether addr's balance, nonce and code must be served
// from missingState: a fallback is configured and the snapshot holds no account
// for addr.
func (r gigaSnapshotStateReader) useMissingState(addr common.Address) bool {
	return r.missingState != nil && !r.snapshot.AccountExists(addr)
}
