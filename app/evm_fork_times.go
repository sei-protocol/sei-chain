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
	forkTimes.Apply()
	gigaevmtypes.OsakaTime = forkTimes.OsakaTime
	gigaevmtypes.SeiAmsterdamTime = forkTimes.SeiAmsterdamTime
	return nil
}
