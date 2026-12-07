package producer

import (
	"context"
	"errors"
	"fmt"
	"runtime"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/avail"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/consensus"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/scope"
	"golang.org/x/time/rate"
)

// Config is the config of the block scope.
type Config struct {
	MaxGasWantedPerBlock    uint64
	MaxGasEstimatedPerBlock uint64
	MaxTxsPerBlock          uint64
	// TESTONLY: max rate at which lane is produced. It can be used to do
	// benchmarks with stable throughput, in case execution performance degrades
	// when overloaded.
	MaxTxsPerSecond utils.Option[uint64]
	// Max number of CheckTx calls executed concurrently by InsertTx.
	// None or Some(0) means half of GOMAXPROCS, at least 1.
	MaxConcurrentCheckTx utils.Option[uint64]
}

func (c *Config) maxConcurrentCheckTx() int {
	if v, ok := c.MaxConcurrentCheckTx.Get(); ok && v > 0 {
		return utils.Clamp[int](v)
	}
	return max(1, runtime.GOMAXPROCS(0)/2)
}

const minTxGas = 21000

func (c *Config) maxTxsPerBlock() uint64 {
	return min(types.MaxTxsPerLaneBlock, c.MaxTxsPerBlock)
}

// State is the block producer state.
type State struct {
	cfg             *Config
	app             *abevm.Proxy
	mempool         utils.AtomicSend[utils.Option[*mempool]] // None when not producing
	consensus       *consensus.State
	checkTxSem      *utils.Semaphore // bounds CheckTx calls.
	insertTxSem     *utils.Semaphore // bounds InsertTx calls waiting for mempool capacity.
	insertTxLimiter *rate.Limiter
}

// NewState constructs a new block producer state.
// Mempool starts None; alignMempool creates it for each produce session.
func NewState(cfg *Config, consensus *consensus.State, app *abevm.Proxy) *State {
	limit := rate.Inf
	burst := 1
	if l, ok := cfg.MaxTxsPerSecond.Get(); ok {
		limit = rate.Limit(l)
		burst = int(l + cfg.MaxTxsPerBlock) // nolint:gosec
	}
	return &State{
		cfg:             cfg,
		app:             app,
		mempool:         utils.NewAtomicSend(utils.None[*mempool]()),
		consensus:       consensus,
		checkTxSem:      utils.NewSemaphore(cfg.maxConcurrentCheckTx()),
		insertTxSem:     utils.NewSemaphore(1),
		insertTxLimiter: rate.NewLimiter(limit, burst),
	}
}

// Run runs the background tasks of the producer state:
// * prunes executed lane blocks from mempool
// * pushes new lane blocks from mempool to avail state
// Note that mempool capacity bounds the number of unexecuted blocks of the local lane.
// This is needed so that we can track the evm nonces of sequenced txs - mempool admits txs
// sequentially in the nonce order.
func (s *State) Run(ctx context.Context) error {
	availState := s.consensus.Avail()
	for ctx.Err() == nil {
		lane, err := availState.WaitForLocalLane(ctx)
		if err != nil {
			return err
		}

		// WaitUntilClosed ends the session; runMempool is background and torn down with it.
		if err := scope.Run(ctx, func(ctx context.Context, sc scope.Scope) error {
			sc.SpawnBg(func() error {
				return utils.IgnoreCancel(s.runMempool(ctx, availState, lane))
			})
			return availState.WaitUntilClosed(ctx, lane)
		}); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (s *State) runMempool(ctx context.Context, availState *avail.State, lane types.LaneID) error {
	return scope.Run(ctx, func(ctx context.Context, scope scope.Scope) error {
		// Register mempool for lane.
		firstBlock := s.consensus.Avail().NextBlock(lane)
		mp := newMempool(availState.ConsensusSpec().Load().Epoch, lane, firstBlock)
		s.mempool.Store(utils.Some(mp))
		defer func() {
			s.mempool.Store(utils.None[*mempool]())
			for m, ctrl := range mp.inner.Lock() {
				m.closed = true
				ctrl.Updated()
			}
		}()
		scope.SpawnBg(func() error {
			specs := availState.ConsensusSpec()
			for current := specs.Load(); ; {
				for m, ctrl := range mp.inner.Lock() {
					m.epoch = current.Epoch
					ctrl.Updated()
				}
				next, err := specs.Wait(ctx, func(next types.ConsensusSpec) bool { return next.Epoch != current.Epoch })
				if err != nil {
					return err
				}
				current = next
			}
		})
		scope.SpawnBg(func() error {
			// Task pruning executed lane blocks from the mempool
			dataState := s.consensus.Data()
			var err error
			for toExecute := firstBlock; ; {
				if toExecute, err = dataState.WaitUntilExecuted(ctx, lane, toExecute); err != nil {
					return err
				}
				s.pruneMempool(mp, toExecute)
			}
		})
		scope.SpawnBg(func() error {
			// Task pushing blocks from mempool to avail state.
			for toProduce := firstBlock; ctx.Err() == nil; toProduce += 1 {
				if err := availState.WaitForCapacity(ctx, lane, toProduce); err != nil {
					if errors.Is(err, avail.ErrLaneClosed) {
						return nil
					}
					return fmt.Errorf("availState.WaitForCapacity(): %w", err)
				}
				payload, err := mp.waitForPayload(ctx, toProduce)
				if err != nil {
					return err
				}
				if _, err := availState.ProduceLocalBlock(lane, toProduce, payload); err != nil {
					if errors.Is(err, avail.ErrLaneClosed) {
						return nil
					}
					return fmt.Errorf("availState.ProduceLocalBlock(): %w", err)
				}
			}
			return ctx.Err()
		})
		return availState.WaitUntilClosed(ctx, lane)
	})
}
