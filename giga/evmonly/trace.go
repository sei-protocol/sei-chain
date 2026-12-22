package evmonly

import (
	"bytes"
	"context"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"

	gigatypes "github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types"
)

// ViewState returns the state view holds, with no block applied. The result is in memory only,
// reads through view, and belongs to the caller; it must not be used once view is closed. Its Error
// reports the first read of view that failed, even after a reverted snapshot.
func (e *Executor) ViewState(view gigatypes.EVMStateView) vm.SeiStateDB {
	source, reads := e.recordingReader(view)
	return &replayedStateDB{nativeStateDB: newNativeStateDB(source), reads: reads}
}

// ReplayState returns the in-memory state after req's begin blockers and transactions,
// applying canonical ordering unless TxsOrdered is true. The caller owns the result and
// must keep view open while using it; Error reports the first failed read, even after a revert.
func (e *Executor) ReplayState(ctx context.Context, view gigatypes.EVMStateView, req BlockRequest) (vm.SeiStateDB, error) {
	source, reads := e.recordingReader(view)
	base := e.replayBase(req.Context, source)
	begin, err := e.runBlockStart(req.Context, base, true)
	if err != nil {
		return nil, err
	}
	started := newPendingOverlay(base, &begin)
	stateDB := newNativeStateDB(started)
	replayed := &replayedStateDB{nativeStateDB: stateDB, reads: reads}
	if len(req.Txs) == 0 {
		return replayed, nil
	}
	prepared, err := e.PrepareBlock(req)
	if err != nil {
		return nil, err
	}
	ordered := prepared.orderTxs(source)
	chainConfig := e.chainConfig(ordered.Context)
	evm := vm.NewEVMWithCustomPrecompiles(EVMBlockContext(ordered.Context, started), stateDB, chainConfig, vm.Config{}, e.customContracts)
	stateDB.SetEVM(evm)
	// executeTx does not watch ctx, so the EVM is stopped mid-transaction once ctx ends.
	stop := context.AfterFunc(ctx, evm.Cancel)
	defer stop()
	gasPool := core.NewGasPool(ordered.Context.GasLimit)
	baseFee := cloneOptionalBig(ordered.Context.BaseFee)
	for txIndex, p := range ordered.Txs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if _, _, err := e.executeTx(evm, stateDB, gasPool, ordered.Context, p, txIndex, uint(txIndex), baseFee); err != nil { //nolint:gosec // G115: txIndex is non-negative.
			return nil, fmt.Errorf("replay tx %d %s: %w", txIndex, p.Hash(), err)
		}
	}
	// A canceled EVM stops a transaction part way, leaving a state no block produced.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return replayed, nil
}

// replayBase supplies the history slot overwritten at the start of a Prague block.
func (e *Executor) replayBase(block BlockContext, source StateReader) StateReader {
	if block.Number == 0 || !recordsParentHash(block, e.chainConfig(block)) {
		return source
	}
	if !bytes.Equal(source.GetCode(params.HistoryStorageAddress), params.HistoryStorageCode) {
		return source
	}
	// The canonical EIP-2935 system call unconditionally overwrites this slot.
	// Its old value affects only unmetered SSTORE gas and may predate the archive.
	return newPendingOverlay(source, &StateChangeSet{Storage: []StorageChange{{
		Address: params.HistoryStorageAddress,
		Key:     historySlot(block.Number - 1),
		Value:   block.ParentHash,
	}}})
}

// recordingReader returns a reader of view that records the first read that fails in the returned
// failedRead.
func (e *Executor) recordingReader(view gigatypes.EVMStateView) (failedReadRecorder, *failedRead) {
	reads := &failedRead{}
	return failedReadRecorder{
		reader:  gigaSnapshotStateReader{snapshot: view, missingState: e.missingState},
		failure: reads,
	}, reads
}

// replayedStateDB is a replayed state whose Error also reports a failed read of the state under it.
type replayedStateDB struct {
	*nativeStateDB
	reads *failedRead
}

// Error returns the first read of the underlying state that failed, or else the state's own error.
func (s *replayedStateDB) Error() error {
	if s.reads.err != nil {
		return s.reads.err
	}
	return s.nativeStateDB.Error()
}

// failedRead holds the first read of a state that failed. Unlike nativeStateDB's own error, a
// reverted snapshot does not clear it.
type failedRead struct {
	err error
}

// failedReadRecorder serves reads from reader and records in failure the first one that panics. The
// panic continues, so the execution making the read stops where it would have.
type failedReadRecorder struct {
	reader  gigaSnapshotStateReader
	failure *failedRead
}

func (r failedReadRecorder) GetBalance(addr common.Address) *big.Int {
	defer r.record()
	return r.reader.GetBalance(addr)
}

func (r failedReadRecorder) GetNonce(addr common.Address) uint64 {
	defer r.record()
	return r.reader.GetNonce(addr)
}

func (r failedReadRecorder) GetCode(addr common.Address) []byte {
	defer r.record()
	return r.reader.GetCode(addr)
}

func (r failedReadRecorder) GetState(addr common.Address, key common.Hash) common.Hash {
	defer r.record()
	return r.reader.GetState(addr, key)
}

// ReadAccount satisfies baseAccountReader, as reader does.
func (r failedReadRecorder) ReadAccount(addr common.Address) (AccountState, common.Hash, bool) {
	defer r.record()
	return r.reader.ReadAccount(addr)
}

// record records a read that panicked and lets the panic continue. It must be deferred by the read.
func (r failedReadRecorder) record() {
	if p := recover(); p != nil {
		if r.failure.err == nil {
			if err, ok := p.(error); ok {
				r.failure.err = fmt.Errorf("read the EVM state: %w", err)
			} else {
				r.failure.err = fmt.Errorf("read the EVM state: %v", p)
			}
		}
		panic(p)
	}
}
