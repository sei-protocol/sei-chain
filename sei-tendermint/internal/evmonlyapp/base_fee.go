package evmonlyapp

import (
	"context"
	"errors"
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

// EvmBaseFeeAt returns the base fee the block at height runs at, as EvmBaseFeesAt() does, or None when neither this
// node nor the archive holds it.
func (a *evmOnlyApplication) EvmBaseFeeAt(ctx context.Context, height uint64) (utils.Option[*big.Int], error) {
	fees, err := a.EvmBaseFeesAt(ctx, height, height)
	if err != nil {
		return utils.None[*big.Int](), fmt.Errorf("read the base fee of block %d: %w", height, err)
	}
	fee, ok := fees[height]
	if !ok {
		return utils.None[*big.Int](), nil
	}
	return utils.Some(fee), nil
}

// EvmBaseFeesAt returns the base fee each block in [from, to] runs at, leaving out the blocks whose base fee neither
// this node nor the archive holds. A block not yet committed is included when the committed block before it, which
// sets its base fee, is held.
func (a *evmOnlyApplication) EvmBaseFeesAt(ctx context.Context, from uint64, to uint64) (map[uint64]*big.Int, error) {
	a.settle()
	fees := make(map[uint64]*big.Int)
	var missing []uint64
	// The base fee the cursor of the block before height sets for height, when that cursor is held.
	scheduled := utils.None[*big.Int]()
	for height := from; height <= to; height++ {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("read the base fee of block %d: %w", height, err)
		}
		found, err := a.localCursorAt(height)
		if err != nil {
			return nil, fmt.Errorf("read the base fee of block %d: %w", height, err)
		}
		if cursor, ok := found.Get(); ok {
			fees[height] = cursor.baseFee()
			scheduled = utils.Some(cursor.nextBaseFee())
		} else if fee, ok := scheduled.Get(); ok {
			// A base fee once set never changes, so the one the block before set is the one height runs at.
			fees[height] = fee
			scheduled = utils.None[*big.Int]()
		} else {
			missing = append(missing, height)
		}
		if height == to {
			// Stops before height wraps past the largest block number.
			break
		}
	}
	if len(missing) == 0 {
		return fees, nil
	}
	archived, err := a.storage.ChainReader().ArchivedBaseFees(ctx, missing[0], missing[len(missing)-1])
	if err != nil {
		return nil, fmt.Errorf("read the base fees of blocks %d through %d: %w", from, to, err)
	}
	for _, height := range missing {
		if fee, ok := archived[height]; ok {
			fees[height] = fee
		}
	}
	return fees, nil
}

// localCursorAt returns the cursor of the committed state after the block at height, or None when this node does not
// hold that state.
func (a *evmOnlyApplication) localCursorAt(height uint64) (utils.Option[evmOnlyCursor], error) {
	version, ok := utils.SafeCast[int64](height)
	if !ok {
		return utils.None[evmOnlyCursor](), nil
	}
	view, err := a.stateReader().LocalViewAt(version)
	if errors.Is(err, abevm.ErrPruned) {
		return utils.None[evmOnlyCursor](), nil
	}
	if err != nil {
		return utils.None[evmOnlyCursor](), fmt.Errorf("open the state after block %d: %w", height, err)
	}
	defer view.Close()
	raw, found := view.Get(evmOnlyCursorModule, []byte(evmOnlyCursorKey))
	if !found {
		// The state InitChain seeds precedes every block and holds no cursor.
		return utils.None[evmOnlyCursor](), nil
	}
	cursor, err := decodeEVMOnlyCursor(raw)
	if err != nil {
		return utils.None[evmOnlyCursor](), fmt.Errorf("decode the cursor of block %d: %w", height, err)
	}
	return utils.Some(cursor), nil
}
