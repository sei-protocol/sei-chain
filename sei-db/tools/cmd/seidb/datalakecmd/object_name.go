package datalakecmd

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/sei-protocol/sei-chain/sei-db/db_engine/cdkdatalake"
)

// newObjectNameToKeyCmd returns the object-name-to-key command.
func newObjectNameToKeyCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "object-name-to-key <object-name>...",
		Short: "Translate object names in a bucket to the keys they hold",
		Long: "Prints the key each object name holds, one per line. A name may be a bare object name or a " +
			"full path such as s3://bucket/blocks/18446744073708017385. For tooling that reads a bucket " +
			"directly.",
		Args: cobra.MinimumNArgs(1),
		RunE: runObjectNameToKey,
	}
}

// runObjectNameToKey runs the object-name-to-key command.
func runObjectNameToKey(cmd *cobra.Command, args []string) error {
	for _, arg := range args {
		name := arg[strings.LastIndex(arg, "/")+1:]
		key, err := cdkdatalake.ParseObjectName(name)
		if err != nil {
			return fmt.Errorf("%q is not the name of an object holding a key: %w", arg, err)
		}
		printf(cmd.OutOrStdout(), "%d\n", key)
	}
	return nil
}

// newKeyToObjectNameCmd returns the key-to-object-name command.
func newKeyToObjectNameCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "key-to-object-name <key>...",
		Short: "Translate keys to the names of the objects holding them in a bucket",
		Long: "Prints the name, within its store, of the object holding each key, one per line. For tooling " +
			"that reads a bucket directly.",
		Args: cobra.MinimumNArgs(1),
		RunE: runKeyToObjectName,
	}
}

// runKeyToObjectName runs the key-to-object-name command.
func runKeyToObjectName(cmd *cobra.Command, args []string) error {
	for _, arg := range args {
		key, err := parseKey(arg, "key")
		if err != nil {
			return err
		}
		printf(cmd.OutOrStdout(), "%s\n", cdkdatalake.ObjectName(key))
	}
	return nil
}
