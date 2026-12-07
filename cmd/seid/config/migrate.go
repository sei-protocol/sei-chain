package config

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
)

// MigratedSuffix is appended to each legacy file MigrateLegacy replaces.
const MigratedSuffix = ".migrated"

// MigrateLegacy writes the legacy configuration files under home into sei.toml, keeping their
// comments and keys as written, and renames each with MigratedSuffix. It returns the sei.toml path.
func MigrateLegacy(home string) (string, error) {
	path := Path(home)
	if fileExists(path) {
		return "", fmt.Errorf("%s already exists", path)
	}
	var docs [3][]byte
	var migrated []string
	for i, name := range LegacyFileNames {
		p := filepath.Join(home, "config", name)
		if !fileExists(p) {
			continue
		}
		content, err := os.ReadFile(filepath.Clean(p))
		if err != nil {
			return "", err
		}
		docs[i] = content
		migrated = append(migrated, p)
	}
	if len(migrated) == 0 {
		return "", fmt.Errorf("no legacy configuration files under %s", filepath.Join(home, "config"))
	}
	content := joinTOML(docs[0], docs[1], append([]byte("["+ClientSection+"]\n"), docs[2]...))
	if err := verifyMigration(home, content); err != nil {
		return "", err
	}
	if err := os.WriteFile(path, content, 0600); err != nil {
		return "", err
	}
	for _, p := range migrated {
		if err := os.Rename(p, p+MigratedSuffix); err != nil {
			return "", err
		}
	}
	return path, nil
}

// verifyMigration checks that content holds exactly the settings of the legacy files, as a
// reordering of a document can move a key into the wrong table.
func verifyMigration(home string, content []byte) error {
	want, err := readLegacyFiles(home)
	if err != nil {
		return err
	}
	got, err := parseTOML(content)
	if err != nil {
		return fmt.Errorf("migrated configuration does not parse: %w", err)
	}
	if _, ok := want[ClientSection]; !ok {
		want = merge(want, tree{ClientSection: tree{}})
	}
	if !reflect.DeepEqual(got, want) {
		return fmt.Errorf("migrated configuration under %s differs from the legacy files; merge them into %s by hand", home, FileName)
	}
	return nil
}
