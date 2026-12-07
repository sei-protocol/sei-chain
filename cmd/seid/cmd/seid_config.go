package cmd

import (
	"fmt"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"

	seidconfig "github.com/sei-protocol/sei-chain/cmd/seid/config"
	"github.com/sei-protocol/sei-chain/sei-cosmos/client"
	clientconfig "github.com/sei-protocol/sei-chain/sei-cosmos/client/config"
	"github.com/sei-protocol/sei-chain/sei-cosmos/client/flags"
	"github.com/sei-protocol/sei-chain/sei-cosmos/server"
	tmcfg "github.com/sei-protocol/sei-chain/sei-tendermint/config"
)

// loadSeidConfig returns a server.ConfigLoader that resolves the configuration under the
// --home of cmd, writing the default sei.toml first when the home has no configuration.
func loadSeidConfig(cmd *cobra.Command) server.ConfigLoader {
	return func(v *viper.Viper) (*tmcfg.Config, error) {
		home := v.GetString(flags.FlagHome)
		if err := ensureSeidConfig(home); err != nil {
			return nil, err
		}
		loaded, err := seidconfig.Load(seidconfig.Sources{Home: home, Flags: changedFlags(cmd, v)})
		if err != nil {
			return nil, err
		}
		for _, warning := range loaded.Warnings {
			logger.Warn(warning)
		}
		if err := v.MergeConfigMap(loaded.Settings()); err != nil {
			return nil, err
		}
		return loaded.Config.Tendermint, nil
	}
}

// ensureSeidConfig writes defaultNodeConfig to sei.toml when home holds neither sei.toml
// nor a legacy configuration file.
func ensureSeidConfig(home string) error {
	if seidconfig.Exists(home) {
		return nil
	}
	cfg := defaultNodeConfig()
	if err := cfg.Tendermint.ValidateBasic(); err != nil {
		return fmt.Errorf("error in config file: %w", err)
	}
	tmcfg.EnsureRoot(home)
	return cfg.WriteFile(seidconfig.Path(home))
}

// defaultNodeConfig returns the configuration seid writes for a home that has none.
func defaultNodeConfig() *seidconfig.SeidConfig {
	cfg := seidconfig.DefaultSeidConfig()
	cfg.Tendermint.RPC.PprofListenAddress = "localhost:6060"
	cfg.Tendermint.P2P.RecvRate = 5120000
	cfg.Tendermint.P2P.SendRate = 5120000
	_, app := initAppConfig()
	cfg.App = app.(CustomAppConfig)
	return cfg
}

// changedFlags returns the value of every flag set on the command line, keyed by flag name.
func changedFlags(cmd *cobra.Command, v *viper.Viper) map[string]any {
	changed := map[string]any{}
	cmd.Flags().Visit(func(f *pflag.Flag) {
		changed[f.Name] = v.Get(f.Name)
	})
	return changed
}

// configCmd returns the client config command with a migrate subcommand.
func configCmd() *cobra.Command {
	cmd := clientconfig.Cmd()
	cmd.AddCommand(&cobra.Command{
		Use:   "migrate",
		Short: "Merge config.toml, app.toml and client.toml into sei.toml",
		Long: `Write config.toml, app.toml and client.toml into sei.toml, keeping their comments and keys,
and rename each to <name>` + seidconfig.MigratedSuffix + `.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			path, err := seidconfig.MigrateLegacy(client.GetClientContextFromCmd(cmd).HomeDir)
			if err != nil {
				return err
			}
			cmd.Printf("Wrote %s\n", path)
			return nil
		},
	})
	return cmd
}
