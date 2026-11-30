package datalake

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
)

func TestADisabledGigaDataLakeOpensNothing(t *testing.T) {
	lake, err := NewGigaDataLake(t.Context(), nil, blockstore.NewTestStore(t))
	require.NoError(t, err)
	require.Nil(t, lake.blockDataLake)
	require.Nil(t, lake.appQCDataLake)
	require.NoError(t, lake.Close())
}

func TestAnEnabledGigaDataLakeOpensTheBlockAndAppQCDataLakes(t *testing.T) {
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	lake, err := NewGigaDataLake(t.Context(), &config, blockstore.NewTestStore(t))
	require.NoError(t, err)
	require.NotNil(t, lake.blockDataLake)
	require.NotNil(t, lake.appQCDataLake)
	require.NoError(t, lake.Close())
}

func TestTheGigaDataLakeRefusesABucketItCannotOpen(t *testing.T) {
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	config.BucketURL = "unknown://bucket"
	_, err := NewGigaDataLake(t.Context(), &config, blockstore.NewTestStore(t))
	require.Error(t, err)
}
