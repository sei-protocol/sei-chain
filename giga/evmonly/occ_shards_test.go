package evmonly

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"math/big"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"
)

func TestOCCShardOfIsMonotonicAndCoversEveryShard(t *testing.T) {
	seen := map[int]bool{}
	previous := 0
	for first := range 256 {
		addr := common.Address{byte(first), 0xff}
		shard := occShardOf(addr)
		require.GreaterOrEqual(t, shard, previous, "shards must follow address order")
		require.Less(t, shard, occStateShards)
		seen[shard] = true
		previous = shard
	}
	require.Len(t, seen, occStateShards)
}

func TestOCCShardsOwnedByPartitionsTheShards(t *testing.T) {
	for _, workers := range []int{1, 3, 8, 64, 100} {
		var union occShardSet
		for workerID := range workers {
			owned := occShardsOwnedBy(workerID, workers)
			require.False(t, union.intersects(owned), "workers=%d worker %d overlaps another", workers, workerID)
			union |= owned
		}
		require.Equal(t, occAllShards, union, "workers=%d", workers)
	}
}

func TestConflictsWithinHonoursBothBounds(t *testing.T) {
	addr := testAddress(0xa1)
	key := stateAccessKey{kind: stateAccessBalance, address: addr}
	writes := newStateAccessIndex()
	writes.addAllAt(5, occAccessSetFromKeys(key))

	require.False(t, writes.conflictsWithin(key, 0, 5, noChain), "a write at the reader's own index is not a conflict")
	require.False(t, writes.conflictsWithin(key, 0, 3, noChain), "a write above the reader is not a conflict")
	require.False(t, writes.conflictsWithin(key, 6, 10, noChain), "a write below the source prefix is not a conflict")
	require.True(t, writes.conflictsWithin(key, 0, 6, noChain))
	require.True(t, writes.conflictsWithin(key, 5, 6, noChain))
	require.False(t, writes.conflictsWithin(key, 6, 6, noChain), "an empty range holds no writes")
	require.False(t, writes.conflictsWithin(stateAccessKey{kind: stateAccessBalance, address: testAddress(0xa2)}, 0, 10, noChain))
}

func TestConflictsWithinSpanOnlyOverApproximates(t *testing.T) {
	addr := testAddress(0xa1)
	key := stateAccessKey{kind: stateAccessBalance, address: addr}
	writes := newStateAccessIndex()
	writes.addAllAt(2, occAccessSetFromKeys(key))
	writes.addAllAt(9, occAccessSetFromKeys(key))

	require.True(t, writes.conflictsWithin(key, 4, 7, noChain), "a gap inside the span is reported as a conflict")
	require.False(t, writes.conflictsWithin(key, 0, 2, noChain))
	require.False(t, writes.conflictsWithin(key, 10, 20, noChain))
}

func TestCumulativeGasFromStopsBeforeOverflow(t *testing.T) {
	results := []occTxExecution{{gasUsed: 10}, {gasUsed: 20}, {gasUsed: math.MaxUint64}, {gasUsed: 1}}

	cumulative, to := cumulativeGasFrom(nil, results, 1, 100)
	require.Equal(t, 2, to)
	require.Equal(t, []uint64{100, 120}, cumulative)

	cumulative, to = cumulativeGasFrom(cumulative, results[:2], 0, 0)
	require.Equal(t, 2, to)
	require.Equal(t, []uint64{0, 10, 30}, cumulative)
}

func TestFirstUnacceptedResultReturnsTheLowestRejection(t *testing.T) {
	pool := newOCCWorkerPool(8)
	defer pool.Close()
	const count = 1000
	results := make([]occTxExecution, count)
	for i := range results {
		results[i] = occTxExecution{gasLimit: 1, gasUsed: 1}
	}
	cumulative, to := cumulativeGasFrom(nil, results, 0, 0)
	require.Equal(t, count, to)
	writes := newStateAccessIndex()

	stop, err := firstUnacceptedResult(context.Background(), pool, results, writes, math.MaxUint64, 0, to, cumulative)
	require.NoError(t, err)
	require.Equal(t, count, stop, "every result is acceptable")

	for _, rejected := range []int{999, 640, 333, 1} {
		results[rejected].err = errOCCMaxIncarnation
		stop, err = firstUnacceptedResult(context.Background(), pool, results, writes, math.MaxUint64, 0, to, cumulative)
		require.NoError(t, err)
		require.Equal(t, rejected, stop)
	}

	results[0].err = errOCCMaxIncarnation
	stop, err = firstUnacceptedResult(context.Background(), pool, results, writes, math.MaxUint64, 0, to, cumulative)
	require.NoError(t, err)
	require.Equal(t, 0, stop, "a rejection at from itself stops the pass before it accepts anything")
}

func TestSerialBackoffDoublesWhileParallelPassesAcceptTooLittle(t *testing.T) {
	const n = 10_000
	var backoff serialBackoff
	require.True(t, backoff.parallelPassDue(0))
	require.Equal(t, 1, backoff.serialEnd(0, n), "without a stretch the serial frontier takes one result")

	backoff.record(0, 0)
	require.False(t, backoff.parallelPassDue(occMinParallelValidation-1))
	require.True(t, backoff.parallelPassDue(occMinParallelValidation))
	require.Equal(t, occMinParallelValidation, backoff.serialEnd(0, n))

	next := occMinParallelValidation
	backoff.record(next, 1)
	require.Equal(t, next+2*occMinParallelValidation, backoff.serialEnd(next, n))
	next = backoff.serialEnd(next, n)
	backoff.record(next, 1)
	require.Equal(t, next+4*occMinParallelValidation, backoff.serialEnd(next, n))
	require.Equal(t, 100, backoff.serialEnd(next, 100), "the stretch never runs past the block")

	next = backoff.serialEnd(next, n)
	backoff.record(next, occMinParallelValidation)
	require.True(t, backoff.parallelPassDue(next))
	backoff.record(next, 0)
	require.Equal(t, next+occMinParallelValidation, backoff.serialEnd(next, n), "a pass that accepts enough resets the stretch")
}

func TestFirstUnacceptedResultRejectsGasAndConflicts(t *testing.T) {
	pool := newOCCWorkerPool(4)
	defer pool.Close()
	addr := testAddress(0xb1)
	key := stateAccessKey{kind: stateAccessNonce, address: addr}
	results := make([]occTxExecution, 200)
	for i := range results {
		results[i] = occTxExecution{gasLimit: 10, gasUsed: 10}
	}
	results[150].readSet = occAccessSetFromKeys(key)
	writes := newStateAccessIndex()
	writes.addAllAt(20, occAccessSetFromKeys(key))
	cumulative, to := cumulativeGasFrom(nil, results, 0, 0)

	stop, err := firstUnacceptedResult(context.Background(), pool, results, writes, math.MaxUint64, 0, to, cumulative)
	require.NoError(t, err)
	require.Equal(t, 150, stop, "a read of a write inside [sourcePrefix, txIndex) is rejected")

	results[150].sourcePrefix = 21
	stop, err = firstUnacceptedResult(context.Background(), pool, results, writes, math.MaxUint64, 0, to, cumulative)
	require.NoError(t, err)
	require.Equal(t, len(results), stop, "a write below the source prefix is already accounted for")

	stop, err = firstUnacceptedResult(context.Background(), pool, results, writes, 10*100, 0, to, cumulative)
	require.NoError(t, err)
	require.Equal(t, 100, stop, "the first result over the block gas limit is rejected")
}

func TestTouchedShardsCoversEveryAddressTheResultChanged(t *testing.T) {
	written := common.Address{0x00}
	credited := common.Address{0x40}
	changed := common.Address{0x80}
	result := occTxExecution{
		writeSet:                 occAccessSetFromKeys(stateAccessKey{kind: stateAccessNonce, address: written}),
		commutativeBalanceDeltas: []commutativeBalanceDelta{{address: credited, delta: big.NewInt(1)}},
	}
	result.changeSet.Storage = append(result.changeSet.Storage, StorageChange{Address: changed})

	touched := result.touchedShards()
	for _, addr := range []common.Address{written, credited, changed} {
		require.True(t, touched.has(occShardOf(addr)), "%s", addr)
	}
	require.False(t, touched.has(occShardOf(common.Address{0x20})))
}

func TestSmallMergeStaysOnTheCallingGoroutine(t *testing.T) {
	pool := newOCCWorkerPool(4)
	pool.Close()
	state := newBlockSTMState(NewMemoryState())
	state.apply(&occTxExecution{
		changeSet: StateChangeSet{Accounts: []AccountChange{{Address: common.Address{0x00}, Account: AccountState{Nonce: 1}}}},
	})
	require.Less(t, state.keyCount(), occMinParallelMergeKeys)

	var changes StateChangeSet
	require.NoError(t, state.changeSetIntoParallel(context.Background(), pool, &changes), "a closed pool is never touched below the threshold")
	require.Equal(t, state.ChangeSet(), changes)
}

func TestReleaseBlockSTMStateClearsBlockData(t *testing.T) {
	state := acquireBlockSTMState(NewMemoryState())
	for i := range occStateShards {
		addr := common.Address{byte(i * 4)}
		state.apply(&occTxExecution{
			changeSet: StateChangeSet{Accounts: []AccountChange{{
				Address: addr,
				Account: AccountState{Balance: big.NewInt(int64(i + 1)), Code: []byte{0x60, byte(i)}},
			}}},
		})
	}
	releaseBlockSTMState(state)
	for i := range state.shards {
		shard := &state.shards[i]
		require.Empty(t, shard.accounts)
		require.Empty(t, shard.accountIndex)
		account := shard.accounts[:1][0].change.Account
		require.Nil(t, account.Balance, "a released shard must not keep a balance reachable")
		require.Nil(t, account.Code, "a released shard must not keep code reachable")
	}
}

func TestParallelPassLooksAheadTwiceWhatItLastAccepted(t *testing.T) {
	pool := newOCCWorkerPool(4)
	defer pool.Close()
	runner := occSpeculativeRunner{blockCtx: vm.BlockContext{GasLimit: math.MaxUint64}}
	results := make([]occTxExecution, 3*occMinPassLookahead)
	for i := range results {
		results[i] = occTxExecution{gasLimit: 1, gasUsed: 1}
	}
	results[occMinPassLookahead+100].err = errOCCMaxIncarnation
	state := newBlockSTMValidationState(NewMemoryState(), len(results))
	var validation occValidationResult
	pass := func() int {
		accepted, err := (&Executor{}).acceptValidatedPrefix(t.Context(), runner, pool, results, state, &validation)
		require.NoError(t, err)
		return accepted
	}

	require.Equal(t, occMinPassLookahead, pass(), "the first pass stops at its look-ahead")
	require.Equal(t, 2*occMinPassLookahead, state.passLookahead)
	require.Equal(t, 100, pass(), "a pass still stops at the first rejection")
	require.Equal(t, occMinPassLookahead, state.passLookahead, "a short run resets the look-ahead")
	require.Equal(t, uint64(occMinPassLookahead+100), state.cumulativeGasUsed)

	state.nextToValidate++
	buffer := &state.passCumulative[:1][0]
	require.Equal(t, occMinPassLookahead, pass())
	require.Same(t, buffer, &state.passCumulative[:1][0], "the cumulative-gas buffer is reused")
}

func TestSortShardAddrEntriesMatchesBytesCompare(t *testing.T) {
	cases := []struct {
		name  string
		build func() []addrSortEntry
	}{
		{
			name:  "empty",
			build: func() []addrSortEntry { return nil },
		},
		{
			name: "small_inline",
			build: func() []addrSortEntry {
				entries := make([]addrSortEntry, 32)
				for i := range entries {
					entries[i] = addrSortEntry{
						address: common.Address{0x40 | byte(i%4), byte(31 - i), byte(i * 7)},
						index:   int32(i), //nolint:gosec // bounded by test slice length.
					}
				}
				return entries
			},
		},
		{
			name: "uniform_radix",
			build: func() []addrSortEntry {
				entries := make([]addrSortEntry, 1500)
				for i := range entries {
					x := uint64(i*2654435761 + 17)
					var addr common.Address
					addr[0] = 0x80 | byte(x&0x03)
					addr[1] = byte(x >> 2)
					addr[2] = byte(x >> 10)
					addr[19] = byte(i)
					entries[i] = addrSortEntry{address: addr, index: int32(i)} //nolint:gosec // bounded by test slice length.
				}
				return entries
			},
		},
		{
			name: "skewed_single_bucket",
			build: func() []addrSortEntry {
				entries := make([]addrSortEntry, 200)
				for i := range entries {
					var addr common.Address
					addr[18] = byte((200 - i) >> 8)
					addr[19] = byte(200 - i)
					entries[i] = addrSortEntry{address: addr, index: int32(i)} //nolint:gosec // bounded by test slice length.
				}
				return entries
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.build()
			want := append([]addrSortEntry(nil), got...)
			slices.SortFunc(want, func(a, b addrSortEntry) int {
				return bytes.Compare(a.address[:], b.address[:])
			})
			got = sortShardAddrEntries(got, nil)
			require.Equal(t, want, got)
		})
	}
}

func TestOCCLargeBlockDeterminismAndPoolReuse(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping multi-pass determinism test in short mode")
	}
	profile := occScenarioProfile{name: "conflict_free_2500", blockTxs: 2_500, independentPercent: 100}
	scenario := newOCCScenario(t, profile, 1)
	block1 := scenario.block(t, 1)
	block2 := scenario.block(t, 2)

	runPair := func(workers int) (*BlockResult, *BlockResult) {
		state := scenario.genesis()
		exec := NewExecutor(Config{MinGasPrice: big.NewInt(0), OCCWorkers: workers}, withTestState(state))
		defer exec.Close()
		r1, err := exec.ExecuteBlock(t.Context(), block1)
		require.NoError(t, err)
		state.ApplyChangeSet(r1.ChangeSet)
		r2, err := exec.ExecuteBlock(t.Context(), block2)
		require.NoError(t, err)
		return r1, r2
	}

	seq1, seq2 := runPair(1)
	par1, par2 := runPair(8)

	for i, pair := range [][2]*BlockResult{{seq1, par1}, {seq2, par2}} {
		seq, par := pair[0], pair[1]
		require.Equal(t, seq.GasUsed, par.GasUsed, "block %d gas used", i+1)
		require.Equal(t, seq.Txs, par.Txs, "block %d tx results", i+1)
		require.Equal(t, seq.Receipts, par.Receipts, "block %d receipts", i+1)
		for k := 1; k < len(par.ChangeSet.Accounts); k++ {
			require.Negative(t, bytes.Compare(par.ChangeSet.Accounts[k-1].Address[:], par.ChangeSet.Accounts[k].Address[:]), "block %d account order", i+1)
		}
		require.Equal(t, canonicalChangeSet(seq.ChangeSet), canonicalChangeSet(par.ChangeSet), "block %d changeset", i+1)
	}
}

func TestOCCAccessSetAndDeltaLookupThreshold(t *testing.T) {
	for _, count := range []int{8, occLinearLookupThreshold, occLinearLookupThreshold + 1, 128} {
		t.Run(fmt.Sprintf("n=%d", count), func(t *testing.T) {
			stateDB := newNativeStateDB(nil)
			stateDB.enableAccessTracking()
			addrs := make([]common.Address, count)
			for i := range count {
				addr := common.BigToAddress(big.NewInt(int64(count - i + 100)))
				addrs[i] = addr
				if i%2 == 0 {
					stateDB.markWrite(stateAccessKey{kind: stateAccessBalance, address: addr})
				} else {
					stateDB.markWrite(stateAccessKey{kind: stateAccessNonce, address: addr})
				}
				stateDB.addCommutativeBalance(addr, uint256.NewInt(uint64(i+1)))
			}

			_, writes := stateDB.takeAccessSets()
			deltas := stateDB.takeCommutativeBalanceDeltas()

			for i, addr := range addrs {
				require.Equal(t, i%2 == 0, writes.hasBalanceWrite(addr))
				require.Equal(t, i%2 != 0, writes.hasKey(stateAccessKey{kind: stateAccessNonce, address: addr}))
				got := findCommutativeBalanceDelta(deltas, addr)
				require.NotNil(t, got)
				require.Equal(t, int64(i+1), got.Int64())
			}
			absent := common.BigToAddress(big.NewInt(999999))
			require.False(t, writes.hasBalanceWrite(absent))
			require.Nil(t, findCommutativeBalanceDelta(deltas, absent))
		})
	}
}
