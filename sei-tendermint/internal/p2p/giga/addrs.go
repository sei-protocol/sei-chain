package giga

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"time"

	"golang.org/x/time/rate"

	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/data"
	pb "github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/giga/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/mux"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/rpc"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/im"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/scope"
)

// ValidatorAddrSnapshot is the announcements a ValidatorAddrs held at one moment, by validator.
// It is immutable: with and without return new snapshots.
type ValidatorAddrSnapshot struct {
	anns im.Map[atypes.PublicKey, *atypes.SignedValidatorAddrAnnouncement]
}

// emptyValidatorAddrSnapshot returns a snapshot that holds no announcements.
func emptyValidatorAddrSnapshot() ValidatorAddrSnapshot {
	return ValidatorAddrSnapshot{anns: im.NewMap[atypes.PublicKey, *atypes.SignedValidatorAddrAnnouncement]()}
}

// Get returns the announcement held for validator, if there is one.
func (s ValidatorAddrSnapshot) Get(validator atypes.PublicKey) (*atypes.SignedValidatorAddrAnnouncement, bool) {
	return s.anns.Get(validator)
}

// Len returns the number of validators that have an announcement in the snapshot.
func (s ValidatorAddrSnapshot) Len() int {
	return s.anns.Len()
}

// All iterates over the announcements in the snapshot by validator.
func (s ValidatorAddrSnapshot) All() iter.Seq2[atypes.PublicKey, *atypes.SignedValidatorAddrAnnouncement] {
	return s.anns.All()
}

// Same reports whether s and other hold the same announcements.
func (s ValidatorAddrSnapshot) Same(other ValidatorAddrSnapshot) bool {
	if s.Len() != other.Len() {
		return false
	}
	for validator, ann := range s.All() {
		if held, ok := other.Get(validator); !ok || held.Hash() != ann.Hash() {
			return false
		}
	}
	return true
}

// with returns a snapshot that holds ann in place of any announcement of its validator.
func (s ValidatorAddrSnapshot) with(ann *atypes.SignedValidatorAddrAnnouncement) ValidatorAddrSnapshot {
	return ValidatorAddrSnapshot{anns: s.anns.Set(ann.Key(), ann)}
}

// without returns a snapshot that holds no announcement of validator.
func (s ValidatorAddrSnapshot) without(validator atypes.PublicKey) ValidatorAddrSnapshot {
	return ValidatorAddrSnapshot{anns: s.anns.Delete(validator)}
}

// ValidatorAddrs holds the newest verified address announcement of each validator.
type ValidatorAddrs struct {
	anchor utils.AtomicRecv[data.Anchor]
	// verify checks an announcement against the epoch it was received on.
	verify func(*atypes.Epoch, *atypes.SignedValidatorAddrAnnouncement) error
	// held is the published snapshot. Receive and DropNonMembers store to it only while holding the lock,
	// each store built from the snapshot it replaces.
	held utils.Mutex[*utils.AtomicSend[ValidatorAddrSnapshot]]
	// heldRecv reads the same AtomicSend as held, so readers take no lock.
	heldRecv utils.AtomicRecv[ValidatorAddrSnapshot]
}

// newValidatorAddrs returns an empty ValidatorAddrs that keeps the announcements verify accepts.
func newValidatorAddrs(
	anchor utils.AtomicRecv[data.Anchor],
	verify func(*atypes.Epoch, *atypes.SignedValidatorAddrAnnouncement) error,
) *ValidatorAddrs {
	held := new(utils.NewAtomicSend(emptyValidatorAddrSnapshot()))
	return &ValidatorAddrs{
		anchor:   anchor,
		verify:   verify,
		held:     utils.NewMutex(held),
		heldRecv: held.Subscribe(),
	}
}

// Subscribe returns a receiver of the held snapshots. Every change publishes a new snapshot.
func (a *ValidatorAddrs) Subscribe() utils.AtomicRecv[ValidatorAddrSnapshot] {
	return a.heldRecv
}

// HeldVersion returns the version of the announcement held for validator, if one is held.
func (a *ValidatorAddrs) HeldVersion(validator atypes.PublicKey) (uint64, bool) {
	ann, ok := a.heldRecv.Load().Get(validator)
	if !ok {
		return 0, false
	}
	return ann.Msg().Version, true
}

// Addr returns the dial address that the announcement held for validator carries.
func (a *ValidatorAddrs) Addr(validator atypes.PublicKey) (atypes.ValidatorAddr, bool) {
	ann, ok := a.heldRecv.Load().Get(validator)
	if !ok {
		return atypes.ValidatorAddr{}, false
	}
	return ann.Msg().ValidatorAddr, true
}

// Receive stores ann, announced on epoch, if it verifies and is newer than the held announcement of
// its validator. It returns nil when the table holds ann or a newer announcement of its validator
// afterwards. A protocol violation wraps errValidatorAddrViolation, a refusal wraps
// errValidatorAddrRefused, and errEpochLeftAnchor reports that epoch is no longer in the Anchor.
func (a *ValidatorAddrs) Receive(epoch *atypes.Epoch, ann *atypes.SignedValidatorAddrAnnouncement) error {
	// Every announcement is verified, including one whose version is already held: a repeat is a new
	// message, and its signature and epoch membership are checked on arrival. The check runs outside the
	// lock, since the epoch's committee does not change.
	if err := a.verify(epoch, ann); err != nil {
		return err
	}
	for send := range a.held.Lock() {
		snapshot := send.Load()
		// A version already held is not stored again.
		if old, ok := snapshot.Get(ann.Key()); ok && old.Msg().Version >= ann.Msg().Version {
			return nil
		}
		// DropNonMembers runs under this lock too. An epoch that has left the Anchor is refused here, so an
		// entry stored from it is never left behind after the DropNonMembers that drops its validator.
		if !a.anchor.Load().Epoch(epoch.EpochIndex()).IsPresent() {
			return errEpochLeftAnchor
		}
		send.Store(snapshot.with(ann))
		return nil
	}
	panic("unreachable")
}

// DropNonMembers drops the entries of the validators that are in neither epoch of the Anchor the table
// verifies against.
func (a *ValidatorAddrs) DropNonMembers() {
	for send := range a.held.Lock() {
		// The Anchor is read under the lock, the same as Receive, so an entry Receive admits against a newer
		// Anchor is not dropped for an older one.
		current := a.anchor.Load()
		snapshot := send.Load()
		next := snapshot
		for validator := range snapshot.All() {
			if !InAnchor(current, validator) {
				next = next.without(validator)
			}
		}
		if next.Len() != snapshot.Len() {
			send.Store(next)
		}
		return
	}
	panic("unreachable")
}

// InAnchor reports whether validator is a member of an epoch anchor holds.
func InAnchor(anchor data.Anchor, validator atypes.PublicKey) bool {
	for _, ep := range anchor.Epochs {
		if ep.Committee().HasReplica(validator) {
			return true
		}
	}
	return false
}

// validatorAddrInterval is the period over which a stream's receive budget refills by one table.
const validatorAddrInterval = 10 * time.Second

// validatorAddrRate is the refill rate of a stream's receive budget: one announcement per member of an
// epoch's largest possible committee per validatorAddrInterval. Messages beyond the budget are held
// back, not read: the receiver waits for a token before it reads.
var validatorAddrRate = rate.Every(validatorAddrInterval / atypes.MaxValidators)

// validatorAddrBurst is the most messages a stream admits at once: the hello and one announcement
// per member of an epoch's largest possible committee.
const validatorAddrBurst = 1 + atypes.MaxValidators

// validatorAddrStream is a validator address stream as seen from either end of a connection.
type validatorAddrStream = rpc.Stream[*pb.ValidatorAddrMsg, *pb.ValidatorAddrMsg]

// errValidatorAddrViolation marks a message from the peer that the protocol does not allow. The peer's
// connection is closed for it.
var errValidatorAddrViolation = errors.New("validator address protocol violation")

// errValidatorAddrRefused marks an announcement that verifies but names no usable address. It is dropped,
// and the peer's connection stays open.
var errValidatorAddrRefused = errors.New("validator address refused")

// errEpochLeftAnchor marks the end of the Anchor's retention of the epoch a stream carries.
var errEpochLeftAnchor = errors.New("epoch left the anchor")

// serverStreamValidatorAddrs serves the validator address streams the peer opens: one for each epoch
// in the peer's Anchor. Any stream failure other than the peer closing its end ends the connection.
func (x *Service) serverStreamValidatorAddrs(ctx context.Context, server rpc.Server[API]) error {
	return StreamValidatorAddrs.Serve(ctx, server, func(ctx context.Context, stream validatorAddrStream) error {
		return endEpochStream(x.serveEpochValidatorAddrs(ctx, stream))
	})
}

// serveEpochValidatorAddrs serves the stream a peer opened, for the epoch its hello names.
func (x *Service) serveEpochValidatorAddrs(ctx context.Context, stream validatorAddrStream) error {
	limiter := rate.NewLimiter(validatorAddrRate, validatorAddrBurst)
	hello, err := recvValidatorAddrMsg(ctx, stream, limiter)
	if err != nil {
		return err
	}
	if hello.Announcement.IsPresent() {
		return fmt.Errorf("%w: the first message carries an announcement", errValidatorAddrViolation)
	}
	return x.exchangeValidatorAddrs(ctx, stream, hello.Epoch, limiter)
}

// clientStreamValidatorAddrs runs the validator address stream for each epoch in the Anchor, opening
// it when the epoch enters the Anchor. A stream that ends is not reopened. Any stream failure
// other than the peer closing its end ends the connection.
func (x *Service) clientStreamValidatorAddrs(ctx context.Context, client rpc.Client[API]) error {
	anchor := x.data.Anchor()
	return scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		// next is the lowest epoch index whose stream is not opened yet. Anchors only move forward, so
		// every epoch below next has been opened or has left the Anchor.
		var next atypes.EpochIndex
		for {
			current, err := anchor.Wait(ctx, func(a data.Anchor) bool {
				for _, epoch := range a.Epochs {
					if epoch.EpochIndex() >= next {
						return true
					}
				}
				return false
			})
			if err != nil {
				return err
			}
			for _, epoch := range current.Epochs {
				index := epoch.EpochIndex()
				if index < next {
					continue
				}
				next = index + 1
				s.Spawn(func() error { return endEpochStream(x.openEpochValidatorAddrs(ctx, client, index)) })
			}
		}
	})
}

// openEpochValidatorAddrs opens the stream for epoch index to the peer that was dialed.
func (x *Service) openEpochValidatorAddrs(ctx context.Context, client rpc.Client[API], index atypes.EpochIndex) error {
	stream, err := StreamValidatorAddrs.Call(ctx, client)
	if err != nil {
		return fmt.Errorf("client.StreamValidatorAddrs(): %w", err)
	}
	defer stream.Close()
	hello := ValidatorAddrMsg{Epoch: index}
	if err := stream.Send(ctx, ValidatorAddrMsgConv.Encode(hello)); err != nil {
		return fmt.Errorf("stream.Send(): %w", err)
	}
	limiter := rate.NewLimiter(validatorAddrRate, validatorAddrBurst)
	return x.exchangeValidatorAddrs(ctx, stream, index, limiter)
}

// endEpochStream returns nil for a stream that ended because its epoch left an Anchor, here or at the
// peer, and err otherwise. Every stream's result passes through it exactly once.
func endEpochStream(err error) error {
	if errors.Is(err, mux.ErrRemoteClosed) || errors.Is(err, errEpochLeftAnchor) {
		return nil
	}
	return err
}

// exchangeValidatorAddrs runs both directions of the stream for epoch index until one of them fails or
// the epoch leaves the Anchor. It returns nil at once if the Anchor has already moved past the epoch.
func (x *Service) exchangeValidatorAddrs(ctx context.Context, stream validatorAddrStream, index atypes.EpochIndex, limiter *rate.Limiter) error {
	anchor := x.data.Anchor()
	// Nothing is sent or read before the local Anchor holds the epoch. A peer behind us waits the same way
	// before it reads, so what we send is never refused for want of the epoch. This is why nothing is
	// retransmitted.
	current, err := anchor.Wait(ctx, func(a data.Anchor) bool {
		return a.Epoch(index).IsPresent() || a.Epochs[0].EpochIndex() > index
	})
	if err != nil {
		return err
	}
	epoch, ok := current.Epoch(index).Get()
	if !ok {
		return nil
	}
	// sent is the newest version of each validator the peer is known to hold on this stream, because we
	// sent it or the peer did. It dies with the stream.
	sent := utils.NewMutex(map[atypes.PublicKey]uint64{})
	return scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.Spawn(func() error {
			_, err := anchor.Wait(ctx, func(a data.Anchor) bool { return !a.Epoch(index).IsPresent() })
			if err != nil {
				return err
			}
			return errEpochLeftAnchor
		})
		s.Spawn(func() error { return x.sendValidatorAddrs(ctx, stream, epoch, &sent) })
		s.Spawn(func() error { return x.receiveValidatorAddrs(ctx, stream, epoch, &sent, limiter) })
		return nil
	})
}

// sendValidatorAddrs sends the peer each announcement of a member of epoch that the table holds and the
// peer is not known to hold, as the table changes.
func (x *Service) sendValidatorAddrs(ctx context.Context, stream validatorAddrStream, epoch *atypes.Epoch, sent *utils.Mutex[map[atypes.PublicKey]uint64]) error {
	return x.validatorAddrs.Subscribe().Iter(ctx, func(_ context.Context, snapshot ValidatorAddrSnapshot) error {
		// The context Iter passes ends once the table changes again, which must not drop the sends that remain
		// for this snapshot, so sends use ctx.
		for _, ann := range snapshot.All() {
			if !epoch.Committee().HasReplica(ann.Key()) || peerHolds(sent, ann) {
				continue
			}
			msg := ValidatorAddrMsg{Epoch: epoch.EpochIndex(), Announcement: utils.Some(ann)}
			if err := stream.Send(ctx, ValidatorAddrMsgConv.Encode(msg)); err != nil {
				return fmt.Errorf("stream.Send(): %w", err)
			}
			noteHeld(sent, ann)
		}
		return nil
	})
}

// receiveValidatorAddrs hands each announcement from the peer to the table. It waits for a token before
// each read, so a peer beyond validatorAddrRate is held back by the stream's flow control rather than
// having messages discarded.
func (x *Service) receiveValidatorAddrs(ctx context.Context, stream validatorAddrStream, epoch *atypes.Epoch, sent *utils.Mutex[map[atypes.PublicKey]uint64], limiter *rate.Limiter) error {
	for {
		msg, err := recvValidatorAddrMsg(ctx, stream, limiter)
		if err != nil {
			return err
		}
		ann, ok := msg.Announcement.Get()
		if !ok {
			return fmt.Errorf("%w: announcement missing", errValidatorAddrViolation)
		}
		if msg.Epoch != epoch.EpochIndex() {
			return fmt.Errorf("%w: epoch %v on the stream of epoch %v", errValidatorAddrViolation, msg.Epoch, epoch.EpochIndex())
		}
		// The peer holds ann, so it is noted before the table sees it: sendValidatorAddrs then does not
		// echo it back. The table verifies ann after the note. An ann that fails verification closes the
		// stream, which discards the note, and a refused one is final at the peer, so nothing is lost.
		noteHeld(sent, ann)
		switch err := x.validatorAddrs.Receive(epoch, ann); {
		case errors.Is(err, errValidatorAddrRefused):
			logger.Debug("dropped validator address announcement", "validator", ann.Key(), "version", ann.Msg().Version, "err", err)
		case err != nil:
			return err
		}
	}
}

// recvValidatorAddrMsg returns the next message on the stream once limiter allows a read. A message that
// does not decode is a protocol violation.
func recvValidatorAddrMsg(ctx context.Context, stream validatorAddrStream, limiter *rate.Limiter) (ValidatorAddrMsg, error) {
	if err := limiter.Wait(ctx); err != nil {
		return ValidatorAddrMsg{}, err
	}
	raw, err := stream.Recv(ctx)
	if err != nil {
		if errors.Is(err, rpc.ErrMalformedMsg) {
			return ValidatorAddrMsg{}, fmt.Errorf("%w: %w", errValidatorAddrViolation, err)
		}
		return ValidatorAddrMsg{}, fmt.Errorf("stream.Recv(): %w", err)
	}
	msg, err := ValidatorAddrMsgConv.Decode(raw)
	if err != nil {
		return ValidatorAddrMsg{}, fmt.Errorf("%w: %w", errValidatorAddrViolation, err)
	}
	return msg, nil
}

// peerHolds reports whether the peer is known to hold ann or a newer announcement of its validator.
func peerHolds(sent *utils.Mutex[map[atypes.PublicKey]uint64], ann *atypes.SignedValidatorAddrAnnouncement) bool {
	for held := range sent.Lock() {
		version, ok := held[ann.Key()]
		return ok && version >= ann.Msg().Version
	}
	panic("unreachable")
}

// noteHeld records that the peer holds ann.
func noteHeld(sent *utils.Mutex[map[atypes.PublicKey]uint64], ann *atypes.SignedValidatorAddrAnnouncement) {
	for held := range sent.Lock() {
		held[ann.Key()] = max(held[ann.Key()], ann.Msg().Version)
	}
}
