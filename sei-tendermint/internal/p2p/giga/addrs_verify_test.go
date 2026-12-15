package giga

import (
	"testing"

	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/tcp"
)

// addrNodeKey returns a node key for an announcement.
func addrNodeKey(rng utils.Rng) atypes.NodeSecretKey {
	return atypes.NodeSecretKeyFromED25519(ed25519.TestSecretKey(utils.GenBytes(rng, 32)))
}

// tamperedAddr returns ann with HostPort replaced on the wire. The signature still covers the
// original announcement, so it no longer verifies against the decoded one.
func tamperedAddr(t *testing.T, ann *atypes.Signed[atypes.ValidatorAddrAnnouncement], hostPort tcp.HostPort) *atypes.Signed[atypes.ValidatorAddrAnnouncement] {
	t.Helper()
	raw := atypes.SignedValidatorAddrAnnouncementConv.Encode(ann)
	raw.Msg.Addr.HostPort = tcp.HostPortConv.Encode(hostPort)
	out, err := atypes.SignedValidatorAddrAnnouncementConv.Decode(raw)
	require.NoError(t, err)
	return out
}

// An announcement whose signature does not verify is a violation, and one that verifies is not.
func TestValidatorAddrVerification(t *testing.T) {
	rng := utils.TestRng()
	member := atypes.GenSecretKey(rng)
	ann := member.Sign(atypes.ValidatorAddrAnnouncement{
		Version: 1,
		ChainID: atypes.TestChainID,
		ValidatorAddr: atypes.ValidatorAddr{
			NodeKey:  addrNodeKey(rng).Public(),
			HostPort: tcp.HostPort{Hostname: "member.example", Port: 26656},
		},
	})
	c := addrEpoch(0, member).Committee()
	require.NoError(t, verifyValidatorAddr(c, ann))
	tampered := tamperedAddr(t, ann, tcp.HostPort{Hostname: "evil.example", Port: 26656})
	require.ErrorIs(t, verifyValidatorAddr(c, tampered), errValidatorAddrViolation)
}

// An announcement of another chain is a violation, even when its signature verifies.
func TestValidatorAddrOfAnotherChainIsAViolation(t *testing.T) {
	rng := utils.TestRng()
	msg := atypes.GenValidatorAddrAnnouncement(rng)
	msg.ChainID = atypes.OtherTestChainID
	key := atypes.GenSecretKey(rng)
	ann := key.Sign(msg)
	ep := addrEpoch(0, key)
	require.NoError(t, verifyValidatorAddr(atypes.TestEpochOnChain(ep, atypes.OtherTestChainID).Committee(), ann))
	err := verifyValidatorAddr(ep.Committee(), ann)
	require.ErrorIs(t, err, errValidatorAddrViolation)
	require.ErrorIs(t, err, atypes.ErrWrongChainID{Got: atypes.OtherTestChainID, Want: atypes.TestChainID})
}

// A loopback or link-local host is not routable unless local addresses are allowed.
func TestValidatorAddrRoutable(t *testing.T) {
	rng := utils.TestRng()
	member := atypes.GenSecretKey(rng)
	node := addrNodeKey(rng)
	signed := func(hostname string) *atypes.Signed[atypes.ValidatorAddrAnnouncement] {
		return member.Sign(atypes.ValidatorAddrAnnouncement{
			Version: 1,
			ChainID: atypes.TestChainID,
			ValidatorAddr: atypes.ValidatorAddr{
				NodeKey:  node.Public(),
				HostPort: tcp.HostPort{Hostname: hostname, Port: 26656},
			},
		})
	}
	for _, tc := range []struct {
		name       string
		hostname   string
		allowLocal bool
		routable   bool
	}{
		{name: "public host", hostname: "member.example", routable: true},
		{name: "loopback host", hostname: "127.0.0.1"},
		{name: "link-local metadata host", hostname: "169.254.169.254"},
		{name: "localhost name host", hostname: "localhost"},
		{name: "ipv6 loopback host", hostname: "::1"},
		{name: "loopback host when local addresses are allowed", hostname: "127.0.0.1", allowLocal: true, routable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.routable, routableAddr(signed(tc.hostname), tc.allowLocal))
		})
	}
}

// A validator may announce a node key without a signature by that node.
func TestValidatorAddrVerificationAcceptsValidatorSignedNodeKey(t *testing.T) {
	rng := utils.TestRng()
	member := atypes.GenSecretKey(rng)
	msg := atypes.ValidatorAddrAnnouncement{
		Version: 1,
		ChainID: atypes.TestChainID,
		ValidatorAddr: atypes.ValidatorAddr{HostPort: tcp.HostPort{Hostname: "node.example", Port: 26656},
			NodeKey: addrNodeKey(rng).Public(),
		},
	}
	signed := member.Sign(msg)
	c := addrEpoch(0, member).Committee()
	require.NoError(t, verifyValidatorAddr(c, signed))

	raw := atypes.SignedValidatorAddrAnnouncementConv.Encode(signed)
	raw.Msg.Addr.NodeKey = atypes.NodePublicKeyConv.Encode(addrNodeKey(rng).Public())
	tampered, err := atypes.SignedValidatorAddrAnnouncementConv.Decode(raw)
	require.NoError(t, err)
	require.ErrorIs(t, verifyValidatorAddr(c, tampered), errValidatorAddrViolation)
}
