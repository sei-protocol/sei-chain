package node

import (
	"os"
	"path/filepath"
	"testing"

	gigaconfig "github.com/sei-protocol/sei-chain/giga/config"
	"github.com/sei-protocol/sei-chain/sei-db/proto"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/sc/flatkv"
	flatkvconfig "github.com/sei-protocol/sei-chain/sei-db/state_db/sc/flatkv/config"
	"github.com/sei-protocol/sei-chain/sei-tendermint/config"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	jsonutil "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/json"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

// checkpointWithRow returns the FlatKV checkpoint of a store that committed one block writing
// value at key of module.
func checkpointWithRow(t *testing.T, module string, key, value []byte) string {
	t.Helper()
	return commitRow(t, filepath.Join(t.TempDir(), "flatkv"), module, key, value)
}

// commitRow commits block 1, which writes value at key of module, to a FlatKV store in dataDir.
// It returns the FlatKV checkpoint of that block.
func commitRow(t *testing.T, dataDir string, module string, key, value []byte) string {
	t.Helper()
	cfg := flatkvconfig.DefaultTestConfig(t)
	cfg.DataDir = dataDir
	cfg.SnapshotInterval = 1
	wal, err := flatkv.OpenStateWAL(cfg)
	require.NoError(t, err)
	store, err := flatkv.NewCommitStore(t.Context(), cfg, wal)
	require.NoError(t, err)
	defer func() { require.NoError(t, store.Close()) }()
	require.NoError(t, store.LoadLatest())
	require.NoError(t, store.ApplyChangeSets(1, []*proto.NamedChangeSet{
		{Name: module, Changeset: proto.ChangeSet{Pairs: []*proto.KVPair{{Key: key, Value: value}}}},
	}))
	version, err := store.Commit(1)
	require.NoError(t, err)
	require.NoError(t, store.FlushSnapshots())
	return filepath.Join(cfg.DataDir, flatkv.SnapshotDirName(version))
}

// restoreGenesis returns the genesis of GenStateSyncProofFixture at height: epoch 0 starts at
// height and lasts 10 roads.
func restoreGenesis(height int64) *types.GenesisDoc {
	return &types.GenesisDoc{
		InitialHeight: height,
		Autobahn:      utils.Some(types.AutobahnParams{DefaultEpochLength: utils.Some(jsonutil.Uint64(10))}),
	}
}

// withoutEpochConfig returns row with its config field cleared, as a registry row written before
// the config field holds it.
func withoutEpochConfig(t *testing.T, row []byte) []byte {
	t.Helper()
	raw, err := protoutils.Unmarshal[*pb.EpochRegistry](row)
	require.NoError(t, err)
	raw.Config = nil
	return protoutils.Marshal(raw)
}

func TestVerifyRestoreProofReturnsTheSignedAppHash(t *testing.T) {
	fixture := utils.OrPanic1(GenStateSyncProofFixture(utils.TestRng(), 5))
	checkpoint := checkpointWithRow(t, fixture.Module, fixture.Key, fixture.Value)

	appHash, err := VerifyRestoreProof(checkpoint, restoreGenesis(5), 5, fixture.Proof)
	require.NoError(t, err)
	require.Equal(t, fixture.AppHash, appHash)
}

func TestVerifyRestoreProofAcceptsALegacyCheckpoint(t *testing.T) {
	fixture := utils.OrPanic1(GenStateSyncProofFixture(utils.TestRng(), 5))
	checkpoint := checkpointWithRow(t, fixture.Module, fixture.Key, withoutEpochConfig(t, fixture.Value))

	appHash, err := VerifyRestoreProof(checkpoint, restoreGenesis(5), 5, fixture.Proof)
	require.NoError(t, err)
	require.Equal(t, fixture.AppHash, appHash)
}

func TestVerifyRestoreProofRejectsACheckpointOfAnotherGenesis(t *testing.T) {
	fixture := utils.OrPanic1(GenStateSyncProofFixture(utils.TestRng(), 5))
	checkpoint := checkpointWithRow(t, fixture.Module, fixture.Key, fixture.Value)
	other := restoreGenesis(5)
	other.Autobahn = utils.Some(types.AutobahnParams{DefaultEpochLength: utils.Some(jsonutil.Uint64(11))})

	_, err := VerifyRestoreProof(checkpoint, other, 5, fixture.Proof)
	require.ErrorContains(t, err, "stored epoch config does not match genesis")
}

func TestVerifyRestoreProofRejectsAProofOfAnotherCommittee(t *testing.T) {
	rng := utils.TestRng()
	fixture := utils.OrPanic1(GenStateSyncProofFixture(rng, 5))
	other := utils.OrPanic1(GenStateSyncProofFixture(rng, 5))
	checkpoint := checkpointWithRow(t, fixture.Module, fixture.Key, fixture.Value)

	_, err := VerifyRestoreProof(checkpoint, restoreGenesis(5), 5, other.Proof)
	require.Error(t, err)
}

func TestVerifyRestoreProofRejectsARoadOutsideTheRegistry(t *testing.T) {
	fixture := utils.OrPanic1(GenStateSyncProofFixture(utils.TestRng(), 5))
	checkpoint := checkpointWithRow(t, fixture.Module, fixture.Key, fixture.Value)

	_, err := VerifyRestoreProof(checkpoint, restoreGenesis(5), 4, fixture.Proof)
	require.Error(t, err)
}

func TestVerifyRestoreProofRejectsACheckpointWithoutTheNextEpoch(t *testing.T) {
	fixture := utils.OrPanic1(GenStateSyncProofFixture(utils.TestRng(), 5))
	short := withoutNextEpoch(t, fixture)
	checkpoint := checkpointWithRow(t, short.Module, short.Key, short.Value)

	_, err := VerifyRestoreProof(checkpoint, restoreGenesis(5), 5, fixture.Proof)
	require.ErrorIs(t, err, errRestoreNeedsNextEpoch)
}

func TestVerifyRestoreProofRejectsACheckpointWithoutARegistry(t *testing.T) {
	fixture := utils.OrPanic1(GenStateSyncProofFixture(utils.TestRng(), 5))
	checkpoint := checkpointWithRow(t, "bank", []byte("balance"), []byte{1})

	_, err := VerifyRestoreProof(checkpoint, restoreGenesis(5), 5, fixture.Proof)
	require.Error(t, err)
}

func TestWriteRestoredAppHash(t *testing.T) {
	psd := t.TempDir()
	layout := AutobahnLayout{PersistentStateDir: psd, AppHashVaultDir: filepath.Join(psd, "app_hash_vault")}
	genDoc := &types.GenesisDoc{InitialHeight: 3}
	appHash := [32]byte{0xa1, 0x5e}

	require.NoError(t, WriteRestoredAppHash(
		layout, config.ModeFull, gigaconfig.StorageConfig{}, genDoc, testEVMChainID, 9, appHash))

	anchor, err := ReadNewestAppHashForTesting(layout, genDoc, testEVMChainID)
	require.NoError(t, err)
	require.True(t, anchor.IsRestoreAnchor())
	require.Equal(t, uint64(testEVMChainID), anchor.ChainID())
	require.Equal(t, uint64(9), anchor.BlockHeight())
	require.Equal(t, appHash, anchor.AppHash())
	// The anchor is the first record of an empty vault only.
	require.Error(t, WriteRestoredAppHash(
		layout, config.ModeFull, gigaconfig.StorageConfig{}, genDoc, testEVMChainID, 9, appHash))
}

func TestWriteRestoredAppHashRejectsAHeightBelowActivation(t *testing.T) {
	psd := t.TempDir()
	layout := AutobahnLayout{PersistentStateDir: psd, AppHashVaultDir: filepath.Join(psd, "app_hash_vault")}

	genDoc := &types.GenesisDoc{InitialHeight: 10}
	err := WriteRestoredAppHash(
		layout, config.ModeFull, gigaconfig.StorageConfig{}, genDoc, testEVMChainID, 9, [32]byte{1})
	require.ErrorIs(t, err, ErrBelowGigaActivation)
	_, err = os.Stat(layout.AppHashVaultDir)
	require.ErrorIs(t, err, os.ErrNotExist)
}
