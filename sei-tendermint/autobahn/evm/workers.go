package evm

import (
	"sync/atomic"

	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/scope"
)

// claimSize is the number of transactions a worker takes per claim.
const claimSize = 16

// forEach calls fn for every index below n, with workers goroutines claiming claimSize indexes
// at a time.
func forEach(n int, workers int, fn func(i int)) {
	if n == 0 {
		return
	}
	if workers <= 1 || n == 1 {
		for i := range n {
			fn(i)
		}
		return
	}
	workers = min(workers, n)

	var claimed atomic.Int64
	// No task returns an error, so Parallel returns nil.
	_ = scope.Parallel(func(s scope.ParallelScope) error {
		for range workers {
			s.Spawn(func() error {
				for {
					start := int(claimed.Add(claimSize)) - claimSize
					if start >= n {
						return nil
					}
					for i := start; i < min(start+claimSize, n); i++ {
						fn(i)
					}
				}
			})
		}
		return nil
	})
}
