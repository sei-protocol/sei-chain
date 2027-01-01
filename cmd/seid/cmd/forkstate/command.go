// Package forkstate implements `seid fork-state`, which turns the state of an
// existing chain into the starting point of a new test chain.
package forkstate

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/spf13/cobra"

	"github.com/sei-protocol/sei-chain/app"
	"github.com/sei-protocol/sei-chain/sei-cosmos/client/flags"
	"github.com/sei-protocol/sei-chain/sei-cosmos/server"
	servertypes "github.com/sei-protocol/sei-chain/sei-cosmos/server/types"
	storetypes "github.com/sei-protocol/sei-chain/sei-cosmos/store/types"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
)

const (
	flagHeight        = "height"
	flagValidatorKeys = "validator-keys"
	flagAccount       = "account"
	flagImpersonate   = "impersonate"
	flagGenesisTime   = "genesis-time"
	flagVotingPeriod  = "voting-period"
	flagUpgradeName   = "upgrade-name"
)

// consensusData lists the entries of the data directory that hold blocks and consensus state.
var consensusData = []string{"blockstore.db", "state.db", "cs.wal", "evidence.db", "tx_index.db", "tendermint"}

// Cmd returns the `fork-state` command.
func Cmd(appCreator servertypes.AppCreator, defaultNodeHome string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "fork-state",
		Short: "Fork existing chain state into a new test chain that you control",
		Long: `Fork existing chain state into a new test chain that you control.

The state comes from a state sync snapshot in <home>/data/snapshots, or from the
application state already in the home directory. The command gives the strongest
validators in that state the consensus keys in --validator-keys, commits the result and
writes the config/genesis.json that the new chain starts from.

Validators keep their stake and delegations. The number of keys becomes the size of the
active set, so the validators beyond it start unbonding.

--impersonate <address>=<controller> lets the controller act as an account, which can be
a sei1 or 0x address but not a contract. The controller is the 0x address of a key you
hold. It calls the account's 0x address, which makes the call it is given:

  cast send <account> "call(address,uint256,bytes)" <target> <value> <calldata>

The target sees the account as msg.sender, and the precompiles act for its sei1 address.
The transaction is still the controller's, which is what tx.origin returns.

Run it with the same inputs on every node, or run it once and copy genesis.json and the
home's data and wasm directories. Use a seid of the release that produced the state. To
start the fork on a newer release, pass that release's upgrade as --upgrade-name; the
first block then applies it.

The home must not hold blocks or consensus state. The new chain must not use the chain ID
of a live network, so that nothing signed for it is valid there.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return run(cmd, appCreator) },
	}
	cmd.Flags().String(flags.FlagHome, defaultNodeHome, "The application home directory")
	cmd.Flags().String(flags.FlagChainID, "", "Chain ID of the new chain")
	cmd.Flags().Uint64(flagHeight, 0, "Height of the state to fork (default: existing state, else the newest snapshot)")
	cmd.Flags().String(flagValidatorKeys, "", "JSON file with an array of consensus public keys, for the strongest validator first")
	cmd.Flags().StringArray(flagAccount, nil, "Account to credit, as <address>=<coins>; repeatable")
	cmd.Flags().StringArray(flagImpersonate, nil, "Account to control, as <address>=<controller>; repeatable")
	cmd.Flags().String(flagGenesisTime, "", "Start time in RFC 3339 (default: time of the forked block)")
	cmd.Flags().Duration(flagVotingPeriod, 0, "Governance voting period; the expedited period becomes half of it")
	cmd.Flags().String(flagUpgradeName, "", "Upgrade to apply at the first block")
	_ = cmd.MarkFlagRequired(flags.FlagChainID)
	_ = cmd.MarkFlagRequired(flagValidatorKeys)
	return cmd
}

func run(cmd *cobra.Command, appCreator servertypes.AppCreator) (err error) {
	opts, err := parseOptions(cmd)
	if err != nil {
		return err
	}
	if err := opts.validate(); err != nil {
		return err
	}
	height, err := cmd.Flags().GetUint64(flagHeight)
	if err != nil {
		return err
	}

	serverCtx := server.GetServerContextFromCmd(cmd)
	if err := requireNoConsensusData(filepath.Join(serverCtx.Config.RootDir, "data")); err != nil {
		return err
	}
	serverCtx.Viper.Set(flags.FlagChainID, opts.ChainID)
	// The app constructor rejects an unset strategy, which `start` gets from its own flag.
	serverCtx.Viper.SetDefault(server.FlagPruning, storetypes.PruningOptionDefault)
	a, ok := appCreator(nil, nil, serverCtx.Config, serverCtx.Viper).(*app.App)
	if !ok {
		return errors.New("fork-state needs the Sei app")
	}
	defer func() { err = errors.Join(err, a.Close()) }()

	if err := loadState(a, height); err != nil {
		return err
	}
	doc, err := Fork(a, opts)
	if err != nil {
		return err
	}
	if err := doc.SaveAs(serverCtx.Config.GenesisFile()); err != nil {
		return fmt.Errorf("write genesis: %w", err)
	}
	cmd.Printf("forked %s: first block %d, app hash %X, %d validators, genesis %s\n",
		doc.ChainID, doc.InitialHeight, []byte(doc.AppHash), len(doc.Validators), serverCtx.Config.GenesisFile())
	return nil
}

// loadState restores a snapshot into an empty app. An app that already has state keeps
// it, and height then only checks which state that is.
func loadState(a *app.App, height uint64) error {
	current := a.LastBlockHeight()
	if current == 0 {
		return restoreSnapshot(a.SnapshotManager(), height)
	}
	if height != 0 && uint64(current) != height { //nolint:gosec // committed heights are never negative
		return fmt.Errorf("the home already holds state at height %d, not %d", current, height)
	}
	return nil
}

func requireNoConsensusData(dataDir string) error {
	for _, name := range consensusData {
		path := filepath.Join(dataDir, name)
		if _, err := os.Stat(path); err == nil {
			return fmt.Errorf("%s belongs to the original chain; fork in a home without blocks or consensus state", path)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func parseOptions(cmd *cobra.Command) (Options, error) {
	var opts Options
	var err error
	if opts.ChainID, err = cmd.Flags().GetString(flags.FlagChainID); err != nil {
		return opts, err
	}
	if opts.VotingPeriod, err = cmd.Flags().GetDuration(flagVotingPeriod); err != nil {
		return opts, err
	}
	if opts.UpgradeName, err = cmd.Flags().GetString(flagUpgradeName); err != nil {
		return opts, err
	}
	genesisTime, err := cmd.Flags().GetString(flagGenesisTime)
	if err != nil {
		return opts, err
	}
	if genesisTime != "" {
		if opts.GenesisTime, err = time.Parse(time.RFC3339, genesisTime); err != nil {
			return opts, fmt.Errorf("--%s: %w", flagGenesisTime, err)
		}
	}
	path, err := cmd.Flags().GetString(flagValidatorKeys)
	if err != nil {
		return opts, err
	}
	if opts.ValidatorKeys, err = readValidatorKeys(path); err != nil {
		return opts, err
	}
	accounts, err := cmd.Flags().GetStringArray(flagAccount)
	if err != nil {
		return opts, err
	}
	if opts.Accounts, err = parseAccounts(accounts); err != nil {
		return opts, err
	}
	impersonations, err := cmd.Flags().GetStringArray(flagImpersonate)
	if err != nil {
		return opts, err
	}
	opts.Impersonations, err = parseImpersonations(impersonations)
	return opts, err
}

func readValidatorKeys(path string) ([]json.RawMessage, error) {
	bz, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, fmt.Errorf("read validator keys: %w", err)
	}
	var keys []json.RawMessage
	if err := json.Unmarshal(bz, &keys); err != nil {
		return nil, fmt.Errorf("parse validator keys in %s: %w", path, err)
	}
	return keys, nil
}

func parseAccounts(values []string) ([]Account, error) {
	accounts := make([]Account, 0, len(values))
	for _, value := range values {
		address, amount, ok := strings.Cut(value, "=")
		if !ok {
			return nil, fmt.Errorf("--%s %q is not <address>=<coins>", flagAccount, value)
		}
		coins, err := sdk.ParseCoinsNormalized(amount)
		if err != nil {
			return nil, fmt.Errorf("--%s %q: %w", flagAccount, value, err)
		}
		accounts = append(accounts, Account{Address: address, Coins: coins})
	}
	return accounts, nil
}

func parseImpersonations(values []string) ([]Impersonation, error) {
	impersonations := make([]Impersonation, 0, len(values))
	for _, value := range values {
		address, controller, ok := strings.Cut(value, "=")
		if !ok || !common.IsHexAddress(controller) {
			return nil, fmt.Errorf("--%s %q is not <address>=<0x controller>", flagImpersonate, value)
		}
		impersonations = append(impersonations, Impersonation{Address: address, Controller: common.HexToAddress(controller)})
	}
	return impersonations, nil
}
