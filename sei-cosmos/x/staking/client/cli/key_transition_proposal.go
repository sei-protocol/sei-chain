package cli

import (
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/sei-protocol/sei-chain/sei-cosmos/client"
	"github.com/sei-protocol/sei-chain/sei-cosmos/client/tx"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/version"
	govcli "github.com/sei-protocol/sei-chain/sei-cosmos/x/gov/client/cli"
	govtypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/gov/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/types"
)

const (
	flagPubKeyTypes = "pub-key-types"
	flagSwitchTime  = "switch-time"
	flagWithdraw    = "withdraw"
)

// NewSubmitKeyTransitionProposalCmd returns the command that submits a key
// transition proposal.
func NewSubmitKeyTransitionProposalCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "key-transition",
		Args:  cobra.NoArgs,
		Short: "Submit a proposal setting the consensus key schemes validators may use",
		Long: strings.TrimSpace(fmt.Sprintf(`Submit a proposal setting the consensus key schemes validators may use to
--pub-key-types from --switch-time, or, with --withdraw, withdrawing the
scheduled key transition.

A passed proposal replaces any scheduled key transition. When it removes a
scheme, --switch-time must be at least the key transition notice after it
passes, unless it postpones a scheduled transition that removes the same
schemes. It must keep an ML-DSA or SLH-DSA-SHA2-128s scheme, and may add any
of them; classical schemes can be kept but not added. Validators can activate
committed keys of any scheme the transition allows.

At the switch time, and again in the next block, the transition is cancelled
unless validators holding more than two thirds of the bonded tokens have an
eligible key. Cancelled in the next block, it leaves both the old and new
schemes allowed. Each validator whose
active key is not eligible switches to its earliest eligible committed key, or
is jailed if it has none.

Example:
$ %s tx gov submit-proposal key-transition --pub-key-types ml_dsa_44 --switch-time 2027-03-01T00:00:00Z \
    --title "Retire ed25519" --description "..." --deposit 10000000usei --from mykey
`, version.AppName)),
		RunE: func(cmd *cobra.Command, args []string) error {
			clientCtx, err := client.GetClientTxContext(cmd)
			if err != nil {
				return err
			}
			title, _ := cmd.Flags().GetString(govcli.FlagTitle)
			description, _ := cmd.Flags().GetString(govcli.FlagDescription)
			keyTypes, _ := cmd.Flags().GetStringSlice(flagPubKeyTypes)
			withdraw, _ := cmd.Flags().GetBool(flagWithdraw)
			var switchTime time.Time
			if !withdraw {
				switchStr, _ := cmd.Flags().GetString(flagSwitchTime)
				if switchTime, err = time.Parse(time.RFC3339, switchStr); err != nil {
					return fmt.Errorf("--%s: %w", flagSwitchTime, err)
				}
			} else if len(keyTypes) != 0 {
				return fmt.Errorf("--%s takes no --%s", flagWithdraw, flagPubKeyTypes)
			}
			depositStr, _ := cmd.Flags().GetString(govcli.FlagDeposit)
			deposit, err := sdk.ParseCoinsNormalized(depositStr)
			if err != nil {
				return err
			}
			isExpedited, _ := cmd.Flags().GetBool(govcli.FlagIsExpedited)
			content := types.NewKeyTransitionProposal(title, description, keyTypes, switchTime)
			msg, err := govtypes.NewMsgSubmitProposalWithExpedite(content, deposit, clientCtx.GetFromAddress(), isExpedited)
			if err != nil {
				return err
			}
			return tx.GenerateOrBroadcastTxCLI(cmd.Context(), clientCtx, cmd.Flags(), msg)
		},
	}
	cmd.Flags().String(govcli.FlagTitle, "", "title of proposal")
	cmd.Flags().String(govcli.FlagDescription, "", "description of proposal")
	cmd.Flags().String(govcli.FlagDeposit, "", "deposit of proposal")
	cmd.Flags().Bool(govcli.FlagIsExpedited, false, "Whether a proposal is expedited or not")
	cmd.Flags().StringSlice(flagPubKeyTypes, nil, "Consensus key types validators may use")
	cmd.Flags().String(flagSwitchTime, "", "RFC 3339 time the schemes switch at")
	cmd.Flags().Bool(flagWithdraw, false, "Withdraw the scheduled key transition")
	cmd.MarkFlagsOneRequired(flagPubKeyTypes, flagWithdraw)
	cmd.MarkFlagsMutuallyExclusive(flagSwitchTime, flagWithdraw)
	return cmd
}
