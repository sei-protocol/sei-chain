package distribution

import (
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/solstorage"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/v2migration"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	distrtypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/distribution/types"
)

var errNoEVMAddress = errors.New("no EVM address")

// flipAddress resolves an account to its address with every bit flipped, so an
// address used unresolved shows.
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

// seiAddress returns the address flipAddress resolves to a.
func seiAddress(a common.Address) []byte {
	flipped, _ := flipAddress(a[:])
	return flipped[:]
}

func usei(amount string) sdk.DecCoins {
	return sdk.DecCoins{{Denom: "usei", Amount: sdk.MustNewDecFromStr(amount)}}
}

func TestMigratedRecordsReadBack(t *testing.T) {
	state := newMemState()
	apply := func(writes []v2migration.Write, err error) int {
		t.Helper()
		require.NoError(t, err)
		for _, w := range writes {
			state.SetState(w.Address, w.Slot, w.Value)
		}
		return len(writes)
	}
	val, del := sdk.ValAddress(seiAddress(val1)), sdk.AccAddress(seiAddress(alice))
	payee := sdk.AccAddress(seiAddress(bob))

	// 1.5 usei and 0.9 wei, whose fraction of a wei is dropped.
	apply(MigrateCommunityPool(distrtypes.FeePool{CommunityPool: usei("1.500000000000900000")}))
	apply(MigratePreviousProposer(val, flipAddress))
	apply(MigrateValidatorOutstandingRewards(val, distrtypes.ValidatorOutstandingRewards{Rewards: usei("2")}, flipAddress))
	require.Equal(t, 1, apply(MigrateDelegatorWithdrawAddr(del, payee, flipAddress)))
	require.Zero(t, apply(MigrateDelegatorWithdrawAddr(payee, payee, flipAddress)), "a delegator paid itself has no record")
	require.Equal(t, startingInfoSlots, apply(MigrateDelegatorStartingInfo(val, del, distrtypes.DelegatorStartingInfo{PreviousPeriod: 3, Height: 4, Stake: sdk.NewDec(5)}, flipAddress)))
	require.Equal(t, historicalRewardsSlots, apply(MigrateValidatorHistoricalRewards(val, 3, distrtypes.ValidatorHistoricalRewards{CumulativeRewardRatio: usei("0.25"), ReferenceCount: 2}, flipAddress)))
	require.Equal(t, 1, apply(MigrateValidatorHistoricalRewards(val, 4, distrtypes.ValidatorHistoricalRewards{ReferenceCount: 1}, flipAddress)), "a zero ratio takes no slot")
	apply(MigrateValidatorCurrentRewards(val, distrtypes.ValidatorCurrentRewards{Rewards: usei("6"), Period: 7}, flipAddress))
	apply(MigrateValidatorAccumulatedCommission(val, distrtypes.ValidatorAccumulatedCommission{Commission: usei("8")}, flipAddress))
	apply(MigrateValidatorSlashEvent(val, 9, distrtypes.ValidatorSlashEvent{ValidatorPeriod: 10, Fraction: sdk.ZeroDec()}, 0, flipAddress))
	apply(MigrateValidatorSlashEvent(val, 11, distrtypes.ValidatorSlashEvent{ValidatorPeriod: 12, Fraction: sdk.NewDecWithPrec(5, 1)}, 1, flipAddress))

	s := newStore(state)
	require.Equal(t, big.NewInt(1_500_000_000_000), s.communityPool())
	require.Equal(t, val1, s.AddressAt(solstorage.Slot(slotPreviousProposer), 0))
	require.Equal(t, big.NewInt(2e12), s.outstandingRewards(val1))
	require.Equal(t, bob, s.withdrawAddress(alice))
	require.Equal(t, startingInfo{previousPeriod: 3, height: 4, stake: big.NewInt(5e12)}, s.startingInfo(val1, alice))
	require.Equal(t, historicalRewards{cumulativeRewardRatio: big.NewInt(25e16), referenceCount: 2}, s.historicalRewards(val1, 3))
	zeroRatio := s.historicalRewards(val1, 4)
	require.Zero(t, zeroRatio.cumulativeRewardRatio.Sign())
	require.Equal(t, uint32(1), zeroRatio.referenceCount)
	require.Equal(t, currentRewards{rewards: big.NewInt(6e12), period: 7}, s.currentRewards(val1))
	require.Equal(t, big.NewInt(8e12), s.accumulatedCommission(val1))
	n, err := s.slashEventCount(val1)
	require.NoError(t, err)
	require.Equal(t, uint64(2), n)
	first := s.slashEvent(val1, 0)
	require.Equal(t, []uint64{9, 10}, []uint64{first.height, first.validatorPeriod})
	require.Zero(t, first.fraction.Sign(), "pacific-1's slash events have a zero fraction")
	require.Equal(t, slashEvent{height: 11, validatorPeriod: 12, fraction: big.NewInt(5e17)}, s.slashEvent(val1, 1))
}

func TestMigrateRejectsRecordsWithNoEquivalent(t *testing.T) {
	val, del := sdk.ValAddress(seiAddress(val1)), sdk.AccAddress(seiAddress(alice))

	_, err := MigrateCommunityPool(distrtypes.FeePool{CommunityPool: sdk.DecCoins{{Denom: "uatom", Amount: sdk.OneDec()}}})
	require.ErrorIs(t, err, v2migration.ErrInvalidRecord)

	_, err = MigrateDelegatorStartingInfo(val, del, distrtypes.DelegatorStartingInfo{Stake: sdk.OneDec()}, flipAddress)
	require.ErrorIs(t, err, v2migration.ErrInvalidRecord, "a zero previous period reads as no starting info")

	_, err = MigrateDelegatorWithdrawAddr(del, make([]byte, 32), flipAddress)
	require.ErrorIs(t, err, errNoEVMAddress)
}
