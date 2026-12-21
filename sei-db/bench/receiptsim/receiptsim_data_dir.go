package receiptsim

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/sei-protocol/sei-chain/sei-db/common/utils"
)

// dataDirMarkerName is the file marking a data directory as one the benchmark created and may therefore empty. Its
// presence is the only thing that permits a delete.
const dataDirMarkerName = ".receiptsim"

// prepareDataDir creates config.DataDir if needed and replaces it with its absolute path, claims it if it is empty,
// and empties it when config.CleanDataOnStart is set.
func prepareDataDir(config *ReceiptsimConfig) error {
	dataDir, err := utils.ResolveAndCreateDir(config.DataDir)
	if err != nil {
		return fmt.Errorf("resolve the data directory: %w", err)
	}
	config.DataDir = dataDir
	if err := claimDataDir(dataDir); err != nil {
		return fmt.Errorf("claim the data directory: %w", err)
	}
	if config.CleanDataOnStart {
		fmt.Printf("CleanDataOnStart is enabled.\n")
		if err := cleanDataDir(dataDir); err != nil {
			return fmt.Errorf("clean on start: %w", err)
		}
	}
	return nil
}

// claimDataDir marks dir as the benchmark's own if it is empty. A directory that already holds anything was not
// created by the benchmark, so it stays unmarked and cleanDataDir() refuses it.
func claimDataDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("read %s: %w", dir, err)
	}
	if len(entries) > 0 {
		return nil
	}
	if err := os.WriteFile(filepath.Join(dir, dataDirMarkerName), nil, 0o600); err != nil {
		return fmt.Errorf("mark %s as the benchmark's own: %w", dir, err)
	}
	return nil
}

// cleanDataDir deletes everything in dir except its marker. A directory that holds files but no marker is refused:
// DataDir comes from an operator-written config, and a typo naming a home or source directory must not empty it.
func cleanDataDir(dir string) error {
	fmt.Printf("Removing the contents of %s.\n", dir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("read %s: %w", dir, err)
	}
	if len(entries) == 0 {
		return nil
	}
	if _, err := os.Stat(filepath.Join(dir, dataDirMarkerName)); err != nil {
		return fmt.Errorf("refusing to clean %s: it holds files but no %s marker, so the benchmark did "+
			"not create it (empty it by hand, or point DataDir somewhere the benchmark owns)",
			dir, dataDirMarkerName)
	}
	for _, entry := range entries {
		if entry.Name() == dataDirMarkerName {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		if err := os.RemoveAll(path); err != nil {
			return fmt.Errorf("remove %s: %w", path, err)
		}
	}
	return nil
}
