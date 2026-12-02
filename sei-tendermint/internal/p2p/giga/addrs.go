package giga

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"time"

	"golang.org/x/time/rate"

	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/data"
	apb "github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/mux"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/p2p/rpc"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/scope"
)

// ValidatorAddrSnapshot is the announcements a ValidatorAddrs held at one moment, by validator.
// It is never modified after it is published.
type ValidatorAddrSnapshot map[atypes.PublicKey]*atypes.SignedValidatorAddrAnnouncement

// Same reports whether s and other hold the same announcements.
func (s ValidatorAddrSnapshot) Same(other ValidatorAddrSnapshot) bool {
	return maps.Equal(s, other)
}

// ValidatorAddrs holds the newest verified address announcement of each validator.
type ValidatorAddrs struct {
	verify func(*atypes.SignedValidatorAddrAnnouncement) bool
	// table is the working copy of the held entries. Receive and Retain update it under its lock, and
	// verify runs under the same lock. Readers never see table: publish hands them a clone.
	table utils.Mutex[ValidatorAddrSnapshot]
	held  utils.AtomicSend[ValidatorAddrSnapshot]
	// announced is the announcements in held, published with it.
	announced utils.AtomicSend[[]*atypes.SignedValidatorAddrAnnouncement]
}

// newValidatorAddrs returns an empty ValidatorAddrs that keeps the announcements verify accepts.
func newValidatorAddrs(verify func(*atypes.SignedValidatorAddrAnnouncement) bool) *ValidatorAddrs {
	return &ValidatorAddrs{
		verify:    verify,
		table:     utils.NewMutex(ValidatorAddrSnapshot{}),
		held:      utils.NewAtomicSend(ValidatorAddrSnapshot{}),
		announced: utils.NewAtomicSend([]*atypes.SignedValidatorAddrAnnouncement{}),
	}
}

// Watch is a watch on the held entries. Every change publishes a new snapshot.
func (a *ValidatorAddrs) Watch() utils.AtomicRecv[ValidatorAddrSnapshot] {
	return a.held.Subscribe()
}

// HeldVersion returns the version of the announcement held for validator, if one is held.
func (a *ValidatorAddrs) HeldVersion(validator atypes.PublicKey) (uint64, bool) {
	ann, ok := a.held.Load()[validator]
	if !ok {
		return 0, false
	}
	return ann.Msg().Version, true
}

// Addr returns the dial address that the announcement held for validator carries.
func (a *ValidatorAddrs) Addr(validator atypes.PublicKey) (ValidatorAddr, bool) {
	ann, ok := a.held.Load()[validator]
	if !ok {
		return ValidatorAddr{}, false
	}
	// NewValidatorAddrs verifies each announcement by parsing it before it is held, so the parse cannot fail here.
	return utils.OrPanic1(parseValidatorAddr(ann.Msg())), true
}

// WatchAnnouncements is a watch on the held announcements, one per validator, in no particular order.
func (a *ValidatorAddrs) WatchAnnouncements() utils.AtomicRecv[[]*atypes.SignedValidatorAddrAnnouncement] {
	return a.announced.Subscribe()
}

// publish sends a clone of table to the watches, and the announcements it carries.
func (a *ValidatorAddrs) publish(table ValidatorAddrSnapshot) {
	snapshot := maps.Clone(table)
	anns := make([]*atypes.SignedValidatorAddrAnnouncement, 0, len(snapshot))
	for _, ann := range snapshot {
		anns = append(anns, ann)
	}
	a.held.Store(snapshot)
	a.announced.Store(anns)
}

// Receive stores ann if verify accepts it and it is newer than the held announcement of its
// validator. It reports whether the table holds ann or a newer announcement of its validator
// afterwards, so false means verify refused ann.
func (a *ValidatorAddrs) Receive(ann *atypes.SignedValidatorAddrAnnouncement) bool {
	for table := range a.table.Lock() {
		// A version already held is not verified again: the held entry passed verification when it was
		// stored.
		if old, ok := table[ann.Key()]; ok && old.Msg().Version >= ann.Msg().Version {
			return true
		}
		// Verification runs under the lock so that Retain cannot run between it and the store: an
		// announcement admitted against an Anchor is then kept or dropped by the next Retain, never
		// left behind after it.
		if !a.verify(ann) {
			return false
		}
		table[ann.Key()] = ann
		a.publish(table)
		return true
	}
	panic("unreachable")
}

// Retain drops the entries of the validators that are in neither epoch of the Anchor it reads.
func (a *ValidatorAddrs) Retain(anchor utils.AtomicRecv[data.Anchor]) {
	for table := range a.table.Lock() {
		// The Anchor is read under the lock, the same as verify, so an entry Receive admits against a newer
		// Anchor is not dropped for an older one.
		current := anchor.Load()
		dropped := false
		for validator := range table {
			if !InAnchor(current, validator) {
				delete(table, validator)
				dropped = true
			}
		}
		if dropped {
			a.publish(table)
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
type validatorAddrStream = rpc.Stream[*apb.ValidatorAddrMsg, *apb.ValidatorAddrMsg]

// errValidatorAddrViolation marks a message from the peer that the protocol does not allow. The peer's
// connection is closed for it.
var errValidatorAddrViolation = errors.New("validator address protocol violation")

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
		opened := map[atypes.EpochIndex]bool{}
		for {
			current, err := anchor.Wait(ctx, func(a data.Anchor) bool {
				for _, epoch := range a.Epochs {
					if !opened[epoch.EpochIndex()] {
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
				if opened[index] {
					continue
				}
				opened[index] = true
				s.Spawn(func() error { return endEpochStream(x.openEpochValidatorAddrs(ctx, client, index)) })
			}
			forgetEpochsBefore(opened, current.Epochs[0].EpochIndex())
		}
	})
}

// forgetEpochsBefore removes from opened the epochs below first, the first epoch of the Anchor. The
// Anchor only moves forward, so such an epoch never returns and its record is no longer needed.
func forgetEpochsBefore(opened map[atypes.EpochIndex]bool, first atypes.EpochIndex) {
	for index := range opened {
		if index < first {
			delete(opened, index)
		}
	}
}

// openEpochValidatorAddrs opens the stream for epoch index to the peer that was dialed.
func (x *Service) openEpochValidatorAddrs(ctx context.Context, client rpc.Client[API], index atypes.EpochIndex) error {
	stream, err := StreamValidatorAddrs.Call(ctx, client)
	if err != nil {
		return fmt.Errorf("client.StreamValidatorAddrs(): %w", err)
	}
	defer stream.Close()
	hello := atypes.ValidatorAddrMsg{Epoch: index}
	if err := stream.Send(ctx, atypes.ValidatorAddrMsgConv.Encode(hello)); err != nil {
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
	return x.validatorAddrs.WatchAnnouncements().Iter(ctx, func(_ context.Context, anns []*atypes.SignedValidatorAddrAnnouncement) error {
		// The context Iter passes ends once the table changes again, which must not drop the sends that remain
		// for this snapshot, so sends use ctx.
		for _, ann := range anns {
			if !epoch.Committee().HasReplica(ann.Key()) || peerHolds(sent, ann) {
				continue
			}
			msg := atypes.ValidatorAddrMsg{Epoch: epoch.EpochIndex(), Announcement: utils.Some(ann)}
			if err := stream.Send(ctx, atypes.ValidatorAddrMsgConv.Encode(msg)); err != nil {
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
		if !epoch.Committee().HasReplica(ann.Key()) {
			return fmt.Errorf("%w: signer is not a member of epoch %v", errValidatorAddrViolation, epoch.EpochIndex())
		}
		if err := ann.VerifySig(); err != nil {
			return fmt.Errorf("%w: %w", errValidatorAddrViolation, err)
		}
		// The peer holds ann, so it is noted before the table sees it: sendValidatorAddrs then does not
		// echo it back. If the table refuses ann, nothing is lost: the peer's version is final.
		noteHeld(sent, ann)
		x.validatorAddrs.Receive(ann)
	}
}

// recvValidatorAddrMsg returns the next message on the stream once limiter allows a read. A message that
// does not decode is a protocol violation.
func recvValidatorAddrMsg(ctx context.Context, stream validatorAddrStream, limiter *rate.Limiter) (atypes.ValidatorAddrMsg, error) {
	if err := limiter.Wait(ctx); err != nil {
		return atypes.ValidatorAddrMsg{}, err
	}
	raw, err := stream.Recv(ctx)
	if errors.Is(err, rpc.ErrMalformedMsg) {
		return atypes.ValidatorAddrMsg{}, fmt.Errorf("%w: %w", errValidatorAddrViolation, err)
	}
	if err != nil {
		return atypes.ValidatorAddrMsg{}, fmt.Errorf("stream.Recv(): %w", err)
	}
	msg, err := atypes.ValidatorAddrMsgConv.Decode(raw)
	if err != nil {
		return atypes.ValidatorAddrMsg{}, fmt.Errorf("%w: %w", errValidatorAddrViolation, err)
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
