package mldsa44_test

import (
	"testing"

	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/internal/schemetest"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/mldsa44"
)

func TestScheme(t *testing.T) {
	schemetest.Run(t, schemetest.Scheme[mldsa44.PublicKey, mldsa44.Signature, mldsa44.SecretKey]{
		KeyType:       mldsa44.KeyType,
		PublicKeyTag:  mldsa44.PublicKeyName,
		SecretKeyTag:  mldsa44.SecretKeyName,
		PublicKeySize: mldsa44.PublicKeySize,
		SignatureSize: mldsa44.SignatureSize,
		SecretSize:    mldsa44.SeedSize,

		PublicKeyFromBytes:       mldsa44.PublicKeyFromBytes,
		SignatureFromBytes:       mldsa44.SignatureFromBytes,
		SecretKeyFromSecretBytes: mldsa44.SecretKeyFromSecretBytes,
		GenerateSecretKey:        mldsa44.GenerateSecretKey,
		TestSecretKey:            mldsa44.TestSecretKey,

		VectorPublicKeyHash: "1dc86609433c60bafdd24ab989c4a1e1814a516b164497e69ffc7286a6eb0008",
		VectorAddress:       "1dc86609433c60bafdd24ab989c4a1e1814a516b",
	})
}
