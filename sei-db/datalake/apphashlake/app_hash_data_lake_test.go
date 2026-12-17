package apphashlake

import (
	"crypto/sha256"
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/apphash"
	"github.com/sei-protocol/sei-chain/sei-db/common/threading"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

const testChainID abevm.ChainID = 713700

// openTestDataLake opens an app hash data lake in the configured bucket, and closes it when the test finishes.
func openTestDataLake(t *testing.T, config cdkdatalake.DataLakeConfig) *AppHashDataLake {
	t.Helper()
	lake, err := NewAppHashDataLake(t.Context(), config, utils.None[threading.Pool]())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lake.Close()) })
	return lake
}

// testHash returns a hash unique to a block and a tag.
func testHash(block uint64, tag byte) [32]byte {
	var preimage [9]byte
	preimage[0] = tag
	binary.BigEndian.PutUint64(preimage[1:], block)
	return sha256.Sum256(preimage[:])
}

// testRecord returns the test app hash data of a block.
func testRecord(block uint64) *apphash.AppHashData {
	return apphash.NewAppHashData(
		testChainID,
		abevm.EvmHeight(block),
		testHash(block, 1),
		testHash(block, 2),
		apphash.BUDHash(testHash(block, 3)),
		apphash.ReceiptHash(testHash(block, 4)),
		testHash(block, 5),
	)
}

// writeBlocks writes the test app hash data of blocks [from, to) to the app hashes data lake store.
func writeBlocks(t *testing.T, lake *AppHashDataLake, from uint64, to uint64) {
	t.Helper()
	for block := from; block < to; block++ {
		require.NoError(t, lake.Write(t.Context(), testRecord(block)))
	}
}

// requireStored checks that the configured bucket holds exactly the test app hash data of blocks [first, next). The
// app hashes data lake store must not be open.
func requireStored(t *testing.T, config cdkdatalake.DataLakeConfig, first uint64, next uint64) {
	t.Helper()
	lake, err := cdkdatalake.NewCDKDataLake(
		t.Context(), AppHashesStoreName, false, config, utils.None[threading.Pool]())
	require.NoError(t, err)
	defer func() { require.NoError(t, lake.Close()) }()
	firstKey, ok := lake.GetFirstKey()
	require.True(t, ok)
	require.Equal(t, first, firstKey)
	require.Equal(t, next, lake.GetDurableWatermark())
	for block := first; block < next; block++ {
		got, ok, err := lake.Get(t.Context(), block)
		require.NoError(t, err)
		require.True(t, ok, "block %d", block)
		want, err := testRecord(block).Serialize()
		require.NoError(t, err)
		require.Equal(t, want, got, "block %d", block)
	}
}

func TestAnEmptyAppHashDataLakeTakesAnyFirstBlock(t *testing.T) {
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	lake, err := NewAppHashDataLake(t.Context(), config, utils.None[threading.Pool]())
	require.NoError(t, err)
	require.False(t, lake.Next().IsPresent())

	writeBlocks(t, lake, 7, 10)
	require.Equal(t, utils.Some(uint64(10)), lake.Next())
	require.NoError(t, lake.Close())
	requireStored(t, config, 7, 10)
}

func TestTheAppHashDataLakeRefusesAGap(t *testing.T) {
	lake := openTestDataLake(t, cdkdatalake.DefaultTestDataLakeConfig(t.TempDir()))
	writeBlocks(t, lake, 1, 3)

	require.Error(t, lake.Write(t.Context(), testRecord(4)))
	require.Equal(t, utils.Some(uint64(3)), lake.Next())
}

func TestTheAppHashDataLakeRefusesABlockItHolds(t *testing.T) {
	lake := openTestDataLake(t, cdkdatalake.DefaultTestDataLakeConfig(t.TempDir()))
	writeBlocks(t, lake, 1, 3)

	require.Error(t, lake.Write(t.Context(), testRecord(2)))
	require.Equal(t, utils.Some(uint64(3)), lake.Next())
}

func TestTheAppHashDataLakeRefusesARecordThatCannotBeSerialized(t *testing.T) {
	lake := openTestDataLake(t, cdkdatalake.DefaultTestDataLakeConfig(t.TempDir()))

	anchor := apphash.NewRestoreAnchorAppHashData(testChainID, 5, testHash(5, 0))
	require.Error(t, lake.Write(t.Context(), anchor))
	require.Error(t, lake.Write(t.Context(), apphash.NewZeroAppHashData(testChainID, 1)))
	require.False(t, lake.Next().IsPresent())
}

func TestTheAppHashDataLakeResumesAfterItsHighestBlock(t *testing.T) {
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	lake, err := NewAppHashDataLake(t.Context(), config, utils.None[threading.Pool]())
	require.NoError(t, err)
	writeBlocks(t, lake, 1, 4)
	require.NoError(t, lake.Close())

	lake, err = NewAppHashDataLake(t.Context(), config, utils.None[threading.Pool]())
	require.NoError(t, err)
	require.Equal(t, utils.Some(uint64(4)), lake.Next())
	writeBlocks(t, lake, 4, 6)
	require.NoError(t, lake.Close())
	requireStored(t, config, 1, 6)
}

func TestTheAppHashDurableWatermarkFollowsFlushes(t *testing.T) {
	lake := openTestDataLake(t, cdkdatalake.DefaultTestDataLakeConfig(t.TempDir()))
	require.Equal(t, uint64(0), lake.DurableWatermark())
	writeBlocks(t, lake, 3, 6)

	require.NoError(t, lake.Flush(t.Context()))
	require.Equal(t, uint64(6), lake.DurableWatermark())
}

func TestRollingBackTheAppHashDataLakeKeepsTheBlocksUpToTheGivenOne(t *testing.T) {
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	lake, err := NewAppHashDataLake(t.Context(), config, utils.None[threading.Pool]())
	require.NoError(t, err)
	writeBlocks(t, lake, 1, 8)
	require.NoError(t, lake.Close())

	require.NoError(t, RollBackAppHashDataLake(t.Context(), config, 4))
	lake, err = NewAppHashDataLake(t.Context(), config, utils.None[threading.Pool]())
	require.NoError(t, err)
	require.Equal(t, utils.Some(uint64(5)), lake.Next())
	writeBlocks(t, lake, 5, 7)
	require.NoError(t, lake.Close())
	requireStored(t, config, 1, 7)
}

func TestRollingBackAMissingAppHashDataLakeDoesNothing(t *testing.T) {
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	require.NoError(t, RollBackAppHashDataLake(t.Context(), config, 4))

	lake := openTestDataLake(t, config)
	require.False(t, lake.Next().IsPresent())
}

func TestTheAppHashRollbackFloorTrailsTheHighestDurableBlockByTheRollbackWindow(t *testing.T) {
	lake := openTestDataLake(t, cdkdatalake.DefaultTestDataLakeConfig(t.TempDir()))
	require.Zero(t, lake.GetRollbackFloor(0))

	writeBlocks(t, lake, 3, 10)
	require.NoError(t, lake.Flush(t.Context()))
	for window, want := range map[uint64]uint64{0: 9, 4: 5, 9: 0, 1_000: 0} {
		require.Equal(t, want, lake.GetRollbackFloor(window), "rollback window %d", window)
	}
}

func TestTheAppHashLatestBlockIsTheHighestDurableBlock(t *testing.T) {
	lake := openTestDataLake(t, cdkdatalake.DefaultTestDataLakeConfig(t.TempDir()))
	latest, err := lake.GetLatestBlock()
	require.NoError(t, err)
	require.Zero(t, latest)

	writeBlocks(t, lake, 3, 6)
	require.NoError(t, lake.Flush(t.Context()))
	latest, err = lake.GetLatestBlock()
	require.NoError(t, err)
	require.Equal(t, uint64(5), latest)
}

func TestPruningTheAppHashDataLakeKeepsEveryBlock(t *testing.T) {
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	lake, err := NewAppHashDataLake(t.Context(), config, utils.None[threading.Pool]())
	require.NoError(t, err)
	writeBlocks(t, lake, 1, 10)
	require.NoError(t, lake.Flush(t.Context()))

	require.NoError(t, lake.PruneHistory(100))
	require.NoError(t, lake.Close())
	requireStored(t, config, 1, 10)
}
