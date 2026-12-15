package giga

import (
	"net/url"

	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/data"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// NewValidatorAddrs returns an empty ValidatorAddrs that takes its Anchor from state and admits loopback
// and link-local hosts when allowLocal is set.
func NewValidatorAddrs(state *data.State, allowLocal bool) *ValidatorAddrs {
	return newValidatorAddrs(state.Anchor(), allowLocal)
}

// routableAddr reports whether ann's host may be dialed. A loopback or link-local host is not routable
// unless allowLocal is set.
func routableAddr(ann *atypes.Signed[atypes.ValidatorAddrAnnouncement], allowLocal bool) bool {
	return allowLocal || !utils.IsLoopbackOrLinkLocalURL(url.URL{Host: ann.Msg().HostPort.String()})
}
