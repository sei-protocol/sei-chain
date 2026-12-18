package p2p

import (
	"context"
	"errors"
	"fmt"
	"net/url"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	gogoproto "github.com/gogo/protobuf/proto"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/conn"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/scope"

	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/pb"
	gogopb "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/p2p"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

// handshakeMsgMaxSize is the maximum encoded size accepted for a Handshake message.
const handshakeMsgMaxSize = 1024 * 1024

var (
	errMissingValidatorAuth   = errors.New("missing validator_auth")
	errMissingExpectedNodeKey = errors.New("gigaHandshake.ExpectedNodeKey missing")
	errUnexpectedValidator    = errors.New("unexpected validator")
)

func init() {
	if m := (&pb.HandshakeV2{}).MaxSize(); m > handshakeMsgMaxSize {
		panic(fmt.Sprintf("*pb.HandshakeV2.MaxSize() = %d exceeds handshakeMsgMaxSize %d", m, handshakeMsgMaxSize))
	}
}

// gigaHandshakeSpec configures the local Giga identity.
type gigaHandshakeSpec struct {
	// ChainID is the chain ID that the local node sends and that the Giga part of a peer must name.
	ChainID      abevm.ChainID
	ValidatorKey utils.Option[atypes.SecretKey]
	EVMRPC       url.URL
	// ExpectedNodeKey is the node key of the peer being dialed. Set only by a dialer.
	ExpectedNodeKey utils.Option[atypes.NodePublicKey]
	// ExpectedValidator is the validator key of the peer being dialed, when the dialer expects one. Set only by a dialer.
	ExpectedValidator utils.Option[atypes.PublicKey]
}

type handshakedConn struct {
	conn *conn.SecretConnection
	msg  *handshakeMsg
}

type handshakeSpec struct {
	NodeKey  atypes.NodeSecretKey
	IsServer bool
	SelfAddr utils.Option[NodeAddress]
	PexAddrs []NodeAddress
	Giga     utils.Option[gigaHandshakeSpec]
}

// checkExpectedNodeKey returns an error unless the dialer named self as the node it expects.
func checkExpectedNodeKey(giga gigaHandshake, self atypes.NodePublicKey) error {
	want, ok := giga.ExpectedNodeKey.Get()
	if !ok {
		return errMissingExpectedNodeKey
	}
	if want != self {
		return fmt.Errorf("gigaHandshake.ExpectedNodeKey = %v, this node is %v", want, self)
	}
	return nil
}

// checkExpectedValidator returns an error when the dialer expects a validator other than self. self is
// absent when this node is not a validator, so a dialer expecting one is refused by a fullnode. A dialer
// that expects no validator, such as one dialing a fullnode, is not checked.
func checkExpectedValidator(giga gigaHandshake, self utils.Option[atypes.PublicKey]) error {
	want, ok := giga.ExpectedValidator.Get()
	if !ok {
		return nil
	}
	if got, ok := self.Get(); !ok || got != want {
		return fmt.Errorf("gigaHandshake.ExpectedValidator = %v, this node is not that validator: %w", want, errUnexpectedValidator)
	}
	return nil
}

// selfValidator returns the validator key this node serves as, if any.
func (s handshakeSpec) selfValidator() utils.Option[atypes.PublicKey] {
	gs, ok := s.Giga.Get()
	if !ok {
		return utils.None[atypes.PublicKey]()
	}
	return gs.ValidatorKey.Map(func(key atypes.SecretKey) atypes.PublicKey { return key.Public() })
}

func handshake(
	ctx context.Context,
	c conn.Conn,
	spec handshakeSpec,
) (*handshakedConn, error) {
	sc, err := conn.MakeSecretConnection(ctx, c)
	if err != nil {
		return nil, err
	}
	// The scope waits for both the write and the read, so that the peer receives the message of
	// this node, and learns its chain ID, even when a check below fails.
	msg, err := scope.Run1(ctx, func(ctx context.Context, s scope.Scope) (*handshakeMsg, error) {
		s.Spawn(func() error {
			msg := &handshakeMsg{
				NodeAuth: atypes.SignNodeChallenge(spec.NodeKey, sc.Challenge()),
				SelfAddr: spec.SelfAddr,
				PexAddrs: spec.PexAddrs,
				Giga: spec.Giga.Map(func(gs gigaHandshakeSpec) gigaHandshake {
					return gigaHandshake{
						ChainID:           gs.ChainID,
						ExpectedNodeKey:   gs.ExpectedNodeKey,
						ExpectedValidator: gs.ExpectedValidator,
						Validator: gs.ValidatorKey.Map(func(key atypes.SecretKey) validatorHandshake {
							return validatorHandshake{
								auth: key.Sign(atypes.Challenge{
									SessionKey: sc.Challenge(),
									IsServer:   spec.IsServer,
									ChainID:    gs.ChainID,
								}),
								EVMRPC: gs.EVMRPC,
							}
						}),
					}
				}),
			}
			if err := conn.WriteSizedMsg(ctx, sc, handshakeMsgConv.Marshal(msg)); err != nil {
				return fmt.Errorf("conn.WriteSizedMsg(): %w", err)
			}
			if err := sc.Flush(ctx); err != nil {
				return fmt.Errorf("c.Flush(): %w", err)
			}
			return nil
		})
		msgBytes, err := conn.ReadSizedMsg(ctx, sc, handshakeMsgMaxSize)
		if err != nil {
			return nil, fmt.Errorf("conn.ReadSizedMsg(): %w", err)
		}
		msg, err := handshakeMsgConv.Unmarshal(msgBytes)
		if err != nil {
			return nil, fmt.Errorf("handshakeMsgConv.Unmarshal(): %w", err)
		}
		return msg, nil
	})
	if err != nil {
		return nil, err
	}
	if err := msg.NodeAuth.Verify(sc.Challenge()); err != nil {
		return nil, fmt.Errorf("handshakeMsg.NodeAuth.Verify(): %w", err)
	}
	if selfAddr, ok := msg.SelfAddr.Get(); ok {
		if got, want := selfAddr.NodeID, types.NodeIDFromPubKey(msg.NodeAuth.Key()); got != want {
			return nil, fmt.Errorf("handshakeMsg.SelfAddr.NodeID = %v, want %v", got, want)
		}
	}
	if giga, ok := msg.Giga.Get(); ok {
		gs, selfIsGiga := spec.Giga.Get()
		// Runs before the expected-peer checks, so that the node reached refuses a peer of
		// another chain with ErrWrongChainID and not with a key mismatch.
		if selfIsGiga {
			if err := atypes.VerifyChainID(giga.ChainID, gs.ChainID); err != nil {
				return nil, fmt.Errorf("handshakeMsg.giga.chain_id: %w", err)
			}
		}
		// Only the node reached checks the claim. A dialer checks the key it proved
		// against its expectation in dialAndRunConn, after this handshake returns.
		if spec.IsServer {
			// Runs before the caller registers the connection. A dialer that expected
			// another node would otherwise displace this node's live connection to the peer.
			if err := checkExpectedNodeKey(giga, spec.NodeKey.Public()); err != nil {
				return nil, err
			}
			if err := checkExpectedValidator(giga, spec.selfValidator()); err != nil {
				return nil, err
			}
		}
		// Runs after the expected-peer checks, so that a dialer the node refuses costs no signature check.
		if validator, ok := giga.Validator.Get(); ok && selfIsGiga {
			if err := validator.Verify(gs.ChainID, spec.IsServer, sc.Challenge()); err != nil {
				return nil, err
			}
		}
	}
	return &handshakedConn{conn: sc, msg: msg}, nil
}

// Verify checks the validator claim of a peer against the local chainID and the session challenge
// that both sides share. selfIsServer is the role of the local node in the session.
func (v validatorHandshake) Verify(chainID abevm.ChainID, selfIsServer bool, challenge conn.Challenge) error {
	peerClaim := v.auth.Msg()
	if err := atypes.VerifyChainID(peerClaim.ChainID, chainID); err != nil {
		return fmt.Errorf("handshakeMsg.auth.chain_id: %w", err)
	}
	// The peer must sign the role opposite to the local node's role, so that a peer cannot send
	// back the claim that the local node signed for this session.
	if peerClaim != (atypes.Challenge{ChainID: chainID, SessionKey: challenge, IsServer: !selfIsServer}) {
		return fmt.Errorf("handshakeMsg.auth: challenge mismatch")
	}
	if err := v.auth.VerifySig(); err != nil {
		return fmt.Errorf("handshakeMsg.auth: %w", err)
	}
	return nil
}

// handshake handshakes with a peer, validating the peer's information. If
// dialAddr is given, we check that the peer's info matches it.
// Closes the tcpConn if case of any error.
func exchangeNodeInfo(ctx context.Context, hConn *handshakedConn, nodeInfo types.NodeInfo) (types.NodeInfo, error) {
	return scope.Run1(ctx, func(ctx context.Context, s scope.Scope) (types.NodeInfo, error) {
		s.Spawn(func() error {
			// Marshalling should always succeed.
			if err := conn.WriteSizedMsg(ctx, hConn.conn, utils.OrPanic1(gogoproto.Marshal(nodeInfo.ToProto()))); err != nil {
				return fmt.Errorf("conn.WriteSizedMsg(<nodeInfo>): %w", err)
			}
			return hConn.conn.Flush(ctx)
		})
		nodeInfoBytes, err := conn.ReadSizedMsg(ctx, hConn.conn, uint64(types.MaxNodeInfoSize())) //nolint:gosec // MaxNodeInfoSize() returns a small positive constant
		if err != nil {
			return types.NodeInfo{}, fmt.Errorf("conn.ReadSizedMsg(): %w", err)
		}
		var nodeInfoProto gogopb.NodeInfo
		if err := gogoproto.Unmarshal(nodeInfoBytes, &nodeInfoProto); err != nil {
			return types.NodeInfo{}, fmt.Errorf("gogoproto.Unmarshal(): %w", err)
		}
		peerInfo, err := types.NodeInfoFromProto(&nodeInfoProto)
		if err != nil {
			return types.NodeInfo{}, fmt.Errorf("types.NodeInfoFromProto(): %w", err)
		}

		// Authenticate the peer first.
		peerID := types.NodeIDFromPubKey(hConn.msg.NodeAuth.Key())
		if peerID != peerInfo.NodeID {
			return types.NodeInfo{}, fmt.Errorf("peer's public key did not match its node ID %q (expected %q)", peerInfo.NodeID, peerID)
		}
		// Validate the received info.
		if err := peerInfo.Validate(); err != nil {
			return types.NodeInfo{}, fmt.Errorf("invalid handshake NodeInfo: %w", err)
		}
		if peerInfo.Network != nodeInfo.Network {
			return types.NodeInfo{}, errBadNetwork{fmt.Errorf("connected to peer from wrong network, %q, removed from peer store", peerInfo.Network)}
		}
		if err := nodeInfo.CompatibleWith(peerInfo); err != nil {
			return types.NodeInfo{}, ErrRejected{
				err:            err,
				id:             peerInfo.ID(),
				isIncompatible: true,
			}
		}
		return peerInfo, nil
	})
}
