package cmd

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	seidconfig "github.com/sei-protocol/sei-chain/cmd/seid/config"

	"github.com/cosmos/go-bip39"
	"github.com/pkg/errors"
	"github.com/sei-protocol/sei-chain/app/genesis"
	"github.com/sei-protocol/sei-chain/app/params"
	"github.com/sei-protocol/sei-chain/app/seeds"
	tmcfg "github.com/sei-protocol/sei-chain/sei-tendermint/config"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/cli"
	tmos "github.com/sei-protocol/sei-chain/sei-tendermint/libs/os"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
	"github.com/spf13/cobra"

	evmrpcconfig "github.com/sei-protocol/sei-chain/evmrpc/config"
	"github.com/sei-protocol/sei-chain/sei-cosmos/client"
	clientconfig "github.com/sei-protocol/sei-chain/sei-cosmos/client/config"
	"github.com/sei-protocol/sei-chain/sei-cosmos/client/flags"
	"github.com/sei-protocol/sei-chain/sei-cosmos/client/input"
	"github.com/sei-protocol/sei-chain/sei-cosmos/codec"
	srvconfig "github.com/sei-protocol/sei-chain/sei-cosmos/server/config"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/types/module"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/genutil"
)

const (
	// FlagOverwrite defines a flag to overwrite an existing genesis JSON file.
	FlagOverwrite = "overwrite"

	// FlagSeed defines a flag to initialize the private validator key from a specific seed.
	FlagRecover = "recover"

	// FlagMode defines the node mode flag.
	FlagMode = "mode"
)

// isValidMode checks if the given node mode is valid
func isValidMode(mode params.NodeMode) bool {
	switch mode {
	case params.NodeModeValidator, params.NodeModeFull, params.NodeModeSeed, params.NodeModeArchive:
		return true
	default:
		return false
	}
}

type printInfo struct {
	Moniker    string          `json:"moniker" yaml:"moniker"`
	ChainID    string          `json:"chain_id" yaml:"chain_id"`
	NodeID     string          `json:"node_id" yaml:"node_id"`
	GenTxsDir  string          `json:"gentxs_dir" yaml:"gentxs_dir"`
	AppMessage json.RawMessage `json:"app_message" yaml:"app_message"`
}

func newPrintInfo(moniker, chainID, nodeID, genTxsDir string, appMessage json.RawMessage) printInfo {
	return printInfo{
		Moniker:    moniker,
		ChainID:    chainID,
		NodeID:     nodeID,
		GenTxsDir:  genTxsDir,
		AppMessage: appMessage,
	}
}

func displayInfo(info printInfo) error {
	out, err := json.MarshalIndent(info, "", " ")
	if err != nil {
		return err
	}

	_, err = fmt.Fprintf(os.Stderr, "%s\n", string(sdk.MustSortJSON(out)))

	return err
}

// InitCmd returns a command that initializes all files needed for Tendermint
// and the respective application.
func InitCmd(mbm module.BasicManager, defaultNodeHome string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "init [moniker]",
		Short: "Initialize private validator, p2p, genesis, and application configuration files",
		Long: `Initialize the node's configuration files. Default mode is "full" (RPC and P2P bind to all interfaces).
For validator or seed nodes, pass --mode validator or --mode seed so RPC and P2P bind to localhost only.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			clientCtx := client.GetClientContextFromCmd(cmd)
			cdc := clientCtx.Codec

			// Get node mode from flag
			modeStr, _ := cmd.Flags().GetString(FlagMode)
			nodeMode := params.NodeMode(modeStr)

			// Validate mode
			if !isValidMode(nodeMode) {
				return fmt.Errorf("invalid node mode: %s (valid modes: validator, full, seed, archive)", modeStr)
			}

			// Create and configure Tendermint config
			tmConfig := tmcfg.DefaultConfig()
			// Tendermint only supports "validator", "full", "seed" modes
			// Archive nodes use "full" mode in Tendermint but have different app config
			if nodeMode == params.NodeModeArchive {
				tmConfig.Mode = string(params.NodeModeFull)
			} else {
				tmConfig.Mode = string(nodeMode)
			}
			params.SetTendermintConfigByMode(tmConfig)
			tmConfig.SetRoot(clientCtx.HomeDir)
			configPath := filepath.Join(tmConfig.RootDir, "config")

			chainID, _ := cmd.Flags().GetString(flags.FlagChainID)
			if chainID == "" {
				return errors.New("chain-id is required, please set using --chain-id")
			}

			applyDefaultBootstrapPeers(tmConfig, chainID)

			// Get bip39 mnemonic
			var mnemonic string
			recoverFlag, _ := cmd.Flags().GetBool(FlagRecover)
			if recoverFlag {
				inBuf := bufio.NewReader(cmd.InOrStdin())
				mnemonic, err := input.GetString("Enter your bip39 mnemonic", inBuf)
				if err != nil {
					return err
				}

				if !bip39.IsMnemonicValid(mnemonic) {
					return errors.New("invalid mnemonic")
				}
			}

			tmcfg.EnsureRoot(tmConfig.RootDir)
			nodeID, _, err := genutil.InitializeNodeValidatorFilesFromMnemonic(tmConfig, mnemonic)
			if err != nil {
				return err
			}

			tmConfig.Moniker = args[0]

			genFile := tmConfig.GenesisFile()
			overwrite, _ := cmd.Flags().GetBool(FlagOverwrite)
			genDoc, err := loadOrWriteGenesis(genFile, chainID, overwrite, mbm, cdc)
			if err != nil {
				return err
			}

			toPrint := newPrintInfo(tmConfig.Moniker, chainID, nodeID, "", genDoc.AppState)

			if err := checkConfigOverwrite(configPath, overwrite); err != nil {
				return err
			}
			clientConfig, err := clientconfig.GetClientConfig(configPath, clientCtx.Viper)
			if err != nil {
				return err
			}
			clientConfig.SetChainID(chainID)

			appConfig := srvconfig.DefaultConfig()
			params.SetAppConfigByMode(appConfig, nodeMode)
			evmConfig := evmrpcconfig.DefaultConfig
			params.SetEVMConfigByMode(&evmConfig, nodeMode)

			seidConfig := seidconfig.SeidConfig{
				Tendermint: tmConfig,
				App:        NewCustomAppConfig(appConfig, evmConfig),
				Client:     *clientConfig,
			}
			if err := removeLegacyConfig(configPath); err != nil {
				return err
			}
			if err := seidConfig.WriteFile(seidconfig.Path(tmConfig.RootDir)); err != nil {
				return err
			}

			fmt.Fprintf(os.Stderr, "\nNode initialized with mode: %s\n", nodeMode)
			fmt.Fprintf(os.Stderr, "Configuration files generated in: %s\n\n", configPath)

			return displayInfo(toPrint)
		},
	}

	cmd.Flags().String(cli.HomeFlag, defaultNodeHome, "node's home directory")
	cmd.Flags().BoolP(FlagOverwrite, "o", false, "overwrite the genesis.json and existing config files (sei.toml, config.toml, app.toml, client.toml)")
	cmd.Flags().Bool(FlagRecover, false, "provide seed phrase to recover existing key instead of creating")
	cmd.Flags().String(flags.FlagChainID, "", "chain-id to initialise for (required), e.g. pacific-1 or atlantic-2")
	cmd.Flags().String(FlagMode, "full", "node mode: validator, full, seed, or archive")

	return cmd
}

// applyDefaultBootstrapPeers sets bootstrap-peers to the Sei Labs seeds for
// chainID, leaving the field unchanged when it is already set or the chain
// ships no seeds.
func applyDefaultBootstrapPeers(cfg *tmcfg.Config, chainID string) {
	if cfg.P2P.BootstrapPeers != "" {
		return
	}
	cfg.P2P.BootstrapPeers = seeds.BootstrapPeers(chainID)
}

func checkConfigOverwrite(configPath string, overwrite bool) error {
	if overwrite {
		return nil
	}
	// client.toml is left out: init carries it into sei.toml.
	for _, name := range []string{seidconfig.FileName, "config.toml", "app.toml"} {
		if tmos.FileExists(filepath.Join(configPath, name)) {
			return fmt.Errorf("configuration files already exist in %s; if you intend to override them, use the --overwrite flag", configPath)
		}
	}
	return nil
}

// removeLegacyConfig removes the legacy configuration files sei.toml replaces.
func removeLegacyConfig(configPath string) error {
	for _, name := range seidconfig.LegacyFileNames {
		if err := os.Remove(filepath.Join(configPath, name)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// loadOrWriteGenesis loads existing genesis at genFile if present and !overwrite, else writes embedded (well-known) or default.
func loadOrWriteGenesis(genFile, chainID string, overwrite bool, mbm module.BasicManager, cdc codec.JSONCodec) (*types.GenesisDoc, error) {
	if !overwrite && tmos.FileExists(genFile) {
		if err := ensureGenesisPathIsFile(genFile); err != nil {
			return nil, err
		}
		genDoc, err := types.GenesisDocFromFile(genFile)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to read genesis file %s", genFile)
		}
		if genDoc.ChainID != chainID {
			return nil, fmt.Errorf("genesis file %s has chain_id %q but init chain-id is %q", genFile, genDoc.ChainID, chainID)
		}
		if logger != nil {
			logger.Debug("using existing genesis file (not overwriting)", "path", genFile)
		}
		return genDoc, nil
	}

	if genesis.IsWellKnown(chainID) {
		genDoc, err := genesis.EmbeddedGenesisDoc(chainID)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to load embedded genesis for %s", chainID)
		}
		if logger != nil {
			logger.Debug("writing genesis file (embedded)", "chain_id", chainID, "path", genFile)
		}
		if err := genutil.ExportGenesisFile(genDoc, genFile); err != nil {
			return nil, errors.Wrap(err, "Failed to export genesis file")
		}
		return genDoc, nil
	}

	appState, err := json.MarshalIndent(mbm.DefaultGenesis(cdc), "", " ")
	if err != nil {
		return nil, errors.Wrap(err, "Failed to marshall default genesis state")
	}
	genDoc := &types.GenesisDoc{ChainID: chainID, AppState: appState}
	if tmos.FileExists(genFile) {
		if err := ensureGenesisPathIsFile(genFile); err != nil {
			return nil, err
		}
		var err error
		genDoc, err = types.GenesisDocFromFile(genFile)
		if err != nil {
			return nil, errors.Wrap(err, "Failed to read genesis doc from file")
		}
		genDoc.ChainID = chainID
		genDoc.Validators = nil
		genDoc.AppState = appState
	}

	if logger != nil {
		logger.Debug("writing genesis file (default)", "chain_id", chainID, "path", genFile)
	}
	if err := genutil.ExportGenesisFile(genDoc, genFile); err != nil {
		return nil, errors.Wrap(err, "Failed to export genesis file")
	}
	return genDoc, nil
}

func ensureGenesisPathIsFile(genFile string) error {
	fi, err := os.Stat(genFile)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return errors.Wrapf(err, "failed to stat genesis file %s", genFile)
	}
	if fi.IsDir() {
		return fmt.Errorf("genesis path is a directory, not a file: %s", genFile)
	}
	return nil
}
