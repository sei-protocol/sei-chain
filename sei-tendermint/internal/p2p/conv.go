package p2p

import (
	"fmt"
	"net/url"

	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

type handshakeMsg struct {
	NodeAuth atypes.NodeChallengeSig
	SelfAddr utils.Option[NodeAddress]
	PexAddrs []NodeAddress
	Giga     utils.Option[gigaHandshake]
}

type gigaHandshake struct {
	ChainID           atypes.ChainID
	Validator         utils.Option[validatorHandshake]
	ExpectedNodeKey   utils.Option[atypes.NodePublicKey]
	ExpectedValidator utils.Option[atypes.PublicKey]
}

var gigaHandshakeConv = protoutils.Conv[gigaHandshake, *pb.GigaHandshakeV2]{
	Encode: func(m gigaHandshake) *pb.GigaHandshakeV2 {
		return &pb.GigaHandshakeV2{
			ChainId:           new(uint64(m.ChainID)),
			Validator:         validatorHandshakeConv.EncodeOpt(m.Validator),
			ExpectedNodeKey:   atypes.NodePublicKeyConv.EncodeOpt(m.ExpectedNodeKey),
			ExpectedValidator: atypes.PublicKeyConv.EncodeOpt(m.ExpectedValidator),
		}
	},
	Decode: func(p *pb.GigaHandshakeV2) (gigaHandshake, error) {
		if p.ChainId == nil {
			return gigaHandshake{}, fmt.Errorf("chain_id: missing")
		}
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

var handshakeMsgConv = protoutils.Conv[*handshakeMsg, *pb.HandshakeV2]{
	Encode: func(m *handshakeMsg) *pb.HandshakeV2 {
		var selfAddr *string
		if addr, ok := m.SelfAddr.Get(); ok {
			selfAddr = new(addr.String())
		}
		pexAddrs := make([]string, len(m.PexAddrs))
		for i, addr := range m.PexAddrs {
			pexAddrs[i] = addr.String()
		}
		nodePQ := m.NodeAuth.PQ().Or(atypes.PQNodeSig{})
		return &pb.HandshakeV2{
			NodePqKey:   nodePQ.Key,
			NodePqSig:   nodePQ.Sig,
			NodeAuthKey: atypes.NodePublicKeyConv.Encode(m.NodeAuth.Key()),
			NodeAuthSig: m.NodeAuth.Signature().Bytes(),
			SelfAddr:    selfAddr,
			PexAddrs:    pexAddrs,
			Giga:        gigaHandshakeConv.EncodeOpt(m.Giga),
		}
	},
	Decode: func(p *pb.HandshakeV2) (*handshakeMsg, error) {
		nodeAuthKey, err := atypes.NodePublicKeyConv.DecodeReq(p.NodeAuthKey)
		if err != nil {
			return nil, fmt.Errorf("node_auth_key: %w", err)
		}
		nodeAuthSig, err := ed25519.SignatureFromBytes(p.NodeAuthSig)
		if err != nil {
			return nil, fmt.Errorf("node_auth_sig: %w", err)
		}
		var nodePQ utils.Option[atypes.PQNodeSig]
		if len(p.NodePqKey) > 0 {
			nodePQ = utils.Some(atypes.PQNodeSig{Key: p.NodePqKey, Sig: p.NodePqSig})
		}
		var selfAddr utils.Option[NodeAddress]
		if p.SelfAddr != nil {
			addr, err := ParseNodeAddress(*p.SelfAddr)
			if err != nil {
				return nil, fmt.Errorf("self_addr: %w", err)
			}
			selfAddr = utils.Some(addr)
		}
		pexAddrs, err := ParsePexAddrs(p.PexAddrs)
		if err != nil {
			return nil, fmt.Errorf("pex_addrs: %w", err)
		}
		gigaMsg, err := gigaHandshakeConv.DecodeOpt(p.Giga)
		if err != nil {
			return nil, fmt.Errorf("giga: %w", err)
		}
		return &handshakeMsg{
			NodeAuth: atypes.NewNodeChallengeSig(nodeAuthKey, nodeAuthSig, nodePQ),
			SelfAddr: selfAddr,
			PexAddrs: pexAddrs,
			Giga:     gigaMsg,
		}, nil
	},
}
