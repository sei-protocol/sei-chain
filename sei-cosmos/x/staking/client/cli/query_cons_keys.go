package cli

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v2"

	"github.com/sei-protocol/sei-chain/sei-cosmos/client"
	"github.com/sei-protocol/sei-chain/sei-cosmos/client/flags"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/version"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/types"
)

// GetCmdQueryKeyTransition returns the command that queries the scheduled key
// transition.
func GetCmdQueryKeyTransition() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "key-transition",
		Args:  cobra.NoArgs,
		Short: "Query the scheduled consensus key transition",
		Long: strings.TrimSpace(fmt.Sprintf(`Query the scheduled consensus key transition, the consensus key schemes allowed
now, and the notice a new key transition must give before it removes a scheme.

earliest_removal_time is the earliest switch time of a proposal that removes a
scheme if it passed now. The notice counts from when the proposal passes, so add
the voting period, and some margin, when choosing --switch-time.

Example:
$ %s query staking key-transition
`, version.AppName)),
		RunE: func(cmd *cobra.Command, _ []string) error {
			clientCtx, err := client.GetClientQueryContext(cmd)
			if err != nil {
				return err
			}
			res, err := types.NewQueryClient(clientCtx).KeyTransition(cmd.Context(), &types.QueryKeyTransitionRequest{})
			if err != nil {
				return err
			}
			return printKeyTransition(clientCtx, res)
		},
	}
	flags.AddQueryFlagsToCmd(cmd)
	return cmd
}

// GetCmdQueryConsKeys returns the command that queries a validator's committed
// consensus keys.
func GetCmdQueryConsKeys() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "cons-keys [validator-addr]",
		Args:  cobra.ExactArgs(1),
		Short: "Query a validator's committed consensus keys",
		Long: strings.TrimSpace(fmt.Sprintf(`Query a validator's committed consensus keys, its active key included, and
whether each is usable now and after the scheduled key transition.

at_switch is what the scheduled key transition does to the validator with its
current keys: keeps_key, switches (to the key at switches_to), jailed, or
tombstoned. The transition is cancelled instead if too little stake is ready.

Example:
$ %s query staking cons-keys %s1gghjut3ccd8ay0zduzj64hwre2fxs9ldmqhffj
`, version.AppName, sdk.GetConfig().GetBech32ValidatorAddrPrefix())),
		RunE: func(cmd *cobra.Command, args []string) error {
			clientCtx, err := client.GetClientQueryContext(cmd)
			if err != nil {
				return err
			}
			addr, err := sdk.ValAddressFromBech32(args[0])
			if err != nil {
				return err
			}
			res, err := types.NewQueryClient(clientCtx).ValidatorConsKeys(cmd.Context(), &types.QueryValidatorConsKeysRequest{ValidatorAddr: addr.String()})
			if err != nil {
				return err
			}
			return clientCtx.PrintProto(res)
		},
	}
	flags.AddQueryFlagsToCmd(cmd)
	return cmd
}

// printKeyTransition prints res, with the notice in words in text output.
func printKeyTransition(clientCtx client.Context, res *types.QueryKeyTransitionResponse) error {
	if clientCtx.OutputFormat != "text" {
		return clientCtx.PrintProto(res)
	}
	bz, err := clientCtx.Codec.MarshalAsJSON(res)
	if err != nil {
		return err
	}
	var fields map[string]any
	if err := json.Unmarshal(bz, &fields); err != nil {
		return err
	}
	fields["effective_notice"] = durationInWords(res.EffectiveNotice)
	out, err := yaml.Marshal(fields)
	if err != nil {
		return err
	}
	return clientCtx.PrintBytes(out)
}

// durationInWords returns d, which must not be negative, in weeks, days, hours,
// minutes and seconds, leaving out those that are zero.
func durationInWords(d time.Duration) string {
	const day = 24 * time.Hour
	var parts []string
	add := func(count, unit string) {
		if count != "1" {
			unit += "s"
		}
		parts = append(parts, count+" "+unit)
	}
	for _, u := range []struct {
		size time.Duration
		name string
	}{{7 * day, "week"}, {day, "day"}, {time.Hour, "hour"}, {time.Minute, "minute"}} {
		if n := d / u.size; n > 0 {
			add(strconv.FormatInt(int64(n), 10), u.name)
			d %= u.size
		}
	}
	if d > 0 || len(parts) == 0 {
		add(strconv.FormatFloat(d.Seconds(), 'f', -1, 64), "second")
	}
	last := len(parts) - 1
	switch len(parts) {
	case 1:
		return parts[0]
	case 2:
		return parts[0] + " and " + parts[1]
	default:
		return strings.Join(parts[:last], ", ") + ", and " + parts[last]
	}
}
