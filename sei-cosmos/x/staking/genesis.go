package staking

import (
	"fmt"
	"log"

	abci "github.com/sei-protocol/sei-chain/sei-tendermint/abci/types"

	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/utils"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/keeper"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/types"
)

// InitGenesis sets the pool and parameters for the provided keeper.  For each
// validator in data, it sets that validator in the keeper along with manually
// setting the indexes. In addition, it also sets any delegations found in
// data. Finally, it updates the bonded validators.
// Returns final validator set after applying all declaration and delegations
func InitGenesis(
	ctx sdk.Context, keeper keeper.Keeper, accountKeeper types.AccountKeeper,
	bankKeeper types.BankKeeper, data *types.GenesisState,
) (res []abci.ValidatorUpdate) {
	bondedTokens := sdk.ZeroInt()
	notBondedTokens := sdk.ZeroInt()

	// We need to pretend to be "n blocks before genesis", where "n" is the
	// validator update delay, so that e.g. slashing periods are correctly
	// initialized for the validator set e.g. with a one-block offset - the
	// first TM block is at height 1, so state updates applied from
	// genesis.json are in block 0.
	ctx = ctx.WithBlockHeight(1 - sdk.ValidatorUpdateDelay)

	keeper.SetParams(ctx, data.Params)
	keeper.SetLastTotalPower(ctx, data.LastTotalPower)

	for _, validator := range data.Validators {
		keeper.SetValidator(ctx, validator)

		// Manually set indices for the first time
		_ = keeper.SetValidatorByConsAddr(ctx, validator)
		keeper.SetValidatorByPowerIndex(ctx, validator)

		// Call the creation hook if not exported
		if !data.Exported {
			keeper.AfterValidatorCreated(ctx, validator.GetOperator())
		}

		// update timeslice if necessary
		if validator.IsUnbonding() {
			keeper.InsertUnbondingValidatorQueue(ctx, validator)
		}

		switch validator.GetStatus() {
		case types.Bonded:
			bondedTokens = bondedTokens.Add(validator.GetTokens())
		case types.Unbonding, types.Unbonded:
			notBondedTokens = notBondedTokens.Add(validator.GetTokens())
		default:
			panic("invalid validator status")
		}
	}

	for _, delegation := range data.Delegations {
		delegatorAddress := sdk.MustAccAddressFromBech32(delegation.DelegatorAddress)

		// Call the before-creation hook if not exported
		if !data.Exported {
			keeper.BeforeDelegationCreated(ctx, delegatorAddress, delegation.GetValidatorAddr())
		}

		keeper.SetDelegation(ctx, delegation)
		// Call the after-modification hook if not exported
		if !data.Exported {
			keeper.AfterDelegationModified(ctx, delegatorAddress, delegation.GetValidatorAddr())
		}
	}

	if _, err := keeper.MigrateDelegationByValIndex(ctx); err != nil {
		panic(err)
	}

	for _, ubd := range data.UnbondingDelegations {
		keeper.SetUnbondingDelegation(ctx, ubd)

		for _, entry := range ubd.Entries {
			keeper.InsertUBDQueue(ctx, ubd, entry.CompletionTime)
			notBondedTokens = notBondedTokens.Add(entry.Balance)
		}
	}

	for _, red := range data.Redelegations {
		keeper.SetRedelegation(ctx, red)

		for _, entry := range red.Entries {
			keeper.InsertRedelegationQueue(ctx, red, entry.CompletionTime)
		}
	}

	bondedCoins := sdk.NewCoins(sdk.NewCoin(data.Params.BondDenom, bondedTokens))
	notBondedCoins := sdk.NewCoins(sdk.NewCoin(data.Params.BondDenom, notBondedTokens))

	// check if the unbonded and bonded pools accounts exists
	bondedPool := keeper.GetBondedPool(ctx)
	if bondedPool == nil {
		panic(fmt.Sprintf("%s module account has not been set", types.BondedPoolName))
	}
	// TODO remove with genesis 2-phases refactor https://github.com/cosmos/cosmos-sdk/issues/2862
	bondedBalance := bankKeeper.GetAllBalances(ctx, bondedPool.GetAddress())
	if bondedBalance.IsZero() {
		accountKeeper.SetModuleAccount(ctx, bondedPool)
	}
	// if balance is different from bonded coins panic because genesis is most likely malformed
	if !bondedBalance.IsEqual(bondedCoins) {
		panic(fmt.Sprintf("bonded pool balance is different from bonded coins: %s <-> %s", bondedBalance, bondedCoins))
	}
	notBondedPool := keeper.GetNotBondedPool(ctx)
	if notBondedPool == nil {
		panic(fmt.Sprintf("%s module account has not been set", types.NotBondedPoolName))
	}

	notBondedBalance := bankKeeper.GetAllBalances(ctx, notBondedPool.GetAddress())
	if notBondedBalance.IsZero() {
		accountKeeper.SetModuleAccount(ctx, notBondedPool)
	}
	// if balance is different from non bonded coins panic because genesis is most likely malformed
	if !notBondedBalance.IsEqual(notBondedCoins) {
		panic(fmt.Sprintf("not bonded pool balance is different from not bonded coins: %s <-> %s", notBondedBalance, notBondedCoins))
	}
	if err := validateConsKeyGenesis(data); err != nil {
		panic(err)
	}
	if err := keeper.InitConsKeyGenesis(ctx, data); err != nil {
		panic(err)
	}
	keeper.InitKeyTransitionGenesis(ctx, data)

	// don't need to run Tendermint updates if we exported
	if data.Exported {
		for _, lv := range data.LastValidatorPowers {
			valAddr, err := sdk.ValAddressFromBech32(lv.Address)
			if err != nil {
				panic(err)
			}
			keeper.SetLastValidatorPower(ctx, valAddr, lv.Power)
			validator, found := keeper.GetValidator(ctx, valAddr)

			if !found {
				panic(fmt.Sprintf("validator %s not found", lv.Address))
			}

			update := validator.ABCIValidatorUpdate(keeper.PowerReduction(ctx))
			update.Power = lv.Power // keep the next-val-set offset, use the last power for the first block
			res = append(res, abci.ValidatorUpdate{
				PubKey: update.PubKey,
				Power:  update.Power,
			})
		}
	} else {
		var err error
		legacyUpdates, err := keeper.ApplyAndReturnValidatorSetUpdates(ctx)
		if err != nil {
			log.Fatal(err)
		}
		res = utils.Map(legacyUpdates, func(v abci.ValidatorUpdate) abci.ValidatorUpdate {
			return abci.ValidatorUpdate{
				PubKey: v.PubKey,
				Power:  v.Power,
			}
		})
	}

	return res
}

// ValidateGenesis validates the provided staking genesis state to ensure the
// expected invariants holds. (i.e. params in correct bounds, no duplicate validators)
func ValidateGenesis(data *types.GenesisState) error {
	if err := validateGenesisStateValidators(data.Validators); err != nil {
		return err
	}
	if err := validateConsKeyGenesis(data); err != nil {
		return err
	}

	return data.Params.Validate()
}

// validateConsKeyGenesis checks data's key commit cutoff height, key
// transition state and key commitments.
func validateConsKeyGenesis(data *types.GenesisState) error {
	if data.KeyCommitCutoffHeight < 0 {
		return fmt.Errorf("negative key commit cutoff height %d", data.KeyCommitCutoffHeight)
	}
	if err := validateKeyTransitionGenesis(data); err != nil {
		return err
	}
	return validateGenesisCommitments(data.Validators, data.ConsPubKeyCommitments)
}

// validateKeyTransitionGenesis checks data's scheduled key transition, removal
// heights and key transition notices.
func validateKeyTransitionGenesis(data *types.GenesisState) error {
	if t := data.KeyTransition; t != nil {
		if err := types.ValidatePubKeyTypes(t.PubKeyTypes); err != nil {
			return err
		}
		if !types.KeepsActivatableConsPubKeyType(t.PubKeyTypes) {
			return fmt.Errorf("key transition keeps no committable consensus key type")
		}
		if t.SwitchTime.IsZero() {
			return fmt.Errorf("key transition without a switch time")
		}
		if t.Widened {
			return fmt.Errorf("key transition widened before genesis")
		}
	}
	if data.MinKeyTransitionNotice < 0 {
		return fmt.Errorf("negative minimum key transition notice %s", data.MinKeyTransitionNotice)
	}
	if f := data.KeyTransitionNoticeFloor; f.Last < 0 || f.Floor < 0 {
		return fmt.Errorf("negative key transition notice floor %s or last notice %s", f.Floor, f.Last)
	}
	for _, r := range data.ConsPubKeyTypeRemovals {
		if err := types.ValidatePubKeyTypes([]string{r.PubKeyType}); err != nil {
			return err
		}
		if r.Height <= 0 {
			return fmt.Errorf("removal height %d of %s is not positive", r.Height, r.PubKeyType)
		}
	}
	return nil
}

// validateGenesisCommitments checks the invariants CommitConsPubKey keeps: each
// entry names a genesis validator once, holds at most MaxConsPubKeyCommitments
// keys at non-negative heights, commits only to its active key or a committable
// scheme, and no consensus address is committed twice or used by another
// validator's active key.
func validateGenesisCommitments(validators []types.Validator, commitments []types.ValidatorConsPubKeyCommitments) error {
	active := make(map[string]string, len(validators))
	owner := make(map[string]string, len(validators))
	for _, val := range validators {
		consAddr, err := val.GetConsAddr()
		if err != nil {
			return err
		}
		active[val.OperatorAddress] = consAddr.String()
		if _, ok := owner[consAddr.String()]; !ok {
			owner[consAddr.String()] = val.OperatorAddress
		}
	}
	seen := make(map[string]bool, len(commitments))
	for _, vc := range commitments {
		activeAddr, ok := active[vc.ValidatorAddress]
		if !ok {
			return fmt.Errorf("key commitments for %s, which is not a genesis validator", vc.ValidatorAddress)
		}
		if seen[vc.ValidatorAddress] {
			return fmt.Errorf("duplicate key commitments for %s", vc.ValidatorAddress)
		}
		seen[vc.ValidatorAddress] = true
		listed := make(map[string]bool, len(vc.Commitments)+1)
		for _, c := range vc.Commitments {
			pk, err := c.PubKey()
			if err != nil {
				return err
			}
			if c.Height < 0 {
				return fmt.Errorf("%s has a key committed at negative height %d", vc.ValidatorAddress, c.Height)
			}
			consAddr := sdk.ConsAddress(pk.Address()).String()
			if listed[consAddr] {
				return fmt.Errorf("%s commits to %s twice", vc.ValidatorAddress, consAddr)
			}
			listed[consAddr] = true
			if consAddr != activeAddr && !types.IsConsPubKeyCommittable(pk.Type()) {
				return fmt.Errorf("%s has a committed %s key, which is not committable", vc.ValidatorAddress, pk.Type())
			}
			if other, ok := owner[consAddr]; ok && other != vc.ValidatorAddress {
				return fmt.Errorf("consensus address %s is committed by %s and used by %s", consAddr, vc.ValidatorAddress, other)
			}
			owner[consAddr] = vc.ValidatorAddress
		}
		// The active key counts as committed whether or not it is listed.
		listed[activeAddr] = true
		if len(listed) > types.MaxConsPubKeyCommitments {
			return fmt.Errorf("%s has %d key commitments, more than %d", vc.ValidatorAddress, len(listed), types.MaxConsPubKeyCommitments)
		}
	}
	return nil
}

func validateGenesisStateValidators(validators []types.Validator) error {
	addrMap := make(map[string]bool, len(validators))

	for i := 0; i < len(validators); i++ {
		val := validators[i]
		consPk, err := val.ConsPubKey()
		if err != nil {
			return err
		}

		strKey := string(consPk.Bytes())

		if _, ok := addrMap[strKey]; ok {
			consAddr, err := val.GetConsAddr()
			if err != nil {
				return err
			}
			return fmt.Errorf("duplicate validator in genesis state: moniker %v, address %v", val.Description.Moniker, consAddr)
		}

		if val.Jailed && val.IsBonded() {
			consAddr, err := val.GetConsAddr()
			if err != nil {
				return err
			}
			return fmt.Errorf("validator is bonded and jailed in genesis state: moniker %v, address %v", val.Description.Moniker, consAddr)
		}

		if val.DelegatorShares.IsZero() && !val.IsUnbonding() {
			return fmt.Errorf("bonded/unbonded genesis validator cannot have zero delegator shares, validator: %v", val)
		}

		addrMap[strKey] = true
	}

	return nil
}
