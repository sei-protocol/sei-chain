package types

import (
	"fmt"

	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"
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
			Msg: MsgConv.Encode(m.Msg()),
			Sig: SignatureConv.Encode(m.Sig()),
		}
	},
	Decode: func(m *pb.SignedValidatorAddrAnnouncement) (*SignedValidatorAddrAnnouncement, error) {
		decoded, err := MsgConv.DecodeReq(m.Msg)
		if err != nil {
			return nil, fmt.Errorf("msg: %w", err)
		}
		msg, ok := decoded.(ValidatorAddrAnnouncement)
		if !ok {
			return nil, fmt.Errorf("msg: got %T, want ValidatorAddrAnnouncement", decoded)
		}
		sig, err := SignatureConv.DecodeReq(m.Sig)
		if err != nil {
			return nil, fmt.Errorf("sig: %w", err)
		}
		return newSigned(msg, sig), nil
	},
}
