package evm

import (
	"fmt"
	"math"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/export"

	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// CallOverrides are the account and block fields a read-only execution replaces before it runs, as
// eth_call's state and block override arguments name them. The zero value replaces nothing.
type CallOverrides struct {
	State export.StateOverride
	Block utils.Option[export.BlockOverrides]
}

// BlockContext returns the block context with the block overrides applied. An overridden time sets
// the nanosecond block time to that whole second.
func (o CallOverrides) BlockContext(evmCtx vm.BlockContext) (vm.BlockContext, error) {
	if block, ok := o.Block.Get(); ok {
		if err := block.Apply(&evmCtx); err != nil {
			return vm.BlockContext{}, err
		}
		if block.Time != nil {
			seconds := uint64(*block.Time)
			if seconds > math.MaxUint64/uint64(time.Second) {
				return vm.BlockContext{}, fmt.Errorf("block time override %d is past the latest representable block time", seconds)
			}
			evmCtx.SeiTimeNano = seconds * uint64(time.Second)
		}
	}
	return evmCtx, nil
}

// BaseFee returns the base fee the block overrides set, or base when they set none.
func (o CallOverrides) BaseFee(base *big.Int) *big.Int {
	if block, ok := o.Block.Get(); ok && block.BaseFeePerGas != nil {
		return block.BaseFeePerGas.ToInt()
	}
	return base
}

// ApplyState applies the state overrides to stateDB, and has evm run a precompile an override moves
// at its new address. As in go-ethereum, only go-ethereum's own precompiles can be moved.
func (o CallOverrides) ApplyState(evm *vm.EVM, stateDB vm.SeiStateDB) error {
	if len(o.State) == 0 {
		return nil
	}
	rules := evm.ChainConfig().Rules(evm.Context.BlockNumber, evm.Context.Random != nil, evm.Context.Time)
	precompiles := vm.ActivePrecompiledContracts(rules)
	if err := o.State.Apply(stateDB, precompiles); err != nil {
		return err
	}
	evm.SetPrecompiles(precompiles)
	return nil
}
