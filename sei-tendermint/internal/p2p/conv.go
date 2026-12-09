package p2p

import (
	"fmt"
	"net/url"

	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/giga"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

type NodeSecretKey = atypes.NodeSecretKey
type NodePublicKey = atypes.NodePublicKey
type NodeChallengeSig = atypes.NodeChallengeSig

// NodePublicKeyFromString parses a NodePublicKey from its string representation ("node:ed25519:public:hex").
func NodePublicKeyFromString(s string) (NodePublicKey, error) {
	return atypes.NodePublicKeyFromString(s)
}

var nodePublicKeyConv = giga.NodePublicKeyConv

type handshakeMsg struct {
	NodeAuth NodeChallengeSig
	SelfAddr utils.Option[NodeAddress]
	PexAddrs []NodeAddress
	Giga     utils.Option[gigaHandshake]
}

type gigaHandshake struct {
	ChainID           atypes.ChainID
	Validator         utils.Option[validatorHandshake]
	ExpectedNodeKey   utils.Option[NodePublicKey]
	ExpectedValidator utils.Option[atypes.PublicKey]
}

var gigaHandshakeConv = protoutils.Conv[gigaHandshake, *pb.GigaHandshake]{
	Encode: func(m gigaHandshake) *pb.GigaHandshake {
		return &pb.GigaHandshake{
			ChainId:           new(uint64(m.ChainID)),
			Validator:         validatorHandshakeConv.EncodeOpt(m.Validator),
			ExpectedNodeKey:   nodePublicKeyConv.EncodeOpt(m.ExpectedNodeKey),
			ExpectedValidator: atypes.PublicKeyConv.EncodeOpt(m.ExpectedValidator),
		}
	},
	Decode: func(p *pb.GigaHandshake) (gigaHandshake, error) {
		if p.ChainId == nil {
			return gigaHandshake{}, fmt.Errorf("chain_id: missing")
		}
		validator, err := validatorHandshakeConv.DecodeOpt(p.Validator)
		if err != nil {
			return gigaHandshake{}, fmt.Errorf("validator: %w", err)
		}
		expectedNodeKey, err := nodePublicKeyConv.DecodeOpt(p.ExpectedNodeKey)
		if err != nil {
			return gigaHandshake{}, fmt.Errorf("expected_node_key: %w", err)
		}
		expectedValidator, err := atypes.PublicKeyConv.DecodeOpt(p.ExpectedValidator)
		if err != nil {
			return gigaHandshake{}, fmt.Errorf("expected_validator: %w", err)
		}
		return gigaHandshake{
			ChainID:           atypes.ChainID(*p.ChainId),
			Validator:         validator,
			ExpectedNodeKey:   expectedNodeKey,
			ExpectedValidator: expectedValidator,
		}, nil
	},
}

type validatorHandshake struct {
	utils.ReadOnly
	auth   *atypes.Signed[atypes.Challenge]
	EVMRPC url.URL
}

var validatorHandshakeConv = protoutils.Conv[validatorHandshake, *pb.ValidatorHandshake]{
	Encode: func(m validatorHandshake) *pb.ValidatorHandshake {
		return &pb.ValidatorHandshake{
			Auth:      atypes.SignedChallengeConv.Encode(m.auth),
			EvmRpcUrl: new(m.EVMRPC.String()),
		}
	},
	Decode: func(p *pb.ValidatorHandshake) (validatorHandshake, error) {
		auth, err := atypes.SignedChallengeConv.DecodeReq(p.Auth)
		if err != nil {
			return validatorHandshake{}, fmt.Errorf("auth: %w", err)
		}
		if p.EvmRpcUrl == nil {
			return validatorHandshake{}, fmt.Errorf("evm_rpc_url: missing")
		}
		endpoint, err := url.Parse(*p.EvmRpcUrl)
		if err != nil {
			return validatorHandshake{}, fmt.Errorf("evm_rpc_url: %w", err)
		}
		if err := utils.CheckRPCURL(*endpoint); err != nil {
			return validatorHandshake{}, fmt.Errorf("evm_rpc_url: %w", err)
		}
		return validatorHandshake{auth: auth, EVMRPC: *endpoint}, nil
	},
}

var handshakeMsgConv = protoutils.Conv[*handshakeMsg, *pb.Handshake]{
	Encode: func(m *handshakeMsg) *pb.Handshake {
		var selfAddr *string
		if addr, ok := m.SelfAddr.Get(); ok {
			selfAddr = new(addr.String())
		}
		pexAddrs := make([]string, len(m.PexAddrs))
		for i, addr := range m.PexAddrs {
			pexAddrs[i] = addr.String()
		}
		return &pb.Handshake{
			NodeAuthKey: nodePublicKeyConv.Encode(m.NodeAuth.Key()),
			NodeAuthSig: m.NodeAuth.Signature().Bytes(),
			SelfAddr:    selfAddr,
			PexAddrs:    pexAddrs,
			Giga:        gigaHandshakeConv.EncodeOpt(m.Giga),
		}
	},
	Decode: func(p *pb.Handshake) (*handshakeMsg, error) {
		nodeAuthKey, err := nodePublicKeyConv.DecodeReq(p.NodeAuthKey)
		if err != nil {
			return nil, fmt.Errorf("node_auth_key: %w", err)
		}
		nodeAuthSig, err := ed25519.SignatureFromBytes(p.NodeAuthSig)
		if err != nil {
			return nil, fmt.Errorf("node_auth_sig: %w", err)
		}
		var selfAddr utils.Option[NodeAddress]
		if p.SelfAddr != nil {
			addr, err := ParseNodeAddress(*p.SelfAddr)
			if err != nil {
				return nil, fmt.Errorf("self_addr: %w", err)
			}
			selfAddr = utils.Some(addr)
		}
		pexAddrs := make([]NodeAddress, len(p.PexAddrs))
		for i, addrString := range p.PexAddrs {
			addr, err := ParseNodeAddress(addrString)
			if err != nil {
				return nil, fmt.Errorf("pex_addrs[%v]: %w", i, err)
			}
			pexAddrs[i] = addr
		}
		gigaMsg, err := gigaHandshakeConv.DecodeOpt(p.Giga)
		if err != nil {
			return nil, fmt.Errorf("giga: %w", err)
		}
		return &handshakeMsg{
			NodeAuth: atypes.NewNodeChallengeSig(nodeAuthKey, nodeAuthSig),
			SelfAddr: selfAddr,
			PexAddrs: pexAddrs,
			Giga:     gigaMsg,
		}, nil
	},
}
