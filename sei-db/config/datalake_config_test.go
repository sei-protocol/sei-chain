package config

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
)

func TestGigaStorageConfigValidatesTheDataLakeConfig(t *testing.T) {
	cfg := defaultGigaConfig(t)
	cfg.DataLakeConfig.BlockConfig = cdkdatalake.DefaultDataLakeConfig()
	require.ErrorContains(t, cfg.Validate(), "data lake config is invalid")
}
