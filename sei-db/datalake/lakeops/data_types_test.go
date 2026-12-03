package lakeops

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/datalake/blocklake"
)

func TestDataTypesListBlocksBeforeAppQCs(t *testing.T) {
	require.Equal(t, []DataType{
		{Name: BlocksTypeName, StoreName: blocklake.BlocksStoreName, GapsAllowed: false},
		{Name: AppQCsTypeName, StoreName: blocklake.AppQCsStoreName, GapsAllowed: false},
	}, DataTypes())
}

func TestDataTypesForRemovalIsTheReverseOrder(t *testing.T) {
	types := DataTypes()
	removal := DataTypesForRemoval()
	require.Len(t, removal, len(types))
	for i := range types {
		require.Equal(t, types[len(types)-1-i], removal[i])
	}
}

func TestDataTypesReturnsAFreshList(t *testing.T) {
	types := DataTypes()
	types[0].Name = "changed"
	require.Equal(t, BlocksTypeName, DataTypes()[0].Name)
}
