package giga

import (
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

// NodeIDOf returns the peer ID derived from the public key.
func NodeIDOf(k atypes.NodePublicKey) types.NodeID {
	return types.NodeIDFromPubKey(ed25519.PublicKey(k))
}
