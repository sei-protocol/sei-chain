package types

import (
	"fmt"

	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// ValidatorAddrAnnouncement is a validator's advertisement of where it can be dialed.
type ValidatorAddrAnnouncement struct {
	Version  uint64
	NodeKey  string
	HostPort string
}

// SignedValidatorAddrAnnouncement is a ValidatorAddrAnnouncement with the signature of the validator that made it.
type SignedValidatorAddrAnnouncement = Signed[ValidatorAddrAnnouncement]

// ValidatorAddrAnnouncementConv is a protobuf converter for ValidatorAddrAnnouncement.
var ValidatorAddrAnnouncementConv = protoutils.Conv[ValidatorAddrAnnouncement, *pb.ValidatorAddrAnnouncement]{
	Encode: func(m ValidatorAddrAnnouncement) *pb.ValidatorAddrAnnouncement {
		return &pb.ValidatorAddrAnnouncement{
			Version:  new(m.Version),
			NodeKey:  new(m.NodeKey),
			HostPort: new(m.HostPort),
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
		return ValidatorAddrAnnouncement{
			Version:  *m.Version,
			NodeKey:  *m.NodeKey,
			HostPort: *m.HostPort,
		}, nil
	},
}

// SignedValidatorAddrAnnouncementConv is a protobuf converter for SignedValidatorAddrAnnouncement.
var SignedValidatorAddrAnnouncementConv = protoutils.Conv[*SignedValidatorAddrAnnouncement, *pb.SignedValidatorAddrAnnouncement]{
	Encode: func(m *SignedValidatorAddrAnnouncement) *pb.SignedValidatorAddrAnnouncement {
		return &pb.SignedValidatorAddrAnnouncement{
			Msg: ValidatorAddrAnnouncementConv.Encode(m.Msg()),
			Sig: SignatureConv.Encode(m.Sig()),
		}
	},
	Decode: func(m *pb.SignedValidatorAddrAnnouncement) (*SignedValidatorAddrAnnouncement, error) {
		msg, err := ValidatorAddrAnnouncementConv.DecodeReq(m.Msg)
		if err != nil {
			return nil, fmt.Errorf("msg: %w", err)
		}
		sig, err := SignatureConv.DecodeReq(m.Sig)
		if err != nil {
			return nil, fmt.Errorf("sig: %w", err)
		}
		return newSigned(msg, sig), nil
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
