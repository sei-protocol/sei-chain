package types

import (
	"errors"
	"fmt"

	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// sigDomainPrefix starts the ed25519 context string of every SigDomain.
const sigDomainPrefix = "sei_giga_autobahn/"

// SigDomain is the signing domain of one chain. Autobahn messages and QCs signed under one
// SigDomain do not verify under another.
type SigDomain struct {
	utils.ReadOnly
	chainID string
	tag     ed25519.Tag
}

// NewSigDomain returns the signing domain of the chain with chainID. It returns an error for an
// empty chain ID and for a chain ID too long for an ed25519 context string.
func NewSigDomain(chainID string) (SigDomain, error) {
	if chainID == "" {
		return SigDomain{}, errors.New("empty chain ID")
	}
	tag, err := ed25519.NewTag(sigDomainPrefix + chainID)
	if err != nil {
		return SigDomain{}, fmt.Errorf("chain ID %q: %w", chainID, err)
	}
	return SigDomain{chainID: chainID, tag: tag}, nil
}

// ChainID returns the chain ID of the domain.
func (d SigDomain) ChainID() string { return d.chainID }

// String returns a log-friendly representation.
func (d SigDomain) String() string { return fmt.Sprintf("SigDomain(%q)", d.chainID) }

// errZeroSigDomain is returned when a signature is checked under the zero SigDomain.
var errZeroSigDomain = errors.New("zero SigDomain")

// checkTag returns the ed25519 tag of d, or an error for the zero SigDomain.
func (d SigDomain) checkTag() (ed25519.Tag, error) {
	if d.chainID == "" {
		return ed25519.Tag{}, errZeroSigDomain
	}
	return d.tag, nil
}
