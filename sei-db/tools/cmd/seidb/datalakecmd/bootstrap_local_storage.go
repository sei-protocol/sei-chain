package datalakecmd

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/sei-protocol/sei-chain/sei-db/datalake/lakeops"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// newBootstrapLocalStorageCmd returns the bootstrap-local-storage command.
func newBootstrapLocalStorageCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "bootstrap-local-storage <bucket> <state-dir>",
		Short: "Write the data lake's data into the databases a node opens",
		Long: "Writes every data type from the data lake into the databases a node opens under <state-dir>, " +
			"the node's Autobahn persistent state dir (persistent_state_dir): blocks and AppQCs go to " +
			"its block DB. The block DB must be empty, unless --resume is given: the command then " +
			"continues from the block DB's last block, after checking that the block DB's last block and " +
			"AppQC match the data lake's. The node must be stopped.\n\n" + bucketArgUsage,
		Args: cobra.ExactArgs(2),
		RunE: runBootstrapLocalStorage,
	}
	addKeyRangeFlags(cmd, "block")
	cmd.Flags().Bool("resume", false, "Continue into a block DB that already holds blocks, from its last block")
	for _, dataType := range lakeops.DataTypes() {
		usage := "Do not write " + dataType.Name
		if dataType.Name == lakeops.BlocksTypeName {
			usage += ". AppQCs need their blocks, so this requires --skip-" + lakeops.AppQCsTypeName
		}
		cmd.Flags().Bool("skip-"+dataType.Name, false, usage)
	}
	return cmd
}

// runBootstrapLocalStorage runs the bootstrap-local-storage command.
func runBootstrapLocalStorage(cmd *cobra.Command, args []string) error {
	config, err := bucketConfig(cmd, args[0])
	if err != nil {
		return err
	}
	var options lakeops.BootstrapOptions
	if cmd.Flags().Changed("from") {
		from, err := cmd.Flags().GetUint64("from")
		if err != nil {
			return fmt.Errorf("read --from: %w", err)
		}
		options.From = utils.Some(from)
	}
	if cmd.Flags().Changed("to") {
		to, err := cmd.Flags().GetUint64("to")
		if err != nil {
			return fmt.Errorf("read --to: %w", err)
		}
		options.To = utils.Some(to)
	}
	if options.SkipBlocks, err = cmd.Flags().GetBool("skip-" + lakeops.BlocksTypeName); err != nil {
		return fmt.Errorf("read --skip-%s: %w", lakeops.BlocksTypeName, err)
	}
	if options.SkipAppQCs, err = cmd.Flags().GetBool("skip-" + lakeops.AppQCsTypeName); err != nil {
		return fmt.Errorf("read --skip-%s: %w", lakeops.AppQCsTypeName, err)
	}
	if options.Resume, err = cmd.Flags().GetBool("resume"); err != nil {
		return fmt.Errorf("read --resume: %w", err)
	}

	progress := newProgressPrinter(cmd.ErrOrStderr(), "blocks written")
	result, err := lakeops.BootstrapLocalStorage(cmd.Context(), config, args[1], options, progress)
	if err != nil {
		return err
	}
	blocks, wroteBlocks := result.Blocks.Get()
	appQCs, wroteAppQCs := result.AppQCs.Get()
	switch {
	case !wroteBlocks && !wroteAppQCs:
		printf(cmd.OutOrStdout(), "block DB %s: nothing to write\n", result.BlockDBPath)
	case !wroteAppQCs:
		printf(cmd.OutOrStdout(), "block DB %s: wrote blocks %s\n",
			result.BlockDBPath, keySpan(blocks.First, blocks.Last))
	case !wroteBlocks:
		printf(cmd.OutOrStdout(), "block DB %s: wrote AppQCs %s\n",
			result.BlockDBPath, keySpan(appQCs.First, appQCs.Last))
	default:
		printf(cmd.OutOrStdout(), "block DB %s: wrote blocks %s and AppQCs %s\n",
			result.BlockDBPath, keySpan(blocks.First, blocks.Last), keySpan(appQCs.First, appQCs.Last))
	}
	return nil
}
