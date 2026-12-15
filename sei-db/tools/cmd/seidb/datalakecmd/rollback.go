package datalakecmd

import (
	"github.com/spf13/cobra"

	"github.com/sei-protocol/sei-chain/sei-db/datalake/lakeops"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake"
)

// newRollbackCmd returns the rollback command.
func newRollbackCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "rollback <bucket> <block>",
		Short: "Remove every block above <block> from every data type",
		Long: "Rolls the store of every data type back to <block>, for writing different blocks after a " +
			"fork: every block from the start of the batch holding <block>+1 up is removed, so blocks of " +
			"the batch holding <block> may go too. It deletes durable blocks, so a concurrent reader of " +
			"the stores may fail. Nothing else may write the bucket's stores meanwhile. Interrupting is " +
			"safe: running the command again, or the store's next open, finishes the rollback.\n\n" +
			bucketArgUsage,
		Args: cobra.ExactArgs(2),
		RunE: runRollback,
	}
}

// runRollback runs the rollback command.
func runRollback(cmd *cobra.Command, args []string) error {
	config, err := bucketConfig(cmd, args[0])
	if err != nil {
		return err
	}
	key, err := parseKey(args[1], "block")
	if err != nil {
		return err
	}
	var plans []lakeops.RollbackPlan
	for _, dataType := range lakeops.DataTypesForRemoval() {
		plan, err := lakeops.PlanStoreRollback(cmd.Context(), config, dataType.StoreName, key)
		if err != nil {
			return err
		}
		plans = append(plans, plan)
	}
	return rollBack(cmd, config, plans)
}

// newRollbackRawCmd returns the rollback-raw command.
func newRollbackRawCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "rollback-raw <bucket> <store> <key>",
		Short: "Remove every key above <key> from one store",
		Long: "Rolls the store named <store> back to <key>, for writing different keys after a fork: every " +
			"key from the start of the batch holding <key>+1 up is removed, so keys of the batch holding " +
			"<key> may go too. It deletes durable keys, so a concurrent reader of the store may fail. " +
			"Nothing else may write the store meanwhile. Interrupting is safe: running the command " +
			"again, or the store's next open, finishes the rollback.\n\n" + bucketArgUsage,
		Args: cobra.ExactArgs(3),
		RunE: runRollbackRaw,
	}
}

// runRollbackRaw runs the rollback-raw command.
func runRollbackRaw(cmd *cobra.Command, args []string) error {
	config, err := bucketConfig(cmd, args[0])
	if err != nil {
		return err
	}
	key, err := parseKey(args[2], "key")
	if err != nil {
		return err
	}
	plan, err := lakeops.PlanStoreRollback(cmd.Context(), config, args[1], key)
	if err != nil {
		return err
	}
	return rollBack(cmd, config, []lakeops.RollbackPlan{plan})
}

// rollBack prints plans, and once the user approves them, carries them out in order.
func rollBack(
	cmd *cobra.Command,
	config seqlake.DataLakeConfig,
	plans []lakeops.RollbackPlan,
) error {
	storeNames := make([]string, 0, len(plans))
	for _, plan := range plans {
		storeNames = append(storeNames, plan.StoreName)
		keys, nonEmpty := plan.Keys.Get()
		switch {
		case !nonEmpty:
			printf(cmd.OutOrStdout(), "%s: nothing to roll back; the store is empty\n", plan.StoreName)
		case !plan.RemovesAnything():
			printf(cmd.OutOrStdout(), "%s: nothing to roll back; its highest key is %d\n",
				plan.StoreName, keys.Last)
		case plan.EmptiesStore():
			printf(cmd.OutOrStdout(), "%s: removes %s, which empties the store\n",
				plan.StoreName, keySpan(keys.First, keys.Last))
		default:
			removed := keySpan(plan.FirstRemoved, keys.Last)
			kept := keySpan(keys.First, plan.FirstRemoved-1)
			printf(cmd.OutOrStdout(), "%s: removes %s, keeps %s\n", plan.StoreName, removed, kept)
		}
	}
	approved, err := confirmWrite(cmd, config, storeNames)
	if err != nil || !approved {
		return err
	}
	for _, plan := range plans {
		if plan.RemovesAnything() {
			printf(cmd.ErrOrStderr(), "%s: rolling back below %d\n", plan.StoreName, plan.FirstRemoved)
		}
		if err := lakeops.RollBackStore(cmd.Context(), config, plan); err != nil {
			return err
		}
		if plan.RemovesAnything() {
			printf(cmd.ErrOrStderr(), "%s: rolled back below %d\n", plan.StoreName, plan.FirstRemoved)
		}
	}
	return nil
}
