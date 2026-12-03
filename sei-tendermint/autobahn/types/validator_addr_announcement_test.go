package types

import (
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

func testAnnouncement() ValidatorAddrAnnouncement {
	return ValidatorAddrAnnouncement{
		Version:  7,
		NodeKey:  "node",
		HostPort: "10.0.0.1:26656",
	}
}

func TestValidatorAddrAnnouncementConv_RoundTrips(t *testing.T) {
	want := testAnnouncement()
	got, err := ValidatorAddrAnnouncementConv.Unmarshal(ValidatorAddrAnnouncementConv.Marshal(want))
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func TestValidatorAddrAnnouncementConv_RejectsOversizedFields(t *testing.T) {
	for name, msg := range map[string]ValidatorAddrAnnouncement{
		"node_key":  {NodeKey: strings.Repeat("k", 129), HostPort: "10.0.0.1:26656"},
		"host_port": {NodeKey: "node", HostPort: strings.Repeat("h", 261)},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ValidatorAddrAnnouncementConv.Unmarshal(ValidatorAddrAnnouncementConv.Marshal(msg))
			require.Error(t, err)
		})
	}
}

func TestValidatorAddrAnnouncementConv_RejectsMissingFields(t *testing.T) {
	for name, msg := range map[string]*pb.ValidatorAddrAnnouncement{
		"version":   {NodeKey: new("node"), HostPort: new("10.0.0.1:26656")},
		"node_key":  {Version: new(uint64(7)), HostPort: new("10.0.0.1:26656")},
		"host_port": {Version: new(uint64(7)), NodeKey: new("node")},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ValidatorAddrAnnouncementConv.Decode(msg)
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
	signed := key.Sign(testAnnouncement())
	got, err := SignedValidatorAddrAnnouncementConv.Unmarshal(SignedValidatorAddrAnnouncementConv.Marshal(signed))
	require.NoError(t, err)
	require.Equal(t, key.Public(), got.Key())
	require.Equal(t, testAnnouncement(), got.Msg())
	require.NoError(t, got.VerifySig())
}

func TestSignedValidatorAddrAnnouncement_RejectsChangedVersion(t *testing.T) {
	rng := utils.TestRng()
	p := SignedValidatorAddrAnnouncementConv.Encode(GenSecretKey(rng).Sign(testAnnouncement()))
	p.Msg.GetValidatorAddrAnnouncement().Version = new(uint64(8))
	got, err := SignedValidatorAddrAnnouncementConv.Decode(p)
	require.NoError(t, err)
	require.Error(t, got.VerifySig())
}

// unknownField is a field number that no version of this code defines.
func unknownField() []byte {
	return protowire.AppendVarint(protowire.AppendTag(nil, 99, protowire.VarintType), 7)
}

// A field this version does not define is outside the signed hash, so the announcement still verifies
// with that field present.
func TestSignedValidatorAddrAnnouncement_DropsUnknownFieldOnDecode(t *testing.T) {
	rng := utils.TestRng()
	signed := GenSecretKey(rng).Sign(testAnnouncement())
	p := SignedValidatorAddrAnnouncementConv.Encode(signed)
	p.Msg.GetValidatorAddrAnnouncement().ProtoReflect().SetUnknown(unknownField())
	raw := protoutils.Marshal(p)
	// Guards the setup: the wire bytes must differ from the announcement without the unknown field.
	require.NotEqual(t, SignedValidatorAddrAnnouncementConv.Marshal(signed), raw)
	got, err := SignedValidatorAddrAnnouncementConv.Unmarshal(raw)
	require.NoError(t, err)
	require.NoError(t, got.VerifySig())
}

// A Msg variant this version does not define does not decode, so a node refuses a variant added by a
// newer version rather than reading it as something else.
func TestSignedValidatorAddrAnnouncement_RejectsUnknownVariant(t *testing.T) {
	rng := utils.TestRng()
	p := SignedValidatorAddrAnnouncementConv.Encode(GenSecretKey(rng).Sign(testAnnouncement()))
	p.Msg = &pb.Msg{}
	p.Msg.ProtoReflect().SetUnknown(unknownField())
	_, err := SignedValidatorAddrAnnouncementConv.Decode(p)
	require.Error(t, err)
}

// Only the announcement variant is an announcement: a signed message of another variant is refused.
func TestSignedValidatorAddrAnnouncement_RejectsOtherVariant(t *testing.T) {
	rng := utils.TestRng()
	p := SignedValidatorAddrAnnouncementConv.Encode(GenSecretKey(rng).Sign(testAnnouncement()))
	p.Msg = MsgConv.Encode(Challenge{})
	_, err := SignedValidatorAddrAnnouncementConv.Decode(p)
	require.Error(t, err)
}

// The largest known fields fit their bounds.
func TestSignedValidatorAddrAnnouncement_AcceptsLargestKnownFields(t *testing.T) {
	rng := utils.TestRng()
	msg := testAnnouncement()
	msg.NodeKey = strings.Repeat("k", 128)
	msg.HostPort = strings.Repeat("h", 260)
	signed := GenSecretKey(rng).Sign(msg)
	got, err := SignedValidatorAddrAnnouncementConv.Unmarshal(SignedValidatorAddrAnnouncementConv.Marshal(signed))
	require.NoError(t, err)
	require.NoError(t, got.VerifySig())
}
