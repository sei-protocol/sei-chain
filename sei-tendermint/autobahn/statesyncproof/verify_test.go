package statesyncproof

import (
	"testing"

	"github.com/sei-protocol/sei-chain/giga/apphash"
	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

// verifyRoad is the first road of epoch 0 of the registries that verifyTest builds.
const verifyRoad types.RoadHeight = 5

// verifyTest is the genesis epoch registry of a chain and the keys of its committee.
type verifyTest struct {
	rng      utils.Rng
	keys     []types.SecretKey
	registry *types.EpochRegistry
}

func newVerifyTest(t *testing.T, rng utils.Rng) *verifyTest {
	t.Helper()
	keys := make([]types.SecretKey, 4)
	weights := make(map[types.PublicKey]uint64, len(keys))
	for i := range keys {
		keys[i] = types.GenSecretKey(rng)
		weights[keys[i].Public()] = 1
	}
	epochParams := types.DefaultEpochParams()
	epochParamsBuilder := epochParams.ToBuilder()
	epochParamsBuilder.EpochLength = 10
	epochParams = utils.OrPanic1(epochParamsBuilder.Build())
	registry, err := types.GenesisRegistry(types.TestChainID, weights, verifyRoad, epochParams)
	require.NoError(t, err)
	return &verifyTest{rng: rng, keys: keys, registry: registry}
}

// proof returns a state sync proof file of verifyRoad that the committee signs for record.
func (v *verifyTest) proof(t *testing.T, record *apphash.AppHashData) []byte {
	t.Helper()
	data, err := EncodeWithKeysForTesting(v.rng, v.registry.Epochs()[0], v.keys, record)
	require.NoError(t, err)
	return data
}

// record returns an app hash record of verifyRoad.
func (v *verifyTest) record() *apphash.AppHashData {
	return genAppHashData(v.rng, verifyRoad)
}

func TestDecodeAndVerifyReturnsTheProofWithItsAppHashRecord(t *testing.T) {
	v := newVerifyTest(t, utils.TestRng())
	record := v.record()

	proof, err := DecodeAndVerify(types.TestChainID, v.registry, v.proof(t, record), verifyRoad)
	require.NoError(t, err)
	require.Equal(t, verifyRoad, proof.Height())
	require.Equal(t, record, proof.AppHashData())
}

func TestDecodeAndVerifyRejectsAProofOfAnotherCommittee(t *testing.T) {
	rng := utils.TestRng()
	v := newVerifyTest(t, rng)
	other := newVerifyTest(t, rng)

	// The proof differs from one that DecodeAndVerify accepts only in the committee that signs it.
	_, err := DecodeAndVerify(types.TestChainID, v.registry, other.proof(t, v.record()), verifyRoad)
	require.Error(t, err)
}

func TestDecodeAndVerifyRejectsARoadOutsideTheRegistry(t *testing.T) {
	v := newVerifyTest(t, utils.TestRng())

	_, err := DecodeAndVerify(types.TestChainID, v.registry, v.proof(t, v.record()), verifyRoad-1)
	require.ErrorIs(t, err, errNoEpoch)
}

func TestDecodeAndVerifyRejectsAFileOfAnotherRoad(t *testing.T) {
	v := newVerifyTest(t, utils.TestRng())

	// The epoch of verifyRoad also holds the next road, so only the road of the file is wrong.
	_, err := DecodeAndVerify(types.TestChainID, v.registry, v.proof(t, v.record()), verifyRoad+1)
	require.Error(t, err)
}
