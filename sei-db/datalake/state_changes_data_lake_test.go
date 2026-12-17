package datalake

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/common/threading"
	"github.com/sei-protocol/sei-chain/sei-db/datalake/statelake"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types/mutation"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/statewal"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// stateChangesOf returns the test mutations of a block.
func stateChangesOf(block uint64) []mutation.Mutation {
	return []mutation.Mutation{{
		Key:           []byte(fmt.Sprintf("key %d", block)),
		PreviousValue: []byte("old"),
		NewValue:      []byte(fmt.Sprintf("value %d", block)),
	}}
}

// openTestStateWAL opens a state WAL holding the test mutations of blocks [from, to), and closes it when the test
// finishes.
func openTestStateWAL(t *testing.T, from uint64, to uint64) statewal.StateWAL {
	t.Helper()
	wal, err := statewal.New(statewal.DefaultConfig(t.TempDir(), "state"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, wal.Close()) })
	for block := from; block < to; block++ {
		require.NoError(t, wal.Write(block, stateChangesOf(block)))
	}
	require.NoError(t, wal.Flush())
	return wal
}

// writeStateChanges writes the test mutations of blocks [from, to) to the state changes data lake store in the
// configured bucket.
func writeStateChanges(t *testing.T, config cdkdatalake.DataLakeConfig, from uint64, to uint64) {
	t.Helper()
	lake, err := statelake.NewStateChangesDataLake(t.Context(), config, utils.None[threading.Pool]())
	require.NoError(t, err)
	for block := from; block < to; block++ {
		require.NoError(t, lake.Write(t.Context(), block, stateChangesOf(block)))
	}
	require.NoError(t, lake.Close())
}

// stateChangesConfigs returns a config storing only state changes, in the configured bucket.
func stateChangesConfigs(config cdkdatalake.DataLakeConfig) GigaDataLakeConfig {
	gigaConfig := DefaultGigaDataLakeConfig()
	gigaConfig.StateChangeConfig = config
	return gigaConfig
}

// requireStateChanges checks that the configured bucket holds exactly the test mutations of blocks [first, next). The
// state changes data lake store must not be open.
func requireStateChanges(t *testing.T, config cdkdatalake.DataLakeConfig, first uint64, next uint64) {
	t.Helper()
	lake, err := cdkdatalake.NewCDKDataLake(
		t.Context(), statelake.StateChangesStoreName, false, config, utils.None[threading.Pool]())
	require.NoError(t, err)
	defer func() { require.NoError(t, lake.Close()) }()
	firstKey, ok := lake.GetFirstKey()
	require.True(t, ok)
	require.Equal(t, first, firstKey)
	require.Equal(t, next, lake.GetDurableWatermark())
	for block := first; block < next; block++ {
		stored, ok, err := lake.Get(t.Context(), block)
		require.NoError(t, err)
		require.True(t, ok, "block %d", block)
		mutations, err := mutation.DeserializeMutations(stored)
		require.NoError(t, err)
		require.Equal(t, stateChangesOf(block), mutations, "block %d", block)
	}
}

func TestBackfillsAnEmptyStateChangesDataLakeFromTheStateWAL(t *testing.T) {
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	wal := openTestStateWAL(t, 3, 8)
	lake, err := NewGigaDataLake(t.Context(), stateChangesConfigs(config), 0, 0, 7)
	require.NoError(t, err)

	require.NoError(t, lake.RepairStateChanges(t.Context(), wal, 7))
	require.Equal(t, utils.Some(uint64(8)), lake.stateChangesDataLake.Next())
	require.NoError(t, lake.Close())
	requireStateChanges(t, config, 3, 8)
}

func TestBackfillResumesAfterTheStateChangesDataLakesHighestBlock(t *testing.T) {
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	writeStateChanges(t, config, 3, 5)
	wal := openTestStateWAL(t, 3, 8)
	lake, err := NewGigaDataLake(t.Context(), stateChangesConfigs(config), 0, 0, 7)
	require.NoError(t, err)

	require.NoError(t, lake.RepairStateChanges(t.Context(), wal, 7))
	require.NoError(t, lake.Close())
	requireStateChanges(t, config, 3, 8)
}

func TestBackfillRefusesAGapBelowTheStateWAL(t *testing.T) {
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	writeStateChanges(t, config, 1, 3)
	wal := openTestStateWAL(t, 5, 8)
	lake, err := NewGigaDataLake(t.Context(), stateChangesConfigs(config), 0, 0, 7)
	require.NoError(t, err)
	defer func() { require.NoError(t, lake.Close()) }()

	err = lake.RepairStateChanges(t.Context(), wal, 7)
	require.ErrorContains(t, err, "heights 3 to 4 would be missing")
	require.Equal(t, utils.Some(uint64(3)), lake.stateChangesDataLake.Next())
}

func TestOpeningTheStateChangesDataLakeRollsItBackToTheLiveStateDB(t *testing.T) {
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	writeStateChanges(t, config, 1, 10)
	wal := openTestStateWAL(t, 1, 6)

	lake, err := NewGigaDataLake(t.Context(), stateChangesConfigs(config), 0, 0, 5)
	require.NoError(t, err)
	require.NoError(t, lake.RepairStateChanges(t.Context(), wal, 5))
	require.Equal(t, utils.Some(uint64(6)), lake.stateChangesDataLake.Next())
	require.NoError(t, lake.Close())
	requireStateChanges(t, config, 1, 6)
}

func TestOpeningTheStateChangesDataLakeBackfillsItFromTheStateWAL(t *testing.T) {
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	writeStateChanges(t, config, 2, 4)
	wal := openTestStateWAL(t, 2, 9)

	lake, err := NewGigaDataLake(t.Context(), stateChangesConfigs(config), 0, 0, 8)
	require.NoError(t, err)
	require.NoError(t, lake.RepairStateChanges(t.Context(), wal, 8))
	require.Equal(t, utils.Some(uint64(9)), lake.stateChangesDataLake.Next())
	require.NoError(t, lake.Close())
	requireStateChanges(t, config, 2, 9)
}

func TestOpeningTheStateChangesDataLakeRefusesAStoreEndingBelowTheLiveStateDB(t *testing.T) {
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	writeStateChanges(t, config, 1, 4)
	wal := openTestStateWAL(t, 0, 0)

	lake, err := NewGigaDataLake(t.Context(), stateChangesConfigs(config), 0, 0, 10)
	require.NoError(t, err)
	defer func() { require.NoError(t, lake.Close()) }()
	err = lake.RepairStateChanges(t.Context(), wal, 10)
	require.ErrorContains(t, err, "ends at block 3, but the live state DB stands at block 10")
}

func TestOpeningAnEmptyStateChangesDataLakeOverAnEmptyStateWALLeavesItEmpty(t *testing.T) {
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	wal := openTestStateWAL(t, 0, 0)

	lake, err := NewGigaDataLake(t.Context(), stateChangesConfigs(config), 0, 0, 10)
	require.NoError(t, err)
	require.NoError(t, lake.RepairStateChanges(t.Context(), wal, 10))
	require.False(t, lake.stateChangesDataLake.Next().IsPresent())
	require.NoError(t, lake.Close())
}

// The collector keeps the state WAL's blocks the data lake could still lose only if the data lake reports its floor.
func TestPrunableStoresIncludeTheStateChangesDataLakeOnlyWhenItIsOn(t *testing.T) {
	without, err := NewGigaDataLake(t.Context(), DefaultGigaDataLakeConfig(), 0, 0, 0)
	require.NoError(t, err)
	require.Empty(t, without.PrunableStores())
	require.NoError(t, without.Close())

	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	with, err := NewGigaDataLake(t.Context(), stateChangesConfigs(config), 0, 0, 0)
	require.NoError(t, err)
	defer func() { require.NoError(t, with.Close()) }()
	stores := with.PrunableStores()
	require.Len(t, stores, 1)
	require.Same(t, with.stateChangesDataLake, stores[0])
}
