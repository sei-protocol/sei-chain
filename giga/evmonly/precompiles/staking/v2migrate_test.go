package staking

import (
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	chainparams "github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/params"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/v2migration"
	codectypes "github.com/sei-protocol/sei-chain/sei-cosmos/codec/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/crypto/keys/ed25519"
	"github.com/sei-protocol/sei-chain/sei-cosmos/crypto/keys/secp256k1"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	stakingtypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/types"
)

var errNoEVMAddress = errors.New("no EVM address")

// flipAddress resolves an account to its address with every bit flipped, so an
// address used unresolved shows and Sei address order is EVM order reversed.
func flipAddress(a sdk.AccAddress) (common.Address, error) {
	if len(a) != common.AddressLength {
		return common.Address{}, errNoEVMAddress
	}
	var out common.Address
	for i, b := range a {
		out[i] = ^b
	}
	return out, nil
}

// seiAccount and seiOperator return the bech32 addresses flipAddress resolves to
// a.
func seiAccount(a common.Address) string {
	flipped, _ := flipAddress(a[:])
	return sdk.AccAddress(flipped[:]).String()
}

func seiOperator(a common.Address) string {
	flipped, _ := flipAddress(a[:])
	return sdk.ValAddress(flipped[:]).String()
}

// migrated applies the writes of successive Migrate calls to one state.
type migrated struct {
	t     *testing.T
	state *memState
}

func newMigrated(t *testing.T) migrated {
	return migrated{t, newMemState()}
}

func (m migrated) apply(writes []v2migration.Write, err error) []v2migration.Write {
	m.t.Helper()
	require.NoError(m.t, err)
	for _, w := range writes {
		m.state.SetState(w.Address, w.Slot, w.Value)
	}
	return writes
}

func (m migrated) store() store {
	return newStore(m.state)
}

func v2Delegation(delegator, op common.Address, shares string) stakingtypes.Delegation {
	return stakingtypes.Delegation{DelegatorAddress: seiAccount(delegator), ValidatorAddress: seiOperator(op), Shares: sdk.MustNewDecFromStr(shares)}
}

func v2Validator(t *testing.T, op common.Address, key byte, tokens int64) stakingtypes.Validator {
	pk, err := codectypes.NewAnyWithValue(&ed25519.PubKey{Key: common.Hash{31: key}.Bytes()})
	require.NoError(t, err)
	return stakingtypes.Validator{
		OperatorAddress: seiOperator(op),
		ConsensusPubkey: pk,
		Status:          stakingtypes.Bonded,
		Tokens:          sdk.NewInt(tokens),
		DelegatorShares: sdk.NewDec(tokens),
		UnbondingTime:   time.Unix(0, 0),
		Commission: stakingtypes.Commission{
			CommissionRates: stakingtypes.NewCommissionRates(sdk.NewDecWithPrec(5, 2), sdk.NewDecWithPrec(20, 2), sdk.NewDecWithPrec(1, 2)),
			UpdateTime:      time.Unix(7, 8),
		},
		MinSelfDelegation: sdk.OneInt(),
	}
}

func TestMigratedDelegationsMatchTheStoreOnesSet(t *testing.T) {
	got, want := newMigrated(t), newMemState()
	byDelegator, byValidator := map[common.Address]uint64{}, map[common.Address]uint64{}
	for _, d := range [][2]common.Address{{alice, val1}, {bob, val1}, {alice, val2}} {
		record := v2Delegation(d[0], d[1], "2.5")
		require.Len(t, got.apply(MigrateDelegationShares(record, flipAddress)), 1)
		require.Len(t, got.apply(MigrateDelegationByDelegator(record, byDelegator[d[0]], flipAddress)), 3)
		require.Len(t, got.apply(MigrateDelegationByValidator(record, byValidator[d[1]], flipAddress)), 3)
		byDelegator[d[0]]++
		byValidator[d[1]]++
		// 2.5 usei of shares, in wei of shares, 1e18-scaled.
		newStore(want).setDelegation(d[0], d[1], new(big.Int).Mul(big.NewInt(2_500_000_000_000), big.NewInt(1e18)))
	}
	require.Equal(t, want.storage, got.state.storage)
}

func TestMigrateUnbondingDelegation(t *testing.T) {
	m := newMigrated(t)
	writes := m.apply(MigrateUnbondingDelegation(stakingtypes.UnbondingDelegation{
		DelegatorAddress: seiAccount(alice), ValidatorAddress: seiOperator(val1),
		Entries: []stakingtypes.UnbondingDelegationEntry{
			{CreationHeight: 1, CompletionTime: time.Unix(0, 2), InitialBalance: sdk.NewInt(3), Balance: sdk.NewInt(4)},
			{CreationHeight: 5, CompletionTime: time.Unix(0, 6), InitialBalance: sdk.NewInt(7), Balance: sdk.NewInt(8)},
		},
	}, flipAddress))
	require.Len(t, writes, 1+2*unbondingEntrySlots)
	entries, err := m.store().unbondingEntries(alice, val1)
	require.NoError(t, err)
	require.Equal(t, []unbondingEntry{
		{creationHeight: 1, completionTime: 2, initialBalance: big.NewInt(3e12), balance: big.NewInt(4e12)},
		{creationHeight: 5, completionTime: 6, initialBalance: big.NewInt(7e12), balance: big.NewInt(8e12)},
	}, entries)
}

func TestMigratedQueuesDrainInOrder(t *testing.T) {
	m := newMigrated(t)
	red := stakingtypes.Redelegation{DelegatorAddress: seiAccount(alice), ValidatorSrcAddress: seiOperator(val1), ValidatorDstAddress: seiOperator(val2)}
	for i := range uint64(2) {
		at := time.Unix(0, int64(10+i))
		m.apply(MigrateUnbondingQueueEntry(stakingtypes.DVPair{DelegatorAddress: seiAccount(alice), ValidatorAddress: seiOperator(val1)}, at, i, flipAddress))
		m.apply(MigrateValidatorQueueEntry(seiOperator(val3), at, 30, i, flipAddress))
		m.apply(MigrateRedelegationQueueEntry(red, stakingtypes.RedelegationEntry{
			CreationHeight: 20, CompletionTime: at, InitialBalance: sdk.NewInt(21), SharesDst: sdk.NewDec(22),
		}, i, flipAddress))
	}

	s := m.store()
	for i := range uint64(2) {
		for _, q := range []queue{s.unbondingQueue(), s.redelegationQueue(), s.validatorQueue()} {
			require.NoError(t, q.check())
			_, ok := q.due(9 + i)
			require.False(t, ok)
			_, ok = q.due(10 + i)
			require.True(t, ok)
		}

		e, _ := s.unbondingQueue().due(10 + i)
		delegator, op := unbondingQueueEntry(s, e)
		require.Equal(t, []common.Address{alice, val1}, []common.Address{delegator, op})

		e, _ = s.redelegationQueue().due(10 + i)
		require.Equal(t, alice, s.AddressAt(at(e, redelegationQueueDelegator), redelegationQueueDelegator.offset))
		require.Equal(t, uint64(20), s.Uint64(at(e, redelegationQueueCreationHeight), redelegationQueueCreationHeight.offset))
		require.Equal(t, val1, s.AddressAt(at(e, redelegationQueueSrcValidator), redelegationQueueSrcValidator.offset))
		require.Equal(t, val2, s.AddressAt(at(e, redelegationQueueDstValidator), redelegationQueueDstValidator.offset))
		require.Equal(t, big.NewInt(21e12), s.Uint256(at(e, redelegationQueueInitialBalance)))
		require.Equal(t, new(big.Int).Mul(big.NewInt(22e12), big.NewInt(1e18)), s.Uint256(at(e, redelegationQueueSharesDst)))

		e, _ = s.validatorQueue().due(10 + i)
		require.Equal(t, val3, s.AddressAt(at(e, validatorQueueOperator), validatorQueueOperator.offset))
		require.Equal(t, uint64(30), s.Uint64(at(e, validatorQueueUnbondingHeight), validatorQueueUnbondingHeight.offset))

		s.unbondingQueue().pop()
		s.redelegationQueue().pop()
		s.validatorQueue().pop()
	}
	require.Equal(t, uint64(2), s.unbondingQueue().tail())
}

func TestMigrateRedelegationCounts(t *testing.T) {
	m := newMigrated(t)
	red := func(src, dst common.Address, entries int) stakingtypes.Redelegation {
		return stakingtypes.Redelegation{
			DelegatorAddress: seiAccount(alice), ValidatorSrcAddress: seiOperator(src), ValidatorDstAddress: seiOperator(dst),
			Entries: make([]stakingtypes.RedelegationEntry, entries),
		}
	}
	m.apply(MigrateRedelegationEntryCount(red(val1, val3, 2), flipAddress))
	m.apply(MigrateRedelegationEntryCount(red(val2, val3, 3), flipAddress))
	require.Len(t, m.apply(MigrateRedelegationByValDst([]stakingtypes.Redelegation{red(val1, val3, 2), red(val2, val3, 3)}, flipAddress)), 1)
	s := m.store()
	require.Equal(t, big.NewInt(2), s.redelegationEntryCount(alice, val1, val3))
	require.Equal(t, big.NewInt(3), s.redelegationEntryCount(alice, val2, val3))
	require.Equal(t, big.NewInt(5), s.receivingRedelegations(val3, alice))

	_, err := MigrateRedelegationByValDst([]stakingtypes.Redelegation{red(val1, val3, 1), red(val1, val2, 1)}, flipAddress)
	require.ErrorIs(t, err, v2migration.ErrInvalidRecord, "redelegations into two validators share no entry")
}

func TestMigrateValidatorRecords(t *testing.T) {
	m := newMigrated(t)
	v := v2Validator(t, val1, 9, 5)
	v.UnbondingHeight, v.UnbondingTime = 11, time.Unix(0, 12)
	v.Description = stakingtypes.Description{Moniker: "moniker", Details: strings.Repeat("long ", 20)}
	jailed := v2Validator(t, val2, 10, 6)
	jailed.Jailed, jailed.Status = true, stakingtypes.Unbonding
	for i, v := range []stakingtypes.Validator{v, jailed} {
		m.apply(MigrateValidator(v, flipAddress))
		m.apply(MigrateValidatorSetMember(v, uint64(i), flipAddress)) //nolint:gosec // i is non-negative
		m.apply(MigrateValidatorByConsensusPubkey(v, flipAddress))
	}

	s := m.store()
	got, ok := s.validator(val1)
	require.True(t, ok)
	require.Equal(t, validator{
		consensusPubkey: common.Hash{31: 9}, status: statusBonded, ranked: true,
		tokens: big.NewInt(5e12), delegatorShares: new(big.Int).Mul(big.NewInt(5e12), big.NewInt(1e18)),
		unbondingHeight: 11, unbondingTime: 12, minSelfDelegation: big.NewInt(1e12),
	}, got)
	require.Equal(t, Description{Moniker: v.Description.Moniker, Details: v.Description.Details}, s.description(val1))
	require.Equal(t, commission{rate: big.NewInt(5e16), maxRate: big.NewInt(20e16), maxChangeRate: big.NewInt(1e16), updateTime: 7_000_000_008}, s.commission(val1))

	got, ok = s.validator(val2)
	require.True(t, ok)
	require.True(t, got.jailed)
	require.False(t, got.ranked, "a jailed validator is not in the power index")
	require.Equal(t, statusUnbonding, got.status)

	require.Equal(t, []common.Address{val1, val2}, addresses(s.validatorSet()))
	require.Equal(t, val1, s.validatorByPubkey(common.Hash{31: 9}))
	require.Equal(t, val2, s.validatorByPubkey(common.Hash{31: 10}))
}

func TestMigrateValidatorsByPowerBreaksTiesByEVMAddress(t *testing.T) {
	m := newMigrated(t)
	jailed := v2Validator(t, val4, 4, 9_000_000)
	jailed.Jailed = true
	vs := []stakingtypes.Validator{v2Validator(t, val3, 3, 5_000_000), v2Validator(t, val1, 1, 5_000_001), jailed, v2Validator(t, val2, 2, 7_000_000)}
	for _, v := range vs {
		m.apply(MigrateValidator(v, flipAddress))
	}
	m.apply(MigrateValidatorsByPower(vs, flipAddress))

	index := m.store().powerIndex()
	require.Equal(t, uint64(3), index.len())
	for i, op := range []common.Address{val2, val1, val3} {
		found, err := index.find(op, m.store().validatorPower(op))
		require.NoError(t, err)
		require.Equal(t, uint64(i), found, op) //nolint:gosec // i is non-negative
	}
}

func TestMigrateLastValidatorsAndTotalPower(t *testing.T) {
	m := newMigrated(t)
	m.apply(MigrateLastValidators([]stakingtypes.LastValidatorPower{
		{Address: seiOperator(val3), Power: 5}, {Address: seiOperator(val1), Power: 5}, {Address: seiOperator(val2), Power: 7},
	}, flipAddress))
	m.apply(MigrateLastTotalPower(sdk.NewInt(17)))
	last, err := m.store().lastValidators()
	require.NoError(t, err)
	require.Equal(t, []validatorPower{{val2, 7}, {val1, 5}, {val3, 5}}, last)
	require.Equal(t, big.NewInt(17), m.store().lastTotalPower())
}

func TestMigrateParams(t *testing.T) {
	m := newMigrated(t)
	p := stakingtypes.DefaultParams()
	m.apply(MigrateParams(p))
	want := chainparams.Staking{
		UnbondingTime: uint64(p.UnbondingTime), MaxValidators: p.MaxValidators, MaxEntries: p.MaxEntries, //nolint:gosec // positive
		MaxVotingPowerRatio: p.MaxVotingPowerRatio.BigInt(), MaxVotingPowerEnforcementThreshold: p.MaxVotingPowerEnforcementThreshold.BigInt(),
	}
	require.Equal(t, want, chainparams.ReadStaking(m.state))
	require.Equal(t, want, m.store().params())

	p.MaxValidators = 0
	_, err := MigrateParams(p)
	require.ErrorIs(t, err, v2migration.ErrInvalidRecord)
}

func TestMigrateRejectsRecordsWithNoEquivalent(t *testing.T) {
	contract := v2Delegation(alice, val1, "1")
	contract.DelegatorAddress = sdk.AccAddress(make([]byte, 32)).String()
	_, err := MigrateDelegationShares(contract, flipAddress)
	require.ErrorIs(t, err, errNoEVMAddress)

	negative := v2Delegation(alice, val1, "-1")
	_, err = MigrateDelegationShares(negative, flipAddress)
	require.ErrorIs(t, err, v2migration.ErrInvalidRecord)

	_, err = MigrateDelegationShares(stakingtypes.Delegation{DelegatorAddress: "sei1", ValidatorAddress: seiOperator(val1)}, flipAddress)
	require.ErrorIs(t, err, v2migration.ErrInvalidRecord)

	unspecified := v2Validator(t, val1, 1, 1)
	unspecified.Status = stakingtypes.Unspecified
	_, err = MigrateValidator(unspecified, flipAddress)
	require.ErrorIs(t, err, v2migration.ErrInvalidRecord)

	noKey := v2Validator(t, val1, 1, 1)
	noKey.ConsensusPubkey = nil
	_, err = MigrateValidator(noKey, flipAddress)
	require.ErrorIs(t, err, v2migration.ErrInvalidRecord)

	otherKey := v2Validator(t, val1, 1, 1)
	otherKey.ConsensusPubkey, err = codectypes.NewAnyWithValue(&secp256k1.PubKey{Key: make([]byte, 33)})
	require.NoError(t, err)
	_, err = MigrateValidatorByConsensusPubkey(otherKey, flipAddress)
	require.ErrorIs(t, err, v2migration.ErrInvalidRecord)

	_, err = MigrateValidatorQueueEntry(seiOperator(val1), time.Time{}, 1, 0, flipAddress)
	require.ErrorIs(t, err, v2migration.ErrInvalidRecord, "a zero time.Time is before 1970")
}
