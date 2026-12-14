package types

import (
	"fmt"
	"strings"

	sdkerrors "github.com/sei-protocol/sei-chain/sei-cosmos/types/errors"
)

// ErrAssociateDeprecated is returned by the MsgAssociate handler.
var ErrAssociateDeprecated = sdkerrors.Register(ModuleName, 2, "MsgAssociate is deprecated")

// ErrRegisterPointerDeprecated is returned by the MsgRegisterPointer handler.
var ErrRegisterPointerDeprecated = sdkerrors.Register(ModuleName, 3, "MsgRegisterPointer is deprecated")

// ErrPointerProposalDeprecated is returned by every pointer governance proposal.
var ErrPointerProposalDeprecated = sdkerrors.Register(ModuleName, 4, "pointer governance proposals are deprecated")

// ErrCWPointerRetired is returned by every lookup of a pointer to or from a CW20, CW721 or
// CW1155 contract.
var ErrCWPointerRetired = sdkerrors.Register(ModuleName, 5, "pointers to and from CW20, CW721 and CW1155 contracts are retired")

type AssociationMissingErr struct {
	Address string
}

func NewAssociationMissingErr(address string) AssociationMissingErr {
	return AssociationMissingErr{Address: address}
}

func (e AssociationMissingErr) Error() string {
	return fmt.Sprintf("address %s is not linked", e.Address)
}

func (e AssociationMissingErr) AddressType() string {
	if strings.HasPrefix(e.Address, "0x") {
		return "evm"
	}
	return "sei"
}
