package keeper

import (
	"encoding/binary"

	"github.com/ethereum/go-ethereum/params"
	"github.com/sei-protocol/sei-chain/giga/deps/xevm/types"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
)

// GetEVMForkActivationTime returns the recorded activation time of evmFork, or -1
// when the chain has not activated it.
func (k *Keeper) GetEVMForkActivationTime(ctx sdk.Context, evmFork string) int64 {
	// Reading the fork rules is not charged to the caller.
	bz := k.GetKVStore(ctx.WithGasMeter(sdk.NewInfiniteGasMeter(1, 1))).Get(types.EVMForkActivationTimeKey(evmFork))
	if bz == nil {
		return -1
	}
	return int64(binary.BigEndian.Uint64(bz)) //nolint:gosec
}

// ChainConfig returns the chain config with the EVM fork activation times the
// chain recorded. Osaka activates with SeiAmsterdam.
func (k *Keeper) ChainConfig(ctx sdk.Context) types.ChainConfig {
	cfg := types.DefaultChainConfig()
	cfg.SeiAmsterdamTime = k.GetEVMForkActivationTime(ctx, types.EVMForkSeiAmsterdam)
	cfg.OsakaTime = cfg.SeiAmsterdamTime
	return cfg
}

// EthereumRules returns the go-ethereum fork rules active at ctx's block time.
func (k *Keeper) EthereumRules(ctx sdk.Context) params.Rules {
	return k.ChainConfig(ctx).EthereumRules(ctx.BlockTime().Unix())
}
