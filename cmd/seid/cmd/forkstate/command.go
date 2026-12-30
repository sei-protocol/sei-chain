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

	"github.com/spf13/cobra"

	"github.com/sei-protocol/sei-chain/app"
	"github.com/sei-protocol/sei-chain/sei-cosmos/client/flags"
	"github.com/sei-protocol/sei-chain/sei-cosmos/server"
	servertypes "github.com/sei-protocol/sei-chain/sei-cosmos/server/types"
	storetypes "github.com/sei-protocol/sei-chain/sei-cosmos/store/types"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
)

const (
	flagHeight       = "height"
	flagValidators   = "validators"
	flagAccount      = "account"
	flagGenesisTime  = "genesis-time"
	flagVotingPeriod = "voting-period"
	flagUpgradeName  = "upgrade-name"
)

// consensusData lists the entries of the data directory that hold blocks and consensus state.
var consensusData = []string{"blockstore.db", "state.db", "cs.wal", "evidence.db", "tx_index.db", "tendermint"}

// Cmd returns the `fork-state` command.
func Cmd(appCreator servertypes.AppCreator, defaultNodeHome string) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "fork-state",
		Short: "Fork existing chain state into a new test chain with its own validators",
		Long: `Fork existing chain state into a new test chain with its own validators.

The state comes from a state sync snapshot in <home>/data/snapshots, or from the
application state already in the home directory. The command jails the validators in
that state, bonds the ones in --validators, commits the result and writes the
config/genesis.json that the new chain starts from.

Run it with the same inputs on every node, or run it once and copy the home's data
directory and genesis.json. Use a seid of the release that produced the state. To start
the fork on a newer release, pass that release's upgrade as --upgrade-name; the first
block then applies it.

The home must not hold blocks or consensus state. The new chain must not use the chain ID
of a live network, so that nothing signed for it is valid there.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return run(cmd, appCreator) },
	}
	cmd.Flags().String(flags.FlagHome, defaultNodeHome, "The application home directory")
	cmd.Flags().String(flags.FlagChainID, "", "Chain ID of the new chain")
	cmd.Flags().Uint64(flagHeight, 0, "Height of the state to fork (default: existing state, else the newest snapshot)")
	cmd.Flags().String(flagValidators, "", "JSON file listing the validators: moniker, operator_address, pubkey, tokens")
	cmd.Flags().StringArray(flagAccount, nil, "Account to credit, as <address>=<coins>; repeatable")
	cmd.Flags().String(flagGenesisTime, "", "Start time in RFC 3339 (default: time of the forked block)")
	cmd.Flags().Duration(flagVotingPeriod, 0, "Governance voting period; the expedited period becomes half of it")
	cmd.Flags().String(flagUpgradeName, "", "Upgrade to apply at the first block")
	_ = cmd.MarkFlagRequired(flags.FlagChainID)
	_ = cmd.MarkFlagRequired(flagValidators)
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
	path, err := cmd.Flags().GetString(flagValidators)
	if err != nil {
		return opts, err
	}
	if opts.Validators, err = readValidators(path); err != nil {
		return opts, err
	}
	accounts, err := cmd.Flags().GetStringArray(flagAccount)
	if err != nil {
		return opts, err
	}
	opts.Accounts, err = parseAccounts(accounts)
	return opts, err
}

func readValidators(path string) ([]Validator, error) {
	bz, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return nil, fmt.Errorf("read validators: %w", err)
	}
	var validators []Validator
	if err := json.Unmarshal(bz, &validators); err != nil {
		return nil, fmt.Errorf("parse validators in %s: %w", path, err)
	}
	return validators, nil
}

func parseAccounts(values []string) ([]Account, error) {
	accounts := make([]Account, 0, len(values))
	for _, value := range values {
		address, amount, ok := strings.Cut(value, "=")
		if !ok {
			return nil, fmt.Errorf("--%s %q is not <address>=<coins>", flagAccount, value)
		}
		addr, err := sdk.AccAddressFromBech32(address)
		if err != nil {
			return nil, fmt.Errorf("--%s %q: %w", flagAccount, value, err)
		}
		coins, err := sdk.ParseCoinsNormalized(amount)
		if err != nil {
			return nil, fmt.Errorf("--%s %q: %w", flagAccount, value, err)
		}
		accounts = append(accounts, Account{Address: addr, Coins: coins})
	}
	return accounts, nil
}
