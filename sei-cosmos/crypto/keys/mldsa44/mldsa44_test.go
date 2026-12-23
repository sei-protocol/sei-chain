package mldsa44_test

import (
	"testing"

	"github.com/sei-protocol/sei-chain/sei-cosmos/crypto/keys/internal/consensuskeytest"
	"github.com/sei-protocol/sei-chain/sei-cosmos/crypto/keys/mldsa44"
	tmcrypto "github.com/sei-protocol/sei-chain/sei-tendermint/crypto"
)

func TestPubKey(t *testing.T) {
	consensuskeytest.Run(t, consensuskeytest.Scheme[*mldsa44.PubKey]{
		KeyType:   tmcrypto.KeyTypeMLDSA44,
		AminoName: mldsa44.PubKeyName,
		New:       func(key []byte) *mldsa44.PubKey { return &mldsa44.PubKey{Key: key} },
	})
}
