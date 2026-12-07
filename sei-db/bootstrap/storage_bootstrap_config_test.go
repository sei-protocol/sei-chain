package bootstrap

import (
	"bytes"
	"testing"
	"text/template"
	"time"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/config"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/litt"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/blockstore"
	"github.com/sei-protocol/sei-chain/testutil/configtest"
)

// TestDefaultsMatchTheStorageDefaults holds the [giga.storage] defaults against the values sei-db
// builds when nothing configures it.
func TestDefaultsMatchTheStorageDefaults(t *testing.T) {
	gc := config.DefaultStorageGarbageCollectorConfig()
	cp := config.DefaultCheckpointConfig()
	s := DefaultStorageBootstrapConfig().Stores
	require.True(t, s.Receipts)
	require.Equal(t, gc.RollbackWindow, s.RollbackWindow)
	require.Equal(t, gc.LookbackWindow, s.LookbackWindow)
	require.Equal(t, gc.PruneInterval, s.PruneInterval)
	require.Equal(t, cp.TimeInterval, s.CheckpointTimeInterval)
	require.Equal(t, cp.BlockInterval, s.CheckpointBlockInterval)
	require.Equal(t, blockstore.DefaultRetentionTime, s.BlockDBRetention)
	require.Equal(t, litt.DefaultConfigNoPaths().GCPeriod, s.BlockDBGCPeriod)
}

func TestStorageConfigTemplateRendersArchivePassword(t *testing.T) {
	tmpl := template.Must(template.New("storage").Parse(StorageBootstrapConfigTemplate))
	want := DefaultStorageBootstrapConfig()
	want.Archive.ClickHouseAddr = "ch:9000"
	want.Archive.Password = `p"a\ss#word`
	var rendered bytes.Buffer
	require.NoError(t, tmpl.Execute(&rendered, want))
	v := viper.New()
	v.SetConfigType("toml")
	require.NoError(t, v.ReadConfig(&rendered))
	cfg, err := ReadStorageBootstrapConfig(v)
	require.NoError(t, err)
	require.Equal(t, want, cfg)
}

func TestStorageConfigTemplateRendersDataLake(t *testing.T) {
	tmpl := template.Must(template.New("storage").Parse(StorageBootstrapConfigTemplate))
	want := DefaultStorageBootstrapConfig()
	want.DataLake.Enabled = true
	want.DataLake.BucketURL = `r2://sei-lake?account_id=abc123&prefix=pa"ci\fic-1/`
	want.DataLake.StoreBlocks = false
	want.DataLake.StoreAppQCs = false
	var rendered bytes.Buffer
	require.NoError(t, tmpl.Execute(&rendered, want))
	v := viper.New()
	v.SetConfigType("toml")
	require.NoError(t, v.ReadConfig(&rendered))
	cfg, err := ReadStorageBootstrapConfig(v)
	require.NoError(t, err)
	require.Equal(t, want, cfg)
}

func TestReadStorageConfigReadsEveryKey(t *testing.T) {
	cfg, err := ReadStorageBootstrapConfig(configtest.AppOpts{
		"giga.storage.mode":                      "full",
		"giga.storage.receipts":                  "false",
		"giga.storage.rollback_window":           "250",
		"giga.storage.lookback_window":           "-1",
		"giga.storage.prune_interval":            "90s",
		"giga.storage.checkpoint_time_interval":  "1h",
		"giga.storage.checkpoint_block_interval": "5000",
		"giga.storage.block_db_retention":        "30s",
		"giga.storage.block_db_gc_period":        "5s",
		"giga.archive.clickhouse_addr":           "ch:9000",
		"giga.archive.database":                  "arch",
		"giga.archive.user":                      "writer",
		"giga.archive.password":                  "secret",
		"giga.data_lake.enabled":                 "true",
		"giga.data_lake.bucket_url":              "r2://sei-lake?account_id=abc123",
		"giga.data_lake.store_blocks":            "false",
		"giga.data_lake.store_app_qcs":           "false",
	})
	require.NoError(t, err)
	want := StorageBootstrapConfig{
		Stores: StoresBootstrapConfig{
			Mode:                    StorageModeFull,
			Receipts:                false,
			RollbackWindow:          250,
			LookbackWindow:          -1,
			PruneInterval:           90 * time.Second,
			CheckpointTimeInterval:  time.Hour,
			CheckpointBlockInterval: 5000,
			BlockDBRetention:        30 * time.Second,
			BlockDBGCPeriod:         5 * time.Second,
		},
		Archive: ArchiveBootstrapConfig{
			ClickHouseAddr: "ch:9000",
			Database:       "arch",
			User:           "writer",
			Password:       "secret",
		},
		DataLake: DataLakeBootstrapConfig{
			Enabled:     true,
			BucketURL:   "r2://sei-lake?account_id=abc123",
			StoreBlocks: false,
			StoreAppQCs: false,
		},
	}
	require.Equal(t, want, cfg)
}

func TestReadStorageConfigRejectsUnusableValues(t *testing.T) {
	for name, opts := range map[string]configtest.AppOpts{
		"unknown mode":                {"giga.storage.mode": "archive"},
		"non-boolean receipts":        {"giga.storage.receipts": "maybe"},
		"lookback below -1":           {"giga.storage.lookback_window": "-2"},
		"zero prune interval":         {"giga.storage.prune_interval": "0s"},
		"negative block interval":     {"giga.storage.checkpoint_block_interval": "-1"},
		"zero block db retention":     {"giga.storage.block_db_retention": "0s"},
		"negative block db retention": {"giga.storage.block_db_retention": "-1s"},
		"zero block db gc period":     {"giga.storage.block_db_gc_period": "0s"},
		"negative block db gc period": {"giga.storage.block_db_gc_period": "-1s"},
		"archive without database":    {"giga.archive.clickhouse_addr": "ch:9000", "giga.archive.database": ""},
		"data lake without bucket":    {"giga.data_lake.enabled": "true"},
		"non-boolean data lake":       {"giga.data_lake.enabled": "maybe"},
		"non-string data lake bucket": {"giga.data_lake.bucket_url": []string{"a", "b"}},
	} {
		_, err := ReadStorageBootstrapConfig(opts)
		require.Error(t, err, name)
	}
}
