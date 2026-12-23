package processblock

import (
	"fmt"
	"time"

	cryptotypes "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/types"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	slashingtypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/slashing/types"
	stakingtypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/types"
)

// NewValidator creates an unbonded validator whose operator account has no
// signing key in the harness.
func (a *App) NewValidator() sdk.ValAddress {
	key := GenerateRandomPubKey()
	address := sdk.AccAddress(key.Address())
	a.AccountKeeper.SetAccount(a.Ctx(), a.AccountKeeper.NewAccountWithAddress(a.Ctx(), address))
	return a.newValidator(sdk.ValAddress(address), key)
}

// NewSignableValidator creates an unbonded validator with consensus key consKey
// whose operator is a new signable account, so transactions from the operator
// can be signed with Sign.
func (a *App) NewSignableValidator(name string, consKey cryptotypes.PubKey) sdk.ValAddress {
	return a.newValidator(sdk.ValAddress(a.NewSignableAccount(name)), consKey)
}

func (a *App) newValidator(valAddress sdk.ValAddress, key cryptotypes.PubKey) sdk.ValAddress {
	ctx := a.Ctx()
	consAddress := sdk.ConsAddress(key.Address())
	validator, err := stakingtypes.NewValidator(valAddress, key, stakingtypes.NewDescription(
		generateRandomStringOfLength(4),
		generateRandomStringOfLength(4),
		generateRandomStringOfLength(8),
		generateRandomStringOfLength(8),
		generateRandomStringOfLength(16),
	))
	if err != nil {
		panic(err)
	}
	a.StakingKeeper.SetValidator(ctx, validator)
	if err := a.StakingKeeper.SetValidatorByConsAddr(ctx, validator); err != nil {
		panic(err)
	}
	a.StakingKeeper.SetNewValidatorByPowerIndex(ctx, validator)
	a.StakingKeeper.AfterValidatorCreated(ctx, validator.GetOperator())
	signingInfo := slashingtypes.NewValidatorSigningInfo(
		consAddress,
		0,
		0,
		time.Unix(0, 0),
		false,
		0,
	)
	a.SlashingKeeper.SetValidatorSigningInfo(ctx, consAddress, signingInfo)
	return valAddress
}

func (a *App) NewDelegation(delegator sdk.AccAddress, validator sdk.ValAddress, amount int64) {
	ctx := a.Ctx()
	val, found := a.StakingKeeper.GetValidator(ctx, validator)
	if !found {
		panic(fmt.Sprintf("validator %s not found", validator))
	}
	_, err := a.StakingKeeper.Delegate(ctx, delegator, sdk.NewInt(amount), stakingtypes.Unbonded, val, true)
	if err != nil {
		panic(err)
	}
}
