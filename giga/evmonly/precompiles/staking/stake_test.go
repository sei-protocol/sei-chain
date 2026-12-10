package staking

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/solstorage"
)

func TestNothingIsBondedBeforeTheFirstBondedSet(t *testing.T) {
	h := newGenesisHarness(t, testParams)
	require.False(t, Started(h.state))
	require.Empty(t, must(BondedStakes(h.state)))

	h.endBlock()
	require.True(t, Started(h.state))
}

func TestBondedStakesAreTheBondedSetsTokensAndShares(t *testing.T) {
	h := newHarness(t, testParams) // val3 is outside the set of two
	require.NoError(t, h.delegate(alice, val2, sei(5)))

	want := make([]BondedStake, 0, 2)
	for _, member := range h.lastValidators() {
		v := h.validator(member.operator)
		want = append(want, BondedStake{Operator: member.operator, Tokens: v.tokens, DelegatorShares: v.delegatorShares})
	}
	require.Equal(t, want, must(BondedStakes(h.state)))
	require.ElementsMatch(t, []common.Address{val1, val2}, []common.Address{want[0].Operator, want[1].Operator})
	require.Equal(t, sei(25), h.validator(val2).tokens, "tokens are read as they stand")
}

func TestBondedStakesFailOnAStoredSetThatDoesNotAddUp(t *testing.T) {
	h := newHarness(t, testParams)
	h.store().setLastValidators([]validatorPower{{val1, 30}, {val3, 10}})
	_, err := BondedStakes(h.state)
	require.ErrorIs(t, err, errNotBondedInSet, "a member that is not bonded")

	h.store().setLastValidators([]validatorPower{{val1, 30}, {alice, 20}})
	_, err = BondedStakes(h.state)
	require.ErrorIs(t, err, errNotBondedInSet, "a member with no validator")

	h.store().SetUint64(solstorage.Slot(slotLastValidators), 0, 101)
	_, err = BondedStakes(h.state)
	require.ErrorIs(t, err, errInvalidStoredSet, "a set longer than any MaxValidators allows")
}

func TestDelegationReadersReadADelegatorsDelegations(t *testing.T) {
	h := newHarness(t, testParams)
	require.NoError(t, h.delegate(alice, val3, sei(2)))
	require.NoError(t, h.delegate(alice, val1, sei(1)))

	require.Equal(t, uint64(2), DelegationCount(h.state, alice))
	require.Equal(t, addresses(h.store().delegatedValidators(alice)), DelegatedValidators(h.state, alice))
	require.ElementsMatch(t, []common.Address{val1, val3}, DelegatedValidators(h.state, alice))
	require.Equal(t, h.shares(alice, val3), DelegationShares(h.state, alice, val3))
	require.Positive(t, DelegationShares(h.state, alice, val3).Sign())

	require.Zero(t, DelegationCount(h.state, bob))
	require.Empty(t, DelegatedValidators(h.state, bob))
	require.Zero(t, DelegationShares(h.state, alice, val2).Sign(), "alice does not delegate to val2")
}
