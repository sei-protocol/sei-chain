package evmonlyapp

import (
	"context"
	"fmt"
	"math/big"

	"github.com/sei-protocol/sei-chain/giga/evmonly"
	chainparams "github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/params"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// evmOnlyGenesisMinFeePerGas is the genesis KeyMinFeePerGas, in wei per gas.
const evmOnlyGenesisMinFeePerGas = 1_000_000_000

// evmOnlyGenesisEVMParams are the base fee params gov's first EndBlock writes: a block using its
// whole gas limit raises the base fee two blocks later by 0.6%, and an empty one lowers it by 0.6%,
// never below 1 gwei. Base fees are set by them while no params are written: on a chain without
// gov, and in gov's first block.
var evmOnlyGenesisEVMParams = chainparams.EVM{
	MaxDynamicBaseFeeUpwardAdjustment:   big.NewInt(6_000_000_000_000_000),
	MaxDynamicBaseFeeDownwardAdjustment: big.NewInt(6_000_000_000_000_000),
	MinFeePerGas:                        new(big.Int).Mul(big.NewInt(evmOnlyGenesisMinFeePerGas), evmonly.BaseFeeAdjustmentOne.ToBig()),
	BaseFeeLag:                          2,
}

// baseFeeRules are the rules that schedule base fees.
type baseFeeRules struct {
	// step moves the base fee from one scheduled block to the next.
	step evmonly.BaseFeeParams
	// lag is how many blocks after a block its gas use sets the base fee of.
	lag int
}

// evmOnlyBaseFeeRules returns the base fee rules of the params state holds, or of
// evmOnlyGenesisEVMParams when it holds none.
func evmOnlyBaseFeeRules(state chainparams.StorageReader) baseFeeRules {
	if !chainparams.HasEVM(state) {
		return baseFeeRulesOf(evmOnlyGenesisEVMParams)
	}
	return baseFeeRulesOf(chainparams.ReadEVM(state))
}

// baseFeeRulesOf returns the base fee rules p sets. A Dec and a base fee adjustment share their
// scale, so the minimum fee per gas in wei is the Dec's whole part.
func baseFeeRulesOf(p chainparams.EVM) baseFeeRules {
	var rules baseFeeRules
	rules.step.MaxIncrease.SetFromBig(p.MaxDynamicBaseFeeUpwardAdjustment)
	rules.step.MaxDecrease.SetFromBig(p.MaxDynamicBaseFeeDownwardAdjustment)
	rules.step.MinBaseFee.SetFromBig(new(big.Int).Quo(p.MinFeePerGas, evmonly.BaseFeeAdjustmentOne.ToBig()))
	rules.lag = int(p.BaseFeeLag)
	return rules
}

// genesisBaseFees returns the base fees of the cursor InitChain writes: the minimum base fee of
// evmOnlyGenesisEVMParams, for the block before the first and each of the lag blocks after it.
func genesisBaseFees() evmOnlyBaseFees {
	rules := baseFeeRulesOf(evmOnlyGenesisEVMParams)
	fees := make(evmOnlyBaseFees, rules.lag+1)
	for i := range fees {
		fees[i] = rules.step.MinBaseFee
	}
	return fees
}

// EvmBaseFeeAt looks up the base fee the block at height runs at, as EvmBaseFeesAt() does.
func (a *evmOnlyApplication) EvmBaseFeeAt(ctx context.Context, height uint64) (abevm.BaseFee, error) {
	fees, err := a.EvmBaseFeesAt(ctx, height, height)
	if err != nil {
		return abevm.BaseFee{}, fmt.Errorf("read the base fee of block %d: %w", height, err)
	}
	return fees[height], nil
}

// EvmBaseFeesAt looks up the base fee each block in [from, to] runs at, in this node's state and then in the archive,
// returning an entry for every height. A block whose own state this node does not hold has the base fee the state of
// the block before it sets.
func (a *evmOnlyApplication) EvmBaseFeesAt(
	ctx context.Context,
	from uint64,
	to uint64,
) (map[uint64]abevm.BaseFee, error) {
	a.settle()
	// The base fee the cursor of the block before height sets for height, when that cursor is held.
	scheduled := utils.None[*big.Int]()
	if from > 0 {
		parent, _, err := a.localCursorAt(from - 1)
		if err != nil {
			return nil, fmt.Errorf("read the base fee block %d sets: %w", from-1, err)
		}
		if cursor, ok := parent.Get(); ok {
			scheduled = utils.Some(cursor.nextBaseFee())
		}
	}
	fees := make(map[uint64]abevm.BaseFee)
	var unheld []uint64
	for height := from; height <= to; height++ {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("read the base fee of block %d: %w", height, err)
		}
		found, status, err := a.localCursorAt(height)
		if err != nil {
			return nil, fmt.Errorf("read the base fee of block %d: %w", height, err)
		}
		fee, isScheduled := scheduled.Get()
		scheduled = utils.None[*big.Int]()
		cursor, ok := found.Get()
		switch {
		case ok:
			fees[height] = abevm.BaseFee{Status: abevm.BlockFound, Fee: cursor.baseFee()}
			scheduled = utils.Some(cursor.nextBaseFee())
		case isScheduled:
			// A base fee once set never changes, so the one the block before set is the one height runs at.
			fees[height] = abevm.BaseFee{Status: abevm.BlockFound, Fee: fee}
		case status == abevm.BlockAboveHead:
			fees[height] = abevm.BaseFee{Status: abevm.BlockAboveHead}
		default:
			fees[height] = abevm.BaseFee{Status: status}
			unheld = append(unheld, height)
		}
		if height == to {
			// Stops before height wraps past the largest block number.
			break
		}
	}
	if len(unheld) == 0 {
		return fees, nil
	}
	archived, err := a.stateReader().ArchivedBaseFees(ctx, unheld[0], unheld[len(unheld)-1])
	if err != nil {
		return nil, fmt.Errorf("read the base fees of blocks %d through %d: %w", from, to, err)
	}
	for _, height := range unheld {
		// An archive that does not store base fees leaves this node's answer standing.
		if fee := archived[height]; fee.Status != abevm.DataTypeNotStored {
			fees[height] = fee
		}
	}
	return fees, nil
}

// localCursorAt returns the cursor of the committed state after the block at height, and whether this node holds that
// state. The cursor is set only when the status is abevm.BlockFound.
func (a *evmOnlyApplication) localCursorAt(height uint64) (utils.Option[evmOnlyCursor], abevm.BlockStatus, error) {
	version, ok := utils.SafeCast[int64](height)
	if !ok {
		return utils.None[evmOnlyCursor](), abevm.BlockAboveHead, nil
	}
	view, status := a.stateReader().LocalViewAt(version)
	if status != abevm.BlockFound {
		return utils.None[evmOnlyCursor](), status, nil
	}
	defer view.Close()
	raw, found := view.Get(evmOnlyCursorModule, []byte(evmOnlyCursorKey))
	if !found {
		// The state InitChain seeds precedes every block, so no block runs at a base fee it holds.
		return utils.None[evmOnlyCursor](), abevm.BlockPruned, nil
	}
	cursor, err := decodeEVMOnlyCursor(raw)
	if err != nil {
		return utils.None[evmOnlyCursor](), abevm.BlockFound, fmt.Errorf("decode the cursor of block %d: %w", height, err)
	}
	return utils.Some(cursor), abevm.BlockFound, nil
}
