package utils

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const StateStoreSnapshotsDirName = "snapshots"

// DirExists returns true if path exists and is a directory.
func DirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// FileExists returns true if path exists and is a regular file.
func FileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// GetCosmosSCStorePath returns the path for the memiavl state commitment store.
// New nodes use data/state_commit/memiavl; existing nodes with data/committer.db
// continue using the legacy path for backward compatibility.
func GetCosmosSCStorePath(homePath string) string {
	legacyPath := filepath.Join(homePath, "data", "committer.db")
	if DirExists(legacyPath) {
		return legacyPath
	}
	return filepath.Join(homePath, "data", "state_commit", "memiavl")
}

// GetFlatKVPath returns the path for the FlatKV EVM commit store.
// New nodes use data/state_commit/flatkv; existing nodes with data/flatkv
// continue using the legacy path for backward compatibility.
func GetFlatKVPath(homePath string) string {
	legacyPath := filepath.Join(homePath, "data", "flatkv")
	if DirExists(legacyPath) {
		return legacyPath
	}
	return filepath.Join(homePath, "data", "state_commit", "flatkv")
}

// GetStateSyncProofPath returns the directory for the state sync proof files of retained FlatKV
// checkpoints, data/state_commit/state_sync_proofs. The path is the same on a home whose FlatKV
// store is at the legacy data/flatkv path.
func GetStateSyncProofPath(homePath string) string {
	return filepath.Join(homePath, "data", "state_commit", "state_sync_proofs")
}

// GetStateStorePath returns the path for the Cosmos state store (SS).
// New nodes use data/state_store/cosmos/{backend}; existing nodes with
// data/{backend} continue using the legacy path for backward compatibility.
func GetStateStorePath(homePath string, backend string) string {
	legacyPath := LegacyStateStorePath(homePath, backend)
	if DirExists(legacyPath) {
		return legacyPath
	}
	return filepath.Join(homePath, "data", "state_store", "cosmos", backend)
}

// LegacyStateStorePath is where a node created before the state_store layout
// keeps its Cosmos state store. GetStateStorePath answers by asking whether this
// directory exists, so a caller that moves it has to name it to find its way
// back.
func LegacyStateStorePath(homePath string, backend string) string {
	return filepath.Join(homePath, "data", backend)
}

// GetEVMStateStorePath returns the path for the EVM state store.
// New nodes use data/state_store/evm/{backend}; existing nodes with
// data/evm_ss continue using the legacy path for backward compatibility.
func GetEVMStateStorePath(homePath string, backend string) string {
	legacyPath := filepath.Join(homePath, "data", "evm_ss")
	if DirExists(legacyPath) {
		return legacyPath
	}
	return filepath.Join(homePath, "data", "state_store", "evm", backend)
}

// GetStateStoreSnapshotsPath returns the path for online state-store snapshots.
func GetStateStoreSnapshotsPath(homePath string) string {
	return filepath.Join(homePath, "data", "state_store", StateStoreSnapshotsDirName)
}

// GetStateStoreSnapshotsSiblingPath returns the snapshot root beside an SS database directory, which is
// where that member's snapshots live when its database sits outside the default home layout. Beside
// rather than inside, because a checkpoint hardlinks into it and the two must share a filesystem.
func GetStateStoreSnapshotsSiblingPath(dbDir string) string {
	return filepath.Clean(dbDir) + "-" + StateStoreSnapshotsDirName
}

// GetReceiptStorePath returns the path for the receipt store.
// New nodes use data/ledger/receipt/{backend}; existing nodes with
// data/receipt.db continue using the legacy path for backward compatibility.
func GetReceiptStorePath(homePath string, backend string) string {
	legacyPath := filepath.Join(homePath, "data", "receipt.db")
	if DirExists(legacyPath) {
		return legacyPath
	}
	return filepath.Join(homePath, "data", "ledger", "receipt", backend)
}

// GetBlockStorePath returns the path for the ledger block store, which sits alongside the
// receipt store under data/ledger. Today GetBlockStorePath has no caller besides DefaultGigaStorageConfig.
func GetBlockStorePath(homePath string) string {
	return filepath.Join(homePath, "data", "ledger", "block")
}

// GetAutobahnBlockDBPath returns the path of the block DB under an Autobahn persistent state dir.
func GetAutobahnBlockDBPath(stateDir string) string {
	return filepath.Join(stateDir, "blockdb")
}

// GetAppHashVaultPath returns the path for the giga app hash vault, which sits alongside the block store under
// data/ledger.
func GetAppHashVaultPath(homePath string) string {
	return filepath.Join(homePath, "data", "ledger", "app_hash")
}

// GetAppHashLogPath returns the path for the giga app hash builder's hash log, which sits alongside the app hash
// vault under data/ledger.
func GetAppHashLogPath(homePath string) string {
	return filepath.Join(homePath, "data", "ledger", "app_hash_log")
}

func GetChangelogPath(dbPath string) string {
	return filepath.Join(dbPath, "changelog")
}

// ResolveAndCreateDir expands ~ to the home directory, resolves the path to
// an absolute path, and creates the directory if it doesn't exist.
func ResolveAndCreateDir(dir string) (string, error) {
	if dir == "~" || strings.HasPrefix(dir, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("failed to get home directory: %w", err)
		}
		if dir == "~" {
			dir = home
		} else {
			dir = filepath.Join(home, dir[2:])
		}
	}
	if dir != "" {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return "", fmt.Errorf("failed to create directory: %w", err)
		}
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("failed to resolve absolute path: %w", err)
	}
	return abs, nil
}
