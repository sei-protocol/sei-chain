package types

import (
	"fmt"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

func testAnnouncement(endpoints ...ValidatorEndpoint) ValidatorAddrAnnouncement {
	return ValidatorAddrAnnouncement{
		Version:   7,
		NodeKey:   "node",
		HostPort:  "10.0.0.1:26656",
		Endpoints: endpoints,
	}
}

func TestValidatorAddrAnnouncementConv_RoundTripsEndpointsInOrder(t *testing.T) {
	want := testAnnouncement(
		ValidatorEndpoint{Name: "rpc", HostPort: "10.0.0.1:8545"},
		ValidatorEndpoint{Name: "evm", HostPort: "10.0.0.1:8546"},
		ValidatorEndpoint{Name: "rpc", HostPort: "10.0.0.2:8545"},
	)
	got, err := ValidatorAddrAnnouncementConv.Unmarshal(ValidatorAddrAnnouncementConv.Marshal(want))
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func TestValidatorAddrAnnouncementConv_RoundTripsWithoutEndpoints(t *testing.T) {
	want := testAnnouncement()
	got, err := ValidatorAddrAnnouncementConv.Unmarshal(ValidatorAddrAnnouncementConv.Marshal(want))
	require.NoError(t, err)
	require.Equal(t, want.Version, got.Version)
	require.Equal(t, want.NodeKey, got.NodeKey)
	require.Equal(t, want.HostPort, got.HostPort)
	require.Equal(t, 0, len(got.Endpoints))
}

func TestValidatorAddrAnnouncementConv_EndpointsChangeTheEncoding(t *testing.T) {
	without := ValidatorAddrAnnouncementConv.Marshal(testAnnouncement())
	with := ValidatorAddrAnnouncementConv.Marshal(testAnnouncement(ValidatorEndpoint{Name: "rpc", HostPort: "10.0.0.1:8545"}))
	other := ValidatorAddrAnnouncementConv.Marshal(testAnnouncement(ValidatorEndpoint{Name: "rpc", HostPort: "10.0.0.1:9999"}))
	require.NotEqual(t, string(without), string(with))
	require.NotEqual(t, string(with), string(other))
}

func TestValidatorAddrAnnouncementConv_AcceptsMaxEndpoints(t *testing.T) {
	endpoints := make([]ValidatorEndpoint, 8)
	for i := range endpoints {
		endpoints[i] = ValidatorEndpoint{Name: fmt.Sprint("e", i), HostPort: fmt.Sprint("10.0.0.1:", 9000+i)}
	}
	want := testAnnouncement(endpoints...)
	got, err := ValidatorAddrAnnouncementConv.Unmarshal(ValidatorAddrAnnouncementConv.Marshal(want))
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func TestValidatorAddrAnnouncementConv_RejectsTooManyEndpoints(t *testing.T) {
	endpoints := make([]ValidatorEndpoint, 9)
	for i := range endpoints {
		endpoints[i] = ValidatorEndpoint{Name: "e", HostPort: "10.0.0.1:9000"}
	}
	_, err := ValidatorAddrAnnouncementConv.Unmarshal(ValidatorAddrAnnouncementConv.Marshal(testAnnouncement(endpoints...)))
	require.Error(t, err)
}

func TestValidatorAddrAnnouncementConv_RejectsOversizedEndpointFields(t *testing.T) {
	long := func(n int) string { return string(make([]byte, n)) }
	for name, endpoint := range map[string]ValidatorEndpoint{
		"name":      {Name: long(65), HostPort: "10.0.0.1:9000"},
		"host_port": {Name: "rpc", HostPort: long(261)},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ValidatorAddrAnnouncementConv.Unmarshal(ValidatorAddrAnnouncementConv.Marshal(testAnnouncement(endpoint)))
			require.Error(t, err)
		})
	}
}

func TestValidatorAddrAnnouncementConv_RejectsEndpointMissingFields(t *testing.T) {
	for name, endpoint := range map[string]*pb.ValidatorEndpoint{
		"name":      {HostPort: new("10.0.0.1:9000")},
		"host_port": {Name: new("rpc")},
	} {
		t.Run(name, func(t *testing.T) {
			msg := ValidatorAddrAnnouncementConv.Encode(testAnnouncement())
			msg.Endpoints = []*pb.ValidatorEndpoint{endpoint}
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
			Epoch: epoch,
			Announcement: utils.Some(GenSecretKey(rng).SignValidatorAddr(
				testAnnouncement(ValidatorEndpoint{Name: "rpc", HostPort: "10.0.0.1:8545"}),
			)),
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
	signed := key.SignValidatorAddr(testAnnouncement(ValidatorEndpoint{Name: "rpc", HostPort: "10.0.0.1:8545"}))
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
	msg := testAnnouncement(ValidatorEndpoint{Name: "rpc", HostPort: "10.0.0.1:8545"})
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
	payload = protowire.AppendBytes(payload, make([]byte, 3100))
	raw := &pb.SignedValidatorAddrAnnouncement{
		Payload: payload,
		Sig:     SignatureConv.Encode(key.signValidatorAddrPayload(payload)),
	}
	_, err := protoutils.Unmarshal[*pb.SignedValidatorAddrAnnouncement](protoutils.Marshal(raw))
	require.Error(t, err)
}

func TestSignedValidatorAddrAnnouncement_AcceptsLargestPayload(t *testing.T) {
	rng := utils.TestRng()
	endpoints := make([]ValidatorEndpoint, 8)
	for i := range endpoints {
		endpoints[i] = ValidatorEndpoint{Name: strings.Repeat("n", 64), HostPort: strings.Repeat("h", 260)}
	}
	msg := testAnnouncement(endpoints...)
	msg.NodeKey = strings.Repeat("k", 128)
	msg.HostPort = strings.Repeat("h", 260)
	signed := GenSecretKey(rng).SignValidatorAddr(msg)
	got, err := SignedValidatorAddrAnnouncementConv.Unmarshal(SignedValidatorAddrAnnouncementConv.Marshal(signed))
	require.NoError(t, err)
	require.NoError(t, got.VerifySig())
}
