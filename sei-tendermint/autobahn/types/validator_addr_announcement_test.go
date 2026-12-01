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

func TestValidatorAddrMsgConv_RoundTripsHelloAndAnnouncement(t *testing.T) {
	rng := utils.TestRng()
	for range 10 {
		epoch := EpochIndex(rng.Uint64())
		require.NoError(t, ValidatorAddrMsgConv.Test(ValidatorAddrMsg{Epoch: epoch}))
		require.NoError(t, ValidatorAddrMsgConv.Test(ValidatorAddrMsg{
			Epoch:        epoch,
			Announcement: utils.Some(GenSecretKey(rng).SignValidatorAddr(testAnnouncement())),
		}))
	}
}

func TestValidatorAddrMsgConv_RejectsMissingEpoch(t *testing.T) {
	_, err := ValidatorAddrMsgConv.Decode(&pb.ValidatorAddrMsg{})
	require.Error(t, err)
}

func TestValidatorAddrMsgConv_RejectsUndecodableAnnouncement(t *testing.T) {
	_, err := ValidatorAddrMsgConv.Decode(&pb.ValidatorAddrMsg{
		Epoch:        new(uint64(0)),
		Announcement: &pb.SignedValidatorAddrAnnouncement{},
	})
	require.Error(t, err)
}

func TestSignedValidatorAddrAnnouncement_VerifiesAfterRoundTrip(t *testing.T) {
	rng := utils.TestRng()
	key := GenSecretKey(rng)
	signed := key.SignValidatorAddr(testAnnouncement())
	got, err := SignedValidatorAddrAnnouncementConv.Unmarshal(SignedValidatorAddrAnnouncementConv.Marshal(signed))
	require.NoError(t, err)
	require.Equal(t, key.Public(), got.Key())
	require.NoError(t, got.VerifySig())
}

func TestSignedValidatorAddrAnnouncement_RejectsChangedVersion(t *testing.T) {
	rng := utils.TestRng()
	signed := GenSecretKey(rng).SignValidatorAddr(testAnnouncement())
	p := SignedValidatorAddrAnnouncementConv.Encode(signed)
	changed := testAnnouncement()
	changed.Version = 8
	p.Payload = ValidatorAddrAnnouncementConv.Marshal(changed)
	got, err := SignedValidatorAddrAnnouncementConv.Decode(p)
	require.NoError(t, err)
	require.Error(t, got.VerifySig())
}

// payloadWithUnknownField encodes msg and appends a field number that no version of this code defines.
func payloadWithUnknownField(msg ValidatorAddrAnnouncement) []byte {
	payload := ValidatorAddrAnnouncementConv.Marshal(msg)
	payload = protowire.AppendTag(payload, 99, protowire.VarintType)
	return protowire.AppendVarint(payload, 7)
}

func TestSignedValidatorAddrAnnouncement_VerifiesAndRelaysUnknownPayloadFields(t *testing.T) {
	rng := utils.TestRng()
	key := GenSecretKey(rng)
	msg := testAnnouncement()
	payload := payloadWithUnknownField(msg)
	raw := &pb.SignedValidatorAddrAnnouncement{
		Payload: payload,
		Sig:     SignatureConv.Encode(key.signValidatorAddrPayload(payload)),
	}
	got, err := SignedValidatorAddrAnnouncementConv.Decode(raw)
	require.NoError(t, err)
	require.NoError(t, got.VerifySig())
	require.Equal(t, key.Public(), got.Key())
	require.Equal(t, msg, got.Msg())
	require.Equal(t, payload, SignedValidatorAddrAnnouncementConv.Encode(got).Payload)
}

func TestSignedValidatorAddrAnnouncement_RejectsChangedPayloadBytes(t *testing.T) {
	rng := utils.TestRng()
	signed := GenSecretKey(rng).SignValidatorAddr(testAnnouncement())
	p := SignedValidatorAddrAnnouncementConv.Encode(signed)
	p.Payload = payloadWithUnknownField(testAnnouncement())
	got, err := SignedValidatorAddrAnnouncementConv.Decode(p)
	require.NoError(t, err)
	require.Error(t, got.VerifySig())
}

// An unknown field counts toward the payload bound, so the payload can exceed it while every known field
// is within its own bound.
func TestSignedValidatorAddrAnnouncement_RejectsOversizedPayload(t *testing.T) {
	rng := utils.TestRng()
	key := GenSecretKey(rng)
	payload := protowire.AppendTag(ValidatorAddrAnnouncementConv.Marshal(testAnnouncement()), 99, protowire.BytesType)
	payload = protowire.AppendBytes(payload, make([]byte, 512))
	raw := &pb.SignedValidatorAddrAnnouncement{
		Payload: payload,
		Sig:     SignatureConv.Encode(key.signValidatorAddrPayload(payload)),
	}
	_, err := protoutils.Unmarshal[*pb.SignedValidatorAddrAnnouncement](protoutils.Marshal(raw))
	require.Error(t, err)
}

// The largest known fields fit the payload bound with room to spare.
func TestSignedValidatorAddrAnnouncement_AcceptsLargestKnownFields(t *testing.T) {
	rng := utils.TestRng()
	msg := testAnnouncement()
	msg.NodeKey = strings.Repeat("k", 128)
	msg.HostPort = strings.Repeat("h", 260)
	signed := GenSecretKey(rng).SignValidatorAddr(msg)
	got, err := SignedValidatorAddrAnnouncementConv.Unmarshal(SignedValidatorAddrAnnouncementConv.Marshal(signed))
	require.NoError(t, err)
	require.NoError(t, got.VerifySig())
}
