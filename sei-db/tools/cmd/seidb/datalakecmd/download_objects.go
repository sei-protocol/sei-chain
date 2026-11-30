package datalakecmd

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/sei-protocol/sei-chain/sei-db/datalake/lakeops"
)

// newDownloadObjectsCmd returns the download-objects command.
func newDownloadObjectsCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "download-objects <bucket> <out-dir>",
		Short: "Download the objects of every data type to a directory",
		Long: "Writes the object of every block of every data type, byte for byte, to " +
			"<out-dir>/<store>/<block>. A file that already exists is skipped, so running the command " +
			"again resumes it. The directory can be uploaded to a bucket with upload-objects.\n\n" +
			bucketArgUsage,
		Args: cobra.ExactArgs(2),
		RunE: runDownloadObjects,
	}
	addKeyRangeFlags(cmd, "block")
	cmd.Flags().Uint64("block", 0, "Download only this block of every data type")
	return cmd
}

// runDownloadObjects runs the download-objects command.
func runDownloadObjects(cmd *cobra.Command, args []string) error {
	config, err := bucketConfig(cmd, args[0])
	if err != nil {
		return err
	}
	from, to, single, err := downloadRangeFromFlags(cmd, "block")
	if err != nil {
		return err
	}

	var lacking []string
	for _, dataType := range lakeops.DataTypes() {
		progress := newProgressPrinter(cmd.ErrOrStderr(), dataType.StoreName+": objects downloaded")
		result, err := lakeops.DownloadStoreObjects(
			cmd.Context(), config, dataType.StoreName, args[1], from, to, progress)
		if err != nil {
			return err
		}
		printf(cmd.ErrOrStderr(), "%s: %d downloaded, %d skipped\n",
			dataType.Name, result.Downloaded, result.Skipped)
		if single && result.Downloaded+result.Skipped == 0 {
			lacking = append(lacking, dataType.Name)
		}
	}
	if len(lacking) > 0 {
		return fmt.Errorf("block %d is missing from %s", from, strings.Join(lacking, ", "))
	}
	return nil
}

// newDownloadObjectsRawCmd returns the download-objects-raw command.
func newDownloadObjectsRawCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "download-objects-raw <bucket> <store> <out-dir>",
		Short: "Download the objects of one store to a directory",
		Long: "Writes the object of every key of the store named <store>, byte for byte, to " +
			"<out-dir>/<store>/<key>. A file that already exists is skipped, so running the command " +
			"again resumes it. The directory can be uploaded to a bucket with upload-objects-raw.\n\n" +
			bucketArgUsage,
		Args: cobra.ExactArgs(3),
		RunE: runDownloadObjectsRaw,
	}
	addKeyRangeFlags(cmd, "key")
	cmd.Flags().Uint64("key", 0, "Download only this key")
	return cmd
}

// runDownloadObjectsRaw runs the download-objects-raw command.
func runDownloadObjectsRaw(cmd *cobra.Command, args []string) error {
	config, err := bucketConfig(cmd, args[0])
	if err != nil {
		return err
	}
	from, to, single, err := downloadRangeFromFlags(cmd, "key")
	if err != nil {
		return err
	}
	storeName := args[1]
	progress := newProgressPrinter(cmd.ErrOrStderr(), storeName+": objects downloaded")
	result, err := lakeops.DownloadStoreObjects(cmd.Context(), config, storeName, args[2], from, to, progress)
	if err != nil {
		return err
	}
	printf(cmd.ErrOrStderr(), "%s: %d downloaded, %d skipped\n", storeName, result.Downloaded, result.Skipped)
	if single && result.Downloaded+result.Skipped == 0 {
		return fmt.Errorf("store %q has no key %d", storeName, from)
	}
	return nil
}

// downloadRangeFromFlags returns the keys to download: the one named by the flag singleFlag when it is given, and
// otherwise the keys --from and --to bound.
func downloadRangeFromFlags(
	cmd *cobra.Command,
	singleFlag string,
) (
	from uint64,
	to uint64,
	// True if the keys are the one singleFlag names.
	single bool,
	err error,
) {
	if !cmd.Flags().Changed(singleFlag) {
		from, to, err = keyRangeFromFlags(cmd)
		return from, to, false, err
	}
	if cmd.Flags().Changed("from") || cmd.Flags().Changed("to") {
		return 0, 0, false, fmt.Errorf("--%s cannot be combined with --from or --to", singleFlag)
	}
	key, err := cmd.Flags().GetUint64(singleFlag)
	if err != nil {
		return 0, 0, false, fmt.Errorf("read --%s: %w", singleFlag, err)
	}
	return key, key, true, nil
}
