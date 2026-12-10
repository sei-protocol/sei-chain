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
		ChainID: TestChainID,
	}
}

// signTestAnnouncement signs testAnnouncement as validator.
func signTestAnnouncement(validator SecretKey) *Signed[ValidatorAddrAnnouncement] {
	return validator.Sign(testAnnouncement())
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
			p.Addr.HostPort.Port = new(port)
			_, err := ValidatorAddrAnnouncementConv.Decode(p)
			require.Error(t, err)
		})
	}
}

func TestValidatorAddrAnnouncementConv_RejectsBadNodeKey(t *testing.T) {
	p := ValidatorAddrAnnouncementConv.Encode(testAnnouncement())
	p.Addr.NodeKey.Ed25519 = []byte("short")
	_, err := ValidatorAddrAnnouncementConv.Decode(p)
	require.Error(t, err)
}

func TestValidatorAddrAnnouncementConv_RejectsMissingFields(t *testing.T) {
	valid := ValidatorAddrAnnouncementConv.Encode(testAnnouncement())
	for name, mutate := range map[string]func(*pb.ValidatorAddrAnnouncement){
		"version":        func(p *pb.ValidatorAddrAnnouncement) { p.Version = nil },
		"addr":           func(p *pb.ValidatorAddrAnnouncement) { p.Addr = nil },
		"node_key":       func(p *pb.ValidatorAddrAnnouncement) { p.Addr.NodeKey = nil },
		"host_port":      func(p *pb.ValidatorAddrAnnouncement) { p.Addr.HostPort = nil },
		"hostname":       func(p *pb.ValidatorAddrAnnouncement) { p.Addr.HostPort.Hostname = nil },
		"port":           func(p *pb.ValidatorAddrAnnouncement) { p.Addr.HostPort.Port = nil },
		"empty hostname": func(p *pb.ValidatorAddrAnnouncement) { p.Addr.HostPort.Hostname = new("") },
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
	require.NoError(t, got.VerifySig(TestChainID))
}

func TestSignedValidatorAddrAnnouncement_RejectsChangedFields(t *testing.T) {
	rng := utils.TestRng()
	valid := SignedValidatorAddrAnnouncementConv.Encode(signTestAnnouncement(GenSecretKey(rng)))
	otherNode := NodeSecretKeyFromED25519(ed25519.TestSecretKey(utils.GenBytes(rng, 32))).Public()
	for name, mutate := range map[string]func(*pb.ValidatorAddrAnnouncement){
		"version":  func(p *pb.ValidatorAddrAnnouncement) { p.Version = new(uint64(8)) },
		"node key": func(p *pb.ValidatorAddrAnnouncement) { p.Addr.NodeKey = NodePublicKeyConv.Encode(otherNode) },
		"hostname": func(p *pb.ValidatorAddrAnnouncement) { p.Addr.HostPort.Hostname = new("other.example") },
		"port":     func(p *pb.ValidatorAddrAnnouncement) { p.Addr.HostPort.Port = new(uint32(26657)) },
	} {
		t.Run(name, func(t *testing.T) {
			p := protoutils.Clone(valid)
			mutate(p.Msg)
			got, err := SignedValidatorAddrAnnouncementConv.Decode(p)
			require.NoError(t, err)
			require.Error(t, got.VerifySig(TestChainID))
		})
	}
}

func TestSignedValidatorAddrAnnouncement_RejectsMissingFields(t *testing.T) {
	valid := SignedValidatorAddrAnnouncementConv.Encode(signTestAnnouncement(GenSecretKey(utils.TestRng())))
	for name, mutate := range map[string]func(*pb.SignedValidatorAddrAnnouncement){
		"msg":      func(p *pb.SignedValidatorAddrAnnouncement) { p.Msg = nil },
		"node_key": func(p *pb.SignedValidatorAddrAnnouncement) { p.Msg.Addr.NodeKey = nil },
		"sig":      func(p *pb.SignedValidatorAddrAnnouncement) { p.Sig = nil },
		"sig.key":  func(p *pb.SignedValidatorAddrAnnouncement) { p.Sig.Key = nil },
		"sig.sig":  func(p *pb.SignedValidatorAddrAnnouncement) { p.Sig.Sig = nil },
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
	require.NoError(t, got.VerifySig(TestChainID))
}

// The largest known fields fit their bounds.
func TestSignedValidatorAddrAnnouncement_AcceptsLargestKnownFields(t *testing.T) {
	rng := utils.TestRng()
	msg := testAnnouncement()
	msg.HostPort.Hostname = strings.Repeat("h", 253)
	msg.HostPort.Port = 65535
	signed := GenSecretKey(rng).Sign(msg)
	got, err := SignedValidatorAddrAnnouncementConv.Unmarshal(SignedValidatorAddrAnnouncementConv.Marshal(signed))
	require.NoError(t, err)
	require.NoError(t, got.VerifySig(TestChainID))
}
