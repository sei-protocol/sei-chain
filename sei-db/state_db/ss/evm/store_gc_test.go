package evm

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/common/utils"
	dbconfig "github.com/sei-protocol/sei-chain/sei-db/config"
	"github.com/sei-protocol/sei-chain/sei-db/controller"
	"github.com/sei-protocol/sei-chain/sei-db/proto"
)

// openPrunableTestStore opens a store with ExternalPruning set and its snapshot manager started.
func openPrunableTestStore(t *testing.T) *EVMStateStore {
	t.Helper()
	cfg := testConfig()
	cfg.ExternalPruning = true

	store, err := NewEVMStateStore(t.TempDir(), cfg)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	require.NoError(t, store.StartSnapshots(utils.GetStateStoreSnapshotsSiblingPath(store.Dir()), cfg, nil))
	return store
}

// evmChangeset returns a changeset holding one account key, which routes to this store in either
// sub-DB mode.
func evmChangeset() []*proto.NamedChangeSet {
	key := append([]byte{0x0a}, make([]byte, 20)...)
	return []*proto.NamedChangeSet{{
		Name:      EVMStoreKey,
		Changeset: proto.ChangeSet{Pairs: []*proto.KVPair{{Key: key, Value: []byte{0x01}}}},
	}}
}

// applyVersion writes one key at version so the store has a head to measure against.
func applyVersion(t *testing.T, store *EVMStateStore, version int64) {
	t.Helper()
	require.NoError(t, store.ApplyChangesetSync(version, evmChangeset()))
}

// A store checkpointing on a schedule publishes the snapshot the schedule asked for.
func TestScheduledSnapshotIsPublished(t *testing.T) {
	store := openPrunableTestStore(t)
	store.SetCheckpointScheduler(controller.NewCheckpointScheduler(dbconfig.CheckpointConfig{BlockInterval: 1}))

	applyVersion(t, store, 10)
	store.scheduleSnapshot(10)
	// scheduleSnapshot returns once the checkpoint is queued, so the publication it will be followed by
	// is already registered and waiting here cannot miss it.
	store.checkpoint.publishing.Wait()
	require.Equal(t, int64(10), store.Snapshots().Newest())
}

// Until the store has a schedule it takes no snapshot at all, so a node that forgot to wire one is a
// node with no restore point rather than one quietly snapshotting on a cadence of its own.
func TestNoSnapshotWithoutASchedule(t *testing.T) {
	store := openPrunableTestStore(t)

	applyVersion(t, store, 10)
	store.scheduleSnapshot(10)
	store.WaitForPendingWrites()

	require.Zero(t, store.Snapshots().Newest())
}
