package keeper_test

import (
	"testing"
	"time"

	testkeeper "github.com/sei-protocol/sei-chain/testutil/keeper"
	"github.com/sei-protocol/sei-chain/x/evm/types"
	"github.com/stretchr/testify/require"
)

func TestGenesisActivatesEVMForks(t *testing.T) {
	k, ctx := testkeeper.MockEVMKeeper(t)
	for _, evmFork := range types.RecordedEVMForks {
		require.Zero(t, k.GetEVMForkActivationTime(ctx, evmFork), evmFork)
	}
	rules := k.EthereumRules(ctx)
	require.True(t, rules.IsOsaka)
	require.True(t, rules.IsSeiAmsterdam)
}

func TestUnrecordedEVMForksAreInactive(t *testing.T) {
	k, ctx := testkeeper.MockEVMKeeper(t)
	for _, evmFork := range types.RecordedEVMForks {
		k.PrefixStore(ctx, types.EVMForkActivationTimePrefix).Delete([]byte(evmFork))
		require.Equal(t, int64(-1), k.GetEVMForkActivationTime(ctx, evmFork), evmFork)
	}
	cfg := k.EthereumConfig(ctx)
	require.Nil(t, cfg.OsakaTime)
	require.Nil(t, cfg.SeiAmsterdamTime)
	rules := k.EthereumRules(ctx)
	require.True(t, rules.IsPrague)
	require.False(t, rules.IsOsaka)
	require.False(t, rules.IsSeiAmsterdam)
}

func TestActivateEVMForksRecordsTheBlockTime(t *testing.T) {
	k, ctx := testkeeper.MockEVMKeeper(t)
	for _, evmFork := range types.RecordedEVMForks {
		k.PrefixStore(ctx, types.EVMForkActivationTimePrefix).Delete([]byte(evmFork))
	}
	upgradeTime := time.Unix(1_700_000_000, 0)
	k.ActivateEVMForks(ctx.WithBlockTime(upgradeTime))
	for _, evmFork := range types.RecordedEVMForks {
		require.Equal(t, upgradeTime.Unix(), k.GetEVMForkActivationTime(ctx, evmFork), evmFork)
	}

	require.False(t, k.EthereumRules(ctx.WithBlockTime(upgradeTime.Add(-time.Second))).IsOsaka)
	require.True(t, k.EthereumRules(ctx.WithBlockTime(upgradeTime)).IsOsaka)
	require.True(t, k.EthereumRules(ctx.WithBlockTime(upgradeTime)).IsSeiAmsterdam)
}

func TestActivateEVMForksKeepsAnEarlierActivation(t *testing.T) {
	k, ctx := testkeeper.MockEVMKeeper(t)
	k.ActivateEVMForks(ctx.WithBlockTime(time.Unix(1_700_000_000, 0)))
	for _, evmFork := range types.RecordedEVMForks {
		require.Zero(t, k.GetEVMForkActivationTime(ctx, evmFork), evmFork)
	}
}
