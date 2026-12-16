package node

import (
	"errors"
	"fmt"

	"github.com/sei-protocol/sei-chain/giga/apphash"
	"github.com/sei-protocol/sei-chain/giga/apphash/vault"
	gigaconfig "github.com/sei-protocol/sei-chain/giga/config"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/sc/flatkv"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/statesyncproof"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/evmonlyapp"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

// errRestoreNeedsNextEpoch is returned for a restore whose checkpoint holds no epoch after the
// epoch of the restored road.
var errRestoreNeedsNextEpoch = errors.New("the epoch registry of the FlatKV checkpoint holds no epoch after the epoch of the restored road, so a BlockDB cannot start at it")

// ErrRestoredStateNotSigned is returned for a FlatKV checkpoint whose state hash is not the state
// hash of the app hash record of its state sync proof file.
var ErrRestoredStateNotSigned = errors.New("the FlatKV checkpoint does not have the state hash of the app hash record of the state sync proof file")

// VerifyRestoreProof returns the app hash record of road height that the state sync proof file
// proof carries. It returns an error unless the epoch registry of the FlatKV checkpoint in
// checkpointDir holds the epoch of height and the epoch after it, proof verifies against the
// epoch of height and against chainID, and the checkpoint has the state hash of the record.
func VerifyRestoreProof(chainID atypes.ChainID, checkpointDir string, height int64, proof []byte) (*apphash.AppHashData, error) {
	if height < 1 {
		return nil, fmt.Errorf("checkpoint height %d is not positive", height)
	}
	verified, err := verifyRestoreProof(chainID, checkpointDir, atypes.RoadHeight(height), proof)
	if err != nil {
		return nil, err
	}
	return verified.AppHashData(), nil
}

// verifyRestoreProof returns the state sync proof file proof of road. It returns an error unless
// the epoch registry of the FlatKV checkpoint in checkpointDir holds the epoch of road and the
// epoch after it, proof verifies against the epoch of road and against chainID, and the
// checkpoint has the state hash of the app hash record of proof.
func verifyRestoreProof(chainID atypes.ChainID, checkpointDir string, road atypes.RoadHeight, proof []byte) (*statesyncproof.Proof, error) {
	registry, err := evmonlyapp.ReadCheckpointEpochRegistry(checkpointDir)
	if err != nil {
		return nil, err
	}
	// data.NewState anchors a BlockDB that starts at road on these two epochs.
	if _, ok := registry.ForAnchor(road); !ok {
		return nil, fmt.Errorf("%w; import a checkpoint of another height", errRestoreNeedsNextEpoch)
	}
	verified, err := statesyncproof.DecodeAndVerify(chainID, registry, proof, road)
	if err != nil {
		return nil, err
	}
	if err := requireStateOfRecord(checkpointDir, verified.AppHashData()); err != nil {
		return nil, err
	}
	return verified, nil
}

// requireStateOfRecord returns ErrRestoredStateNotSigned unless the FlatKV checkpoint in
// checkpointDir has the state hash that record holds.
func requireStateOfRecord(checkpointDir string, record *apphash.AppHashData) error {
	stats, err := flatkv.SnapshotDirStats(checkpointDir, int64(record.BlockHeight())) //nolint:gosec // the record is of a road that fits in int64.
	if err != nil {
		return fmt.Errorf("read the state hash of the FlatKV checkpoint: %w", err)
	}
	if want := record.StateHash(); stats.StateHash != want {
		return fmt.Errorf("%w: the checkpoint has %x, the record holds %x", ErrRestoredStateNotSigned, stats.StateHash, want)
	}
	return nil
}

// ErrBelowGigaActivation is returned for a restore height below the giga activation height, which
// has no app hash.
var ErrBelowGigaActivation = errors.New("height is below the giga activation height, so it has no app hash")

// RequireRestoreHeight returns ErrBelowGigaActivation unless height is at or above the giga
// activation height of the chain that genDoc starts.
func RequireRestoreHeight(genDoc *types.GenesisDoc, height int64) error {
	activationHeight, err := gigaActivationHeight(genDoc)
	if err != nil {
		return err
	}
	if height < 1 || uint64(height) < activationHeight { //nolint:gosec // height is positive.
		return fmt.Errorf("%w: height %d, activation height %d", ErrBelowGigaActivation, height, activationHeight)
	}
	return nil
}

// errRecordOfOtherEVMChain is returned for an app hash record of another EVM chain than the chain
// of the node.
var errRecordOfOtherEVMChain = errors.New("the app hash record is of another EVM chain")

// WriteRestoredAppHash writes record, the app hash record of the restored height, as the first
// record of the empty app-hash vault of layout. mode, storage, genDoc and evmChainID are the node
// mode, the [giga.storage] settings, the genesis doc and the EVM chain ID that the node starts with.
func WriteRestoredAppHash(
	layout AutobahnLayout,
	mode string,
	storage gigaconfig.StorageConfig,
	genDoc *types.GenesisDoc,
	evmChainID uint64,
	record *apphash.AppHashData,
) (retErr error) {
	height := record.BlockHeight()
	if err := RequireRestoreHeight(genDoc, int64(height)); err != nil { //nolint:gosec // a restored height fits in int64.
		return err
	}
	storageConfig, err := buildGigaStorageConfig(layout.PersistentStateDir, mode, storage, genDoc, evmChainID)
	if err != nil {
		return fmt.Errorf("build Autobahn storage config: %w", err)
	}
	cfg := *storageConfig.AppHashBuilderConfig
	if record.ChainID() != cfg.ChainID {
		return fmt.Errorf("%w: record EVM chain ID %d, node EVM chain ID %d", errRecordOfOtherEVMChain, record.ChainID(), cfg.ChainID)
	}
	cfg.HashVaultConfig.Path = layout.AppHashVaultDir
	hashVault, err := vault.NewStandardHashVault(cfg.HashVaultConfig, cfg.ChainID, cfg.GigaActivationHeight)
	if err != nil {
		return fmt.Errorf("open the app-hash vault: %w", err)
	}
	defer func() { retErr = errors.Join(retErr, hashVault.Close()) }()
	if err := hashVault.Append([]*apphash.AppHashData{record}); err != nil {
		return fmt.Errorf("store the app hash record of height %d: %w", height, err)
	}
	return nil
}
