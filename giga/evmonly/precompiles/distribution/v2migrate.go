package distribution

import (
	"fmt"

	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/solstorage"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/v2migration"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	distrtypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/distribution/types"
)

// Each Migrate function below converts a V2 x/distribution record to the slots
// of one DistributionStorage variable, given the accounts V2 keys the record by.
// They read no state. Amounts must be usei, and are truncated to whole wei.

// MigrateCommunityPool converts the fee pool to communityPool.
func MigrateCommunityPool(p distrtypes.FeePool) ([]v2migration.Write, error) {
	pool, err := v2migration.CoinsWei(p.CommunityPool)
	if err != nil {
		return nil, err
	}
	rec := v2migration.NewRecorder()
	newStore(rec).setCommunityPool(pool)
	return rec.Writes(), nil
}

// MigratePreviousProposer converts the operator of the previous proposer, which
// V2 stores by consensus address, to previousProposer.
func MigratePreviousProposer(operator sdk.ValAddress, resolve v2migration.AddressResolver) ([]v2migration.Write, error) {
	val, err := resolve(sdk.AccAddress(operator))
	if err != nil {
		return nil, err
	}
	rec := v2migration.NewRecorder()
	newStore(rec).SetAddressAt(solstorage.Slot(slotPreviousProposer), 0, val)
	return rec.Writes(), nil
}

// MigrateValidatorOutstandingRewards converts validator's outstanding rewards to
// its validatorOutstandingRewards entry.
func MigrateValidatorOutstandingRewards(validator sdk.ValAddress, r distrtypes.ValidatorOutstandingRewards, resolve v2migration.AddressResolver) ([]v2migration.Write, error) {
	val, err := resolve(sdk.AccAddress(validator))
	if err != nil {
		return nil, err
	}
	rewards, err := v2migration.CoinsWei(r.Rewards)
	if err != nil {
		return nil, err
	}
	rec := v2migration.NewRecorder()
	newStore(rec).setOutstandingRewards(val, rewards)
	return rec.Writes(), nil
}

// MigrateDelegatorWithdrawAddr converts delegator's withdraw address to its
// delegatorWithdrawAddr entry, or to nothing when it is delegator itself.
func MigrateDelegatorWithdrawAddr(delegator, withdrawAddr sdk.AccAddress, resolve v2migration.AddressResolver) ([]v2migration.Write, error) {
	del, err := resolve(delegator)
	if err != nil {
		return nil, err
	}
	payee, err := resolve(withdrawAddr)
	if err != nil {
		return nil, err
	}
	rec := v2migration.NewRecorder()
	newStore(rec).setWithdrawAddress(del, payee)
	return rec.Writes(), nil
}

// MigrateDelegatorStartingInfo converts the starting info of delegator's
// delegation to validator to its delegatorStartingInfo entry.
func MigrateDelegatorStartingInfo(validator sdk.ValAddress, delegator sdk.AccAddress, info distrtypes.DelegatorStartingInfo, resolve v2migration.AddressResolver) ([]v2migration.Write, error) {
	val, err := resolve(sdk.AccAddress(validator))
	if err != nil {
		return nil, err
	}
	del, err := resolve(delegator)
	if err != nil {
		return nil, err
	}
	// withdrawDelegationRewards takes a zero previous period to mean there is no
	// starting info.
	if info.PreviousPeriod == 0 {
		return nil, fmt.Errorf("%w: starting info of %s to %s has no previous period", v2migration.ErrInvalidRecord, delegator, validator)
	}
	stake, err := v2migration.DecWei(info.Stake)
	if err != nil {
		return nil, err
	}
	rec := v2migration.NewRecorder()
	newStore(rec).setStartingInfo(val, del, startingInfo{previousPeriod: info.PreviousPeriod, height: info.Height, stake: stake})
	return rec.Writes(), nil
}

// MigrateValidatorHistoricalRewards converts validator's historical rewards for
// period to its validatorHistoricalRewards entry.
func MigrateValidatorHistoricalRewards(validator sdk.ValAddress, period uint64, r distrtypes.ValidatorHistoricalRewards, resolve v2migration.AddressResolver) ([]v2migration.Write, error) {
	val, err := resolve(sdk.AccAddress(validator))
	if err != nil {
		return nil, err
	}
	ratio, err := v2migration.Ratio(r.CumulativeRewardRatio)
	if err != nil {
		return nil, err
	}
	rec := v2migration.NewRecorder()
	newStore(rec).setHistoricalRewards(val, period, historicalRewards{cumulativeRewardRatio: ratio, referenceCount: r.ReferenceCount})
	return rec.Writes(), nil
}

// MigrateValidatorCurrentRewards converts validator's current rewards to its
// validatorCurrentRewards entry.
func MigrateValidatorCurrentRewards(validator sdk.ValAddress, r distrtypes.ValidatorCurrentRewards, resolve v2migration.AddressResolver) ([]v2migration.Write, error) {
	val, err := resolve(sdk.AccAddress(validator))
	if err != nil {
		return nil, err
	}
	rewards, err := v2migration.CoinsWei(r.Rewards)
	if err != nil {
		return nil, err
	}
	rec := v2migration.NewRecorder()
	newStore(rec).setCurrentRewards(val, currentRewards{rewards: rewards, period: r.Period})
	return rec.Writes(), nil
}

// MigrateValidatorAccumulatedCommission converts validator's accumulated
// commission to its validatorAccumulatedCommission entry.
func MigrateValidatorAccumulatedCommission(validator sdk.ValAddress, c distrtypes.ValidatorAccumulatedCommission, resolve v2migration.AddressResolver) ([]v2migration.Write, error) {
	val, err := resolve(sdk.AccAddress(validator))
	if err != nil {
		return nil, err
	}
	commission, err := v2migration.CoinsWei(c.Commission)
	if err != nil {
		return nil, err
	}
	rec := v2migration.NewRecorder()
	newStore(rec).setAccumulatedCommission(val, commission)
	return rec.Writes(), nil
}

// MigrateValidatorSlashEvent converts validator's slash event at height to the
// index-th of its validatorSlashEvents, counting from 0, and their new length.
// Events must be indexed in height order.
func MigrateValidatorSlashEvent(validator sdk.ValAddress, height uint64, e distrtypes.ValidatorSlashEvent, index uint64, resolve v2migration.AddressResolver) ([]v2migration.Write, error) {
	val, err := resolve(sdk.AccAddress(validator))
	if err != nil {
		return nil, err
	}
	fraction, err := v2migration.Fraction(e.Fraction)
	if err != nil {
		return nil, err
	}
	rec := v2migration.NewRecorder()
	s := newStore(rec)
	s.SetWord(slashEventsBase(val), solstorage.Slot(index))
	rec.Baseline()
	if err := s.appendSlashEvent(val, slashEvent{height: height, validatorPeriod: e.ValidatorPeriod, fraction: fraction}); err != nil {
		return nil, err
	}
	return rec.Writes(), nil
}
