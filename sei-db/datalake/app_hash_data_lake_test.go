package datalake

import (
	"crypto/sha256"
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/apphash"
	"github.com/sei-protocol/sei-chain/giga/apphash/vault"
	"github.com/sei-protocol/sei-chain/sei-db/common/threading"
	"github.com/sei-protocol/sei-chain/sei-db/datalake/apphashlake"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
	"github.com/sei-protocol/sei-chain/sei-db/seiwal"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

const testAppHashChainID uint64 = 713700

// appHashInput returns an input hash unique to a block and a tag.
func appHashInput(block uint64, tag byte) [32]byte {
	var preimage [9]byte
	preimage[0] = tag
	binary.BigEndian.PutUint64(preimage[1:], block)
	return sha256.Sum256(preimage[:])
}

// appHashDataOf returns the test app hash data of a block.
func appHashDataOf(block uint64) *apphash.AppHashData {
	return apphash.NewAppHashData(
		testAppHashChainID,
		block,
		appHashInput(block, 1),
		appHashInput(block, 2),
		apphash.BUDHash(appHashInput(block, 3)),
		apphash.ReceiptHash(appHashInput(block, 4)),
		appHashInput(block, 5),
	)
}

// openTestHashVault opens a hash vault with the given giga activation height holding records, and closes it when the
// test finishes.
func openTestHashVault(
	t *testing.T,
	gigaActivationHeight uint64,
	records ...*apphash.AppHashData,
) vault.HashVault {
	t.Helper()
	hashVault, err := vault.NewStandardHashVault(
		*seiwal.DefaultConfig(t.TempDir(), "app_hash_vault"), testAppHashChainID, gigaActivationHeight)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, hashVault.Close()) })
	require.NoError(t, hashVault.Append(records))
	return hashVault
}

// appHashDataRecords returns the test app hash data of blocks [from, to).
func appHashDataRecords(from uint64, to uint64) []*apphash.AppHashData {
	records := make([]*apphash.AppHashData, 0, to-from)
	for block := from; block < to; block++ {
		records = append(records, appHashDataOf(block))
	}
	return records
}

// writeAppHashes writes the test app hash data of blocks [from, to) to the app hashes data lake store in the
// configured bucket.
func writeAppHashes(t *testing.T, config cdkdatalake.DataLakeConfig, from uint64, to uint64) {
	t.Helper()
	lake, err := apphashlake.NewAppHashDataLake(t.Context(), config, utils.None[threading.Pool]())
	require.NoError(t, err)
	for _, record := range appHashDataRecords(from, to) {
		require.NoError(t, lake.Write(t.Context(), record))
	}
	require.NoError(t, lake.Close())
}

// appHashConfigs returns a config storing only app hashes, in the configured bucket.
func appHashConfigs(config cdkdatalake.DataLakeConfig) GigaDataLakeConfig {
	gigaConfig := DefaultGigaDataLakeConfig()
	gigaConfig.AppHashConfig = config
	return gigaConfig
}

// requireAppHashes checks that the configured bucket holds exactly the test app hash data of blocks [first, next).
// The app hashes data lake store must not be open.
func requireAppHashes(t *testing.T, config cdkdatalake.DataLakeConfig, first uint64, next uint64) {
	t.Helper()
	lake, err := cdkdatalake.NewCDKDataLake(
		t.Context(), apphashlake.AppHashesStoreName, false, config, utils.None[threading.Pool]())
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
		want, err := appHashDataOf(block).Serialize()
		require.NoError(t, err)
		require.Equal(t, want, stored, "block %d", block)
	}
}

func TestBackfillsAnEmptyAppHashDataLakeFromTheGigaActivationHeight(t *testing.T) {
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	// The vault also knows block 2, the block before the giga activation height, which has no app hash data.
	hashVault := openTestHashVault(t, 3, appHashDataRecords(3, 8)...)
	lake, err := NewGigaDataLake(t.Context(), appHashConfigs(config), 0, 0, 7)
	require.NoError(t, err)

	require.NoError(t, lake.RepairAppHashes(t.Context(), hashVault, 3, 7))
	require.Equal(t, utils.Some(uint64(8)), lake.appHashDataLake.Next())
	require.NoError(t, lake.Close())
	requireAppHashes(t, config, 3, 8)
}

func TestAppHashBackfillResumesAfterTheStoresHighestBlock(t *testing.T) {
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	writeAppHashes(t, config, 3, 5)
	hashVault := openTestHashVault(t, 3, appHashDataRecords(3, 8)...)
	lake, err := NewGigaDataLake(t.Context(), appHashConfigs(config), 0, 0, 7)
	require.NoError(t, err)

	require.NoError(t, lake.RepairAppHashes(t.Context(), hashVault, 3, 7))
	require.NoError(t, lake.Close())
	requireAppHashes(t, config, 3, 8)
}

func TestAppHashBackfillStopsAtTheHighestBlockToWrite(t *testing.T) {
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	hashVault := openTestHashVault(t, 3, appHashDataRecords(3, 8)...)
	lake, err := NewGigaDataLake(t.Context(), appHashConfigs(config), 0, 0, 5)
	require.NoError(t, err)

	require.NoError(t, lake.RepairAppHashes(t.Context(), hashVault, 3, 5))
	require.Equal(t, utils.Some(uint64(6)), lake.appHashDataLake.Next())
	require.NoError(t, lake.Close())
	requireAppHashes(t, config, 3, 6)
}

func TestAppHashBackfillSkipsARestoreAnchor(t *testing.T) {
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	anchor := apphash.NewRestoreAnchorAppHashData(testAppHashChainID, 10, appHashInput(10, 0))
	hashVault := openTestHashVault(t, 1, append([]*apphash.AppHashData{anchor}, appHashDataRecords(11, 13)...)...)
	lake, err := NewGigaDataLake(t.Context(), appHashConfigs(config), 0, 0, 12)
	require.NoError(t, err)

	require.NoError(t, lake.RepairAppHashes(t.Context(), hashVault, 1, 12))
	require.Equal(t, utils.Some(uint64(13)), lake.appHashDataLake.Next())
	require.NoError(t, lake.Close())
	requireAppHashes(t, config, 11, 13)
}

func TestAppHashBackfillRefusesTheBlockOfARestoreAnchor(t *testing.T) {
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	writeAppHashes(t, config, 1, 10)
	anchor := apphash.NewRestoreAnchorAppHashData(testAppHashChainID, 10, appHashInput(10, 0))
	hashVault := openTestHashVault(t, 1, anchor)
	lake, err := NewGigaDataLake(t.Context(), appHashConfigs(config), 0, 0, 10)
	require.NoError(t, err)
	defer func() { require.NoError(t, lake.Close()) }()

	err = lake.RepairAppHashes(t.Context(), hashVault, 1, 10)
	require.ErrorContains(t, err, "heights 10 to 10 would be missing")
	require.Equal(t, utils.Some(uint64(10)), lake.appHashDataLake.Next())
}

func TestAppHashBackfillRefusesAGapBelowTheHashVault(t *testing.T) {
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	writeAppHashes(t, config, 1, 3)
	hashVault := openTestHashVault(t, 1, appHashDataRecords(5, 8)...)
	lake, err := NewGigaDataLake(t.Context(), appHashConfigs(config), 0, 0, 7)
	require.NoError(t, err)
	defer func() { require.NoError(t, lake.Close()) }()

	err = lake.RepairAppHashes(t.Context(), hashVault, 1, 7)
	require.ErrorContains(t, err, "heights 3 to 4 would be missing")
	require.Equal(t, utils.Some(uint64(3)), lake.appHashDataLake.Next())
}

func TestAppHashBackfillFromAnEmptyHashVaultDoesNothing(t *testing.T) {
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	hashVault := openTestHashVault(t, 1)
	lake, err := NewGigaDataLake(t.Context(), appHashConfigs(config), 0, 0, 0)
	require.NoError(t, err)
	defer func() { require.NoError(t, lake.Close()) }()

	require.NoError(t, lake.RepairAppHashes(t.Context(), hashVault, 1, 0))
	require.False(t, lake.appHashDataLake.Next().IsPresent())
}

func TestOpeningTheAppHashDataLakeRollsItBackBelowTheHashVaultsHead(t *testing.T) {
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	writeAppHashes(t, config, 1, 10)
	hashVault := openTestHashVault(t, 1, appHashDataRecords(1, 10)...)

	lake, err := NewGigaDataLake(t.Context(), appHashConfigs(config), 0, 0, 5)
	require.NoError(t, err)
	require.NoError(t, lake.RepairAppHashes(t.Context(), hashVault, 1, 5))
	require.Equal(t, utils.Some(uint64(6)), lake.appHashDataLake.Next())
	require.NoError(t, lake.Close())
	requireAppHashes(t, config, 1, 6)
}

func TestOpeningTheAppHashDataLakeBackfillsItUpToTheHighestBlockToKeep(t *testing.T) {
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	writeAppHashes(t, config, 2, 4)
	hashVault := openTestHashVault(t, 2, appHashDataRecords(2, 9)...)

	lake, err := NewGigaDataLake(t.Context(), appHashConfigs(config), 0, 0, 6)
	require.NoError(t, err)
	require.NoError(t, lake.RepairAppHashes(t.Context(), hashVault, 2, 6))
	require.Equal(t, utils.Some(uint64(7)), lake.appHashDataLake.Next())
	require.NoError(t, lake.Close())
	requireAppHashes(t, config, 2, 7)
}

func TestOpeningTheAppHashDataLakeOverAnEmptyHashVaultEmptiesIt(t *testing.T) {
	config := cdkdatalake.DefaultTestDataLakeConfig(t.TempDir())
	writeAppHashes(t, config, 1, 4)
	hashVault := openTestHashVault(t, 1)

	lake, err := NewGigaDataLake(t.Context(), appHashConfigs(config), 0, 0, 0)
	require.NoError(t, err)
	require.NoError(t, lake.RepairAppHashes(t.Context(), hashVault, 1, 0))
	require.False(t, lake.appHashDataLake.Next().IsPresent())
	require.NoError(t, lake.Close())
}
