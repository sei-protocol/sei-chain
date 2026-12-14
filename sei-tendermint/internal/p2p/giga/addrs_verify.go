package giga

import (
	"fmt"
	"net/url"

	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/data"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// NewValidatorAddrs returns an empty ValidatorAddrs that takes its chain ID and its Anchor from state and
// admits loopback and link-local hosts when allowLocal is set.
func NewValidatorAddrs(state *data.State, allowLocal bool) *ValidatorAddrs {
	return newValidatorAddrs(state.Anchor(), state.ChainID(), allowLocal)
}

// verifyValidatorAddr checks that ann names chainID and that its signature verifies. An announcement
// that does not verify is a protocol violation.
func verifyValidatorAddr(chainID atypes.ChainID, ann *atypes.Signed[atypes.ValidatorAddrAnnouncement]) error {
	if err := ann.Msg().ChainID.Verify(chainID); err != nil {
		return fmt.Errorf("%w: chain_id: %w", errValidatorAddrViolation, err)
	}
	if err := ann.VerifySig(); err != nil {
		return fmt.Errorf("%w: %w", errValidatorAddrViolation, err)
	}
	return nil
}

// routableAddr reports whether ann's host may be dialed. A loopback or link-local host is not routable
// unless allowLocal is set.
func routableAddr(ann *atypes.Signed[atypes.ValidatorAddrAnnouncement], allowLocal bool) bool {
	return allowLocal || !utils.IsLoopbackOrLinkLocalURL(url.URL{Host: ann.Msg().HostPort.String()})
}
