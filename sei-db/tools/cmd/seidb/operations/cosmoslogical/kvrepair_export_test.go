package cosmoslogical

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-db/common/keys"
	"github.com/sei-protocol/sei-chain/sei-db/common/kvrepair"
	"github.com/sei-protocol/sei-chain/sei-db/common/utils"
	"github.com/sei-protocol/sei-chain/sei-db/proto"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/sc/flatkv"
	flatkvconfig "github.com/sei-protocol/sei-chain/sei-db/state_db/sc/flatkv/config"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/sc/migration"
)

type listRow struct {
	key   string
	value string
}

func listReportOf(backend string, version int64, module string, rows ...listRow) report {
	matched := uint64(len(rows))
	r := report{
		Backend:     backend,
		Version:     version,
		Modules:     []moduleReport{{Module: module, Count: matched}},
		ListMatched: &matched,
	}
	for _, row := range rows {
		r.Entries = append(r.Entries, entryReport{
			Key:   hex.EncodeToString([]byte(row.key)),
			Value: hex.EncodeToString([]byte(row.value)),
		})
	}
	return r
}

func exportForTest(t *testing.T, reserve, prod report) []kvrepair.Entry {
	t.Helper()
	r, err := exportKVRepair(reserve, prod, "c", "r", reserve.Version+1, "test")
	require.NoError(t, err)
	return r.Entries
}

// bankEntry builds the expected entry for key; a nil newValue deletes the key and a nil oldValue
// states it as absent.
func bankEntry(key string, newValue, oldValue []byte) kvrepair.Entry {
	e := kvrepair.Entry{Store: keys.BankStoreKey, Key: kvrepair.HexBytes(key)}
	if newValue != nil {
		v := kvrepair.HexBytes(newValue)
		e.New = &v
	}
	if oldValue == nil {
		e.OldAbsent = true
	} else {
		v := kvrepair.HexBytes(oldValue)
		e.Old = &v
	}
	return e
}

func TestExportSetsDeletesAndCreatesKeys(t *testing.T) {
	reserve := listReportOf(backendMemiavl, 10, keys.BankStoreKey,
		listRow{"a", "1"}, listRow{"b", "2"}, listRow{"e", ""}, listRow{"s", "9"})
	prod := listReportOf(backendComposite, 10, keys.BankStoreKey,
		listRow{"a", "3"}, listRow{"c", "4"}, listRow{"d", ""}, listRow{"s", "9"})

	require.Equal(t, []kvrepair.Entry{
		bankEntry("a", []byte("1"), []byte("3")),
		bankEntry("b", []byte("2"), nil),
		bankEntry("c", nil, []byte("4")),
		bankEntry("d", nil, []byte{}),
		bankEntry("e", []byte{}, nil),
	}, exportForTest(t, reserve, prod), "an empty value differs from an absent key on both sides")
}

func TestExportRefusesInputs(t *testing.T) {
	valid := func() (report, report) {
		prod := listReportOf(backendFlatKV, 10, keys.BankStoreKey, listRow{"a", "2"})
		prod.MigrationBoundary = migration.MigrationBoundaryComplete.String()
		return listReportOf(backendMemiavl, 10, keys.BankStoreKey, listRow{"a", "1"}), prod
	}

	for name, tc := range map[string]struct {
		edit               func(reserve, prod *report)
		targetRepairHeight int64
		err                string
	}{
		"reserve is not memiavl": {
			edit: func(reserve, _ *report) { reserve.Backend = backendFlatKV },
			err:  "reserve report backend",
		},
		"production is memiavl": {
			edit: func(_, prod *report) { prod.Backend = backendMemiavl },
			err:  "production report backend",
		},
		"different heights": {
			edit: func(_, prod *report) { prod.Version = 11 },
			err:  "at height 10 and production report at 11",
		},
		"different prefixes": {
			edit: func(_, prod *report) { prod.KeyPrefix = "02" },
			err:  "prefix",
		},
		"flatkv production still migrating": {
			edit: func(_, prod *report) {
				boundary := migration.NewMigrationBoundary(keys.BankStoreKey, []byte("m"))
				prod.MigrationBoundary = boundary.String()
			},
			err: "list the production node with --backend composite",
		},
		"filtered list with no recorded prefix": {
			edit: func(reserve, _ *report) { reserve.Modules[0].Count = 5 },
			err:  "reserve report lists 1 of the module's 5 rows but records no key prefix",
		},
		"key outside the prefix": {
			edit: func(reserve, prod *report) { reserve.KeyPrefix, prod.KeyPrefix = "62", "62" },
			err:  "key 61 is outside the key prefix 62",
		},
		"not a list": {
			edit: func(_, prod *report) { prod.ListMatched, prod.Entries = nil, nil },
			err:  "production report is not a list",
		},
		"shard report": {
			edit: func(_, prod *report) { prod.Shards = []shardReport{{Shard: "61", Count: 1}} },
			err:  "production report is not a list",
		},
		"list cut off": {
			edit: func(reserve, _ *report) { matched := uint64(2); reserve.ListMatched = &matched },
			err:  "reserve report lists 1 of 2 matched rows",
		},
		"more than one module": {
			edit: func(reserve, _ *report) {
				reserve.Modules = append(reserve.Modules, moduleReport{Module: keys.StakingStoreKey})
			},
			err: "reserve report does not list exactly one Cosmos module",
		},
		"evm module": {
			edit: func(_, prod *report) { prod.Modules[0].Module = keys.EVMStoreKey },
			err:  "production report does not list exactly one Cosmos module",
		},
		"different modules": {
			edit: func(_, prod *report) { prod.Modules[0].Module = keys.StakingStoreKey },
			err:  "module bank and production report module staking",
		},
		"reserve tree absent": {
			edit: func(reserve, _ *report) { reserve.AbsentMemiavlTrees = []string{keys.BankStoreKey} },
			err:  "reserve report has no memiavl tree for bank",
		},
		"reserve lists no rows": {
			edit: func(reserve, _ *report) {
				matched := uint64(0)
				reserve.ListMatched, reserve.Entries, reserve.Modules[0].Count = &matched, nil, matched
			},
			err: "reserve report lists no rows",
		},
		"integrity not clean": {
			edit: func(_, prod *report) { prod.Integrity.KeysInBothStores = 1 },
			err:  "production report integrity is not clean",
		},
		"target repair height at the report height": {
			targetRepairHeight: 10,
			err:                "is not above the report height 10",
		},
		"no differences": {
			edit: func(reserve, prod *report) { prod.Entries = reserve.Entries },
			err:  "no differences",
		},
		"key listed twice": {
			edit: func(_, prod *report) {
				prod.Entries = append(prod.Entries, prod.Entries[0])
				matched := uint64(2)
				prod.ListMatched, prod.Modules[0].Count = &matched, matched
			},
			err: "listed twice",
		},
		"key not hex": {
			edit: func(_, prod *report) { prod.Entries[0].Key = "zz" },
			err:  `key "zz"`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			reserve, prod := valid()
			if tc.edit != nil {
				tc.edit(&reserve, &prod)
			}
			targetRepairHeight := tc.targetRepairHeight
			if targetRepairHeight == 0 {
				targetRepairHeight = 11
			}
			_, err := exportKVRepair(reserve, prod, "c", "r", targetRepairHeight, "test")
			require.ErrorContains(t, err, tc.err)
		})
	}
}

func TestCosmosKVRepairExportCommandWritesALoadableFile(t *testing.T) {
	dir := t.TempDir()
	writeReport := func(name string, r report) string {
		data, err := json.Marshal(r)
		require.NoError(t, err)
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, data, 0o600))
		return path
	}
	reservePath := writeReport("reserve.json", listReportOf(backendMemiavl, 10, keys.BankStoreKey, listRow{"a", "1"}))
	prodPath := writeReport("prod.json", listReportOf(backendComposite, 10, keys.BankStoreKey, listRow{"a", "2"}))
	output := filepath.Join(dir, "repair.json")

	cmd := CosmosKVRepairExportCmd()
	cmd.SetArgs([]string{"--reserve", reservePath, "--prod", prodPath, "--chain-id", "c", "--name", "r",
		"--target-repair-height", "11", "-o", output})
	var stderr bytes.Buffer
	cmd.SetErr(&stderr)
	require.NoError(t, cmd.Execute())
	require.Contains(t, stderr.String(), "wrote 1 entries for bank keys")

	data, err := os.ReadFile(output) //nolint:gosec // test-controlled path
	require.NoError(t, err)
	r, err := kvrepair.Parse(data)
	require.NoError(t, err)
	require.NoError(t, r.Validate(func(store string) bool { return slices.Contains(cosmosModules(), store) }))
	require.Equal(t, int64(10), r.StateHeight)
	require.Equal(t, int64(11), r.TargetRepairHeight)
	require.Contains(t, r.Source, "reserve memiavl")
}

// TestExportFromRealListReportsRepairsEveryDifference lists one module on a memiavl reserve and a
// FlatKV production store that diverged, exports a repair, applies its writes to both stores the
// way the handler does on every node, and checks that the lists then agree.
func TestExportFromRealListReportsRepairsEveryDifference(t *testing.T) {
	reserveHome := t.TempDir()
	reserveDir := utils.GetCosmosSCStorePath(reserveHome)
	prodCfg := flatkvconfig.DefaultTestConfig(t)

	initial := []*proto.KVPair{
		{Key: []byte("a"), Value: []byte("1")},
		{Key: []byte("b"), Value: []byte("2")},
		{Key: []byte("c"), Value: []byte("3")},
		{Key: []byte("e"), Value: []byte{}},
	}
	commitBank(t, reserveHome, prodCfg, initial, initial, &proto.NamedChangeSet{
		Name: migration.MigrationStore, Changeset: proto.ChangeSet{Pairs: []*proto.KVPair{{
			Key: []byte(migration.MigrationVersionKey), Value: binary.BigEndian.AppendUint64(nil, migration.Version2_FlatKVOnly),
		}}},
	})
	commitBank(t, reserveHome, prodCfg,
		[]*proto.KVPair{{Key: []byte("a"), Value: []byte("5")}},
		[]*proto.KVPair{
			{Key: []byte("a"), Value: []byte("4")},
			{Key: []byte("b"), Delete: true},
			{Key: []byte("d"), Value: []byte("7")},
			{Key: []byte("e"), Value: []byte("x")},
		})

	list := func(h int64) (report, report) {
		height := strconv.FormatInt(h, 10)
		reserve := requireDigest(t, map[string]string{"backend": backendMemiavl, "db-dir": reserveDir,
			"height": height, "memiavl-open-mode": openModeReplay, "module": keys.BankStoreKey, "list": "true", "list-limit": "0"})
		prod := requireDigest(t, map[string]string{"backend": backendFlatKV, "db-dir": prodCfg.DataDir,
			"height": height, "module": keys.BankStoreKey, "list": "true", "list-limit": "0"})
		require.Equal(t, h, reserve.Version)
		require.Equal(t, h, prod.Version)
		return reserve, prod
	}
	reserve, prod := list(2)
	r, err := exportKVRepair(reserve, prod, "c", "r", 3, "test")
	require.NoError(t, err)
	require.Len(t, r.Entries, 4, "a changed, b deleted, d created, e changed from an empty value")

	var repairWrites []*proto.KVPair
	for _, e := range r.Entries {
		pair := &proto.KVPair{Key: e.Key}
		if e.New == nil {
			pair.Delete = true
		} else {
			pair.Value = *e.New
		}
		repairWrites = append(repairWrites, pair)
	}
	commitBank(t, reserveHome, prodCfg, repairWrites, repairWrites)

	reserve, prod = list(3)
	require.Equal(t, reserve.Modules, prod.Modules)
	_, err = exportKVRepair(reserve, prod, "c", "r", 4, "test")
	require.ErrorContains(t, err, "no differences")
}

// TestExportAcceptsRealListsOfAMigratingNode requires the list reports of a node in
// migrate_cosmos and of a node that never migrated to pass the export checks, with no
// differences to repair.
func TestExportAcceptsRealListsOfAMigratingNode(t *testing.T) {
	fx := buildMigrationFixture(t)
	h := fx.cosmosStart + 2
	listFlags := func(flags map[string]string) map[string]string {
		flags["module"] = keys.BankStoreKey
		flags["list"] = "true"
		flags["list-limit"] = "0"
		flags["key-prefix"] = hex.EncodeToString(workloadKey(0)[:1])
		return flags
	}
	reserve := requireDigest(t, listFlags(referenceFlags(fx, h, openModeChangelog)))
	prod := requireDigest(t, listFlags(compositeFlags(fx, h, openModeChangelog)))
	require.Equal(t, "02", prod.KeyPrefix)
	require.NotEmpty(t, prod.Entries)

	_, err := exportKVRepair(reserve, prod, "c", "r", h+1, "test")
	require.ErrorContains(t, err, "no differences")
}

// commitBank commits one block to the reserve memiavl store under reserveHome and the production
// FlatKV store prodCfg names, with the bank writes each side is given and prodExtra on production;
// nil prodPairs gives production the reserve's writes. Both stores are closed when it returns.
func commitBank(t *testing.T, reserveHome string, prodCfg *flatkvconfig.Config, reservePairs, prodPairs []*proto.KVPair,
	prodExtra ...*proto.NamedChangeSet) {
	t.Helper()
	if prodPairs == nil {
		prodPairs = reservePairs
	}
	reserve := newTestMemiavlStore(t, reserveHome)
	require.NoError(t, reserve.ApplyChangeSets([]*proto.NamedChangeSet{{
		Name: keys.BankStoreKey, Changeset: proto.ChangeSet{Pairs: reservePairs},
	}}))
	_, err := reserve.Commit(reserve.Version() + 1)
	require.NoError(t, err)
	require.NoError(t, reserve.Close())

	wal, err := flatkv.OpenStateWAL(prodCfg)
	require.NoError(t, err)
	prod, err := flatkv.NewCommitStore(context.Background(), prodCfg, wal)
	require.NoError(t, err)
	require.NoError(t, prod.LoadLatest())
	require.NoError(t, prod.ApplyChangeSets(prod.Version()+1, append([]*proto.NamedChangeSet{{
		Name: keys.BankStoreKey, Changeset: proto.ChangeSet{Pairs: prodPairs},
	}}, prodExtra...)))
	_, err = prod.Commit(prod.Version() + 1)
	require.NoError(t, err)
	require.NoError(t, prod.FlushSnapshots())
	require.NoError(t, prod.Close())
}
