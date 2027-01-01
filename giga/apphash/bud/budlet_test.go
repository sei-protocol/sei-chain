package bud

import (
	"bytes"
	"fmt"
	"math/rand"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

// randomBudlets returns count budlets with distinct random keys, sorted by key.
func randomBudlets(t *testing.T, rng *rand.Rand, count int) []*Budlet {
	t.Helper()

	seen := make(map[string]bool, count)
	budlets := make([]*Budlet, 0, count)
	for len(budlets) < count {
		key := make([]byte, 1+rng.Intn(16))
		_, _ = rng.Read(key)
		if seen[string(key)] {
			continue
		}
		seen[string(key)] = true

		notModifiedSince := rng.Uint64() >> rng.Intn(64)
		budlet, err := NewBudlet(key, randomBudletValue(rng), randomBudletValue(rng), notModifiedSince)
		require.NoError(t, err)
		budlets = append(budlets, budlet)
	}
	slices.SortFunc(budlets, func(a *Budlet, b *Budlet) int {
		return bytes.Compare(a.Key(), b.Key())
	})
	return budlets
}

// randomBudletValue returns a non-nil value of 0 to 32 random bytes.
func randomBudletValue(rng *rand.Rand) []byte {
	value := make([]byte, rng.Intn(33))
	_, _ = rng.Read(value)
	return value
}

// newTestBudlet returns NewBudlet(), failing the test on an error.
func newTestBudlet(t *testing.T, key string, value []byte, previousValue []byte, notModifiedSince uint64) *Budlet {
	t.Helper()

	budlet, err := NewBudlet([]byte(key), value, previousValue, notModifiedSince)
	require.NoError(t, err)
	return budlet
}

// threeBudlets returns a small block of budlets, sorted by key.
func threeBudlets(t *testing.T) []*Budlet {
	t.Helper()

	return []*Budlet{
		newTestBudlet(t, "evm/a", []byte{0x01}, []byte{0x09}, 3),
		newTestBudlet(t, "evm/b", []byte{0x02, 0x03}, []byte{}, 0),
		newTestBudlet(t, "evm/c", []byte{}, []byte{0x04}, 9),
	}
}

func TestNewBudletRejectsEmptyKey(t *testing.T) {
	_, err := NewBudlet(nil, []byte{0x01}, []byte{}, 0)
	require.Error(t, err)
	_, err = NewBudlet([]byte{}, []byte{0x01}, []byte{}, 0)
	require.Error(t, err)
}

func TestBudletSerializationRoundTrip(t *testing.T) {
	rng := rand.New(rand.NewSource(4))
	for _, budlet := range randomBudlets(t, rng, 64) {
		deserialized, err := DeserializeBudlet(budlet.Serialize())
		require.NoError(t, err)
		require.Equal(t, budlet, deserialized)
	}
}

func TestDeserializeBudletRejectsMalformedInput(t *testing.T) {
	valid := newTestBudlet(t, "evm/a", []byte{0xaa, 0xbb}, []byte{0xcc}, 7).Serialize()
	_, err := DeserializeBudlet(valid)
	require.NoError(t, err)

	testCases := map[string][]byte{
		"empty key":     slices.Concat([]byte{0, 0, 0, 0}, valid[4+len("evm/a"):]),
		"trailing byte": append(bytes.Clone(valid), 0),
	}
	for length := 0; length < len(valid); length++ {
		testCases[fmt.Sprintf("truncated to %d bytes", length)] = valid[:length]
	}
	for name, data := range testCases {
		t.Run(name, func(t *testing.T) {
			_, err := DeserializeBudlet(data)
			require.Error(t, err)
		})
	}
}

func TestBudletLeafIsTheSameInEveryValueForm(t *testing.T) {
	rng := rand.New(rand.NewSource(5))
	forms := []ValueForm{RawValue, HashedValue}
	for _, budlet := range randomBudlets(t, rng, 32) {
		want, _ := budLeafHash(budlet, nil)
		for _, valueForm := range forms {
			for _, previousValueForm := range forms {
				carried, err := budlet.withValueForms(valueForm, previousValueForm)
				require.NoError(t, err)
				got, _ := budLeafHash(carried, nil)
				require.Equal(t, want, got, "forms %d %d", valueForm, previousValueForm)

				deserialized, err := DeserializeBudlet(carried.Serialize())
				require.NoError(t, err)
				require.Equal(t, carried, deserialized)
			}
		}
	}
}

func TestBudletInHashedFormHidesItsPayload(t *testing.T) {
	budlet := newTestBudlet(t, "evm/a", []byte{0xaa, 0xbb}, []byte{0xcc}, 7)
	hashed, err := budlet.withValueForms(HashedValue, RawValue)
	require.NoError(t, err)

	_, raw := hashed.Value()
	require.False(t, raw)
	require.Equal(t, budlet.ValueHash(), hashed.ValueHash())
	previousValue, raw := hashed.PreviousValue()
	require.True(t, raw)
	require.Equal(t, []byte{0xcc}, previousValue)
}

func TestWithValueFormsRejectsUnavailableOrUnknownForms(t *testing.T) {
	budlet := newTestBudlet(t, "evm/a", []byte{0xaa}, []byte{0xbb}, 7)
	hashed, err := budlet.withValueForms(HashedValue, HashedValue)
	require.NoError(t, err)

	_, err = hashed.withValueForms(RawValue, HashedValue)
	require.Error(t, err)
	_, err = hashed.withValueForms(HashedValue, RawValue)
	require.Error(t, err)
	_, err = budlet.withValueForms(2, RawValue)
	require.Error(t, err)
	_, err = budlet.withValueForms(RawValue, 2)
	require.Error(t, err)
	_, _, err = NewBUDProof([]*Budlet{hashed}, []byte("evm/a"), RawValue, RawValue)
	require.Error(t, err)
}

func TestDeserializeBudletRejectsMalformedValueForms(t *testing.T) {
	hashed, err := newTestBudlet(t, "evm/a", []byte{0xaa}, []byte{0xbb}, 7).withValueForms(HashedValue, HashedValue)
	require.NoError(t, err)
	valid := hashed.Serialize()
	valueFormOffset := 4 + len("evm/a")

	unknownForm := bytes.Clone(valid)
	unknownForm[valueFormOffset] = 2
	_, err = DeserializeBudlet(unknownForm)
	require.Error(t, err)

	for length := valueFormOffset; length < len(valid); length++ {
		_, err := DeserializeBudlet(valid[:length])
		require.Error(t, err, "truncated to %d bytes", length)
	}
}
