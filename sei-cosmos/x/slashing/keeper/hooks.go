package keeper

import (
	"time"

	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto"

	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/slashing/types"
)

func (k Keeper) AfterValidatorBonded(ctx sdk.Context, address sdk.ConsAddress, _ sdk.ValAddress) {
	// Update the signing info start height or create a new signing info
	_, found := k.GetValidatorSigningInfo(ctx, address)
	if !found {
		signingInfo := types.NewValidatorSigningInfo(
			address,
			ctx.BlockHeight(),
			0,
			time.Unix(0, 0),
			false,
			0,
		)
		k.SetValidatorSigningInfo(ctx, address, signingInfo)
	}
}

// AfterValidatorCreated adds the address-pubkey relation when a validator is created.
func (k Keeper) AfterValidatorCreated(ctx sdk.Context, valAddr sdk.ValAddress) error {
	validator := k.sk.Validator(ctx, valAddr)
	consPk, err := validator.ConsPubKey()
	if err != nil {
		return err
	}

	if err := k.AddPubkey(ctx, consPk); err != nil {
		return err
	}

	return nil
}

// AfterValidatorRemoved deletes the address-pubkey relation when a validator is removed,
func (k Keeper) AfterValidatorRemoved(ctx sdk.Context, address sdk.ConsAddress) {
	k.deleteAddrPubkeyRelation(ctx, crypto.Address(address))
}

// AfterValidatorConsKeyUpdated moves the validator's signing info and missed
// blocks to its new consensus address and records the new address-pubkey relation.
func (k Keeper) AfterValidatorConsKeyUpdated(ctx sdk.Context, oldConsAddr, newConsAddr sdk.ConsAddress, valAddr sdk.ValAddress) error {
	consPk, err := k.sk.Validator(ctx, valAddr).ConsPubKey()
	if err != nil {
		return err
	}
	if err := k.AddPubkey(ctx, consPk); err != nil {
		return err
	}
	k.deleteAddrPubkeyRelation(ctx, crypto.Address(oldConsAddr))

	store := ctx.KVStore(k.storeKey)
	if info, found := k.GetValidatorSigningInfo(ctx, oldConsAddr); found {
		info.Address = newConsAddr.String()
		k.SetValidatorSigningInfo(ctx, newConsAddr, info)
		store.Delete(types.ValidatorSigningInfoKey(oldConsAddr))
	}
	if missed, found := k.GetValidatorMissedBlocks(ctx, oldConsAddr); found {
		missed.Address = newConsAddr.String()
		k.SetValidatorMissedBlocks(ctx, newConsAddr, missed)
		k.ClearValidatorMissedBlockBitArray(ctx, oldConsAddr)
	}
	return nil
}

// currentConsAddr returns the consensus address addr's validator holds now,
// which differs from addr after a consensus key rotation.
func (k Keeper) currentConsAddr(ctx sdk.Context, addr sdk.ConsAddress) sdk.ConsAddress {
	validator := k.sk.ValidatorByConsAddr(ctx, addr)
	if validator == nil {
		return addr
	}
	current, err := validator.GetConsAddr()
	if err != nil {
		return addr
	}
	return current
}

// Hooks wrapper struct for slashing keeper
type Hooks struct {
	k Keeper
}

var _ types.StakingHooks = Hooks{}

// Return the wrapper struct
func (k Keeper) Hooks() Hooks {
	return Hooks{k}
}

// Implements sdk.ValidatorHooks
func (h Hooks) AfterValidatorBonded(ctx sdk.Context, consAddr sdk.ConsAddress, valAddr sdk.ValAddress) {
	h.k.AfterValidatorBonded(ctx, consAddr, valAddr)
}

// Implements sdk.ValidatorHooks
func (h Hooks) AfterValidatorRemoved(ctx sdk.Context, consAddr sdk.ConsAddress, _ sdk.ValAddress) {
	h.k.AfterValidatorRemoved(ctx, consAddr)
}

// Implements sdk.ValidatorHooks
func (h Hooks) AfterValidatorCreated(ctx sdk.Context, valAddr sdk.ValAddress) {
	_ = h.k.AfterValidatorCreated(ctx, valAddr)
}

func (h Hooks) AfterValidatorBeginUnbonding(_ sdk.Context, _ sdk.ConsAddress, _ sdk.ValAddress)  {}
func (h Hooks) BeforeValidatorModified(_ sdk.Context, _ sdk.ValAddress)                          {}
func (h Hooks) BeforeDelegationCreated(_ sdk.Context, _ sdk.AccAddress, _ sdk.ValAddress)        {}
func (h Hooks) BeforeDelegationSharesModified(_ sdk.Context, _ sdk.AccAddress, _ sdk.ValAddress) {}
func (h Hooks) BeforeDelegationRemoved(_ sdk.Context, _ sdk.AccAddress, _ sdk.ValAddress)        {}
func (h Hooks) AfterDelegationModified(_ sdk.Context, _ sdk.AccAddress, _ sdk.ValAddress)        {}
func (h Hooks) BeforeValidatorSlashed(_ sdk.Context, _ sdk.ValAddress, _ sdk.Dec)                {}

func (h Hooks) AfterValidatorConsKeyUpdated(ctx sdk.Context, oldConsAddr, newConsAddr sdk.ConsAddress, valAddr sdk.ValAddress) {
	if err := h.k.AfterValidatorConsKeyUpdated(ctx, oldConsAddr, newConsAddr, valAddr); err != nil {
		panic(err)
	}
}
