package p2p

import (
	"context"
	"fmt"
	"strings"
	"testing"

	tmtypes "github.com/sei-protocol/sei-chain/sei-tendermint/types"

	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/pqsig"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/conn"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/scope"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/tcp"
)

// handshakePair runs both ends of a handshake over a pipe held open by s, and
// returns what each end saw: got[i] is the message handshake i received from
// its peer. End 0 is the server and end 1 is the client.
func handshakePair(
	ctx context.Context,
	s scope.Scope,
	specs [2]handshakeSpec,
) ([2]*handshakedConn, error) {
	conns := [2]tcp.Conn{}
	conns[0], conns[1] = tcp.TestPipe()
	var handles [2]scope.JoinHandle[*handshakedConn]
	for i, c := range conns {
		// The pipe outlives the handshake, and reports EOF once whichever end
		// the test is exercising closes. A handshake failure surfaces below.
		s.SpawnBg(func() error { _ = c.Run(ctx); return nil })
		handles[i] = s.Spawn1(func() (*handshakedConn, error) {
			spec := specs[i]
			spec.IsServer = i == 0
			return handshake(ctx, c, spec)
		})
	}
	var got [2]*handshakedConn
	for i, h := range handles {
		hConn, err := h.Join(ctx)
		if err != nil {
			return got, fmt.Errorf("handshake[%v]: %w", i, err)
		}
		got[i] = hConn
	}
	return got, nil
}

// handshakePairIn runs handshakePair in its own scope, for tests that only
// inspect the messages and do not use the connections.
func handshakePairIn(
	t *testing.T,
	specs [2]handshakeSpec,
) [2]*handshakedConn {
	t.Helper()
	var got [2]*handshakedConn
	require.NoError(t, scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
		var err error
		got, err = handshakePair(ctx, s, specs)
		return err
	}))
	return got
}

func TestHandshakeAuthenticatesValidatorAuth(t *testing.T) {
	rng := utils.TestRng()
	nodeKeys := [2]atypes.NodeSecretKey{makeKey(rng), makeKey(rng)}
	validatorKeys := [2]atypes.SecretKey{atypes.GenSecretKey(rng), atypes.GenSecretKey(rng)}
	selfAddrs := [2]NodeAddress{
		{NodeID: tmtypes.NodeIDFromPubKey(nodeKeys[0].Public()), HostPort: tcp.HostPort{Hostname: "validator-a.example", Port: 26656}},
		{NodeID: tmtypes.NodeIDFromPubKey(nodeKeys[1].Public()), HostPort: tcp.HostPort{Hostname: "validator-b.example", Port: 26656}},
	}
	got := handshakePairIn(t,
		[2]handshakeSpec{
			{
				SelfAddr: utils.Some(selfAddrs[0]),
				NodeKey:  nodeKeys[0],
				Giga: utils.Some(gigaHandshakeSpec{
					ChainID:      atypes.TestChainID,
					ValidatorKey: utils.Some(validatorKeys[0]),
					EVMRPC:       testEVMRPCURL(),
				}),
			},
			{
				SelfAddr: utils.Some(selfAddrs[1]),
				NodeKey:  nodeKeys[1],
				Giga: utils.Some(gigaHandshakeSpec{
					ChainID:         atypes.TestChainID,
					ValidatorKey:    utils.Some(validatorKeys[1]),
					EVMRPC:          testEVMRPCURL(),
					ExpectedNodeKey: utils.Some(nodeKeys[0].Public()),
				}),
			},
		})
	for i := range got {
		peer := 1 - i
		claim := got[i].msg.Giga.OrPanic("missing giga handshake").Validator.OrPanic("missing peer giga claim")
		require.Equal(t, validatorKeys[peer].Public(), claim.auth.Key())
		require.Equal(t, atypes.Challenge{SessionKey: got[i].conn.Challenge(), IsServer: peer == 0, ChainID: atypes.TestChainID}, claim.auth.Msg())
		require.Equal(t, selfAddrs[peer], got[i].msg.SelfAddr.OrPanic("missing peer SelfAddr"))
	}
}

func TestHandshakeAcceptsFullnodeWithoutClaim(t *testing.T) {
	rng := utils.TestRng()
	validatorNode := makeKey(rng)
	fullnodeNode := makeKey(rng)
	validatorKey := atypes.GenSecretKey(rng)
	selfAddr := NodeAddress{
		NodeID:   tmtypes.NodeIDFromPubKey(validatorNode.Public()),
		HostPort: tcp.HostPort{Hostname: "validator.example", Port: 26656},
	}

	got := handshakePairIn(t,
		[2]handshakeSpec{
			{
				SelfAddr: utils.Some(selfAddr),
				NodeKey:  validatorNode,
				Giga: utils.Some(gigaHandshakeSpec{
					ChainID:      atypes.TestChainID,
					ValidatorKey: utils.Some(validatorKey),
					EVMRPC:       testEVMRPCURL(),
				}),
			},
			{
				NodeKey: fullnodeNode,
				Giga: utils.Some(gigaHandshakeSpec{
					ChainID:         atypes.TestChainID,
					ExpectedNodeKey: utils.Some(validatorNode.Public()),
				}),
			},
		})
	require.False(t, got[0].msg.Giga.OrPanic("missing giga handshake").Validator.IsPresent())
	require.Equal(t, fullnodeNode.Public(), got[0].msg.NodeAuth.Key())
	require.Equal(t, validatorKey.Public(), got[1].msg.Giga.OrPanic("missing giga handshake").Validator.OrPanic("validator omitted giga claim").auth.Key())
}

func TestHandshakeWithoutGigaIgnoresTheGigaPartOfThePeer(t *testing.T) {
	for _, isServer := range []bool{false, true} {
		t.Run(fmt.Sprintf("gigaIsServer=%v", isServer), func(t *testing.T) {
			rng := utils.TestRng()
			validatorKey := atypes.GenSecretKey(rng)
			specs := [2]handshakeSpec{{NodeKey: makeKey(rng)}, {NodeKey: makeKey(rng)}}
			gigaIndex := 1
			if isServer {
				gigaIndex = 0
			}
			// End 0 is the server, so a giga dialer names it.
			specs[gigaIndex].Giga = utils.Some(gigaHandshakeSpec{
				ChainID:         atypes.OtherTestChainID,
				ValidatorKey:    utils.Some(validatorKey),
				EVMRPC:          testEVMRPCURL(),
				ExpectedNodeKey: utils.Some(specs[0].NodeKey.Public()),
			})
			got := handshakePairIn(t, specs)
			peer := got[1-gigaIndex]
			require.Equal(t, atypes.OtherTestChainID, peer.msg.Giga.OrPanic("missing giga handshake").ChainID)
			claim := peer.msg.Giga.OrPanic("missing giga handshake").Validator.OrPanic("missing validator auth").auth
			require.Equal(t, validatorKey.Public(), claim.Key())
			require.Equal(t, atypes.Challenge{SessionKey: peer.conn.Challenge(), IsServer: isServer, ChainID: atypes.OtherTestChainID}, claim.Msg())
			require.False(t, got[gigaIndex].msg.Giga.IsPresent())
		})
	}
}

func TestHandshakeChecksTheChainIDOfEveryGigaPeer(t *testing.T) {
	for _, localIsValidator := range []bool{false, true} {
		for _, peerIsValidator := range []bool{false, true} {
			for _, sameChain := range []bool{false, true} {
				name := fmt.Sprintf("localIsValidator=%v/peerIsValidator=%v/sameChain=%v", localIsValidator, peerIsValidator, sameChain)
				t.Run(name, func(t *testing.T) {
					rng := utils.TestRng()
					local := gigaHandshakeSpec{ChainID: atypes.TestChainID, EVMRPC: testEVMRPCURL()}
					if localIsValidator {
						local.ValidatorKey = utils.Some(atypes.GenSecretKey(rng))
					}
					peerChainID := atypes.OtherTestChainID
					if sameChain {
						peerChainID = atypes.TestChainID
					}
					localKey, peerKey, peerValidatorKey := makeKey(rng), makeKey(rng), atypes.GenSecretKey(rng)
					err := handshakeAgainst(t,
						handshakeSpec{NodeKey: localKey, IsServer: true, Giga: utils.Some(local)},
						func(ctx context.Context, sc *conn.SecretConnection) error {
							claim := utils.None[*atypes.Signed[atypes.Challenge]]()
							if peerIsValidator {
								// A peer of another chain sends a claim for the wrong side, so only a chain
								// ID check that runs before the claim check returns ErrWrongChainID.
								challenge := atypes.Challenge{SessionKey: sc.Challenge(), IsServer: !sameChain, ChainID: peerChainID}
								claim = utils.Some(peerValidatorKey.Sign(challenge))
							}
							peer := handshakeSpec{NodeKey: peerKey, Giga: utils.Some(gigaHandshakeSpec{ChainID: peerChainID, ExpectedNodeKey: utils.Some(localKey.Public())})}
							return writeHandshake(ctx, sc, peer, claim)
						})
					if sameChain {
						require.NoError(t, err)
						return
					}
					require.ErrorIs(t, err, atypes.ErrWrongChainID{Got: atypes.OtherTestChainID, Want: atypes.TestChainID})
				})
			}
		}
	}
}

func TestHandshakeRejectsBadValidatorAuthSig(t *testing.T) {
	rng := utils.TestRng()
	nodeKey := makeKey(rng)
	validatorKey := atypes.GenSecretKey(rng)
	selfAddr := NodeAddress{NodeID: tmtypes.NodeIDFromPubKey(nodeKey.Public()), HostPort: tcp.HostPort{Hostname: "validator.example", Port: 26656}}

	err := handshakeAgainst(t,
		handshakeSpec{
			SelfAddr: utils.Some(selfAddr),
			NodeKey:  nodeKey,
			IsServer: true,
			Giga:     utils.Some(gigaHandshakeSpec{ChainID: atypes.TestChainID}),
		},
		func(ctx context.Context, sc *conn.SecretConnection) error {
			claim := validatorKey.Sign(atypes.Challenge{SessionKey: sc.Challenge(), IsServer: false, ChainID: atypes.TestChainID})
			encoded := atypes.SignedChallengeConv.Encode(claim)
			encoded.Sig.Sig[0] ^= 1
			claim = utils.OrPanic1(atypes.SignedChallengeConv.Decode(encoded))
			return writeHandshake(ctx, sc, handshakeSpec{
				SelfAddr: utils.Some(selfAddr),
				NodeKey:  nodeKey,
				Giga:     utils.Some(gigaHandshakeSpec{ChainID: atypes.TestChainID, ExpectedNodeKey: utils.Some(nodeKey.Public())}),
				IsServer: false,
			},
				utils.Some(claim))
		})
	atypes.RequireBadSig(t, err)
}

func TestHandshakeRejectsValidatorAuthOfAnotherChain(t *testing.T) {
	rng := utils.TestRng()
	nodeKey := makeKey(rng)
	validatorKey := atypes.GenSecretKey(rng)
	err := handshakeAgainst(t,
		handshakeSpec{
			NodeKey:  nodeKey,
			IsServer: true,
			Giga:     utils.Some(gigaHandshakeSpec{ChainID: atypes.OtherTestChainID}),
		},
		func(ctx context.Context, sc *conn.SecretConnection) error {
			// The Giga part names the chain of the local node, and only the claim names another chain.
			claim := validatorKey.Sign(atypes.Challenge{SessionKey: sc.Challenge(), IsServer: false, ChainID: atypes.TestChainID})
			return writeHandshake(ctx, sc, handshakeSpec{
				NodeKey:  nodeKey,
				Giga:     utils.Some(gigaHandshakeSpec{ChainID: atypes.OtherTestChainID, ExpectedNodeKey: utils.Some(nodeKey.Public())}),
				IsServer: false,
			},
				utils.Some(claim))
		})
	require.ErrorIs(t, err, atypes.ErrWrongChainID{Got: atypes.TestChainID, Want: atypes.OtherTestChainID})
}

func TestHandshakeRejectsDifferentChallenge(t *testing.T) {
	rng := utils.TestRng()
	nodeKey := makeKey(rng)
	validatorKey := atypes.GenSecretKey(rng)
	err := handshakeAgainst(t,
		handshakeSpec{
			NodeKey:  nodeKey,
			IsServer: true,
			Giga:     utils.Some(gigaHandshakeSpec{ChainID: atypes.TestChainID}),
		},
		func(ctx context.Context, sc *conn.SecretConnection) error {
			challenge := sc.Challenge()
			challenge[0] ^= 1
			return writeHandshake(ctx, sc, handshakeSpec{
				NodeKey:  nodeKey,
				Giga:     utils.Some(gigaHandshakeSpec{ChainID: atypes.TestChainID, ExpectedNodeKey: utils.Some(nodeKey.Public())}),
				IsServer: false,
			},
				utils.Some(validatorKey.Sign(atypes.Challenge{SessionKey: challenge, IsServer: false, ChainID: atypes.TestChainID})))
		})
	require.Error(t, err)
}

func TestHandshakeAcceptsClaimWithoutSelfAddr(t *testing.T) {
	rng := utils.TestRng()
	nodeKeys := [2]atypes.NodeSecretKey{makeKey(rng), makeKey(rng)}
	validatorKey := atypes.GenSecretKey(rng)
	got := handshakePairIn(t,
		[2]handshakeSpec{
			{
				NodeKey: nodeKeys[0],
				Giga: utils.Some(gigaHandshakeSpec{
					ChainID:      atypes.TestChainID,
					ValidatorKey: utils.Some(validatorKey),
					EVMRPC:       testEVMRPCURL(),
				}),
			},
			{
				NodeKey: nodeKeys[1],
				Giga: utils.Some(gigaHandshakeSpec{
					ChainID:         atypes.TestChainID,
					ExpectedNodeKey: utils.Some(nodeKeys[0].Public()),
				}),
			},
		})
	require.Equal(t, validatorKey.Public(), got[1].msg.Giga.OrPanic("missing giga handshake").Validator.OrPanic("missing claim").auth.Key())
}

// A dialer that expects another node is refused by the node it reached, during the handshake.
func TestHandshakeRefusesUnexpectedNodeKey(t *testing.T) {
	rng := utils.TestRng()
	reached := makeKey(rng)
	dialer := makeKey(rng)
	other := makeKey(rng)
	err := scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
		_, err := handshakePair(ctx, s, [2]handshakeSpec{
			{NodeKey: reached},
			{NodeKey: dialer, Giga: utils.Some(gigaHandshakeSpec{ChainID: atypes.TestChainID, ExpectedNodeKey: utils.Some(other.Public())})},
		})
		return err
	})
	require.Error(t, err)
}

// A giga dialer that sends no expected node key is refused by the node it reached.
func TestHandshakeRefusesMissingExpectedNodeKey(t *testing.T) {
	rng := utils.TestRng()
	reached := makeKey(rng)
	dialer := makeKey(rng)
	err := scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
		_, err := handshakePair(ctx, s, [2]handshakeSpec{
			{NodeKey: reached},
			{NodeKey: dialer, Giga: utils.Some(gigaHandshakeSpec{ChainID: atypes.TestChainID})},
		})
		return err
	})
	require.ErrorIs(t, err, errMissingExpectedNodeKey)
}

func TestHandshakeAcceptsExpectedNodeKey(t *testing.T) {
	rng := utils.TestRng()
	reached := makeKey(rng)
	dialer := makeKey(rng)
	got := handshakePairIn(t, [2]handshakeSpec{
		{NodeKey: reached},
		{NodeKey: dialer, Giga: utils.Some(gigaHandshakeSpec{ChainID: atypes.TestChainID, ExpectedNodeKey: utils.Some(reached.Public())})},
	})
	require.Equal(t, dialer.Public(), got[0].msg.NodeAuth.Key())
}

func TestHandshakeSkipsInvalidPexAddrs(t *testing.T) {
	for _, hostnameLen := range []int{254, 265} {
		t.Run(fmt.Sprint(hostnameLen), func(t *testing.T) {
			rng := utils.TestRng()
			valid := makeAddr(rng)
			invalid := valid
			invalid.HostPort.Hostname = strings.Repeat("h", hostnameLen)
			require.LessOrEqual(t, len(invalid.String()), 320)
			got := handshakePairIn(t, [2]handshakeSpec{
				{NodeKey: makeKey(rng)},
				{NodeKey: makeKey(rng), PexAddrs: []NodeAddress{invalid, valid, invalid}},
			})
			require.Equal(t, []NodeAddress{valid}, got[0].msg.PexAddrs)
		})
	}
}

// A dialer that expects a validator is refused by a node that does not serve as that validator, even when
// the node key it expects is the node's own.
func TestHandshakeRefusesUnexpectedValidator(t *testing.T) {
	for _, tc := range []struct {
		name            string
		servesValidator bool
	}{
		{"other validator", true},
		{"not a validator", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rng := utils.TestRng()
			nodeKey := makeKey(rng)
			dialer := makeKey(rng)
			other := atypes.GenSecretKey(rng)
			reached := utils.None[gigaHandshakeSpec]()
			if tc.servesValidator {
				reached = utils.Some(gigaHandshakeSpec{ChainID: atypes.TestChainID, ValidatorKey: utils.Some(atypes.GenSecretKey(rng)), EVMRPC: testEVMRPCURL()})
			}
			err := scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
				_, err := handshakePair(ctx, s, [2]handshakeSpec{
					{NodeKey: nodeKey, Giga: reached},
					{NodeKey: dialer, Giga: utils.Some(gigaHandshakeSpec{
						ChainID:           atypes.TestChainID,
						ExpectedNodeKey:   utils.Some(nodeKey.Public()),
						ExpectedValidator: utils.Some(other.Public()),
					})},
				})
				return err
			})
			require.ErrorIs(t, err, errUnexpectedValidator)
		})
	}
}

// The node reached refuses a dialer of another chain with ErrWrongChainID, also when the dialer
// expects another node or another validator there.
func TestHandshakeChecksTheChainIDBeforeTheExpectedPeer(t *testing.T) {
	rng := utils.TestRng()
	reached, dialer, other := makeKey(rng), makeKey(rng), makeKey(rng)
	validatorKey, otherValidator := atypes.GenSecretKey(rng), atypes.GenSecretKey(rng)
	for name, dialerSpec := range map[string]gigaHandshakeSpec{
		"other node key": {ChainID: atypes.OtherTestChainID, ExpectedNodeKey: utils.Some(other.Public())},
		"other validator": {
			ChainID:           atypes.OtherTestChainID,
			ExpectedNodeKey:   utils.Some(reached.Public()),
			ExpectedValidator: utils.Some(otherValidator.Public()),
		},
	} {
		t.Run(name, func(t *testing.T) {
			err := handshakeAgainst(t,
				handshakeSpec{
					NodeKey:  reached,
					IsServer: true,
					Giga:     utils.Some(gigaHandshakeSpec{ChainID: atypes.TestChainID, ValidatorKey: utils.Some(validatorKey), EVMRPC: testEVMRPCURL()}),
				},
				func(ctx context.Context, sc *conn.SecretConnection) error {
					return writeHandshake(ctx, sc, handshakeSpec{NodeKey: dialer, Giga: utils.Some(dialerSpec)}, utils.None[*atypes.Signed[atypes.Challenge]]())
				})
			require.ErrorIs(t, err, atypes.ErrWrongChainID{Got: atypes.OtherTestChainID, Want: atypes.TestChainID})
		})
	}
}

// The node reached refuses a dialer that expects another validator before it checks the dialer's
// validator signature.
func TestHandshakeRefusesUnexpectedValidatorBeforeTheClaimSignature(t *testing.T) {
	rng := utils.TestRng()
	reached, dialer := makeKey(rng), makeKey(rng)
	validatorKey, otherValidator, dialerValidator := atypes.GenSecretKey(rng), atypes.GenSecretKey(rng), atypes.GenSecretKey(rng)
	err := handshakeAgainst(t,
		handshakeSpec{
			NodeKey:  reached,
			IsServer: true,
			Giga:     utils.Some(gigaHandshakeSpec{ChainID: atypes.TestChainID, ValidatorKey: utils.Some(validatorKey), EVMRPC: testEVMRPCURL()}),
		},
		func(ctx context.Context, sc *conn.SecretConnection) error {
			claim := dialerValidator.Sign(atypes.Challenge{SessionKey: sc.Challenge(), IsServer: false, ChainID: atypes.TestChainID})
			encoded := atypes.SignedChallengeConv.Encode(claim)
			encoded.Sig.Sig[0] ^= 1
			claim = utils.OrPanic1(atypes.SignedChallengeConv.Decode(encoded))
			return writeHandshake(ctx, sc, handshakeSpec{NodeKey: dialer, Giga: utils.Some(gigaHandshakeSpec{
				ChainID:           atypes.TestChainID,
				ExpectedNodeKey:   utils.Some(reached.Public()),
				ExpectedValidator: utils.Some(otherValidator.Public()),
			})}, utils.Some(claim))
		})
	require.ErrorIs(t, err, errUnexpectedValidator)
}

func TestHandshakeValidatorLoopback(t *testing.T) {
	t.Run("accepted", func(t *testing.T) {
		rng := utils.TestRng()
		nodeKey := makeKey(rng)
		validatorKey := atypes.GenSecretKey(rng)
		gs := gigaHandshakeSpec{
			ChainID:         atypes.TestChainID,
			ValidatorKey:    utils.Some(validatorKey),
			EVMRPC:          testEVMRPCURL(),
			ExpectedNodeKey: utils.Some(nodeKey.Public()),
		}
		got := handshakePairIn(t,
			[2]handshakeSpec{
				{
					NodeKey: nodeKey,
					Giga:    utils.Some(gs),
				},
				{
					NodeKey: nodeKey,
					Giga:    utils.Some(gs),
				},
			})
		for i := range got {
			require.Equal(t, nodeKey.Public(), got[i].msg.NodeAuth.Key())
			claim := got[i].msg.Giga.OrPanic("missing giga handshake").Validator.OrPanic("missing validator auth").auth
			require.Equal(t, validatorKey.Public(), claim.Key())
			require.Equal(t, atypes.Challenge{
				SessionKey: got[i].conn.Challenge(),
				IsServer:   i != 0,
				ChainID:    atypes.TestChainID,
			}, claim.Msg())
		}
	})

	for _, isServer := range []bool{false, true} {
		t.Run(fmt.Sprintf("reflected/isServer=%v", isServer), func(t *testing.T) {
			rng := utils.TestRng()
			nodeKey := makeKey(rng)
			validatorKey := atypes.GenSecretKey(rng)
			spec := handshakeSpec{
				NodeKey: nodeKey,
				Giga: utils.Some(gigaHandshakeSpec{
					ChainID:         atypes.TestChainID,
					ValidatorKey:    utils.Some(validatorKey),
					EVMRPC:          testEVMRPCURL(),
					ExpectedNodeKey: utils.Some(nodeKey.Public()),
				}),
				IsServer: isServer,
			}
			err := handshakeAgainst(t, spec,
				func(ctx context.Context, sc *conn.SecretConnection) error {
					raw, err := conn.ReadSizedMsg(ctx, sc, handshakeMsgMaxSize)
					if err != nil {
						return err
					}
					msg, err := handshakeMsgConv.Unmarshal(raw)
					if err != nil {
						return err
					}
					claim := msg.Giga.OrPanic("missing giga handshake").Validator.OrPanic("missing validator auth").auth
					return writeHandshake(ctx, sc, spec, utils.Some(claim))
				})
			require.Error(t, err)
		})
	}
}

func handshakeAgainst(
	t *testing.T,
	localSpec handshakeSpec,
	remote func(context.Context, *conn.SecretConnection) error,
) error {
	t.Helper()
	return scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
		a, b := tcp.TestPipe()
		// The pipe's own errors are dropped, as in handshakePair: a rejecting
		// local side closes its write half while the pipe may still be inside
		// a socket write, and the resulting broken pipe is not a verdict.
		s.SpawnBg(func() error { _ = a.Run(ctx); return nil })
		s.SpawnBg(func() error { _ = b.Run(ctx); return nil })
		s.Spawn(func() error {
			sc, err := conn.MakeSecretConnection(ctx, b)
			if err != nil {
				return err
			}
			if err := remote(ctx, sc); err != nil {
				return err
			}
			// Only the local handshake's verdict is asserted. This read keeps
			// the pipe open until it reaches one, and sees EOF when the local
			// side rejects and closes first.
			_, _ = conn.ReadSizedMsg(ctx, sc, handshakeMsgMaxSize)
			return nil
		})
		_, err := handshake(ctx, a, localSpec)
		return err
	})
}

func writeHandshake(
	ctx context.Context,
	sc *conn.SecretConnection,
	spec handshakeSpec,
	claim utils.Option[*atypes.Signed[atypes.Challenge]],
) error {
	var validator utils.Option[validatorHandshake]
	if c, ok := claim.Get(); ok {
		validator = utils.Some(validatorHandshake{auth: c, EVMRPC: testEVMRPCURL()})
	}
	var gh utils.Option[gigaHandshake]
	if gs, ok := spec.Giga.Get(); ok {
		gh = utils.Some(gigaHandshake{
			ChainID:           gs.ChainID,
			Validator:         validator,
			ExpectedNodeKey:   gs.ExpectedNodeKey,
			ExpectedValidator: gs.ExpectedValidator,
		})
	}
	msg := &handshakeMsg{
		NodeAuth: atypes.SignNodeChallenge(spec.NodeKey, sc.Challenge()),
		SelfAddr: spec.SelfAddr,
		PexAddrs: spec.PexAddrs,
		Giga:     gh,
	}
	if err := conn.WriteSizedMsg(ctx, sc, handshakeMsgConv.Marshal(msg)); err != nil {
		return err
	}
	return sc.Flush(ctx)
}

func TestHandshakeAuthenticatesNodesByTheirPinnedPQKey(t *testing.T) {
	rng := utils.TestRng()
	validator := atypes.GenSecretKey(rng)
	nodes := [2]handshakeSpec{{NodeKey: makeKey(rng)}, {NodeKey: makeKey(rng)}}
	run := func(pin atypes.PQNodeKeyHash) error {
		require.NoError(t, atypes.SetPQCommittee(utils.Some(atypes.PQCommittee{
			EVMChainID: 1,
			Schedule:   []atypes.PQStage{{Scheme: pqsig.MLDSA65}},
			Keys:       map[atypes.PublicKey][][]byte{validator.Public(): {validator.PQPublicKey(pqsig.MLDSA65)}},
			NodeKeys:   map[atypes.NodePublicKey]atypes.PQNodeKeyHash{nodes[1].NodeKey.Public(): pin},
		})))
		return scope.Run(t.Context(), func(ctx context.Context, s scope.Scope) error {
			_, err := handshakePair(ctx, s, nodes)
			return err
		})
	}
	t.Cleanup(func() { require.NoError(t, atypes.SetPQCommittee(utils.None[atypes.PQCommittee]())) })
	require.NoError(t, run(nodes[1].NodeKey.PQKeyHash()))
	require.ErrorContains(t, run(nodes[0].NodeKey.PQKeyHash()), "pinned")
}
