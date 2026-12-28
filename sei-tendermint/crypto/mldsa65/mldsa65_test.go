package mldsa65_test

import (
	"testing"

	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/internal/schemetest"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/mldsa65"
)

func TestScheme(t *testing.T) {
	schemetest.Run(t, schemetest.Scheme[mldsa65.PublicKey, mldsa65.Signature, mldsa65.SecretKey]{
		KeyType:       mldsa65.KeyType,
		PublicKeyTag:  mldsa65.PublicKeyName,
		SecretKeyTag:  mldsa65.SecretKeyName,
		PublicKeySize: mldsa65.PublicKeySize,
		SignatureSize: mldsa65.SignatureSize,
		SecretSize:    mldsa65.SeedSize,

		PublicKeyFromBytes:       mldsa65.PublicKeyFromBytes,
		SignatureFromBytes:       mldsa65.SignatureFromBytes,
		SecretKeyFromSecretBytes: mldsa65.SecretKeyFromSecretBytes,
		GenerateSecretKey:        mldsa65.GenerateSecretKey,
		TestSecretKey:            mldsa65.TestSecretKey,

		VectorPublicKeyHash: "87f739db1331170acf46f69f0a89266d855174b3a22e7a7abc45dfb1a763c064",
		VectorAddress:       "87f739db1331170acf46f69f0a89266d855174b3",
	})
}
