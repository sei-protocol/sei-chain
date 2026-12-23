package mldsa87_test

import (
	"testing"

	"github.com/sei-protocol/sei-chain/sei-cosmos/crypto/keys/internal/consensuskeytest"
	"github.com/sei-protocol/sei-chain/sei-cosmos/crypto/keys/mldsa87"
	tmcrypto "github.com/sei-protocol/sei-chain/sei-tendermint/crypto"
)

func TestPubKey(t *testing.T) {
	consensuskeytest.Run(t, consensuskeytest.Scheme[*mldsa87.PubKey]{
		KeyType:   tmcrypto.KeyTypeMLDSA87,
		AminoName: mldsa87.PubKeyName,
		New:       func(key []byte) *mldsa87.PubKey { return &mldsa87.PubKey{Key: key} },
	})
}
