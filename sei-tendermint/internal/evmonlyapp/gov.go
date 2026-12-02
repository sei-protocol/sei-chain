package evmonlyapp

import (
	"errors"
	"slices"

	"github.com/ethereum/go-ethereum/common"

	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/gov"
	chainparams "github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/params"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/staking"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/upgrade"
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

// NewGovRegistry returns a registry running gov, weighing votes by electorate;
// the params precompile; the upgrade precompile, with a handler for every
// upgrade name this build ships; and staking, when stakingGenesis is set. The
// first block writes params, startingProposalID, evmOnlyGenesisEVMParams,
// upgrades.Applied and stakingGenesis. Until then gov and params refuse calls,
// and staking refuses to stage operations.
func NewGovRegistry(params gov.Params, startingProposalID uint64, electorate gov.GenesisElectorate, upgrades GovUpgrades, stakingGenesis utils.Option[staking.Genesis]) precompiles.Registry {
	return newGovRegistry(params, startingProposalID, electorate, upgrades, stakingGenesis, upgradeHandlers())
}

func newGovRegistry(params gov.Params, startingProposalID uint64, electorate gov.GenesisElectorate, upgrades GovUpgrades, stakingGenesis utils.Option[staking.Genesis], handlers map[string]upgrade.Handler) precompiles.Registry {
	stakingContract := staking.Precompile{}
	contracts := map[common.Address]precompiles.Contract{
		gov.Address: govPrecompile{
			Precompile:         gov.Precompile{Electorate: electorate},
			params:             params,
			startingProposalID: startingProposalID,
			appliedUpgrades:    slices.Clone(upgrades.Applied),
			staking:            stakingContract,
			stakingGenesis:     stakingGenesis,
		},
		chainparams.Address: paramsPrecompile{},
		upgrade.Address:     upgrade.Precompile{Handlers: handlers, SkipHeights: slices.Clone(upgrades.SkipHeights)},
	}
	if stakingGenesis.IsPresent() {
		contracts[staking.Address] = stakingContract
	}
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
	beginBlockOrder = []common.Address{upgrade.Address}
	// V2's EndBlock (app/legacyabci/end_block.go): gov, then staking. Gov
	// tallies against the bonded set the block began with, and staking then
	// applies the block's changes to that set.
	endBlockOrder = []common.Address{gov.Address, staking.Address}
)

// govPrecompile is gov with the genesis state it writes at its first EndBlock.
type govPrecompile struct {
	gov.Precompile
	params             gov.Params
	startingProposalID uint64
	appliedUpgrades    []string
	// staking is the contract the registry runs at staking.Address, and
	// stakingGenesis is the state the first block writes for it when it runs.
	staking        staking.Precompile
	stakingGenesis utils.Option[staking.Genesis]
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
			if err := write(block, state); err != nil {
				return nil, err
			}
		}
	}
	return g.Precompile.EndBlock(block, state)
}

// genesisWriter writes one precompile's genesis state at block.
type genesisWriter func(block precompiles.BlockContext, state precompiles.State) error

// genesisWriters returns the genesis writers gov's first EndBlock runs, in
// order.
//
// TODO(evmonly-initchain-genesis): run these from InitChain, at the chain's
// initial height, instead of gov's first EndBlock.
func (g govPrecompile) genesisWriters() []genesisWriter {
	return []genesisWriter{g.writeGovGenesis, writeEVMGenesis, g.writeUpgradeGenesis, g.writeStakingGenesis}
}

// writeGovGenesis writes gov's params and, when set, its starting proposal ID.
func (g govPrecompile) writeGovGenesis(_ precompiles.BlockContext, state precompiles.State) error {
	if err := gov.SetParams(state, g.params); err != nil {
		return err
	}
	if g.startingProposalID == 0 {
		return nil
	}
	return gov.SetStartingProposalID(state, g.startingProposalID)
}

// writeEVMGenesis writes evmOnlyGenesisEVMParams as the evm params.
func writeEVMGenesis(_ precompiles.BlockContext, state precompiles.State) error {
	return chainparams.WriteEVM(state, evmOnlyGenesisEVMParams)
}

// writeUpgradeGenesis records the upgrades the chain starts past as applied
// at block's height.
func (g govPrecompile) writeUpgradeGenesis(block precompiles.BlockContext, state precompiles.State) error {
	return upgrade.WriteGenesis(state, g.appliedUpgrades, block.Number)
}

// writeStakingGenesis writes staking's params and genesis validators, when the
// registry runs staking.
func (g govPrecompile) writeStakingGenesis(block precompiles.BlockContext, state precompiles.State) error {
	genesis, ok := g.stakingGenesis.Get()
	if !ok {
		return nil
	}
	return g.staking.WriteGenesis(block, state, genesis)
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
