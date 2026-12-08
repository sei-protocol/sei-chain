package mutation

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// MutationVersion is the serialization version of a Mutation.
type MutationVersion uint8

// DO NOT CHANGE VERSION VALUES!!! Adding new versions is ok, but historical versions should never be removed/changed.
const MutationVersion0 MutationVersion = 0

// mutationListVersion2 begins a list of mutations that carries no count. It is read but no longer written. DO NOT
// CHANGE: historical list versions must never be removed or changed.
const mutationListVersion2 = byte(2)

// mutationListVersion3 begins a list of mutations that carries its count. DO NOT CHANGE: historical list versions
// must never be removed or changed.
const mutationListVersion3 = byte(3)

/*
Serialization schema for Mutation version 0:

| Version | Key Length | Key      | Previous Value Present | Previous Value Length |
|---------|------------|----------|------------------------|-----------------------|
| 1 byte  | 4 bytes    | variable | 1 byte                 | 4 bytes               |

| Previous Value | New Value Present | New Value Length | New Value |
|----------------|-------------------|------------------|-----------|
| variable       | 1 byte            | 4 bytes          | variable  |

Lengths are big-endian. Boolean fields are 0 (false) or 1 (true). A value that is not present has a length of 0.

Serialization schema for a list of mutations, version 2:

| List Version | Mutations                                   |
|--------------|---------------------------------------------|
| 1 byte       | the serialized mutations back to back       |

Serialization schema for a list of mutations, version 3:

| List Version | Mutation Count | Mutations                             |
|--------------|----------------|---------------------------------------|
| 1 byte       | 4 bytes        | the serialized mutations back to back |

The count is big-endian.
*/

const (
	mutationVersionLength     = 1
	mutationBoolLength        = 1
	mutationLengthLength      = 4
	mutationListVersionLength = 1
	mutationCountLength       = 4

	// The length of the smallest mutation encoding: an empty key, and neither value present.
	minSerializedMutationSize = mutationVersionLength + mutationLengthLength +
		2*(mutationBoolLength+mutationLengthLength)
)

// This is a DOS safety mechanism, since deserializing mutations from an untrusted source is a workflow we must support.
// maxSerializedMutationListSize is the largest list encoding, in bytes, that SerializeMutations() produces and
// DeserializeMutations() accepts.
const maxSerializedMutationListSize = 128 << 20 // 128 MiB

// Serialize returns the version 0 encoding of the mutation.
func (m *Mutation) Serialize() []byte {
	return appendMutation(make([]byte, 0, m.serializedSize()), m)
}

// DeserializeMutation decodes one mutation from the front of data, returning it and the number of bytes consumed.
// Bytes after the mutation are ignored. Neither data nor the returned mutation may be modified.
func DeserializeMutation(data []byte) (*Mutation, int, error) {
	reader := mutationReader{data: data}

	version, err := reader.readByte()
	if err != nil {
		return nil, 0, fmt.Errorf("failed to read version: %w", err)
	}
	if MutationVersion(version) != MutationVersion0 {
		return nil, 0, fmt.Errorf("unsupported serialization version: %d", version)
	}

	key, err := reader.readBytes()
	if err != nil {
		return nil, 0, fmt.Errorf("failed to read key: %w", err)
	}
	previousValue, err := reader.readOptionalBytes()
	if err != nil {
		return nil, 0, fmt.Errorf("failed to read previous value: %w", err)
	}
	newValue, err := reader.readOptionalBytes()
	if err != nil {
		return nil, 0, fmt.Errorf("failed to read new value: %w", err)
	}

	mutation := &Mutation{
		Key:           key,
		PreviousValue: previousValue,
		NewValue:      newValue,
	}
	return mutation, len(data) - len(reader.data), nil
}

// SerializeMutations returns the list version 3 encoding of mutations, in order. It returns an error if the encoding
// would be larger than 128 MiB.
func SerializeMutations(mutations []Mutation) ([]byte, error) {
	size := mutationListVersionLength + mutationCountLength
	for i := range mutations {
		size += mutations[i].serializedSize()
	}
	if size > maxSerializedMutationListSize {
		// DeserializeMutations() would refuse this list, so writing it would leave a record that cannot be
		// read back.
		return nil, fmt.Errorf("mutation list is %d bytes, above the limit of %d", size,
			maxSerializedMutationListSize)
	}
	data := make([]byte, 0, size)
	data = append(data, mutationListVersion3)
	//nolint:gosec // a block's mutation count fits in 4 bytes by contract
	data = binary.BigEndian.AppendUint32(data, uint32(len(mutations)))
	for i := range mutations {
		data = appendMutation(data, &mutations[i])
	}
	return data, nil
}

// DeserializeMutations decodes a list of mutations in any list version this package has written. It returns an error
// if data is not exactly one whole list, or is larger than 128 MiB. Neither data nor the returned mutations may be
// modified.
func DeserializeMutations(data []byte) ([]Mutation, error) {
	if len(data) == 0 {
		return nil, errors.New("empty mutation list: missing list version")
	}
	if len(data) > maxSerializedMutationListSize {
		return nil, fmt.Errorf("mutation list is %d bytes, above the limit of %d", len(data),
			maxSerializedMutationListSize)
	}
	version, body := data[0], data[mutationListVersionLength:]
	switch version {
	case mutationListVersion2:
		// Note: version 2 serialization was only ever deployed for use by ephemeral local storage
		// (i.e. local StateWAL). So long as we can convince ourselves that no node is keeping a permanent
		// local StateWAL, this branch will eventually be safe to deprecate (i.e. 1 release cycle after version
		// 3 has been released).
		mutations, err := deserializeMutationListV2(body)
		if err != nil {
			return nil, fmt.Errorf("failed to deserialize list version 2: %w", err)
		}
		return mutations, nil
	case mutationListVersion3:
		mutations, err := deserializeMutationListV3(body)
		if err != nil {
			return nil, fmt.Errorf("failed to deserialize list version 3: %w", err)
		}
		return mutations, nil
	default:
		return nil, fmt.Errorf("unsupported mutation list version %d", version)
	}
}

// deserializeMutationListV2 decodes the mutations that follow the version byte of a list version 2 encoding.
func deserializeMutationListV2(body []byte) ([]Mutation, error) {
	mutations := make([]Mutation, 0)
	for offset := 0; offset < len(body); {
		mutation, consumed, err := DeserializeMutation(body[offset:])
		if err != nil {
			return nil, fmt.Errorf(
				"failed to deserialize mutation %d at offset %d: %w", len(mutations), offset, err)
		}
		mutations = append(mutations, *mutation)
		offset += consumed
	}
	return mutations, nil
}

// deserializeMutationListV3 decodes the count and mutations that follow the version byte of a list version 3
// encoding.
func deserializeMutationListV3(body []byte) ([]Mutation, error) {
	if len(body) < mutationCountLength {
		return nil, fmt.Errorf("need %d count bytes, have %d", mutationCountLength, len(body))
	}
	count := uint64(binary.BigEndian.Uint32(body))
	serialized := body[mutationCountLength:]
	if count > uint64(len(serialized))/minSerializedMutationSize {
		// Checked before allocating, so that a corrupt count cannot demand an arbitrarily large slice.
		return nil, fmt.Errorf("%d mutations cannot fit in %d bytes", count, len(serialized))
	}
	mutations := make([]Mutation, 0, count)
	offset := 0
	for range count {
		mutation, consumed, err := DeserializeMutation(serialized[offset:])
		if err != nil {
			return nil, fmt.Errorf(
				"failed to deserialize mutation %d at offset %d: %w", len(mutations), offset, err)
		}
		mutations = append(mutations, *mutation)
		offset += consumed
	}
	if offset != len(serialized) {
		return nil, fmt.Errorf("%d bytes follow the last of %d mutations", len(serialized)-offset, count)
	}
	return mutations, nil
}

// serializedSize returns the length of the mutation's encoding.
func (m *Mutation) serializedSize() int {
	return mutationVersionLength +
		mutationLengthLength + len(m.Key) +
		mutationBoolLength + mutationLengthLength + len(m.PreviousValue) +
		mutationBoolLength + mutationLengthLength + len(m.NewValue)
}

// appendMutation appends the version 0 encoding of m to data.
func appendMutation(data []byte, m *Mutation) []byte {
	data = append(data, byte(MutationVersion0))
	data = appendMutationBytes(data, m.Key)
	data = appendMutationBool(data, m.PreviousValue != nil)
	data = appendMutationBytes(data, m.PreviousValue)
	data = appendMutationBool(data, m.NewValue != nil)
	data = appendMutationBytes(data, m.NewValue)
	return data
}

// appendMutationBool appends value as a single 0 or 1 byte.
func appendMutationBool(data []byte, value bool) []byte {
	if value {
		return append(data, 1)
	}
	return append(data, 0)
}

// appendMutationBytes appends value prefixed by its 4-byte big-endian length.
func appendMutationBytes(data []byte, value []byte) []byte {
	//nolint:gosec // lengths fit in 4 bytes by contract
	data = binary.BigEndian.AppendUint32(data, uint32(len(value)))
	return append(data, value...)
}

// mutationReader consumes the fields of a serialized Mutation from the front of a byte slice.
type mutationReader struct {
	// The bytes not yet consumed.
	data []byte
}

// readByte consumes a single byte.
func (r *mutationReader) readByte() (byte, error) {
	if len(r.data) < 1 {
		return 0, fmt.Errorf("need 1 byte, have 0")
	}
	value := r.data[0]
	r.data = r.data[1:]
	return value, nil
}

// readBool consumes a single byte, which must be 0 or 1.
func (r *mutationReader) readBool() (bool, error) {
	value, err := r.readByte()
	if err != nil {
		return false, fmt.Errorf("failed to read bool: %w", err)
	}
	switch value {
	case 0:
		return false, nil
	case 1:
		return true, nil
	default:
		return false, fmt.Errorf("invalid bool byte: %d", value)
	}
}

// readBytes consumes a 4-byte big-endian length and that many bytes, returning them without copying.
func (r *mutationReader) readBytes() ([]byte, error) {
	if len(r.data) < mutationLengthLength {
		return nil, fmt.Errorf("need %d length bytes, have %d", mutationLengthLength, len(r.data))
	}
	length := uint64(binary.BigEndian.Uint32(r.data))
	r.data = r.data[mutationLengthLength:]
	if length > uint64(len(r.data)) {
		return nil, fmt.Errorf("need %d bytes, have %d", length, len(r.data))
	}
	value := r.data[:length:length]
	r.data = r.data[length:]
	return value, nil
}

// readOptionalBytes consumes a presence flag followed by a length-prefixed value. It returns nil when the value is
// not present.
func (r *mutationReader) readOptionalBytes() ([]byte, error) {
	present, err := r.readBool()
	if err != nil {
		return nil, fmt.Errorf("failed to read presence flag: %w", err)
	}
	value, err := r.readBytes()
	if err != nil {
		return nil, fmt.Errorf("failed to read value: %w", err)
	}
	if !present {
		if len(value) != 0 {
			return nil, fmt.Errorf("value is not present but has length %d", len(value))
		}
		return nil, nil
	}
	return value, nil
}
