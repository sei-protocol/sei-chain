package datalakecmd

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/seqlake"
)

// newObjectNameToKeyCmd returns the object-name-to-key command.
func newObjectNameToKeyCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "object-name-to-key <object-name>...",
		Short: "Translate object names in a bucket to the keys they hold",
		Long: "Prints the keys each object name holds, one object per line: its key, or its first and last " +
			"keys joined by \"..\". A name may be a bare object name or a full path such as " +
			"s3://bucket/blocks/00000000000000000100-00000000000000000227. For tooling that reads a " +
			"bucket directly.",
		Args: cobra.MinimumNArgs(1),
		RunE: runObjectNameToKey,
	}
}

// runObjectNameToKey runs the object-name-to-key command.
func runObjectNameToKey(cmd *cobra.Command, args []string) error {
	for _, arg := range args {
		name := arg[strings.LastIndex(arg, "/")+1:]
		first, last, err := seqlake.ParseObjectName(name)
		if err != nil {
			return fmt.Errorf("%q is not the name of an object holding keys: %w", arg, err)
		}
		printf(cmd.OutOrStdout(), "%s\n", keySpan(first, last))
	}
	return nil
}

// newKeyToObjectNameCmd returns the key-to-object-name command.
func newKeyToObjectNameCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "key-to-object-name <bucket> <store> <key>...",
		Short: "Translate keys to the names of the objects holding them in a bucket",
		Long: "Prints the name, within the store named <store>, of the object holding each key, one per " +
			"line. The name depends on the store's batch size history, which the command reads from the " +
			"store's metadata. For tooling that reads a bucket directly.\n\n" + bucketArgUsage,
		Args: cobra.MinimumNArgs(3),
		RunE: runKeyToObjectName,
	}
}

// runKeyToObjectName runs the key-to-object-name command.
func runKeyToObjectName(cmd *cobra.Command, args []string) error {
	config, err := bucketConfig(cmd, args[0])
	if err != nil {
		return err
	}
	storeName := args[1]
	history, found, err := seqlake.ReadBatchHistory(cmd.Context(), storeName, config)
	if err != nil {
		return fmt.Errorf("read the batch history of store %q: %w", storeName, err)
	}
	if !found {
		return fmt.Errorf("the bucket holds no store named %q", storeName)
	}
	for _, arg := range args[2:] {
		key, err := parseKey(arg, "key")
		if err != nil {
			return err
		}
		first, last, ok := history.BatchOf(key)
		if !ok {
			return fmt.Errorf("store %q has recorded no batch holding key %d", storeName, key)
		}
		printf(cmd.OutOrStdout(), "%s\n", seqlake.BatchObjectName(first, last))
	}
	return nil
}
