package datalakecmd

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/sei-protocol/sei-chain/sei-db/datalake/lakeops"
)

// newUploadFromLocalStorageCmd returns the upload-from-local-storage command.
func newUploadFromLocalStorageCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "upload-from-local-storage <bucket> <state-dir>",
		Short: "Upload what a node's databases hold that the data lake lacks",
		Long: "Uploads every data type the databases under <state-dir>, the node's Autobahn persistent state " +
			"dir (persistent_state_dir), hold above the data lake's highest block, as the node does when " +
			"it starts. It only adds above the data lake's top, and refuses when the node no longer " +
			"holds the blocks just above it. It first finishes any interrupted rollback or prune of each " +
			"store, even when it uploads nothing. The node must be stopped, and nothing else may write " +
			"the bucket's stores meanwhile.\n\n" + bucketArgUsage,
		Args: cobra.ExactArgs(2),
		RunE: runUploadFromLocalStorage,
	}
}

// runUploadFromLocalStorage runs the upload-from-local-storage command.
func runUploadFromLocalStorage(cmd *cobra.Command, args []string) error {
	config, err := bucketConfig(cmd, args[0])
	if err != nil {
		return err
	}
	plan, err := lakeops.PlanLocalStorageUpload(cmd.Context(), config, args[1])
	if err != nil {
		return err
	}
	if len(plan.Stores) == 0 {
		printf(cmd.OutOrStdout(), "the block DB at %s is empty; nothing to upload\n", plan.BlockDBPath)
	}
	for _, upload := range plan.Stores {
		lakeEnd := "is empty"
		if highest, ok := upload.DataLakeHighest.Get(); ok {
			lakeEnd = fmt.Sprintf("ends at %d", highest)
		}
		if !upload.UploadsAnything() {
			printf(cmd.OutOrStdout(),
				"%s: nothing to upload; the data lake %s\n", upload.StoreName, lakeEnd)
			continue
		}
		printf(cmd.OutOrStdout(), "%s: the data lake %s, the node holds %s, uploads %s\n",
			upload.StoreName, lakeEnd, keySpan(upload.NodeFirst, upload.NodeNext-1),
			keySpan(upload.UploadFrom, upload.NodeNext-1))
	}
	// The upload opens the store of every data type, whatever the block DB holds.
	dataTypes := lakeops.DataTypes()
	storeNames := make([]string, 0, len(dataTypes))
	for _, dataType := range dataTypes {
		storeNames = append(storeNames, dataType.StoreName)
	}
	approved, err := confirmWrite(cmd, config, storeNames)
	if err != nil || !approved {
		return err
	}
	progress := newProgressPrinter(cmd.ErrOrStderr(), "blocks uploaded")
	if err := lakeops.UploadLocalStorage(cmd.Context(), config, plan, progress); err != nil {
		return err
	}
	printf(cmd.ErrOrStderr(), "upload complete\n")
	return nil
}
