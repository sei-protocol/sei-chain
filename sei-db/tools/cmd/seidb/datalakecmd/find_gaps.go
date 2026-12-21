package datalakecmd

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/sei-protocol/sei-chain/sei-db/datalake/lakeops"
)

// newFindGapsCmd returns the find-gaps command.
func newFindGapsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "find-gaps <bucket>",
		Short: "Find the blocks of every data type whose objects are missing",
		Long: "Checks that the object of every block each data type's metadata records exists in the bucket, " +
			"without downloading it. A missing object is data loss, and the command then exits 1.\n\n" +
			bucketArgUsage,
		Args: cobra.ExactArgs(1),
		RunE: runFindGaps,
	}
	addKeyRangeFlags(cmd, "block")
	cmd.Flags().Uint64("max-runs", 100, "Most runs of missing blocks to list per data type")
	return cmd
}

// runFindGaps runs the find-gaps command.
func runFindGaps(cmd *cobra.Command, args []string) error {
	config, err := bucketConfig(cmd, args[0])
	if err != nil {
		return err
	}
	from, to, err := keyRangeFromFlags(cmd)
	if err != nil {
		return err
	}
	maxRuns, err := cmd.Flags().GetUint64("max-runs")
	if err != nil {
		return fmt.Errorf("read --max-runs: %w", err)
	}

	var lossy []string
	for _, dataType := range lakeops.DataTypes() {
		progress := newProgressPrinter(cmd.ErrOrStderr(), dataType.StoreName+": keys checked")
		report, err := lakeops.FindStoreGaps(
			cmd.Context(), config, dataType.StoreName, from, to, maxRuns, progress)
		if err != nil {
			return err
		}
		printf(cmd.OutOrStdout(), "%s:\n", dataType.Name)
		printGapReport(cmd, dataType.StoreName, "  ", report)
		if report.MissingCount > 0 {
			lossy = append(lossy, dataType.Name)
		}
	}
	if len(lossy) > 0 {
		return fmt.Errorf("data loss: objects are missing from %s", strings.Join(lossy, ", "))
	}
	return nil
}

// newFindGapsRawCmd returns the find-gaps-raw command.
func newFindGapsRawCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "find-gaps-raw <bucket> <store>",
		Short: "Find the keys of one store whose objects are missing",
		Long: "Checks that the object of every key the metadata of the store named <store> records exists in " +
			"the bucket, without downloading it. A missing object is data loss, and the command then " +
			"exits 1. A store that allows gaps is not checked.\n\n" + bucketArgUsage,
		Args: cobra.ExactArgs(2),
		RunE: runFindGapsRaw,
	}
	addKeyRangeFlags(cmd, "key")
	cmd.Flags().Uint64("max-runs", 100, "Most runs of missing keys to list")
	return cmd
}

// runFindGapsRaw runs the find-gaps-raw command.
func runFindGapsRaw(cmd *cobra.Command, args []string) error {
	config, err := bucketConfig(cmd, args[0])
	if err != nil {
		return err
	}
	from, to, err := keyRangeFromFlags(cmd)
	if err != nil {
		return err
	}
	maxRuns, err := cmd.Flags().GetUint64("max-runs")
	if err != nil {
		return fmt.Errorf("read --max-runs: %w", err)
	}
	storeName := args[1]
	progress := newProgressPrinter(cmd.ErrOrStderr(), storeName+": keys checked")
	report, err := lakeops.FindStoreGaps(cmd.Context(), config, storeName, from, to, maxRuns, progress)
	if err != nil {
		return err
	}
	printf(cmd.OutOrStdout(), "store %s:\n", storeName)
	printGapReport(cmd, storeName, "  ", report)
	if report.MissingCount > 0 {
		return fmt.Errorf("data loss: store %q is missing %s", storeName, plural(report.MissingCount, "object"))
	}
	return nil
}

// printGapReport prints report, about the store named storeName, to stdout, each line starting with indent, and
// warns on stderr if the store was not checked.
func printGapReport(cmd *cobra.Command, storeName string, indent string, report lakeops.GapReport) {
	out := cmd.OutOrStdout()
	if report.GapsAllowed {
		printf(cmd.ErrOrStderr(), "warning: store %q allows gaps between its keys, so gaps do not apply to "+
			"it\n", storeName)
		printf(out, "%snot checked: the store allows gaps\n", indent)
		return
	}
	checked, ok := report.Checked.Get()
	if !ok {
		printf(out, "%sno keys in the range\n", indent)
		return
	}
	printf(out, "%schecked keys %s\n", indent, keySpan(checked.First, checked.Last))
	if report.RunCount == 0 {
		printf(out, "%sno missing keys\n", indent)
		return
	}
	printf(out, "%smissing keys (data loss): %s, %s\n",
		indent, plural(report.RunCount, "run"), plural(report.MissingCount, "key"))
	for _, run := range report.Runs {
		printf(out, "%s  %s (%s)\n", indent, keySpan(run.First, run.Last), plural(run.Last-run.First+1, "key"))
	}
	if unlisted := report.RunCount - uint64(len(report.Runs)); unlisted > 0 {
		printf(out, "%s%d more %s not shown; continue with --from %d\n",
			indent, unlisted, pluralNoun(unlisted, "run"), report.FirstUnlistedRun)
	}
}
