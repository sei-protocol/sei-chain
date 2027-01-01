package dynasty

import (
	"bytes"
	"encoding/binary"
	"math/rand"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/apphash"
	"github.com/sei-protocol/sei-chain/giga/apphash/bud"
	"github.com/sei-protocol/sei-chain/giga/apphash/validatorset"
)

const (
	// testChainID is the EVM chain ID of the simulated chains.
	testChainID = 0x5e1

	// testEpochLength is the number of blocks in each epoch of the simulated chains.
	testEpochLength = 10
)

// testChain is a simulated chain: the validator set of each epoch, and the epoch proof the chain's last block of
// each epoch but the newest yields.
type testChain struct {
	// The validator set of each epoch, indexed by epoch.
	sets []*validatorset.ValidatorSet

	// The epoch proof of each epoch but the newest, keyed by epoch, signed by every member of that epoch's set.
	proofs map[uint64]*bud.SignedStateProof
}

// newTestChain returns the simulated chain whose epoch e has the members of memberships[e], each a test signer seed
// mapped to its weight.
func newTestChain(t testing.TB, memberships []map[uint64]uint64) *testChain {
	t.Helper()

	chain := &testChain{proofs: make(map[uint64]*bud.SignedStateProof)}
	for epoch, members := range memberships {
		chain.sets = append(chain.sets, newTestValidatorSet(t, uint64(epoch), members)) //nolint:gosec // G115
	}
	for epoch := 0; epoch+1 < len(chain.sets); epoch++ {
		e := uint64(epoch) //nolint:gosec // G115 - epoch is small
		payload := validatorSetPayload(chain.sets[epoch+1])
		chain.proofs[e] = newEpochProof(t, epochBlock{
			chainID:   testChainID,
			epoch:     e,
			key:       ValidatorSetKey(),
			payload:   payload,
			valueForm: bud.RawValue,
		}, signersOf(chain.sets[epoch]))
	}
	return chain
}

// newTestValidatorSet returns the validator set of epoch whose members are the test signers of the seeds in
// members, each with the weight it maps to.
func newTestValidatorSet(t testing.TB, epoch uint64, members map[uint64]uint64) *validatorset.ValidatorSet {
	t.Helper()

	validators := make([]validatorset.Validator, 0, len(members))
	for seed, weight := range members {
		validators = append(validators, validatorset.NewTestSigner(seed).Validator(weight))
	}
	set, err := validatorset.NewValidatorSet(epoch, validators)
	require.NoError(t, err)
	return set
}

// signersOf returns the test signers of set's members. Every member's key must be a test signer's of a seed below
// testSeedLimit.
func signersOf(set *validatorset.ValidatorSet) []validatorset.TestSigner {
	var signers []validatorset.TestSigner
	for seed := uint64(0); seed < testSeedLimit; seed++ {
		signer := validatorset.NewTestSigner(seed)
		if _, found := set.Validator(signer.PublicKey()); found {
			signers = append(signers, signer)
		}
	}
	return signers
}

// testSeedLimit bounds the test signer seeds the simulated chains use.
const testSeedLimit = 64

// validatorSetPayload returns the payload a budlet holds for the validator set row when it holds set: the misc
// value version followed by the serialized set.
func validatorSetPayload(set *validatorset.ValidatorSet) []byte {
	return append([]byte{0x00}, set.Serialize()...)
}

// epochBlock describes the last block of an epoch for newEpochProof() to build.
type epochBlock struct {
	// The EVM chain ID of the block.
	chainID uint64

	// The epoch the block is in. The block's height is the last of the epoch.
	epoch uint64

	// The key the epoch proof proves.
	key []byte

	// The payload the block writes to key.
	payload []byte

	// The form the epoch proof carries payload in.
	valueForm bud.ValueForm
}

// newEpochProof returns the signed state proof of block.key in block, signed by signers over the block's app vote.
func newEpochProof(t testing.TB, block epochBlock, signers []validatorset.TestSigner) *bud.SignedStateProof {
	t.Helper()

	height := block.epoch*testEpochLength + testEpochLength - 1
	written, err := bud.NewBudlet(block.key, block.payload, []byte{0x00, 0x01}, block.epoch*testEpochLength)
	require.NoError(t, err)
	budlets := []*bud.Budlet{written}
	for _, key := range []string{"evm/x", "evm/y", "misc/z"} {
		if bytes.Equal([]byte(key), block.key) {
			continue
		}
		other, err := bud.NewBudlet([]byte(key), binary.BigEndian.AppendUint64(nil, height), nil, 0)
		require.NoError(t, err)
		budlets = append(budlets, other)
	}
	slices.SortFunc(budlets, func(a *bud.Budlet, b *bud.Budlet) int {
		return bytes.Compare(a.Key(), b.Key())
	})
	treeHash, err := bud.ComputeBUDTreeHash(budlets)
	require.NoError(t, err)
	appHashData := apphash.NewAppHashData(block.chainID, height, block.epoch, [32]byte{0xa1}, [32]byte{0xb2},
		bud.ComputeBUDHash(uint64(len(budlets)), treeHash), [32]byte{0xd4}, [32]byte{0xe5})
	budProof, found, err := bud.NewBUDProof(budlets, block.key, block.valueForm, bud.HashedValue)
	require.NoError(t, err)
	require.True(t, found)
	stateProof, err := bud.NewBUDStateProof(appHashData, budProof)
	require.NoError(t, err)

	digest := bud.AppVoteDigest(appHashData)
	signatures := make([]validatorset.Signature, 0, len(signers))
	for _, signer := range signers {
		signatures = append(signatures, signer.Sign(digest[:]))
	}
	slices.SortFunc(signatures, func(a validatorset.Signature, b validatorset.Signature) int {
		return bytes.Compare(a.PublicKey(), b.PublicKey())
	})
	proof, err := bud.NewSignedStateProof(stateProof, signatures)
	require.NoError(t, err)
	return proof
}

// stableMemberships returns epochs epochs of the same four members of weight 10.
func stableMemberships(epochs int) []map[uint64]uint64 {
	memberships := make([]map[uint64]uint64, epochs)
	for epoch := range memberships {
		memberships[epoch] = map[uint64]uint64{1: 10, 2: 10, 3: 10, 4: 10}
	}
	return memberships
}

// slidingMemberships returns epochs epochs of four members of weight 10, where epoch e has the members of seeds e+1
// to e+4, so each epoch replaces one member of the one before it.
func slidingMemberships(epochs int) []map[uint64]uint64 {
	memberships := make([]map[uint64]uint64, epochs)
	for epoch := range memberships {
		first := uint64(epoch) + 1 //nolint:gosec // G115 - epoch is small
		memberships[epoch] = map[uint64]uint64{first: 10, first + 1: 10, first + 2: 10, first + 3: 10}
	}
	return memberships
}

// turnoverMemberships returns epochs epochs whose members are three new seeds each, so no epoch shares a member
// with another.
func turnoverMemberships(epochs int) []map[uint64]uint64 {
	memberships := make([]map[uint64]uint64, epochs)
	for epoch := range memberships {
		first := 3*uint64(epoch) + 1 //nolint:gosec // G115 - epoch is small
		memberships[epoch] = map[uint64]uint64{first: 5, first + 1: 7, first + 2: 9}
	}
	return memberships
}

// randomMemberships returns epochs epochs, each of 2 to 7 members drawn from 10 seeds with random weights, so
// members leave, rejoin and change weight.
func randomMemberships(rng *rand.Rand, epochs int) []map[uint64]uint64 {
	memberships := make([]map[uint64]uint64, epochs)
	for epoch := range memberships {
		members := make(map[uint64]uint64)
		for len(members) < 2+rng.Intn(6) {
			members[uint64(1+rng.Intn(10))] = uint64(1 + rng.Intn(100)) //nolint:gosec // G115 - small
		}
		memberships[epoch] = members
	}
	return memberships
}
