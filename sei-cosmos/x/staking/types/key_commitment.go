package types

import (
	"errors"
	"fmt"
	"slices"

	codectypes "github.com/sei-protocol/sei-chain/sei-cosmos/codec/types"
	cryptocodec "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/codec"
	cryptotypes "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/types"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	tmcrypto "github.com/sei-protocol/sei-chain/sei-tendermint/crypto"
	tmtypes "github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

// MaxConsPubKeyCommitments is the most consensus keys a validator may have
// committed, its active key included.
const MaxConsPubKeyCommitments = 4

// ConsKeyVerifyGas is the gas a key operation signature's verification costs,
// by key type.
var ConsKeyVerifyGas = map[string]uint64{
	// Scaled by verify time from the ed25519 transaction signature cost.
	tmtypes.ABCIPubKeyTypeEd25519:        590,
	tmtypes.ABCIPubKeyTypeMLDSA44:        1_700,
	tmtypes.ABCIPubKeyTypeMLDSA65:        2_600,
	tmtypes.ABCIPubKeyTypeMLDSA87:        4_300,
	tmtypes.ABCIPubKeyTypeSLHDSASHA2128s: 3_700,
}

// KeyOpMessage returns the SIP-5 message of kind for a key operation of the
// validator at valAddr on chainID at key operation sequence: oldConsAddr is
// the validator's active key's address, empty on creation, and pk the key the
// operation names.
func KeyOpMessage(kind byte, chainID string, valAddr sdk.ValAddress, oldConsAddr sdk.ConsAddress, sequence uint64, pk cryptotypes.PubKey) ([]byte, error) {
	tmPk, err := cryptocodec.ToTmPubKeyInterface(pk)
	if err != nil {
		return nil, err
	}
	return tmcrypto.ValidatorKeyMessage(kind, chainID, valAddr, oldConsAddr, sequence, tmPk)
}

// VerifyKeyOpSignature reports whether sig is pk's signature over msg, a key
// operation message, which consensus keys sign without the consensus signing
// envelope.
func VerifyKeyOpSignature(pk cryptotypes.PubKey, msg, sig []byte) bool {
	tmPk, err := cryptocodec.ToTmPubKeyInterface(pk)
	if err != nil {
		return false
	}
	s, err := tmcrypto.SigFromBytes(sig)
	if err != nil {
		return false
	}
	return tmPk.VerifyRaw(msg, s) == nil
}

// CommittableConsPubKeyTypes are the consensus key schemes a validator may commit to.
var CommittableConsPubKeyTypes = []string{
	tmtypes.ABCIPubKeyTypeMLDSA44,
	tmtypes.ABCIPubKeyTypeMLDSA65,
	tmtypes.ABCIPubKeyTypeMLDSA87,
	tmtypes.ABCIPubKeyTypeSLHDSASHA2128s,
}

// NeedsConsPubKeyProof reports whether creating a validator with a key of
// keyType needs the key's signature over the creation sign bytes.
func NeedsConsPubKeyProof(keyType string) bool {
	return IsConsPubKeyCommittable(keyType)
}

// IsConsPubKeyCommittable reports whether a validator may commit to a key of keyType.
func IsConsPubKeyCommittable(keyType string) bool {
	return slices.Contains(CommittableConsPubKeyTypes, keyType)
}

// IsConsPubKeyActivatable reports whether a validator may switch to a key of
// keyType committed at height, by activation or automatically: a committable
// scheme that is eligible under the schemes allowed and cutoff.
func IsConsPubKeyActivatable(keyType string, height int64, allowed []string, cutoff int64) bool {
	return IsConsPubKeyCommittable(keyType) && IsConsPubKeyEligible(keyType, height, allowed, cutoff)
}

// IsConsPubKeyEligible reports whether a key of keyType committed at height may
// be active under the schemes allowed and cutoff, where a zero cutoff admits
// keys committed at any height.
func IsConsPubKeyEligible(keyType string, height int64, allowed []string, cutoff int64) bool {
	if cutoff != 0 && height >= cutoff {
		return false
	}
	return slices.Contains(allowed, keyType)
}

// UnpackInterfaces implements UnpackInterfacesMessage.UnpackInterfaces
func (c ConsPubKeyCommitment) UnpackInterfaces(unpacker codectypes.AnyUnpacker) error {
	var pk cryptotypes.PubKey
	return unpacker.UnpackAny(c.Pubkey, &pk)
}

// PubKey returns the committed key.
func (c ConsPubKeyCommitment) PubKey() (cryptotypes.PubKey, error) {
	if c.Pubkey == nil {
		return nil, errors.New("commitment has no public key")
	}
	pk, ok := c.Pubkey.GetCachedValue().(cryptotypes.PubKey)
	if !ok {
		return nil, fmt.Errorf("expecting cryptotypes.PubKey, got %T", c.Pubkey.GetCachedValue())
	}
	return pk, nil
}
