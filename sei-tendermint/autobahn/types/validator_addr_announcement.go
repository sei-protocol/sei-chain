package types

import (
	"fmt"

	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/tcp"
)

// ValidatorAddr is a validator's node key and dial address.
type ValidatorAddr struct {
	NodeKey  NodePublicKey
	HostPort tcp.HostPort
}

// ValidatorAddrAnnouncement is a validator's advertisement of where it can be dialed.
type ValidatorAddrAnnouncement struct {
	Version uint64
	ValidatorAddr
}

// ValidatorAddrAnnouncementConv is a protobuf converter for ValidatorAddrAnnouncement.
var ValidatorAddrAnnouncementConv = protoutils.Conv[ValidatorAddrAnnouncement, *pb.ValidatorAddrAnnouncement]{
	Encode: func(m ValidatorAddrAnnouncement) *pb.ValidatorAddrAnnouncement {
		return &pb.ValidatorAddrAnnouncement{
			Version:  new(m.Version),
			NodeKey:  NodePublicKeyConv.Encode(m.NodeKey),
			HostPort: tcp.HostPortConv.Encode(m.HostPort),
		}
	},
	Decode: func(m *pb.ValidatorAddrAnnouncement) (ValidatorAddrAnnouncement, error) {
		if m.Version == nil {
			return ValidatorAddrAnnouncement{}, fmt.Errorf("version: missing")
		}
		key, err := NodePublicKeyConv.DecodeReq(m.NodeKey)
		if err != nil {
			return ValidatorAddrAnnouncement{}, fmt.Errorf("node_key: %w", err)
		}
		hostPort, err := tcp.HostPortConv.DecodeReq(m.HostPort)
		if err != nil {
			return ValidatorAddrAnnouncement{}, fmt.Errorf("host_port: %w", err)
		}
		return ValidatorAddrAnnouncement{
			Version: *m.Version,
			ValidatorAddr: ValidatorAddr{
				NodeKey:  key,
				HostPort: hostPort,
			},
		}, nil
	},
}

// SignedValidatorAddrAnnouncementConv converts validator-signed address announcements.
var SignedValidatorAddrAnnouncementConv = protoutils.Conv[*Signed[ValidatorAddrAnnouncement], *pb.SignedValidatorAddrAnnouncement]{
	Encode: func(m *Signed[ValidatorAddrAnnouncement]) *pb.SignedValidatorAddrAnnouncement {
		return &pb.SignedValidatorAddrAnnouncement{
			Msg: ValidatorAddrAnnouncementConv.Encode(m.Msg()),
			Sig: SignatureConv.Encode(m.sig),
		}
	},
	Decode: func(m *pb.SignedValidatorAddrAnnouncement) (*Signed[ValidatorAddrAnnouncement], error) {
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
