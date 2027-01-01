package bud

import (
	"bytes"
	stded25519 "crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math/rand"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/apphash"
	"github.com/sei-protocol/sei-chain/giga/apphash/validatorset"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
)

// signedTestValidators returns count test signers and the validator set of epoch that weighs each of them 10.
func signedTestValidators(
	t *testing.T,
	epoch uint64,
	count int,
) ([]validatorset.TestSigner, *validatorset.ValidatorSet) {
	t.Helper()

	signers := make([]validatorset.TestSigner, 0, count)
	validators := make([]validatorset.Validator, 0, count)
	for i := 0; i < count; i++ {
		signer := validatorset.NewTestSigner(uint64(i) + 1) //nolint:gosec // G115 - i is small
		signers = append(signers, signer)
		validators = append(validators, signer.Validator(10))
	}
	set, err := validatorset.NewValidatorSet(epoch, validators)
	require.NoError(t, err)
	return signers, set
}

// newEpochStateProof returns the BUD state proof of evm/b from the spec budlets, in a block at height 9 of epoch.
func newEpochStateProof(t *testing.T, epoch uint64) *BUDStateProof {
	t.Helper()

	budlets := specBudlets(t)
	appHashData := apphash.NewAppHashData(specChainID, 9, epoch, [32]byte{0xa9}, [32]byte{0xb9},
		budHashOf(t, budlets), [32]byte{0xd9}, [32]byte{0xe9})
	stateProof, err := NewBUDStateProof(appHashData, mustNewBUDProof(t, budlets, []byte("evm/b")))
	require.NoError(t, err)
	return stateProof
}

// signStateProof returns the signatures of signers over the app vote of stateProof's block, strictly ascending by
// public key.
func signStateProof(stateProof *BUDStateProof, signers []validatorset.TestSigner) []validatorset.Signature {
	digest := AppVoteDigest(stateProof.AppHashData())
	signatures := make([]validatorset.Signature, 0, len(signers))
	for _, signer := range signers {
		signatures = append(signatures, signer.Sign(digest[:]))
	}
	slices.SortFunc(signatures, func(a validatorset.Signature, b validatorset.Signature) int {
		return bytes.Compare(a.PublicKey(), b.PublicKey())
	})
	return signatures
}

// mustNewSignedStateProof returns NewSignedStateProof(), failing the test on an error.
func mustNewSignedStateProof(
	t *testing.T,
	stateProof *BUDStateProof,
	signatures []validatorset.Signature,
) *SignedStateProof {
	t.Helper()

	proof, err := NewSignedStateProof(stateProof, signatures)
	require.NoError(t, err)
	return proof
}

// TestAppVoteDigestMatchesSpecTemplate requires AppVoteDigest() to hash the app vote byte template in bud_spec.md.
func TestAppVoteDigestMatchesSpecTemplate(t *testing.T) {
	rng := rand.New(rand.NewSource(11))
	for i := 0; i < 64; i++ {
		chainID := rng.Uint64() >> rng.Intn(64)
		height := rng.Uint64() >> rng.Intn(64)
		epoch := rng.Uint64() >> rng.Intn(64)
		// The first eight cases zero each combination of the fields, which the template still carries.
		if i < 8 && i&1 != 0 {
			chainID = 0
		}
		if i < 8 && i&2 != 0 {
			height = 0
		}
		if i < 8 && i&4 != 0 {
			epoch = 0
		}
		var blockHash [32]byte
		_, _ = rng.Read(blockHash[:])
		appHashData := apphash.NewAppHashData(chainID, height, epoch, blockHash, [32]byte{}, apphash.BUDHash{},
			apphash.ReceiptHash{}, [32]byte{})
		require.Equal(t, sha256.Sum256(specAppVote(appHashData)), AppVoteDigest(appHashData),
			"chain ID %d height %d epoch %d", chainID, height, epoch)
	}
}

// specAppVote returns the app vote of appHashData's block as the byte template in bud_spec.md lays it out.
func specAppVote(appHashData *apphash.AppHashData) []byte {
	appHash := appHashData.AppHash()
	proposal := append([]byte{0x1a, 32}, appHash[:]...)
	proposal = binary.AppendUvarint(append(proposal, 0x20), appHashData.Epoch())
	proposal = binary.AppendUvarint(append(proposal, 0x38), appHashData.BlockHeight())
	proposal = binary.AppendUvarint(append(proposal, 0x40), appHashData.ChainID())
	appVote := binary.AppendUvarint([]byte{0x3a}, uint64(len(proposal)))
	return append(appVote, proposal...)
}

func TestSignedStateProofVerifiesAnAutobahnAppQC(t *testing.T) {
	stateProof := newEpochStateProof(t, 4)
	appHash := stateProof.AppHash()
	view := atypes.View{EpochIndex: 4, Height: 9}
	proposal := atypes.NewAppProposal(specChainID, view, appHash[:])

	var votes []*atypes.Signed[*atypes.AppVote]
	var validators []validatorset.Validator
	for i := byte(0); i < 3; i++ {
		key := atypes.SecretKeyFromED25519(ed25519.TestSecretKey([]byte{i}))
		votes = append(votes, key.Sign(atypes.NewAppVote(proposal)))
		validator, err := validatorset.NewValidator(validatorset.SchemeAutobahnEd25519, key.Public().Bytes(), 1)
		require.NoError(t, err)
		validators = append(validators, validator)
	}
	set, err := validatorset.NewValidatorSet(4, validators)
	require.NoError(t, err)

	var signatures []validatorset.Signature
	for _, sig := range atypes.AppQCConv.Encode(atypes.NewAppQC(votes)).Sigs {
		signature, err := validatorset.NewSignature(
			validatorset.SchemeAutobahnEd25519, sig.Key.Ed25519, sig.Sig)
		require.NoError(t, err)
		signatures = append(signatures, signature)
	}
	slices.SortFunc(signatures, func(a validatorset.Signature, b validatorset.Signature) int {
		return bytes.Compare(a.PublicKey(), b.PublicKey())
	})

	require.NoError(t, mustNewSignedStateProof(t, stateProof, signatures).Verify(set))
}

func TestSignedStateProofRoundTripAndVerify(t *testing.T) {
	signers, set := signedTestValidators(t, 4, 4)
	stateProof := newEpochStateProof(t, 4)
	proof := mustNewSignedStateProof(t, stateProof, signStateProof(stateProof, signers))
	require.NoError(t, proof.Verify(set))

	serialized, err := proof.Serialize()
	require.NoError(t, err)
	deserialized, err := DeserializeSignedStateProof(serialized)
	require.NoError(t, err)
	require.Equal(t, proof, deserialized)
	require.NoError(t, deserialized.Verify(set))

	_, earlierSet := signedTestValidators(t, 2, 4)
	require.NoError(t, proof.Verify(earlierSet), "a set may vouch for a later epoch")
}

func TestSignedStateProofRejectsBadSignatures(t *testing.T) {
	signers, set := signedTestValidators(t, 4, 4)
	stateProof := newEpochStateProof(t, 4)
	outsider := validatorset.NewTestSigner(99)

	forged := signStateProof(stateProof, signers)
	forgedBytes := bytes.Clone(forged[0].Bytes())
	forgedBytes[0] ^= 1
	forgedSignature, err := validatorset.NewSignature(forged[0].Scheme(), forged[0].PublicKey(), forgedBytes)
	require.NoError(t, err)
	forged[0] = forgedSignature

	testCases := map[string][]validatorset.Signature{
		"forged signature":  forged,
		"short of quorum":   signStateProof(stateProof, signers[:2]),
		"non-member signer": signStateProof(stateProof, append(slices.Clone(signers), outsider)),
		"other block":       signStateProof(newEpochStateProof(t, 5), signers),
	}
	for name, signatures := range testCases {
		t.Run(name, func(t *testing.T) {
			require.Error(t, mustNewSignedStateProof(t, stateProof, signatures).Verify(set))
		})
	}

	t.Run("block before the validators' epoch", func(t *testing.T) {
		_, laterSet := signedTestValidators(t, 5, 4)
		proof := mustNewSignedStateProof(t, stateProof, signStateProof(stateProof, signers))
		require.Error(t, proof.Verify(laterSet))
	})
}

func TestNewSignedStateProofRejectsMalformedSignatures(t *testing.T) {
	signers, _ := signedTestValidators(t, 4, 3)
	stateProof := newEpochStateProof(t, 4)
	signatures := signStateProof(stateProof, signers)

	_, err := NewSignedStateProof(nil, signatures)
	require.Error(t, err)
	_, err = NewSignedStateProof(stateProof, nil)
	require.Error(t, err)
	_, err = NewSignedStateProof(stateProof, []validatorset.Signature{signatures[1], signatures[0]})
	require.Error(t, err)
	_, err = NewSignedStateProof(stateProof, []validatorset.Signature{signatures[0], signatures[0]})
	require.Error(t, err)
	_, err = NewSignedStateProof(stateProof, []validatorset.Signature{{}})
	require.Error(t, err)
}

func TestDeserializeSignedStateProofRejectsMalformedInput(t *testing.T) {
	signers, _ := signedTestValidators(t, 4, 3)
	stateProof := newEpochStateProof(t, 4)
	valid, err := mustNewSignedStateProof(t, stateProof, signStateProof(stateProof, signers)).Serialize()
	require.NoError(t, err)
	signatureSize := 1 + 32 + 64

	withCount := func(count uint32) []byte {
		data := bytes.Clone(valid)
		binary.BigEndian.PutUint32(data[1:], count)
		return data
	}
	unknownVersion := bytes.Clone(valid)
	unknownVersion[0] = signedStateProofVersion + 1
	unknownScheme := bytes.Clone(valid)
	unknownScheme[signedStateProofHeaderSize] = 1
	swapped := bytes.Clone(valid)
	first := signedStateProofHeaderSize
	copy(swapped[first:], valid[first+signatureSize:first+2*signatureSize])
	copy(swapped[first+signatureSize:], valid[first:first+signatureSize])

	testCases := map[string][]byte{
		"empty":           nil,
		"unknown version": unknownVersion,
		"no signatures":   withCount(0),
		"count too high":  withCount(4),
		"count too low":   withCount(2),
		"unknown scheme":  unknownScheme,
		"unsorted":        swapped,
		"trailing byte":   append(bytes.Clone(valid), 0),
	}
	for length := 0; length < len(valid); length++ {
		testCases[fmt.Sprintf("truncated to %d bytes", length)] = valid[:length]
	}
	for name, data := range testCases {
		t.Run(name, func(t *testing.T) {
			_, err := DeserializeSignedStateProof(data)
			require.Error(t, err)
		})
	}
}

// TestSignedStateProofSpecVector pins the app vote and signed state proof test vector in bud_spec.md.
func TestSignedStateProofSpecVector(t *testing.T) {
	budlets := specBudlets(t)
	appHashData := specAppHashData(t, budlets)
	stateProof, err := NewBUDStateProof(appHashData, mustNewBUDProof(t, budlets, []byte("evm/b")))
	require.NoError(t, err)

	appVote := "3a" + "30" + "1a" + "20" + specAppHash9 + "20" + "04" + "38" + "09" + "40" + "98aed8a8c1e2848911"
	appVoteDigest := "65302dcde38c555623b6e69f35ace862903663f541faa09019fa81271e8e5de1"
	require.Equal(t, appVoteDigest, hex.EncodeToString(sha256Of(decodeSpecHex(t, appVote))))

	signer := validatorset.NewTestSigner(1)
	publicKey := "f26e009336669279bd6e14130e7bf8d2c36ed0d82937e604dce2141c8562474b"
	signatureBytes := "5e82f2f9f096d7c282584d772a892dbec156ac6578e727a1562e7234253cf12c" +
		"117a8cbeab7d5efc3fcef67220f0bb283d1c96798d499f9b186c378c0c15b204"
	serializedBUDProof := "01" + "01" +
		"00000005" + "65766d2f62" + "00" + "00000003" + "00bbcc" + "00" + "00000002" + "00bb" +
		"0000000000000007" + "0000000000000003" + "0000000000000001" +
		"6b9f1e549e81ff7920385f3e882c1ab5b190b7be2b97c45c8d24f89ce0c8588f" +
		"76612e664d90ddfd00d65c102c30b68aa3378016a88889e91ad00e071aed8957"
	serialized := "01" + "00000001" + "00" + publicKey + signatureBytes +
		"01" + "000000b9" + specAppHashData9 + serializedBUDProof

	digest := AppVoteDigest(appHashData)
	require.Equal(t, appVoteDigest, hex.EncodeToString(digest[:]))
	require.Equal(t, publicKey, hex.EncodeToString(signer.PublicKey()))
	signature := signer.Sign(digest[:])
	require.Equal(t, signatureBytes, hex.EncodeToString(signature.Bytes()))
	stdlibOptions := &stded25519.Options{Context: "sei_giga_autobahn"}
	require.NoError(t, stded25519.VerifyWithOptions(decodeSpecHex(t, publicKey), digest[:],
		decodeSpecHex(t, signatureBytes), stdlibOptions))

	proof := mustNewSignedStateProof(t, stateProof, []validatorset.Signature{signature})
	serializedProof, err := proof.Serialize()
	require.NoError(t, err)
	require.Equal(t, serialized, hex.EncodeToString(serializedProof))

	deserialized, err := DeserializeSignedStateProof(decodeSpecHex(t, serialized))
	require.NoError(t, err)
	require.Equal(t, proof, deserialized)
	set, err := validatorset.NewValidatorSet(4, []validatorset.Validator{signer.Validator(1)})
	require.NoError(t, err)
	require.NoError(t, deserialized.Verify(set))
}

// sha256Of returns the SHA-256 hash of data.
func sha256Of(data []byte) []byte {
	sum := sha256.Sum256(data)
	return sum[:]
}
