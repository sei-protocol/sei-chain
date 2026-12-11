// Package types declares the interfaces the Giga EVM executor reads and writes state through, and the EVM value
// types in their signatures.
package types

import (
	"context"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	"github.com/sei-protocol/sei-chain/sei-db/state_db/sc/flatkv/lthash"
)

// A callback function for getting the hash of each block.
type HashListener func(ctx context.Context, blockNum int64, hash *lthash.BlockHash) error

// StateDB is the top-level API the Giga EVM executor reads and writes state through.
type StateDB interface {

	// Ingest a RoadBlock's state changes.
	CommitStateChanges(roadHeight abevm.RoadHeight, changes *StateChangeSet) error

	// OpenView returns a read-only view of the latest committed RoadBlock. The caller must Close it.
	OpenView() StateView

	// OpenViewAt returns a read-only StateView for the given
	// committed RoadBlock height. The bool is false when no
	// view exists at that height. When true, the caller must Close the
	// returned view when done.
	OpenViewAt(roadHeight abevm.RoadHeight) (StateView, bool)

	// Register a callback function that gets called for each hash produced by the database. Will be called for
	// each block in order with no gaps. Returning an error from the listener bricks the DB and will eventually
	// crash the node.
	//
	// This method returns the most recent hash observed at the moment the listener is registered. If the
	// first hash the listener observes is for block N, the mostRecentHash returned will have been block N-1.
	// This may be useful at startup time to determine the initial hash of the database.
	RegisterHashListener(listener HashListener) (mostRecentHash lthash.BlockHash, err error)

	// Close releases everything this StateDB was built over, reporting every failure rather than
	// stopping at the first.
	Close() error
}
