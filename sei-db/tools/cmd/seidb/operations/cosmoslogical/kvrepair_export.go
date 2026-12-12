package cosmoslogical

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"

	"github.com/spf13/cobra"

	"github.com/sei-protocol/sei-chain/sei-db/common/kvrepair"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/sc/migration"
)

// CosmosKVRepairExportCmd writes a kvrepair file from two cosmos-logical-digest list reports of
// one module, taken at the same height: one from a memiavl reserve and one from a production
// node. Each entry sets a key to the reserve value and states the production value as its old
// value.
//
// Usage:
//
//	seidb cosmos-logical-digest --backend memiavl -d <reserve memiavl dir> \
//	    --memiavl-open-mode changelog --height H --module bank --key-prefix 02 \
//	    --list --list-limit 0 --json > reserve.json
//	seidb cosmos-logical-digest --backend composite --memiavl-open-mode changelog \
//	    --flatkv-dir <flatkv dir> --memiavl-dir <memiavl dir> --height H \
//	    --module bank --key-prefix 02 --list --list-limit 0 --json > prod.json
//	seidb cosmos-kvrepair-export --reserve reserve.json --prod prod.json \
//	    --chain-id pacific-1 --name pacific-1-bank-<H+1> --target-repair-height <H+1> \
//	    -o app/upgrades/kvrepair/repairs/pacific-1-bank-<H+1>.json
func CosmosKVRepairExportCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:          "cosmos-kvrepair-export",
		Short:        "Write a kvrepair file from a reserve and a production cosmos-logical-digest list of one module",
		Args:         cobra.NoArgs,
		RunE:         runCosmosKVRepairExport,
		SilenceUsage: true,
	}
	cmd.Flags().String("reserve", "", "List report (--list --list-limit 0 --json) from a memiavl reserve")
	cmd.Flags().String("prod", "", "List report (--list --list-limit 0 --json) from a production node, at the same height, module, and key prefix")
	cmd.Flags().String("chain-id", "", "Chain ID the repair runs on")
	cmd.Flags().String("name", "", "Repair name, unique across the repair files")
	cmd.Flags().Int64("target-repair-height", 0, "Height whose BeginBlock applies the repair; must be above the report height")
	cmd.Flags().String("source", "", "Free text for reviewers; defaults to the two report sources")
	cmd.Flags().StringP("output", "o", "", "Output file; stdout when empty")
	return cmd
}

func runCosmosKVRepairExport(cmd *cobra.Command, _ []string) error {
	reservePath, _ := cmd.Flags().GetString("reserve")
	prodPath, _ := cmd.Flags().GetString("prod")
	chainID, _ := cmd.Flags().GetString("chain-id")
	name, _ := cmd.Flags().GetString("name")
	targetRepairHeight, _ := cmd.Flags().GetInt64("target-repair-height")
	source, _ := cmd.Flags().GetString("source")
	output, _ := cmd.Flags().GetString("output")
	if reservePath == "" || prodPath == "" || chainID == "" || name == "" || targetRepairHeight == 0 {
		return errors.New("--reserve, --prod, --chain-id, --name, and --target-repair-height are required")
	}

	reserve, err := readListReport(reservePath)
	if err != nil {
		return fmt.Errorf("reserve report: %w", err)
	}
	prod, err := readListReport(prodPath)
	if err != nil {
		return fmt.Errorf("production report: %w", err)
	}
	if source == "" {
		source = fmt.Sprintf("cosmos-logical-digest lists from reserve %s and production %s at %d",
			reportSource(reserve), reportSource(prod), reserve.Version)
	}
	r, err := exportKVRepair(reserve, prod, chainID, name, targetRepairHeight, source)
	if err != nil {
		return err
	}

	var encoded bytes.Buffer
	if err := kvrepair.Encode(&encoded, r); err != nil {
		return err
	}
	if output == "" {
		_, err = cmd.OutOrStdout().Write(encoded.Bytes())
		return err
	}
	if err := os.WriteFile(filepath.Clean(output), encoded.Bytes(), 0o600); err != nil {
		return err
	}
	_, err = fmt.Fprintf(cmd.ErrOrStderr(), "wrote %d entries for %s keys under prefix %q at state height %d to %s\n",
		len(r.Entries), reserve.Modules[0].Module, reserve.KeyPrefix, r.StateHeight, output)
	return err
}

func readListReport(path string) (report, error) {
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return report{}, err
	}
	var r report
	if err := json.Unmarshal(data, &r); err != nil {
		return report{}, fmt.Errorf("%s: %w", path, err)
	}
	return r, nil
}

// reportSource names the backend of r and, when it read memiavl, the memiavl data it read.
func reportSource(r report) string {
	if r.MemiavlSource == "" {
		return r.Backend
	}
	return r.Backend + " " + r.MemiavlSource
}

// exportKVRepair builds the repair that makes production match the reserve for every key the two
// reports list, and checks that a node would load it.
func exportKVRepair(reserve, prod report, chainID, name string, targetRepairHeight int64, source string) (kvrepair.Repair, error) {
	if err := checkListPair(reserve, prod); err != nil {
		return kvrepair.Repair{}, err
	}
	if targetRepairHeight <= reserve.Version {
		return kvrepair.Repair{}, fmt.Errorf("--target-repair-height %d is not above the report height %d", targetRepairHeight, reserve.Version)
	}
	entries, err := listDiffEntries(reserve, prod)
	if err != nil {
		return kvrepair.Repair{}, err
	}
	if len(entries) == 0 {
		return kvrepair.Repair{}, errors.New("the reports list no differences")
	}
	r := kvrepair.Repair{
		Name:               name,
		ChainID:            chainID,
		TargetRepairHeight: targetRepairHeight,
		StateHeight:        reserve.Version,
		Source:             source,
		Entries:            entries,
	}
	if err := checkRepairLoads(r); err != nil {
		return kvrepair.Repair{}, err
	}
	return r, nil
}

// checkListPair returns an error unless reserve and prod are complete, clean lists of the same
// Cosmos module and key prefix at the same height, read from the memiavl store of a reserve and
// from a production node through the composite backend, or through the FlatKV backend once its
// migration is complete. A list with no key prefix must hold every row of the module, and the
// reserve list must hold the module's tree and at least one row.
func checkListPair(reserve, prod report) error {
	switch {
	case reserve.Backend != backendMemiavl:
		return fmt.Errorf("reserve report backend is %q, want %s", reserve.Backend, backendMemiavl)
	case prod.Backend != backendComposite && prod.Backend != backendFlatKV:
		return fmt.Errorf("production report backend is %q, want %s or %s", prod.Backend, backendComposite, backendFlatKV)
	case reserve.Version != prod.Version:
		return fmt.Errorf("reserve report is at height %d and production report at %d", reserve.Version, prod.Version)
	case reserve.KeyPrefix != prod.KeyPrefix:
		return fmt.Errorf("reserve report filters prefix %q and production report prefix %q", reserve.KeyPrefix, prod.KeyPrefix)
	case prod.Backend == backendFlatKV && prod.MigrationBoundary != migration.MigrationBoundaryComplete.String():
		return fmt.Errorf("production report reads only FlatKV at %s, so it leaves out the rows still in memiavl; "+
			"list the production node with --backend %s", prod.MigrationBoundary, backendComposite)
	}
	for _, side := range []struct {
		name   string
		report report
	}{{"reserve", reserve}, {"production", prod}} {
		r := side.report
		switch {
		case r.ListMatched == nil || r.Shards != nil:
			return fmt.Errorf("%s report is not a list; run it with --list", side.name)
		case uint64(len(r.Entries)) != *r.ListMatched:
			return fmt.Errorf("%s report lists %d of %d matched rows; run it with --list-limit 0",
				side.name, len(r.Entries), *r.ListMatched)
		case len(r.Modules) != 1 || !slices.Contains(cosmosModules(), r.Modules[0].Module):
			return fmt.Errorf("%s report does not list exactly one Cosmos module", side.name)
		case r.KeyPrefix == "" && *r.ListMatched != r.Modules[0].Count:
			// A seidb that predates key_prefix omits it even when --key-prefix filtered the list.
			return fmt.Errorf("%s report lists %d of the module's %d rows but records no key prefix; "+
				"produce both reports with a seidb that records key_prefix", side.name, *r.ListMatched, r.Modules[0].Count)
		case !r.Integrity.clean():
			return fmt.Errorf("%s report integrity is not clean (%+v); a repair file sets values and cannot fix it",
				side.name, r.Integrity)
		}
	}
	module := reserve.Modules[0].Module
	switch {
	case module != prod.Modules[0].Module:
		return fmt.Errorf("reserve report lists module %s and production report module %s",
			module, prod.Modules[0].Module)
	case slices.Contains(reserve.AbsentMemiavlTrees, module):
		return fmt.Errorf("reserve report has no memiavl tree for %s; check that it read the reserve", module)
	case len(reserve.Entries) == 0:
		return errors.New("reserve report lists no rows; a repair from it deletes every production " +
			"row under the prefix, so check that it read the reserve")
	}
	return nil
}

// listDiffEntries returns one entry, sorted by key, for every key that only one report lists or
// that the two reports list with different values. An entry sets the reserve value, or deletes
// the key when the reserve has no row, and states the production value as its old value.
func listDiffEntries(reserve, prod report) ([]kvrepair.Entry, error) {
	prefix, err := hex.DecodeString(reserve.KeyPrefix)
	if err != nil {
		return nil, fmt.Errorf("key prefix %q: %w", reserve.KeyPrefix, err)
	}
	reserveRows, err := listRows(reserve.Entries, prefix)
	if err != nil {
		return nil, fmt.Errorf("reserve report: %w", err)
	}
	prodRows, err := listRows(prod.Entries, prefix)
	if err != nil {
		return nil, fmt.Errorf("production report: %w", err)
	}
	module := reserve.Modules[0].Module
	var entries []kvrepair.Entry
	for key, reserveValue := range reserveRows {
		prodValue, ok := prodRows[key]
		if !ok || !bytes.Equal(reserveValue, prodValue) {
			entries = append(entries, repairEntry(module, []byte(key), reserveValue, prodValue))
		}
	}
	for key, prodValue := range prodRows {
		if _, ok := reserveRows[key]; !ok {
			entries = append(entries, repairEntry(module, []byte(key), nil, prodValue))
		}
	}
	sort.Slice(entries, func(i, j int) bool { return bytes.Compare(entries[i].Key, entries[j].Key) < 0 })
	return entries, nil
}

// listRows decodes the listed rows into values keyed by store key, and fails on a key outside
// prefix. A listed row with an empty value decodes to an empty, non-nil value.
func listRows(entries []entryReport, prefix []byte) (map[string][]byte, error) {
	rows := make(map[string][]byte, len(entries))
	for _, e := range entries {
		key, err := hex.DecodeString(e.Key)
		if err != nil {
			return nil, fmt.Errorf("key %q: %w", e.Key, err)
		}
		if len(key) == 0 {
			return nil, errors.New("a listed key is empty")
		}
		if !bytes.HasPrefix(key, prefix) {
			return nil, fmt.Errorf("key %X is outside the key prefix %X", key, prefix)
		}
		value, err := hex.DecodeString(e.Value)
		if err != nil {
			return nil, fmt.Errorf("key %X value %q: %w", key, e.Value, err)
		}
		if _, ok := rows[string(key)]; ok {
			return nil, fmt.Errorf("key %X is listed twice", key)
		}
		rows[string(key)] = append([]byte{}, value...)
	}
	return rows, nil
}

// repairEntry sets key in module to reserve, or deletes it when reserve is nil, and states prod as
// the old value, or the key as absent when prod is nil.
func repairEntry(module string, key, reserve, prod []byte) kvrepair.Entry {
	e := kvrepair.Entry{Store: module, Key: append(kvrepair.HexBytes{}, key...)}
	if reserve != nil {
		value := kvrepair.HexBytes(reserve)
		e.New = &value
	}
	if prod == nil {
		e.OldAbsent = true
	} else {
		value := kvrepair.HexBytes(prod)
		e.Old = &value
	}
	return e
}

// checkRepairLoads encodes r and returns an error unless a node would parse and validate the
// result.
func checkRepairLoads(r kvrepair.Repair) error {
	var encoded bytes.Buffer
	if err := kvrepair.Encode(&encoded, r); err != nil {
		return err
	}
	parsed, err := kvrepair.Parse(encoded.Bytes())
	if err != nil {
		return fmt.Errorf("the repair file does not parse: %w", err)
	}
	if err := parsed.Validate(func(store string) bool { return slices.Contains(cosmosModules(), store) }); err != nil {
		return fmt.Errorf("the repair file does not validate: %w", err)
	}
	return nil
}
