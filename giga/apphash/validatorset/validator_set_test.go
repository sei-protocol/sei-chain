package validatorset

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

// testSigners returns count signers with distinct keys, derived from seeds start, start+1, and so on.
func testSigners(start uint64, count int) []TestSigner {
	signers := make([]TestSigner, 0, count)
	for i := 0; i < count; i++ {
		signers = append(signers, NewTestSigner(start+uint64(i))) //nolint:gosec // G115 - i is small
	}
	return signers
}

// testValidatorSet returns the validator set of epoch whose members are signers, with weights in order.
func testValidatorSet(t testing.TB, epoch uint64, signers []TestSigner, weights []uint64) *ValidatorSet {
	t.Helper()

	validators := make([]Validator, 0, len(signers))
	for i, signer := range signers {
		validators = append(validators, signer.Validator(weights[i]))
	}
	set, err := NewValidatorSet(epoch, validators)
	require.NoError(t, err)
	return set
}

// signAll returns the signatures of message by signers, strictly ascending by public key.
func signAll(signers []TestSigner, message []byte) []Signature {
	signatures := make([]Signature, 0, len(signers))
	for _, signer := range signers {
		signatures = append(signatures, signer.Sign(message))
	}
	slices.SortFunc(signatures, func(a Signature, b Signature) int {
		return bytes.Compare(a.PublicKey(), b.PublicKey())
	})
	return signatures
}

func TestNewValidatorSetSortsByPublicKey(t *testing.T) {
	signers := testSigners(1, 8)
	set := testValidatorSet(t, 3, signers, []uint64{1, 2, 3, 4, 5, 6, 7, 8})

	require.Equal(t, uint64(3), set.Epoch())
	require.Equal(t, uint64(36), set.TotalWeight())
	require.Len(t, set.Validators(), 8)
	for i := 1; i < len(set.Validators()); i++ {
		require.Negative(t, bytes.Compare(set.Validators()[i-1].PublicKey(), set.Validators()[i].PublicKey()))
	}
	for i, signer := range signers {
		member, found := set.Validator(signer.PublicKey())
		require.True(t, found)
		require.Equal(t, uint64(i+1), member.Weight()) //nolint:gosec // G115 - i is small
		require.Equal(t, SchemeAutobahnEd25519, member.Scheme())
	}
	_, found := set.Validator(NewTestSigner(100).PublicKey())
	require.False(t, found)
}

func TestNewValidatorSetRejectsInvalidSets(t *testing.T) {
	signers := testSigners(1, 2)
	testCases := map[string][]Validator{
		"empty":          nil,
		"duplicate key":  {signers[0].Validator(1), signers[0].Validator(2)},
		"zero weight":    {{scheme: SchemeAutobahnEd25519, publicKey: signers[0].PublicKey(), weight: 0}},
		"zero validator": {{}},
		"unknown scheme": {{scheme: 1, publicKey: signers[0].PublicKey(), weight: 1}},
		"short key":      {{scheme: SchemeAutobahnEd25519, publicKey: make([]byte, 31), weight: 1}},
		"weight overflow": {
			signers[0].Validator(math.MaxUint64),
			signers[1].Validator(1),
		},
	}
	for name, validators := range testCases {
		t.Run(name, func(t *testing.T) {
			_, err := NewValidatorSet(0, validators)
			require.Error(t, err)
		})
	}
}

func TestNewValidatorRejectsInvalidValidators(t *testing.T) {
	key := NewTestSigner(1).PublicKey()
	_, err := NewValidator(SchemeAutobahnEd25519, key, 0)
	require.Error(t, err)
	_, err = NewValidator(1, key, 1)
	require.Error(t, err)
	_, err = NewValidator(SchemeAutobahnEd25519, key[:31], 1)
	require.Error(t, err)
}

func TestQuorumIsTheAutobahnAppQuorum(t *testing.T) {
	testCases := []struct {
		totalWeight uint64
		quorum      uint64
	}{
		{totalWeight: 1, quorum: 1},
		{totalWeight: 2, quorum: 2},
		{totalWeight: 3, quorum: 3},
		{totalWeight: 4, quorum: 3},
		{totalWeight: 7, quorum: 5},
		{totalWeight: 100, quorum: 67},
		{totalWeight: math.MaxUint64, quorum: math.MaxUint64 - (math.MaxUint64-1)/3},
	}
	for _, tc := range testCases {
		set := testValidatorSet(t, 0, testSigners(1, 1), []uint64{tc.totalWeight})
		require.Equal(t, tc.quorum, set.Quorum(), "total weight %d", tc.totalWeight)
	}
}

func TestValidatorSetSerializationRoundTrip(t *testing.T) {
	for count := 1; count <= 9; count++ {
		weights := make([]uint64, count)
		for i := range weights {
			weights[i] = uint64(i*1000 + 1) //nolint:gosec // G115 - i is small
		}
		set := testValidatorSet(t, uint64(count)<<40, testSigners(10, count), weights) //nolint:gosec // G115
		serialized := set.Serialize()
		require.Len(t, serialized, validatorSetHeaderSize+count*(1+32+8))

		deserialized, err := DeserializeValidatorSet(serialized)
		require.NoError(t, err)
		require.Equal(t, set, deserialized)
	}
}

// withValidatorCount returns a copy of the serialized validator set valid with its validator count set to count.
func withValidatorCount(valid []byte, count uint32) []byte {
	data := bytes.Clone(valid)
	binary.BigEndian.PutUint32(data[9:], count)
	return data
}

func TestDeserializeValidatorSetRejectsMalformedInput(t *testing.T) {
	set := testValidatorSet(t, 7, testSigners(1, 3), []uint64{1, 2, 3})
	valid := set.Serialize()
	entrySize := 1 + 32 + 8
	firstEntry := validatorSetHeaderSize

	swapped := bytes.Clone(valid)
	copy(swapped[firstEntry:], valid[firstEntry+entrySize:firstEntry+2*entrySize])
	copy(swapped[firstEntry+entrySize:], valid[firstEntry:firstEntry+entrySize])
	duplicated := bytes.Clone(valid)
	copy(duplicated[firstEntry+entrySize:], valid[firstEntry:firstEntry+entrySize])
	unknownScheme := bytes.Clone(valid)
	unknownScheme[firstEntry] = 1
	zeroWeight := bytes.Clone(valid)
	binary.BigEndian.PutUint64(zeroWeight[firstEntry+1+32:], 0)
	unknownVersion := bytes.Clone(valid)
	unknownVersion[0] = validatorSetVersion + 1

	testCases := map[string][]byte{
		"empty":           nil,
		"unknown version": unknownVersion,
		"zero count":      withValidatorCount(valid, 0)[:validatorSetHeaderSize],
		"count too high":  withValidatorCount(valid, 4),
		"count too low":   withValidatorCount(valid, 2),
		"huge count":      withValidatorCount(valid, math.MaxUint32),
		"unsorted":        swapped,
		"duplicate key":   duplicated,
		"unknown scheme":  unknownScheme,
		"zero weight":     zeroWeight,
		"trailing byte":   append(bytes.Clone(valid), 0),
	}
	for length := 0; length < len(valid); length++ {
		testCases[fmt.Sprintf("truncated to %d bytes", length)] = valid[:length]
	}
	for name, data := range testCases {
		t.Run(name, func(t *testing.T) {
			_, err := DeserializeValidatorSet(data)
			require.Error(t, err)
		})
	}
}

func TestVerifyQuorum(t *testing.T) {
	signers := testSigners(1, 4)
	set := testValidatorSet(t, 5, signers, []uint64{10, 10, 10, 10})
	message := []byte("message")
	outsider := NewTestSigner(99)

	require.NoError(t, set.VerifyQuorum(message, signAll(signers, message)))
	require.NoError(t, set.VerifyQuorum(message, signAll(signers[:3], message)))

	forged := signAll(signers[:3], message)
	forgedBytes := bytes.Clone(forged[1].signature)
	forgedBytes[0] ^= 1
	forged[1].signature = forgedBytes

	duplicated := signAll(signers[:3], message)
	duplicated = append(duplicated, duplicated[2])

	unsorted := signAll(signers[:3], message)
	unsorted[0], unsorted[1] = unsorted[1], unsorted[0]

	testCases := map[string][]Signature{
		"no signatures":     nil,
		"short of quorum":   signAll(signers[:2], message),
		"forged signature":  forged,
		"other message":     signAll(signers[:3], []byte("other")),
		"non-member signer": signAll([]TestSigner{signers[0], signers[1], signers[2], outsider}, message),
		"duplicate signer":  duplicated,
		"unsorted signers":  unsorted,
	}
	for name, signatures := range testCases {
		t.Run(name, func(t *testing.T) {
			require.Error(t, set.VerifyQuorum(message, signatures))
		})
	}
}

func TestVerifyQuorumRejectsSchemeMismatch(t *testing.T) {
	signers := testSigners(1, 1)
	set := testValidatorSet(t, 0, signers, []uint64{1})
	message := []byte("message")
	signature := signers[0].Sign(message)
	signature.scheme = 1

	require.Error(t, set.VerifyQuorum(message, []Signature{signature}))
	require.False(t, set.IsSigner(signature))
	require.True(t, set.IsSigner(signers[0].Sign(message)))
}

func TestSignatureSerializationRoundTrip(t *testing.T) {
	signature := NewTestSigner(1).Sign([]byte("message"))
	serialized := signature.AppendSerialized([]byte{0xee})
	require.Len(t, serialized, 1+1+32+64)

	read, rest, err := ReadSignature(serialized[1:])
	require.NoError(t, err)
	require.Empty(t, rest)
	require.Equal(t, signature, read)

	unknownScheme := bytes.Clone(serialized[1:])
	unknownScheme[0] = 1
	_, _, err = ReadSignature(unknownScheme)
	require.Error(t, err)
	for length := 0; length < len(serialized)-1; length++ {
		_, _, err := ReadSignature(serialized[1 : 1+length])
		require.Error(t, err, "truncated to %d bytes", length)
	}
}

func TestNewSignatureRejectsWrongLengths(t *testing.T) {
	signature := NewTestSigner(1).Sign([]byte("message"))
	_, err := NewSignature(SchemeAutobahnEd25519, signature.PublicKey()[:31], signature.Bytes())
	require.Error(t, err)
	_, err = NewSignature(SchemeAutobahnEd25519, signature.PublicKey(), signature.Bytes()[:63])
	require.Error(t, err)
	_, err = NewSignature(1, signature.PublicKey(), signature.Bytes())
	require.Error(t, err)
}
