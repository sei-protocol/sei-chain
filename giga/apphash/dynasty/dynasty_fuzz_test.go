package dynasty

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// FuzzDeserializeDynastyProof requires DeserializeDynastyProof() never to panic, and every dynasty proof it accepts
// to serialize back to the same bytes and to verify, or fail to, without panicking.
func FuzzDeserializeDynastyProof(f *testing.F) {
	chain := newTestChain(f, slidingMemberships(7))
	for _, end := range []int{1, 3, 6} {
		serialized, err := requireBuildsAndVerifies(f, chain, 0, end).Serialize()
		require.NoError(f, err)
		f.Add(serialized)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		proof, err := DeserializeDynastyProof(data)
		if err != nil {
			return
		}
		serialized, err := proof.Serialize()
		require.NoError(t, err)
		require.Equal(t, data, serialized)
		_, _ = proof.Verify(testChainID, chain.sets[0])
	})
}
