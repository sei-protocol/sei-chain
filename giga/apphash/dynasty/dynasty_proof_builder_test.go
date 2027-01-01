package dynasty

import (
	"fmt"
	"math/rand"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/apphash/bud"
)

// requireBuildsAndVerifies requires the dynasty proof chain builds from the anchor of epoch start to verify to the
// validator set of epoch end, before and after a serialization round trip, and returns it.
func requireBuildsAndVerifies(t testing.TB, chain *testChain, start int, end int) *DynastyProof {
	t.Helper()

	endEpoch := uint64(end) //nolint:gosec // G115 - end is small
	proof, err := BuildDynastyProof(testChainID, chain.sets[start], endEpoch, chain.proofs)
	require.NoError(t, err, "anchor %d end %d", start, end)
	proven, err := proof.Verify(testChainID, chain.sets[start])
	require.NoError(t, err, "anchor %d end %d", start, end)
	require.Equal(t, chain.sets[end], proven, "anchor %d end %d", start, end)

	serialized, err := proof.Serialize()
	require.NoError(t, err)
	deserialized, err := DeserializeDynastyProof(serialized)
	require.NoError(t, err)
	require.Equal(t, proof, deserialized)
	proven, err = deserialized.Verify(testChainID, chain.sets[start])
	require.NoError(t, err, "anchor %d end %d", start, end)
	require.Equal(t, chain.sets[end], proven, "anchor %d end %d", start, end)
	return proof
}

func TestBuildDynastyProofEveryAnchorAndEnd(t *testing.T) {
	histories := map[string][]map[uint64]uint64{
		"stable":   stableMemberships(8),
		"sliding":  slidingMemberships(8),
		"turnover": turnoverMemberships(8),
	}
	rng := rand.New(rand.NewSource(7))
	for i := 0; i < 4; i++ {
		histories[fmt.Sprintf("random %d", i)] = randomMemberships(rng, 8)
	}
	for name, memberships := range histories {
		t.Run(name, func(t *testing.T) {
			chain := newTestChain(t, memberships)
			for start := 0; start < len(chain.sets); start++ {
				for end := start + 1; end < len(chain.sets); end++ {
					proof := requireBuildsAndVerifies(t, chain, start, end)
					require.LessOrEqual(t, len(proof.Entries()), end-start)
				}
			}
		})
	}
}

func TestBuildDynastyProofSkipsWhileQuorumHolds(t *testing.T) {
	t.Run("stable set needs one entry", func(t *testing.T) {
		chain := newTestChain(t, stableMemberships(10))
		proof := requireBuildsAndVerifies(t, chain, 0, 9)
		require.Len(t, proof.Entries(), 1)
		require.Equal(t, uint64(8), proof.Entries()[0].StateProof().AppHashData().Epoch())
	})
	t.Run("sliding set needs every other entry", func(t *testing.T) {
		chain := newTestChain(t, slidingMemberships(10))
		proof := requireBuildsAndVerifies(t, chain, 0, 9)
		var epochs []uint64
		for _, entry := range proof.Entries() {
			epochs = append(epochs, entry.StateProof().AppHashData().Epoch())
		}
		require.Equal(t, []uint64{1, 3, 5, 7, 8}, epochs)
	})
	t.Run("full turnover needs every entry", func(t *testing.T) {
		chain := newTestChain(t, turnoverMemberships(6))
		proof := requireBuildsAndVerifies(t, chain, 0, 5)
		require.Len(t, proof.Entries(), 5)
	})
}

func TestBuildDynastyProofPrunesNonMemberSignatures(t *testing.T) {
	chain := newTestChain(t, slidingMemberships(6))
	proof := requireBuildsAndVerifies(t, chain, 0, 5)

	current := chain.sets[0]
	for i, entry := range proof.Entries() {
		for _, signature := range entry.Signatures() {
			require.True(t, current.IsSigner(signature), "entry %d", i)
		}
		next, err := provenValidatorSet(entry)
		require.NoError(t, err)
		current = next
	}
	stored := chain.proofs[proof.Entries()[0].StateProof().AppHashData().Epoch()]
	require.Less(t, len(proof.Entries()[0].Signatures()), len(stored.Signatures()))
}

func TestBuildDynastyProofRejectsMissingOrShortProofs(t *testing.T) {
	chain := newTestChain(t, turnoverMemberships(5))

	_, err := BuildDynastyProof(testChainID, chain.sets[2], 2, chain.proofs)
	require.Error(t, err, "end epoch not after the anchor's")

	missing := make(map[uint64]*bud.SignedStateProof)
	for epoch, proof := range chain.proofs {
		if epoch != 2 {
			missing[epoch] = proof
		}
	}
	_, err = BuildDynastyProof(testChainID, chain.sets[0], 4, missing)
	require.Error(t, err, "missing proof")

	short := make(map[uint64]*bud.SignedStateProof)
	for epoch, proof := range chain.proofs {
		short[epoch] = proof
	}
	short[1] = newEpochProof(t, epochBlock{
		chainID:   testChainID,
		epoch:     1,
		key:       ValidatorSetKey(),
		payload:   validatorSetPayload(chain.sets[2]),
		valueForm: bud.RawValue,
	}, signersOf(chain.sets[1])[:1])
	_, err = BuildDynastyProof(testChainID, chain.sets[0], 4, short)
	require.Error(t, err, "proof short of quorum")
}
