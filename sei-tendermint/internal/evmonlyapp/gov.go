package evmonlyapp

import (
	"errors"
	"slices"

	"github.com/ethereum/go-ethereum/common"

	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/distribution"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/gov"
	chainparams "github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/params"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/staking"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/upgrade"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

var (
	errGovNotStarted    = errors.New("gov starts after the first block")
	errParamsNotStarted = errors.New("params start after the first block")
)

// GovUpgrades configures the upgrade precompile a gov registry runs.
type GovUpgrades struct {
	// Applied are the upgrade names the chain starts past, in order, recorded
	// as applied at the height of the chain's first block.
	Applied []string
	// SkipHeights are the blocks at which this node clears a due plan instead
	// of applying it or halting.
	SkipHeights []uint64
}

// NewGovRegistry returns a registry running gov; the params precompile; the
// upgrade precompile, with a handler for every upgrade name this build ships;
// staking, when stakingGenesis is set; and distribution, when stakingGenesis
// and distributionGenesis are both set. Gov weighs votes by electorate, or,
// with staking, by staking's bonded set once staking has bonded one. The
// chain's first block writes params, startingProposalID,
// evmOnlyGenesisEVMParams, autobahnGenesis when set, upgrades.Applied,
// distributionGenesis and stakingGenesis, and gov and params refuse calls
// until it does. On a chain that began without staking, the block that applies
// stakingStartUpgrade writes stakingGenesis. Staking refuses to stage
// operations until stakingGenesis is written, and distribution does nothing
// until distributionGenesis is, so on a chain past its first block without it,
// distribution never starts.
func NewGovRegistry(params gov.Params, startingProposalID uint64, electorate gov.GenesisElectorate, upgrades GovUpgrades, stakingGenesis utils.Option[staking.Genesis], distributionGenesis utils.Option[distribution.Genesis], autobahnGenesis *atypes.EpochParams) precompiles.Registry {
	return newGovRegistry(params, startingProposalID, electorate, upgrades, stakingGenesis, distributionGenesis, autobahnGenesis, upgradeHandlers())
}

func newGovRegistry(params gov.Params, startingProposalID uint64, electorate gov.GenesisElectorate, upgrades GovUpgrades, stakingGenesis utils.Option[staking.Genesis], distributionGenesis utils.Option[distribution.Genesis], autobahnGenesis *atypes.EpochParams, handlers map[string]upgrade.Handler) precompiles.Registry {
	stakingGenesisState, staked := stakingGenesis.Get()
	govContract := gov.Precompile{Electorate: electorate}
	if staked {
		govContract.Electorate = stakingElectorate{genesis: electorate}
	}
	contracts := map[common.Address]precompiles.Contract{
		gov.Address: govPrecompile{
			Precompile:         govContract,
			params:             params,
			startingProposalID: startingProposalID,
			appliedUpgrades:    slices.Clone(upgrades.Applied),
			autobahnGenesis:    autobahnGenesis,
		},
		chainparams.Address: paramsPrecompile{},
	}
	if staked {
		var hooks staking.Hooks = govStakingHooks{gov: govContract}
		if genesis, ok := distributionGenesis.Get(); ok {
			contracts[distribution.Address] = distributionPrecompile{genesis: genesis}
			// x/staking's order: distribution's hooks, then the rest.
			hooks = staking.MultiHooks{distribution.Hooks{}, hooks}
		}
		stakingContract := stakingPrecompile{
			Precompile: staking.Precompile{Hooks: hooks},
			genesis:    stakingGenesisState,
		}
		contracts[staking.Address] = stakingContract
		handlers = withStakingStart(handlers, stakingContract)
	}
	contracts[upgrade.Address] = upgrade.Precompile{Handlers: handlers, SkipHeights: slices.Clone(upgrades.SkipHeights)}
	return precompiles.NewStaticRegistry(contracts, registered(contracts, endBlockOrder)...).
		WithBeginBlockers(registered(contracts, beginBlockOrder)...)
}

// registered returns the addresses of order that contracts holds, in order.
func registered(contracts map[common.Address]precompiles.Contract, order []common.Address) []common.Address {
	return slices.DeleteFunc(slices.Clone(order), func(addr common.Address) bool {
		_, ok := contracts[addr]
		return !ok
	})
}

// beginBlockOrder and endBlockOrder are the order each block runs the custom
// precompiles' BeginBlock and EndBlock.
//
// Both follow V2's order, so a precompile ported from a V2 module goes where
// that module runs, whichever change lands first; keep every entry already
// here in place when merging.
var (
	// V2's BeginBlock (app/legacyabci/begin_block.go): upgrade, distribution,
	// slashing, evidence, staking. Upgrade stays first, so a halt or an
	// upgrade's handler comes before any other precompile's begin block.
	// Distribution writes its genesis before staking writes its own, so the
	// hooks keep records of the genesis validators.
	beginBlockOrder = []common.Address{upgrade.Address, distribution.Address, staking.Address}
	// V2's EndBlock (app/legacyabci/end_block.go): gov, distribution, staking.
	// Gov tallies against the bonded set the block began with, distribution
	// settles an epoch against it, and staking then applies the block's
	// changes to that set.
	endBlockOrder = []common.Address{gov.Address, distribution.Address, staking.Address}
)

// govPrecompile is gov with the genesis state it writes at its first EndBlock.
type govPrecompile struct {
	gov.Precompile
	params             gov.Params
	startingProposalID uint64
	appliedUpgrades    []string
	autobahnGenesis    *atypes.EpochParams
}

func (g govPrecompile) Run(ctx *precompiles.Context, input []byte) ([]byte, error) {
	if !gov.HasParams(ctx.State) {
		return nil, errGovNotStarted
	}
	return g.Precompile.Run(ctx, input)
}

func (g govPrecompile) EndBlock(block precompiles.BlockContext, state precompiles.State) ([]error, error) {
	if !gov.HasParams(state) {
		for _, write := range g.genesisWriters() {
			if err := write(state, block.Number); err != nil {
				return nil, err
			}
		}
	}
	if !chainparams.HasAutobahn(state) {
		if err := g.writeAutobahnGenesis(state, block.Number); err != nil {
			return nil, err
		}
	}
	return g.Precompile.EndBlock(block, state)
}

// genesisWriter writes one precompile's genesis state, recorded at height.
type genesisWriter func(state precompiles.State, height uint64) error

// genesisWriters returns the genesis writers gov's first EndBlock runs, in
// order.
//
// TODO(evmonly-initchain-genesis): run these from InitChain, at the chain's
// initial height, instead of gov's first EndBlock.
func (g govPrecompile) genesisWriters() []genesisWriter {
	return []genesisWriter{g.writeGovGenesis, writeEVMGenesis, g.writeUpgradeGenesis}
}

// writeGovGenesis writes gov's params and, when set, its starting proposal ID.
func (g govPrecompile) writeGovGenesis(state precompiles.State, _ uint64) error {
	if err := gov.SetParams(state, g.params); err != nil {
		return err
	}
	if g.startingProposalID == 0 {
		return nil
	}
	return gov.SetStartingProposalID(state, g.startingProposalID)
}

// writeEVMGenesis writes evmOnlyGenesisEVMParams as the evm params.
func writeEVMGenesis(state precompiles.State, _ uint64) error {
	return chainparams.WriteEVM(state, evmOnlyGenesisEVMParams)
}

// writeAutobahnGenesis writes g.autobahnGenesis as the autobahn params, when set.
func (g govPrecompile) writeAutobahnGenesis(state precompiles.State, _ uint64) error {
	if g.autobahnGenesis == nil {
		return nil
	}
	return chainparams.WriteAutobahn(state, chainparams.AutobahnFromEpochParams(g.autobahnGenesis))
}

// writeUpgradeGenesis records the upgrades the chain starts past as applied
// at height.
func (g govPrecompile) writeUpgradeGenesis(state precompiles.State, height uint64) error {
	return upgrade.WriteGenesis(state, g.appliedUpgrades, height)
}

// stakingPrecompile is staking with the genesis it writes at the chain's first
// BeginBlock, or in the block that applies stakingStartUpgrade.
type stakingPrecompile struct {
	staking.Precompile
	genesis staking.Genesis
}

var _ precompiles.BeginBlocker = stakingPrecompile{}

// BeginBlock writes genesis at the start of the chain's first block, before
// that block's transactions can spend an operator's self-delegation.
//
// TODO(evmonly-initchain-genesis): write genesis from InitChain instead.
func (p stakingPrecompile) BeginBlock(block precompiles.BlockContext, state precompiles.State) ([]error, error) {
	// Gov writes its genesis at the end of the chain's first block, so a block
	// that begins before gov has params is the first.
	if gov.HasParams(state) || staking.HasParams(state) {
		return nil, nil
	}
	return nil, p.WriteGenesis(block, state, p.genesis)
}

// startAtUpgrade writes genesis at the start of block, which applies
// stakingStartUpgrade, unless staking already has params.
func (p stakingPrecompile) startAtUpgrade(block precompiles.BlockContext, state precompiles.State) error {
	// A chain that began with staking wrote its genesis at its first block, and
	// writing it again would fail the block.
	if staking.HasParams(state) {
		return nil
	}
	genesis, skipped := fundedGenesis(state, p.genesis)
	// Staking with no validator could never start, so writing the configured
	// validators fails the block instead.
	if len(genesis.Validators) == 0 {
		return p.WriteGenesis(block, state, p.genesis)
	}
	if err := p.WriteGenesis(block, state, genesis); err != nil {
		return err
	}
	for _, v := range skipped {
		logger.Warn("skipping staking genesis validator; operator cannot pay self-delegation",
			"height", block.Number,
			"operator", v.Operator,
			"balance", state.GetBalance(v.Operator),
			"self_delegation", v.SelfDelegation,
		)
	}
	return nil
}

// fundedGenesis returns g with only the validators whose operator holds at
// least its self-delegation in state, and the validators it left out.
func fundedGenesis(state precompiles.State, g staking.Genesis) (staking.Genesis, []staking.GenesisValidator) {
	// Operators' balances move between configuration and the upgrade.
	funded := make([]staking.GenesisValidator, 0, len(g.Validators))
	var skipped []staking.GenesisValidator
	for _, v := range g.Validators {
		if state.GetBalance(v.Operator).Cmp(v.SelfDelegation) < 0 {
			skipped = append(skipped, v)
			continue
		}
		funded = append(funded, v)
	}
	g.Validators = funded
	return g, skipped
}

// distributionPrecompile is distribution with the genesis it writes at the
// chain's first BeginBlock.
type distributionPrecompile struct {
	distribution.Precompile
	genesis distribution.Genesis
}

var _ precompiles.BeginBlocker = distributionPrecompile{}

// BeginBlock writes genesis at the start of the chain's first block, with
// minting starting at the block's time.
//
// TODO(evmonly-initchain-genesis): write genesis from InitChain instead.
func (p distributionPrecompile) BeginBlock(block precompiles.BlockContext, state precompiles.State) ([]error, error) {
	// Gov writes its genesis at the end of the chain's first block, so a block
	// that begins before gov has params is the first.
	if gov.HasParams(state) || chainparams.HasDistribution(state) {
		return nil, nil
	}
	return nil, distribution.WriteGenesis(state, p.genesis, block.UnixNano)
}

// paramsPrecompile is the params precompile, refusing calls until the first
// block writes gov's params.
type paramsPrecompile struct {
	chainparams.Precompile
}

func (p paramsPrecompile) Run(ctx *precompiles.Context, input []byte) ([]byte, error) {
	if !gov.HasParams(ctx.State) {
		return nil, errParamsNotStarted
	}
	return p.Precompile.Run(ctx, input)
}
