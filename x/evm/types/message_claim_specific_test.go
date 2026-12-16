package types_test

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/x/evm/types"
	"github.com/stretchr/testify/require"
)

func TestMsgClaimSpecific(t *testing.T) {
	sender := sdk.AccAddress("acc_________________")
	claimer := common.HexToAddress("0x0123456789abcdef012345abcdef12345678")
	msg := types.NewMsgClaimSpecific(sender, claimer, &types.Asset{AssetType: types.AssetType_TYPENATIVE, Denom: "usei"})
	require.Equal(t, "evm", msg.Route())
	require.Equal(t, "evm_claim_specific", msg.Type())
	require.Len(t, msg.GetSigners(), 1)
	msg.Sender = "bad"
	require.Error(t, msg.ValidateBasic())
	require.Panics(t, func() { msg.GetSigners() })
	msg.Sender = sender.String()
	require.NotEmpty(t, msg.GetSignBytes())
	require.NoError(t, msg.ValidateBasic())
}

func TestAssetType(t *testing.T) {
	asset := types.Asset{AssetType: types.AssetType_TYPENATIVE}
	require.True(t, asset.IsNative())
	for _, assetType := range []types.AssetType{types.AssetType_TYPEUNKNOWN, types.AssetType_TYPECW20, types.AssetType_TYPECW721} {
		asset.AssetType = assetType
		require.False(t, asset.IsNative(), assetType.String())
	}
}
