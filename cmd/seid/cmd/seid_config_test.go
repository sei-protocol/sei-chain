package cmd

import (
	"context"
	"io"
	"testing"

	"github.com/stretchr/testify/require"

	seidconfig "github.com/sei-protocol/sei-chain/cmd/seid/config"
	"github.com/sei-protocol/sei-chain/sei-cosmos/client"
	"github.com/sei-protocol/sei-chain/sei-cosmos/client/flags"
	"github.com/sei-protocol/sei-chain/sei-cosmos/server"
	"github.com/sei-protocol/sei-chain/testutil/configtest"
)

func TestPreRunResolvesFileThenEnvThenFlags(t *testing.T) {
	configtest.Isolate(t)
	home := configtest.NewHome(t)
	cfg := defaultNodeConfig()
	cfg.Tendermint.P2P.ListenAddress = "tcp://0.0.0.0:1"
	cfg.App.EVM.HTTPPort = 1
	cfg.App.MinGasPrices = "1usei"
	require.NoError(t, cfg.WriteFile(seidconfig.Path(home.Root)))
	t.Setenv("SEI_P2P_LADDR", "tcp://0.0.0.0:2")
	t.Setenv("SEI_EVM_HTTP_PORT", "2")
	t.Setenv("SEI_MINIMUM_GAS_PRICES", "2usei")

	root, _ := NewRootCmd()
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	start, _, err := root.Find([]string{"start"})
	require.NoError(t, err)
	require.NoError(t, start.Flags().Set(server.FlagMinGasPrices, "3usei"))
	serverCtx, err := runRootPreRunOn(t, root, start, home)
	require.NoError(t, err)

	require.Equal(t, "tcp://0.0.0.0:2", serverCtx.Config.P2P.ListenAddress)
	require.Equal(t, 2, serverCtx.Viper.GetInt("evm.http_port"))
	require.Equal(t, "3usei", serverCtx.Viper.GetString(server.FlagMinGasPrices))
}

func TestConfigMigrateReplacesTheLegacyFiles(t *testing.T) {
	configtest.Isolate(t)
	home := configtest.NewHome(t)
	home.WriteConfigTOML(t, []byte("moniker = \"legacy\"\n"))
	home.WriteAppTOML(t, []byte("[evm]\nhttp_port = 1\n"))
	home.WriteClientTOML(t, []byte("chain-id = \"legacy-1\"\nkeyring-backend = \"test\"\n"))

	root, _ := NewRootCmd()
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	// seid's Execute adds --home to the root.
	root.PersistentFlags().String(flags.FlagHome, "", "")
	root.SetArgs([]string{"config", "migrate", "--home", home.Root})
	ctx := context.WithValue(context.Background(), server.ServerContextKey, &server.Context{})
	ctx = context.WithValue(ctx, client.ClientContextKey, &client.Context{})
	require.NoError(t, root.ExecuteContext(ctx))

	for _, name := range seidconfig.LegacyFileNames {
		require.False(t, home.Exists(name), name)
		require.True(t, home.Exists(name+seidconfig.MigratedSuffix), name)
	}
	loaded, err := seidconfig.Load(seidconfig.Sources{Home: home.Root})
	require.NoError(t, err)
	require.Equal(t, "legacy", loaded.Config.Tendermint.Moniker)
	require.Equal(t, 1, loaded.Config.App.EVM.HTTPPort)
	require.Equal(t, "legacy-1", loaded.Config.Client.ChainID)
}
