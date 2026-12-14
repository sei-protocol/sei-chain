package types_test

import (
	"testing"

	"github.com/sei-protocol/sei-chain/x/evm/types"
	"github.com/stretchr/testify/require"
)

func TestAssetType(t *testing.T) {
	asset := types.Asset{AssetType: types.AssetType_TYPENATIVE}
	require.True(t, asset.IsNative())
	for _, assetType := range []types.AssetType{types.AssetType_TYPEUNKNOWN, types.AssetType_TYPECW20, types.AssetType_TYPECW721} {
		asset.AssetType = assetType
		require.False(t, asset.IsNative(), assetType.String())
	}
}
