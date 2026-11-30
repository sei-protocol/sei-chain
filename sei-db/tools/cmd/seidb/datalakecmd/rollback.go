package datalakecmd

import (
	"github.com/spf13/cobra"

	"github.com/sei-protocol/sei-chain/sei-db/datalake/lakeops"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
)

// newRollbackCmd returns the rollback command.
func newRollbackCmd(env environment) *cobra.Command {
	return &cobra.Command{
		Use:   "rollback <bucket> <block>",
		Short: "Remove every block above <block> from every data type",
		Long: "Rolls the store of every data type back to <block>: <block> is the highest block kept, and " +
			"every block above it is removed. Nothing else may write the bucket's stores meanwhile. " +
			"Interrupting is safe: running the command again, or the store's next open, finishes the " +
			"rollback.\n\n" + bucketArgUsage,
		Args: cobra.ExactArgs(2),
		RunE: env.runRollback,
	}
}

// runRollback runs the rollback command.
func (env environment) runRollback(cmd *cobra.Command, args []string) error {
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
	return env.rollBack(cmd, config, plans)
}

// newRollbackRawCmd returns the rollback-raw command.
func newRollbackRawCmd(env environment) *cobra.Command {
	return &cobra.Command{
		Use:   "rollback-raw <bucket> <store> <key>",
		Short: "Remove every key above <key> from one store",
		Long: "Rolls the store named <store> back to <key>: <key> is the highest key kept, and every key " +
			"above it is removed. Nothing else may write the store meanwhile. Interrupting is safe: " +
			"running the command again, or the store's next open, finishes the rollback.\n\n" +
			bucketArgUsage,
		Args: cobra.ExactArgs(3),
		RunE: env.runRollbackRaw,
	}
}

// runRollbackRaw runs the rollback-raw command.
func (env environment) runRollbackRaw(cmd *cobra.Command, args []string) error {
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
	return env.rollBack(cmd, config, []lakeops.RollbackPlan{plan})
}

// rollBack prints plans, and once the user approves them, carries them out in order.
func (env environment) rollBack(
	cmd *cobra.Command,
	config cdkdatalake.DataLakeConfig,
	plans []lakeops.RollbackPlan,
) error {
	var storeNames []string
	for _, plan := range plans {
		switch {
		case !plan.NonEmpty:
			printf(cmd.OutOrStdout(), "%s: nothing to roll back; the store is empty\n", plan.StoreName)
		case !plan.RemovesAnything():
			printf(cmd.OutOrStdout(), "%s: nothing to roll back; its highest key is %d\n",
				plan.StoreName, plan.Highest)
		case plan.EmptiesStore():
			printf(cmd.OutOrStdout(), "%s: removes %s, which empties the store\n",
				plan.StoreName, keySpan(plan.First, plan.Highest))
			storeNames = append(storeNames, plan.StoreName)
		default:
			printf(cmd.OutOrStdout(), "%s: removes %s, keeps %s\n",
				plan.StoreName, keySpan(plan.Key+1, plan.Highest), keySpan(plan.First, plan.Key))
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
		printf(cmd.ErrOrStderr(), "%s: rolling back to %d\n", plan.StoreName, plan.Key)
		if err := lakeops.RollBackStore(cmd.Context(), config, plan); err != nil {
			return err
		}
		printf(cmd.ErrOrStderr(), "%s: rolled back to %d\n", plan.StoreName, plan.Key)
	}
	return nil
}
