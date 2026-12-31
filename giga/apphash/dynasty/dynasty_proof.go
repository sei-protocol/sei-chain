package dynasty

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"

	"github.com/sei-protocol/sei-chain/giga/apphash/bud"
	"github.com/sei-protocol/sei-chain/giga/apphash/validatorset"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/sc/flatkv/ktype"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/sc/flatkv/vtype"
)

const (
	// dynastyProofVersion is the version of the serialized dynasty proof format produced by this package.
	dynastyProofVersion uint8 = 1

	// dynastyProofHeaderSize is the length of the version, chain ID, start epoch, end epoch and entry count that
	// start a serialized dynasty proof.
	dynastyProofHeaderSize = 1 + 8 + 8 + 8 + 4

	// entryLengthSize is the length of the prefix giving the size of each serialized entry.
	entryLengthSize = 4

	// validatorSetModule is the misc module of the row the chain writes the next epoch's validator set to.
	validatorSetModule = "autobahn"

	// validatorSetRowKey is the key, within validatorSetModule, of the row the chain writes the next epoch's
	// validator set to.
	validatorSetRowKey = "next_validator_set"
)

// DynastyProof proves the validator set of its end epoch to a verifier that trusts the validator set of its start
// epoch. Each entry is a signed state proof of the validator set row, which the chain writes on the last block of
// an epoch with the validator set of the next epoch. A DynastyProof is immutable; create one with
// NewDynastyProof(), DeserializeDynastyProof() or BuildDynastyProof().
type DynastyProof struct {
	// The EVM chain ID of the chain the proof is about.
	chainID uint64

	// The epoch of the validator set the verifier must already trust.
	startEpoch uint64

	// The epoch of the validator set the proof proves.
	endEpoch uint64

	// The signed state proofs of the validator set row, in the order they are verified.
	entries []*bud.SignedStateProof
}

// NewDynastyProof returns the dynasty proof made of entries. It returns an error unless there is at least one entry,
// none is nil, and startEpoch is below endEpoch. It does not verify the entries.
func NewDynastyProof(
	// The EVM chain ID of the chain the proof is about.
	chainID uint64,
	// The epoch of the validator set the verifier must already trust.
	startEpoch uint64,
	// The epoch of the validator set the proof proves.
	endEpoch uint64,
	// The signed state proofs of the validator set row, in the order they are verified. The slice is retained, so
	// it must not be mutated afterward.
	entries []*bud.SignedStateProof,
) (*DynastyProof, error) {
	if startEpoch >= endEpoch {
		return nil, fmt.Errorf("creating dynasty proof: start epoch %d is not below end epoch %d",
			startEpoch, endEpoch)
	}
	if len(entries) == 0 {
		return nil, fmt.Errorf("creating dynasty proof: no entries")
	}
	if uint64(len(entries)) > math.MaxUint32 {
		return nil, fmt.Errorf("creating dynasty proof: %d entries, more than %d",
			len(entries), uint64(math.MaxUint32))
	}
	for i, entry := range entries {
		if entry == nil {
			return nil, fmt.Errorf("creating dynasty proof: entry %d is nil", i)
		}
	}
	return &DynastyProof{chainID: chainID, startEpoch: startEpoch, endEpoch: endEpoch, entries: entries}, nil
}

// DeserializeDynastyProof parses a dynasty proof from the serialized dynasty proof format. It returns an error unless
// data is exactly a supported version, a header and length-prefixed entries, each of which deserializes, that
// NewDynastyProof() would accept. It does not verify the entries.
func DeserializeDynastyProof(
	// The serialized dynasty proof.
	data []byte,
) (*DynastyProof, error) {
	if len(data) < 1 {
		return nil, fmt.Errorf("serialized dynasty proof is empty")
	}
	if version := data[0]; version != dynastyProofVersion {
		return nil, fmt.Errorf("unsupported dynasty proof version %d, want %d", version, dynastyProofVersion)
	}
	if len(data) < dynastyProofHeaderSize {
		return nil, fmt.Errorf("serialized dynasty proof ends before its entry count")
	}
	chainID := binary.BigEndian.Uint64(data[1:])
	startEpoch := binary.BigEndian.Uint64(data[9:])
	endEpoch := binary.BigEndian.Uint64(data[17:])
	count := uint64(binary.BigEndian.Uint32(data[25:]))
	rest := data[dynastyProofHeaderSize:]
	if count > uint64(len(rest)) {
		return nil, fmt.Errorf("serialized dynasty proof declares %d entries in %d bytes", count, len(rest))
	}

	entries := make([]*bud.SignedStateProof, 0, count)
	for i := uint64(0); i < count; i++ {
		entry, next, err := readEntry(rest)
		if err != nil {
			return nil, fmt.Errorf("deserializing dynasty proof: entry %d: %w", i, err)
		}
		entries = append(entries, entry)
		rest = next
	}
	if len(rest) != 0 {
		return nil, fmt.Errorf("serialized dynasty proof is followed by %d more bytes", len(rest))
	}

	proof, err := NewDynastyProof(chainID, startEpoch, endEpoch, entries)
	if err != nil {
		return nil, fmt.Errorf("deserializing dynasty proof: %w", err)
	}
	return proof, nil
}

// ValidatorSetKey returns the live state database key of the row the chain writes, on the last block of each
// epoch, with the validator set of the next epoch.
func ValidatorSetKey() []byte {
	return ktype.BuildPhysicalKey(validatorSetModule, []byte(validatorSetRowKey))
}

// ChainID returns the EVM chain ID of the chain the proof is about.
func (p *DynastyProof) ChainID() uint64 {
	return p.chainID
}

// StartEpoch returns the epoch of the validator set the verifier must already trust.
func (p *DynastyProof) StartEpoch() uint64 {
	return p.startEpoch
}

// EndEpoch returns the epoch of the validator set the proof proves.
func (p *DynastyProof) EndEpoch() uint64 {
	return p.endEpoch
}

// Entries returns the signed state proofs of the validator set row, in the order they are verified. The caller must
// not mutate them.
func (p *DynastyProof) Entries() []*bud.SignedStateProof {
	return p.entries
}

// Verify returns the validator set of the proof's end epoch, proven from anchor. It returns an error unless the
// proof is for chainID, anchor is the validator set of the proof's start epoch, every entry verifies against the
// validator set the one before it proved (the first against anchor), and the last entry proves the end epoch.
func (p *DynastyProof) Verify(
	// The EVM chain ID of the chain the verifier follows.
	chainID uint64,
	// The validator set the verifier trusts.
	anchor *validatorset.ValidatorSet,
) (*validatorset.ValidatorSet, error) {
	if p.chainID != chainID {
		return nil, fmt.Errorf("dynasty proof is for chain %d, want %d", p.chainID, chainID)
	}
	if anchor.Epoch() != p.startEpoch {
		return nil, fmt.Errorf("dynasty proof starts at epoch %d, "+
			"but the anchor is the validator set of epoch %d", p.startEpoch, anchor.Epoch())
	}
	current := anchor
	for i, entry := range p.entries {
		next, err := verifyEntry(p.chainID, current, entry)
		if err != nil {
			return nil, fmt.Errorf("dynasty proof entry %d: %w", i, err)
		}
		current = next
	}
	if current.Epoch() != p.endEpoch {
		return nil, fmt.Errorf("dynasty proof ends at the validator set of epoch %d, but claims epoch %d",
			current.Epoch(), p.endEpoch)
	}
	return current, nil
}

// Serialize returns the proof in the serialized dynasty proof format: the version, the chain ID, the start and end
// epochs, the number of entries, then each entry's length and serialized signed state proof. Errors if an entry
// cannot be serialized.
func (p *DynastyProof) Serialize() ([]byte, error) {
	serialized := make([]byte, 0, dynastyProofHeaderSize)
	serialized = append(serialized, dynastyProofVersion)
	serialized = binary.BigEndian.AppendUint64(serialized, p.chainID)
	serialized = binary.BigEndian.AppendUint64(serialized, p.startEpoch)
	serialized = binary.BigEndian.AppendUint64(serialized, p.endEpoch)
	count := uint32(len(p.entries)) //nolint:gosec // G115 - NewDynastyProof() bounds the count
	serialized = binary.BigEndian.AppendUint32(serialized, count)
	for i, entry := range p.entries {
		entryBytes, err := entry.Serialize()
		if err != nil {
			return nil, fmt.Errorf("serializing dynasty proof entry %d: %w", i, err)
		}
		if uint64(len(entryBytes)) > math.MaxUint32 {
			return nil, fmt.Errorf("serializing dynasty proof entry %d: %d bytes, more than %d",
				i, len(entryBytes), uint64(math.MaxUint32))
		}
		serialized = binary.BigEndian.AppendUint32(serialized, uint32(len(entryBytes)))
		serialized = append(serialized, entryBytes...)
	}
	return serialized, nil
}

// verifyEntry returns the validator set entry proves, given that the verifier trusts current. It returns an error
// unless entry's block is on chainID, its signatures are a quorum of current over its block's app vote, it proves
// the validator set row, and the proven validator set is of the epoch after the one entry's block is in.
func verifyEntry(
	// The EVM chain ID of the chain the dynasty proof is about.
	chainID uint64,
	// The validator set the verifier trusts.
	current *validatorset.ValidatorSet,
	// The entry to verify.
	entry *bud.SignedStateProof,
) (*validatorset.ValidatorSet, error) {
	appHashData := entry.StateProof().AppHashData()
	if appHashData.ChainID() != chainID {
		return nil, fmt.Errorf("block %d is on chain %d, want %d",
			appHashData.BlockHeight(), appHashData.ChainID(), chainID)
	}
	if err := entry.Verify(current); err != nil {
		return nil, fmt.Errorf("verifying signatures: %w", err)
	}
	proven, err := provenValidatorSet(entry)
	if err != nil {
		return nil, err
	}
	if appHashData.Epoch() == math.MaxUint64 || proven.Epoch() != appHashData.Epoch()+1 {
		return nil, fmt.Errorf("block %d of epoch %d wrote the validator set of epoch %d",
			appHashData.BlockHeight(), appHashData.Epoch(), proven.Epoch())
	}
	return proven, nil
}

// provenValidatorSet returns the validator set entry's block wrote to the validator set row. It returns an error
// unless entry proves the validator set row, carries the value its block wrote as a payload, and that payload is a
// misc value holding a serialized validator set.
func provenValidatorSet(
	// The entry whose proven validator set to return.
	entry *bud.SignedStateProof,
) (*validatorset.ValidatorSet, error) {
	stateProof := entry.StateProof()
	if !bytes.Equal(stateProof.Key(), ValidatorSetKey()) {
		return nil, fmt.Errorf("entry proves key %x, not the validator set row", stateProof.Key())
	}
	payload, raw := stateProof.ValueAt(stateProof.EndHeight())
	if !raw {
		return nil, fmt.Errorf("entry carries the validator set of block %d only as a hash",
			stateProof.EndHeight())
	}
	if len(payload) < 1 || payload[0] != byte(vtype.MiscDataVersion0) {
		return nil, fmt.Errorf("validator set row of block %d is not a misc value of version %d",
			stateProof.EndHeight(), vtype.MiscDataVersion0)
	}
	proven, err := validatorset.DeserializeValidatorSet(payload[1:])
	if err != nil {
		return nil, fmt.Errorf("validator set row of block %d: %w", stateProof.EndHeight(), err)
	}
	return proven, nil
}

// readEntry parses the length-prefixed serialized signed state proof at the start of data, returning it and the
// bytes after it.
func readEntry(
	// Bytes that start with a length-prefixed serialized signed state proof.
	data []byte,
) (*bud.SignedStateProof, []byte, error) {
	if len(data) < entryLengthSize {
		return nil, nil, fmt.Errorf("serialized dynasty proof ends before an entry length")
	}
	length := uint64(binary.BigEndian.Uint32(data))
	data = data[entryLengthSize:]
	if uint64(len(data)) < length {
		return nil, nil, fmt.Errorf("serialized dynasty proof ends inside a %d byte entry", length)
	}
	entry, err := bud.DeserializeSignedStateProof(data[:length])
	if err != nil {
		return nil, nil, fmt.Errorf("reading entry: %w", err)
	}
	return entry, data[length:], nil
}
