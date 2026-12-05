package giga

import (
	"fmt"
	"net/url"

	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/data"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// NewValidatorAddrs returns an empty ValidatorAddrs that keeps the announcements that
// verifyValidatorAddr accepts for the epoch they are received on. allowLocal admits loopback and
// link-local hosts.
func NewValidatorAddrs(state *data.State, allowLocal bool) *ValidatorAddrs {
	return newValidatorAddrs(state.Anchor(), func(epoch *atypes.Epoch, ann *atypes.SignedValidatorAddrAnnouncement) error {
		return verifyValidatorAddr(epoch, ann, allowLocal)
	})
}

// verifyValidatorAddr checks ann against epoch and that its host is routable unless allowLocal is
// set. An announcement that atypes.VerifyValidatorAddrAnnouncement rejects is a protocol violation. A
// loopback or link-local host is errValidatorAddrRefused.
func verifyValidatorAddr(epoch *atypes.Epoch, ann *atypes.SignedValidatorAddrAnnouncement, allowLocal bool) error {
	if err := atypes.VerifyValidatorAddrAnnouncement(epoch, ann); err != nil {
		return fmt.Errorf("%w: %w", errValidatorAddrViolation, err)
	}
	if !allowLocal && utils.IsLoopbackOrLinkLocalURL(url.URL{Host: ann.Msg().HostPort.String()}) {
		return fmt.Errorf("%w: loopback or link-local host", errValidatorAddrRefused)
	}
	return nil
}
