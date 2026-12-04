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
// verifyValidatorAddr accepts for the epoch they are received on. allowLocal admits loopback and
// link-local hosts.
func NewValidatorAddrs(state *data.State, allowLocal bool) *ValidatorAddrs {
	return newValidatorAddrs(state.Anchor(), func(epoch *atypes.Epoch, ann *atypes.SignedValidatorAddrAnnouncement) error {
		_, err := verifyValidatorAddr(epoch, ann, allowLocal)
		return err
	})
}

// verifyValidatorAddr returns the dial address that ann announces. A signer outside epoch, or a bad
// signature, is a protocol violation. A malformed address, or an unroutable host unless allowLocal is
// set, is errValidatorAddrRefused.
func verifyValidatorAddr(epoch *atypes.Epoch, ann *atypes.SignedValidatorAddrAnnouncement, allowLocal bool) (ValidatorAddr, error) {
	if !epoch.Committee().HasReplica(ann.Key()) {
		return ValidatorAddr{}, fmt.Errorf("%w: signer is not a member of epoch %v", errValidatorAddrViolation, epoch.EpochIndex())
	}
	if err := ann.VerifySig(); err != nil {
		return ValidatorAddr{}, fmt.Errorf("%w: %w", errValidatorAddrViolation, err)
	}
	addr, err := parseValidatorAddr(ann.Msg())
	if err != nil {
		return ValidatorAddr{}, fmt.Errorf("%w: %w", errValidatorAddrRefused, err)
	}
	if !allowLocal && utils.IsLoopbackOrLinkLocalURL(url.URL{Host: addr.HostPort.String()}) {
		return ValidatorAddr{}, fmt.Errorf("%w: loopback or link-local host", errValidatorAddrRefused)
	}
	return addr, nil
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
