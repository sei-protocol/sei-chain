package evmonly

import (
	"cmp"
	"context"
	"slices"
)

// occMinRegroupedConflicts is the fewest conflicting results worth regrouping, which indexes the block's
// writes a second time. It is not measured.
const occMinRegroupedConflicts = 16

// occLink ties a transaction to the first writer of a state key it accesses later in the block.
type occLink struct {
	txIndex int32
	writer  int32
	// conflict is set when the transaction executed without that key's earlier writes.
	conflict bool
}

// regroupConflicts executes conflicting results again as chains of dependent transactions, which run in
// parallel, and reports whether it did. writes indexes results, and no longer does once it has.
func (r occSpeculativeRunner) regroupConflicts(
	ctx context.Context,
	pool *occWorkerPool,
	source StateReader,
	results []occTxExecution,
	writes *stateAccessIndex,
	validation *occValidationResult,
) (bool, error) {
	links, err := conflictLinks(ctx, pool, results, writes)
	if err != nil {
		return false, err
	}
	chains := conflictChains(len(results), links)
	if chains == nil {
		return false, nil
	}
	for _, chain := range chains {
		validation.rerunCount += uint64(len(chain))
	}
	validation.maxIncarnation = max(validation.maxIncarnation, 1)
	// Sender chains hold the ids up to len(results).
	firstID := senderChain(len(results) + 1) //nolint:gosec // a block holds far fewer than 2^31 transactions.
	return true, r.runChains(ctx, pool, chains, firstID, source, results)
}

// conflictLinks returns each worker's share of the links between results.
func conflictLinks(ctx context.Context, pool *occWorkerPool, results []occTxExecution, writes *stateAccessIndex) ([][]occLink, error) {
	links := make([][]occLink, pool.workers)
	err := pool.Run(ctx, len(results), func(workerCtx context.Context, workerID int, workers int) error {
		var found []occLink
		for i := workerID; i < len(results); i += workers {
			if err := workerCtx.Err(); err != nil {
				return err
			}
			idx, chain := clampSpanBound(i), results[i].chain
			link := func(span txIndexSpan) {
				if span.first < idx {
					found = append(found, occLink{txIndex: idx, writer: span.first, conflict: span.overlaps(0, idx, chain)})
				}
			}
			writes.visitSpans(results[i].readSet, link)
			writes.visitSpans(results[i].writeSet, link)
		}
		links[workerID] = found
		return nil
	})
	return links, err
}

// conflictChains groups the txCount transactions that links connect and returns, longest first, the groups
// holding a conflict, each in block order. It returns nil when too few transactions conflict.
func conflictChains(txCount int, links [][]occLink) [][]int {
	conflicting := make([]bool, txCount)
	conflicts := 0
	parent := make([]int32, txCount)
	for i := range parent {
		parent[i] = clampSpanBound(i)
	}
	root := func(i int32) int32 {
		for parent[i] != i {
			parent[i] = parent[parent[i]]
			i = parent[i]
		}
		return i
	}
	for _, found := range links {
		for _, link := range found {
			if link.conflict && !conflicting[link.txIndex] {
				conflicting[link.txIndex] = true
				conflicts++
			}
			a, b := root(link.txIndex), root(link.writer)
			parent[max(a, b)] = min(a, b)
		}
	}
	if conflicts < occMinRegroupedConflicts {
		return nil
	}

	conflictingRoots := make([]bool, txCount)
	for i, conflict := range conflicting {
		if conflict {
			conflictingRoots[root(clampSpanBound(i))] = true
		}
	}
	chainOf := make(map[int32]int, conflicts)
	var chains [][]int
	for i := range txCount {
		r := root(clampSpanBound(i))
		if !conflictingRoots[r] {
			continue
		}
		c, ok := chainOf[r]
		if !ok {
			c = len(chains)
			chainOf[r] = c
			chains = append(chains, nil)
		}
		chains[c] = append(chains[c], i)
	}
	slices.SortStableFunc(chains, func(a, b []int) int { return cmp.Compare(len(b), len(a)) })
	return chains
}

// visitSpans calls visit with the span of every recorded write that an access in set depends on, except
// balance credits.
func (i *stateAccessIndex) visitSpans(set occAccessSet, visit func(txIndexSpan)) {
	for _, access := range set.addrs {
		spans, ok := i.shard(access.address).addrs[access.address]
		if !ok {
			continue
		}
		if spans.present&spanAccount != 0 {
			visit(spans.account)
		}
		if access.kinds&accessBitAccount != 0 && spans.present&spanTouched != 0 {
			visit(spans.touched)
		}
		if access.kinds&accessBitBalance != 0 && spans.present&spanBalance != 0 {
			visit(spans.balance)
		}
		if access.kinds&accessBitNonce != 0 && spans.present&spanNonce != 0 {
			visit(spans.nonce)
		}
		if access.kinds&accessBitCode != 0 && spans.present&spanCode != 0 {
			visit(spans.code)
		}
	}
	for _, slot := range set.storage {
		if span, ok := i.shards[occStorageShardOf(slot.address, slot.key)].storage[slot]; ok {
			visit(span)
		}
		shard := i.shard(slot.address)
		if !shard.hasAccountWrites {
			continue
		}
		if spans, ok := shard.addrs[slot.address]; ok && spans.present&spanAccount != 0 {
			visit(spans.account)
		}
	}
}
