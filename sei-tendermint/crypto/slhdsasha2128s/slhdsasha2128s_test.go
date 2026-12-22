package slhdsasha2128s_test

import (
	"testing"

	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/internal/schemetest"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/slhdsasha2128s"
)

func TestScheme(t *testing.T) {
	schemetest.Run(t, schemetest.Scheme[slhdsasha2128s.PublicKey, slhdsasha2128s.Signature, slhdsasha2128s.SecretKey]{
		KeyType:       slhdsasha2128s.KeyType,
		PublicKeyTag:  slhdsasha2128s.PublicKeyName,
		SecretKeyTag:  slhdsasha2128s.SecretKeyName,
		PublicKeySize: slhdsasha2128s.PublicKeySize,
		SignatureSize: slhdsasha2128s.SignatureSize,
		SecretSize:    slhdsasha2128s.SecretKeySize,

		PublicKeyFromBytes:       slhdsasha2128s.PublicKeyFromBytes,
		SignatureFromBytes:       slhdsasha2128s.SignatureFromBytes,
		SecretKeyFromSecretBytes: slhdsasha2128s.SecretKeyFromSecretBytes,
		GenerateSecretKey:        slhdsasha2128s.GenerateSecretKey,
		TestSecretKey:            slhdsasha2128s.TestSecretKey,

		VectorPublicKeyHash: "7587173c0b87dac8ee4c68b181cf7ca28fe9a4fd83995c8c4da6246e4b89709b",
		VectorAddress:       "7587173c0b87dac8ee4c68b181cf7ca28fe9a4fd",
	})
}
