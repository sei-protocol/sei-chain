package mutation

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

func sampleMutations() []Mutation {
	return []Mutation{
		{Key: []byte("insert"), NewValue: []byte("new")},
		{Key: []byte("update"), PreviousValue: []byte("old"), NewValue: []byte("new")},
		{Key: []byte("delete"), PreviousValue: []byte("old")},
		{Key: []byte("delete-absent")},
		{Key: []byte{}, PreviousValue: []byte{}, NewValue: []byte{}},
	}
}

func TestMutationRoundTrip(t *testing.T) {
	tests := []struct {
		name     string
		mutation Mutation
	}{
		{
			name:     "insert",
			mutation: Mutation{Key: []byte("key"), NewValue: []byte("new")},
		},
		{
			name:     "update",
			mutation: Mutation{Key: []byte("key"), PreviousValue: []byte("old"), NewValue: []byte("new")},
		},
		{
			name:     "delete",
			mutation: Mutation{Key: []byte("key"), PreviousValue: []byte("old")},
		},
		{
			name:     "delete of absent key",
			mutation: Mutation{Key: []byte("key")},
		},
		{
			name:     "empty key",
			mutation: Mutation{Key: []byte{}, NewValue: []byte("new")},
		},
		{
			name:     "present but empty values",
			mutation: Mutation{Key: []byte("key"), PreviousValue: []byte{}, NewValue: []byte{}},
		},
		{
			name: "large values",
			mutation: Mutation{
				Key:           bytes.Repeat([]byte{0xab}, 1000),
				PreviousValue: bytes.Repeat([]byte{0xcd}, 100_000),
				NewValue:      bytes.Repeat([]byte{0xef}, 70_000),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data := tt.mutation.Serialize()
			decoded, consumed, err := DeserializeMutation(data)
			require.NoError(t, err)
			require.Equal(t, tt.mutation, *decoded)
			require.Equal(t, len(data), consumed)
		})
	}
}

func TestMutationSerializedLayout(t *testing.T) {
	mutation := Mutation{Key: []byte("k"), PreviousValue: []byte("pv"), NewValue: []byte("nv")}
	expected := []byte{
		0,          // version
		0, 0, 0, 1, // key length
		'k',
		1,          // previous value present
		0, 0, 0, 2, // previous value length
		'p', 'v',
		1,          // new value present
		0, 0, 0, 2, // new value length
		'n', 'v',
	}
	require.Equal(t, expected, mutation.Serialize())
}

func TestDeserializeMutationIgnoresTrailingData(t *testing.T) {
	mutation := Mutation{Key: []byte("key"), PreviousValue: []byte("old"), NewValue: []byte("new")}
	serialized := mutation.Serialize()
	data := append(bytes.Clone(serialized), 0xff, 0xff, 0xff)

	decoded, consumed, err := DeserializeMutation(data)
	require.NoError(t, err)
	require.Equal(t, mutation, *decoded)
	require.Equal(t, len(serialized), consumed)
}

func TestDeserializeMutationRejectsTruncatedData(t *testing.T) {
	mutation := Mutation{Key: []byte("key"), PreviousValue: []byte("old"), NewValue: []byte("new")}
	data := mutation.Serialize()

	for length := 0; length < len(data); length++ {
		_, _, err := DeserializeMutation(data[:length])
		require.Error(t, err, "truncated to %d bytes", length)
	}
}

func TestDeserializeMutationRejectsInvalidData(t *testing.T) {
	valid := (&Mutation{Key: []byte("k"), PreviousValue: []byte("pv"), NewValue: []byte("nv")}).Serialize()

	// Byte offsets into valid; see TestMutationSerializedLayout.
	const (
		versionOffset              = 0
		previousValuePresentOffset = 6
		newValuePresentOffset      = 13
	)

	tests := []struct {
		name   string
		mutate func(data []byte)
	}{
		{
			name:   "unsupported version",
			mutate: func(data []byte) { data[versionOffset] = 1 },
		},
		{
			name:   "invalid previous value present byte",
			mutate: func(data []byte) { data[previousValuePresentOffset] = 2 },
		},
		{
			name:   "invalid new value present byte",
			mutate: func(data []byte) { data[newValuePresentOffset] = 2 },
		},
		{
			name:   "previous value not present but has length",
			mutate: func(data []byte) { data[previousValuePresentOffset] = 0 },
		},
		{
			name:   "new value not present but has length",
			mutate: func(data []byte) { data[newValuePresentOffset] = 0 },
		},
		{
			name:   "key length past end of data",
			mutate: func(data []byte) { data[1] = 0xff },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data := bytes.Clone(valid)
			tt.mutate(data)
			_, _, err := DeserializeMutation(data)
			require.Error(t, err)
		})
	}
}

func TestMutationsRoundTrip(t *testing.T) {
	tests := []struct {
		name      string
		mutations []Mutation
	}{
		{name: "empty", mutations: []Mutation{}},
		{name: "one", mutations: sampleMutations()[:1]},
		{name: "several", mutations: sampleMutations()},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			decoded, err := DeserializeMutations(mustSerializeMutations(t, tt.mutations))
			require.NoError(t, err)
			require.Equal(t, tt.mutations, decoded)
		})
	}
}

func TestSerializeMutationsConcatenatesMutations(t *testing.T) {
	mutations := sampleMutations()
	expected := []byte{mutationListVersion3}
	expected = binary.BigEndian.AppendUint32(expected, uint32(len(mutations)))
	for i := range mutations {
		expected = append(expected, mutations[i].Serialize()...)
	}
	require.Equal(t, expected, mustSerializeMutations(t, mutations))
}

func TestSerializeMutationsRejectsAnOversizedList(t *testing.T) {
	mutations := []Mutation{{Key: []byte("key"), NewValue: make([]byte, maxSerializedMutationListSize)}}
	_, err := SerializeMutations(mutations)
	require.ErrorContains(t, err, "above the limit")
}

func TestDeserializeMutationsReadsListVersion2(t *testing.T) {
	mutations := sampleMutations()
	data := []byte{mutationListVersion2}
	for i := range mutations {
		data = append(data, mutations[i].Serialize()...)
	}
	decoded, err := DeserializeMutations(data)
	require.NoError(t, err)
	require.Equal(t, mutations, decoded)
}

func TestDeserializeMutationsReadsAnEmptyListVersion2(t *testing.T) {
	decoded, err := DeserializeMutations([]byte{mutationListVersion2})
	require.NoError(t, err)
	require.Empty(t, decoded)
}

func TestDeserializeMutationsRejectsEmptyData(t *testing.T) {
	_, err := DeserializeMutations(nil)
	require.ErrorContains(t, err, "missing list version")
}

func TestDeserializeMutationsRejectsAnUnknownListVersion(t *testing.T) {
	data := mustSerializeMutations(t, sampleMutations())
	data[0] = mutationListVersion3 + 1
	_, err := DeserializeMutations(data)
	require.ErrorContains(t, err, "unsupported mutation list version")
}

func TestDeserializeMutationsRejectsAnOversizedList(t *testing.T) {
	data := make([]byte, maxSerializedMutationListSize+1)
	data[0] = mutationListVersion3
	_, err := DeserializeMutations(data)
	require.ErrorContains(t, err, "above the limit")
}

func TestDeserializeMutationsRejectsACountTheDataCannotHold(t *testing.T) {
	data := binary.BigEndian.AppendUint32([]byte{mutationListVersion3}, math.MaxUint32)
	_, err := DeserializeMutations(data)
	require.ErrorContains(t, err, "cannot fit")
}

func TestDeserializeMutationsRejectsACountAboveTheMutationsPresent(t *testing.T) {
	data := mustSerializeMutations(t, sampleMutations())
	binary.BigEndian.PutUint32(data[mutationListVersionLength:], uint32(len(sampleMutations())+1))
	_, err := DeserializeMutations(data)
	require.ErrorContains(t, err, fmt.Sprintf("failed to deserialize mutation %d", len(sampleMutations())))
}

func TestDeserializeMutationsRejectsTruncatedFinalMutation(t *testing.T) {
	data := mustSerializeMutations(t, sampleMutations())
	_, err := DeserializeMutations(data[:len(data)-1])
	require.Error(t, err)
}

func TestDeserializeMutationsRejectsTrailingData(t *testing.T) {
	data := append(mustSerializeMutations(t, sampleMutations()), 0)
	_, err := DeserializeMutations(data)
	require.Error(t, err)
}

// mustSerializeMutations returns the encoding of mutations, failing the test if it cannot be serialized.
func mustSerializeMutations(t *testing.T, mutations []Mutation) []byte {
	data, err := SerializeMutations(mutations)
	require.NoError(t, err)
	return data
}
