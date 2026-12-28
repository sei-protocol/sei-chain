package slhdsasha2128s_test

import (
	"testing"

	"github.com/sei-protocol/sei-chain/sei-cosmos/crypto/keys/internal/consensuskeytest"
	"github.com/sei-protocol/sei-chain/sei-cosmos/crypto/keys/slhdsasha2128s"
	tmcrypto "github.com/sei-protocol/sei-chain/sei-tendermint/crypto"
)

func TestPubKey(t *testing.T) {
	consensuskeytest.Run(t, consensuskeytest.Scheme[*slhdsasha2128s.PubKey]{
		KeyType:   tmcrypto.KeyTypeSLHDSASHA2128s,
		AminoName: slhdsasha2128s.PubKeyName,
		New:       func(key []byte) *slhdsasha2128s.PubKey { return &slhdsasha2128s.PubKey{Key: key} },
	})
}
