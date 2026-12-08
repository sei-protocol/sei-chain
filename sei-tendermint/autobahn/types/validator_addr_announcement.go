package types

import (
	"fmt"
	"math"

	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/tcp"
)

// ValidatorAddrAnnouncement is a validator's advertisement of where it can be dialed.
type ValidatorAddrAnnouncement struct {
	Version  uint64
	HostPort tcp.HostPort
	NodeKey  NodePublicKey
}

// VerifyValidatorAddrAnnouncement checks the validator signature and epoch membership.
func VerifyValidatorAddrAnnouncement(epoch *Epoch, ann *Signed[ValidatorAddrAnnouncement]) error {
	if !epoch.Committee().HasReplica(ann.Key()) {
		return fmt.Errorf("signer is not a member of epoch %v", epoch.EpochIndex())
	}
	return ann.VerifySig()
}

// maxHostnameLen is the longest DNS name, in bytes, a HostPort may carry.
const maxHostnameLen = 253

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
		if len(hp.Hostname) > maxHostnameLen {
			return tcp.HostPort{}, fmt.Errorf("hostname: %d bytes exceeds %d", len(hp.Hostname), maxHostnameLen)
		}
		if hp.Port == 0 {
			return tcp.HostPort{}, fmt.Errorf("port: zero")
		}
		return hp, nil
	},
}

// ValidatorAddrAnnouncementConv is a protobuf converter for ValidatorAddrAnnouncement.
var ValidatorAddrAnnouncementConv = protoutils.Conv[ValidatorAddrAnnouncement, *pb.ValidatorAddrAnnouncement]{
	Encode: func(m ValidatorAddrAnnouncement) *pb.ValidatorAddrAnnouncement {
		return &pb.ValidatorAddrAnnouncement{
			Version:  new(m.Version),
			NodeKey:  NodePublicKeyConv.Encode(m.NodeKey),
			HostPort: hostPortConv.Encode(m.HostPort),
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
		hostPort, err := hostPortConv.DecodeReq(m.HostPort)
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
