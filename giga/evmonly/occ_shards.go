package evmonly

import (
	"bytes"
	"context"
	"encoding/binary"
	"math"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/ethereum/go-ethereum/common"
)

// occStateShards is the number of address shards the accepted prefix and the write index are split
// into. Shards are contiguous address ranges, so concatenating per-shard output in shard order keeps
// it in canonical address order. The value is a design choice, not a measurement: occShardSet is a
// uint64 bitmask, and 64 ranges give each worker several shards to balance over.
const occStateShards = 64

// occMaxPooledShardEntries caps per-shard slice/map capacity retained in sync.Pool so outlier
// blocks do not pin heap memory indefinitely.
const occMaxPooledShardEntries = 16384

// occMinParallelValidation is the fewest results a parallel validation pass is worth running for;
// below it, waking the pool costs more than validating on the calling goroutine. The value is the
// package's pool threshold, shared with occParallelReceiptThreshold; it is not measured for validation.
const occMinParallelValidation = 64

// occMinParallelMergeKeys is the fewest accepted keys a parallel merge is worth running for; below
// it, the merge runs on the calling goroutine and appends straight into the pooled changeset. The
// value is the threshold of the account prefetch this merge replaced; it is not measured for the merge.
const occMinParallelMergeKeys = 256

// occCancellationCheckInterval is how many items a worker handles between context checks: rare enough
// that the check costs little, often enough that a cancelled pass stops promptly. It is not measured.
const occCancellationCheckInterval = 64

// occMinPassLookahead is the fewest results a parallel validation pass looks ahead over. A pass looks
// ahead at most twice as far as the previous pass accepted, and at least this far. 2048 covers a
// block of about 1,800 transactions, the giga-testnet block size, in one pass.
const occMinPassLookahead = 2048

// occAllShards is the set of every shard.
const occAllShards = occShardSet(math.MaxUint64)

var _ = [1]struct{}{}[occStateShards-64] // occShardSet has exactly one bit per shard.

// occShardSet is a set of shards, one bit per shard.
type occShardSet uint64

// occShardOf returns the shard that holds addr. Hash-derived addresses spread evenly over the shards,
// but a hot contract, or addresses with leading zero bytes, put their keys in one shard; that costs
// parallelism, not correctness.
func occShardOf(addr common.Address) int {
	return int(addr[0]) * occStateShards / 256
}

// occSlotRange returns which of a contract's occStateShards contiguous slot ranges holds slot.
func occSlotRange(slot common.Hash) int {
	return int(slot[0]) * occStateShards / 256
}

// occStorageShardOf returns the shard that holds a storage slot of addr. A contract's slot ranges are spread
// over every shard, starting from the contract's own.
func occStorageShardOf(addr common.Address, slot common.Hash) int {
	return (occShardOf(addr) + occSlotRange(slot)) % occStateShards
}

func (s occShardSet) has(shard int) bool { return s&(1<<shard) != 0 }

func (s occShardSet) with(shard int) occShardSet { return s | 1<<shard }

func (s occShardSet) intersects(other occShardSet) bool { return s&other != 0 }

// occShardsOwnedBy assigns the shards round-robin across the pool's workers.
func occShardsOwnedBy(workerID int, workers int) occShardSet {
	var owned occShardSet
	for shard := workerID; shard < occStateShards; shard += workers {
		owned = owned.with(shard)
	}
	return owned
}

// touchedShards returns the shards of every address the result wrote, credited, or changed, so a
// worker can skip the result outright when none of them is its own.
func (r *occTxExecution) touchedShards() occShardSet {
	var touched occShardSet
	for i := range r.writeSet.addrs {
		touched = touched.with(occShardOf(r.writeSet.addrs[i].address))
	}
	for i := range r.writeSet.storage {
		touched = touched.with(occStorageShardOf(r.writeSet.storage[i].address, r.writeSet.storage[i].key))
	}
	for i := range r.commutativeBalanceDeltas {
		touched = touched.with(occShardOf(r.commutativeBalanceDeltas[i].address))
	}
	for i := range r.changeSet.Accounts {
		touched = touched.with(occShardOf(r.changeSet.Accounts[i].Address))
	}
	for i := range r.changeSet.Storage {
		touched = touched.with(occStorageShardOf(r.changeSet.Storage[i].Address, r.changeSet.Storage[i].Key))
	}
	return touched
}

// indexResults records every result's writes, each worker filling the shards it owns.
func (i *stateAccessIndex) indexResults(ctx context.Context, pool *occWorkerPool, results []occTxExecution, txShards []occShardSet) error {
	if len(results) < occMinParallelValidation {
		for txIndex := range results {
			result := &results[txIndex]
			idx := clampSpanBound(txIndex)
			i.addSpan(txIndexSpan{first: idx, last: idx, chain: result.chain}, result.writeSet, occAllShards, 0)
			i.addCommutativeBalanceDeltasAt(txIndex, result.commutativeBalanceDeltas)
		}
		return ctx.Err()
	}
	shardHint := max(len(results)/32, 16)
	return pool.Run(ctx, occStateShards, func(workerCtx context.Context, workerID int, workers int) error {
		owns := occShardsOwnedBy(workerID, workers)
		var lastCreditAddr common.Address
		var lastCreditSpan txIndexSpan
		hasLastCredit := false
		for txIndex, shards := range txShards {
			if txIndex%occCancellationCheckInterval == 0 {
				if err := workerCtx.Err(); err != nil {
					return err
				}
			}
			if !shards.intersects(owns) {
				continue
			}
			result := &results[txIndex]
			idx := clampSpanBound(txIndex)
			i.addSpan(txIndexSpan{first: idx, last: idx, chain: result.chain}, result.writeSet, owns, shardHint)
			for j := range result.commutativeBalanceDeltas {
				d := result.commutativeBalanceDeltas[j]
				if d.delta == nil || d.delta.Sign() == 0 {
					continue
				}
				if !owns.has(occShardOf(d.address)) {
					continue
				}
				if hasLastCredit && d.address == lastCreditAddr {
					lastCreditSpan.last = idx
					continue
				}
				if hasLastCredit {
					i.addCommutativeBalanceDeltaSpan(lastCreditAddr, lastCreditSpan, shardHint)
				}
				lastCreditAddr = d.address
				lastCreditSpan = txIndexSpan{first: idx, last: idx}
				hasLastCredit = true
			}
		}
		if hasLastCredit {
			i.addCommutativeBalanceDeltaSpan(lastCreditAddr, lastCreditSpan, shardHint)
		}
		return nil
	})
}

// acceptValidatedPrefix validates the results from the frontier onward across the pool, stopping at
// the first one the serial frontier would not accept as it stands, and folds the accepted run into
// the prefix. It returns how many results it accepted.
func (e *Executor) acceptValidatedPrefix(
	ctx context.Context,
	runner occSpeculativeRunner,
	pool *occWorkerPool,
	results []occTxExecution,
	state *blockSTMValidationState,
	validation *occValidationResult,
) (int, error) {
	from := state.nextToValidate
	if len(results)-from < occMinParallelValidation {
		return 0, nil
	}
	end := min(len(results), from+state.passLookahead)
	cumulative, to := cumulativeGasFrom(state.passCumulative, results[:end], from, state.cumulativeGasUsed)
	state.passCumulative = cumulative
	stop, err := firstUnacceptedResult(ctx, pool, results, state.writes, runner.blockCtx.GasLimit, from, to, cumulative)
	if err != nil {
		return 0, err
	}
	state.passLookahead = max(occMinPassLookahead, 2*(stop-from))
	if stop == from {
		return 0, nil
	}
	if err := state.prefix.applyRange(ctx, pool, results[from:stop], state.txShards[from:stop]); err != nil {
		return 0, err
	}
	validation.validationCount += uint64(stop - from) //nolint:gosec // stop > from.
	state.cumulativeGasUsed = cumulative[stop-from]
	state.nextToValidate = stop
	return stop - from, nil
}

// cumulativeGasFrom fills cumulative, reusing its capacity, with the block gas used before each result
// at or after from, plus one trailing entry for the gas used after the last. It stops at the first
// result whose gas would overflow the counter and returns that index, or len(results) when none does.
func cumulativeGasFrom(cumulative []uint64, results []occTxExecution, from int, gasUsedBefore uint64) ([]uint64, int) {
	if size := len(results) - from + 1; cap(cumulative) < size {
		cumulative = make([]uint64, 0, size)
	}
	cumulative = append(cumulative[:0], gasUsedBefore)
	for i := from; i < len(results); i++ {
		gasUsed := results[i].gasUsed
		if gasUsed > math.MaxUint64-cumulative[i-from] {
			return cumulative, i
		}
		cumulative = append(cumulative, cumulative[i-from]+gasUsed)
	}
	return cumulative, len(results)
}

// firstUnacceptedResult returns the lowest index in [from, to) whose result the serial frontier
// would not accept given every result before it accepted, or to when it would accept them all.
func firstUnacceptedResult(
	ctx context.Context,
	pool *occWorkerPool,
	results []occTxExecution,
	writes *stateAccessIndex,
	blockGasLimit uint64,
	from int,
	to int,
	cumulative []uint64,
) (int, error) {
	var stop atomic.Int64
	stop.Store(int64(to))
	err := pool.Run(ctx, to-from, func(workerCtx context.Context, workerID int, workers int) error {
		for i := from + workerID; i < to; i += workers {
			if int64(i) >= stop.Load() {
				return nil
			}
			if (i-from)%occCancellationCheckInterval < workers {
				if err := workerCtx.Err(); err != nil {
					return err
				}
			}
			if stmFrontierAccepts(&results[i], writes, cumulative[i-from], blockGasLimit, i) {
				continue
			}
			lowerStop(&stop, int64(i))
			return nil
		}
		return nil
	})
	return int(stop.Load()), err
}

func lowerStop(stop *atomic.Int64, index int64) {
	for {
		current := stop.Load()
		if current <= index || stop.CompareAndSwap(current, index) {
			return
		}
	}
}

// stmFrontierAccepts mirrors the serial frontier's decision for a result at txIndex, without
// recording anything: the frontier records the outcome itself when it reaches the result.
func stmFrontierAccepts(result *occTxExecution, writes *stateAccessIndex, cumulativeGasUsed uint64, blockGasLimit uint64, txIndex int) bool {
	if result.err != nil {
		return false
	}
	if _, err := stmGasFailure(result, cumulativeGasUsed, blockGasLimit); err != nil {
		return false
	}
	lo := result.sourcePrefix
	for i := range result.readSet.addrs {
		entry := result.readSet.addrs[i]
		if writes.conflictsWithinAddrKinds(entry.address, entry.kinds, lo, txIndex, result.chain) {
			return false
		}
	}
	for i := range result.readSet.storage {
		slot := result.readSet.storage[i]
		if writes.conflictsWithinStorage(slot.address, slot.key, lo, txIndex, result.chain) {
			return false
		}
	}
	for i := range result.writeSet.addrs {
		entry := result.writeSet.addrs[i]
		if writes.conflictsWithinAddrKinds(entry.address, entry.kinds, lo, txIndex, result.chain) {
			return false
		}
	}
	for i := range result.writeSet.storage {
		slot := result.writeSet.storage[i]
		if writes.conflictsWithinStorage(slot.address, slot.key, lo, txIndex, result.chain) {
			return false
		}
	}
	return true
}

// applyRange folds a run of accepted results into the prefix in block order, each worker applying
// the shards it owns.
func (s *blockSTMState) applyRange(ctx context.Context, pool *occWorkerPool, results []occTxExecution, txShards []occShardSet) error {
	shardHint := max(len(results)/32, 16)
	return pool.Run(ctx, occStateShards, func(workerCtx context.Context, workerID int, workers int) error {
		owns := occShardsOwnedBy(workerID, workers)
		var cache occApplyCache
		for txIndex, shards := range txShards {
			if txIndex%occCancellationCheckInterval == 0 {
				if err := workerCtx.Err(); err != nil {
					return err
				}
			}
			if shards.intersects(owns) {
				s.applyOwned(&results[txIndex], owns, shardHint, &cache)
			}
		}
		return nil
	})
}

type addrSortEntry struct {
	address common.Address
	index   int32
}

type storageSortEntry struct {
	address common.Address
	key     common.Hash
	index   int32
}

func addrLess(a, b common.Address) bool {
	if ah, bh := binary.BigEndian.Uint64(a[0:8]), binary.BigEndian.Uint64(b[0:8]); ah != bh {
		return ah < bh
	}
	if am, bm := binary.BigEndian.Uint64(a[8:16]), binary.BigEndian.Uint64(b[8:16]); am != bm {
		return am < bm
	}
	return binary.BigEndian.Uint32(a[16:20]) < binary.BigEndian.Uint32(b[16:20])
}

func compareAddrSortEntry(a, b addrSortEntry) int {
	if addrLess(a.address, b.address) {
		return -1
	}
	if a.address == b.address {
		return 0
	}
	return 1
}

func insertionSortAddrEntries(entries []addrSortEntry) {
	for i := 1; i < len(entries); i++ {
		cur := entries[i]
		j := i - 1
		for j >= 0 && addrLess(cur.address, entries[j].address) {
			entries[j+1] = entries[j]
			j--
		}
		entries[j+1] = cur
	}
}

// sortShardAddrEntries assumes every entry in a shard shares the top 6 address bits (occStateShards == 64).
const (
	_ uint = occStateShards - 64
	_ uint = 64 - occStateShards
)

// sortShardAddrEntries sorts entries belonging to a single shard (sharing addr[0]>>2) in canonical
// lexicographical address order using a 256-bucket MSD radix pass on the next 8 address bits.
func sortShardAddrEntries(entries []addrSortEntry, scratch []addrSortEntry) []addrSortEntry {
	n := len(entries)
	if n <= 32 {
		insertionSortAddrEntries(entries)
		return entries
	}
	var counts [256]int
	for i := range entries {
		b := (entries[i].address[0]&0x03)<<6 | (entries[i].address[1] >> 2)
		counts[b]++
	}
	var offsets [256]int
	total := 0
	for b := range counts {
		offsets[b] = total
		total += counts[b]
	}
	if cap(scratch) < n {
		scratch = make([]addrSortEntry, n)
	} else {
		scratch = scratch[:n]
	}
	pos := offsets
	for i := range entries {
		b := (entries[i].address[0]&0x03)<<6 | (entries[i].address[1] >> 2)
		scratch[pos[b]] = entries[i]
		pos[b]++
	}
	for b := range counts {
		c := counts[b]
		if c <= 1 {
			continue
		}
		bucket := scratch[offsets[b] : offsets[b]+c]
		if c <= 32 {
			insertionSortAddrEntries(bucket)
		} else {
			slices.SortFunc(bucket, compareAddrSortEntry)
		}
	}
	return scratch
}

func compareStorageSortEntry(a, b storageSortEntry) int {
	if cmp := bytes.Compare(a.address[:], b.address[:]); cmp != 0 {
		return cmp
	}
	return bytes.Compare(a.key[:], b.key[:])
}

type occSortBuffers struct {
	accounts       [occStateShards][]addrSortEntry
	accountScratch [occStateShards][]addrSortEntry
	storage        [occStateShards][]storageSortEntry
}

var occSortBuffersPool = sync.Pool{
	New: func() any { return new(occSortBuffers) },
}

func acquireOCCSortBuffers() *occSortBuffers {
	return occSortBuffersPool.Get().(*occSortBuffers)
}

func releaseOCCSortBuffers(bufs *occSortBuffers) {
	if bufs == nil {
		return
	}
	for i := range bufs.accounts {
		if cap(bufs.accounts[i]) > occMaxPooledShardEntries {
			bufs.accounts[i] = nil
		} else {
			bufs.accounts[i] = bufs.accounts[i][:0]
		}
		if cap(bufs.accountScratch[i]) > occMaxPooledShardEntries {
			bufs.accountScratch[i] = nil
		} else {
			bufs.accountScratch[i] = bufs.accountScratch[i][:0]
		}
		if cap(bufs.storage[i]) > occMaxPooledShardEntries {
			bufs.storage[i] = nil
		} else {
			bufs.storage[i] = bufs.storage[i][:0]
		}
	}
	occSortBuffersPool.Put(bufs)
}

// changeSetIntoParallel writes the block's net state changes, in canonical order, computing each
// shard's part on the pool. The shards are independent of each other.
func (s *blockSTMState) changeSetIntoParallel(ctx context.Context, pool *occWorkerPool, changes *StateChangeSet) error {
	if pool == nil || s.keyCount() < occMinParallelMergeKeys {
		s.ChangeSetInto(changes)
		return ctx.Err()
	}
	changes.Reset()
	bufs := acquireOCCSortBuffers()
	defer releaseOCCSortBuffers(bufs)
	err := pool.Run(ctx, occStateShards, func(workerCtx context.Context, workerID int, workers int) error {
		for shardID := workerID; shardID < occStateShards; shardID += workers {
			if err := workerCtx.Err(); err != nil {
				return err
			}
			shard := &s.shards[shardID]
			accBuf := bufs.accounts[shardID][:0]
			if len(shard.accounts) > 0 {
				accBuf = slices.Grow(accBuf, len(shard.accounts))
				for idx := range shard.accounts {
					change := &shard.accounts[idx].change
					if change.NonceChanged() || change.CodeChanged() || change.BalanceChanged() {
						accBuf = append(accBuf, addrSortEntry{address: change.Address, index: int32(idx)}) //nolint:gosec // shard size fits in int32.
					}
				}
				sorted := sortShardAddrEntries(accBuf, bufs.accountScratch[shardID])
				if len(accBuf) > 32 {
					bufs.accountScratch[shardID] = accBuf
					accBuf = sorted
				}
			}
			bufs.accounts[shardID] = accBuf

			stBuf := bufs.storage[shardID][:0]
			if len(shard.storage) > 0 {
				stBuf = slices.Grow(stBuf, len(shard.storage))
				for idx := range shard.storage {
					change := &shard.storage[idx]
					if change.Value != change.PriorValue {
						stBuf = append(stBuf, storageSortEntry{address: change.Address, key: change.Key, index: int32(idx)}) //nolint:gosec // shard size fits in int32.
					}
				}
				slices.SortFunc(stBuf, compareStorageSortEntry)
			}
			bufs.storage[shardID] = stBuf
		}
		return nil
	})
	if err != nil {
		return err
	}
	var accountOffsets [occStateShards]int
	accountCount := 0
	for i := range occStateShards {
		accountOffsets[i] = accountCount
		accountCount += len(bufs.accounts[i])
	}
	storageRuns, storageCount := orderStorageRuns(&bufs.storage)
	if cap(changes.Accounts) < accountCount {
		changes.Accounts = make([]AccountChange, accountCount)
	} else {
		changes.Accounts = changes.Accounts[:accountCount]
	}
	if cap(changes.Storage) < storageCount {
		changes.Storage = make([]StorageChange, storageCount)
	} else {
		changes.Storage = changes.Storage[:storageCount]
	}
	return pool.Run(ctx, occStateShards, func(workerCtx context.Context, workerID int, workers int) error {
		for shardID := workerID; shardID < occStateShards; shardID += workers {
			if err := workerCtx.Err(); err != nil {
				return err
			}
			accEntries := bufs.accounts[shardID]
			if len(accEntries) > 0 {
				dst := changes.Accounts[accountOffsets[shardID]:]
				src := s.shards[shardID].accounts
				for k, entry := range accEntries {
					dst[k] = src[entry.index].change
				}
			}
			src := s.shards[shardID].storage
			for _, run := range storageRuns[shardID] {
				dst := changes.Storage[run.offset:]
				for k, entry := range run.entries {
					dst[k] = src[entry.index]
				}
			}
		}
		return nil
	})
}

// storageRun is one contract's changed slots within one shard, in slot order, and where they go in the block's
// changeset.
type storageRun struct {
	entries []storageSortEntry
	offset  int
}

// orderStorageRuns splits each shard's sorted entries by contract, places the pieces so that together they
// are in canonical order, and returns them by shard with the total entry count.
func orderStorageRuns(shards *[occStateShards][]storageSortEntry) ([occStateShards][]storageRun, int) {
	var runs [occStateShards][]storageRun
	var ordered []*storageRun
	for shardID, entries := range shards {
		for start := 0; start < len(entries); {
			end := start + 1
			for end < len(entries) && entries[end].address == entries[start].address {
				end++
			}
			runs[shardID] = append(runs[shardID], storageRun{entries: entries[start:end]})
			start = end
		}
	}
	for shardID := range runs {
		for i := range runs[shardID] {
			ordered = append(ordered, &runs[shardID][i])
		}
	}
	// A contract's slot ranges are contiguous, so its runs order by their first slot.
	slices.SortFunc(ordered, func(a, b *storageRun) int {
		return compareStorageSortEntry(a.entries[0], b.entries[0])
	})
	count := 0
	for _, run := range ordered {
		run.offset = count
		count += len(run.entries)
	}
	return runs, count
}

// keyCount returns how many keys the accepted prefix holds across all shards.
func (s *blockSTMState) keyCount() int {
	count := 0
	for i := range s.shards {
		shard := &s.shards[i]
		count += len(shard.accounts) + len(shard.storage)
	}
	return count
}
