package node

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/sei-protocol/sei-chain/giga/apphash"
	gigaconfig "github.com/sei-protocol/sei-chain/giga/config"
	"github.com/sei-protocol/sei-chain/sei-db/proto"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/sc/flatkv"
	flatkvconfig "github.com/sei-protocol/sei-chain/sei-db/state_db/sc/flatkv/config"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/config"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

// checkpointWithRow returns the FlatKV checkpoint at height of a store whose blocks each write
// value at key of module.
func checkpointWithRow(t *testing.T, height int64, module string, key, value []byte) string {
	t.Helper()
	return commitRow(t, filepath.Join(t.TempDir(), "flatkv"), height, module, key, value)
}

// commitRow commits the blocks through height, which each write value at key of module, to a
// FlatKV store in dataDir. It returns the FlatKV checkpoint of block height.
func commitRow(t *testing.T, dataDir string, height int64, module string, key, value []byte) string {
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
	for version := int64(1); version <= height; version++ {
		require.NoError(t, store.ApplyChangeSets(version, []*proto.NamedChangeSet{
			{Name: module, Changeset: proto.ChangeSet{Pairs: []*proto.KVPair{{Key: key, Value: value}}}},
		}))
		_, err := store.Commit(version)
		require.NoError(t, err)
	}
	require.NoError(t, store.FlushSnapshots())
	return filepath.Join(cfg.DataDir, flatkv.SnapshotDirName(height))
}

// recordOfCheckpoint returns the app hash record of fixture that holds the state hash of the
// FlatKV checkpoint in dir at height.
func recordOfCheckpoint(t *testing.T, fixture StateSyncProofFixture, dir string, height int64) *apphash.AppHashData {
	t.Helper()
	stats, err := flatkv.SnapshotDirStats(dir, height)
	require.NoError(t, err)
	return fixture.AppHashData(testEVMChainID, stats.StateHash)
}

// proofOf returns the state sync proof file of fixture that carries record.
func proofOf(t *testing.T, fixture StateSyncProofFixture, record *apphash.AppHashData) []byte {
	t.Helper()
	proof, err := fixture.Proof(record)
	require.NoError(t, err)
	return proof
}

// testRecord returns an app hash record of height on the test EVM chain.
func testRecord(height uint64) *apphash.AppHashData {
	return apphash.NewAppHashData(testEVMChainID, height, [32]byte{1}, [32]byte{2}, [32]byte{3}, [32]byte{4}, [32]byte{5})
}

func TestVerifyRestoreProofReturnsTheSignedAppHashRecord(t *testing.T) {
	fixture := utils.OrPanic1(GenStateSyncProofFixture(utils.TestRng(), 5))
	checkpoint := checkpointWithRow(t, 5, fixture.Module, fixture.Key, fixture.Value)
	record := recordOfCheckpoint(t, fixture, checkpoint, 5)

	got, err := VerifyRestoreProof(atypes.TestChainID, checkpoint, 5, proofOf(t, fixture, record))
	require.NoError(t, err)
	require.Equal(t, record, got)
}

func TestVerifyRestoreProofRejectsAProofOfAnotherCommittee(t *testing.T) {
	rng := utils.TestRng()
	fixture := utils.OrPanic1(GenStateSyncProofFixture(rng, 5))
	other := utils.OrPanic1(GenStateSyncProofFixture(rng, 5))
	checkpoint := checkpointWithRow(t, 5, fixture.Module, fixture.Key, fixture.Value)

	// The proof differs from one that VerifyRestoreProof accepts only in the committee that signs it.
	_, err := VerifyRestoreProof(atypes.TestChainID, checkpoint, 5, proofOf(t, other, recordOfCheckpoint(t, other, checkpoint, 5)))
	require.Error(t, err)
}

func TestVerifyRestoreProofRejectsAProofOfAnotherChain(t *testing.T) {
	fixture := utils.OrPanic1(GenStateSyncProofFixture(utils.TestRng(), 5))
	checkpoint := checkpointWithRow(t, 5, fixture.Module, fixture.Key, fixture.Value)

	_, err := VerifyRestoreProof(atypes.OtherTestChainID, checkpoint, 5, proofOf(t, fixture, recordOfCheckpoint(t, fixture, checkpoint, 5)))
	require.ErrorIs(t, err, atypes.ErrWrongChainID{Got: atypes.TestChainID, Want: atypes.OtherTestChainID})
}

func TestVerifyRestoreProofRejectsACheckpointOfAnotherState(t *testing.T) {
	fixture := utils.OrPanic1(GenStateSyncProofFixture(utils.TestRng(), 5))
	checkpoint := checkpointWithRow(t, 5, fixture.Module, fixture.Key, fixture.Value)
	stats, err := flatkv.SnapshotDirStats(checkpoint, 5)
	require.NoError(t, err)
	otherState := stats.StateHash
	otherState[0] ^= 1

	// The proof differs from one that VerifyRestoreProof accepts only in the state hash of its record.
	_, err = VerifyRestoreProof(atypes.TestChainID, checkpoint, 5, proofOf(t, fixture, fixture.AppHashData(testEVMChainID, otherState)))
	require.ErrorIs(t, err, ErrRestoredStateNotSigned)
}

func TestVerifyRestoreProofRejectsARoadOutsideTheRegistry(t *testing.T) {
	fixture := utils.OrPanic1(GenStateSyncProofFixture(utils.TestRng(), 5))
	checkpoint := checkpointWithRow(t, 5, fixture.Module, fixture.Key, fixture.Value)

	_, err := VerifyRestoreProof(atypes.TestChainID, checkpoint, 4, proofOf(t, fixture, recordOfCheckpoint(t, fixture, checkpoint, 5)))
	require.Error(t, err)
}

func TestVerifyRestoreProofRejectsACheckpointWithoutTheNextEpoch(t *testing.T) {
	fixture := utils.OrPanic1(GenStateSyncProofFixture(utils.TestRng(), 5))
	short := withoutNextEpoch(t, fixture)
	checkpoint := checkpointWithRow(t, 5, short.Module, short.Key, short.Value)

	_, err := VerifyRestoreProof(atypes.TestChainID, checkpoint, 5, proofOf(t, fixture, recordOfCheckpoint(t, fixture, checkpoint, 5)))
	require.ErrorIs(t, err, errRestoreNeedsNextEpoch)
}

func TestVerifyRestoreProofRejectsACheckpointWithoutARegistry(t *testing.T) {
	fixture := utils.OrPanic1(GenStateSyncProofFixture(utils.TestRng(), 5))
	checkpoint := checkpointWithRow(t, 5, "bank", []byte("balance"), []byte{1})

	_, err := VerifyRestoreProof(atypes.TestChainID, checkpoint, 5, proofOf(t, fixture, recordOfCheckpoint(t, fixture, checkpoint, 5)))
	require.Error(t, err)
}

func TestWriteRestoredAppHash(t *testing.T) {
	psd := t.TempDir()
	layout := AutobahnLayout{PersistentStateDir: psd, AppHashVaultDir: filepath.Join(psd, "app_hash_vault")}
	genDoc := &types.GenesisDoc{InitialHeight: 3}
	record := testRecord(9)

	require.NoError(t, WriteRestoredAppHash(
		layout, config.ModeFull, gigaconfig.StorageConfig{}, genDoc, testEVMChainID, record))

	stored, err := ReadNewestAppHashForTesting(layout, genDoc, testEVMChainID)
	require.NoError(t, err)
	require.Equal(t, record, stored)
	// The restored record is the first record of an empty vault only.
	require.Error(t, WriteRestoredAppHash(
		layout, config.ModeFull, gigaconfig.StorageConfig{}, genDoc, testEVMChainID, record))
}

func TestWriteRestoredAppHashRejectsAHeightBelowActivation(t *testing.T) {
	psd := t.TempDir()
	layout := AutobahnLayout{PersistentStateDir: psd, AppHashVaultDir: filepath.Join(psd, "app_hash_vault")}

	genDoc := &types.GenesisDoc{InitialHeight: 10}
	err := WriteRestoredAppHash(
		layout, config.ModeFull, gigaconfig.StorageConfig{}, genDoc, testEVMChainID, testRecord(9))
	require.ErrorIs(t, err, ErrBelowGigaActivation)
	_, err = os.Stat(layout.AppHashVaultDir)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestWriteRestoredAppHashRejectsARecordOfAnotherEVMChain(t *testing.T) {
	psd := t.TempDir()
	layout := AutobahnLayout{PersistentStateDir: psd, AppHashVaultDir: filepath.Join(psd, "app_hash_vault")}

	genDoc := &types.GenesisDoc{InitialHeight: 3}
	err := WriteRestoredAppHash(
		layout, config.ModeFull, gigaconfig.StorageConfig{}, genDoc, testEVMChainID+1, testRecord(9))
	require.ErrorIs(t, err, errRecordOfOtherEVMChain)
	_, err = os.Stat(layout.AppHashVaultDir)
	require.ErrorIs(t, err, os.ErrNotExist)
}
