package bud

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math"
)

// ValueForm is how a budlet carries its value or its previous value: the payload itself, or only its SHA-256 hash.
type ValueForm uint8

const (
	// RawValue carries the payload itself.
	RawValue ValueForm = 0

	// HashedValue carries only the SHA-256 hash of the payload.
	HashedValue ValueForm = 1
)

// Budlet is the 4-tuple (key, value, previous value, not-modified-since height) for one key a block modified: a
// leaf of that block's BUD tree. Its leaf commits to the hashes of its value and previous value, so a budlet may
// carry either of them as only its hash and still be the same leaf.
type Budlet struct {
	// The live state database key the block modified. Never empty.
	key []byte

	// The payload the block wrote to the key.
	value budletValue

	// The payload this budlet proves the key held at every height in [notModifiedSince, block height).
	previousValue budletValue

	// The inclusive lower bound of the heights at which this budlet proves the key held previousValue.
	notModifiedSince uint64
}

// budletValue is a budlet's value or previous value: the payload, or only its SHA-256 hash.
type budletValue struct {
	// How the value is carried.
	form ValueForm

	// The payload. Set only when form is RawValue.
	payload []byte

	// The SHA-256 hash of the payload. Set only when form is HashedValue.
	hash [32]byte
}

// NewBudlet returns the budlet for one key a block modified, carrying both of its values as payloads, or an error
// if a parameter is out of bounds.
func NewBudlet(
	// The live state database key the block modified. Must not be empty or longer than 2^32-1 bytes. Retained,
	// so it must not be mutated afterward.
	key []byte,
	// The payload the block wrote to the key. Must not be longer than 2^32-1 bytes. Retained, so it must not be
	// mutated afterward.
	value []byte,
	// The payload this budlet proves the key held at every height in [notModifiedSince, block height). Must not
	// be longer than 2^32-1 bytes. Retained, so it must not be mutated afterward.
	previousValue []byte,
	// The inclusive lower bound of the heights at which this budlet proves the key held previousValue. Must be
	// below the block's height.
	notModifiedSince uint64,
) (*Budlet, error) {
	budlet := &Budlet{
		key:              key,
		value:            budletValue{form: RawValue, payload: value},
		previousValue:    budletValue{form: RawValue, payload: previousValue},
		notModifiedSince: notModifiedSince,
	}
	if err := budlet.validate(); err != nil {
		return nil, fmt.Errorf("creating budlet: %w", err)
	}
	return budlet, nil
}

// DeserializeBudlet parses a budlet from its serialization. It returns an error unless data is exactly one
// serialized budlet with valid value forms that NewBudlet() would accept. The serialization carries no version:
// the caller takes it from the BUD version of the BUD tree or BUD proof the budlet came with.
func DeserializeBudlet(
	// The serialized budlet.
	data []byte,
) (*Budlet, error) {
	budlet, rest, err := readBudlet(data)
	if err != nil {
		return nil, fmt.Errorf("deserializing budlet: %w", err)
	}
	if len(rest) != 0 {
		return nil, fmt.Errorf("serialized budlet is followed by %d more bytes", len(rest))
	}
	return budlet, nil
}

// Key returns the live state database key the block modified. The caller must not mutate it.
func (b *Budlet) Key() []byte {
	return b.key
}

// Value returns the payload the block wrote to the key, or false when the budlet carries only its hash. The
// caller must not mutate it.
func (b *Budlet) Value() ([]byte, bool) {
	return b.value.payload, b.value.form == RawValue
}

// ValueHash returns the SHA-256 hash of the payload the block wrote to the key.
func (b *Budlet) ValueHash() [32]byte {
	return b.value.digest()
}

// PreviousValue returns the payload the budlet proves the key held at every height in [NotModifiedSince(), block
// height), or false when the budlet carries only its hash. The caller must not mutate it.
func (b *Budlet) PreviousValue() ([]byte, bool) {
	return b.previousValue.payload, b.previousValue.form == RawValue
}

// PreviousValueHash returns the SHA-256 hash of the payload the budlet proves the key held at every height in
// [NotModifiedSince(), block height).
func (b *Budlet) PreviousValueHash() [32]byte {
	return b.previousValue.digest()
}

// NotModifiedSince returns the inclusive lower bound of the heights at which the budlet proves the key held
// PreviousValue().
func (b *Budlet) NotModifiedSince() uint64 {
	return b.notModifiedSince
}

// Serialize returns the budlet's serialization, which carries each value in the form the budlet holds it. The
// serialization carries no version; it is defined by the BUD version.
func (b *Budlet) Serialize() []byte {
	return b.appendSerialized(make([]byte, 0, b.serializedSize()))
}

// withValueForms returns a copy of the budlet carrying its value in valueForm and its previous value in
// previousValueForm. It returns an error for an unknown form, or for RawValue where the budlet holds only a hash.
func (b *Budlet) withValueForms(
	// The form to carry the value in.
	valueForm ValueForm,
	// The form to carry the previous value in.
	previousValueForm ValueForm,
) (*Budlet, error) {
	value, err := b.value.inForm(valueForm)
	if err != nil {
		return nil, fmt.Errorf("value: %w", err)
	}
	previousValue, err := b.previousValue.inForm(previousValueForm)
	if err != nil {
		return nil, fmt.Errorf("previous value: %w", err)
	}
	budlet := &Budlet{key: b.key, value: value, previousValue: previousValue, notModifiedSince: b.notModifiedSince}
	return budlet, nil
}

// serializedSize returns the length of the budlet's serialization.
func (b *Budlet) serializedSize() int {
	return 4 + len(b.key) + b.value.serializedSize() + b.previousValue.serializedSize() + 8
}

// appendSerialized appends the budlet's serialization to dst and returns the extended slice.
func (b *Budlet) appendSerialized(
	// The bytes to append to.
	dst []byte,
) []byte {
	dst = appendLengthPrefixed(dst, b.key)
	dst = b.value.appendSerialized(dst)
	dst = b.previousValue.appendSerialized(dst)
	return binary.BigEndian.AppendUint64(dst, b.notModifiedSince)
}

// appendLeafPreimage appends the input to the budlet's BUD tree leaf hash, the key followed by the hashes of its
// values and its not-modified-since height, to dst and returns the extended slice.
func (b *Budlet) appendLeafPreimage(
	// The bytes to append to.
	dst []byte,
) []byte {
	dst = appendLengthPrefixed(dst, b.key)
	valueHash := b.value.digest()
	dst = append(dst, valueHash[:]...)
	previousValueHash := b.previousValue.digest()
	dst = append(dst, previousValueHash[:]...)
	return binary.BigEndian.AppendUint64(dst, b.notModifiedSince)
}

// digest returns the SHA-256 hash of the value's payload.
func (v *budletValue) digest() [32]byte {
	if v.form == HashedValue {
		return v.hash
	}
	return sha256.Sum256(v.payload)
}

// inForm returns the value carried in form. It returns an error for an unknown form, or for RawValue where the
// value holds only a hash.
func (v *budletValue) inForm(
	// The form to carry the value in.
	form ValueForm,
) (budletValue, error) {
	switch form {
	case RawValue:
		if v.form != RawValue {
			return budletValue{}, fmt.Errorf("the payload is not available, only its hash")
		}
		return *v, nil
	case HashedValue:
		return budletValue{form: HashedValue, hash: v.digest()}, nil
	default:
		return budletValue{}, fmt.Errorf("unknown value form %d", form)
	}
}

// serializedSize returns the length of the value's serialization.
func (v *budletValue) serializedSize() int {
	if v.form == HashedValue {
		return 1 + 32
	}
	return 1 + 4 + len(v.payload)
}

// appendSerialized appends the value's serialization, its form followed by either its length-prefixed payload or
// its hash, to dst and returns the extended slice.
func (v *budletValue) appendSerialized(
	// The bytes to append to.
	dst []byte,
) []byte {
	dst = append(dst, byte(v.form))
	if v.form == HashedValue {
		return append(dst, v.hash[:]...)
	}
	return appendLengthPrefixed(dst, v.payload)
}

// appendLengthPrefixed appends field's length as a u32be, then field, to serialized and returns the extended slice.
func appendLengthPrefixed(
	// The bytes to append to.
	serialized []byte,
	// The field to append.
	field []byte,
) []byte {
	fieldLength := uint32(len(field)) //nolint:gosec // G115 - the constructors bound the length
	serialized = binary.BigEndian.AppendUint32(serialized, fieldLength)
	return append(serialized, field...)
}

// readBudlet parses the serialized budlet at the start of data, returning it and the bytes after it.
func readBudlet(
	// Bytes that start with a serialized budlet.
	data []byte,
) (*Budlet, []byte, error) {
	key, data, err := readLengthPrefixed(data)
	if err != nil {
		return nil, nil, fmt.Errorf("reading key: %w", err)
	}
	value, data, err := readBudletValue(data)
	if err != nil {
		return nil, nil, fmt.Errorf("reading value: %w", err)
	}
	previousValue, data, err := readBudletValue(data)
	if err != nil {
		return nil, nil, fmt.Errorf("reading previous value: %w", err)
	}

	if len(data) < 8 {
		return nil, nil, fmt.Errorf("serialized budlet ends before its not-modified-since height")
	}
	notModifiedSince := binary.BigEndian.Uint64(data)
	rest := data[8:]

	budlet := &Budlet{key: key, value: value, previousValue: previousValue, notModifiedSince: notModifiedSince}
	if err := budlet.validate(); err != nil {
		return nil, nil, fmt.Errorf("invalid budlet: %w", err)
	}
	return budlet, rest, nil
}

// readBudletValue parses the serialized value or previous value at the start of data, returning it and the bytes
// after it.
func readBudletValue(
	// Bytes that start with a serialized budlet value.
	data []byte,
) (budletValue, []byte, error) {
	if len(data) < 1 {
		return budletValue{}, nil, fmt.Errorf("serialized budlet ends before a value form")
	}
	form := ValueForm(data[0])
	data = data[1:]
	switch form {
	case RawValue:
		payload, rest, err := readLengthPrefixed(data)
		if err != nil {
			return budletValue{}, nil, fmt.Errorf("reading payload: %w", err)
		}
		return budletValue{form: RawValue, payload: payload}, rest, nil
	case HashedValue:
		if len(data) < 32 {
			return budletValue{}, nil, fmt.Errorf("serialized budlet ends inside a value hash")
		}
		return budletValue{form: HashedValue, hash: [32]byte(data[:32])}, data[32:], nil
	default:
		return budletValue{}, nil, fmt.Errorf("unknown value form %d", form)
	}
}

// readLengthPrefixed parses the length-prefixed key or payload at the start of data, returning a copy of it and the
// bytes after it. The copy is never nil, even when empty.
func readLengthPrefixed(
	// Bytes that start with a length-prefixed field.
	data []byte,
) ([]byte, []byte, error) {
	if len(data) < 4 {
		return nil, nil, fmt.Errorf("serialized budlet ends before a field length")
	}
	fieldLength := uint64(binary.BigEndian.Uint32(data))
	data = data[4:]
	if uint64(len(data)) < fieldLength {
		return nil, nil, fmt.Errorf("serialized budlet ends inside a %d byte field", fieldLength)
	}
	return append([]byte{}, data[:fieldLength]...), data[fieldLength:], nil
}

// validate returns an error unless the budlet's key is within the bounds NewBudlet() accepts and its values are
// valid.
func (b *Budlet) validate() error {
	if len(b.key) == 0 {
		return fmt.Errorf("key is empty")
	}
	if uint64(len(b.key)) > math.MaxUint32 {
		return fmt.Errorf("key is %d bytes, more than %d", len(b.key), uint64(math.MaxUint32))
	}
	if err := b.value.validate(); err != nil {
		return fmt.Errorf("value: %w", err)
	}
	if err := b.previousValue.validate(); err != nil {
		return fmt.Errorf("previous value: %w", err)
	}
	return nil
}

// validate returns an error unless the value has a known form and, when it carries its payload, the payload is at
// most 2^32-1 bytes.
func (v *budletValue) validate() error {
	switch v.form {
	case RawValue:
		if uint64(len(v.payload)) > math.MaxUint32 {
			return fmt.Errorf("payload is %d bytes, more than %d", len(v.payload), uint64(math.MaxUint32))
		}
		return nil
	case HashedValue:
		return nil
	default:
		return fmt.Errorf("unknown value form %d", v.form)
	}
}

// checkBudletsValid returns an error unless every budlet is non-nil and one NewBudlet() would accept.
func checkBudletsValid(
	// The budlets to check.
	budlets []*Budlet,
) error {
	for i, budlet := range budlets {
		if budlet == nil {
			return fmt.Errorf("budlet %d is nil", i)
		}
		if err := budlet.validate(); err != nil {
			return fmt.Errorf("budlet %d: %w", i, err)
		}
	}
	return nil
}

// checkBudletsSortedByKey returns an error unless the budlets' keys are strictly increasing.
func checkBudletsSortedByKey(
	// The budlets to check.
	budlets []*Budlet,
) error {
	for i := 1; i < len(budlets); i++ {
		if bytes.Compare(budlets[i-1].key, budlets[i].key) >= 0 {
			return fmt.Errorf("budlet %d: key %x does not follow key %x",
				i, budlets[i].key, budlets[i-1].key)
		}
	}
	return nil
}
