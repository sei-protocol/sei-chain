package giga

import (
	"testing"

	"github.com/stretchr/testify/require"

	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/data"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// addrNodeKey returns a node key in the form announcements carry on the wire.
func addrNodeKey(rng utils.Rng) string {
	return "node:" + ed25519.TestSecretKey(utils.GenBytes(rng, 32)).Public().String()
}

// tamperedAddr returns ann with HostPort replaced in its payload on the wire. The signature still
// covers the original payload, so it no longer verifies against the decoded one.
func tamperedAddr(t *testing.T, ann *atypes.SignedValidatorAddrAnnouncement, hostPort string) *atypes.SignedValidatorAddrAnnouncement {
	t.Helper()
	raw := atypes.SignedValidatorAddrAnnouncementConv.Encode(ann)
	msg, err := atypes.ValidatorAddrAnnouncementConv.Unmarshal(raw.Payload)
	require.NoError(t, err)
	msg.HostPort = hostPort
	raw.Payload = atypes.ValidatorAddrAnnouncementConv.Marshal(msg)
	out, err := atypes.SignedValidatorAddrAnnouncementConv.Decode(raw)
	require.NoError(t, err)
	return out
}

func TestValidatorAddrVerification(t *testing.T) {
	rng := utils.TestRng()
	member := atypes.GenSecretKey(rng)
	outsider := atypes.GenSecretKey(rng)
	anchor := data.TestAnchor(addrEpoch(1, member))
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
		return key.SignValidatorAddr(msg)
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
			require.Equal(t, !tc.refused, verifyValidatorAddr(anchor, tc.ann, tc.allowLocal).IsPresent())
		})
	}
}

// An Anchor admits the members of both its epochs: a validator entering with Epochs[1] verifies
// like one in Epochs[0], and a key in neither is refused.
func TestValidatorAddrVerificationAcceptsEitherAnchorEpoch(t *testing.T) {
	rng := utils.TestRng()
	current := atypes.GenSecretKey(rng)
	joiner := atypes.GenSecretKey(rng)
	outsider := atypes.GenSecretKey(rng)
	anchor := addrAnchor(addrEpoch(1, current), addrEpoch(2, joiner))
	signed := func(key atypes.SecretKey) *atypes.SignedValidatorAddrAnnouncement {
		return key.SignValidatorAddr(atypes.ValidatorAddrAnnouncement{
			Version:  1,
			NodeKey:  addrNodeKey(rng),
			HostPort: "member.example:26656",
		})
	}
	require.True(t, verifyValidatorAddr(anchor, signed(current), false).IsPresent())
	require.True(t, verifyValidatorAddr(anchor, signed(joiner), false).IsPresent())
	require.False(t, verifyValidatorAddr(anchor, signed(outsider), false).IsPresent())
}
