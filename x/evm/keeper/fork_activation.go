package keeper

import (
	"encoding/binary"

	"github.com/ethereum/go-ethereum/params"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/x/evm/types"
)

// SetEVMForkActivationTime records the block time, in Unix seconds, at which evmFork activates.
func (k *Keeper) SetEVMForkActivationTime(ctx sdk.Context, evmFork string, blockTime int64) {
	bz := make([]byte, 8)
	binary.BigEndian.PutUint64(bz, uint64(blockTime)) //nolint:gosec
	ctx.KVStore(k.storeKey).Set(types.EVMForkActivationTimeKey(evmFork), bz)
}

// GetEVMForkActivationTime returns the recorded activation time of evmFork, or -1
// when the chain has not activated it.
func (k *Keeper) GetEVMForkActivationTime(ctx sdk.Context, evmFork string) int64 {
	// Reading the fork rules is not charged to the caller.
	bz := ctx.WithGasMeter(sdk.NewInfiniteGasMeter(1, 1)).KVStore(k.storeKey).Get(types.EVMForkActivationTimeKey(evmFork))
	if bz == nil {
		return -1
	}
	return int64(binary.BigEndian.Uint64(bz)) //nolint:gosec
}

// ActivateEVMForks records ctx's block time as the activation time of every
// recorded EVM fork the chain has not activated yet.
func (k *Keeper) ActivateEVMForks(ctx sdk.Context) {
	for _, evmFork := range types.RecordedEVMForks {
		if k.GetEVMForkActivationTime(ctx, evmFork) < 0 {
			k.SetEVMForkActivationTime(ctx, evmFork, ctx.BlockTime().Unix())
		}
	}
}

// ChainConfig returns the chain config with the EVM fork activation times the
// chain recorded. Osaka activates with SeiAmsterdam.
func (k *Keeper) ChainConfig(ctx sdk.Context) types.ChainConfig {
	cfg := types.DefaultChainConfig()
	cfg.SeiAmsterdamTime = k.GetEVMForkActivationTime(ctx, types.EVMForkSeiAmsterdam)
	cfg.OsakaTime = cfg.SeiAmsterdamTime
	return cfg
}

// EthereumConfig returns ChainConfig as a go-ethereum chain config for this chain.
func (k *Keeper) EthereumConfig(ctx sdk.Context) *params.ChainConfig {
	return k.ChainConfig(ctx).EthereumConfig(k.ChainID(ctx))
}

// EthereumRules returns the go-ethereum fork rules active at ctx's block time.
func (k *Keeper) EthereumRules(ctx sdk.Context) params.Rules {
	return k.ChainConfig(ctx).EthereumRules(ctx.BlockTime().Unix())
}
