package composite

import (
	"path/filepath"
	"testing"

	"github.com/sei-protocol/sei-chain/sei-db/common/utils"
	"github.com/sei-protocol/sei-chain/sei-db/config"
	"github.com/sei-protocol/sei-chain/sei-db/proto"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/ss/backend"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/ss/cosmos"
	"github.com/sei-protocol/sei-chain/sei-db/wal"
	"github.com/stretchr/testify/require"
)

// A key set to an empty value must still exist after the state store is
// rebuilt from the WAL, and a real delete must still delete.
func TestRecoverCompositeStateStoreKeepsEmptyValues(t *testing.T) {
	dir := t.TempDir()
	ssConfig := config.DefaultStateStoreConfig()
	ssConfig.Backend = "pebbledb"
	mvccDB, err := backend.ResolveBackend(ssConfig.Backend)(utils.GetStateStorePath(dir, ssConfig.Backend), ssConfig)
	require.NoError(t, err)
	cosmosStore := cosmos.NewCosmosStateStore(mvccDB)
	compositeStore := newCompositeStateStoreWithStores(cosmosStore, nil, ssConfig)
	defer compositeStore.Close()

	changelogDir := filepath.Join(dir, "changelog")
	walLog, err := wal.NewChangelogWAL(changelogDir, wal.Config{})
	require.NoError(t, err)
	for version, pairs := range map[int64][]*proto.KVPair{
		1: {{Key: []byte("empty"), Value: []byte("x")}, {Key: []byte("gone"), Value: []byte("y")}},
		2: {{Key: []byte("empty"), Value: []byte{}}, {Key: []byte("gone"), Delete: true}},
	} {
		require.NoError(t, walLog.Write(proto.ChangelogEntry{
			Version:    version,
			Changesets: []*proto.NamedChangeSet{{Name: "bank", Changeset: proto.ChangeSet{Pairs: pairs}}},
		}))
	}
	require.NoError(t, walLog.Close())

	require.NoError(t, RecoverCompositeStateStore(changelogDir, compositeStore))

	has, err := compositeStore.Has("bank", 2, []byte("empty"))
	require.NoError(t, err)
	require.True(t, has, "empty-valued key read as absent after WAL replay")
	val, err := compositeStore.Get("bank", 2, []byte("empty"))
	require.NoError(t, err)
	require.Empty(t, val)

	has, err = compositeStore.Has("bank", 2, []byte("gone"))
	require.NoError(t, err)
	require.False(t, has)
}
