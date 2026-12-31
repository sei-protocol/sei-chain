package evmonlyapp

import (
	"fmt"
	"math/big"

	"github.com/holiman/uint256"

	chainparams "github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/params"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/giga/blockinfo"
	gigatypes "github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// evmOnlyCursorModule is the state module of the application's own records outside the EVM: the chain ID and the
// genesis alloc a chain started with.
const evmOnlyCursorModule = "evmonly"

// evmOnlyBaseFees are the base fee a block ran at, then those set for the blocks after it, in
// height order. At least one and at most chainparams.MaxBaseFeeLag follow the first.
type evmOnlyBaseFees []uint256.Int

// evmOnlyCursor identifies a block whose state is committed to storage and
// what the next block executes against.
type evmOnlyCursor struct {
	height   int64
	gasLimit uint64
	baseFees evmOnlyBaseFees
}

// baseFee returns the base fee this block ran at.
func (c evmOnlyCursor) baseFee() *big.Int {
	return c.baseFees[0].ToBig()
}

// nextBaseFee returns the base fee the block after this one runs at.
func (c evmOnlyCursor) nextBaseFee() *big.Int {
	return c.baseFees[1].ToBig()
}

// scheduledBaseFee returns the base fee set for the block at height, or the nearest one set when
// height is outside the blocks this cursor sets one for.
func (c evmOnlyCursor) scheduledBaseFee(height int64) *big.Int {
	i := min(max(height-c.height, 0), int64(len(c.baseFees)-1))
	return c.baseFees[i].ToBig()
}

// highestScheduledBaseFee returns the highest base fee set for the blocks
// after this one.
func (c evmOnlyCursor) highestScheduledBaseFee() *big.Int {
	highest := c.baseFees[1]
	for _, fee := range c.baseFees[2:] {
		if fee.Gt(&highest) {
			highest = fee
		}
	}
	return highest.ToBig()
}

// nextBaseFees returns the base fees of the next block's cursor when the next block used gasUsed
// of its gasLimit. They are the ones this cursor set and, when those set fewer than rules.lag
// blocks after the next one, the last of them held for each block no gas use sets, then the one
// that use sets. A base fee once set never changes, so after the lag falls the cursor sets none
// until the ones already set cover fewer blocks than the lag.
func (c evmOnlyCursor) nextBaseFees(rules baseFeeRules, gasUsed, gasLimit uint64) evmOnlyBaseFees {
	fees := append(evmOnlyBaseFees(nil), c.baseFees[1:]...)
	if len(fees)-1 >= rules.lag {
		return fees
	}
	for len(fees) < rules.lag {
		fees = append(fees, rules.step.Hold(fees[len(fees)-1]))
	}
	return append(fees, rules.step.NextBaseFee(fees[len(fees)-1], gasUsed, gasLimit))
}

// blockInfo returns the block info the cursor's block records in state, for a block that used gasUsed.
func (c evmOnlyCursor) blockInfo(gasUsed uint64) blockinfo.BlockInfo {
	scheduled := make([]*big.Int, len(c.baseFees)-1)
	for i := range scheduled {
		scheduled[i] = c.baseFees[i+1].ToBig()
	}
	return blockinfo.BlockInfo{
		BaseFee:           c.baseFee(),
		GasUsed:           gasUsed,
		GasLimit:          c.gasLimit,
		ScheduledBaseFees: scheduled,
	}
}

// loadEVMOnlyCursor reads the cursor of the store's latest version from the block info its block recorded. It is
// None for an empty store and for one seeded by InitChain with no block committed yet; both are resumed through
// InitChain.
func loadEVMOnlyCursor(store gigatypes.LiveStateStore) (utils.Option[evmOnlyCursor], error) {
	height := store.Version()
	if height == 0 {
		return utils.None[evmOnlyCursor](), nil
	}
	rawBaseFee, found := store.Get(blockinfo.BlockInfoModule, blockinfo.BaseFeeKey)
	if !found {
		return utils.None[evmOnlyCursor](), nil
	}
	baseFee, err := blockinfo.DeserializeBaseFee(rawBaseFee)
	if err != nil {
		return utils.None[evmOnlyCursor](), fmt.Errorf("read the base fee of EVM-only block %d: %w", height,
			err)
	}
	rawGasLimit, found := store.Get(blockinfo.BlockInfoModule, blockinfo.GasLimitKey)
	if !found {
		return utils.None[evmOnlyCursor](), fmt.Errorf("EVM-only block %d recorded no gas limit", height)
	}
	gasLimit, err := blockinfo.DeserializeGas(rawGasLimit)
	if err != nil {
		return utils.None[evmOnlyCursor](), fmt.Errorf("read the gas limit of EVM-only block %d: %w", height,
			err)
	}
	rawScheduled, found := store.Get(blockinfo.BlockInfoModule, blockinfo.ScheduledBaseFeesKey)
	if !found {
		return utils.None[evmOnlyCursor](), fmt.Errorf("EVM-only block %d recorded no scheduled base fees",
			height)
	}
	scheduled, err := blockinfo.DeserializeScheduledBaseFees(rawScheduled)
	if err != nil {
		return utils.None[evmOnlyCursor](), fmt.Errorf("read the scheduled base fees of EVM-only block %d: %w",
			height, err)
	}
	if len(scheduled) < 1 || len(scheduled) > int(chainparams.MaxBaseFeeLag) {
		return utils.None[evmOnlyCursor](), fmt.Errorf("EVM-only block %d scheduled %d base fees, want 1 to %d",
			height, len(scheduled), chainparams.MaxBaseFeeLag)
	}
	baseFees := make(evmOnlyBaseFees, 1+len(scheduled))
	for i, fee := range append([]*big.Int{baseFee}, scheduled...) {
		if baseFees[i].SetFromBig(fee) {
			return utils.None[evmOnlyCursor](), fmt.Errorf("EVM-only block %d base fee %s overflows",
				height, fee)
		}
	}
	return utils.Some(evmOnlyCursor{height: height, gasLimit: gasLimit, baseFees: baseFees}), nil
}
