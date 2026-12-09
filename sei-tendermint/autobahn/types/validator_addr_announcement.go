package types

import (
	"fmt"

	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/tcp"
)

// ValidatorAddrAnnouncement is a validator's advertisement of where it can be dialed.
type ValidatorAddrAnnouncement struct {
<<<<<<< HEAD
	Version  uint64
	HostPort tcp.HostPort
	NodeKey  NodePublicKey
=======
	Version uint64
	ValidatorAddr
}

// SignedValidatorAddrAnnouncement is a ValidatorAddrAnnouncement signed by the validator that made it.
type SignedValidatorAddrAnnouncement = Signed[ValidatorAddrAnnouncement]

// MaxHostnameLen is the longest hostname, in bytes, that a HostPort may carry.
const MaxHostnameLen = 253

var hostPortConv = protoutils.Conv[tcp.HostPort, *pb.HostPort]{
	Encode: func(hp tcp.HostPort) *pb.HostPort {
		return &pb.HostPort{
			Hostname: new(hp.Hostname),
			Port:     new(uint32(hp.Port)),
		}
	},
	Decode: func(p *pb.HostPort) (tcp.HostPort, error) {
		if p.Hostname == nil {
			return tcp.HostPort{}, fmt.Errorf("hostname: missing")
		}
		if p.Port == nil {
			return tcp.HostPort{}, fmt.Errorf("port: missing")
		}
		if *p.Port > math.MaxUint16 {
			return tcp.HostPort{}, fmt.Errorf("port: %d out of range", *p.Port)
		}
		hp := tcp.HostPort{Hostname: *p.Hostname, Port: uint16(*p.Port)}
		if hp.Hostname == "" {
			return tcp.HostPort{}, fmt.Errorf("hostname: empty")
		}
		if len(hp.Hostname) > MaxHostnameLen {
			return tcp.HostPort{}, fmt.Errorf("hostname: %d bytes exceeds %d", len(hp.Hostname), MaxHostnameLen)
		}
		if hp.Port == 0 {
			return tcp.HostPort{}, fmt.Errorf("port: zero")
		}
		return hp, nil
	},
>>>>>>> wen/validator-discovery-main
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
			Version:  *m.Version,
			NodeKey:  key,
			HostPort: hostPort,
		}, nil
	},
}

<<<<<<< HEAD
// SignedValidatorAddrAnnouncementConv converts validator-signed address announcements.
var SignedValidatorAddrAnnouncementConv = protoutils.Conv[*Signed[ValidatorAddrAnnouncement], *pb.SignedValidatorAddrAnnouncement]{
	Encode: func(m *Signed[ValidatorAddrAnnouncement]) *pb.SignedValidatorAddrAnnouncement {
		return &pb.SignedValidatorAddrAnnouncement{
			Msg: ValidatorAddrAnnouncementConv.Encode(m.Msg()),
			Sig: SignatureConv.Encode(m.sig),
=======
// SignedValidatorAddrAnnouncementConv is a protobuf converter for SignedValidatorAddrAnnouncement.
var SignedValidatorAddrAnnouncementConv = protoutils.Conv[*SignedValidatorAddrAnnouncement, *pb.SignedValidatorAddrAnnouncement]{
	Encode: func(m *SignedValidatorAddrAnnouncement) *pb.SignedValidatorAddrAnnouncement {
		return &pb.SignedValidatorAddrAnnouncement{
			Msg: ValidatorAddrAnnouncementConv.Encode(m.Msg()),
			Sig: SignatureConv.Encode(m.Sig()),
>>>>>>> wen/validator-discovery-main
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
