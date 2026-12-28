package commands

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/holiman/uint256"
	"github.com/spf13/cobra"

	"github.com/sei-protocol/sei-chain/app/upgradenames"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/gov"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

// MakeGenAutobahnGenesisCommand creates a cobra command that generates the
// Autobahn genesis validators, governance, and staking JSON fragment from node
// directories, writing it to --output or stdout.
func MakeGenAutobahnGenesisCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "gen-autobahn-genesis [node-dirs...]",
		Short: "Generate Autobahn genesis parameters JSON from node directories",
		Long: `Generate an Autobahn genesis parameters JSON object by reading
validator_pubkey.txt from each node directory. With
--evm-governance-voting-period, each directory must also contain evm_voter.txt,
the EVM address that votes for that validator. With
--evm-staking-self-delegation-sei, each directory must also contain
evm_stake_operator.txt, the EVM address whose balance self-delegates that
validator's stake.
Output is written to --output, or to stdout if omitted.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			governancePeriod, _ := cmd.Flags().GetDuration("evm-governance-voting-period")
			startingProposalID, _ := cmd.Flags().GetUint64("evm-governance-starting-proposal-id")
			governance, err := buildGenEVMGovernance(governancePeriod, startingProposalID)
			if err != nil {
				return err
			}
			selfDelegationSei, _ := cmd.Flags().GetUint64("evm-staking-self-delegation-sei")

			validators := make([]types.AutobahnGenesisValidator, 0, len(args))
			for _, dir := range args {
				valKeyRaw, err := os.ReadFile(filepath.Join(dir, "validator_pubkey.txt")) //nolint:gosec // G304: dir comes from command args; filepath.Join already calls Clean
				if err != nil {
					return fmt.Errorf("reading validator_pubkey.txt from %s: %w", dir, err)
				}
				var valKey atypes.PublicKey
				if err := valKey.UnmarshalText([]byte(strings.TrimSpace(string(valKeyRaw)))); err != nil {
					return fmt.Errorf("parsing validator key from %s: %w", dir, err)
				}

				validator := types.AutobahnGenesisValidator{ValidatorKey: valKey}
				if governance.IsPresent() {
					voter, err := readGenAddress(dir, "evm_voter.txt")
					if err != nil {
						return err
					}
					validator.EVMVoter = utils.Some(voter)
				}
				if selfDelegationSei > 0 {
					operator, err := readGenAddress(dir, "evm_stake_operator.txt")
					if err != nil {
						return err
					}
					validator.EVMStake = utils.Some(genEVMStake(operator, selfDelegationSei))
				}
				validators = append(validators, validator)
			}

			params := types.AutobahnParams{
				Validators:    validators,
				EVMGovernance: governance,
			}
			if selfDelegationSei > 0 {
				params.EVMStaking = utils.Some(types.EVMStaking{})
			}
			if err := params.Validate(); err != nil {
				return fmt.Errorf("generated autobahn genesis: %w", err)
			}

			data, err := json.MarshalIndent(params, "", "  ")
			if err != nil {
				return fmt.Errorf("marshaling autobahn genesis: %w", err)
			}
			output, _ := cmd.Flags().GetString("output")
			if output == "" {
				if _, err := cmd.OutOrStdout().Write(append(data, '\n')); err != nil {
					return fmt.Errorf("writing autobahn genesis to stdout: %w", err)
				}
				return nil
			}
			if err := os.WriteFile(output, data, 0600); err != nil {
				return fmt.Errorf("writing autobahn genesis to %s: %w", output, err)
			}
			fmt.Printf("Autobahn genesis parameters written to %s\n", output)
			return nil
		},
	}
	cmd.Flags().StringP("output", "o", "", "output file path for the autobahn genesis JSON object (writes to stdout if omitted)")
	cmd.Flags().Duration("evm-governance-voting-period", 0, "enable EVM governance with x/gov's default params, this voting and deposit period (at least 2s) and half of it for expedited voting, reading each node's evm_voter.txt; 0 disables it")
	cmd.Flags().Uint64("evm-governance-starting-proposal-id", 0, "id of the first EVM governance proposal; 0 means 1")
	cmd.Flags().Uint64("evm-staking-self-delegation-sei", 0, "enable EVM staking at its default params, each validator self-delegating this many whole SEI from the operator in its node's evm_stake_operator.txt, with a 1 SEI minimum; needs --evm-governance-voting-period; 0 disables it")
	return cmd
}

// readGenAddress returns the EVM address in dir's file.
func readGenAddress(dir, file string) (common.Address, error) {
	raw, err := os.ReadFile(filepath.Join(dir, file)) //nolint:gosec // G304: dir comes from command args; filepath.Join already calls Clean
	if err != nil {
		return common.Address{}, fmt.Errorf("reading %s from %s: %w", file, dir, err)
	}
	addr := strings.TrimSpace(string(raw))
	if !common.IsHexAddress(addr) {
		return common.Address{}, fmt.Errorf("parsing %s from %s: %q is not an address", file, dir, addr)
	}
	return common.HexToAddress(addr), nil
}

// weiPerSei is the wei in one SEI.
var weiPerSei = uint256.NewInt(1_000_000_000_000_000_000)

// genEVMStake returns operator's stake of selfDelegationSei whole SEI, with a
// minimum self-delegation of 1 SEI.
func genEVMStake(operator common.Address, selfDelegationSei uint64) types.EVMGenesisStake {
	return types.EVMGenesisStake{
		Operator:          operator,
		SelfDelegation:    hexutil.U256(*new(uint256.Int).Mul(uint256.NewInt(selfDelegationSei), weiPerSei)),
		MinSelfDelegation: hexutil.U256(*weiPerSei),
	}
}

// buildGenEVMGovernance returns x/gov's default params with votingPeriod as the
// voting and deposit period and half of it as the expedited voting period, or
// None when votingPeriod is 0.
func buildGenEVMGovernance(votingPeriod time.Duration, startingProposalID uint64) (utils.Option[types.EVMGovernance], error) {
	if votingPeriod == 0 {
		if startingProposalID != 0 {
			return utils.None[types.EVMGovernance](), errors.New("--evm-governance-starting-proposal-id needs --evm-governance-voting-period")
		}
		return utils.None[types.EVMGovernance](), nil
	}
	if votingPeriod < 2*time.Second {
		return utils.None[types.EVMGovernance](), fmt.Errorf("--evm-governance-voting-period %s must be at least 2s", votingPeriod)
	}
	params := gov.DefaultParams()
	params.VotingPeriod = uint64(votingPeriod)
	params.MaxDepositPeriod = params.VotingPeriod
	params.ExpeditedVotingPeriod = params.VotingPeriod / 2
	return utils.Some(types.EVMGovernance{
		Params:             types.NewEVMGovernanceParams(params),
		StartingProposalID: startingProposalID,
		AppliedUpgrades:    upgradenames.Giga(),
	}), nil
}
