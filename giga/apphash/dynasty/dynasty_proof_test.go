package dynasty

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/apphash/bud"
	"github.com/sei-protocol/sei-chain/giga/apphash/validatorset"
)

// serializedSignatureSize is the length of one serialized tagged Ed25519 signature: scheme, public key, signature.
const serializedSignatureSize = 1 + 32 + 64

// tamperFixture is a valid dynasty proof over a sliding history, and the chain it was built from.
type tamperFixture struct {
	// The chain the proof was built from.
	chain *testChain

	// The proof from the validator set of epoch 0 to that of epoch 6. Its entries are the epoch proofs of epochs 1,
	// 3 and 5, each signed by members of the set before it and by members that set does not hold.
	proof *DynastyProof
}

func newTamperFixture(t *testing.T) tamperFixture {
	t.Helper()

	chain := newTestChain(t, slidingMemberships(7))
	proof := requireBuildsAndVerifies(t, chain, 0, 6)
	require.Len(t, proof.Entries(), 3)
	return tamperFixture{chain: chain, proof: proof}
}

// withEntries returns the fixture's proof with entries in place of its own.
func (f tamperFixture) withEntries(t *testing.T, entries []*bud.SignedStateProof) *DynastyProof {
	t.Helper()

	proof, err := NewDynastyProof(f.proof.ChainID(), f.proof.StartEpoch(), f.proof.EndEpoch(), entries)
	require.NoError(t, err)
	return proof
}

// withEntry returns the fixture's proof with entry in place of its entry at index.
func (f tamperFixture) withEntry(t *testing.T, index int, entry *bud.SignedStateProof) *DynastyProof {
	t.Helper()

	entries := slices.Clone(f.proof.Entries())
	entries[index] = entry
	return f.withEntries(t, entries)
}

// withHeader returns the fixture's entries under another header.
func (f tamperFixture) withHeader(t *testing.T, chainID uint64, startEpoch uint64, endEpoch uint64) *DynastyProof {
	t.Helper()

	proof, err := NewDynastyProof(chainID, startEpoch, endEpoch, f.proof.Entries())
	require.NoError(t, err)
	return proof
}

// verifyingSet returns the validator set the fixture's proof verifies its entry at index against.
func (f tamperFixture) verifyingSet(t *testing.T, index int) *validatorset.ValidatorSet {
	t.Helper()

	if index == 0 {
		return f.chain.sets[0]
	}
	set, err := provenValidatorSet(f.proof.Entries()[index-1])
	require.NoError(t, err)
	return set
}

// entryBlock returns the description of the block of the fixture's entry at index, for a test to alter.
func (f tamperFixture) entryBlock(index int) epochBlock {
	epoch := f.proof.Entries()[index].StateProof().AppHashData().Epoch()
	return epochBlock{
		chainID:   testChainID,
		epoch:     epoch,
		key:       ValidatorSetKey(),
		payload:   validatorSetPayload(f.chain.sets[epoch+1]),
		valueForm: bud.RawValue,
	}
}

// signedByVerifyingSet returns the epoch proof of block signed by every member of the validator set the fixture's
// proof verifies its entry at index against, as an honest quorum of that set would sign it.
func (f tamperFixture) signedByVerifyingSet(t *testing.T, index int, block epochBlock) *bud.SignedStateProof {
	t.Helper()

	return newEpochProof(t, block, signersOf(f.verifyingSet(t, index)))
}

// withSignatures returns entry with signatures, sorted, in place of its own.
func withSignatures(
	t *testing.T,
	entry *bud.SignedStateProof,
	signatures []validatorset.Signature,
) *bud.SignedStateProof {
	t.Helper()

	slices.SortFunc(signatures, func(a validatorset.Signature, b validatorset.Signature) int {
		return bytes.Compare(a.PublicKey(), b.PublicKey())
	})
	proof, err := bud.NewSignedStateProof(entry.StateProof(), signatures)
	require.NoError(t, err)
	return proof
}

// withFlippedSignature returns entry with the first byte of its first signature flipped.
func withFlippedSignature(t *testing.T, entry *bud.SignedStateProof) *bud.SignedStateProof {
	t.Helper()

	signatures := slices.Clone(entry.Signatures())
	flipped := bytes.Clone(signatures[0].Bytes())
	flipped[0] ^= 1
	signature, err := validatorset.NewSignature(signatures[0].Scheme(), signatures[0].PublicKey(), flipped)
	require.NoError(t, err)
	signatures[0] = signature
	return withSignatures(t, entry, signatures)
}

// withEpoch returns a validator set with the members of set and the epoch epoch.
func withEpoch(t *testing.T, set *validatorset.ValidatorSet, epoch uint64) *validatorset.ValidatorSet {
	t.Helper()

	moved, err := validatorset.NewValidatorSet(epoch, set.Validators())
	require.NoError(t, err)
	return moved
}

func TestVerifyRejectsTamperedEntries(t *testing.T) {
	f := newTamperFixture(t)
	entries := f.proof.Entries()
	middle := entries[1]
	middleSignatures := middle.Signatures()
	middleDigest := bud.AppVoteDigest(middle.StateProof().AppHashData())
	outsider := validatorset.NewTestSigner(testSeedLimit - 1).Sign(middleDigest[:])
	withOutsider := append(slices.Clone(middleSignatures), outsider)
	nextEntry := f.chain.proofs[middle.StateProof().AppHashData().Epoch()+1]

	// The block writes the anchor's members as the next epoch's set, and keeps the honest block's signatures.
	substituted := f.entryBlock(1)
	substituted.payload = validatorSetPayload(withEpoch(t, f.chain.sets[0], substituted.epoch+1))
	substitutedEntry := withSignatures(t,
		f.signedByVerifyingSet(t, 1, substituted), slices.Clone(middleSignatures))

	// The block writes the set of two epochs after its own.
	skippedEpoch := f.entryBlock(1)
	skippedSet := withEpoch(t, f.chain.sets[skippedEpoch.epoch+1], skippedEpoch.epoch+2)
	skippedEpoch.payload = validatorSetPayload(skippedSet)

	hashedValue := f.entryBlock(1)
	hashedValue.valueForm = bud.HashedValue

	otherKey := f.entryBlock(1)
	otherKey.key = []byte("autobahn/other_row")

	otherChain := f.entryBlock(1)
	otherChain.chainID = testChainID + 1

	// The block is of the epoch before the verifying set's, and writes the verifying set's members.
	earlierEpoch := f.entryBlock(1)
	earlierEpoch.epoch = f.verifyingSet(t, 1).Epoch() - 1
	earlierEpoch.payload = validatorSetPayload(f.verifyingSet(t, 1))

	wrongMiscVersion := f.entryBlock(1)
	wrongMiscVersion.payload = append([]byte{0x01}, wrongMiscVersion.payload[1:]...)

	emptyRow := f.entryBlock(1)
	emptyRow.payload = []byte{0x00}

	tamperedEntries := map[string]*bud.SignedStateProof{
		"flipped signature":          withFlippedSignature(t, middle),
		"non-member signer":          withSignatures(t, middle, withOutsider),
		"short of quorum":            withSignatures(t, middle, slices.Clone(middleSignatures[:2])),
		"swapped entry":              nextEntry,
		"substituted validator set":  substitutedEntry,
		"stored epoch skips one":     f.signedByVerifyingSet(t, 1, skippedEpoch),
		"hashed validator set":       f.signedByVerifyingSet(t, 1, hashedValue),
		"other key":                  f.signedByVerifyingSet(t, 1, otherKey),
		"other chain":                f.signedByVerifyingSet(t, 1, otherChain),
		"block before verifying set": f.signedByVerifyingSet(t, 1, earlierEpoch),
		"wrong misc version":         f.signedByVerifyingSet(t, 1, wrongMiscVersion),
		"empty misc value":           f.signedByVerifyingSet(t, 1, emptyRow),
	}
	for name, entry := range tamperedEntries {
		t.Run(name, func(t *testing.T) {
			_, err := verifyEntry(testChainID, f.verifyingSet(t, 1), entry)
			require.Error(t, err)
			_, err = f.withEntry(t, 1, entry).Verify(testChainID, f.chain.sets[0])
			require.Error(t, err)
		})
	}
}

// TestTamperFixtureRebuildsValidEntries requires the fixture's rebuild of an entry, untampered, to verify, so each
// tampered entry fails only for its tampering.
func TestTamperFixtureRebuildsValidEntries(t *testing.T) {
	f := newTamperFixture(t)
	for index := range f.proof.Entries() {
		rebuilt := f.signedByVerifyingSet(t, index, f.entryBlock(index))
		_, err := verifyEntry(testChainID, f.verifyingSet(t, index), rebuilt)
		require.NoError(t, err)
		_, err = f.withEntry(t, index, rebuilt).Verify(testChainID, f.chain.sets[0])
		require.NoError(t, err)
	}
}

func TestVerifyRejectsMisorderedEntries(t *testing.T) {
	f := newTamperFixture(t)
	entries := f.proof.Entries()

	testCases := map[string][]*bud.SignedStateProof{
		"dropped entry":     {entries[0], entries[2]},
		"reordered entries": {entries[1], entries[0], entries[2]},
		"repeated entry":    {entries[0], entries[1], entries[1], entries[2]},
		"missing last":      {entries[0], entries[1]},
	}
	for name, tampered := range testCases {
		t.Run(name, func(t *testing.T) {
			_, err := f.withEntries(t, tampered).Verify(testChainID, f.chain.sets[0])
			require.Error(t, err)
		})
	}
}

func TestVerifyRejectsHeaderAndAnchorMismatches(t *testing.T) {
	f := newTamperFixture(t)
	anchor := f.chain.sets[0]

	_, err := f.withHeader(t, testChainID+1, 0, 6).Verify(testChainID, anchor)
	require.Error(t, err, "header names another chain")
	_, err = f.withHeader(t, testChainID+1, 0, 6).Verify(testChainID+1, anchor)
	require.Error(t, err, "entries are on another chain than the header names")
	_, err = f.withHeader(t, testChainID, 0, 5).Verify(testChainID, anchor)
	require.Error(t, err, "header claims an earlier end epoch")
	_, err = f.withHeader(t, testChainID, 0, 7).Verify(testChainID, anchor)
	require.Error(t, err, "header claims a later end epoch")
	_, err = f.proof.Verify(testChainID, f.chain.sets[1])
	require.Error(t, err, "anchor of another epoch than the header's")

	impostor := newTestValidatorSet(t, 0, map[uint64]uint64{40: 10, 41: 10, 42: 10, 43: 10})
	_, err = f.proof.Verify(testChainID, impostor)
	require.Error(t, err, "anchor of the header's epoch with other members")
}

// TestVerifyRejectsEveryBitFlip requires every single-bit change to a serialized dynasty proof either to fail to
// deserialize or to fail to verify.
func TestVerifyRejectsEveryBitFlip(t *testing.T) {
	f := newTamperFixture(t)
	serialized, err := f.proof.Serialize()
	require.NoError(t, err)

	for offset := range serialized {
		for bit := 0; bit < 8; bit++ {
			tampered := bytes.Clone(serialized)
			tampered[offset] ^= 1 << bit
			proof, err := DeserializeDynastyProof(tampered)
			if err != nil {
				continue
			}
			_, err = proof.Verify(testChainID, f.chain.sets[0])
			require.Error(t, err, "offset %d bit %d", offset, bit)
		}
	}
}

func TestDeserializeDynastyProofRejectsMalformedInput(t *testing.T) {
	f := newTamperFixture(t)
	valid, err := f.proof.Serialize()
	require.NoError(t, err)

	// The first entry's signatures start after the header, the entry length, and the signed state proof's version
	// and signature count.
	firstSignature := dynastyProofHeaderSize + entryLengthSize + 1 + 4
	secondSignature := firstSignature + serializedSignatureSize

	unknownVersion := bytes.Clone(valid)
	unknownVersion[0] = dynastyProofVersion + 1

	noEntries := bytes.Clone(valid[:dynastyProofHeaderSize])
	binary.BigEndian.PutUint32(noEntries[25:], 0)

	countTooHigh := bytes.Clone(valid)
	binary.BigEndian.PutUint32(countTooHigh[25:], 4)

	countTooLow := bytes.Clone(valid)
	binary.BigEndian.PutUint32(countTooLow[25:], 2)

	startEqualsEnd := bytes.Clone(valid)
	binary.BigEndian.PutUint64(startEqualsEnd[9:], 6)

	startAfterEnd := bytes.Clone(valid)
	binary.BigEndian.PutUint64(startAfterEnd[9:], 7)

	unsupportedScheme := bytes.Clone(valid)
	unsupportedScheme[firstSignature] = 1

	unsortedSigners := bytes.Clone(valid)
	copy(unsortedSigners[firstSignature:], valid[secondSignature:secondSignature+serializedSignatureSize])
	copy(unsortedSigners[secondSignature:], valid[firstSignature:secondSignature])

	duplicateSigner := bytes.Clone(valid)
	copy(duplicateSigner[secondSignature:], valid[firstSignature:secondSignature])

	testCases := map[string][]byte{
		"empty":                 nil,
		"unknown version":       unknownVersion,
		"no entries":            noEntries,
		"count too high":        countTooHigh,
		"count too low":         countTooLow,
		"start equals end":      startEqualsEnd,
		"start after end":       startAfterEnd,
		"unsupported scheme":    unsupportedScheme,
		"unsorted signers":      unsortedSigners,
		"duplicate signer":      duplicateSigner,
		"trailing byte":         append(bytes.Clone(valid), 0),
		"truncated by one byte": valid[:len(valid)-1],
	}
	for length := 0; length < len(valid); length += 7 {
		testCases[fmt.Sprintf("truncated to %d bytes", length)] = valid[:length]
	}
	for name, data := range testCases {
		t.Run(name, func(t *testing.T) {
			_, err := DeserializeDynastyProof(data)
			require.Error(t, err)
		})
	}
}

func TestNewDynastyProofRejectsInvalidShapes(t *testing.T) {
	f := newTamperFixture(t)
	entries := f.proof.Entries()

	_, err := NewDynastyProof(testChainID, 0, 6, nil)
	require.Error(t, err, "no entries")
	_, err = NewDynastyProof(testChainID, 6, 6, entries)
	require.Error(t, err, "start equals end")
	_, err = NewDynastyProof(testChainID, 0, 6, []*bud.SignedStateProof{entries[0], nil})
	require.Error(t, err, "nil entry")
}
