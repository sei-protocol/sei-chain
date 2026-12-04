package app

import (
	gigaevmtypes "github.com/sei-protocol/sei-chain/giga/deps/xevm/types"
	servertypes "github.com/sei-protocol/sei-chain/sei-cosmos/server/types"
	evmtypes "github.com/sei-protocol/sei-chain/x/evm/types"
)

// applyEVMForkTimes sets the EVM fork activation times app.toml configures in
// both the V2 and giga EVM chain configs.
func applyEVMForkTimes(appOpts servertypes.AppOptions) error {
	forkTimes, err := evmtypes.ReadForkTimes(appOpts)
	if err != nil {
		return err
	}
	// Unchanged times are left unwritten so apps built concurrently in one
	// process, as tests do, do not race on these package values.
	if forkTimes.OsakaTime != evmtypes.OsakaTime || forkTimes.SeiAmsterdamTime != evmtypes.SeiAmsterdamTime {
		forkTimes.Apply()
	}
	if forkTimes.OsakaTime != gigaevmtypes.OsakaTime || forkTimes.SeiAmsterdamTime != gigaevmtypes.SeiAmsterdamTime {
		gigaevmtypes.OsakaTime = forkTimes.OsakaTime
		gigaevmtypes.SeiAmsterdamTime = forkTimes.SeiAmsterdamTime
	}
	return nil
}
