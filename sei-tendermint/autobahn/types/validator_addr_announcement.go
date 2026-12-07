package types

import (
	"fmt"
	"math"

	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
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

// validatorAddrNodeTag separates node key signatures over announcements from every other signature.
var validatorAddrNodeTag = utils.OrPanic1(ed25519.NewTag("sei_giga_validator_addr_node"))

// SignedValidatorAddrAnnouncement is a ValidatorAddrAnnouncement signed by the validator that made it
// and co-signed by the node key it announces.
type SignedValidatorAddrAnnouncement struct {
	utils.ReadOnly
	signed  *Signed[ValidatorAddrAnnouncement]
	nodeSig ed25519.Signature
}

// SignValidatorAddr signs msg as validator and co-signs it with nodeKey, the node key msg announces.
func (k SecretKey) SignValidatorAddr(msg ValidatorAddrAnnouncement, nodeKey NodeSecretKey) *SignedValidatorAddrAnnouncement {
	signed := k.Sign(msg)
	return &SignedValidatorAddrAnnouncement{
		signed:  signed,
		nodeSig: ed25519.SecretKey(nodeKey).SignWithTag(validatorAddrNodeTag, nodeSigMessage(k.Public(), signed.Hash())),
	}
}

// nodeSigMessage is what the node key signs: the validator the announcement is for, then the announcement.
func nodeSigMessage(validator PublicKey, hash Hash[ValidatorAddrAnnouncement]) []byte {
	return append(validator.Bytes(), hash[:]...)
}

// Msg returns the announcement.
func (m *SignedValidatorAddrAnnouncement) Msg() ValidatorAddrAnnouncement { return m.signed.Msg() }

// Hash returns the hash of the announcement.
func (m *SignedValidatorAddrAnnouncement) Hash() Hash[ValidatorAddrAnnouncement] {
	return m.signed.Hash()
}

// Key returns the validator that signed the announcement.
func (m *SignedValidatorAddrAnnouncement) Key() PublicKey { return m.signed.Key() }

// VerifySig verifies the validator's signature and the node key's co-signature.
func (m *SignedValidatorAddrAnnouncement) VerifySig() error {
	if err := m.signed.VerifySig(); err != nil {
		return fmt.Errorf("validator signature: %w", err)
	}
	if err := ed25519.PublicKey(m.Msg().NodeKey).VerifyWithTag(validatorAddrNodeTag, nodeSigMessage(m.Key(), m.Hash()), m.nodeSig); err != nil {
		return fmt.Errorf("node signature: %w", err)
	}
	return nil
}

// VerifyValidatorAddrAnnouncement checks that ann is signed by a member of epoch and co-signed by the
// node key it announces.
func VerifyValidatorAddrAnnouncement(epoch *Epoch, ann *SignedValidatorAddrAnnouncement) error {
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

// nodeSignatureConv is a protobuf converter for the node key co-signature of an announcement.
var nodeSignatureConv = protoutils.Conv[ed25519.Signature, *pb.NodeSignature]{
	Encode: func(s ed25519.Signature) *pb.NodeSignature {
		return &pb.NodeSignature{Sig: s.Bytes()}
	},
	Decode: func(p *pb.NodeSignature) (ed25519.Signature, error) {
		return ed25519.SignatureFromBytes(p.Sig)
	},
}

// SignedValidatorAddrAnnouncementConv is a protobuf converter for SignedValidatorAddrAnnouncement.
var SignedValidatorAddrAnnouncementConv = protoutils.Conv[*SignedValidatorAddrAnnouncement, *pb.SignedValidatorAddrAnnouncement]{
	Encode: func(m *SignedValidatorAddrAnnouncement) *pb.SignedValidatorAddrAnnouncement {
		return &pb.SignedValidatorAddrAnnouncement{
			Msg:     ValidatorAddrAnnouncementConv.Encode(m.Msg()),
			Sig:     SignatureConv.Encode(m.signed.Sig()),
			NodeSig: nodeSignatureConv.Encode(m.nodeSig),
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
		nodeSig, err := nodeSignatureConv.DecodeReq(m.NodeSig)
		if err != nil {
			return nil, fmt.Errorf("node_sig: %w", err)
		}
		return &SignedValidatorAddrAnnouncement{signed: newSigned(msg, sig), nodeSig: nodeSig}, nil
	},
}
