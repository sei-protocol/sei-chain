package validatorset

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"slices"
)

const (
	// validatorSetVersion is the version of the serialized validator set format produced by this package.
	validatorSetVersion uint8 = 1

	// validatorSetHeaderSize is the length of the version, epoch and validator count that start a serialized
	// validator set.
	validatorSetHeaderSize = 1 + 8 + 4
)

// ValidatorSet is the validators of one Autobahn epoch, each with a signature scheme, a public key and a weight,
// ordered strictly ascending by public key. A ValidatorSet is immutable; create one with NewValidatorSet() or
// DeserializeValidatorSet().
type ValidatorSet struct {
	// The epoch the validators belong to.
	epoch uint64

	// The validators, strictly ascending by public key.
	validators []Validator

	// The sum of the validators' weights.
	totalWeight uint64
}

// Validator is one member of a validator set.
type Validator struct {
	// The scheme the validator signs under.
	scheme SignatureScheme

	// The validator's public key.
	publicKey []byte

	// The validator's voting weight. Never 0.
	weight uint64
}

// NewValidator returns a validator, or an error when scheme is unsupported, publicKey is not the length it
// defines, or weight is 0.
func NewValidator(
	// The scheme the validator signs under.
	scheme SignatureScheme,
	// The validator's public key. Retained, so it must not be mutated afterward.
	publicKey []byte,
	// The validator's voting weight. Must not be 0.
	weight uint64,
) (Validator, error) {
	validator := Validator{scheme: scheme, publicKey: publicKey, weight: weight}
	if err := validator.validate(); err != nil {
		return Validator{}, fmt.Errorf("creating validator: %w", err)
	}
	return validator, nil
}

// Scheme returns the scheme the validator signs under.
func (v Validator) Scheme() SignatureScheme {
	return v.scheme
}

// PublicKey returns the validator's public key. The caller must not mutate it.
func (v Validator) PublicKey() []byte {
	return v.publicKey
}

// Weight returns the validator's voting weight.
func (v Validator) Weight() uint64 {
	return v.weight
}

// validate returns an error unless the validator is one NewValidator() would accept.
func (v Validator) validate() error {
	keySize, err := publicKeySize(v.scheme)
	if err != nil {
		return fmt.Errorf("validator %x: %w", v.publicKey, err)
	}
	if len(v.publicKey) != keySize {
		return fmt.Errorf("validator public key is %d bytes, want %d", len(v.publicKey), keySize)
	}
	if v.weight == 0 {
		return fmt.Errorf("validator %x has weight 0", v.publicKey)
	}
	return nil
}

// NewValidatorSet returns the validator set of epoch. It returns an error when validators is empty, holds a
// validator NewValidator() would not accept, repeats a public key, or has a total weight above 2^64-1.
func NewValidatorSet(
	// The epoch the validators belong to.
	epoch uint64,
	// The validators, in any order. The slice is copied; the validators' public keys are retained.
	validators []Validator,
) (*ValidatorSet, error) {
	sorted := slices.Clone(validators)
	slices.SortFunc(sorted, func(a Validator, b Validator) int {
		return bytes.Compare(a.publicKey, b.publicKey)
	})
	set, err := newSortedValidatorSet(epoch, sorted)
	if err != nil {
		return nil, fmt.Errorf("creating validator set: %w", err)
	}
	return set, nil
}

// DeserializeValidatorSet parses a validator set from the serialized validator set format. It returns an error
// unless data is exactly one serialized validator set of a supported version whose validators are strictly
// ascending by public key and which NewValidatorSet() would accept.
func DeserializeValidatorSet(
	// The serialized validator set.
	data []byte,
) (*ValidatorSet, error) {
	if len(data) < 1 {
		return nil, fmt.Errorf("serialized validator set is empty")
	}
	if version := data[0]; version != validatorSetVersion {
		return nil, fmt.Errorf("unsupported validator set version %d, want %d", version, validatorSetVersion)
	}
	if len(data) < validatorSetHeaderSize {
		return nil, fmt.Errorf("serialized validator set ends before its validator count")
	}
	epoch := binary.BigEndian.Uint64(data[1:])
	count := uint64(binary.BigEndian.Uint32(data[9:]))
	rest := data[validatorSetHeaderSize:]
	if count > uint64(len(rest)) {
		return nil, fmt.Errorf("serialized validator set declares %d validators in %d bytes", count, len(rest))
	}

	validators := make([]Validator, 0, count)
	for i := uint64(0); i < count; i++ {
		validator, next, err := readValidator(rest)
		if err != nil {
			return nil, fmt.Errorf("reading validator %d: %w", i, err)
		}
		validators = append(validators, validator)
		rest = next
	}
	if len(rest) != 0 {
		return nil, fmt.Errorf("serialized validator set is followed by %d more bytes", len(rest))
	}

	set, err := newSortedValidatorSet(epoch, validators)
	if err != nil {
		return nil, fmt.Errorf("deserializing validator set: %w", err)
	}
	return set, nil
}

// Epoch returns the epoch the validators belong to.
func (s *ValidatorSet) Epoch() uint64 {
	return s.epoch
}

// Validators returns the validators, strictly ascending by public key. The caller must not mutate them.
func (s *ValidatorSet) Validators() []Validator {
	return s.validators
}

// TotalWeight returns the sum of the validators' weights.
func (s *ValidatorSet) TotalWeight() uint64 {
	return s.totalWeight
}

// Quorum returns the weight signers must reach for the set to vouch for a message: the total weight minus the most
// that faulty validators can hold while staying below a third of it.
func (s *ValidatorSet) Quorum() uint64 {
	return s.totalWeight - (s.totalWeight-1)/3
}

// Validator returns the member with publicKey, or false when the set has none.
func (s *ValidatorSet) Validator(
	// The public key to look up.
	publicKey []byte,
) (Validator, bool) {
	index, found := slices.BinarySearchFunc(s.validators, publicKey, func(v Validator, key []byte) int {
		return bytes.Compare(v.publicKey, key)
	})
	if !found {
		return Validator{}, false
	}
	return s.validators[index], true
}

// IsSigner reports whether signature's public key belongs to a member that signs under the signature's scheme, so
// that the signature can count toward the set's quorum. It does not check the signature itself.
func (s *ValidatorSet) IsSigner(
	// The signature to look up.
	signature Signature,
) bool {
	member, found := s.Validator(signature.publicKey)
	return found && member.scheme == signature.scheme
}

// VerifyQuorum returns an error unless the signatures are strictly ascending by public key, each is from a member
// of the set under the scheme that member signs with, each is a valid signature of message, and the signers'
// weight reaches Quorum().
func (s *ValidatorSet) VerifyQuorum(
	// The signed message.
	message []byte,
	// The signatures over message.
	signatures []Signature,
) error {
	if err := CheckSignatureOrder(signatures); err != nil {
		return fmt.Errorf("verifying quorum: %w", err)
	}
	var weight uint64
	for _, signature := range signatures {
		member, found := s.Validator(signature.publicKey)
		if !found {
			return fmt.Errorf("signer %x is not a member of the validator set of epoch %d",
				signature.publicKey, s.epoch)
		}
		if member.scheme != signature.scheme {
			return fmt.Errorf("signer %x signed under scheme %d, "+
				"but the validator set holds its key under scheme %d",
				signature.publicKey, signature.scheme, member.scheme)
		}
		err := verifySignature(signature.scheme, signature.publicKey, message, signature.signature)
		if err != nil {
			return fmt.Errorf("verifying quorum: %w", err)
		}
		// Members' weights sum to totalWeight without overflowing, and each member signs at most once.
		weight += member.weight
	}
	if weight < s.Quorum() {
		return fmt.Errorf("signers hold weight %d of the validator set of epoch %d, below its quorum %d",
			weight, s.epoch, s.Quorum())
	}
	return nil
}

// Serialize returns the validator set in the serialized validator set format: the version, the epoch, the number
// of validators, then each validator's scheme, public key and weight, strictly ascending by public key.
func (s *ValidatorSet) Serialize() []byte {
	serialized := make([]byte, 0, validatorSetHeaderSize+len(s.validators)*(1+32+8))
	serialized = append(serialized, validatorSetVersion)
	serialized = binary.BigEndian.AppendUint64(serialized, s.epoch)
	count := uint32(len(s.validators)) //nolint:gosec // G115 - newSortedValidatorSet bounds the count
	serialized = binary.BigEndian.AppendUint32(serialized, count)
	for _, validator := range s.validators {
		serialized = append(serialized, byte(validator.scheme))
		serialized = append(serialized, validator.publicKey...)
		serialized = binary.BigEndian.AppendUint64(serialized, validator.weight)
	}
	return serialized
}

// CheckSignatureOrder returns an error unless the signatures' public keys are strictly ascending, which also rules
// out a signer appearing twice.
func CheckSignatureOrder(
	// The signatures to check.
	signatures []Signature,
) error {
	for i := 1; i < len(signatures); i++ {
		if bytes.Compare(signatures[i-1].publicKey, signatures[i].publicKey) >= 0 {
			return fmt.Errorf("signature %d: public key %x does not follow public key %x",
				i, signatures[i].publicKey, signatures[i-1].publicKey)
		}
	}
	return nil
}

// newSortedValidatorSet returns the validator set of epoch over validators, which it retains. It returns an error
// unless validators is non-empty, has at most 2^32-1 members, is strictly ascending by public key, holds only
// validators NewValidator() would accept, and has a total weight of at most 2^64-1.
func newSortedValidatorSet(
	// The epoch the validators belong to.
	epoch uint64,
	// The validators, strictly ascending by public key.
	validators []Validator,
) (*ValidatorSet, error) {
	if len(validators) == 0 {
		return nil, fmt.Errorf("validator set of epoch %d has no validators", epoch)
	}
	if uint64(len(validators)) > math.MaxUint32 {
		return nil, fmt.Errorf("validator set of epoch %d has %d validators, more than %d",
			epoch, len(validators), uint64(math.MaxUint32))
	}
	var total uint64
	for i, validator := range validators {
		if err := validator.validate(); err != nil {
			return nil, fmt.Errorf("validator %d: %w", i, err)
		}
		if i > 0 && bytes.Compare(validators[i-1].publicKey, validator.publicKey) >= 0 {
			return nil, fmt.Errorf("validator %d: public key %x does not follow public key %x",
				i, validator.publicKey, validators[i-1].publicKey)
		}
		if validator.weight > math.MaxUint64-total {
			return nil, fmt.Errorf("validator set of epoch %d has a total weight above %d",
				epoch, uint64(math.MaxUint64))
		}
		total += validator.weight
	}
	return &ValidatorSet{epoch: epoch, validators: validators, totalWeight: total}, nil
}

// readValidator parses the serialized validator at the start of data, returning it and the bytes after it.
func readValidator(
	// Bytes that start with a serialized validator.
	data []byte,
) (Validator, []byte, error) {
	if len(data) < 1 {
		return Validator{}, nil, fmt.Errorf("serialized validator ends before its scheme")
	}
	scheme := SignatureScheme(data[0])
	data = data[1:]
	keySize, err := publicKeySize(scheme)
	if err != nil {
		return Validator{}, nil, fmt.Errorf("reading validator: %w", err)
	}
	if len(data) < keySize+8 {
		return Validator{}, nil, fmt.Errorf("serialized validator has %d bytes after its scheme, want %d",
			len(data), keySize+8)
	}
	publicKey := bytes.Clone(data[:keySize])
	weight := binary.BigEndian.Uint64(data[keySize:])
	return Validator{scheme: scheme, publicKey: publicKey, weight: weight}, data[keySize+8:], nil
}
