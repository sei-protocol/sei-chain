package keeper_test

import (
	"testing"
	"time"

	seiapp "github.com/sei-protocol/sei-chain/app"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	slashingtypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/slashing/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/teststaking"
	tmproto "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAfterValidatorBonded(t *testing.T) {
	app := seiapp.Setup(t, false, false, false)
	ctx := app.BaseApp.NewContext(false, tmproto.Header{})
	addrDels := seiapp.AddTestAddrsIncremental(app, ctx, 6, app.StakingKeeper.TokensFromConsensusPower(ctx, 200))
	valAddrs := seiapp.ConvertAddrsToValAddrs(addrDels)
	keeper := app.SlashingKeeper
	consAddr := sdk.ConsAddress(addrDels[0])

	keeper.AfterValidatorBonded(ctx, consAddr, valAddrs[0])

	// Verify the updated signing info
	signingInfo, found := keeper.GetValidatorSigningInfo(ctx, consAddr)
	assert.True(t, found)
	assert.Equal(t, ctx.BlockHeight(), signingInfo.StartHeight)
	assert.Equal(t, int64(0), signingInfo.MissedBlocksCounter)
	assert.False(t, signingInfo.Tombstoned)
	assert.Equal(t, false, signingInfo.Tombstoned)
}

func TestAfterValidatorConsKeyUpdatedMovesSlashingState(t *testing.T) {
	app := seiapp.Setup(t, false, false, false)
	ctx := app.BaseApp.NewContext(false, tmproto.Header{})
	keeper := app.SlashingKeeper
	addrDels := seiapp.AddTestAddrsIncremental(app, ctx, 1, app.StakingKeeper.TokensFromConsensusPower(ctx, 200))
	valAddr := seiapp.ConvertAddrsToValAddrs(addrDels)[0]
	pks := seiapp.CreateTestPubKeys(2)
	oldPk, newPk := pks[0], pks[1]
	oldAddr, newAddr := sdk.ConsAddress(oldPk.Address()), sdk.ConsAddress(newPk.Address())

	teststaking.NewHelper(t, ctx, app.StakingKeeper).CreateValidatorWithValPower(valAddr, newPk, 100, true)
	require.NoError(t, keeper.AddPubkey(ctx, oldPk))
	info := slashingtypes.NewValidatorSigningInfo(oldAddr, 7, 0, time.Unix(0, 0), false, 3)
	keeper.SetValidatorSigningInfo(ctx, oldAddr, info)
	keeper.SetValidatorMissedBlocks(ctx, oldAddr, slashingtypes.ValidatorMissedBlockArray{
		Address: oldAddr.String(), WindowSize: 100, MissedBlocks: []uint64{5},
	})

	keeper.Hooks().AfterValidatorConsKeyUpdated(ctx, oldAddr, newAddr, valAddr)

	_, err := keeper.GetPubkey(ctx, oldPk.Address())
	require.Error(t, err)
	got, err := keeper.GetPubkey(ctx, newPk.Address())
	require.NoError(t, err)
	require.True(t, newPk.Equals(got))

	_, found := keeper.GetValidatorSigningInfo(ctx, oldAddr)
	require.False(t, found)
	moved, found := keeper.GetValidatorSigningInfo(ctx, newAddr)
	require.True(t, found)
	require.Equal(t, newAddr.String(), moved.Address)
	require.Equal(t, int64(7), moved.StartHeight)
	require.Equal(t, int64(3), moved.MissedBlocksCounter)

	_, found = keeper.GetValidatorMissedBlocks(ctx, oldAddr)
	require.False(t, found)
	missed, found := keeper.GetValidatorMissedBlocks(ctx, newAddr)
	require.True(t, found)
	require.Equal(t, newAddr.String(), missed.Address)
	require.Equal(t, []uint64{5}, missed.MissedBlocks)
}

func TestAfterValidatorConsKeyUpdatedWithoutSlashingState(t *testing.T) {
	app := seiapp.Setup(t, false, false, false)
	ctx := app.BaseApp.NewContext(false, tmproto.Header{})
	keeper := app.SlashingKeeper
	addrDels := seiapp.AddTestAddrsIncremental(app, ctx, 1, app.StakingKeeper.TokensFromConsensusPower(ctx, 200))
	valAddr := seiapp.ConvertAddrsToValAddrs(addrDels)[0]
	pks := seiapp.CreateTestPubKeys(2)
	oldAddr, newAddr := sdk.ConsAddress(pks[0].Address()), sdk.ConsAddress(pks[1].Address())

	teststaking.NewHelper(t, ctx, app.StakingKeeper).CreateValidatorWithValPower(valAddr, pks[1], 100, true)

	require.NoError(t, keeper.AfterValidatorConsKeyUpdated(ctx, oldAddr, newAddr, valAddr))
	_, found := keeper.GetValidatorSigningInfo(ctx, newAddr)
	require.False(t, found)
	_, found = keeper.GetValidatorMissedBlocks(ctx, newAddr)
	require.False(t, found)
}
