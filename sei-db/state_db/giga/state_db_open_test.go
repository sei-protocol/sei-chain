package giga

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/config"
	"github.com/sei-protocol/sei-chain/sei-db/controller"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/sc/flatkv"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/ss/undolog"
)

// assembleStateDB opens home's live state DB, state WAL and historical state DB, catches the live state DB up to the
// WAL, resumes the historical state DB on the live state DB's block unless the live state DB is empty, and assembles a
// StateDB over them.
func assembleStateDB(t *testing.T, home undoTestHome) *StateDB {
	t.Helper()
	liveStateDB, err := flatkv.OpenLiveStateDB(t.Context(), home.flatkv)
	require.NoError(t, err)
	wal, err := flatkv.OpenStateWAL(home.flatkv)
	require.NoError(t, err)
	checkpointer := controller.NewCheckpointScheduler(testCheckpointConfig)
	liveStateDB.SetCheckpointScheduler(checkpointer)
	require.NoError(t, flatkv.CatchUpToStateWAL(t.Context(), liveStateDB, wal))
	historicalStateDB, err := undolog.Open(home.ss.EVMDBDirectory, home.ss)
	require.NoError(t, err)
	if version := liveStateDB.Version(); version != 0 {
		require.NoError(t, historicalStateDB.Resume(version, liveStateDB.OpenView()))
	}
	return NewStateDB(
		liveStateDB, historicalStateDB, wal, checkpointer, newDiscardingBUDHasher(t), newEmptyDataLake(t))
}

// testCheckpointConfig is the snapshot schedule the stores in these tests open and roll back on.
var testCheckpointConfig = config.CheckpointConfig{BlockInterval: 1_000}
