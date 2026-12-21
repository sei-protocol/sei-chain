package state

import (
	"sync"
	"time"

	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/mempool"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

func cachingStateFetcher(store Store) func() (State, error) {
	const ttl = time.Second

	var (
		last  time.Time
		mutex = &sync.Mutex{}
		cache State
		err   error
	)

	return func() (State, error) {
		mutex.Lock()
		defer mutex.Unlock()

		if time.Since(last) < ttl && cache.ChainID != "" {
			return cache, nil
		}

		cache, err = store.Load()
		if err != nil {
			return State{}, err
		}
		last = time.Now()

		return cache, nil
	}

}

// TxConstraintsFetcherFromStore returns the precomputed consensus-derived mempool limits for the
// current persisted state.
func TxConstraintsFetcherFromStore(store Store) mempool.TxConstraintsFetcher {
	fetch := cachingStateFetcher(store)

	return func() (mempool.TxConstraints, error) {
		state, err := fetch()
		if err != nil {
			return mempool.TxConstraints{}, err
		}

		return TxConstraintsForState(state), nil
	}
}

func TxConstraintsForState(state State) mempool.TxConstraints {
	return mempool.TxConstraints{
		MaxDataBytes: types.MaxDataBytesNoEvidenceForCommit(
			state.ConsensusParams.Block.MaxBytes,
			maxLastCommitBytes(state),
		),
		MaxGas: state.ConsensusParams.Block.MaxGas,
	}
}

// maxLastCommitBytes returns the maximum size of the last commit of the next
// block: signed by the last validators, or by the current ones at the first height.
func maxLastCommitBytes(state State) int64 {
	n := types.MaxCommitBytesForValidators(state.Validators)
	if state.LastValidators != nil {
		n = max(n, types.MaxCommitBytesForValidators(state.LastValidators))
	}
	return n
}
