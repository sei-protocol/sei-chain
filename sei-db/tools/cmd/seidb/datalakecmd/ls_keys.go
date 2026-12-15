package datalakecmd

import (
	"bufio"
	"errors"
	"fmt"

	"github.com/sei-protocol/sei-chain/sei-db/common/threading"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"

	"github.com/spf13/cobra"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake"
)

// newLsKeysRawCmd returns the ls-keys-raw command.
func newLsKeysRawCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "ls-keys-raw <bucket> <store>",
		Short: "List the keys of one store",
		Long: "Prints every key of the store named <store>, one per line on stdout. When --limit stops the " +
			"listing early, stderr names the flag that continues it.\n\n" + bucketArgUsage,
		Args: cobra.ExactArgs(2),
		RunE: runLsKeysRaw,
	}
	addKeyRangeFlags(cmd, "key")
	cmd.Flags().Bool("descending", false, "List keys from highest to lowest")
	cmd.Flags().Uint64("limit", 0, "Stop after this many keys (default: no limit)")
	return cmd
}

// runLsKeysRaw runs the ls-keys-raw command.
func runLsKeysRaw(cmd *cobra.Command, args []string) (err error) {
	config, err := bucketConfig(cmd, args[0])
	if err != nil {
		return err
	}
	from, to, err := keyRangeFromFlags(cmd)
	if err != nil {
		return err
	}
	descending, err := cmd.Flags().GetBool("descending")
	if err != nil {
		return fmt.Errorf("read --descending: %w", err)
	}
	limit, err := cmd.Flags().GetUint64("limit")
	if err != nil {
		return fmt.Errorf("read --limit: %w", err)
	}
	limited := cmd.Flags().Changed("limit")
	if limited && limit == 0 {
		return errors.New("--limit must be at least 1")
	}

	storeName := args[1]
	lake, found, err := seqlake.OpenDataLakeReader(
		cmd.Context(), storeName, config, utils.None[threading.Pool]())
	if err != nil {
		return fmt.Errorf("open store %q: %w", storeName, err)
	}
	if !found {
		return fmt.Errorf("the bucket holds no store named %q", storeName)
	}
	defer func() { err = errors.Join(err, lake.Close()) }()

	// A store's keys run from its first key to its highest without a gap, so listing them reads no object.
	first, nonEmpty := lake.GetFirstKey()
	highest, _ := lake.GetHighestKey()
	low := max(from, first)
	high := min(to, highest)
	out := bufio.NewWriter(cmd.OutOrStdout())
	defer func() { err = errors.Join(err, out.Flush()) }()
	if !nonEmpty || low > high {
		printf(cmd.ErrOrStderr(), "listing complete\n")
		return nil
	}
	count := high - low + 1
	if limited && limit < count {
		count = limit
	}
	for i := uint64(0); i < count; i++ {
		key := low + i
		if descending {
			key = high - i
		}
		printf(out, "%d\n", key)
	}
	if count == high-low+1 {
		printf(cmd.ErrOrStderr(), "listing complete\n")
		return nil
	}
	if descending {
		printf(cmd.ErrOrStderr(), "more keys follow; continue with --to %d\n", high-count)
	} else {
		printf(cmd.ErrOrStderr(), "more keys follow; continue with --from %d\n", low+count)
	}
	return nil
}
