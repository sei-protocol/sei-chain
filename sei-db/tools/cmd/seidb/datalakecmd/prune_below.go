package datalakecmd

import (
	"github.com/spf13/cobra"

	"github.com/sei-protocol/sei-chain/sei-db/datalake/lakeops"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake"
)

// newPruneBelowCmd returns the prune-below command.
func newPruneBelowCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "prune-below <bucket> <block>",
		Short: "Remove every block below <block> from every data type",
		Long: "Removes every block below <block> from the store of every data type; <block> is the lowest " +
			"block kept. A block above any store's highest is refused, since a store never prunes its " +
			"highest key. A batch's object is deleted only once every block of it is pruned. Nothing " +
			"else may write the bucket's stores meanwhile. Interrupting is safe: running the command " +
			"again finishes the deletes.\n\n" + bucketArgUsage,
		Args: cobra.ExactArgs(2),
		RunE: runPruneBelow,
	}
}

// runPruneBelow runs the prune-below command.
func runPruneBelow(cmd *cobra.Command, args []string) error {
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
	return prune(cmd, config, plans)
}

// newPruneBelowRawCmd returns the prune-below-raw command.
func newPruneBelowRawCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "prune-below-raw <bucket> <store> <key>",
		Short: "Remove every key below <key> from one store",
		Long: "Removes every key below <key> from the store named <store>; <key> is the lowest key kept. A " +
			"key above the store's highest is refused, since a store never prunes its highest key. A " +
			"batch's object is deleted only once every key of it is pruned. Nothing else may write the " +
			"store meanwhile. Interrupting is safe: running the command again finishes the deletes.\n\n" +
			bucketArgUsage,
		Args: cobra.ExactArgs(3),
		RunE: runPruneBelowRaw,
	}
}

// runPruneBelowRaw runs the prune-below-raw command.
func runPruneBelowRaw(cmd *cobra.Command, args []string) error {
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
	return prune(cmd, config, []lakeops.PrunePlan{plan})
}

// prune prints plans, and once the user approves them, carries them out in order.
func prune(cmd *cobra.Command, config seqlake.DataLakeConfig, plans []lakeops.PrunePlan) error {
	storeNames := make([]string, 0, len(plans))
	for _, plan := range plans {
		storeNames = append(storeNames, plan.StoreName)
		keys, nonEmpty := plan.Keys.Get()
		switch {
		case !nonEmpty:
			printf(cmd.OutOrStdout(), "%s: nothing to prune; the store is empty\n", plan.StoreName)
		case !plan.RemovesAnything():
			printf(cmd.OutOrStdout(),
				"%s: nothing to prune; its first key is %d\n", plan.StoreName, keys.First)
		default:
			printf(cmd.OutOrStdout(), "%s: removes %s, keeps %s\n",
				plan.StoreName, keySpan(keys.First, plan.Key-1), keySpan(plan.Key, keys.Last))
		}
	}
	approved, err := confirmWrite(cmd, config, storeNames)
	if err != nil || !approved {
		return err
	}
	for _, plan := range plans {
		progress := newProgressPrinter(cmd.ErrOrStderr(), plan.StoreName+": keys deleted")
		if err := lakeops.PruneStore(cmd.Context(), config, plan, progress); err != nil {
			return err
		}
		if plan.RemovesAnything() {
			printf(cmd.ErrOrStderr(), "%s: pruned below %d\n", plan.StoreName, plan.Key)
		}
	}
	return nil
}
