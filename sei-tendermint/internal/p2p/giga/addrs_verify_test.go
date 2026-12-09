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
	raw.Msg.HostPort = tcp.HostPortConv.Encode(hostPort)
	out, err := atypes.SignedValidatorAddrAnnouncementConv.Decode(raw)
	require.NoError(t, err)
	return out
}

// An announcement whose signature does not verify is a violation, and one that verifies is not.
func TestValidatorAddrVerification(t *testing.T) {
	rng := utils.TestRng()
	member := atypes.GenSecretKey(rng)
<<<<<<< HEAD
	outsider := atypes.GenSecretKey(rng)
	epoch := addrEpoch(1, member)
	memberHost := tcp.HostPort{Hostname: "member.example", Port: 26656}
	// signed returns an announcement by key with the default fields, except the one changed by edit.
	signed := func(key atypes.SecretKey, edit func(*atypes.ValidatorAddrAnnouncement)) *atypes.Signed[atypes.ValidatorAddrAnnouncement] {
		node := addrNodeKey(rng)
		msg := atypes.ValidatorAddrAnnouncement{
			NodeKey:  node.Public(),
			Version:  1,
			HostPort: memberHost,
		}
		if edit != nil {
			edit(&msg)
		}
		return key.Sign(msg)
	}
	withHost := func(hp tcp.HostPort) func(*atypes.ValidatorAddrAnnouncement) {
		return func(m *atypes.ValidatorAddrAnnouncement) { m.HostPort = hp }
	}
	for _, tc := range []struct {
		name     string
		ann      *atypes.Signed[atypes.ValidatorAddrAnnouncement]
		rejected bool
		// allowLocal is passed to verifyValidatorAddr.
=======
	ann := member.Sign(atypes.ValidatorAddrAnnouncement{
		Version: 1,
		ValidatorAddr: atypes.ValidatorAddr{
			NodeKey:  addrNodeKey(rng).Public(),
			HostPort: tcp.HostPort{Hostname: "member.example", Port: 26656},
		},
	})
	require.NoError(t, verifyValidatorAddr(ann))
	tampered := tamperedAddr(t, ann, tcp.HostPort{Hostname: "evil.example", Port: 26656})
	require.ErrorIs(t, verifyValidatorAddr(tampered), errValidatorAddrViolation)
}

// A loopback or link-local host is not routable unless local addresses are allowed.
func TestValidatorAddrRoutable(t *testing.T) {
	rng := utils.TestRng()
	member := atypes.GenSecretKey(rng)
	node := addrNodeKey(rng)
	signed := func(hostname string) *atypes.SignedValidatorAddrAnnouncement {
		return member.Sign(atypes.ValidatorAddrAnnouncement{
			Version: 1,
			ValidatorAddr: atypes.ValidatorAddr{
				NodeKey:  node.Public(),
				HostPort: tcp.HostPort{Hostname: hostname, Port: 26656},
			},
		})
	}
	for _, tc := range []struct {
		name       string
		hostname   string
>>>>>>> wen/validator-discovery-main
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
<<<<<<< HEAD

// An announcement is verified against the epoch it arrives on, not the Anchor as a whole: a member
// of the other Anchor epoch is refused on this one.
func TestValidatorAddrVerificationUsesArrivalEpoch(t *testing.T) {
	rng := utils.TestRng()
	current := atypes.GenSecretKey(rng)
	joiner := atypes.GenSecretKey(rng)
	currentEpoch := addrEpoch(1, current)
	joinerEpoch := addrEpoch(2, joiner)
	signed := func(key atypes.SecretKey) *atypes.Signed[atypes.ValidatorAddrAnnouncement] {
		node := addrNodeKey(rng)
		return key.Sign(atypes.ValidatorAddrAnnouncement{
			NodeKey:  node.Public(),
			Version:  1,
			HostPort: tcp.HostPort{Hostname: "member.example", Port: 26656},
		})
	}
	require.NoError(t, verifyValidatorAddr(currentEpoch, signed(current), false))
	require.NoError(t, verifyValidatorAddr(joinerEpoch, signed(joiner), false))
	require.ErrorIs(t, verifyValidatorAddr(currentEpoch, signed(joiner), false), errValidatorAddrViolation)
}

// A validator may announce a node key without a signature by that node.
func TestValidatorAddrVerificationAcceptsValidatorSignedNodeKey(t *testing.T) {
	rng := utils.TestRng()
	member := atypes.GenSecretKey(rng)
	epoch := addrEpoch(1, member)
	msg := atypes.ValidatorAddrAnnouncement{
		Version:  1,
		HostPort: tcp.HostPort{Hostname: "node.example", Port: 26656},
		NodeKey:  addrNodeKey(rng).Public(),
	}
	signed := member.Sign(msg)
	require.NoError(t, verifyValidatorAddr(epoch, signed, false))

	raw := atypes.SignedValidatorAddrAnnouncementConv.Encode(signed)
	raw.Msg.NodeKey = atypes.NodePublicKeyConv.Encode(addrNodeKey(rng).Public())
	tampered, err := atypes.SignedValidatorAddrAnnouncementConv.Decode(raw)
	require.NoError(t, err)
	require.ErrorIs(t, verifyValidatorAddr(epoch, tampered, false), errValidatorAddrViolation)
}
=======
>>>>>>> wen/validator-discovery-main
