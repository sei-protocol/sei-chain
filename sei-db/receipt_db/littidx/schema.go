package littidx

import (
	"fmt"

	errorutils "github.com/sei-protocol/sei-chain/sei-db/common/errors"
	dbtypes "github.com/sei-protocol/sei-chain/sei-db/db_engine/types"
)

// receiptSchemaVersion is the version of the format this package writes the store's keys and values in.
const receiptSchemaVersion byte = 1

// receiptSchemaVersionKey holds the store's receiptSchemaVersion as a single byte.
var receiptSchemaVersionKey = []byte("m:schema")

// checkSchemaVersion returns an error unless index belongs to a store written in receiptSchemaVersion or to one never
// written. It reports whether index records a version, which a store never written does not.
func checkSchemaVersion(index dbtypes.KeyValueDB) (recorded bool, err error) {
	val, err := index.Get(receiptSchemaVersionKey)
	switch {
	case errorutils.IsNotFound(err):
		_, written, err := readMetaOffline(index, receiptLatestVersionKey)
		if err != nil {
			return false, err
		}
		if written {
			return false, fmt.Errorf("receipt store records no schema version, so it predates version %d "+
				"and must be rebuilt", receiptSchemaVersion)
		}
		return false, nil
	case err != nil:
		return false, fmt.Errorf("failed to read receipt store schema version: %w", err)
	case len(val) != 1 || val[0] != receiptSchemaVersion:
		return false, fmt.Errorf("receipt store schema version is %x, want %d; the store must be rebuilt",
			val, receiptSchemaVersion)
	}
	return true, nil
}

// initSchemaVersion checks index's schema version, recording receiptSchemaVersion in a store never written.
func initSchemaVersion(index dbtypes.KeyValueDB) error {
	recorded, err := checkSchemaVersion(index)
	if err != nil {
		return fmt.Errorf("failed to check receipt store schema version: %w", err)
	}
	if recorded {
		return nil
	}
	err = index.Set(receiptSchemaVersionKey, []byte{receiptSchemaVersion}, dbtypes.WriteOptions{Sync: true})
	if err != nil {
		return fmt.Errorf("failed to record receipt store schema version: %w", err)
	}
	return nil
}
