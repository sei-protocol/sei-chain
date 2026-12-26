package littidx

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/pebbledb"
	dbtypes "github.com/sei-protocol/sei-chain/sei-db/db_engine/types"
)

// deleteMeta removes a metadata key from the store's index at dir, standing in for a store written before the key
// existed.
func deleteMeta(t *testing.T, dir string, key []byte) {
	t.Helper()
	indexCfg := pebbledb.DefaultConfig()
	indexCfg.DataDir = filepath.Join(dir, littIndexDirName)
	index, err := pebbledb.Open(context.Background(), &indexCfg)
	require.NoError(t, err)
	require.NoError(t, index.Delete(key, dbtypes.WriteOptions{}))
	require.NoError(t, index.Close())
}

// requireSchemaRefused requires every way of opening the store at dir to fail with errorText.
func requireSchemaRefused(t *testing.T, dir string, errorText string) {
	t.Helper()
	_, err := NewReceiptStore(littIdxCfg(dir))
	require.ErrorContains(t, err, errorText)
	_, err = GetLatestBlock(littIdxCfg(dir))
	require.ErrorContains(t, err, errorText)
	require.ErrorContains(t, PruneAfter(littIdxCfg(dir), 1), errorText)
}

func TestNewStoreRecordsTheSchemaVersion(t *testing.T) {
	dir := t.TempDir()
	writeLittIdxReceipts(t, dir, 2)

	store, err := NewReceiptStore(littIdxCfg(dir))
	require.NoError(t, err)
	require.Equal(t, uint64(2), store.LatestVersion())
	require.NoError(t, store.Close())
	got, err := GetLatestBlock(littIdxCfg(dir))
	require.NoError(t, err)
	require.Equal(t, uint64(2), got)
}

// TestStoreWithoutASchemaVersionIsRefused covers a store written before the schema version was recorded.
func TestStoreWithoutASchemaVersionIsRefused(t *testing.T) {
	dir := t.TempDir()
	writeLittIdxReceipts(t, dir, 2)
	deleteMeta(t, dir, receiptSchemaVersionKey)

	requireSchemaRefused(t, dir, "records no schema version")
}

func TestStoreWithAnUnknownSchemaVersionIsRefused(t *testing.T) {
	dir := t.TempDir()
	writeLittIdxReceipts(t, dir, 2)
	overwriteMeta(t, dir, receiptSchemaVersionKey, []byte{receiptSchemaVersion + 1})

	requireSchemaRefused(t, dir, "must be rebuilt")
}
