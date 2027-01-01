package keeper_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/sei-protocol/sei-chain/sei-cosmos/baseapp"
	cryptotypes "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/types"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/types"
	tmcrypto "github.com/sei-protocol/sei-chain/sei-tendermint/crypto"
)

const ed = string(tmcrypto.KeyTypeEd25519)

// queries returns a client of the app's registered query services at the
// fixture's context.
func (f *rotationFixture) queries() types.QueryClient {
	return types.NewQueryClient(&baseapp.QueryServiceTestHelper{QueryServiceRouter: f.app.QueryServiceRouter(), Ctx: f.sh.Ctx})
}

func (f *rotationFixture) queryKeyTransition(t *testing.T) *types.QueryKeyTransitionResponse {
	t.Helper()
	res, err := f.queries().KeyTransition(t.Context(), &types.QueryKeyTransitionRequest{})
	require.NoError(t, err)
	return res
}

func (f *rotationFixture) queryConsKeys(t *testing.T, val sdk.ValAddress) *types.QueryValidatorConsKeysResponse {
	t.Helper()
	res, err := f.queries().ValidatorConsKeys(t.Context(), &types.QueryValidatorConsKeysRequest{ValidatorAddr: val.String()})
	require.NoError(t, err)
	return res
}

// TestQueryKeyTransition follows a key transition from none scheduled to
// applied.
func TestQueryKeyTransition(t *testing.T) {
	f := newTransitionFixture(t)
	f.commitAll(t, 8)
	f.atHeight(15)
	require.Zero(t, f.app.StakingKeeper.GetParams(f.sh.Ctx).KeyTransitionNotice)

	res := f.queryKeyTransition(t)
	require.Nil(t, res.Scheduled)
	require.Equal(t, []string{ed, pq}, res.AllowedPubKeyTypes)
	require.Equal(t, 22*24*time.Hour, res.EffectiveNotice, "a zero parameter means the default notice")
	require.True(t, f.now().Add(res.EffectiveNotice).Equal(res.EarliestRemovalTime))
	require.Zero(t, res.KeyCommitCutoffHeight)

	require.ErrorIs(t, f.pass([]string{pq}, res.EarliestRemovalTime.Add(-time.Second)), types.ErrInvalidKeyTransition)
	require.NoError(t, f.pass([]string{pq}, res.EarliestRemovalTime))
	switchTime := res.EarliestRemovalTime
	res = f.queryKeyTransition(t)
	require.NotNil(t, res.Scheduled)
	require.Equal(t, []string{pq}, res.Scheduled.PubKeyTypes)
	require.True(t, switchTime.Equal(res.Scheduled.SwitchTime))
	require.False(t, res.Scheduled.Widened)

	f.sh.Ctx = f.sh.Ctx.WithBlockTime(switchTime)
	f.endBlock(t, 30)
	require.True(t, f.queryKeyTransition(t).Scheduled.Widened)

	f.endBlock(t, 31)
	res = f.queryKeyTransition(t)
	require.Nil(t, res.Scheduled)
	require.Equal(t, []string{pq}, res.AllowedPubKeyTypes)
}

// TestQueryKeyTransitionReducedNotice reports the old notice until it has
// passed since the reduction.
func TestQueryKeyTransitionReducedNotice(t *testing.T) {
	f := newTransitionFixture(t)
	day := 24 * time.Hour
	old := f.notice()
	f.setNotice(2 * day)
	f.endBlock(t, 11)
	f.after(10 * day)
	require.Equal(t, old, f.queryKeyTransition(t).EffectiveNotice)
	f.after(old - 10*day)
	require.Equal(t, 2*day, f.queryKeyTransition(t).EffectiveNotice)
}

// TestQueryConsKeysMatchesTheSwitch checks each validator's reported outcome
// against what applying the key transition does.
func TestQueryConsKeysMatchesTheSwitch(t *testing.T) {
	f := newTransitionFixture(t)
	k := f.app.StakingKeeper
	pqPks := f.commitAll(t, 8)
	f.atHeight(15)

	// The last validator already uses its ML-DSA-44 key.
	require.NoError(t, f.activate(t, f.vals[3], pqPks[2]))
	f.endBlock(t, 16)

	res := f.queryConsKeys(t, f.vals[1])
	require.Nil(t, res.AtSwitch, "nothing is scheduled")
	require.Len(t, res.Keys, 2)
	for _, key := range res.Keys {
		require.True(t, key.Usable)
		require.True(t, key.UsableAfterSwitch)
	}

	switchTime := f.now().Add(f.notice())
	require.NoError(t, f.pass([]string{pq}, switchTime))
	res = f.queryConsKeys(t, f.vals[1])
	for _, key := range res.Keys {
		pk, ok := key.Pubkey.GetCachedValue().(cryptotypes.PubKey)
		require.True(t, ok)
		require.Equal(t, key.ConsAddress, sdk.GetConsAddress(pk).String())
		require.True(t, key.Usable)
		require.Equal(t, key.PubKeyType == ed, key.Active)
		require.Equal(t, key.PubKeyType == pq, key.UsableAfterSwitch)
	}

	bz, err := f.app.AppCodec().MarshalAsJSON(res)
	require.NoError(t, err)
	require.Contains(t, string(bz), `"@type":"/cosmos.crypto.mldsa44.PubKey"`)

	want := []types.KeyTransitionOutcome{
		{Result: types.KeyTransitionResultJailed},
		{Result: types.KeyTransitionResultSwitches, SwitchesTo: sdk.GetConsAddress(pqPks[0]).String()},
		{Result: types.KeyTransitionResultSwitches, SwitchesTo: sdk.GetConsAddress(pqPks[1]).String()},
		{Result: types.KeyTransitionResultKeepsKey},
	}
	for i, val := range f.vals {
		require.Equal(t, want[i], *f.queryConsKeys(t, val).AtSwitch, i)
	}

	f.sh.Ctx = f.sh.Ctx.WithBlockTime(switchTime)
	f.endBlock(t, 30)
	f.endBlock(t, 31)
	for i, val := range f.vals {
		validator, found := k.GetValidator(f.sh.Ctx, val)
		require.True(t, found)
		require.Equal(t, want[i].Result == types.KeyTransitionResultJailed, validator.Jailed, i)
		if want[i].SwitchesTo != "" {
			active, err := validator.GetConsAddr()
			require.NoError(t, err)
			require.Equal(t, want[i].SwitchesTo, active.String())
		}
		require.Nil(t, f.queryConsKeys(t, val).AtSwitch)
	}
}

// TestQueryConsKeysCutoff reports a key committed after the key commit cutoff
// as unusable, and its validator as jailed at the switch.
func TestQueryConsKeysCutoff(t *testing.T) {
	f := newTransitionFixture(t)
	f.commitAt(t, 12, f.vals[0], "late")
	require.NoError(t, f.app.StakingKeeper.InitConsKeyGenesis(f.sh.Ctx, &types.GenesisState{KeyCommitCutoffHeight: 11}))
	f.atHeight(15)
	require.NoError(t, f.pass([]string{pq}, f.now().Add(f.notice())))

	require.Equal(t, int64(11), f.queryKeyTransition(t).KeyCommitCutoffHeight)
	res := f.queryConsKeys(t, f.vals[0])
	require.Equal(t, types.KeyTransitionResultJailed, res.AtSwitch.Result)
	require.Len(t, res.Keys, 2)
	late := res.Keys[1]
	require.Equal(t, int64(12), late.Height)
	require.False(t, late.Usable)
	require.False(t, late.UsableAfterSwitch)
}

func TestQueryConsKeysTombstoned(t *testing.T) {
	f := newTransitionFixture(t)
	f.app.SlashingKeeper.Tombstone(f.sh.Ctx, sdk.GetConsAddress(f.oldPks[0]))
	require.NoError(t, f.pass([]string{pq}, f.now().Add(f.notice())))
	require.Equal(t, types.KeyTransitionResultTombstoned, f.queryConsKeys(t, f.vals[0]).AtSwitch.Result)
}

func TestQueryConsKeysErrors(t *testing.T) {
	f := newTransitionFixture(t)
	for addr, want := range map[string]codes.Code{
		"":    codes.InvalidArgument,
		"bad": codes.InvalidArgument,
		sdk.ValAddress(make([]byte, 20)).String(): codes.NotFound,
	} {
		_, err := f.queries().ValidatorConsKeys(t.Context(), &types.QueryValidatorConsKeysRequest{ValidatorAddr: addr})
		require.Equal(t, want, status.Code(err), addr)
	}
}
