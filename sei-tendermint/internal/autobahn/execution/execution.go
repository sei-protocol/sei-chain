// Package execution runs the application over the blocks the BlockStore has made durable.
package execution

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/sei-protocol/sei-chain/giga/apphash/builder"
	gigametrics "github.com/sei-protocol/sei-chain/giga/metrics"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/execution/metrics"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/scope"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
	"github.com/sei-protocol/seilog"
)

var logger = seilog.NewLogger("tendermint", "internal", "autobahn", "execution")

// Config configures an Executor.
type Config struct {
	// GenDoc is the genesis a fresh app is initialized from.
	GenDoc *types.GenesisDoc
	// App is the application blocks are executed on.
	App *abevm.Proxy
	// Signer parses block transactions and retains admitted senders until execution.
	Signer *abevm.Signer
	// AppHashBuilder receives each block's hash before the block runs.
	AppHashBuilder builder.AppHashBuilder
	// BlockStore holds the blocks to execute.
	BlockStore *blockstore.Store
	// MaxBlocksInFlight is how many blocks Run may have in FinalizeBlock at once: one executing,
	// and the rest being prepared. Values below 1 run blocks one at a time.
	MaxBlocksInFlight int
}

// Executor executes durable blocks on the app, one at a time in road order.
type Executor struct {
	cfg      *Config
	executed utils.AtomicSend[executedBlocks]
}

// New returns an Executor for cfg.
func New(cfg *Config) *Executor {
	return &Executor{
		cfg: cfg,
		executed: utils.NewAtomicSend(newExecutedBlocks(executedBlock{
			height: utils.Clamp[atypes.RoadHeight](cfg.App.LastBlockHeight()),
		})),
	}
}

// Run initializes the app, then executes the durable blocks after its tip in
// road order until ctx is canceled or a block fails. Up to MaxBlocksInFlight
// blocks are in flight at once: one executing, and the rest being prepared.
func (e *Executor) Run(ctx context.Context) error {
	next, err := e.initApp(ctx)
	if err != nil {
		return err
	}
	err = scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		inFlightLimit := max(e.cfg.MaxBlocksInFlight, 1)
		inFlight := utils.NewSemaphore(inFlightLimit)
		results := make(chan scope.JoinHandle[executedBlock], inFlightLimit)
		s.Spawn(func() error {
			for n := next; ; n++ {
				mark := time.Now()
				release, err := inFlight.Acquire(ctx)
				if err != nil {
					return err
				}
				mark = abevm.ObserveStage("wait_slot", mark)
				block, err := e.cfg.BlockStore.WaitForBlock(ctx, n)
				if err != nil {
					return fmt.Errorf("WaitForBlock(%v): %w", n, err)
				}
				abevm.ObserveStage("load", mark)
				header := block.Header()
				// Reported here, in road order: the builder requires each height to follow the last.
				if err := e.cfg.AppHashBuilder.ReportBlockHash(ctx, uint64(header.Height()), [32]byte(header.Hash())); err != nil {
					return fmt.Errorf("AppHashBuilder.ReportBlockHash(%v): %w", header.Height(), err)
				}
				result := s.Spawn1(func() (executedBlock, error) {
					defer release()
					executed, err := e.executeBlock(ctx, block)
					if err != nil {
						return executedBlock{}, fmt.Errorf("executeBlock(%v): %w", n, err)
					}
					return executed, nil
				})
				if err := utils.Send(ctx, results, result); err != nil {
					return err
				}
			}
		})
		for {
			result, err := utils.Recv(ctx, results)
			if err != nil {
				return err
			}
			executed, err := result.Join(ctx)
			if err != nil {
				return err
			}
			e.publishExecuted(executed)
		}
	})
	// The app's height, not the executed window's: a block in flight at a cancel finishes unpublished.
	logger.Info("Execution stopped", "last_executed", e.cfg.App.LastBlockHeight())
	return err
}

// initApp brings the app to a state execution can extend: InitChain on a fresh
// app, or the committed tip's header on restart. It returns the first road to
// execute.
func (e *Executor) initApp(ctx context.Context) (atypes.RoadHeight, error) {
	app := e.cfg.App
	info := app.Info()
	last, ok := utils.SafeCast[atypes.RoadHeight](info.LastBlockHeight)
	if !ok {
		return 0, fmt.Errorf("invalid info.LastBlockHeight = %v", info.LastBlockHeight)
	}
	if last == 0 {
		// Fresh start: CometBFT handshaker is skipped in giga mode (see
		// node.go: shouldHandshake = !stateSync && !gigaEnabled), so we
		// call InitChain ourselves to seed the store before the first block. A
		// resumed app reports its durable height and refuses initialization.
		next, ok := utils.SafeCast[atypes.RoadHeight](e.cfg.GenDoc.InitialHeight)
		if !ok || next == 0 {
			return 0, fmt.Errorf("invalid GenDoc.InitialHeight = %v", e.cfg.GenDoc.InitialHeight)
		}
		gasLimit, ok := utils.SafeCast[uint64](e.cfg.GenDoc.ConsensusParams.Block.MaxGas)
		if !ok || gasLimit == 0 {
			return 0, fmt.Errorf("invalid genesis block gas limit: %d", e.cfg.GenDoc.ConsensusParams.Block.MaxGas)
		}
		if err := app.InitChain(abevm.InitConfig{InitialHeight: next, GasLimit: gasLimit}); err != nil {
			return 0, fmt.Errorf("App.InitChain(): %w", err)
		}
		return next, nil
	}
	// Blocks execute only once durable, so the app tip is in the BlockStore
	// unless retention has passed it.
	block, err := e.cfg.BlockStore.WaitForBlock(ctx, last)
	if err != nil {
		if errors.Is(err, atypes.ErrPruned) {
			return 0, fmt.Errorf("app tip %d is below the BlockStore retention floor, so its header cannot be loaded: %w", last, err)
		}
		return 0, fmt.Errorf("WaitForBlock(%v): %w", last, err)
	}
	app.RestoreBlockTime(block.Header().Timestamp())
	metrics.HeadBlockTimestamp.Set(block.Header().Timestamp().Unix())
	return last + 1, nil
}

// executeBlock finalizes b and returns its execution result. FinalizeBlock may
// still be running for earlier blocks; the app finalizes them in road order.
func (e *Executor) executeBlock(ctx context.Context, b *atypes.RoadBlock) (executedBlock, error) {
	app := e.cfg.App
	header := b.Header()
	blockTxs := b.Txs()
	raw := make([]abevm.RawTx, len(blockTxs))
	for i, tx := range blockTxs {
		raw[i] = tx
	}
	// The parser decides from the transaction bytes and the chain ID alone, so every node drops the
	// same transactions and executes the rest of the block.
	abevm.BlockTxs.Observe(float64(len(raw)))
	mark := time.Now()
	txs, dropped := e.cfg.Signer.ParseValidTxs(raw)
	abevm.ObserveStage("parse", mark)
	if len(dropped) > 0 {
		reportParseDrops(ctx, b, dropped)
	}

	e.cfg.Signer.ForgetTxs(txs)
	resp, err := app.FinalizeBlock(ctx, abevm.FinalizeBlockReq{
		Txs: txs,
		// The road block hash identifies the block before execution and is fed as the block hash to EVM contracts.
		Hash:   common.Hash(header.Hash()),
		Height: header.Height(),
		Time:   header.Timestamp(),
	})
	if err != nil {
		return executedBlock{}, fmt.Errorf("app.FinalizeBlock(): %w", err)
	}
	return executedBlock{height: header.Height(), gasUsed: resp.GasUsed, timestamp: header.Timestamp()}, nil
}

// reportParseDrops logs the transactions of b that the parser dropped, in one warning for the block and
// one debug line per transaction, and counts them.
func reportParseDrops(ctx context.Context, b *atypes.RoadBlock, dropped []abevm.DroppedTx) {
	first := dropped[0]
	logger.Warn("Dropped unparseable transactions from a committed block",
		"height", b.Header().Height(),
		"count", len(dropped),
		"first_index", first.Index,
		"first_lane", laneOfTx(b, first.Index),
		"first_err", first.Err)
	// laneOfTx walks the lane blocks for each transaction, so the walk runs only when debug logging is on.
	if logger.Enabled(ctx, slog.LevelDebug) {
		for _, d := range dropped {
			logger.DebugContext(ctx, "Dropped an unparseable transaction from a committed block",
				"height", b.Header().Height(),
				"index", d.Index,
				"lane", laneOfTx(b, d.Index),
				"err", d.Err)
		}
	}
	metrics.DroppedTxsParse.Add(int64(len(dropped)))
}

// laneOfTx returns the lane of the lane block that holds the transaction at index i of b.Txs().
func laneOfTx(b *atypes.RoadBlock, i int) atypes.LaneID {
	for _, block := range b.LaneBlocks() {
		n := len(block.Payload().Txs())
		if i < n {
			return block.Header().Lane()
		}
		i -= n
	}
	panic(fmt.Sprintf("transaction index beyond the %d transactions of the road block", len(b.Txs())))
}

// publishExecuted records b in the executed-block window, the gas metric and the head block
// timestamp metric. Blocks must be published in road order.
func (e *Executor) publishExecuted(b executedBlock) {
	gigametrics.SetStoragePhase(gigametrics.StoragePhaseBookkeeping)
	metrics.GasUsed.Add(utils.Clamp[int64](b.gasUsed))
	metrics.HeadBlockTimestamp.Set(b.timestamp.Unix())
	e.executed.Store(e.executed.Load().push(b))
	gigametrics.EndStoragePhase()
}
