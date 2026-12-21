package datalakecmd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/sei-protocol/sei-chain/sei-db/datalake/lakeops"
	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// newUploadObjectsCmd returns the upload-objects command.
func newUploadObjectsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "upload-objects <bucket> <in-dir>",
		Short: "Upload a directory written by download-objects to every data type's store",
		Long: "Uploads the files <in-dir>/<store>/<block> that download-objects writes, through each store's " +
			"own writer, so every store keeps its own metadata. A store only grows upward: blocks it " +
			"already holds are skipped, so running the command again resumes it. Data types upload one " +
			"at a time, each after the types it depends on. It first finishes any interrupted " +
			"rollback or prune of each store, even when it uploads nothing. Nothing else may write the " +
			"bucket's stores meanwhile.\n\n" + bucketArgUsage,
		Args: cobra.ExactArgs(2),
		RunE: runUploadObjects,
	}
	addKeyRangeFlags(cmd, "block")
	return cmd
}

// runUploadObjects runs the upload-objects command.
func runUploadObjects(cmd *cobra.Command, args []string) error {
	config, err := bucketConfig(cmd, args[0])
	if err != nil {
		return err
	}
	inDir := args[1]
	from, to, err := keyRangeFromFlags(cmd)
	if err != nil {
		return err
	}

	var plans []lakeops.UploadPlan
	for _, dataType := range lakeops.DataTypes() {
		if _, err := os.Stat(filepath.Join(inDir, dataType.StoreName)); errors.Is(err, os.ErrNotExist) {
			printf(cmd.OutOrStdout(), "%s: no directory in %s, skipped\n", dataType.Name, inDir)
			continue
		}
		plan, err := lakeops.PlanStoreUpload(
			cmd.Context(), config, dataType.StoreName, inDir, from, to, utils.Some(dataType.GapsAllowed))
		if err != nil {
			return err
		}
		plans = append(plans, plan)
	}
	if len(plans) == 0 {
		return fmt.Errorf("%s holds a directory for no data type", inDir)
	}
	return upload(cmd, config, plans)
}

// newUploadObjectsRawCmd returns the upload-objects-raw command.
func newUploadObjectsRawCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "upload-objects-raw <bucket> <store> <in-dir>",
		Short: "Upload a directory written by download-objects-raw to one store",
		Long: "Uploads the files <in-dir>/<store>/<key> that download-objects-raw writes to the store named " +
			"<store>, through the store's own writer, so the store keeps its own metadata. A store only " +
			"grows upward: keys it already holds are skipped, so running the command again resumes it. " +
			"It first finishes any interrupted rollback or prune of the store, even when it uploads " +
			"nothing. Nothing else may write the store meanwhile.\n\n" + bucketArgUsage,
		Args: cobra.ExactArgs(3),
		RunE: runUploadObjectsRaw,
	}
	addKeyRangeFlags(cmd, "key")
	cmd.Flags().Bool("allow-gaps", false,
		"Create the store allowing gaps between its keys. An existing store keeps its own setting.")
	return cmd
}

// runUploadObjectsRaw runs the upload-objects-raw command.
func runUploadObjectsRaw(cmd *cobra.Command, args []string) error {
	config, err := bucketConfig(cmd, args[0])
	if err != nil {
		return err
	}
	from, to, err := keyRangeFromFlags(cmd)
	if err != nil {
		return err
	}
	gapsAllowed := utils.None[bool]()
	if cmd.Flags().Changed("allow-gaps") {
		allowGaps, err := cmd.Flags().GetBool("allow-gaps")
		if err != nil {
			return fmt.Errorf("read --allow-gaps: %w", err)
		}
		gapsAllowed = utils.Some(allowGaps)
	}
	plan, err := lakeops.PlanStoreUpload(cmd.Context(), config, args[1], args[2], from, to, gapsAllowed)
	if err != nil {
		return err
	}
	return upload(cmd, config, []lakeops.UploadPlan{plan})
}

// upload prints plans, and once the user approves them, carries them out in order.
func upload(cmd *cobra.Command, config cdkdatalake.DataLakeConfig, plans []lakeops.UploadPlan) error {
	storeNames := make([]string, 0, len(plans))
	for _, plan := range plans {
		storeNames = append(storeNames, plan.StoreName)
		if len(plan.Keys) == 0 {
			printf(cmd.OutOrStdout(), "%s: nothing to upload; %s the store already holds\n",
				plan.StoreName, plural(plan.Skipped, "key"))
			continue
		}
		printf(cmd.OutOrStdout(), "%s: uploads %s from %s, skipping %s the store already holds\n",
			plan.StoreName, plural(uint64(len(plan.Keys)), "key"),
			keySpan(plan.Keys[0], plan.Keys[len(plan.Keys)-1]), plural(plan.Skipped, "key"))
	}
	approved, err := confirmWrite(cmd, config, storeNames)
	if err != nil || !approved {
		return err
	}
	for _, plan := range plans {
		progress := newProgressPrinter(cmd.ErrOrStderr(), plan.StoreName+": keys uploaded")
		if err := lakeops.UploadStore(cmd.Context(), config, plan, progress); err != nil {
			return err
		}
		printf(cmd.ErrOrStderr(), "%s: %d uploaded, %d skipped\n", plan.StoreName, len(plan.Keys), plan.Skipped)
	}
	return nil
}
