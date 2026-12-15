package mutation

import (
	"encoding/hex"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// mutationGoldenRecord regenerates the committed golden files instead of checking against them. Off by default, and
// refused outright on CI: see recordMutationGolden().
var mutationGoldenRecord = flag.Bool("mutation-golden-record", false,
	"rewrite the committed mutation golden files from this build instead of verifying against them")

// mutationGoldenFileV0 holds the version 0 encodings of goldenMutations(), back to back, hex encoded.
const mutationGoldenFileV0 = "testdata/mutations_v0.hex"

// mutationListGoldenFileV3 holds the list version 3 encoding of goldenMutations(), hex encoded.
const mutationListGoldenFileV3 = "testdata/mutation_list_v3.hex"

// goldenMutations returns the mutations pinned by the golden files. Used only by the golden tests, so that editing
// another test's fixtures cannot move the recorded bytes.
func goldenMutations() []Mutation {
	return []Mutation{
		{Key: []byte("insert"), NewValue: []byte("new")},
		{Key: []byte("update"), PreviousValue: []byte("old"), NewValue: []byte("new")},
		{Key: []byte("delete"), PreviousValue: []byte("old")},
		{Key: []byte("delete-absent")},
		{Key: []byte{}, PreviousValue: []byte{}, NewValue: []byte{}},
		{Key: []byte{0x00, 0xff, 0x80}, PreviousValue: []byte{0xde, 0xad}, NewValue: []byte{0xbe, 0xef, 0x00}},
	}
}

// TestMutationsGoldenFile_V0 requires this build to encode each mutation as the committed version 0 bytes, and to
// decode those bytes, as the body of a list version 2 encoding, back into the mutations they were recorded from.
func TestMutationsGoldenFile_V0(t *testing.T) {
	var serialized []byte
	for _, mutation := range goldenMutations() {
		serialized = append(serialized, mutation.Serialize()...)
	}

	if *mutationGoldenRecord {
		recordMutationGolden(t, mutationGoldenFileV0, serialized)
		return
	}

	want := readMutationGolden(t, mutationGoldenFileV0)
	require.Equal(t, want, serialized, "serialization differs from %s; if the change is intended, "+
		"re-record with -mutation-golden-record and review the diff", mutationGoldenFileV0)

	decoded, err := DeserializeMutations(append([]byte{mutationListVersion2}, want...))
	require.NoError(t, err)
	require.Equal(t, goldenMutations(), decoded)
}

// TestMutationListGoldenFile_V3 requires this build to produce the committed list version 3 bytes, and to decode them
// back into the mutations they were recorded from.
func TestMutationListGoldenFile_V3(t *testing.T) {
	serialized := mustSerializeMutations(t, goldenMutations())

	if *mutationGoldenRecord {
		recordMutationGolden(t, mutationListGoldenFileV3, serialized)
		return
	}

	want := readMutationGolden(t, mutationListGoldenFileV3)
	require.Equal(t, want, serialized, "serialization differs from %s; if the change is intended, "+
		"re-record with -mutation-golden-record and review the diff", mutationListGoldenFileV3)

	decoded, err := DeserializeMutations(want)
	require.NoError(t, err)
	require.Equal(t, goldenMutations(), decoded)
}

// readMutationGolden returns the bytes the golden file at path holds.
func readMutationGolden(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err, "read %s; record it with -mutation-golden-record", path)
	want, err := hex.DecodeString(strings.TrimSpace(string(data)))
	require.NoError(t, err)
	return want
}

// recordMutationGolden replaces the committed golden file at path with serialized.
//
// It refuses to run on CI. The recorded bytes are the only statement of what the format is expected to be, so a
// build that regenerated them as part of an ordinary test run would pass by agreeing with itself.
func recordMutationGolden(t *testing.T, path string, serialized []byte) {
	t.Helper()
	if os.Getenv("CI") != "" {
		t.Fatal("refusing to re-record a mutation golden file on CI: " +
			"the recorded bytes are the expected values, so a build that rewrites them verifies nothing")
	}
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
	require.NoError(t, os.WriteFile(path, []byte(hex.EncodeToString(serialized)+"\n"), 0o600))
	t.Logf("recorded %d mutations into %s — review the diff before committing", len(goldenMutations()), path)
}
