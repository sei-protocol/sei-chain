package commands

import (
	"encoding/json"
	"fmt"
	"maps"
	"math/big"
	"os"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/spf13/cobra"

	"github.com/sei-protocol/sei-chain/sei-tendermint/cmd/tendermint/commands/preinstalls"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

// MakeGenEVMAllocCommand creates a cobra command that merges an EVM genesis
// alloc file with standard preinstall contracts and writes the resulting JSON
// object to --output, or to stdout when --output is omitted.
func MakeGenEVMAllocCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "gen-evm-alloc",
		Short: "Generate EVM genesis alloc with preinstall contracts",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			evmChainID, _ := cmd.Flags().GetUint64("evm-chain-id")
			if evmChainID == 0 {
				return fmt.Errorf("--evm-chain-id flag is required")
			}
			allocPath, _ := cmd.Flags().GetString("evm-alloc")
			preinstallLevel, _ := cmd.Flags().GetString("evm-preinstalls")
			alloc, err := buildGenEVMAlloc(allocPath, preinstallLevel, evmChainID)
			if err != nil {
				return err
			}
			data, err := json.MarshalIndent(alloc, "", "  ")
			if err != nil {
				return fmt.Errorf("marshaling evm_alloc: %w", err)
			}
			output, _ := cmd.Flags().GetString("output")
			if output == "" {
				if _, err := cmd.OutOrStdout().Write(append(data, '\n')); err != nil {
					return fmt.Errorf("writing evm_alloc to stdout: %w", err)
				}
				return nil
			}
			if err := os.WriteFile(output, data, 0600); err != nil {
				return fmt.Errorf("writing evm_alloc to %s: %w", output, err)
			}
			fmt.Printf("EVM genesis alloc written to %s\n", output)
			return nil
		},
	}
	cmd.Flags().StringP("output", "o", "", "output file path for the merged evm_alloc JSON object (writes to stdout if omitted)")
	cmd.Flags().Uint64("evm-chain-id", 0, "EIP-155 chain ID used to generate EVM preinstalls (required)")
	cmd.Flags().String("evm-alloc", "", "JSON file of genesis accounts, address to {balance, nonce, code, storage} (required)")
	cmd.Flags().String("evm-preinstalls", "", fmt.Sprintf("standard contracts written into evm_alloc, one of %v; empty means full", preinstalls.Levels()))
	return cmd
}

// buildGenEVMAlloc returns the accounts in the JSON file at path and the
// contracts of the preinstall level for chainID. An empty level means
// preinstalls.Full. A missing path, a file that funds no account, and a file
// account at a preinstall's address are refused.
func buildGenEVMAlloc(path, level string, chainID uint64) (map[common.Address]types.EVMGenesisAccount, error) {
	if path == "" {
		return nil, fmt.Errorf("--evm-alloc flag is required")
	}
	data, err := os.ReadFile(path) //nolint:gosec // G304: path comes from a command flag
	if err != nil {
		return nil, fmt.Errorf("reading --evm-alloc: %w", err)
	}
	alloc := map[common.Address]types.EVMGenesisAccount{}
	if err := json.Unmarshal(data, &alloc); err != nil {
		return nil, fmt.Errorf("parsing --evm-alloc %s: %w", path, err)
	}
	if !slices.ContainsFunc(slices.Collect(maps.Values(alloc)), func(a types.EVMGenesisAccount) bool { return a.Balance.IsPresent() }) {
		return nil, fmt.Errorf("--evm-alloc %s funds no account", path)
	}
	if level == "" {
		level = preinstalls.Full
	}
	accounts, err := preinstalls.Accounts(level, new(big.Int).SetUint64(chainID))
	if err != nil {
		return nil, fmt.Errorf("--evm-preinstalls: %w", err)
	}
	for _, account := range accounts {
		if _, ok := alloc[account.Address]; ok {
			return nil, fmt.Errorf("--evm-alloc sets %s, preinstall %s", account.Address, account.Name)
		}
		alloc[account.Address] = types.EVMGenesisAccount{Nonce: hexutil.Uint64(account.Nonce), Code: account.Code, Storage: account.Storage}
	}
	return alloc, nil
}
