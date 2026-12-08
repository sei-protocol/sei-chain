package giga

import (
	"fmt"

	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	p2ppb "github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

// NodeIDOf returns the peer ID derived from the public key.
func NodeIDOf(k atypes.NodePublicKey) types.NodeID {
	return types.NodeIDFromPubKey(ed25519.PublicKey(k))
}

// NodePublicKeyConv is the protobuf converter for NodePublicKey.
var NodePublicKeyConv = protoutils.Conv[atypes.NodePublicKey, *p2ppb.NodePublicKey]{
	Encode: func(k atypes.NodePublicKey) *p2ppb.NodePublicKey {
		return &p2ppb.NodePublicKey{Ed25519: k.Bytes()}
	},
	Decode: func(p *p2ppb.NodePublicKey) (atypes.NodePublicKey, error) {
		k, err := ed25519.PublicKeyFromBytes(p.Ed25519)
		if err != nil {
			return atypes.NodePublicKey{}, fmt.Errorf("ed25519: %w", err)
		}
		return atypes.NodePublicKey(k), nil
	},
}
