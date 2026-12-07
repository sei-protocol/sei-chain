package datalakecmd

import (
	"fmt"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/sei-protocol/sei-chain/sei-db/datalake/lakeops"
)

// newShowRangeCmd returns the show-range command.
func newShowRangeCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "show-range <bucket>",
		Short: "Show the first and last block of every data type",
		Long: "Shows the first and last block of every data type a node uploads, as each store's metadata " +
			"records them, and the blocks every type holds.\n\n" + bucketArgUsage,
		Args: cobra.ExactArgs(1),
		RunE: runShowRange,
	}
}

// runShowRange runs the show-range command.
func runShowRange(cmd *cobra.Command, args []string) error {
	config, err := bucketConfig(cmd, args[0])
	if err != nil {
		return err
	}
	dataTypes := lakeops.DataTypes()
	ranges := make([]lakeops.StoreRange, 0, len(dataTypes))
	table := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	printf(table, "TYPE\tFIRST\tLAST\n")
	for _, dataType := range dataTypes {
		storeRange, err := lakeops.ReadStoreRange(cmd.Context(), config, dataType.StoreName)
		if err != nil {
			return err
		}
		ranges = append(ranges, storeRange)
		keys, nonEmpty := storeRange.Keys.Get()
		switch {
		case !storeRange.Found:
			printf(table, "%s\tno store\n", dataType.Name)
		case !nonEmpty:
			printf(table, "%s\tempty\n", dataType.Name)
		default:
			printf(table, "%s\t%d\t%d\n", dataType.Name, keys.First, keys.Last)
		}
	}
	if err := table.Flush(); err != nil {
		return fmt.Errorf("write the table: %w", err)
	}

	if first, last, ok := lakeops.CommonRange(ranges); ok {
		printf(cmd.OutOrStdout(), "\nevery type holds blocks %d..%d\n", first, last)
	} else {
		printf(cmd.OutOrStdout(), "\nno block is held by every type\n")
	}
	return nil
}

// newShowRangeRawCmd returns the show-range-raw command.
func newShowRangeRawCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "show-range-raw <bucket> <store>",
		Short: "Show the first and last key of one store",
		Long: "Shows the first and last key of the store named <store>, as its metadata records them, and " +
			"whether it allows gaps between its keys.\n\n" + bucketArgUsage,
		Args: cobra.ExactArgs(2),
		RunE: runShowRangeRaw,
	}
}

// runShowRangeRaw runs the show-range-raw command.
func runShowRangeRaw(cmd *cobra.Command, args []string) error {
	config, err := bucketConfig(cmd, args[0])
	if err != nil {
		return err
	}
	storeName := args[1]
	storeRange, err := lakeops.ReadStoreRange(cmd.Context(), config, storeName)
	if err != nil {
		return err
	}
	if !storeRange.Found {
		return fmt.Errorf("the bucket holds no store named %q", storeName)
	}

	gapsAllowed := "no"
	if storeRange.GapsAllowed {
		gapsAllowed = "yes"
	}
	table := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	printf(table, "store\t%s\n", storeName)
	printf(table, "allows gaps\t%s\n", gapsAllowed)
	if keys, ok := storeRange.Keys.Get(); ok {
		printf(table, "first\t%d\n", keys.First)
		printf(table, "last\t%d\n", keys.Last)
	} else {
		printf(table, "keys\tnone; the store is empty\n")
	}
	if err := table.Flush(); err != nil {
		return fmt.Errorf("write the table: %w", err)
	}
	return nil
}
