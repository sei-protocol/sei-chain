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
	return newValidatorAddrs(state.Anchor(), allowLocal)
}

// verifyValidatorAddr checks ann's epoch membership, signature, and host routability.
// Nonmembers and invalid signatures are protocol violations; local hosts are refused unless allowLocal is set.
func verifyValidatorAddr(epoch *atypes.Epoch, ann *atypes.Signed[atypes.ValidatorAddrAnnouncement], allowLocal bool) error {
	if !epoch.Committee().HasReplica(ann.Key()) {
		return fmt.Errorf("%w: signer is not a member of epoch %v", errValidatorAddrViolation, epoch.EpochIndex())
	}
	if err := ann.VerifySig(); err != nil {
		return fmt.Errorf("%w: %w", errValidatorAddrViolation, err)
	}
	if !allowLocal && utils.IsLoopbackOrLinkLocalURL(url.URL{Host: ann.Msg().HostPort.String()}) {
		return fmt.Errorf("%w: loopback or link-local host", errValidatorAddrRefused)
	}
	return nil
}
