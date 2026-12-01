package giga

import (
	"errors"
	"fmt"
	"net/url"
	"strings"

	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/data"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/tcp"
)

// ValidatorAddr is the dial address that a validator announces.
type ValidatorAddr struct {
	Key      ed25519.PublicKey
	HostPort tcp.HostPort
}

// NewValidatorAddrs returns an empty ValidatorAddrs that keeps the announcements that
// verifyValidatorAddr accepts against the Anchor state holds at the time they arrive.
// allowLocal admits loopback and link-local hosts.
func NewValidatorAddrs(state *data.State, allowLocal bool) *ValidatorAddrs {
	return newValidatorAddrs(func(ann *atypes.SignedValidatorAddrAnnouncement) bool {
		return verifyValidatorAddr(state.Anchor().Load(), ann, allowLocal).IsPresent()
	})
}

// verifyValidatorAddr returns the dial address that ann announces, or None if ann is refused:
// when it is not signed by a member of an Anchor epoch, when its signature or address is bad,
// or, unless allowLocal is set, when its host is loopback or link-local.
func verifyValidatorAddr(anchor data.Anchor, ann *atypes.SignedValidatorAddrAnnouncement, allowLocal bool) utils.Option[ValidatorAddr] {
	if !InAnchor(anchor, ann.Key()) {
		return refuseValidatorAddr(ann, "signer is not in an Anchor epoch")
	}
	if err := ann.VerifySig(); err != nil {
		return refuseValidatorAddr(ann, fmt.Sprintf("bad signature: %v", err))
	}
	addr, err := parseValidatorAddr(ann.Msg())
	if err != nil {
		return refuseValidatorAddr(ann, err.Error())
	}
	if !allowLocal && utils.IsLoopbackOrLinkLocalURL(url.URL{Host: addr.HostPort.String()}) {
		return refuseValidatorAddr(ann, "loopback or link-local host")
	}
	return utils.Some(addr)
}

// refuseValidatorAddr logs the reason ann is dropped and returns None.
func refuseValidatorAddr(ann *atypes.SignedValidatorAddrAnnouncement, reason string) utils.Option[ValidatorAddr] {
	logger.Debug("dropped validator address announcement", "validator", ann.Key(), "version", ann.Msg().Version, "reason", reason)
	return utils.None[ValidatorAddr]()
}

// parseValidatorAddr decodes the node key and host:port of an announcement.
func parseValidatorAddr(msg atypes.ValidatorAddrAnnouncement) (ValidatorAddr, error) {
	keyStr, ok := strings.CutPrefix(msg.NodeKey, "node:")
	if !ok {
		return ValidatorAddr{}, errors.New("bad node key: bad prefix")
	}
	key, err := ed25519.PublicKeyFromString(keyStr)
	if err != nil {
		return ValidatorAddr{}, fmt.Errorf("bad node key: %w", err)
	}
	hp, err := tcp.ParseHostPort(msg.HostPort)
	if err != nil {
		return ValidatorAddr{}, fmt.Errorf("bad host:port: %w", err)
	}
	if hp.Port == 0 {
		return ValidatorAddr{}, errors.New("bad host:port: missing port")
	}
	if hp.Hostname == "" {
		return ValidatorAddr{}, errors.New("bad host:port: missing hostname")
	}
	return ValidatorAddr{Key: key, HostPort: hp}, nil
}
