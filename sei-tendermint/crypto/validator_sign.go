package crypto

import (
	"bytes"
	"encoding/binary"
	"fmt"

	"golang.org/x/crypto/sha3"
)

// authPrefix is SIP-5's SIP5_AUTH_PREFIX: an EIP-191 version 0x00 header with
// the zero address, followed by "SEI_SIP_5_AUTH_V1".
var authPrefix = append(append([]byte{0x19, 0x00}, make([]byte, 20)...), "SEI_SIP_5_AUTH_V1"...)

// authKindValSign is SIP-5's AUTH_KIND_VAL_SIGN.
const authKindValSign byte = 0x05

// SIP-5 authorization kinds of validator key operations.
const (
	AuthKindValRotate   byte = 0x06
	AuthKindValPop      byte = 0x07
	AuthKindValDecommit byte = 0x0c
	AuthKindValActivate byte = 0x0d
)

// consensusAlgIDs are the SIP-5 algorithm identifiers of the consensus key
// schemes a validator key operation may name.
var consensusAlgIDs = map[string]uint8{
	KeyTypeMLDSA44:        0x01,
	KeyTypeMLDSA65:        0x02,
	KeyTypeMLDSA87:        0x03,
	KeyTypeSLHDSASHA2128s: 0x10,
	// Reserved for the other SLH-DSA parameter sets: 0x11 SHA2-128f,
	// 0x12 SHA2-192s, 0x13 SHA2-192f, 0x14 SHA2-256s, 0x15 SHA2-256f,
	// 0x16 SHAKE-128s, 0x17 SHAKE-128f, 0x18 SHAKE-192s, 0x19 SHAKE-192f,
	// 0x1a SHAKE-256s, 0x1b SHAKE-256f.
}

// ConsensusAlgID returns the SIP-5 algorithm identifier of keyType, when a
// validator key operation may name it.
func ConsensusAlgID(keyType string) (uint8, bool) {
	id, ok := consensusAlgIDs[keyType]
	return id, ok
}

// ValidatorKeyMessage returns the SIP-5 validator key message of kind:
// keccak256(SIP5_AUTH_PREFIX || kind || rlp([chainID, operator, oldConsAddr,
// nonce, alg_id, pk])). oldConsAddr is empty on validator creation.
func ValidatorKeyMessage(kind byte, chainID string, operator, oldConsAddr []byte, nonce uint64, pk PubKey) ([]byte, error) {
	algID, ok := ConsensusAlgID(pk.Type())
	if !ok {
		return nil, fmt.Errorf("no SIP-5 algorithm identifier for %s", pk.Type())
	}
	fields := bytes.Join([][]byte{
		rlpString([]byte(chainID)),
		rlpString(operator),
		rlpString(oldConsAddr),
		rlpUint(nonce),
		rlpUint(uint64(algID)),
		rlpString(pk.Bytes()),
	}, nil)
	h := sha3.NewLegacyKeccak256()
	h.Write(authPrefix)
	h.Write([]byte{kind})
	h.Write(rlpList(fields))
	return h.Sum(nil), nil
}

// ValidatorSignMessage returns SIP-5's validator_sign_message for signBytes:
// keccak256(SIP5_AUTH_PREFIX || AUTH_KIND_VAL_SIGN || rlp([signBytes])).
func ValidatorSignMessage(signBytes []byte) []byte {
	h := sha3.NewLegacyKeccak256()
	h.Write(authPrefix)
	h.Write([]byte{authKindValSign})
	h.Write(rlpList(rlpString(signBytes)))
	return h.Sum(nil)
}

// signedMessage returns the message a key of keyType signs for msg: msg itself
// for ed25519, and its validator sign message for every other scheme.
func signedMessage(keyType string, msg []byte) []byte {
	if keyType == KeyTypeEd25519 {
		return msg
	}
	return ValidatorSignMessage(msg)
}

// rlpString returns the RLP encoding of the byte string b.
func rlpString(b []byte) []byte {
	if len(b) == 1 && b[0] < 0x80 {
		return []byte{b[0]}
	}
	return append(rlpHeader(0x80, len(b)), b...)
}

// rlpUint returns the RLP encoding of n, a big-endian byte string without
// leading zeros.
func rlpUint(n uint64) []byte {
	b := binary.BigEndian.AppendUint64(nil, n)
	for len(b) > 0 && b[0] == 0 {
		b = b[1:]
	}
	return rlpString(b)
}

// rlpList returns the RLP encoding of the list whose encoded items are payload.
func rlpList(payload []byte) []byte {
	return append(rlpHeader(0xc0, len(payload)), payload...)
}

// rlpHeader returns the RLP header of a string (base 0x80) or list (base 0xc0)
// of n payload bytes.
func rlpHeader(base byte, n int) []byte {
	if n <= 55 {
		return []byte{base + byte(n)} //nolint:gosec // G115 n is at most 55
	}
	size := binary.BigEndian.AppendUint64(nil, uint64(n))
	for size[0] == 0 {
		size = size[1:]
	}
	return append([]byte{base + 55 + byte(len(size))}, size...) //nolint:gosec // G115 len(size) is at most 8
}
