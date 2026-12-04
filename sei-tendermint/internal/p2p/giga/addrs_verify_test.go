package giga

import (
	"testing"

	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

// addrNodeKey returns a node key in the form announcements carry on the wire.
func addrNodeKey(rng utils.Rng) string {
	return "node:" + ed25519.TestSecretKey(utils.GenBytes(rng, 32)).Public().String()
}

// tamperedAddr returns ann with HostPort replaced on the wire. The signature still covers the
// original announcement, so it no longer verifies against the decoded one.
func tamperedAddr(t *testing.T, ann *atypes.SignedValidatorAddrAnnouncement, hostPort string) *atypes.SignedValidatorAddrAnnouncement {
	t.Helper()
	raw := atypes.SignedValidatorAddrAnnouncementConv.Encode(ann)
	raw.Msg.HostPort = new(hostPort)
	out, err := atypes.SignedValidatorAddrAnnouncementConv.Decode(raw)
	require.NoError(t, err)
	return out
}

func TestValidatorAddrVerification(t *testing.T) {
	rng := utils.TestRng()
	member := atypes.GenSecretKey(rng)
	outsider := atypes.GenSecretKey(rng)
	epoch := addrEpoch(1, member)
	// signed returns an announcement by key with the default fields, except the one changed by edit.
	signed := func(key atypes.SecretKey, edit func(*atypes.ValidatorAddrAnnouncement)) *atypes.SignedValidatorAddrAnnouncement {
		msg := atypes.ValidatorAddrAnnouncement{
			Version:  1,
			NodeKey:  addrNodeKey(rng),
			HostPort: "member.example:26656",
		}
		if edit != nil {
			edit(&msg)
		}
		return key.Sign(msg)
	}
	for _, tc := range []struct {
		name    string
		ann     *atypes.SignedValidatorAddrAnnouncement
		refused bool
		// allowLocal is passed to verifyValidatorAddr.
		allowLocal bool
	}{
		{name: "valid", ann: signed(member, nil)},
		{
			name:    "bad signature",
			ann:     tamperedAddr(t, signed(member, nil), "evil.example:26656"),
			refused: true,
		},
		{name: "signer outside anchor", ann: signed(outsider, nil), refused: true},
		{
			// Membership is checked first, so a non-member's forged announcement is refused without a signature check.
			name:    "forged signature from outside anchor",
			ann:     tamperedAddr(t, signed(outsider, nil), "evil.example:26656"),
			refused: true,
		},
		{
			name:    "malformed node key",
			ann:     signed(member, func(m *atypes.ValidatorAddrAnnouncement) { m.NodeKey = "not-a-node-key" }),
			refused: true,
		},
		{
			name:    "malformed host port",
			ann:     signed(member, func(m *atypes.ValidatorAddrAnnouncement) { m.HostPort = "no-port" }),
			refused: true,
		},
		{
			name:    "loopback host",
			ann:     signed(member, func(m *atypes.ValidatorAddrAnnouncement) { m.HostPort = "127.0.0.1:26656" }),
			refused: true,
		},
		{
			name:    "link-local metadata host",
			ann:     signed(member, func(m *atypes.ValidatorAddrAnnouncement) { m.HostPort = "169.254.169.254:80" }),
			refused: true,
		},
		{
			name:    "localhost name host",
			ann:     signed(member, func(m *atypes.ValidatorAddrAnnouncement) { m.HostPort = "localhost:26656" }),
			refused: true,
		},
		{
			name:    "ipv6 loopback host",
			ann:     signed(member, func(m *atypes.ValidatorAddrAnnouncement) { m.HostPort = "[::1]:26656" }),
			refused: true,
		},
		{
			name:       "loopback host when local addresses are allowed",
			ann:        signed(member, func(m *atypes.ValidatorAddrAnnouncement) { m.HostPort = "127.0.0.1:26656" }),
			allowLocal: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := verifyValidatorAddr(epoch, tc.ann, tc.allowLocal)
			require.Equal(t, tc.refused, err != nil, "%v", err)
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
	signed := func(key atypes.SecretKey) *atypes.SignedValidatorAddrAnnouncement {
		return key.Sign(atypes.ValidatorAddrAnnouncement{
			Version:  1,
			NodeKey:  addrNodeKey(rng),
			HostPort: "member.example:26656",
		})
	}
	_, err := verifyValidatorAddr(currentEpoch, signed(current), false)
	require.NoError(t, err)
	_, err = verifyValidatorAddr(joinerEpoch, signed(joiner), false)
	require.NoError(t, err)
	_, err = verifyValidatorAddr(currentEpoch, signed(joiner), false)
	require.ErrorIs(t, err, errValidatorAddrViolation)
}
