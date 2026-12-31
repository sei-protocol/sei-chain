package bud

import (
	"encoding/binary"
	"fmt"
	"math"

	"github.com/sei-protocol/sei-chain/giga/apphash"
	"github.com/sei-protocol/sei-chain/giga/apphash/validatorset"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
)

const (
	// signedStateProofVersion is the version of the serialized signed state proof format produced by this package.
	signedStateProofVersion uint8 = 1

	// signedStateProofHeaderSize is the length of the version and signature count that start a serialized signed
	// state proof.
	signedStateProofHeaderSize = 1 + 4
)

// SignedStateProof is a BUD state proof together with validator signatures over the app hash of its block. A
// quorum of a trusted validator set signing that app hash authenticates the state proof. A SignedStateProof is
// immutable; create one with NewSignedStateProof() or DeserializeSignedStateProof().
type SignedStateProof struct {
	// The signatures over the app vote of the state proof's block, strictly ascending by public key.
	signatures []validatorset.Signature

	// The state proof the signatures authenticate.
	stateProof *BUDStateProof
}

// NewSignedStateProof returns the signed state proof made of a BUD state proof and signatures over the app vote of
// its block. It returns an error unless there is at least one signature, the signatures are strictly ascending by
// public key, and each has a supported scheme and the lengths it defines. It does not verify the signatures.
func NewSignedStateProof(
	// The state proof the signatures authenticate. Retained, so it must not be mutated afterward.
	stateProof *BUDStateProof,
	// The signatures over AppVoteDigest() of the state proof's app hash data. The slice is retained, so it must not
	// be mutated afterward.
	signatures []validatorset.Signature,
) (*SignedStateProof, error) {
	if stateProof == nil {
		return nil, fmt.Errorf("creating signed state proof: state proof is nil")
	}
	if len(signatures) == 0 {
		return nil, fmt.Errorf("creating signed state proof: no signatures")
	}
	if uint64(len(signatures)) > math.MaxUint32 {
		return nil, fmt.Errorf("creating signed state proof: %d signatures, more than %d",
			len(signatures), uint64(math.MaxUint32))
	}
	for i, signature := range signatures {
		_, err := validatorset.NewSignature(signature.Scheme(), signature.PublicKey(), signature.Bytes())
		if err != nil {
			return nil, fmt.Errorf("creating signed state proof: signature %d: %w", i, err)
		}
	}
	if err := validatorset.CheckSignatureOrder(signatures); err != nil {
		return nil, fmt.Errorf("creating signed state proof: %w", err)
	}
	return &SignedStateProof{signatures: signatures, stateProof: stateProof}, nil
}

// DeserializeSignedStateProof parses a signed state proof from the serialized signed state proof format. It returns
// an error unless data is exactly a supported version followed by signatures and a BUD state proof, each of which
// deserializes, that NewSignedStateProof() would accept. It does not verify the signatures.
func DeserializeSignedStateProof(
	// The serialized signed state proof.
	data []byte,
) (*SignedStateProof, error) {
	if len(data) < 1 {
		return nil, fmt.Errorf("serialized signed state proof is empty")
	}
	if version := data[0]; version != signedStateProofVersion {
		return nil, fmt.Errorf("unsupported signed state proof version %d, want %d",
			version, signedStateProofVersion)
	}
	if len(data) < signedStateProofHeaderSize {
		return nil, fmt.Errorf("serialized signed state proof ends before its signature count")
	}
	count := uint64(binary.BigEndian.Uint32(data[1:]))
	rest := data[signedStateProofHeaderSize:]
	if count > uint64(len(rest)) {
		return nil, fmt.Errorf("serialized signed state proof declares %d signatures in %d bytes",
			count, len(rest))
	}

	signatures := make([]validatorset.Signature, 0, count)
	for i := uint64(0); i < count; i++ {
		signature, next, err := validatorset.ReadSignature(rest)
		if err != nil {
			return nil, fmt.Errorf("deserializing signed state proof: signature %d: %w", i, err)
		}
		signatures = append(signatures, signature)
		rest = next
	}
	stateProof, err := DeserializeBUDStateProof(rest)
	if err != nil {
		return nil, fmt.Errorf("deserializing signed state proof: %w", err)
	}

	proof, err := NewSignedStateProof(stateProof, signatures)
	if err != nil {
		return nil, fmt.Errorf("deserializing signed state proof: %w", err)
	}
	return proof, nil
}

// StateProof returns the state proof the signatures authenticate.
func (p *SignedStateProof) StateProof() *BUDStateProof {
	return p.stateProof
}

// Signatures returns the signatures, strictly ascending by public key. The caller must not mutate them.
func (p *SignedStateProof) Signatures() []validatorset.Signature {
	return p.signatures
}

// Verify returns an error unless the signatures are a quorum of validators over AppVoteDigest() of the state proof's
// block, and that block's epoch is not before the validators' epoch. It does not check the block's chain ID, or that
// the caller trusts validators to vouch for the block's epoch.
func (p *SignedStateProof) Verify(
	// The validator set the signatures must reach a quorum of.
	validators *validatorset.ValidatorSet,
) error {
	appHashData := p.stateProof.AppHashData()
	if appHashData.Epoch() < validators.Epoch() {
		return fmt.Errorf("verifying signed state proof: block %d is in epoch %d, "+
			"before the validators' epoch %d",
			appHashData.BlockHeight(), appHashData.Epoch(), validators.Epoch())
	}
	digest := AppVoteDigest(appHashData)
	if err := validators.VerifyQuorum(digest[:], p.signatures); err != nil {
		return fmt.Errorf("verifying signed state proof of block %d: %w", appHashData.BlockHeight(), err)
	}
	return nil
}

// Serialize returns the proof in the serialized signed state proof format: the version, the number of signatures,
// the signatures, then the serialized BUD state proof. Errors if its state proof cannot be serialized.
func (p *SignedStateProof) Serialize() ([]byte, error) {
	stateProof, err := p.stateProof.Serialize()
	if err != nil {
		return nil, fmt.Errorf("serializing signed state proof: %w", err)
	}
	count := uint32(len(p.signatures)) //nolint:gosec // G115 - NewSignedStateProof() bounds the count
	serialized := []byte{signedStateProofVersion}
	serialized = binary.BigEndian.AppendUint32(serialized, count)
	for _, signature := range p.signatures {
		serialized = signature.AppendSerialized(serialized)
	}
	return append(serialized, stateProof...), nil
}

// AppVoteDigest returns the hash Autobahn validators sign to vote for the app hash of appHashData's block.
func AppVoteDigest(
	// The app hash data of the block voted for.
	appHashData *apphash.AppHashData,
) [32]byte {
	appHash := appHashData.AppHash()
	view := atypes.View{
		EpochIndex: atypes.EpochIndex(appHashData.Epoch()),
		Height:     atypes.RoadHeight(appHashData.BlockHeight()),
	}
	proposal := atypes.NewAppProposal(atypes.ChainID(appHashData.ChainID()), view, appHash[:])
	return [32]byte(atypes.NewHashed(atypes.NewAppVote(proposal)).Hash())
}
