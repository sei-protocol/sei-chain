package mldsa87_test

import (
	"testing"

	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/internal/schemetest"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/mldsa87"
)

func TestScheme(t *testing.T) {
	schemetest.Run(t, schemetest.Scheme[mldsa87.PublicKey, mldsa87.Signature, mldsa87.SecretKey]{
		KeyType:       mldsa87.KeyType,
		PublicKeyTag:  mldsa87.PublicKeyName,
		SecretKeyTag:  mldsa87.SecretKeyName,
		PublicKeySize: mldsa87.PublicKeySize,
		SignatureSize: mldsa87.SignatureSize,
		SecretSize:    mldsa87.SeedSize,

		PublicKeyFromBytes:       mldsa87.PublicKeyFromBytes,
		SignatureFromBytes:       mldsa87.SignatureFromBytes,
		SecretKeyFromSecretBytes: mldsa87.SecretKeyFromSecretBytes,
		GenerateSecretKey:        mldsa87.GenerateSecretKey,
		TestSecretKey:            mldsa87.TestSecretKey,

		VectorPublicKeyHash: "50e6d569a9f3500951c588a78a93b77fb3eb5c7627920bd903236a3769cb48ca",
		VectorAddress:       "50e6d569a9f3500951c588a78a93b77fb3eb5c76",
	})
}
