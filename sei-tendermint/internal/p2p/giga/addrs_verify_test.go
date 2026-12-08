package giga

import (
	"testing"

	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	apb "github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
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
	raw.Msg.HostPort = &apb.HostPort{Hostname: new(hostPort.Hostname), Port: new(uint32(hostPort.Port))}
	out, err := atypes.SignedValidatorAddrAnnouncementConv.Decode(raw)
	require.NoError(t, err)
	return out
}

func TestValidatorAddrVerification(t *testing.T) {
	rng := utils.TestRng()
	member := atypes.GenSecretKey(rng)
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
		allowLocal bool
	}{
		{name: "valid", ann: signed(member, nil)},
		{
			name:     "bad signature",
			ann:      tamperedAddr(t, signed(member, nil), tcp.HostPort{Hostname: "evil.example", Port: 26656}),
			rejected: true,
		},
		{name: "signer outside anchor", ann: signed(outsider, nil), rejected: true},
		{
			// Membership is checked first, so a non-member's forged announcement is refused without a signature check.
			name:     "forged signature from outside anchor",
			ann:      tamperedAddr(t, signed(outsider, nil), tcp.HostPort{Hostname: "evil.example", Port: 26656}),
			rejected: true,
		},
		{
			name:     "loopback host",
			ann:      signed(member, withHost(tcp.HostPort{Hostname: "127.0.0.1", Port: 26656})),
			rejected: true,
		},
		{
			name:     "link-local metadata host",
			ann:      signed(member, withHost(tcp.HostPort{Hostname: "169.254.169.254", Port: 80})),
			rejected: true,
		},
		{
			name:     "localhost name host",
			ann:      signed(member, withHost(tcp.HostPort{Hostname: "localhost", Port: 26656})),
			rejected: true,
		},
		{
			name:     "ipv6 loopback host",
			ann:      signed(member, withHost(tcp.HostPort{Hostname: "::1", Port: 26656})),
			rejected: true,
		},
		{
			name:       "loopback host when local addresses are allowed",
			ann:        signed(member, withHost(tcp.HostPort{Hostname: "127.0.0.1", Port: 26656})),
			allowLocal: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := verifyValidatorAddr(epoch, tc.ann, tc.allowLocal)
			require.Equal(t, tc.rejected, err != nil, "%v", err)
		})
	}
}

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
