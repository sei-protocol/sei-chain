package types

import (
	"fmt"
	"math"

	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/tcp"
)

// ValidatorAddr is the address a validator dials: the node key it dials with and the host and port it listens on.
type ValidatorAddr struct {
	NodeKey  NodePublicKey
	HostPort tcp.HostPort
}

// ValidatorAddrAnnouncement is a validator's advertisement of where it can be dialed.
type ValidatorAddrAnnouncement struct {
	Version uint64
	ValidatorAddr
}

// SignedValidatorAddrAnnouncement is a ValidatorAddrAnnouncement signed by the validator that made it.
type SignedValidatorAddrAnnouncement = Signed[ValidatorAddrAnnouncement]

// VerifyValidatorAddrAnnouncement checks that ann is signed by a member of epoch.
func VerifyValidatorAddrAnnouncement(epoch *Epoch, ann *SignedValidatorAddrAnnouncement) error {
	if !epoch.Committee().HasReplica(ann.Key()) {
		return fmt.Errorf("signer is not a member of epoch %v", epoch.EpochIndex())
	}
	return ann.VerifySig()
}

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
}

// ValidatorAddrAnnouncementConv is a protobuf converter for ValidatorAddrAnnouncement.
var ValidatorAddrAnnouncementConv = protoutils.Conv[ValidatorAddrAnnouncement, *pb.ValidatorAddrAnnouncement]{
	Encode: func(m ValidatorAddrAnnouncement) *pb.ValidatorAddrAnnouncement {
		return &pb.ValidatorAddrAnnouncement{
			Version:  new(m.Version),
			NodeKey:  m.NodeKey.Bytes(),
			HostPort: hostPortConv.Encode(m.HostPort),
		}
	},
	Decode: func(m *pb.ValidatorAddrAnnouncement) (ValidatorAddrAnnouncement, error) {
		if m.Version == nil {
			return ValidatorAddrAnnouncement{}, fmt.Errorf("version: missing")
		}
		key, err := ed25519.PublicKeyFromBytes(m.NodeKey)
		if err != nil {
			return ValidatorAddrAnnouncement{}, fmt.Errorf("node_key: %w", err)
		}
		hostPort, err := hostPortConv.DecodeReq(m.HostPort)
		if err != nil {
			return ValidatorAddrAnnouncement{}, fmt.Errorf("host_port: %w", err)
		}
		return ValidatorAddrAnnouncement{
			Version:       *m.Version,
			ValidatorAddr: ValidatorAddr{NodeKey: NodePublicKey(key), HostPort: hostPort},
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
