package config_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-cosmos/client/config"
)

func TestUnifiedFileHoldsTheClientConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, config.UnifiedFileName)
	const content = "# top\nmoniker = \"m\"\n\n[client]\n# The network chain ID\nchain-id = \"old\"\n\n[evm]\nhttp_enabled = true\n"
	require.NoError(t, os.WriteFile(path, []byte(content), 0600))

	conf, err := config.GetClientConfig(dir, viper.New())
	require.NoError(t, err)
	require.Equal(t, "old", conf.ChainID)
	require.Equal(t, config.DefaultClientConfig().Node, conf.Node)

	require.NoError(t, config.SetClientConfig("chain-id", "new", dir, conf))
	require.NoError(t, config.SetClientConfig("node", "tcp://n:1", dir, conf))
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "# top\nmoniker = \"m\"\n\n[client]\nnode = 'tcp://n:1'\n# The network chain ID\nchain-id = 'new'\n\n[evm]\nhttp_enabled = true\n", string(got))
	require.NoFileExists(t, filepath.Join(dir, "client.toml"))

	conf, err = config.GetClientConfig(dir, viper.New())
	require.NoError(t, err)
	require.Equal(t, "new", conf.ChainID)
	require.Equal(t, "tcp://n:1", conf.Node)
}

func TestUnifiedFileGainsAClientTable(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, config.UnifiedFileName)
	require.NoError(t, os.WriteFile(path, []byte("[evm]\nhttp_enabled = true\n"), 0600))

	conf := config.DefaultClientConfig()
	require.NoError(t, config.SetClientConfig("output", "json", dir, &conf))
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "[evm]\nhttp_enabled = true\n\n[client]\noutput = 'json'\n", string(got))
}

func TestClientEnvAppliesWithoutAFile(t *testing.T) {
	t.Setenv("SEI_NODE", "tcp://env:1")
	v := viper.New()
	v.SetEnvPrefix("SEI")
	v.AutomaticEnv()

	conf, err := config.GetClientConfig(t.TempDir(), v)
	require.NoError(t, err)
	require.Equal(t, "tcp://env:1", conf.Node)
}
