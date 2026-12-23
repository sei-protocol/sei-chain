// Package slhdsasha2128s provides the SLH-DSA-SHA2-128s validator consensus public key for
// staking and other SDK modules. It is not an account key.
package slhdsasha2128s

import (
	"crypto/subtle"
	"fmt"

	"github.com/sei-protocol/sei-chain/sei-cosmos/codec"
	codectypes "github.com/sei-protocol/sei-chain/sei-cosmos/codec/types"
	cryptotypes "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/types/errors"
	tmcrypto "github.com/sei-protocol/sei-chain/sei-tendermint/crypto"
)

const (
	// PubKeyName is the amino route of the public key.
	PubKeyName = "sei-tendermint/PubKeySlhDsaSha2128s"
	// KeyType is the consensus parameter name of the scheme.
	KeyType = string(tmcrypto.KeyTypeSLHDSASHA2128s)
)

var _ cryptotypes.PubKey = &PubKey{}
var _ codec.AminoMarshaler = &PubKey{}
var _ codectypes.UnpackInterfacesMessage = &PubKey{}

func (pubKey *PubKey) tm() (tmcrypto.PubKey, error) {
	return tmcrypto.PubKeyFromBytes(tmcrypto.KeyTypeSLHDSASHA2128s, pubKey.Key)
}

// Address is the SHA256-20 of the raw public key bytes, as Tendermint computes it.
func (pubKey *PubKey) Address() tmcrypto.Address {
	k, err := pubKey.tm()
	if err != nil {
		panic(fmt.Sprintf("slhdsasha2128s: %v", err))
	}
	return k.Address()
}

// UnpackInterfaces rejects a key that is not a valid public key of the scheme.
func (pubKey *PubKey) UnpackInterfaces(codectypes.AnyUnpacker) error {
	if _, err := pubKey.tm(); err != nil {
		return errors.Wrap(errors.ErrInvalidPubKey, err.Error())
	}
	return nil
}

// Bytes returns the public key encoding.
func (pubKey *PubKey) Bytes() []byte { return pubKey.Key }

// VerifySignature reports whether sig is a signature over msg by pubKey.
func (pubKey *PubKey) VerifySignature(msg []byte, sig []byte) bool {
	k, err := pubKey.tm()
	if err != nil {
		return false
	}
	s, err := tmcrypto.SigFromBytes(sig)
	if err != nil {
		return false
	}
	return k.Verify(msg, s) == nil
}

func (pubKey *PubKey) String() string { return fmt.Sprintf("PubKeySlhDsaSha2128s{%X}", pubKey.Key) }

func (pubKey *PubKey) Type() string { return KeyType }

func (pubKey *PubKey) Equals(other cryptotypes.PubKey) bool {
	if pubKey.Type() != other.Type() {
		return false
	}
	return subtle.ConstantTimeCompare(pubKey.Bytes(), other.Bytes()) == 1
}

// MarshalAmino overrides Amino binary marshalling.
func (pubKey PubKey) MarshalAmino() ([]byte, error) { return pubKey.Key, nil }

// UnmarshalAmino overrides Amino binary marshalling.
func (pubKey *PubKey) UnmarshalAmino(bz []byte) error {
	if _, err := tmcrypto.PubKeyFromBytes(tmcrypto.KeyTypeSLHDSASHA2128s, bz); err != nil {
		return errors.Wrap(errors.ErrInvalidPubKey, err.Error())
	}
	pubKey.Key = bz
	return nil
}

// MarshalAminoJSON overrides Amino JSON marshalling.
func (pubKey PubKey) MarshalAminoJSON() ([]byte, error) { return pubKey.MarshalAmino() }

// UnmarshalAminoJSON overrides Amino JSON marshalling.
func (pubKey *PubKey) UnmarshalAminoJSON(bz []byte) error { return pubKey.UnmarshalAmino(bz) }
