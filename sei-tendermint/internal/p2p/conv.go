package p2p

import (
	"fmt"
	"net/url"

	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

<<<<<<< HEAD
=======
type NodeSecretKey = atypes.NodeSecretKey
type NodePublicKey = atypes.NodePublicKey
type NodeChallengeSig = atypes.NodeChallengeSig

// NodePublicKeyFromString parses a NodePublicKey from its string representation ("node:ed25519:public:hex").
func NodePublicKeyFromString(s string) (NodePublicKey, error) {
	return atypes.NodePublicKeyFromString(s)
}

var nodePublicKeyConv = giga.NodePublicKeyConv

>>>>>>> wen/validator-discovery-main
type handshakeMsg struct {
	NodeAuth atypes.NodeSignedChallenge
	SelfAddr utils.Option[NodeAddress]
	PexAddrs []NodeAddress
	Giga     utils.Option[gigaHandshake]
}

type gigaHandshake struct {
	Validator         utils.Option[validatorHandshake]
	ExpectedNodeKey   utils.Option[atypes.NodePublicKey]
	ExpectedValidator utils.Option[atypes.PublicKey]
}

var gigaHandshakeConv = protoutils.Conv[gigaHandshake, *pb.GigaHandshake]{
	Encode: func(m gigaHandshake) *pb.GigaHandshake {
		return &pb.GigaHandshake{
			Validator:         validatorHandshakeConv.EncodeOpt(m.Validator),
			ExpectedNodeKey:   atypes.NodePublicKeyConv.EncodeOpt(m.ExpectedNodeKey),
			ExpectedValidator: atypes.PublicKeyConv.EncodeOpt(m.ExpectedValidator),
		}
	},
	Decode: func(p *pb.GigaHandshake) (gigaHandshake, error) {
		validator, err := validatorHandshakeConv.DecodeOpt(p.Validator)
		if err != nil {
			return gigaHandshake{}, fmt.Errorf("validator: %w", err)
		}
		expectedNodeKey, err := atypes.NodePublicKeyConv.DecodeOpt(p.ExpectedNodeKey)
		if err != nil {
			return gigaHandshake{}, fmt.Errorf("expected_node_key: %w", err)
		}
		expectedValidator, err := atypes.PublicKeyConv.DecodeOpt(p.ExpectedValidator)
		if err != nil {
			return gigaHandshake{}, fmt.Errorf("expected_validator: %w", err)
		}
		return gigaHandshake{Validator: validator, ExpectedNodeKey: expectedNodeKey, ExpectedValidator: expectedValidator}, nil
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

// handshakeMsgConv converts handshake messages using the locally derived challenge.
func handshakeMsgConv(challenge atypes.SessionKey) protoutils.Conv[*handshakeMsg, *pb.Handshake] {
	// The sei-v2 handshake wire format omits the challenge, which both peers derive locally.
	return protoutils.Conv[*handshakeMsg, *pb.Handshake]{
		Encode: func(m *handshakeMsg) *pb.Handshake {
			var selfAddr *string
			if addr, ok := m.SelfAddr.Get(); ok {
				selfAddr = new(addr.String())
			}
			pexAddrs := make([]string, len(m.PexAddrs))
			for i, addr := range m.PexAddrs {
				pexAddrs[i] = addr.String()
			}
<<<<<<< HEAD
			return &pb.Handshake{
				NodeAuthKey: atypes.NodePublicKeyConv.Encode(m.NodeAuth.Key()),
				NodeAuthSig: m.NodeAuth.SigBytes(),
				SelfAddr:    selfAddr,
				PexAddrs:    pexAddrs,
				Giga:        gigaHandshakeConv.EncodeOpt(m.Giga),
			}
		},
		Decode: func(p *pb.Handshake) (*handshakeMsg, error) {
			nodeAuthKey, err := atypes.NodePublicKeyConv.DecodeReq(p.NodeAuthKey)
			if err != nil {
				return nil, fmt.Errorf("node_auth_key: %w", err)
			}
			nodeAuth, err := atypes.NewNodeSignedChallenge(challenge, nodeAuthKey, p.NodeAuthSig)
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
				NodeAuth: nodeAuth,
				SelfAddr: selfAddr,
				PexAddrs: pexAddrs,
				Giga:     gigaMsg,
			}, nil
		},
	}
=======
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
>>>>>>> wen/validator-discovery-main
}
