package types

import (
	"crypto/sha256"
	"fmt"

	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// ValidatorAddrAnnouncement is a validator's signed advertisement of where it can be dialed.
type ValidatorAddrAnnouncement struct {
	Version   uint64
	NodeKey   string
	HostPort  string
	Endpoints []ValidatorEndpoint
}

// ValidatorEndpoint is a named endpoint a validator advertises alongside its dial address.
type ValidatorEndpoint struct {
	Name     string
	HostPort string
}

// ValidatorEndpointConv is a protobuf converter for ValidatorEndpoint.
var ValidatorEndpointConv = protoutils.Conv[ValidatorEndpoint, *pb.ValidatorEndpoint]{
	Encode: func(m ValidatorEndpoint) *pb.ValidatorEndpoint {
		return &pb.ValidatorEndpoint{
			Name:     new(m.Name),
			HostPort: new(m.HostPort),
		}
	},
	Decode: func(m *pb.ValidatorEndpoint) (ValidatorEndpoint, error) {
		if m.Name == nil {
			return ValidatorEndpoint{}, fmt.Errorf("name: missing")
		}
		if m.HostPort == nil {
			return ValidatorEndpoint{}, fmt.Errorf("host_port: missing")
		}
		return ValidatorEndpoint{Name: *m.Name, HostPort: *m.HostPort}, nil
	},
}

// validatorAddrTag domain-separates announcement signatures from the signatures on Msg.
var validatorAddrTag = utils.OrPanic1(ed25519.NewTag("sei_giga_validator_addr"))

// SignedValidatorAddrAnnouncement is an announcement with the signature of the validator that made it.
// The signature covers the payload bytes as they were signed, so an announcement is relayed byte for byte.
type SignedValidatorAddrAnnouncement struct {
	utils.ReadOnly
	msg     ValidatorAddrAnnouncement
	payload []byte
	sig     *Signature
}

// Msg returns the announcement.
func (m *SignedValidatorAddrAnnouncement) Msg() ValidatorAddrAnnouncement { return m.msg }

// Sig returns the signature of the announcement.
func (m *SignedValidatorAddrAnnouncement) Sig() *Signature { return m.sig }

// Key returns the key that signed the announcement.
func (m *SignedValidatorAddrAnnouncement) Key() PublicKey { return m.sig.key }

// VerifySig verifies the signature over the payload bytes.
func (m *SignedValidatorAddrAnnouncement) VerifySig() error {
	hash := sha256.Sum256(m.payload)
	return m.sig.key.key.VerifyWithTag(validatorAddrTag, hash[:], m.sig.sig)
}

// SignValidatorAddr signs an announcement.
func (k SecretKey) SignValidatorAddr(msg ValidatorAddrAnnouncement) *SignedValidatorAddrAnnouncement {
	payload := ValidatorAddrAnnouncementConv.Marshal(msg)
	return &SignedValidatorAddrAnnouncement{msg: msg, payload: payload, sig: k.signValidatorAddrPayload(payload)}
}

// signValidatorAddrPayload signs payload, the encoded announcement, with the validator tag.
func (k SecretKey) signValidatorAddrPayload(payload []byte) *Signature {
	hash := sha256.Sum256(payload)
	return &Signature{key: k.Public(), sig: k.key.SignWithTag(validatorAddrTag, hash[:])}
}

// newSignedValidatorAddr pairs payload with sig after decoding payload into the announcement.
func newSignedValidatorAddr(payload []byte, sig *Signature) (*SignedValidatorAddrAnnouncement, error) {
	msg, err := ValidatorAddrAnnouncementConv.Unmarshal(payload)
	if err != nil {
		return nil, fmt.Errorf("payload: %w", err)
	}
	return &SignedValidatorAddrAnnouncement{msg: msg, payload: payload, sig: sig}, nil
}

// ValidatorAddrAnnouncementConv is a protobuf converter for ValidatorAddrAnnouncement.
var ValidatorAddrAnnouncementConv = protoutils.Conv[ValidatorAddrAnnouncement, *pb.ValidatorAddrAnnouncement]{
	Encode: func(m ValidatorAddrAnnouncement) *pb.ValidatorAddrAnnouncement {
		return &pb.ValidatorAddrAnnouncement{
			Version:   new(m.Version),
			NodeKey:   new(m.NodeKey),
			HostPort:  new(m.HostPort),
			Endpoints: ValidatorEndpointConv.EncodeSlice(m.Endpoints),
		}
	},
	Decode: func(m *pb.ValidatorAddrAnnouncement) (ValidatorAddrAnnouncement, error) {
		if m.Version == nil {
			return ValidatorAddrAnnouncement{}, fmt.Errorf("version: missing")
		}
		if m.NodeKey == nil {
			return ValidatorAddrAnnouncement{}, fmt.Errorf("node_key: missing")
		}
		if m.HostPort == nil {
			return ValidatorAddrAnnouncement{}, fmt.Errorf("host_port: missing")
		}
		endpoints, err := ValidatorEndpointConv.DecodeSlice(m.Endpoints)
		if err != nil {
			return ValidatorAddrAnnouncement{}, fmt.Errorf("endpoints: %w", err)
		}
		return ValidatorAddrAnnouncement{
			Version:   *m.Version,
			NodeKey:   *m.NodeKey,
			HostPort:  *m.HostPort,
			Endpoints: endpoints,
		}, nil
	},
}

// SignedValidatorAddrAnnouncementConv is a protobuf converter for SignedValidatorAddrAnnouncement.
var SignedValidatorAddrAnnouncementConv = protoutils.Conv[*SignedValidatorAddrAnnouncement, *pb.SignedValidatorAddrAnnouncement]{
	Encode: func(m *SignedValidatorAddrAnnouncement) *pb.SignedValidatorAddrAnnouncement {
		return &pb.SignedValidatorAddrAnnouncement{
			Payload: m.payload,
			Sig:     SignatureConv.Encode(m.sig),
		}
	},
	Decode: func(m *pb.SignedValidatorAddrAnnouncement) (*SignedValidatorAddrAnnouncement, error) {
		if len(m.Payload) == 0 {
			return nil, fmt.Errorf("payload: missing")
		}
		sig, err := SignatureConv.DecodeReq(m.Sig)
		if err != nil {
			return nil, fmt.Errorf("sig: %w", err)
		}
		return newSignedValidatorAddr(m.Payload, sig)
	},
}

// ValidatorAddrMsg is one message on a validator address stream, which carries the announcements
// of the members of one epoch. Announcement is absent only in the hello that opens the stream.
type ValidatorAddrMsg struct {
	Epoch        EpochIndex
	Announcement utils.Option[*SignedValidatorAddrAnnouncement]
}

// ValidatorAddrMsgConv is a protobuf converter for ValidatorAddrMsg.
var ValidatorAddrMsgConv = protoutils.Conv[ValidatorAddrMsg, *pb.ValidatorAddrMsg]{
	Encode: func(m ValidatorAddrMsg) *pb.ValidatorAddrMsg {
		return &pb.ValidatorAddrMsg{
			Epoch:        new(uint64(m.Epoch)),
			Announcement: SignedValidatorAddrAnnouncementConv.EncodeOpt(m.Announcement),
		}
	},
	Decode: func(m *pb.ValidatorAddrMsg) (ValidatorAddrMsg, error) {
		if m.Epoch == nil {
			return ValidatorAddrMsg{}, fmt.Errorf("epoch: missing")
		}
		ann, err := SignedValidatorAddrAnnouncementConv.DecodeOpt(m.Announcement)
		if err != nil {
			return ValidatorAddrMsg{}, fmt.Errorf("announcement: %w", err)
		}
		return ValidatorAddrMsg{Epoch: EpochIndex(*m.Epoch), Announcement: ann}, nil
	},
}
