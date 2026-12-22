package mldsa65_test

import (
	"testing"

	"github.com/sei-protocol/sei-chain/sei-cosmos/crypto/keys/internal/consensuskeytest"
	"github.com/sei-protocol/sei-chain/sei-cosmos/crypto/keys/mldsa65"
)

func TestPubKey(t *testing.T) {
	consensuskeytest.Run(t, consensuskeytest.Scheme[*mldsa65.PubKey]{
		KeyType:   mldsa65.KeyType,
		AminoName: mldsa65.PubKeyName,
		New:       func(key []byte) *mldsa65.PubKey { return &mldsa65.PubKey{Key: key} },
	})
}
