package dynasty

import (
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/apphash/validatorset"
)

// recordDynastyGolden rewrites the current version's golden file from this build instead of verifying against it.
// Refused on CI: see writeDynastyGoldenFile().
var recordDynastyGolden = flag.Bool("dynasty-golden-record", false,
	"rewrite the current version's dynasty proof golden file from this build instead of verifying against it")

const (
	// dynastyGoldenSeed drives the random history of the recorded proofs.
	dynastyGoldenSeed = 0xd1_0a57_5eed

	// dynastyGoldenDir holds one golden file per dynasty proof version.
	dynastyGoldenDir = "testdata/golden"
)

// dynastyGoldenFile is the contents of one golden file.
type dynastyGoldenFile struct {
	// The dynasty proof version every proof in this file was produced under.
	DynastyProofVersion uint8 `json:"dynastyProofVersion"`

	// The recorded proofs.
	Records []dynastyGoldenRecord `json:"records"`
}

// dynastyGoldenRecord is one recorded dynasty proof, the history it was built from, and what it proves. Byte fields
// are lowercase hex.
type dynastyGoldenRecord struct {
	// The members of each epoch of the history, each a test signer seed mapped to its weight.
	Memberships []map[uint64]uint64 `json:"memberships"`

	// The serialized validator set the proof starts from.
	Anchor string `json:"anchor"`

	// The serialized dynasty proof.
	Proof string `json:"proof"`

	// The serialized validator set the proof proves.
	Proven string `json:"proven"`
}

func TestDynastyGolden(t *testing.T) {
	if *recordDynastyGolden {
		recordDynastyGoldenFile(t)
		return
	}

	paths, err := filepath.Glob(filepath.Join(dynastyGoldenDir, "*.json"))
	require.NoError(t, err)
	require.NotEmpty(t, paths, "no golden files in %s", dynastyGoldenDir)

	for _, path := range paths {
		t.Run(filepath.Base(path), func(t *testing.T) {
			file := readDynastyGoldenFile(t, path)
			require.Equal(t, dynastyGoldenFilePath(file.DynastyProofVersion), path,
				"golden file names a different version")
			require.NotEmpty(t, file.Records)
			for i, record := range file.Records {
				verifyDynastyGoldenRecord(t, i, file.DynastyProofVersion == dynastyProofVersion, record)
			}
		})
	}
}

// TestCurrentVersionHasDynastyGoldenFile requires a golden file for the dynasty proof version this build produces.
func TestCurrentVersionHasDynastyGoldenFile(t *testing.T) {
	path := dynastyGoldenFilePath(dynastyProofVersion)
	_, err := os.Stat(path)
	require.NoError(t, err, "no golden file for the current version; record %s with -dynasty-golden-record", path)
}

// verifyDynastyGoldenRecord requires the recorded proof to verify from the recorded anchor to the recorded proven
// set. A record of the current version must also be reproduced by BuildDynastyProof() from its history.
func verifyDynastyGoldenRecord(
	t *testing.T,
	// The position of the record in its golden file.
	index int,
	// Whether the record's golden file is of the version this build produces.
	current bool,
	// The record to verify.
	record dynastyGoldenRecord,
) {
	t.Helper()

	anchor, err := validatorset.DeserializeValidatorSet(decodeDynastyGoldenHex(t, record.Anchor))
	require.NoError(t, err, "record %d", index)
	proof, err := DeserializeDynastyProof(decodeDynastyGoldenHex(t, record.Proof))
	require.NoError(t, err, "record %d", index)
	proven, err := proof.Verify(testChainID, anchor)
	require.NoError(t, err, "record %d", index)
	require.Equal(t, record.Proven, hex.EncodeToString(proven.Serialize()), "record %d", index)

	if !current {
		return
	}
	chain := newTestChain(t, record.Memberships)
	rebuilt, err := BuildDynastyProof(testChainID, chain.sets[anchor.Epoch()], proof.EndEpoch(), chain.proofs)
	require.NoError(t, err, "record %d", index)
	serialized, err := rebuilt.Serialize()
	require.NoError(t, err, "record %d", index)
	require.Equal(t, record.Proof, hex.EncodeToString(serialized), "record %d", index)
}

// decodeDynastyGoldenHex decodes a recorded hex field.
func decodeDynastyGoldenHex(t *testing.T, recorded string) []byte {
	t.Helper()

	decoded, err := hex.DecodeString(recorded)
	require.NoError(t, err)
	return decoded
}

// dynastyGoldenFilePath returns the path of the golden file of a dynasty proof version.
func dynastyGoldenFilePath(
	// The dynasty proof version of the golden file.
	version uint8,
) string {
	return filepath.Join(dynastyGoldenDir, fmt.Sprintf("dynasty-proof-v%d.json", version))
}

// readDynastyGoldenFile parses a committed golden file.
func readDynastyGoldenFile(t *testing.T, path string) dynastyGoldenFile {
	t.Helper()

	content, err := os.ReadFile(path)
	require.NoError(t, err)
	var file dynastyGoldenFile
	require.NoError(t, json.Unmarshal(content, &file), "parsing %s", path)
	return file
}

// recordDynastyGoldenFile rewrites the current version's golden file from fixed and seeded random histories.
func recordDynastyGoldenFile(t *testing.T) {
	t.Helper()

	rng := rand.New(rand.NewSource(dynastyGoldenSeed))
	random := randomMemberships(rng, 8)
	file := dynastyGoldenFile{
		DynastyProofVersion: dynastyProofVersion,
		Records: []dynastyGoldenRecord{
			newDynastyGoldenRecord(t, stableMemberships(4), 0, 3),
			newDynastyGoldenRecord(t, slidingMemberships(7), 0, 6),
			newDynastyGoldenRecord(t, slidingMemberships(7), 2, 3),
			newDynastyGoldenRecord(t, turnoverMemberships(4), 0, 3),
			newDynastyGoldenRecord(t, random, 0, 7),
			newDynastyGoldenRecord(t, random, 3, 6),
		},
	}
	writeDynastyGoldenFile(t, dynastyGoldenFilePath(dynastyProofVersion), file)
}

// newDynastyGoldenRecord returns the golden record of the dynasty proof of a history from the anchor of epoch start
// to the validator set of epoch end.
func newDynastyGoldenRecord(t *testing.T, memberships []map[uint64]uint64, start int, end int) dynastyGoldenRecord {
	t.Helper()

	chain := newTestChain(t, memberships)
	proof := requireBuildsAndVerifies(t, chain, start, end)
	serialized, err := proof.Serialize()
	require.NoError(t, err)
	return dynastyGoldenRecord{
		Memberships: memberships,
		Anchor:      hex.EncodeToString(chain.sets[start].Serialize()),
		Proof:       hex.EncodeToString(serialized),
		Proven:      hex.EncodeToString(chain.sets[end].Serialize()),
	}
}

// writeDynastyGoldenFile writes a golden file. It refuses to run on CI.
func writeDynastyGoldenFile(t *testing.T, path string, file dynastyGoldenFile) {
	t.Helper()

	if os.Getenv("CI") != "" {
		t.Fatal("refusing to rewrite a dynasty proof golden file on CI: " +
			"the recorded values are the expected values, so a build that rewrites them verifies nothing")
	}
	content, err := json.MarshalIndent(file, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, append(content, '\n'), 0o644))
	t.Logf("recorded %d records into %s; review the diff before committing", len(file.Records), path)
}
