package types

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/cloudflare/circl/sign/slhdsa"

	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/pqsig"
)

const (
	pqRootScheme = slhdsa.SHAKE_192f
	// PQRootKeySize is the size of an encoded PQ root public key.
	PQRootKeySize       = 48
	pqRootSignatureSize = 35_664

	pqCertHeaderSize = 1 + 8 // scheme and serial
)

var (
	pqRootContext = []byte("sei_giga_pq_root")
	pqCertTag     = []byte("sei_giga_pq_hot_cert")
)

// PQCert is a statement by a validator's offline root key that the validator signs consensus with Key, a
// public key of Scheme. Of a scheme's valid certificates, the one with the highest Serial is in force.
type PQCert struct {
	Scheme    *pqsig.Scheme
	Serial    uint64
	Key       []byte
	Signature []byte
}

// message returns what the root key signs.
func (c *PQCert) message(validator PublicKey) []byte {
	m := append([]byte{byte(len(pqCertTag))}, pqCertTag...) //nolint:gosec // a short constant.
	m = append(m, validator.Bytes()...)
	m = append(m, c.Scheme.ID)
	m = binary.BigEndian.AppendUint64(m, c.Serial)
	return append(m, c.Key...)
}

// GeneratePQRoot returns a new root key and its encoded public key.
func GeneratePQRoot() (*slhdsa.PrivateKey, []byte, error) {
	pub, key, err := slhdsa.GenerateKey(rand.Reader, pqRootScheme)
	if err != nil {
		return nil, nil, err
	}
	raw, err := pub.MarshalBinary()
	return &key, raw, err
}

// NewPQCert certifies key, an encoded public key of a pqsig scheme, as validator's.
func NewPQCert(root *slhdsa.PrivateKey, validator PublicKey, serial uint64, key []byte) (*PQCert, error) {
	scheme, err := pqsig.OfKey(key)
	if err != nil {
		return nil, err
	}
	c := &PQCert{Scheme: scheme, Serial: serial, Key: key}
	sig, err := slhdsa.SignDeterministic(root, slhdsa.NewMessage(c.message(validator)), pqRootContext)
	if err != nil {
		return nil, err
	}
	c.Signature = sig
	return c, nil
}

// Encode returns the certificate as Axion encodes it.
func (c *PQCert) Encode() []byte {
	out := binary.BigEndian.AppendUint64([]byte{c.Scheme.ID}, c.Serial)
	return append(append(out, c.Key...), c.Signature...)
}

// DecodePQCert decodes a certificate without verifying it.
func DecodePQCert(raw []byte) (*PQCert, error) {
	if len(raw) == 0 {
		return nil, errors.New("PQ certificate: empty")
	}
	scheme, ok := pqsig.ByID(raw[0])
	if !ok {
		return nil, fmt.Errorf("PQ certificate: unsupported scheme %#x", raw[0])
	}
	keyEnd := pqCertHeaderSize + scheme.PublicKeySize()
	if size := keyEnd + pqRootSignatureSize; len(raw) != size {
		return nil, fmt.Errorf("PQ certificate: %d bytes, want %d", len(raw), size)
	}
	return &PQCert{
		Scheme:    scheme,
		Serial:    binary.BigEndian.Uint64(raw[1:pqCertHeaderSize]),
		Key:       bytes.Clone(raw[pqCertHeaderSize:keyEnd]),
		Signature: bytes.Clone(raw[keyEnd:]),
	}, nil
}

// CertifiedPQKey returns the key of scheme that the valid certificate with the highest serial among certs gives
// validator under root, an encoded root public key. It fails when none is valid, and when two keys share that serial.
func CertifiedPQKey(certs []*PQCert, root []byte, validator PublicKey, scheme *pqsig.Scheme) ([]byte, error) {
	rootKey := slhdsa.PublicKey{ID: pqRootScheme}
	if err := rootKey.UnmarshalBinary(root); err != nil || len(root) != PQRootKeySize {
		return nil, fmt.Errorf("PQ root key of %s: want %d bytes", validator, PQRootKeySize)
	}
	var newest *PQCert
	for _, c := range certs {
		if c.Scheme != scheme {
			continue
		}
		superseded := newest != nil && (c.Serial < newest.Serial || (c.Serial == newest.Serial && bytes.Equal(c.Key, newest.Key)))
		if superseded || !slhdsa.Verify(&rootKey, slhdsa.NewMessage(c.message(validator)), c.Signature, pqRootContext) {
			continue
		}
		if newest != nil && c.Serial == newest.Serial {
			// Not final: a certificate with a higher serial would settle it.
			newest = &PQCert{Scheme: scheme, Serial: c.Serial}
			continue
		}
		newest = c
	}
	switch {
	case newest == nil:
		return nil, fmt.Errorf("no valid %s certificate for %s", scheme.Name(), validator)
	case newest.Key == nil:
		return nil, fmt.Errorf("%s has PQ certificates for different keys at serial %d", validator, newest.Serial)
	}
	return newest.Key, nil
}
