package types

import (
	"fmt"
	"slices"
	"strings"
	"time"

	sdkerrors "github.com/sei-protocol/sei-chain/sei-cosmos/types/errors"
	tmtypes "github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

// ProposalTypeKeyTransition is the governance proposal type of KeyTransitionProposal.
const ProposalTypeKeyTransition = "KeyTransition"

const (
	maxProposalTitleLength       = 140
	maxProposalDescriptionLength = 10000
)

// NewKeyTransitionProposal creates a KeyTransitionProposal.
func NewKeyTransitionProposal(title, description string, pubKeyTypes []string, switchTime time.Time) *KeyTransitionProposal {
	return &KeyTransitionProposal{Title: title, Description: description, PubKeyTypes: pubKeyTypes, SwitchTime: switchTime}
}

// IsWithdrawal reports whether the proposal withdraws the scheduled key
// transition.
func (p *KeyTransitionProposal) IsWithdrawal() bool { return len(p.PubKeyTypes) == 0 }

// GetTitle returns the proposal's title.
func (p *KeyTransitionProposal) GetTitle() string { return p.Title }

// GetDescription returns the proposal's description.
func (p *KeyTransitionProposal) GetDescription() string { return p.Description }

// ProposalRoute returns the route of the proposal's handler.
func (p *KeyTransitionProposal) ProposalRoute() string { return RouterKey }

// ProposalType returns ProposalTypeKeyTransition.
func (p *KeyTransitionProposal) ProposalType() string { return ProposalTypeKeyTransition }

// ValidateBasic requires a title, a description, and either a list of distinct
// known consensus key types and a switch time, or neither.
func (p *KeyTransitionProposal) ValidateBasic() error {
	switch {
	case strings.TrimSpace(p.Title) == "":
		return sdkerrors.Wrap(ErrInvalidKeyTransition, "empty title")
	case len(p.Title) > maxProposalTitleLength:
		return sdkerrors.Wrapf(ErrInvalidKeyTransition, "title longer than %d", maxProposalTitleLength)
	case len(p.Description) == 0:
		return sdkerrors.Wrap(ErrInvalidKeyTransition, "empty description")
	case len(p.Description) > maxProposalDescriptionLength:
		return sdkerrors.Wrapf(ErrInvalidKeyTransition, "description longer than %d", maxProposalDescriptionLength)
	case p.IsWithdrawal():
		if !p.SwitchTime.IsZero() {
			return sdkerrors.Wrap(ErrInvalidKeyTransition, "switch time without consensus key types")
		}
		return nil
	case p.SwitchTime.IsZero():
		return sdkerrors.Wrap(ErrInvalidKeyTransition, "no switch time")
	}
	return ValidatePubKeyTypes(p.PubKeyTypes)
}

// String returns the proposal in a human-readable form.
func (p *KeyTransitionProposal) String() string {
	return fmt.Sprintf("Key Transition Proposal:\n  Title:         %s\n  Description:   %s\n  PubKeyTypes:   %s\n  Switch Time:   %s\n",
		p.Title, p.Description, strings.Join(p.PubKeyTypes, ","), p.SwitchTime.UTC().Format(time.RFC3339))
}

// ValidatePubKeyTypes requires a nonempty list of distinct known consensus key types.
func ValidatePubKeyTypes(types []string) error {
	if len(types) == 0 {
		return sdkerrors.Wrap(ErrInvalidKeyTransition, "no consensus key types")
	}
	seen := map[string]bool{}
	for _, t := range types {
		if _, ok := tmtypes.ABCIPubKeyTypesToNames[t]; !ok {
			return sdkerrors.Wrapf(ErrInvalidKeyTransition, "unknown consensus key type %q", t)
		}
		if seen[t] {
			return sdkerrors.Wrapf(ErrInvalidKeyTransition, "duplicate consensus key type %q", t)
		}
		seen[t] = true
	}
	return nil
}

// IsClassicalConsPubKeyType reports whether keyType is classical: a scheme no
// validator may commit to, which a key transition may keep but never add.
func IsClassicalConsPubKeyType(keyType string) bool {
	return !IsConsPubKeyCommittable(keyType)
}

// KeepsActivatableConsPubKeyType reports whether keyTypes holds a committable
// scheme, which validators can switch to once it is allowed.
func KeepsActivatableConsPubKeyType(keyTypes []string) bool {
	return slices.ContainsFunc(keyTypes, IsConsPubKeyCommittable)
}
