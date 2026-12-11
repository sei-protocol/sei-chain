package types

import (
	"encoding"
	"errors"
	"fmt"
	"strings"

	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/hashable"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

var autobahnTag = utils.OrPanic1(ed25519.NewTag("sei_giga_autobahn"))

// Msg is a message signable by a validator key.
//
// A receiver checks a signed message cheapest first. It runs the checks that need no signature,
// such as the Verify method of the message, before Signed.VerifySig, which checks the chain ID and
// the signature. Signature checks run outside any lock where possible.
type Msg interface {
	asMsg() *pb.Msg
	msgChainID() ChainID
}

func (m ValidatorAddrAnnouncement) asMsg() *pb.Msg {
	return &pb.Msg{T: &pb.Msg_ValidatorAddrAnnouncement{ValidatorAddrAnnouncement: ValidatorAddrAnnouncementConv.Encode(m)}}
}

func (m ValidatorAddrAnnouncement) msgChainID() ChainID { return m.ChainID }

func (m Challenge) asMsg() *pb.Msg {
	return &pb.Msg{T: &pb.Msg_Challenge{Challenge: ChallengeConv.Encode(m)}}
}

func (m Challenge) msgChainID() ChainID { return m.ChainID }

func (m *LaneProposal) asMsg() *pb.Msg {
	return &pb.Msg{T: &pb.Msg_LaneProposalV2{LaneProposalV2: LaneProposalConv.Encode(m)}}
}

func (m *LaneProposal) msgChainID() ChainID { return m.block.header.chainID }

func (m *LaneVote) asMsg() *pb.Msg {
	return &pb.Msg{T: &pb.Msg_LaneVoteV3{LaneVoteV3: LaneVoteConv.Encode(m)}}
}

func (m *LaneVote) msgChainID() ChainID { return m.header.chainID }

func (m *AppVote) asMsg() *pb.Msg {
	return &pb.Msg{T: &pb.Msg_AppVote{AppVote: AppVoteConv.Encode(m)}}
}

func (m *AppVote) msgChainID() ChainID { return m.proposal.chainID }

func (m *Proposal) asMsg() *pb.Msg {
	return &pb.Msg{T: &pb.Msg_Proposal{Proposal: ProposalConv.Encode(m)}}
}

func (m *Proposal) msgChainID() ChainID { return m.header.chainID }

func (m *PrepareVote) asMsg() *pb.Msg {
	return &pb.Msg{T: &pb.Msg_PrepareVoteV2{PrepareVoteV2: PrepareVoteConv.Encode(m)}}
}

func (m *PrepareVote) msgChainID() ChainID { return m.header.chainID }

func (m *CommitVote) asMsg() *pb.Msg {
	return &pb.Msg{T: &pb.Msg_CommitVoteV2{CommitVoteV2: CommitVoteConv.Encode(m)}}
}

func (m *CommitVote) msgChainID() ChainID { return m.header.chainID }

func (m *TimeoutVote) asMsg() *pb.Msg {
	return &pb.Msg{T: &pb.Msg_TimeoutVote{TimeoutVote: TimeoutVoteConv.Encode(m)}}
}

func (m *TimeoutVote) msgChainID() ChainID { return m.chainID }

// Hash is the hash of a message.
type Hash[T Msg] hashable.Hash[*pb.Msg]

// Hashed is a message with its hash.
type Hashed[T Msg] struct {
	utils.ReadOnly
	msg  T
	hash Hash[T]
}

// Msg returns the message.
func (m *Hashed[T]) Msg() T { return m.msg }

// Hash returns the hash.
func (m *Hashed[T]) Hash() Hash[T] { return m.hash }

// NewHashed creates a new Hashed message.
func NewHashed[T Msg](msg T) *Hashed[T] {
	return &Hashed[T]{
		msg:  msg,
		hash: Hash[T](hashable.ToHash(msg.asMsg())),
	}
}

// SecretKey is the secret key of the validator.
type SecretKey struct{ key ed25519.SecretKey }

// SecretKeyFromED25519 constructs a SecretKey from an ed25519.SecretKey.
func SecretKeyFromED25519(key ed25519.SecretKey) SecretKey {
	return SecretKey{key: key}
}

// Public returns the public key corresponding to the secret key.
func (k SecretKey) Public() PublicKey {
	return PublicKey{key: k.key.Public()}
}

// PublicKey is the public key of the validator.
// nolint:recvcheck
type PublicKey struct {
	utils.ReadOnly
	key ed25519.PublicKey
}

// Compare implements Comparable.
func (k PublicKey) Compare(other PublicKey) int { return k.key.Compare(other.key) }

// Bytes converts the public key to bytes.
func (k PublicKey) Bytes() []byte { return k.key.Bytes() }

// ED25519 returns the underlying Ed25519 public key.
func (k PublicKey) ED25519() ed25519.PublicKey { return k.key }

// PublicKeyFromBytes constructs a public key from bytes.
func PublicKeyFromBytes(b []byte) (PublicKey, error) {
	k, err := ed25519.PublicKeyFromBytes(b)
	if err != nil {
		return PublicKey{}, err
	}
	return PublicKey{key: k}, nil
}

// String returns a string representation.
func (k PublicKey) String() string { return "validator:" + k.key.String() }

// PublicKeyFromString constructs a public key from a string representation.
func PublicKeyFromString(s string) (PublicKey, error) {
	s2 := strings.TrimPrefix(s, "validator:")
	if s == s2 {
		return PublicKey{}, errors.New("bad prefix")
	}
	k, err := ed25519.PublicKeyFromString(s2)
	if err != nil {
		return PublicKey{}, err
	}
	return PublicKey{key: k}, nil
}

// GoString returns a strings representation.
func (k PublicKey) GoString() string { return k.String() }

// MarshalText implements the encoding.TextMarshaler interface.
func (k PublicKey) MarshalText() ([]byte, error) {
	return []byte(k.String()), nil
}

// UnmarshalText implements the encoding.TextUnmarshaler interface.
func (k *PublicKey) UnmarshalText(b []byte) error {
	x, err := PublicKeyFromString(string(b))
	if err != nil {
		return err
	}
	*k = x
	return nil
}

var _ encoding.TextMarshaler = PublicKey{}
var _ encoding.TextUnmarshaler = (*PublicKey)(nil)

// String returns a log-safe representation of the secret key.
func (k SecretKey) String() string {
	return fmt.Sprintf("<secret of %s>", k.Public().String())
}

// GoString returns a log-safe representation of the secret key.
func (k SecretKey) GoString() string { return k.String() }

// Sign signs a message.
func (k SecretKey) Sign[T Msg](msg T) *Signed[T] {
	hMsg := NewHashed(msg)
	return &Signed[T]{
		hashed: hMsg,
		sig: &Signature{
			key: k.Public(),
			sig: k.key.SignWithTag(autobahnTag, hMsg.hash[:]),
		},
	}
}

// Signature represents a signature on a validator's message.
type Signature struct {
	utils.ReadOnly
	key PublicKey
	sig ed25519.Signature
}

// Signed is a hashed message with its signature.
type Signed[T Msg] struct {
	utils.ReadOnly
	hashed *Hashed[T]
	sig    *Signature
}

// Msg returns the message.
func (m *Signed[T]) Msg() T { return m.hashed.msg }

// Hash returns the hash of the message.
func (m *Signed[T]) Hash() Hash[T] { return m.hashed.hash }

// Key returns the key whish signed the message.
func (m *Signed[T]) Key() PublicKey { return m.sig.key }

// VerifySig checks that the message names chainID and verifies the cryptographic signature.
func (m *Signed[T]) VerifySig(chainID ChainID) error {
	if err := m.Msg().msgChainID().Verify(chainID); err != nil {
		return err
	}
	return m.sig.key.key.VerifyWithTag(autobahnTag, m.hashed.hash[:], m.sig.sig)
}

// verifyQC verifies each signature of sigs on the message with VerifySig(chainID), and checks that
// the signers form a quorum of c.
func (m *Hashed[T]) verifyQC(chainID ChainID, c *Committee, quorumWeight uint64, sigs []*Signature) error {
	done := map[PublicKey]struct{}{}
	weight := uint64(0)
	for _, sig := range sigs {
		if _, ok := done[sig.key]; ok {
			return fmt.Errorf("duplicate signature from %q", sig.key)
		}
		done[sig.key] = struct{}{}
		weight += c.Weight(sig.key)
		sm := &Signed[T]{hashed: m, sig: sig}
		if !c.HasReplica(sm.Key()) {
			return fmt.Errorf("%q is not a replica", sm.Key())
		}
		if err := sm.VerifySig(chainID); err != nil {
			return err
		}
	}
	if weight < quorumWeight {
		return fmt.Errorf("not enough signatures weight: got %d, want >= %d", weight, quorumWeight)
	}
	return nil
}

// PublicKeyConv is a protobuf converter for PublicKey.
var PublicKeyConv = protoutils.Conv[PublicKey, *pb.PublicKey]{
	Encode: func(k PublicKey) *pb.PublicKey {
		return &pb.PublicKey{
			Ed25519: k.Bytes(),
		}
	},
	Decode: func(p *pb.PublicKey) (PublicKey, error) {
		key, err := PublicKeyFromBytes(p.Ed25519)
		if err != nil {
			return PublicKey{}, err
		}
		return key, nil
	},
}

// SignatureConv is a protobuf converter for Signature.
var SignatureConv = protoutils.Conv[*Signature, *pb.Signature]{
	Encode: func(s *Signature) *pb.Signature {
		return &pb.Signature{
			Key: PublicKeyConv.Encode(s.key),
			Sig: s.sig.Bytes(),
		}
	},
	Decode: func(p *pb.Signature) (*Signature, error) {
		key, err := PublicKeyConv.DecodeReq(p.Key)
		if err != nil {
			return nil, fmt.Errorf("key: %w", err)
		}
		sig, err := ed25519.SignatureFromBytes(p.Sig)
		if err != nil {
			return nil, fmt.Errorf("sig: %w", err)
		}
		return &Signature{key: key, sig: sig}, nil
	},
}

// MsgConv is a protobuf converter for Msg.
var MsgConv = protoutils.Conv[Msg, *pb.Msg]{
	Encode: func(m Msg) *pb.Msg {
		return m.asMsg()
	},
	Decode: func(m *pb.Msg) (Msg, error) {
		if m.T == nil {
			return nil, errors.New("empty")
		}
		switch t := m.T.(type) {
		case *pb.Msg_LaneProposalV2:
			return LaneProposalConv.DecodeReq(t.LaneProposalV2)
		case *pb.Msg_LaneVoteV3:
			return LaneVoteConv.DecodeReq(t.LaneVoteV3)
		case *pb.Msg_Proposal:
			return ProposalConv.DecodeReq(t.Proposal)
		case *pb.Msg_PrepareVoteV2:
			return PrepareVoteConv.DecodeReq(t.PrepareVoteV2)
		case *pb.Msg_CommitVoteV2:
			return CommitVoteConv.DecodeReq(t.CommitVoteV2)
		case *pb.Msg_TimeoutVote:
			return TimeoutVoteConv.DecodeReq(t.TimeoutVote)
		case *pb.Msg_AppVote:
			return AppVoteConv.DecodeReq(t.AppVote)
		case *pb.Msg_Challenge:
			return ChallengeConv.DecodeReq(t.Challenge)
		case *pb.Msg_ValidatorAddrAnnouncement:
			return ValidatorAddrAnnouncementConv.DecodeReq(t.ValidatorAddrAnnouncement)
		default:
			return nil, fmt.Errorf("unknown Msg type: %T", t)
		}
	},
}

// AsMsg casts a hashed message to Hashed[Msg].
func (m *Hashed[T]) AsMsg() *Hashed[Msg] {
	return &Hashed[Msg]{msg: m.msg, hash: Hash[Msg](hashable.Hash[*pb.Msg](m.hash))}
}

// AsMsg casts a signed message to Signed[Msg].
func (m *Signed[T]) AsMsg() *Signed[Msg] {
	return &Signed[Msg]{hashed: m.hashed.AsMsg(), sig: m.sig}
}

// HashedCast PANICS if msg.Msg() is not of type T.
func HashedCastOrPanic[T Msg](msg *Hashed[Msg]) *Hashed[T] {
	return &Hashed[T]{msg: msg.msg.(T), hash: Hash[T](hashable.Hash[*pb.Msg](msg.hash))}
}

// SignedCast PANICS if msg.Msg() is not of type T.
func SignedCastOrPanic[T Msg](msg *Signed[Msg]) *Signed[T] {
	return &Signed[T]{hashed: HashedCastOrPanic[T](msg.hashed), sig: msg.sig}
}

func newSigned[T Msg](msg T, sig *Signature) *Signed[T] {
	return &Signed[T]{hashed: NewHashed(msg), sig: sig}
}

// SignedLaneProposalConv is a protobuf converter for Signed[LaneProposal].
var SignedLaneProposalConv = protoutils.Conv[*Signed[*LaneProposal], *pb.SignedLaneBlock]{
	Encode: func(m *Signed[*LaneProposal]) *pb.SignedLaneBlock {
		return &pb.SignedLaneBlock{
			Msg: LaneProposalConv.Encode(m.Msg()),
			Sig: SignatureConv.Encode(m.sig),
		}
	},
	Decode: func(m *pb.SignedLaneBlock) (*Signed[*LaneProposal], error) {
		msg, err := LaneProposalConv.DecodeReq(m.Msg)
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

// SignedLaneVoteConv is a protobuf converter for Signed[LaneVote].
var SignedLaneVoteConv = protoutils.Conv[*Signed[*LaneVote], *pb.SignedLaneVote]{
	Encode: func(m *Signed[*LaneVote]) *pb.SignedLaneVote {
		return &pb.SignedLaneVote{
			Msg: LaneVoteConv.Encode(m.Msg()),
			Sig: SignatureConv.Encode(m.sig),
		}
	},
	Decode: func(m *pb.SignedLaneVote) (*Signed[*LaneVote], error) {
		msg, err := LaneVoteConv.DecodeReq(m.Msg)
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

// SignedProposalConv is a protobuf converter for Signed[Proposal].
var SignedProposalConv = protoutils.Conv[*Signed[*Proposal], *pb.SignedProposal]{
	Encode: func(m *Signed[*Proposal]) *pb.SignedProposal {
		return &pb.SignedProposal{
			Msg: ProposalConv.Encode(m.Msg()),
			Sig: SignatureConv.Encode(m.sig),
		}
	},
	Decode: func(m *pb.SignedProposal) (*Signed[*Proposal], error) {
		msg, err := ProposalConv.DecodeReq(m.Msg)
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

// SignedPrepareVoteConv is a protobuf converter for Signed[PrepareVote].
var SignedPrepareVoteConv = protoutils.Conv[*Signed[*PrepareVote], *pb.SignedPrepareVote]{
	Encode: func(m *Signed[*PrepareVote]) *pb.SignedPrepareVote {
		return &pb.SignedPrepareVote{
			Msg: PrepareVoteConv.Encode(m.Msg()),
			Sig: SignatureConv.Encode(m.sig),
		}
	},
	Decode: func(m *pb.SignedPrepareVote) (*Signed[*PrepareVote], error) {
		msg, err := PrepareVoteConv.DecodeReq(m.Msg)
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

// SignedCommitVoteConv is a protobuf converter for Signed[CommitVote].
var SignedCommitVoteConv = protoutils.Conv[*Signed[*CommitVote], *pb.SignedCommitVote]{
	Encode: func(m *Signed[*CommitVote]) *pb.SignedCommitVote {
		return &pb.SignedCommitVote{
			Msg: CommitVoteConv.Encode(m.Msg()),
			Sig: SignatureConv.Encode(m.sig),
		}
	},
	Decode: func(m *pb.SignedCommitVote) (*Signed[*CommitVote], error) {
		msg, err := CommitVoteConv.DecodeReq(m.Msg)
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

// SignedTimeoutVoteConv is a protobuf converter for Signed[TimeoutVote].
var SignedTimeoutVoteConv = protoutils.Conv[*Signed[*TimeoutVote], *pb.SignedTimeoutVote]{
	Encode: func(m *Signed[*TimeoutVote]) *pb.SignedTimeoutVote {
		return &pb.SignedTimeoutVote{
			Msg: TimeoutVoteConv.Encode(m.Msg()),
			Sig: SignatureConv.Encode(m.sig),
		}
	},
	Decode: func(m *pb.SignedTimeoutVote) (*Signed[*TimeoutVote], error) {
		msg, err := TimeoutVoteConv.DecodeReq(m.Msg)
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

// SignedAppVoteConv is a protobuf converter for Signed[AppVote].
var SignedAppVoteConv = protoutils.Conv[*Signed[*AppVote], *pb.SignedAppVote]{
	Encode: func(m *Signed[*AppVote]) *pb.SignedAppVote {
		return &pb.SignedAppVote{
			Msg: AppVoteConv.Encode(m.Msg()),
			Sig: SignatureConv.Encode(m.sig),
		}
	},
	Decode: func(m *pb.SignedAppVote) (*Signed[*AppVote], error) {
		msg, err := AppVoteConv.DecodeReq(m.Msg)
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
