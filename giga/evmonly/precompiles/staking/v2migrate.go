package staking

import (
	"fmt"
	"math/big"
	"slices"
	"time"

	"github.com/ethereum/go-ethereum/common"

	chainparams "github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/params"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/solstorage"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/v2migration"
	"github.com/sei-protocol/sei-chain/sei-cosmos/crypto/keys/ed25519"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	stakingtypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/types"
)

// Each Migrate function below converts V2 x/staking records to the slots of one
// StakingStorage variable. They read no state. One that appends to a set or a
// queue takes the entry's index in it, counting from 0, and includes the slot
// holding the new length, so applying the writes in index order leaves the set
// or queue whole after each entry.

// MigrateDelegationShares converts a delegation to its delegations entry.
func MigrateDelegationShares(d stakingtypes.Delegation, resolve v2migration.AddressResolver) ([]v2migration.Write, error) {
	delegator, op, err := delegationAccounts(d.DelegatorAddress, d.ValidatorAddress, resolve)
	if err != nil {
		return nil, err
	}
	shares, err := v2migration.Shares(d.Shares)
	if err != nil {
		return nil, err
	}
	rec := v2migration.NewRecorder()
	newStore(rec).SetUint256(delegationSlot(delegator, op), shares)
	return rec.Writes(), nil
}

// MigrateDelegationByDelegator converts a delegation to its member of
// delegationsByDelegator, the index-th of the delegator's validators.
func MigrateDelegationByDelegator(d stakingtypes.Delegation, index uint64, resolve v2migration.AddressResolver) ([]v2migration.Write, error) {
	delegator, op, err := delegationAccounts(d.DelegatorAddress, d.ValidatorAddress, resolve)
	if err != nil {
		return nil, err
	}
	rec := v2migration.NewRecorder()
	return appendToSet(rec, newStore(rec).delegatedValidators(delegator), index, op), nil
}

// MigrateDelegationByValidator converts a delegation to its member of
// delegationsByValidator, the index-th of the validator's delegators.
func MigrateDelegationByValidator(d stakingtypes.Delegation, index uint64, resolve v2migration.AddressResolver) ([]v2migration.Write, error) {
	delegator, op, err := delegationAccounts(d.DelegatorAddress, d.ValidatorAddress, resolve)
	if err != nil {
		return nil, err
	}
	rec := v2migration.NewRecorder()
	return appendToSet(rec, newStore(rec).delegators(op), index, delegator), nil
}

// MigrateUnbondingDelegation converts an unbonding delegation to its
// unbondingDelegations entries.
func MigrateUnbondingDelegation(u stakingtypes.UnbondingDelegation, resolve v2migration.AddressResolver) ([]v2migration.Write, error) {
	delegator, op, err := delegationAccounts(u.DelegatorAddress, u.ValidatorAddress, resolve)
	if err != nil {
		return nil, err
	}
	entries := make([]unbondingEntry, len(u.Entries))
	for i, e := range u.Entries {
		if entries[i], err = unbondingEntryFromV2(e); err != nil {
			return nil, err
		}
	}
	rec := v2migration.NewRecorder()
	newStore(rec).setUnbondingEntries(delegator, op, entries)
	return rec.Writes(), nil
}

// MigrateUnbondingQueueEntry converts a pair V2 queues to complete at
// completionTime to the index-th unbondingQueue entry. Entries must be indexed in
// completion order.
func MigrateUnbondingQueueEntry(pair stakingtypes.DVPair, completionTime time.Time, index uint64, resolve v2migration.AddressResolver) ([]v2migration.Write, error) {
	delegator, op, err := delegationAccounts(pair.DelegatorAddress, pair.ValidatorAddress, resolve)
	if err != nil {
		return nil, err
	}
	rec := v2migration.NewRecorder()
	s := newStore(rec)
	e, err := appendToQueue(rec, s.unbondingQueue(), index, completionTime)
	if err != nil {
		return nil, err
	}
	s.SetAddressAt(at(e, unbondingQueueDelegator), unbondingQueueDelegator.offset, delegator)
	s.SetAddressAt(at(e, unbondingQueueValidator), unbondingQueueValidator.offset, op)
	return rec.Writes(), nil
}

// MigrateRedelegationEntryCount converts a redelegation to its
// redelegationEntryCounts entry.
func MigrateRedelegationEntryCount(r stakingtypes.Redelegation, resolve v2migration.AddressResolver) ([]v2migration.Write, error) {
	k, err := redelegationAccountsFromV2(r, resolve)
	if err != nil {
		return nil, err
	}
	rec := v2migration.NewRecorder()
	newStore(rec).setRedelegationEntryCount(k.delegator, k.src, k.dst, big.NewInt(int64(len(r.Entries))))
	return rec.Writes(), nil
}

// MigrateRedelegationByValDst converts every redelegation of one delegator into
// one validator to their shared redelegationsByValDst entry.
func MigrateRedelegationByValDst(rs []stakingtypes.Redelegation, resolve v2migration.AddressResolver) ([]v2migration.Write, error) {
	if len(rs) == 0 {
		return nil, nil
	}
	first, open := redelegationAccounts{}, int64(0)
	for i, r := range rs {
		k, err := redelegationAccountsFromV2(r, resolve)
		if err != nil {
			return nil, err
		}
		if i == 0 {
			first = k
		}
		if k.delegator != first.delegator || k.dst != first.dst {
			return nil, fmt.Errorf("%w: redelegations of %s into %s and %s into %s", v2migration.ErrInvalidRecord, first.delegator, first.dst, k.delegator, k.dst)
		}
		open += int64(len(r.Entries))
	}
	rec := v2migration.NewRecorder()
	newStore(rec).setReceivingRedelegations(first.dst, first.delegator, big.NewInt(open))
	return rec.Writes(), nil
}

// MigrateRedelegationQueueEntry converts r's entry e to the index-th
// redelegationQueue entry. Entries of every redelegation must be indexed in
// completion order.
func MigrateRedelegationQueueEntry(r stakingtypes.Redelegation, e stakingtypes.RedelegationEntry, index uint64, resolve v2migration.AddressResolver) ([]v2migration.Write, error) {
	k, err := redelegationAccountsFromV2(r, resolve)
	if err != nil {
		return nil, err
	}
	creationHeight, err := v2migration.Height(e.CreationHeight)
	if err != nil {
		return nil, err
	}
	initialBalance, err := v2migration.Wei(e.InitialBalance)
	if err != nil {
		return nil, err
	}
	sharesDst, err := v2migration.Shares(e.SharesDst)
	if err != nil {
		return nil, err
	}
	rec := v2migration.NewRecorder()
	s := newStore(rec)
	base, err := appendToQueue(rec, s.redelegationQueue(), index, e.CompletionTime)
	if err != nil {
		return nil, err
	}
	s.SetAddressAt(at(base, redelegationQueueDelegator), redelegationQueueDelegator.offset, k.delegator)
	s.SetUint64(at(base, redelegationQueueCreationHeight), redelegationQueueCreationHeight.offset, creationHeight)
	s.SetAddressAt(at(base, redelegationQueueSrcValidator), redelegationQueueSrcValidator.offset, k.src)
	s.SetAddressAt(at(base, redelegationQueueDstValidator), redelegationQueueDstValidator.offset, k.dst)
	s.SetUint256(at(base, redelegationQueueInitialBalance), initialBalance)
	s.SetUint256(at(base, redelegationQueueSharesDst), sharesDst)
	return rec.Writes(), nil
}

// MigrateValidator converts a validator to its validators entry. It is ranked
// unless jailed.
func MigrateValidator(v stakingtypes.Validator, resolve v2migration.AddressResolver) ([]v2migration.Write, error) {
	op, err := resolve.Operator(v.OperatorAddress)
	if err != nil {
		return nil, err
	}
	record, err := validatorFromV2(v)
	if err != nil {
		return nil, err
	}
	c, err := commissionFromV2(v.Commission)
	if err != nil {
		return nil, err
	}
	rec := v2migration.NewRecorder()
	s := newStore(rec)
	s.setValidator(op, record)
	s.setCommission(op, c)
	if err := s.setDescription(op, Description{
		Moniker:         v.Description.Moniker,
		Identity:        v.Description.Identity,
		Website:         v.Description.Website,
		SecurityContact: v.Description.SecurityContact,
		Details:         v.Description.Details,
	}); err != nil {
		return nil, err
	}
	return rec.Writes(), nil
}

// MigrateValidatorSetMember converts a validator to the index-th member of
// validatorSet.
func MigrateValidatorSetMember(v stakingtypes.Validator, index uint64, resolve v2migration.AddressResolver) ([]v2migration.Write, error) {
	op, err := resolve.Operator(v.OperatorAddress)
	if err != nil {
		return nil, err
	}
	rec := v2migration.NewRecorder()
	return appendToSet(rec, newStore(rec).validatorSet(), index, op), nil
}

// MigrateValidatorByConsensusPubkey converts a validator to its
// validatorsByConsensusPubkey entry.
func MigrateValidatorByConsensusPubkey(v stakingtypes.Validator, resolve v2migration.AddressResolver) ([]v2migration.Write, error) {
	op, err := resolve.Operator(v.OperatorAddress)
	if err != nil {
		return nil, err
	}
	pubkey, err := consensusPubkeyFromV2(v)
	if err != nil {
		return nil, err
	}
	rec := v2migration.NewRecorder()
	newStore(rec).setValidatorByPubkey(pubkey, op)
	return rec.Writes(), nil
}

// MigrateValidatorsByPower converts every validator to validatorsByPower, which
// leaves out the jailed ones.
func MigrateValidatorsByPower(vs []stakingtypes.Validator, resolve v2migration.AddressResolver) ([]v2migration.Write, error) {
	var ranked []rankedValidator
	for _, v := range vs {
		if v.Jailed {
			continue
		}
		op, err := resolve.Operator(v.OperatorAddress)
		if err != nil {
			return nil, err
		}
		tokens, err := v2migration.Wei(v.Tokens)
		if err != nil {
			return nil, err
		}
		ranked = append(ranked, rankedValidator{op, consensusPower(tokens)})
	}
	if uint64(len(ranked)) > maxRankedValidators {
		return nil, fmt.Errorf("%w: %d ranked validators, at most %d", v2migration.ErrInvalidRecord, len(ranked), maxRankedValidators)
	}
	sortByRank(ranked)
	rec := v2migration.NewRecorder()
	index := newStore(rec).powerIndex()
	for i, v := range ranked {
		index.set(uint64(i), v.operator) //nolint:gosec // i is non-negative
	}
	index.s.SetWord(index.base(), solstorage.Slot(uint64(len(ranked))))
	return rec.Writes(), nil
}

// MigrateLastValidators converts every last validator power to lastValidators.
func MigrateLastValidators(powers []stakingtypes.LastValidatorPower, resolve v2migration.AddressResolver) ([]v2migration.Write, error) {
	if uint64(len(powers)) > uint64(chainparams.MaxBondedValidators) {
		return nil, fmt.Errorf("%w: %d bonded validators, at most %d", v2migration.ErrInvalidRecord, len(powers), chainparams.MaxBondedValidators)
	}
	ranked := make([]rankedValidator, len(powers))
	for i, p := range powers {
		op, err := resolve.Operator(p.Address)
		if err != nil {
			return nil, err
		}
		if p.Power < 0 {
			return nil, fmt.Errorf("%w: %s has power %d", v2migration.ErrInvalidRecord, p.Address, p.Power)
		}
		ranked[i] = rankedValidator{op, big.NewInt(p.Power)}
	}
	sortByRank(ranked)
	set := make([]validatorPower, len(ranked))
	for i, v := range ranked {
		set[i] = validatorPower{operator: v.operator, power: v.power.Uint64()}
	}
	rec := v2migration.NewRecorder()
	newStore(rec).setLastValidators(set)
	return rec.Writes(), nil
}

// MigrateLastTotalPower converts the last total power to lastTotalPower.
func MigrateLastTotalPower(power sdk.Int) ([]v2migration.Write, error) {
	if power.IsNil() || power.IsNegative() {
		return nil, fmt.Errorf("%w: last total power", v2migration.ErrInvalidRecord)
	}
	rec := v2migration.NewRecorder()
	newStore(rec).setLastTotalPower(power.BigInt())
	return rec.Writes(), nil
}

// MigrateValidatorQueueEntry converts operator, which V2 queues to finish
// unbonding at completionTime and unbondingHeight, to the index-th
// validatorQueue entry. Entries must be indexed in completion order.
func MigrateValidatorQueueEntry(operator string, completionTime time.Time, unbondingHeight int64, index uint64, resolve v2migration.AddressResolver) ([]v2migration.Write, error) {
	op, err := resolve.Operator(operator)
	if err != nil {
		return nil, err
	}
	height, err := v2migration.Height(unbondingHeight)
	if err != nil {
		return nil, err
	}
	rec := v2migration.NewRecorder()
	s := newStore(rec)
	e, err := appendToQueue(rec, s.validatorQueue(), index, completionTime)
	if err != nil {
		return nil, err
	}
	s.SetUint64(at(e, validatorQueueUnbondingHeight), validatorQueueUnbondingHeight.offset, height)
	s.SetAddressAt(at(e, validatorQueueOperator), validatorQueueOperator.offset, op)
	return rec.Writes(), nil
}

// MigrateParams converts staking's params to the params precompile's staking
// params and staking's own copy. HistoricalEntries, BondDenom and
// MinCommissionRate have no equivalent, and CreateValidatorEnabled is false.
func MigrateParams(p stakingtypes.Params) ([]v2migration.Write, error) {
	if p.UnbondingTime < 0 {
		return nil, fmt.Errorf("%w: unbonding time %s", v2migration.ErrInvalidRecord, p.UnbondingTime)
	}
	rec := v2migration.NewRecorder()
	if err := SetParams(rec, chainparams.Staking{
		UnbondingTime:                      uint64(p.UnbondingTime), //nolint:gosec // checked non-negative
		MaxValidators:                      p.MaxValidators,
		MaxEntries:                         p.MaxEntries,
		MaxVotingPowerRatio:                p.MaxVotingPowerRatio.BigInt(),
		MaxVotingPowerEnforcementThreshold: p.MaxVotingPowerEnforcementThreshold.BigInt(),
	}); err != nil {
		return nil, fmt.Errorf("%w: %w", v2migration.ErrInvalidRecord, err)
	}
	return rec.Writes(), nil
}

// appendToSet returns the writes that add member to set, which holds index
// others.
func appendToSet(rec *v2migration.Recorder, set solstorage.Set, index uint64, member common.Address) []v2migration.Write {
	set.Store.SetWord(set.Base, solstorage.Slot(index))
	rec.Baseline()
	set.Add(solstorage.AddressKey(member))
	return rec.Writes()
}

// appendToQueue pushes an entry completing at completionTime to q, which has had
// index others pushed and none popped, and returns its base slot.
func appendToQueue(rec *v2migration.Recorder, q queue, index uint64, completionTime time.Time) (common.Hash, error) {
	t, err := v2migration.Nanos(completionTime)
	if err != nil {
		return common.Hash{}, err
	}
	q.s.SetUint64(at(q.bounds, queueTail), queueTail.offset, index)
	rec.Baseline()
	return q.push(t)
}

// rankedValidator is a validator and the consensus power it ranks by.
type rankedValidator struct {
	operator common.Address
	power    *big.Int
}

// sortByRank sorts vs as ranksBefore orders them.
func sortByRank(vs []rankedValidator) {
	// V2 breaks ties by Sei address, so its order cannot be kept: the power
	// index's binary search needs ties in EVM address order.
	slices.SortFunc(vs, func(a, b rankedValidator) int {
		if ranksBefore(a.power, a.operator, b.power, b.operator) {
			return -1
		}
		return 1
	})
}

func delegationAccounts(delegatorBech32, operatorBech32 string, resolve v2migration.AddressResolver) (delegator, op common.Address, err error) {
	if delegator, err = resolve.Account(delegatorBech32); err != nil {
		return common.Address{}, common.Address{}, err
	}
	if op, err = resolve.Operator(operatorBech32); err != nil {
		return common.Address{}, common.Address{}, err
	}
	return delegator, op, nil
}

// redelegationAccounts is the accounts that identify a redelegation.
type redelegationAccounts struct {
	delegator, src, dst common.Address
}

func redelegationAccountsFromV2(r stakingtypes.Redelegation, resolve v2migration.AddressResolver) (redelegationAccounts, error) {
	delegator, src, err := delegationAccounts(r.DelegatorAddress, r.ValidatorSrcAddress, resolve)
	if err != nil {
		return redelegationAccounts{}, err
	}
	dst, err := resolve.Operator(r.ValidatorDstAddress)
	if err != nil {
		return redelegationAccounts{}, err
	}
	return redelegationAccounts{delegator: delegator, src: src, dst: dst}, nil
}

func unbondingEntryFromV2(e stakingtypes.UnbondingDelegationEntry) (out unbondingEntry, err error) {
	if out.creationHeight, err = v2migration.Height(e.CreationHeight); err != nil {
		return unbondingEntry{}, err
	}
	if out.completionTime, err = v2migration.Nanos(e.CompletionTime); err != nil {
		return unbondingEntry{}, err
	}
	if out.initialBalance, err = v2migration.Wei(e.InitialBalance); err != nil {
		return unbondingEntry{}, err
	}
	if out.balance, err = v2migration.Wei(e.Balance); err != nil {
		return unbondingEntry{}, err
	}
	return out, nil
}

func validatorFromV2(v stakingtypes.Validator) (out validator, err error) {
	if out.status, err = statusFromV2(v.Status); err != nil {
		return validator{}, err
	}
	if out.consensusPubkey, err = consensusPubkeyFromV2(v); err != nil {
		return validator{}, err
	}
	if out.tokens, err = v2migration.Wei(v.Tokens); err != nil {
		return validator{}, err
	}
	if out.delegatorShares, err = v2migration.Shares(v.DelegatorShares); err != nil {
		return validator{}, err
	}
	if out.unbondingHeight, err = v2migration.Height(v.UnbondingHeight); err != nil {
		return validator{}, err
	}
	if out.unbondingTime, err = v2migration.Nanos(v.UnbondingTime); err != nil {
		return validator{}, err
	}
	if out.minSelfDelegation, err = v2migration.Wei(v.MinSelfDelegation); err != nil {
		return validator{}, err
	}
	out.jailed, out.ranked = v.Jailed, !v.Jailed
	return out, nil
}

func statusFromV2(status stakingtypes.BondStatus) (uint8, error) {
	switch status {
	case stakingtypes.Unbonded:
		return statusUnbonded, nil
	case stakingtypes.Unbonding:
		return statusUnbonding, nil
	case stakingtypes.Bonded:
		return statusBonded, nil
	default:
		return 0, fmt.Errorf("%w: validator status %s", v2migration.ErrInvalidRecord, status)
	}
}

func commissionFromV2(c stakingtypes.Commission) (out commission, err error) {
	if out.rate, err = v2migration.Fraction(c.Rate); err != nil {
		return commission{}, err
	}
	if out.maxRate, err = v2migration.Fraction(c.MaxRate); err != nil {
		return commission{}, err
	}
	if out.maxChangeRate, err = v2migration.Fraction(c.MaxChangeRate); err != nil {
		return commission{}, err
	}
	if out.updateTime, err = v2migration.Nanos(c.UpdateTime); err != nil {
		return commission{}, err
	}
	return out, nil
}

// consensusPubkeyFromV2 returns v's ed25519 consensus key. v's interfaces must
// have been unpacked.
func consensusPubkeyFromV2(v stakingtypes.Validator) (common.Hash, error) {
	if v.ConsensusPubkey == nil {
		return common.Hash{}, fmt.Errorf("%w: %s has no consensus key", v2migration.ErrInvalidRecord, v.OperatorAddress)
	}
	pk, err := v.ConsPubKey()
	if err != nil {
		return common.Hash{}, fmt.Errorf("%w: %s: %w", v2migration.ErrInvalidRecord, v.OperatorAddress, err)
	}
	key, ok := pk.(*ed25519.PubKey)
	if !ok || len(key.Bytes()) != common.HashLength {
		return common.Hash{}, fmt.Errorf("%w: %s has a %s consensus key", v2migration.ErrInvalidRecord, v.OperatorAddress, pk.Type())
	}
	return common.BytesToHash(key.Bytes()), nil
}
