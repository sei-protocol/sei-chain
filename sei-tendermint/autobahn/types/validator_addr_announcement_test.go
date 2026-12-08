package types

import (
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/tcp"
)

// testNodeKey is the node key that testAnnouncement announces.
func testNodeKey() NodeSecretKey {
	return NodeSecretKeyFromED25519(ed25519.TestSecretKey(utils.GenBytes(utils.TestRng(), 32)))
}

func testAnnouncement() ValidatorAddrAnnouncement {
	return ValidatorAddrAnnouncement{
		Version: 7,
		ValidatorAddr: ValidatorAddr{
			NodeKey:  testNodeKey().Public(),
			HostPort: tcp.HostPort{Hostname: "10.0.0.1", Port: 26656},
		},
	}
}

// signTestAnnouncement signs testAnnouncement as validator, co-signed by the node key it announces.
func signTestAnnouncement(validator SecretKey) *SignedValidatorAddrAnnouncement {
	return validator.SignValidatorAddr(testAnnouncement(), testNodeKey())
}

func TestValidatorAddrAnnouncementConv_RoundTrips(t *testing.T) {
	want := testAnnouncement()
	got, err := ValidatorAddrAnnouncementConv.Unmarshal(ValidatorAddrAnnouncementConv.Marshal(want))
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func TestValidatorAddrAnnouncementConv_RejectsOversizedHostname(t *testing.T) {
	msg := testAnnouncement()
	msg.HostPort.Hostname = strings.Repeat("h", 254)
	p := ValidatorAddrAnnouncementConv.Encode(msg)
	_, err := ValidatorAddrAnnouncementConv.Decode(p)
	require.Error(t, err)
}

func TestValidatorAddrAnnouncementConv_RejectsBadPort(t *testing.T) {
	for name, port := range map[string]uint32{
		"zero":         0,
		"out of range": 1 << 16,
	} {
		t.Run(name, func(t *testing.T) {
			p := ValidatorAddrAnnouncementConv.Encode(testAnnouncement())
			p.HostPort.Port = new(port)
			_, err := ValidatorAddrAnnouncementConv.Decode(p)
			require.Error(t, err)
		})
	}
}

func TestValidatorAddrAnnouncementConv_RejectsBadNodeKey(t *testing.T) {
	p := ValidatorAddrAnnouncementConv.Encode(testAnnouncement())
	p.NodeKey.Ed25519 = []byte("short")
	_, err := ValidatorAddrAnnouncementConv.Decode(p)
	require.Error(t, err)
}

func TestValidatorAddrAnnouncementConv_RejectsMissingFields(t *testing.T) {
	valid := ValidatorAddrAnnouncementConv.Encode(testAnnouncement())
	for name, mutate := range map[string]func(*pb.ValidatorAddrAnnouncement){
		"version":        func(p *pb.ValidatorAddrAnnouncement) { p.Version = nil },
		"node_key":       func(p *pb.ValidatorAddrAnnouncement) { p.NodeKey = nil },
		"host_port":      func(p *pb.ValidatorAddrAnnouncement) { p.HostPort = nil },
		"hostname":       func(p *pb.ValidatorAddrAnnouncement) { p.HostPort.Hostname = nil },
		"port":           func(p *pb.ValidatorAddrAnnouncement) { p.HostPort.Port = nil },
		"empty hostname": func(p *pb.ValidatorAddrAnnouncement) { p.HostPort.Hostname = new("") },
	} {
		t.Run(name, func(t *testing.T) {
			p := protoutils.Clone(valid)
			mutate(p)
			_, err := ValidatorAddrAnnouncementConv.Decode(p)
			require.Error(t, err)
		})
	}
}

func TestValidatorAddrAnnouncement_RoundTripsAsMsg(t *testing.T) {
	want := testAnnouncement()
	got, err := MsgConv.Unmarshal(MsgConv.Marshal(want))
	require.NoError(t, err)
	require.Equal(t, Msg(want), got)
}

func TestSignedValidatorAddrAnnouncement_VerifiesAfterRoundTrip(t *testing.T) {
	rng := utils.TestRng()
	key := GenSecretKey(rng)
	signed := signTestAnnouncement(key)
	got, err := SignedValidatorAddrAnnouncementConv.Unmarshal(SignedValidatorAddrAnnouncementConv.Marshal(signed))
	require.NoError(t, err)
	require.Equal(t, key.Public(), got.Key())
	require.Equal(t, testAnnouncement(), got.Msg())
	require.NoError(t, got.VerifySig())
}

func TestSignedValidatorAddrAnnouncement_RejectsChangedVersion(t *testing.T) {
	rng := utils.TestRng()
	p := SignedValidatorAddrAnnouncementConv.Encode(signTestAnnouncement(GenSecretKey(rng)))
	p.Msg.Version = new(uint64(8))
	got, err := SignedValidatorAddrAnnouncementConv.Decode(p)
	require.NoError(t, err)
	require.Error(t, got.VerifySig())
}

// A node key signature by a key other than the one the announcement names fails.
func TestSignedValidatorAddrAnnouncement_RejectsNodeSigByOtherKey(t *testing.T) {
	rng := utils.TestRng()
	validator := GenSecretKey(rng)
	other := NodeSecretKeyFromED25519(ed25519.TestSecretKey(utils.GenBytes(rng, 32)))
	signed := validator.SignValidatorAddr(testAnnouncement(), other)
	require.Error(t, signed.VerifySig())
}

// A validator that copies another member's announcement, and re-signs it as itself, does not pass:
// the node key signed for the other member.
func TestSignedValidatorAddrAnnouncement_RejectsCopiedNodeSig(t *testing.T) {
	rng := utils.TestRng()
	member, copier := GenSecretKey(rng), GenSecretKey(rng)
	epoch := NewEpoch(1, OpenRoadRange(), utils.OrPanic1(NewCommittee(map[PublicKey]uint64{
		member.Public(): 1,
		copier.Public(): 1,
	})))
	original := signTestAnnouncement(member)
	p := SignedValidatorAddrAnnouncementConv.Encode(original)
	p.Sig = SignatureConv.Encode(copier.Sign(testAnnouncement()).sig)
	copied, err := SignedValidatorAddrAnnouncementConv.Decode(p)
	require.NoError(t, err)
	require.NoError(t, original.VerifySig())
	require.Error(t, VerifyValidatorAddrAnnouncement(epoch, copied))
}

// A node signature must be present on the wire, with its bytes.
func TestSignedValidatorAddrAnnouncement_RejectsMissingNodeSig(t *testing.T) {
	valid := SignedValidatorAddrAnnouncementConv.Encode(signTestAnnouncement(GenSecretKey(utils.TestRng())))
	for name, mutate := range map[string]func(*pb.SignedValidatorAddrAnnouncement){
		"node_sig":     func(p *pb.SignedValidatorAddrAnnouncement) { p.NodeSig = nil },
		"node_sig.sig": func(p *pb.SignedValidatorAddrAnnouncement) { p.NodeSig.Sig = nil },
	} {
		t.Run(name, func(t *testing.T) {
			p := protoutils.Clone(valid)
			mutate(p)
			_, err := SignedValidatorAddrAnnouncementConv.Decode(p)
			require.Error(t, err)
		})
	}
}

// unknownField is a field number that no version of this code defines.
func unknownField() []byte {
	return protowire.AppendVarint(protowire.AppendTag(nil, 99, protowire.VarintType), 7)
}

// A field this version does not define is outside the signed hash, so the announcement still verifies
// with that field present.
func TestSignedValidatorAddrAnnouncement_DropsUnknownFieldOnDecode(t *testing.T) {
	rng := utils.TestRng()
	signed := signTestAnnouncement(GenSecretKey(rng))
	p := SignedValidatorAddrAnnouncementConv.Encode(signed)
	p.Msg.ProtoReflect().SetUnknown(unknownField())
	raw := protoutils.Marshal(p)
	// Guards the setup: the wire bytes must differ from the announcement without the unknown field.
	require.NotEqual(t, SignedValidatorAddrAnnouncementConv.Marshal(signed), raw)
	got, err := SignedValidatorAddrAnnouncementConv.Unmarshal(raw)
	require.NoError(t, err)
	require.NoError(t, got.VerifySig())
}

func TestVerifyValidatorAddrAnnouncement(t *testing.T) {
	rng := utils.TestRng()
	member, outsider := GenSecretKey(rng), GenSecretKey(rng)
	epoch := NewEpoch(1, OpenRoadRange(), utils.OrPanic1(NewCommittee(map[PublicKey]uint64{member.Public(): 1})))
	// forged returns ann with its version changed on the wire, so the signature no longer covers it.
	forged := func(ann *SignedValidatorAddrAnnouncement) *SignedValidatorAddrAnnouncement {
		p := SignedValidatorAddrAnnouncementConv.Encode(ann)
		p.Msg.Version = new(uint64(8))
		out, err := SignedValidatorAddrAnnouncementConv.Decode(p)
		require.NoError(t, err)
		return out
	}
	require.NoError(t, VerifyValidatorAddrAnnouncement(epoch, signTestAnnouncement(member)))
	require.ErrorContains(t, VerifyValidatorAddrAnnouncement(epoch, signTestAnnouncement(outsider)), "not a member")
	require.Error(t, VerifyValidatorAddrAnnouncement(epoch, forged(signTestAnnouncement(member))))
	// Membership is checked first, so a forged announcement from a non-member reports the membership.
	require.ErrorContains(t, VerifyValidatorAddrAnnouncement(epoch, forged(signTestAnnouncement(outsider))), "not a member")
}

// The largest known fields fit their bounds.
func TestSignedValidatorAddrAnnouncement_AcceptsLargestKnownFields(t *testing.T) {
	rng := utils.TestRng()
	msg := testAnnouncement()
	msg.HostPort.Hostname = strings.Repeat("h", 253)
	msg.HostPort.Port = 65535
	node := testNodeKey()
	msg.NodeKey = node.Public()
	signed := GenSecretKey(rng).SignValidatorAddr(msg, node)
	got, err := SignedValidatorAddrAnnouncementConv.Unmarshal(SignedValidatorAddrAnnouncementConv.Marshal(signed))
	require.NoError(t, err)
	require.NoError(t, got.VerifySig())
}
