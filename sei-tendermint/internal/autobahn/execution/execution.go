// Package execution runs the application over the blocks the BlockStore has made durable.
package execution

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/sei-protocol/sei-chain/giga/apphash/builder"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/upgrade"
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
	// UpgradeHeld is set once Run holds for an upgrade this binary has no handler for.
	UpgradeHeld *utils.AtomicSend[bool]
}

// Executor executes durable blocks on the app, one at a time in road order.
type Executor struct {
	cfg      *Config
	executed utils.AtomicSend[atypes.ExecutedBlocks]
}

// New returns an Executor for cfg.
func New(cfg *Config) *Executor {
	return &Executor{
		cfg: cfg,
		executed: utils.NewAtomicSend(atypes.NewExecutedBlocks(atypes.ExecutedBlock{
			Height: utils.Clamp[atypes.RoadHeight](cfg.App.LastBlockHeight()),
		})),
	}
}

// ExecutedBlocks publishes the most recently committed blocks.
func (e *Executor) ExecutedBlocks() utils.AtomicRecv[atypes.ExecutedBlocks] {
	return e.executed.Subscribe()
}

// Run initializes the app, then executes the durable blocks after its tip in
// road order with up to MaxBlocksInFlight blocks executing or in preparation.
// A missing upgrade handler stops execution and holds Run until ctx is canceled.
func (e *Executor) Run(ctx context.Context) error {
	next, err := e.initApp(ctx)
	if err != nil {
		return err
	}
	err = scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		inFlightLimit := max(e.cfg.MaxBlocksInFlight, 1)
		inFlight := utils.NewSemaphore(inFlightLimit)
		results := make(chan scope.JoinHandle[atypes.ExecutedBlock], inFlightLimit)
		s.Spawn(func() error {
			for n := next; ; n++ {
				release, err := inFlight.Acquire(ctx)
				if err != nil {
					return err
				}
				block, err := e.cfg.BlockStore.WaitForBlock(ctx, n)
				if err != nil {
					return fmt.Errorf("WaitForBlock(%v): %w", n, err)
				}
				header := block.Header()
				// Reported here, in road order: the builder requires each height to follow the last.
				if err := e.cfg.AppHashBuilder.ReportBlockHash(ctx, uint64(header.Height()), [32]byte(header.Hash())); err != nil {
					return fmt.Errorf("AppHashBuilder.ReportBlockHash(%v): %w", header.Height(), err)
				}
				result := s.Spawn1(func() (atypes.ExecutedBlock, error) {
					defer release()
					executed, err := e.executeBlock(ctx, block)
					if err != nil {
						return atypes.ExecutedBlock{}, fmt.Errorf("executeBlock(%v): %w", n, err)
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
	if needed, ok := errors.AsType[*upgrade.NeededError](err); ok {
		e.holdForUpgrade(ctx, needed)
		return nil
	}
	return err
}

// holdForUpgrade sets UpgradeHeld and UpgradeHalted, then repeats needed's log
// entry and halt line every minute until ctx is canceled.
func (e *Executor) holdForUpgrade(ctx context.Context, needed *upgrade.NeededError) {
	// Left set at shutdown, so consensus does not resume before it stops.
	e.cfg.UpgradeHeld.Store(true)
	metrics.UpgradeHalted.Set(1)
	defer metrics.UpgradeHalted.Set(0)

	// FinalizeBlock already emitted the initial upgrade signal.
	for utils.Sleep(ctx, time.Minute) == nil {
		logger.Error(needed.Error())
		needed.PrintHaltLine()
	}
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
	return last + 1, nil
}

// executeBlock finalizes b and returns its execution result. FinalizeBlock may
// still be running for earlier blocks; the app finalizes them in road order.
func (e *Executor) executeBlock(ctx context.Context, b *atypes.RoadBlock) (atypes.ExecutedBlock, error) {
	app := e.cfg.App
	header := b.Header()
	blockTxs := b.Txs()
	raw := make([]abevm.RawTx, len(blockTxs))
	for i, tx := range blockTxs {
		raw[i] = tx
	}
	txs, err := e.cfg.Signer.ParseTxs(raw)
	if err != nil {
		return atypes.ExecutedBlock{}, fmt.Errorf("decode block transactions: %w", err)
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
		return atypes.ExecutedBlock{}, fmt.Errorf("app.FinalizeBlock(): %w", err)
	}
	return atypes.ExecutedBlock{Height: header.Height(), GasUsed: resp.GasUsed}, nil
}

// publishExecuted records b in the executed-block window and the gas metric.
// Blocks must be published in road order.
func (e *Executor) publishExecuted(b atypes.ExecutedBlock) {
	gigametrics.SetStoragePhase(gigametrics.StoragePhaseBookkeeping)
	metrics.GasUsed.Add(utils.Clamp[int64](b.GasUsed))
	e.executed.Store(e.executed.Load().Push(b))
	gigametrics.EndStoragePhase()
}
