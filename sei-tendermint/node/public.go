// Package node provides a high level wrapper around tendermint services.
package node

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"runtime/debug"

	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"
	"github.com/sei-protocol/seilog"
	"go.opentelemetry.io/otel/sdk/trace"

	gigaconfig "github.com/sei-protocol/sei-chain/giga/config"
	"github.com/sei-protocol/sei-chain/giga/evmonly"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/distribution"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/gov"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/staking"
	"github.com/sei-protocol/sei-chain/sei-db/bootstrap"
	abci "github.com/sei-protocol/sei-chain/sei-tendermint/abci/types"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"

	"github.com/sei-protocol/sei-chain/sei-tendermint/config"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/evmonlyapp"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/rpc/client/local"
	tmtypes "github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

var logger = seilog.NewLogger("tendermint", "node")

type options struct {
	freezeHeight uint64
	giga         gigaconfig.Config
}

var errAutobahnSeed = errors.New("autobahn is not supported in seed mode")

// Option configures optional node behavior.
type Option func(*options)

// WithFreezeHeight stops block sync and consensus before executing height; 0 disables freezing.
func WithFreezeHeight(height uint64) Option {
	return func(opts *options) {
		opts.freezeHeight = height
	}
}

// WithGigaConfig sets the [giga] app.toml section a Giga node opens its storage and runs its
// EVM-only executor with. Without it the node runs gigaconfig.DefaultConfig.
func WithGigaConfig(cfg gigaconfig.Config) Option {
	return func(opts *options) {
		opts.giga = cfg
	}
}

func resolveOptions(nodeOptions ...Option) options {
	opts := options{giga: gigaconfig.DefaultConfig}
	for _, apply := range nodeOptions {
		apply(&opts)
	}
	return opts
}

// New constructs a Tendermint node around an in-process ABCI application.
// A non-nil genesis document overrides the file selected by the node config.
func New(
	ctx context.Context,
	conf *config.Config,
	restartEvent func(),
	app abci.Application,
	gen *tmtypes.GenesisDoc,
	tracerProviderOptions []trace.TracerProviderOption,
	consensusPolicy tmtypes.ConsensusPolicy,
	nodeOptions ...Option,
) (_ local.NodeService, err error) {
	if err := validateNodeSetupConfig(conf); err != nil {
		return nil, err
	}
	opts := resolveOptions(nodeOptions...)
	if err := validateFreezeMode(conf.Mode, opts.freezeHeight); err != nil {
		return nil, err
	}
	if err := opts.giga.Validate(); err != nil {
		return nil, fmt.Errorf("giga config: %w", err)
	}
	if conf.AutobahnConfigFile != "" {
		applyExecutionRuntime(opts.giga.Execution)
	}
	genDoc, err := genesisDocument(conf, gen)
	if err != nil {
		return nil, err
	}
	nodeKey, err := tmtypes.LoadOrGenNodeKey(conf.NodeKeyFile())
	if err != nil {
		return nil, fmt.Errorf("failed to load or gen node key %s: %w", conf.NodeKeyFile(), err)
	}

	switch conf.Mode {
	case config.ModeFull, config.ModeValidator:
		return makeNode(
			ctx,
			conf,
			restartEvent,
			nodeKey,
			app,
			genDoc,
			config.DefaultDBProvider,
			tracerProviderOptions,
			consensusPolicy,
			nodeOptions...,
		)
	case config.ModeSeed:
		return makeSeedNode(
			ctx,
			conf,
			config.DefaultDBProvider,
			nodeKey,
			genDoc,
		)
	default:
		return nil, fmt.Errorf("%q is not a valid mode", conf.Mode)
	}
}

func validateFreezeMode(mode string, freezeHeight uint64) error {
	if freezeHeight == 0 || mode == config.ModeFull {
		return nil
	}
	switch mode {
	case config.ModeValidator, config.ModeSeed:
		return fmt.Errorf("freeze height is not supported in %s mode", mode)
	default:
		return nil
	}
}

func validateNodeSetupConfig(conf *config.Config) error {
	if conf.AutobahnConfigFile != "" && conf.Mode == config.ModeSeed {
		return errAutobahnSeed
	}
	return nil
}

// genesisDocument returns the genesis document the node starts from. A nil
// document is loaded from the config's genesis file. The result is validated.
func genesisDocument(conf *config.Config, gen *tmtypes.GenesisDoc) (*tmtypes.GenesisDoc, error) {
	if gen == nil {
		loaded, err := tmtypes.GenesisDocFromFile(conf.GenesisFile())
		if err != nil {
			return nil, fmt.Errorf("load genesis document: %w", err)
		}
		gen = loaded
	}
	if err := gen.ValidateAndComplete(); err != nil {
		return nil, fmt.Errorf("error in genesis doc: %w", err)
	}
	return gen, nil
}

// makeEVMApplication opens Autobahn storage and the epoch registry it holds, constructs the EVM
// application over both, and returns them with the giga state sync state of the home. It returns
// an error for a home with a pending restore that this start cannot finish.
// The caller owns the returned storage after construction succeeds.
func makeEVMApplication(
	ctx context.Context,
	conf *config.Config,
	giga gigaconfig.Config,
	genDoc *tmtypes.GenesisDoc,
) (_ abevm.Application, _ *bootstrap.GigaStorageManager, _ stateSyncStart, err error) {
	evmChainID, err := genDoc.GetAutobahn().GetEVMChainID()
	if err != nil {
		return nil, nil, stateSyncStart{}, fmt.Errorf("genesis autobahn config: %w", err)
	}
	committee, _, err := loadAutobahnCommittee(conf.AutobahnConfigFile)
	if err != nil {
		return nil, nil, stateSyncStart{}, fmt.Errorf("load Autobahn committee: %w", err)
	}
	start, err := readStateSyncStart(conf, committee, giga, genDoc)
	if err != nil {
		return nil, nil, stateSyncStart{}, err
	}
	storage, err := openAutobahnStorageManager(
		ctx, conf.RootDir, conf.Mode, committee, giga.Storage, giga.Archive, giga.DataLake, genDoc, start.seed)
	if err != nil {
		return nil, nil, stateSyncStart{}, fmt.Errorf("open Autobahn storage: %w", err)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, storage.Close())
		}
	}()
	validators, err := evmOnlyCommitteeWeights(genDoc)
	if err != nil {
		return nil, nil, stateSyncStart{}, fmt.Errorf("load EVM-only validator set: %w", err)
	}
	firstRoad, err := genesisFirstRoad(genDoc)
	if err != nil {
		return nil, nil, stateSyncStart{}, err
	}
	epochParams, err := genDoc.GetAutobahn().GetEpochParams()
	if err != nil {
		return nil, nil, stateSyncStart{}, fmt.Errorf("epoch parameters: %w", err)
	}
	epochs, err := evmonlyapp.OpenEpochRegistry(storage, atypes.ChainID(evmChainID), firstRoad, validators, epochParams)
	if err != nil {
		return nil, nil, stateSyncStart{}, fmt.Errorf("open epoch registry: %w", err)
	}
	alloc, err := evmOnlyGenesisAlloc(genDoc)
	if err != nil {
		return nil, nil, stateSyncStart{}, err
	}
	customPrecompiles, err := evmOnlyCustomPrecompiles(committee, validators, alloc.Accounts, giga.Execution.UnsafeSkipUpgrades, epochParams)
	if err != nil {
		return nil, nil, stateSyncStart{}, fmt.Errorf("load EVM-only governance and staking: %w", err)
	}
	logger.Info("Autobahn EVM-only execution enabled with disk-backed Giga storage")
	app, err := evmonlyapp.NewEVMOnlyApplication(
		evmChainID,
		storage,
		epochs,
		giga.Execution,
		customPrecompiles,
		alloc,
		utils.Some(conf.RootDir),
	)
	if err != nil {
		return nil, nil, stateSyncStart{}, fmt.Errorf("restore EVM-only application: %w", err)
	}
	if conf.MockApp {
		mockApp := NewMockApp(app)
		mockApp.storage = utils.Some(storage)
		mockApp.epochRegistry = epochs
		return mockApp, storage, start, nil
	}
	return app, storage, start, nil
}

// genesisFirstRoad returns the first road of epoch 0, which is the genesis initial height.
func genesisFirstRoad(genDoc *tmtypes.GenesisDoc) (atypes.RoadHeight, error) {
	first, ok := utils.SafeCast[atypes.RoadHeight](genDoc.InitialHeight)
	if !ok || first < 1 {
		return 0, fmt.Errorf("GenDoc.InitialHeight = %v, want >=1", genDoc.InitialHeight)
	}
	return first, nil
}

// evmGenesisAlloc converts genesis evm_alloc entries to evmonly.GenesisAccount values.
func evmGenesisAlloc(raw map[common.Address]tmtypes.EVMGenesisAccount) map[common.Address]evmonly.GenesisAccount {
	accounts := make(map[common.Address]evmonly.GenesisAccount, len(raw))
	for addr, account := range raw {
		genesis := evmonly.GenesisAccount{Nonce: uint64(account.Nonce), Code: account.Code, Storage: account.Storage}
		if balance, ok := account.Balance.Get(); ok {
			genesis.Balance = new(uint256.Int).Set((*uint256.Int)(&balance))
		}
		accounts[addr] = genesis
	}
	return accounts
}

// evmOnlyGenesisAlloc returns the genesis document's autobahn.evm_alloc at the
// genesis initial height. It fails when none is configured.
func evmOnlyGenesisAlloc(genDoc *tmtypes.GenesisDoc) (evmonlyapp.GenesisAlloc, error) {
	raw := genDoc.GetAutobahn().EVMAlloc
	if len(raw) == 0 {
		return evmonlyapp.GenesisAlloc{}, errors.New("genesis autobahn config sets no evm_alloc")
	}
	return evmonlyapp.GenesisAlloc{InitialHeight: genDoc.InitialHeight, Accounts: evmGenesisAlloc(raw)}, nil
}

func evmOnlyCommitteeWeights(genDoc *tmtypes.GenesisDoc) (abevm.CommitteeWeights, error) {
	validators := genDoc.GetAutobahn().Validators
	if len(validators) == 0 {
		return nil, errors.New("genesis autobahn config sets no validators")
	}
	weights := make(abevm.CommitteeWeights, len(validators))
	for i, validator := range validators {
		if validator.ValidatorKey == (atypes.PublicKey{}) {
			return nil, fmt.Errorf("validators[%d]: validator_key must be set", i)
		}
		if _, duplicate := weights[validator.ValidatorKey]; duplicate {
			return nil, fmt.Errorf("duplicate public key %s", validator.ValidatorKey)
		}
		// BuildDataState assigns unit voting power to every configured Autobahn validator.
		weights[validator.ValidatorKey] = 1
	}
	return weights, nil
}

// evmOnlyCustomPrecompiles returns the gov precompile registry when the
// committee sets evm_governance, skipping upgrade plans at skipUpgradeHeights.
// With evm_staking it also runs staking from that genesis, and gov weighs votes
// by staking's bonded set once staking bonds one. Until then, and without
// evm_staking, each validator's evm_voter votes at that validator's power.
// With evm_distribution as well, it runs distribution from that genesis.
func evmOnlyCustomPrecompiles(fc *config.AutobahnFileConfig, validators abevm.CommitteeWeights, alloc map[common.Address]evmonly.GenesisAccount, skipUpgradeHeights []uint64, epochParams *atypes.EpochParams) (utils.Option[precompiles.Registry], error) {
	governance, ok := fc.EVMGovernance.Get()
	if !ok {
		return utils.None[precompiles.Registry](), nil
	}
	electorate, err := evmOnlyGenesisElectorate(fc, validators)
	if err != nil {
		return utils.None[precompiles.Registry](), err
	}
	params, err := governance.Params.Gov()
	if err != nil {
		return utils.None[precompiles.Registry](), err
	}
	stakingGenesis, err := evmOnlyStakingGenesis(fc, validators, alloc)
	if err != nil {
		return utils.None[precompiles.Registry](), err
	}
	distributionGenesis, err := evmOnlyDistributionGenesis(fc)
	if err != nil {
		return utils.None[precompiles.Registry](), err
	}
	return utils.Some(evmonlyapp.NewGovRegistry(params, governance.StartingProposalID, electorate, evmonlyapp.GovUpgrades{
		Applied:     governance.AppliedUpgrades,
		SkipHeights: skipUpgradeHeights,
	}, stakingGenesis, distributionGenesis, epochParams)), nil
}

// evmOnlyDistributionGenesis returns the distribution genesis evm_distribution
// describes, or None when evm_distribution is absent. It fails when
// evm_staking is absent, or when distribution's Genesis.Validate refuses that
// genesis.
func evmOnlyDistributionGenesis(fc *config.AutobahnFileConfig) (utils.Option[distribution.Genesis], error) {
	distributionConfig, ok := fc.EVMDistribution.Get()
	if !ok {
		return utils.None[distribution.Genesis](), nil
	}
	if !fc.EVMStaking.IsPresent() {
		return utils.None[distribution.Genesis](), errors.New("evm_distribution needs evm_staking")
	}
	genesis := distribution.Genesis{Params: distributionConfig.Params()}
	for i, p := range distributionConfig.TokenReleaseSchedule {
		start, end, err := p.UnixNano()
		if err != nil {
			return utils.None[distribution.Genesis](), fmt.Errorf("token_release_schedule[%d]: %w", i, err)
		}
		genesis.ReleaseSchedule = append(genesis.ReleaseSchedule, distribution.ReleasePeriod{
			StartTime: start,
			EndTime:   end,
			Amount:    (*uint256.Int)(&p.Amount).ToBig(),
		})
	}
	if err := genesis.Validate(); err != nil {
		return utils.None[distribution.Genesis](), err
	}
	return utils.Some(genesis), nil
}

// evmOnlyStakingGenesis returns the staking genesis evm_staking describes, with
// each validator staking its evm_stake under its validator_key, or None when
// evm_staking is absent. It fails when the staked validators do not match the
// genesis committee, when staking's Genesis.Validate refuses that genesis, or
// when evm_alloc does not pay a validator's self-delegation.
func evmOnlyStakingGenesis(fc *config.AutobahnFileConfig, weights abevm.CommitteeWeights, alloc map[common.Address]evmonly.GenesisAccount) (utils.Option[staking.Genesis], error) {
	stakingConfig, ok := fc.EVMStaking.Get()
	if !ok {
		return utils.None[staking.Genesis](), nil
	}
	genesis := staking.Genesis{Params: staking.DefaultParams(), Validators: make([]staking.GenesisValidator, 0, len(fc.Validators))}
	if p, ok := stakingConfig.Params.Get(); ok {
		params, err := p.Staking()
		if err != nil {
			return utils.None[staking.Genesis](), err
		}
		genesis.Params = params
	}
	seen := make(map[atypes.PublicKey]struct{}, len(fc.Validators))
	for _, v := range fc.Validators {
		if _, ok := weights[v.ValidatorKey]; !ok {
			return utils.None[staking.Genesis](), fmt.Errorf("validator %s is not in genesis committee", v.ValidatorKey)
		}
		stake, ok := v.EVMStake.Get()
		if !ok {
			return utils.None[staking.Genesis](), fmt.Errorf("validator %s is missing evm_stake", v.ValidatorKey)
		}
		seen[v.ValidatorKey] = struct{}{}
		genesis.Validators = append(genesis.Validators, staking.GenesisValidator{
			Operator:          stake.Operator,
			ConsensusPubkey:   common.BytesToHash(v.ValidatorKey.Bytes()),
			SelfDelegation:    (*uint256.Int)(&stake.SelfDelegation).ToBig(),
			MinSelfDelegation: (*uint256.Int)(&stake.MinSelfDelegation).ToBig(),
		})
	}
	// Validate also requires every validator to bond at the first block, so the
	// committee staking derives starts as the configured one.
	if err := genesis.Validate(); err != nil {
		return utils.None[staking.Genesis](), err
	}
	for key := range weights {
		if _, ok := seen[key]; !ok {
			return utils.None[staking.Genesis](), fmt.Errorf("genesis validator %s is missing evm_stake", key)
		}
	}
	if err := checkEVMAllocPaysSelfDelegations(alloc, genesis.Validators); err != nil {
		return utils.None[staking.Genesis](), err
	}
	return utils.Some(genesis), nil
}

// checkEVMAllocPaysSelfDelegations requires alloc to give each validator's
// operator at least its self-delegation.
func checkEVMAllocPaysSelfDelegations(alloc map[common.Address]evmonly.GenesisAccount, validators []staking.GenesisValidator) error {
	for _, v := range validators {
		balance := new(big.Int)
		if b := alloc[v.Operator].Balance; b != nil {
			balance = b.ToBig()
		}
		if balance.Cmp(v.SelfDelegation) < 0 {
			return fmt.Errorf("operator %s holds %s wei in evm_alloc, less than its self_delegation %s", v.Operator, balance, v.SelfDelegation)
		}
	}
	return nil
}

func evmOnlyGenesisElectorate(fc *config.AutobahnFileConfig, weights abevm.CommitteeWeights) (gov.GenesisElectorate, error) {
	electorate := make(gov.GenesisElectorate, len(weights))
	seen := make(map[atypes.PublicKey]struct{}, len(weights))
	for i, validator := range fc.Validators {
		voter, ok := validator.EVMVoter.Get()
		if !ok {
			return nil, fmt.Errorf("validator %d is missing evm_voter", i)
		}
		weight, ok := weights[validator.ValidatorKey]
		if !ok {
			return nil, fmt.Errorf("validator %s has no committee weight", validator.ValidatorKey)
		}
		seen[validator.ValidatorKey] = struct{}{}
		electorate[voter] = new(big.Int).SetUint64(weight)
	}
	for key := range weights {
		if _, ok := seen[key]; !ok {
			return nil, fmt.Errorf("genesis validator %s is missing evm_voter", key)
		}
	}
	return electorate, nil
}

// applyExecutionRuntime applies GCPercent when set, and caps the heap at 80% of the container
// memory limit when one is present. Call only for Autobahn/Giga nodes.
func applyExecutionRuntime(cfg gigaconfig.ExecutionConfig) {
	if cfg.GCPercent <= 0 {
		return
	}
	debug.SetGCPercent(cfg.GCPercent)
	limit := containerMemoryLimit() / 10 * 8
	// A limit the operator set through GOMEMLIMIT is only ever lowered, never raised.
	if limit <= 0 || limit >= debug.SetMemoryLimit(-1) {
		logger.Info("raised the Go GC target", "gc_percent", cfg.GCPercent)
		return
	}
	debug.SetMemoryLimit(limit)
	logger.Info("raised the Go GC target", "gc_percent", cfg.GCPercent, "memory_limit", limit)
}
