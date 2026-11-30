package datalakecmd

import (
	"github.com/spf13/cobra"

	"github.com/sei-protocol/sei-chain/sei-db/datalake/lakeops"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
)

// newPruneBelowCmd returns the prune-below command.
func newPruneBelowCmd(env environment) *cobra.Command {
	return &cobra.Command{
		Use:   "prune-below <bucket> <block>",
		Short: "Remove every block below <block> from every data type",
		Long: "Removes every block below <block> from the store of every data type; <block> is the lowest " +
			"block kept. A block above any store's highest is refused, since a store never prunes its " +
			"highest key. Nothing else may write the bucket's stores meanwhile. Interrupting is safe: " +
			"running the command again, or the store's next open, finishes the deletes.\n\n" +
			bucketArgUsage,
		Args: cobra.ExactArgs(2),
		RunE: env.runPruneBelow,
	}
}

// runPruneBelow runs the prune-below command.
func (env environment) runPruneBelow(cmd *cobra.Command, args []string) error {
	config, err := bucketConfig(cmd, args[0])
	if err != nil {
		return err
	}
	key, err := parseKey(args[1], "block")
	if err != nil {
		return err
	}
	var plans []lakeops.PrunePlan
	for _, dataType := range lakeops.DataTypesForRemoval() {
		plan, err := lakeops.PlanStorePrune(cmd.Context(), config, dataType.StoreName, key)
		if err != nil {
			return err
		}
		plans = append(plans, plan)
	}
	return env.prune(cmd, config, plans)
}

// newPruneBelowRawCmd returns the prune-below-raw command.
func newPruneBelowRawCmd(env environment) *cobra.Command {
	return &cobra.Command{
		Use:   "prune-below-raw <bucket> <store> <key>",
		Short: "Remove every key below <key> from one store",
		Long: "Removes every key below <key> from the store named <store>; <key> is the lowest key kept. A " +
			"key above the store's highest is refused, since a store never prunes its highest key. " +
			"Nothing else may write the store meanwhile. Interrupting is safe: running the command " +
			"again, or the store's next open, finishes the deletes.\n\n" + bucketArgUsage,
		Args: cobra.ExactArgs(3),
		RunE: env.runPruneBelowRaw,
	}
}

// runPruneBelowRaw runs the prune-below-raw command.
func (env environment) runPruneBelowRaw(cmd *cobra.Command, args []string) error {
	config, err := bucketConfig(cmd, args[0])
	if err != nil {
		return err
	}
	key, err := parseKey(args[2], "key")
	if err != nil {
		return err
	}
	plan, err := lakeops.PlanStorePrune(cmd.Context(), config, args[1], key)
	if err != nil {
		return err
	}
	return env.prune(cmd, config, []lakeops.PrunePlan{plan})
}

// prune prints plans, and once the user approves them, carries them out in order.
func (env environment) prune(cmd *cobra.Command, config cdkdatalake.DataLakeConfig, plans []lakeops.PrunePlan) error {
	var storeNames []string
	for _, plan := range plans {
		switch {
		case !plan.NonEmpty:
			printf(cmd.OutOrStdout(), "%s: nothing to prune; the store is empty\n", plan.StoreName)
		case !plan.RemovesAnything():
			printf(cmd.OutOrStdout(),
				"%s: nothing to prune; its first key is %d\n", plan.StoreName, plan.First)
		default:
			printf(cmd.OutOrStdout(), "%s: removes %s, keeps %s\n",
				plan.StoreName, keySpan(plan.First, plan.Key-1), keySpan(plan.Key, plan.Highest))
			storeNames = append(storeNames, plan.StoreName)
		}
	}
	if len(storeNames) == 0 {
		return nil
	}
	approved, err := env.confirmWrite(cmd, config, storeNames)
	if err != nil || !approved {
		return err
	}
	for _, plan := range plans {
		if !plan.RemovesAnything() {
			continue
		}
		progress := newProgressPrinter(cmd.ErrOrStderr(), plan.StoreName+": keys deleted")
		if err := lakeops.PruneStore(cmd.Context(), config, plan, progress); err != nil {
			return err
		}
		printf(cmd.ErrOrStderr(), "%s: pruned below %d\n", plan.StoreName, plan.Key)
	}
	return nil
}
