package giga

import (
	"fmt"
	"net/url"

	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/data"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// NewValidatorAddrs returns an empty ValidatorAddrs that reads its Anchor from state. allowLocal admits
// loopback and link-local hosts.
func NewValidatorAddrs(state *data.State, allowLocal bool) *ValidatorAddrs {
	return newValidatorAddrs(state.Anchor(), allowLocal)
}

<<<<<<< HEAD
// verifyValidatorAddr checks ann's epoch membership, signature, and host routability.
// Nonmembers and invalid signatures are protocol violations; local hosts are refused unless allowLocal is set.
func verifyValidatorAddr(epoch *atypes.Epoch, ann *atypes.Signed[atypes.ValidatorAddrAnnouncement], allowLocal bool) error {
	if !epoch.Committee().HasReplica(ann.Key()) {
		return fmt.Errorf("%w: signer is not a member of epoch %v", errValidatorAddrViolation, epoch.EpochIndex())
	}
=======
// verifyValidatorAddr checks that ann's signature verifies. An announcement that does not verify is a
// protocol violation.
func verifyValidatorAddr(ann *atypes.SignedValidatorAddrAnnouncement) error {
>>>>>>> wen/validator-discovery-main
	if err := ann.VerifySig(); err != nil {
		return fmt.Errorf("%w: %w", errValidatorAddrViolation, err)
	}
	return nil
}

// routableAddr reports whether ann's host may be dialed. A loopback or link-local host is not routable
// unless allowLocal is set.
func routableAddr(ann *atypes.SignedValidatorAddrAnnouncement, allowLocal bool) bool {
	return allowLocal || !utils.IsLoopbackOrLinkLocalURL(url.URL{Host: ann.Msg().HostPort.String()})
}
