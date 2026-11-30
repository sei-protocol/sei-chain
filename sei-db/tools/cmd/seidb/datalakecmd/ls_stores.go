package datalakecmd

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
)

// newLsStoresCmd returns the ls-stores command.
func newLsStoresCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "ls-stores <bucket>",
		Short: "List the stores in a bucket",
		Long: "Prints the name of every store in the bucket, one per line. A store that has never been " +
			"written is not listed.\n\n" + bucketArgUsage,
		Args: cobra.ExactArgs(1),
		RunE: runLsStores,
	}
}

// runLsStores runs the ls-stores command.
func runLsStores(cmd *cobra.Command, args []string) error {
	config, err := bucketConfig(cmd, args[0])
	if err != nil {
		return err
	}
	stores, err := cdkdatalake.ListStores(cmd.Context(), config)
	if err != nil {
		return fmt.Errorf("list the stores: %w", err)
	}
	for _, store := range stores {
		printf(cmd.OutOrStdout(), "%s\n", store)
	}
	return nil
}
