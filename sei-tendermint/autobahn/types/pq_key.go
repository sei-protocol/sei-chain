package types

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"

	"github.com/cloudflare/circl/sign"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/pqsig"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/hashable"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// pqSignKind is SIP-5's AUTH_KIND_VAL_SIGN.
const pqSignKind = 0x05

var (
	// pqAuthPrefix is SIP-5's SIP5_AUTH_PREFIX.
	pqAuthPrefix = append(append([]byte{0x19, 0x00}, make([]byte, 20)...), "SEI_SIP_5_AUTH_V1"...)

	errNotPQSignature = errors.New("not a signature of the committee's PQ scheme")
	errPQSignature    = errors.New("invalid PQ signature")
)

// PQStage names the scheme that validators sign with from an epoch on.
type PQStage struct {
	From   EpochIndex
	Scheme *pqsig.Scheme
}

// PQCommittee is the PQ keys that authenticate the validators and nodes of one chain.
type PQCommittee struct {
	EVMChainID uint64
	// Schedule is in epoch order, starts at epoch 0 and names each scheme once.
	Schedule []PQStage
	// Keys holds, per validator, its encoded public key of each scheduled scheme.
	Keys map[PublicKey][][]byte
	// NodeKeys pins the PQ keys of p2p nodes. A node without a pin may use any key.
	NodeKeys map[NodePublicKey]PQNodeKeyHash
}

type pqCommittee struct {
	evmChainID uint64
	schedule   []PQStage
	keys       map[pqKeyOwner]sign.PublicKey
	nodeKeys   map[NodePublicKey]PQNodeKeyHash
	// epoch is the newest epoch SetPQEpoch gave.
	epoch atomic.Uint64
}

type pqKeyOwner struct {
	validator PublicKey
	scheme    *pqsig.Scheme
}

// committee is what SetPQCommittee set.
var committee atomic.Pointer[pqCommittee]

// SetPQCommittee makes this process sign validator messages with PQ schemes in place of Ed25519, and accept only
// signatures of p's keys. It must be called before the process signs or verifies anything. None restores Ed25519.
//
// All nodes must agree on the scheme of an epoch before the epoch starts.
func SetPQCommittee(p utils.Option[PQCommittee]) error {
	cfg, ok := p.Get()
	if !ok {
		committee.Store(nil)
		return nil
	}
	if err := checkPQSchedule(cfg.Schedule); err != nil {
		return err
	}
	c := &pqCommittee{evmChainID: cfg.EVMChainID, schedule: cfg.Schedule, keys: map[pqKeyOwner]sign.PublicKey{}, nodeKeys: cfg.NodeKeys}
	owners := map[string]PublicKey{}
	for validator, keys := range cfg.Keys {
		for _, raw := range keys {
			scheme, err := pqsig.OfKey(raw)
			if err != nil {
				return fmt.Errorf("PQ key of %s: %w", validator, err)
			}
			key, err := scheme.UnmarshalBinaryPublicKey(raw)
			if err != nil {
				return fmt.Errorf("PQ key of %s: %w", validator, err)
			}
			if owner, ok := owners[string(raw)]; ok {
				return fmt.Errorf("%s and %s have the same PQ key", owner, validator)
			}
			owners[string(raw)], c.keys[pqKeyOwner{validator, scheme}] = validator, key
		}
		for _, stage := range cfg.Schedule {
			if _, ok := c.keys[pqKeyOwner{validator, stage.Scheme}]; !ok {
				return fmt.Errorf("%s has no %s key", validator, stage.Scheme.Name())
			}
		}
	}
	committee.Store(c)
	return nil
}

func checkPQSchedule(schedule []PQStage) error {
	if len(schedule) == 0 || schedule[0].From != 0 {
		return errors.New("the PQ schedule must start at epoch 0")
	}
	for i, stage := range schedule[1:] {
		if stage.From <= schedule[i].From {
			return errors.New("the epochs of the PQ schedule must increase")
		}
		used := func(s PQStage) bool { return s.Scheme == stage.Scheme }
		if slices.ContainsFunc(schedule[:i+1], used) {
			return fmt.Errorf("the PQ schedule names %s twice", stage.Scheme.Name())
		}
	}
	return nil
}

// SetPQEpoch records that the process reached epoch.
func SetPQEpoch(epoch EpochIndex) {
	if c := committee.Load(); c != nil {
		c.epoch.Store(uint64(epoch))
	}
}

// schemeAt returns the scheme of an epoch.
func (c *pqCommittee) schemeAt(epoch EpochIndex) *pqsig.Scheme {
	scheme := c.schedule[0].Scheme
	for _, stage := range c.schedule[1:] {
		if stage.From <= epoch {
			scheme = stage.Scheme
		}
	}
	return scheme
}

// signingScheme returns the scheme this process signs msg with.
func (c *pqCommittee) signingScheme(msg Msg) *pqsig.Scheme {
	if epoch, ok := epochOf(msg); ok {
		return c.schemeAt(epoch)
	}
	return c.schemeAt(EpochIndex(c.epoch.Load()))
}

// accepts reports whether msg may carry a signature of scheme.
//
// Nodes reach an epoch at different times. A message that names no epoch may therefore use the scheme of the
// previous epoch or of any later one. An address announcement is relayed long after it was signed, and only says
// where to dial, so it may use any scheduled scheme.
func (c *pqCommittee) accepts(msg Msg, scheme *pqsig.Scheme) bool {
	if epoch, ok := epochOf(msg); ok {
		return c.schemeAt(epoch) == scheme
	}
	_, announcement := msg.(ValidatorAddrAnnouncement)
	previous := EpochIndex(c.epoch.Load())
	if previous > 0 {
		previous--
	}
	for _, stage := range c.schedule {
		if stage.Scheme == scheme {
			return announcement || stage.From > previous || c.schemeAt(previous) == scheme
		}
	}
	return false
}

// epochOf returns the epoch msg names, if its kind names one.
func epochOf(msg Msg) (EpochIndex, bool) {
	switch m := msg.(type) {
	case *LaneVote:
		return m.EpochIndex(), true
	case *Proposal:
		return m.View().EpochIndex, true
	case *PrepareVote:
		return m.View().EpochIndex, true
	case *CommitVote:
		return m.View().EpochIndex, true
	case *TimeoutVote:
		return m.EpochIndex(), true
	case *AppVote:
		return m.Proposal().EpochIndex(), true
	default:
		return 0, false
	}
}

// derivePQKeys derives a validator's key of each PQ scheme from its Ed25519 seed, as Axion does. Breaking Ed25519
// reveals the scalar hashed from the seed, never the seed.
func derivePQKeys(key ed25519.SecretKey) map[uint8]sign.PrivateKey {
	seed := sha256.Sum256(append([]byte("sei_giga_pq_hot_seed"), key.SecretBytes()[:32]...))
	keys := make(map[uint8]sign.PrivateKey, len(pqsig.Schemes))
	for _, scheme := range pqsig.Schemes {
		_, keys[scheme.ID] = scheme.DeriveKey(seed[:])
	}
	return keys
}

// PQPublicKey returns the encoded public key of the validator for scheme.
func (k SecretKey) PQPublicKey(scheme *pqsig.Scheme) []byte {
	raw, err := k.pq[scheme.ID].Public().(sign.PublicKey).MarshalBinary()
	if err != nil {
		panic(fmt.Sprintf("encode the validator PQ key: %v", err))
	}
	return raw
}

// CheckPQCommittee fails when the committee knows the validator by another PQ key than k signs with.
func (k SecretKey) CheckPQCommittee() error {
	c := committee.Load()
	if c == nil {
		return nil
	}
	for _, stage := range c.schedule {
		key, ok := c.keys[pqKeyOwner{k.Public(), stage.Scheme}]
		if ok && !key.Equal(k.pq[stage.Scheme.ID].Public().(sign.PublicKey)) {
			return fmt.Errorf("the %s certificate of %s is not for the key this node signs with", stage.Scheme.Name(), k.Public())
		}
	}
	return nil
}

// signMessage returns SIP-5's validator_sign_message of the canonical encoding of msg.
func (c *pqCommittee) signMessage(msg *pb.Msg) (digest [32]byte) {
	hashable.WithCanonical(msg, func(encoded []byte) {
		var chainID [8]byte
		binary.BigEndian.PutUint64(chainID[:], c.evmChainID)
		size := uint64(len(chainID) + len(encoded))
		field := rlpHeader(0x80, size)
		h := crypto.NewKeccakState()
		for _, part := range [][]byte{
			pqAuthPrefix, {pqSignKind}, rlpHeader(0xc0, uint64(len(field))+size), field, chainID[:], encoded,
		} {
			_, _ = h.Write(part)
		}
		_, _ = h.Read(digest[:])
	})
	return digest
}

// rlpHeader returns the RLP header of a payload of size bytes: a list for base 0xc0, a string for base 0x80.
func rlpHeader(base byte, size uint64) []byte {
	if size < 56 {
		return []byte{base + byte(size)}
	}
	length := binary.BigEndian.AppendUint64(nil, size)
	for length[0] == 0 {
		length = length[1:]
	}
	return append([]byte{base + 55 + byte(len(length))}, length...) //nolint:gosec // at most 8.
}

// verify checks validator's signature sig of msg, whose signMessage is message.
func (c *pqCommittee) verify(msg Msg, validator PublicKey, message [32]byte, sig []byte) error {
	scheme, ok := pqsig.OfSignature(sig)
	if !ok || !c.accepts(msg, scheme) {
		return errNotPQSignature
	}
	key, ok := c.keys[pqKeyOwner{validator, scheme}]
	if !ok {
		return fmt.Errorf("no PQ key for %s", validator)
	}
	if !scheme.Verify(key, message[:], sig) {
		return errPQSignature
	}
	return nil
}
