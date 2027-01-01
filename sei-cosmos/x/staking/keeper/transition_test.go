package keeper_test

import (
	"strings"
	"testing"
	"time"

	seiapp "github.com/sei-protocol/sei-chain/app"
	tmcrypto "github.com/sei-protocol/sei-chain/sei-tendermint/crypto"
	tmproto "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/types"
	tmtypes "github.com/sei-protocol/sei-chain/sei-tendermint/types"
	"github.com/stretchr/testify/require"

	cryptotypes "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/types"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	slashingtypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/slashing/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/staking"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/keeper"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/types"
)

const pq = string(tmcrypto.KeyTypeMLDSA44)

// newTransitionFixture returns four bonded ed25519 validators of powers 10,
// 20, 30 and 40, on a chain that allows ed25519 and ML-DSA-44.
func newTransitionFixture(t *testing.T) *rotationFixture {
	f := newFixture(t, 4)
	f.setStoredKeyTypes(string(tmcrypto.KeyTypeEd25519), pq)
	return f
}

// setStoredKeyTypes stores keyTypes as the allowed consensus key types and
// makes them the context's.
func (f *rotationFixture) setStoredKeyTypes(keyTypes ...string) {
	cp := f.app.GetConsensusParams(f.sh.Ctx)
	cp.Validator.PubKeyTypes = keyTypes
	f.app.StoreConsensusParams(f.sh.Ctx, cp)
	f.sh.Ctx = f.sh.Ctx.WithConsensusParams(cp)
}

// setStoredMaxBytes stores maxBytes as the block's max bytes.
func (f *rotationFixture) setStoredMaxBytes(maxBytes int64) {
	cp := f.app.GetConsensusParams(f.sh.Ctx)
	cp.Block.MaxBytes = maxBytes
	f.app.StoreConsensusParams(f.sh.Ctx, cp)
	f.sh.Ctx = f.sh.Ctx.WithConsensusParams(cp)
}

// atHeight moves to height with the stored consensus parameters.
func (f *rotationFixture) atHeight(h int64) {
	f.sh.Ctx = f.sh.Ctx.WithBlockHeight(h)
	f.sh.Ctx = f.sh.Ctx.WithConsensusParams(f.app.GetConsensusParams(f.sh.Ctx))
}

// after moves the block time on by d.
func (f *rotationFixture) after(d time.Duration) {
	f.sh.Ctx = f.sh.Ctx.WithBlockTime(f.sh.Ctx.BlockTime().Add(d))
}

// now returns the block time.
func (f *rotationFixture) now() time.Time { return f.sh.Ctx.BlockTime() }

// notice returns the key transition notice of the default parameters.
func (f *rotationFixture) notice() time.Duration {
	return types.KeyTransitionNotice(0, f.app.StakingKeeper.UnbondingTime(f.sh.Ctx))
}

// commitAt commits val to an ML-DSA-44 key made from seed at height h.
func (f *rotationFixture) commitAt(t *testing.T, h int64, val sdk.ValAddress, seed string) cryptotypes.PubKey {
	t.Helper()
	f.atHeight(h)
	pk, err := f.commit(t, val, pq, seed)
	require.NoError(t, err)
	return pk
}

// pass runs the governance handler on a passed key transition proposal.
func (f *rotationFixture) pass(keyTypes []string, switchTime time.Time) error {
	content := types.NewKeyTransitionProposal("switch", "switch keys", keyTypes, switchTime)
	return staking.NewKeyTransitionProposalHandler(f.app.StakingKeeper)(f.sh.Ctx, content)
}

// commitAll commits every validator but the first, at height h, to the
// ML-DSA-44 key made from "pq-a", "pq-b", ...
func (f *rotationFixture) commitAll(t *testing.T, h int64) []cryptotypes.PubKey {
	t.Helper()
	var pks []cryptotypes.PubKey
	for i, v := range f.vals[1:] {
		pks = append(pks, f.commitAt(t, h, v, "pq-"+string(rune('a'+i))))
	}
	return pks
}

// delegate delegates from the first validator's operator account to val.
func (f *rotationFixture) delegate(val sdk.ValAddress) error {
	return f.delegateCoin(val, sdk.NewInt64Coin(f.sh.Denom, 1))
}

// delegatePower delegates power of consensus power from the first validator's
// operator account to val.
func (f *rotationFixture) delegatePower(val sdk.ValAddress, power int64) error {
	return f.delegateCoin(val, sdk.NewCoin(f.sh.Denom, f.app.StakingKeeper.TokensFromConsensusPower(f.sh.Ctx, power)))
}

func (f *rotationFixture) delegateCoin(val sdk.ValAddress, coin sdk.Coin) error {
	msg := types.NewMsgDelegate(sdk.AccAddress(f.vals[0]), val, coin)
	_, err := f.msgs().Delegate(sdk.WrapSDKContext(f.sh.Ctx), msg)
	return err
}

// endBlock runs the staking validator set update at height h.
func (f *rotationFixture) endBlock(t *testing.T, h int64) map[string]int64 {
	t.Helper()
	f.atHeight(h)
	return updatesByKey(t, f.app.StakingKeeper.BlockValidatorUpdates(f.sh.Ctx))
}

func (f *rotationFixture) storedKeyTypes() []string {
	return f.app.GetConsensusParams(f.sh.Ctx).Validator.PubKeyTypes
}

// setNotice sets the key transition notice parameter.
func (f *rotationFixture) setNotice(notice time.Duration) {
	p := f.app.StakingKeeper.GetParams(f.sh.Ctx)
	p.KeyTransitionNotice = notice
	f.app.StakingKeeper.SetParams(f.sh.Ctx, p)
}

func TestKeyTransitionNoticeDefault(t *testing.T) {
	day := 24 * time.Hour
	require.Equal(t, 22*day, types.KeyTransitionNotice(0, 21*day))
	require.Equal(t, 10*day, types.KeyTransitionNotice(0, 5*day))
	require.Equal(t, 7*day, types.KeyTransitionNotice(0, 3*day))
	require.Equal(t, 36*time.Hour, types.KeyTransitionNotice(36*time.Hour, 21*day))

	p := types.DefaultParams()
	p.KeyTransitionNotice = -time.Hour
	require.Error(t, p.Validate())
	p.KeyTransitionNotice = 12 * time.Hour
	require.NoError(t, p.Validate())
	require.NoError(t, staking.ValidateGenesis(&types.GenesisState{Params: p}), "the keeper raises a notice below the minimum")
	require.Error(t, staking.ValidateGenesis(&types.GenesisState{Params: types.DefaultParams(), MinKeyTransitionNotice: -time.Hour}))
}

// TestReadinessLogDue logs readiness on the first block and then once a day of
// block time.
func TestReadinessLogDue(t *testing.T) {
	start := time.Unix(1_000_000, 0)
	require.Equal(t, []bool{true, false, false, true, false},
		keeper.ReadinessLogDue(start, start.Add(time.Hour), start.Add(23*time.Hour), start.Add(24*time.Hour), start.Add(25*time.Hour)))
}

// TestMinKeyTransitionNotice holds the key transition notice to at least the
// genesis minimum, or one day when genesis sets none.
func TestMinKeyTransitionNotice(t *testing.T) {
	f := newTransitionFixture(t)
	k := f.app.StakingKeeper
	require.Equal(t, types.DefaultMinKeyTransitionNotice, k.MinKeyTransitionNotice(f.sh.Ctx))

	f.setNotice(time.Minute)
	f.endBlock(t, 11)
	f.after(f.notice())
	f.endBlock(t, 12)
	require.ErrorIs(t, f.pass([]string{pq}, f.now().Add(time.Hour)), types.ErrInvalidKeyTransition, "the default minimum")
	require.NoError(t, f.pass([]string{pq}, f.now().Add(types.DefaultMinKeyTransitionNotice)))
	require.NoError(t, f.pass(nil, time.Time{}))

	k.InitKeyTransitionGenesis(f.sh.Ctx, &types.GenesisState{MinKeyTransitionNotice: 30 * time.Second})
	require.Equal(t, 30*time.Second, k.MinKeyTransitionNotice(f.sh.Ctx))
	f.after(types.DefaultMinKeyTransitionNotice)
	f.endBlock(t, 13)
	require.ErrorIs(t, f.pass([]string{pq}, f.now().Add(45*time.Second)), types.ErrInvalidKeyTransition, "the parameter")
	require.NoError(t, f.pass([]string{pq}, f.now().Add(time.Minute)))
}

// TestOrderlyKeyTransition removes ed25519 at a switch time the notice allows:
// every validator with an ML-DSA-44 key switches to it, the one without is
// jailed, and ed25519 is recorded as removed.
func TestOrderlyKeyTransition(t *testing.T) {
	f := newTransitionFixture(t)
	k := f.app.StakingKeeper
	pqPks := f.commitAll(t, 8)

	f.atHeight(15)
	switchTime := f.now().Add(f.notice())
	require.ErrorIs(t, f.pass([]string{pq}, switchTime.Add(-time.Second)), types.ErrInvalidKeyTransition)
	require.NoError(t, f.pass([]string{pq}, switchTime))
	require.NoError(t, f.delegate(f.vals[1]), "a scheduled transition does not freeze stake")

	require.Empty(t, f.endBlock(t, 16), "nothing happens before the switch time")
	require.Equal(t, []string{string(tmcrypto.KeyTypeEd25519), pq}, f.storedKeyTypes())

	f.sh.Ctx = f.sh.Ctx.WithBlockTime(switchTime)
	require.Empty(t, f.endBlock(t, 30), "the first block changes no key")
	require.ErrorIs(t, f.pass([]string{pq}, switchTime.Add(time.Hour)), types.ErrInvalidKeyTransition, "a switching transition cannot be replaced")

	updates := f.endBlock(t, 31)
	require.Equal(t, []string{pq}, f.storedKeyTypes())
	require.Equal(t, int64(0), updates[tmPk(t, f.oldPks[0])])
	for i, v := range f.vals[1:] {
		require.Equal(t, int64(0), updates[tmPk(t, f.oldPks[i+1])])
		require.Equal(t, f.sh.CheckValidator(v, types.Bonded, false).ConsensusPower(k.PowerReduction(f.sh.Ctx)), updates[tmPk(t, pqPks[i])])
	}
	f.sh.CheckValidator(f.vals[0], types.Unbonding, true)
	_, found := k.GetKeyTransition(f.sh.Ctx)
	require.False(t, found)

	events := f.sh.Ctx.EventManager().Events()
	requireKeyEventLayouts(t, events)
	require.Len(t, eventsOfType(events, types.EventTypeKeyTransitionScheduled), 1)
	applied := eventsOfType(events, types.EventTypeKeyTransitionApplied)
	require.Len(t, applied, 1)
	require.Equal(t, string(tmcrypto.KeyTypeEd25519), applied[0][types.AttributeKeyRemovedKeyTypes])
	require.Equal(t, "33", applied[0][types.AttributeKeyRemovalHeight])

	// A removed classical scheme cannot come back.
	f.atHeight(40)
	require.ErrorIs(t, f.pass([]string{pq, string(tmcrypto.KeyTypeEd25519)}, f.now()), types.ErrInvalidKeyTransition)

	// Evidence against an ed25519 signature from before the removal height
	// does not slash once that height is reached.
	oldAddr := sdk.GetConsAddress(f.oldPks[1])
	require.False(t, k.IsEvidenceSlashable(f.sh.Ctx, oldAddr, 32))
	require.False(t, k.IsEvidenceSlashable(f.sh.Ctx, sdk.GetConsAddress(f.oldPks[0]), 32), "the jailed validator's key is still ed25519")
	require.True(t, k.IsEvidenceSlashable(f.sh.Ctx, sdk.GetConsAddress(pqPks[0]), 32))
	f.atHeight(32)
	require.True(t, k.IsEvidenceSlashable(f.sh.Ctx, oldAddr, 31), "evidence included before the removal height still slashes")
}

// TestKeyTransitionRules rejects transitions that keep no committable scheme or
// add a classical one, and allows adding every committable scheme without
// notice.
func TestKeyTransitionRules(t *testing.T) {
	f := newFixture(t, 4)
	f.setStoredKeyTypes(string(tmcrypto.KeyTypeEd25519))
	require.ErrorIs(t, f.pass([]string{string(tmcrypto.KeyTypeEd25519)}, f.now()), types.ErrInvalidKeyTransition)
	require.ErrorIs(t, f.pass(nil, time.Time{}), types.ErrInvalidKeyTransition, "nothing to withdraw")
	f.setStoredKeyTypes(string(tmcrypto.KeyTypeMLDSA44))
	err := f.pass([]string{string(tmcrypto.KeyTypeMLDSA44), string(tmcrypto.KeyTypeEd25519)}, f.now())
	require.ErrorIs(t, err, types.ErrInvalidKeyTransition)
	require.ErrorContains(t, err, "classical", "a classical scheme is never added")
	f.setStoredKeyTypes(string(tmcrypto.KeyTypeEd25519))

	allTypes := make([]string, 0, len(tmcrypto.KeyTypes))
	for _, kt := range tmcrypto.KeyTypes {
		allTypes = append(allTypes, string(kt))
	}
	f.setStoredMaxBytes(tmtypes.DefaultBlockParams().MaxBytes)
	require.NoError(t, f.pass(allTypes, f.now()))
	require.Empty(t, f.endBlock(t, 11))
	require.Empty(t, f.endBlock(t, 12))
	require.Equal(t, allTypes, f.storedKeyTypes())
}

// TestKeyTransitionCommitMustFit refuses a scheme whose commit by
// MaxValidators validators leaves no room for block data.
func TestKeyTransitionCommitMustFit(t *testing.T) {
	f := newFixture(t, 4)
	k := f.app.StakingKeeper
	f.setStoredKeyTypes(string(tmcrypto.KeyTypeEd25519))
	f.setStoredMaxBytes(200_000)
	keyTypes := []string{string(tmcrypto.KeyTypeEd25519), string(tmcrypto.KeyTypeSLHDSASHA2128s)}

	// 35 SLH-DSA signatures take about 277,000 bytes.
	require.Equal(t, uint32(35), k.MaxValidators(f.sh.Ctx))
	err := f.pass(keyTypes, f.now())
	require.ErrorIs(t, err, types.ErrInvalidKeyTransition)
	require.ErrorContains(t, err, "no room for block data")

	// 20 take about 158,000.
	params := k.GetParams(f.sh.Ctx)
	params.MaxValidators = 20
	k.SetParams(f.sh.Ctx, params)
	require.NoError(t, f.pass(keyTypes, f.now()))
}

// TestKeyTransitionRemovesSchemeThatNoLongerFits removes an allowed scheme
// whose commit by MaxValidators validators leaves no room for block data, and
// refuses a transition that keeps it.
func TestKeyTransitionRemovesSchemeThatNoLongerFits(t *testing.T) {
	f := newFixture(t, 4)
	slh := string(tmcrypto.KeyTypeSLHDSASHA2128s)
	f.setStoredKeyTypes(string(tmcrypto.KeyTypeEd25519), pq, slh)
	f.setStoredMaxBytes(200_000)
	require.Equal(t, uint32(35), f.app.StakingKeeper.MaxValidators(f.sh.Ctx))

	switchTime := f.now().Add(f.notice())
	require.ErrorContains(t, f.pass([]string{pq, slh}, switchTime), "no room for block data")
	require.NoError(t, f.pass([]string{string(tmcrypto.KeyTypeEd25519), pq}, switchTime))
}

// TestKeyTransitionPostponeAndWithdraw postpones a scheduled removal without
// fresh notice, refuses to advance it without notice, and withdraws it.
func TestKeyTransitionPostponeAndWithdraw(t *testing.T) {
	f := newTransitionFixture(t)
	k := f.app.StakingKeeper
	first := f.now().Add(f.notice())
	require.NoError(t, f.pass([]string{pq}, first))

	f.after(f.notice() / 2)
	require.ErrorIs(t, f.pass([]string{pq}, first.Add(-time.Hour)), types.ErrInvalidKeyTransition, "advancing needs notice")
	require.ErrorIs(t, f.pass([]string{string(tmcrypto.KeyTypeMLDSA65)}, first.Add(time.Hour)), types.ErrInvalidKeyTransition,
		"postponing while removing a scheme the scheduled transition keeps needs notice")
	require.NoError(t, f.pass([]string{pq}, first.Add(time.Hour)), "postponing does not")
	scheduled, found := k.GetKeyTransition(f.sh.Ctx)
	require.True(t, found)
	require.Equal(t, first.Add(time.Hour), scheduled.SwitchTime)

	require.NoError(t, f.pass(nil, time.Time{}))
	_, found = k.GetKeyTransition(f.sh.Ctx)
	require.False(t, found)
	f.sh.Ctx = f.sh.Ctx.WithBlockTime(first.Add(2 * time.Hour))
	require.Empty(t, f.endBlock(t, 20))
	require.Empty(t, f.endBlock(t, 21))
	require.Equal(t, []string{string(tmcrypto.KeyTypeEd25519), pq}, f.storedKeyTypes())

	events := f.sh.Ctx.EventManager().Events()
	requireKeyEventLayouts(t, events)
	require.Len(t, eventsOfType(events, types.EventTypeKeyTransitionWithdrawn), 1)
}

// TestKeyTransitionNoticeReduction keeps a reduced notice from taking effect,
// in the block it is set and afterwards, until the old notice has passed.
func TestKeyTransitionNoticeReduction(t *testing.T) {
	f := newTransitionFixture(t)
	day := 24 * time.Hour
	old := f.notice()
	f.setNotice(2 * day)
	require.ErrorIs(t, f.pass([]string{pq}, f.now().Add(3*day)), types.ErrInvalidKeyTransition, "same block")
	f.endBlock(t, 11)
	f.after(10 * day)
	f.endBlock(t, 12)
	require.ErrorIs(t, f.pass([]string{pq}, f.now().Add(3*day)), types.ErrInvalidKeyTransition, "within the old notice")
	require.NoError(t, f.pass([]string{pq}, f.now().Add(old)))
	require.NoError(t, f.pass(nil, time.Time{}))

	f.after(old - 10*day)
	f.endBlock(t, 13)
	require.NoError(t, f.pass([]string{pq}, f.now().Add(2*day)), "the old notice has passed")
}

// TestKeyTransitionNoticeReducedTwice keeps the higher floor in force, for the
// longer of the two old notices, when a notice is reduced again before the
// first reduction's floor lapses.
func TestKeyTransitionNoticeReducedTwice(t *testing.T) {
	f := newTransitionFixture(t)
	day := 24 * time.Hour
	f.setNotice(10 * day)
	f.endBlock(t, 11)
	f.after(f.notice() + day) // The floor of the reduction to 10 days lapses.
	f.endBlock(t, 12)
	f.setNotice(9 * day)
	f.endBlock(t, 13)
	start := f.now()
	f.after(5 * day)
	f.setNotice(day)
	f.endBlock(t, 14)

	// The 10 day floor now holds until the 9 day notice set at day 5 has passed.
	f.sh.Ctx = f.sh.Ctx.WithBlockTime(start.Add(12 * day))
	f.endBlock(t, 15)
	require.ErrorIs(t, f.pass([]string{pq}, f.now().Add(9*day)), types.ErrInvalidKeyTransition)
	require.NoError(t, f.pass([]string{pq}, f.now().Add(10*day)))
	require.NoError(t, f.pass(nil, time.Time{}))

	f.sh.Ctx = f.sh.Ctx.WithBlockTime(start.Add(15 * day))
	f.endBlock(t, 16)
	require.NoError(t, f.pass([]string{pq}, f.now().Add(2*day)), "both old notices have passed")
}

// TestInitKeyTransitionGenesis sets a scheduled key transition and the removal
// heights of the schemes earlier transitions removed.
func TestInitKeyTransitionGenesis(t *testing.T) {
	f := newTransitionFixture(t)
	k := f.app.StakingKeeper
	scheduled := types.KeyTransition{PubKeyTypes: []string{pq}, SwitchTime: f.now().Add(f.notice()).UTC()}
	k.InitKeyTransitionGenesis(f.sh.Ctx, &types.GenesisState{
		KeyTransition:          &scheduled,
		ConsPubKeyTypeRemovals: []types.ConsPubKeyTypeRemoval{{PubKeyType: string(tmcrypto.KeyTypeEd25519), Height: 20}},
	})
	got, found := k.GetKeyTransition(f.sh.Ctx)
	require.True(t, found)
	require.Equal(t, scheduled.PubKeyTypes, got.PubKeyTypes)
	require.True(t, scheduled.SwitchTime.Equal(got.SwitchTime))

	classical := sdk.GetConsAddress(f.oldPks[0])
	require.False(t, k.IsEvidenceSlashable(f.sh.Ctx.WithBlockHeight(20), classical, 19))
	require.True(t, k.IsEvidenceSlashable(f.sh.Ctx.WithBlockHeight(19), classical, 18), "included before the removal")
	require.True(t, k.IsEvidenceSlashable(f.sh.Ctx.WithBlockHeight(21), classical, 20), "signed after the removal")
}

// TestKeyTransitionCancelledAtSwitch cancels a transition when, at its switch
// time, the validators with an eligible key hold two thirds of the stake or
// less.
func TestKeyTransitionCancelledAtSwitch(t *testing.T) {
	f := newTransitionFixture(t)
	k := f.app.StakingKeeper
	pqPks := f.commitAll(t, 8)
	f.atHeight(15)
	switchTime := f.now().Add(f.notice())
	require.NoError(t, f.pass([]string{pq}, switchTime))

	// The validator without an ML-DSA-44 key gains stake before the switch,
	// leaving the others 90 of 140.
	f.atHeight(25)
	require.NoError(t, f.delegatePower(f.vals[0], 40))
	require.Len(t, f.endBlock(t, 25), 1)

	f.sh.Ctx = f.sh.Ctx.WithBlockTime(switchTime)
	require.Empty(t, f.endBlock(t, 30))
	_, found := k.GetKeyTransition(f.sh.Ctx)
	require.False(t, found)
	require.Empty(t, f.endBlock(t, 31))
	require.Equal(t, []string{string(tmcrypto.KeyTypeEd25519), pq}, f.storedKeyTypes())
	for _, v := range f.vals {
		f.sh.CheckValidator(v, types.Bonded, false)
	}
	require.NoError(t, f.decommit(t, f.vals[3], pqPks[2]), "a cancelled transition no longer distrusts ed25519")

	events := f.sh.Ctx.EventManager().Events()
	requireKeyEventLayouts(t, events)
	cancelled := eventsOfType(events, types.EventTypeKeyTransitionCancelled)
	require.Len(t, cancelled, 1)
	require.Equal(t, k.TotalBondedTokens(f.sh.Ctx).String(), cancelled[0][types.AttributeKeyBondedTokens])
	require.Equal(t, strings.Join(f.storedKeyTypes(), ","), cancelled[0][types.AttributeKeyAllowedKeyTypes])
}

// TestKeyTransitionCancelledAfterWidening cancels a transition when a validator
// without a key of the new scheme gains stake between the widening block and
// the switch, leaving both schemes allowed.
func TestKeyTransitionCancelledAfterWidening(t *testing.T) {
	f := newTransitionFixture(t)
	k := f.app.StakingKeeper
	pqPks := f.commitAll(t, 8)
	f.atHeight(15)
	switchTime := f.now().Add(f.notice())
	require.NoError(t, f.pass([]string{pq}, switchTime))

	f.sh.Ctx = f.sh.Ctx.WithBlockTime(switchTime)
	require.Empty(t, f.endBlock(t, 30))
	widened, found := k.GetKeyTransition(f.sh.Ctx)
	require.True(t, found)
	require.True(t, widened.Widened)
	f.atHeight(31)
	require.ErrorIs(t, f.decommit(t, f.vals[3], pqPks[2]), types.ErrConsPubKeyNotEligible, "a switching transition distrusts ed25519")

	// The validator without an ML-DSA-44 key gains stake in the next block,
	// leaving the others 90 of 140.
	require.NoError(t, f.delegatePower(f.vals[0], 40))
	require.Equal(t, map[string]int64{tmPk(t, f.oldPks[0]): 50}, f.endBlock(t, 31), "only the delegation changes the validator set")
	_, found = k.GetKeyTransition(f.sh.Ctx)
	require.False(t, found)
	require.Equal(t, []string{string(tmcrypto.KeyTypeEd25519), pq}, f.storedKeyTypes())
	for _, v := range f.vals {
		f.sh.CheckValidator(v, types.Bonded, false)
	}
	require.True(t, k.IsEvidenceSlashable(f.sh.Ctx.WithBlockHeight(40), sdk.GetConsAddress(f.oldPks[0]), 30),
		"no scheme was removed")
	cancelled := eventsOfType(f.sh.Ctx.EventManager().Events(), types.EventTypeKeyTransitionCancelled)
	require.Len(t, cancelled, 1)
	require.Equal(t, string(tmcrypto.KeyTypeEd25519)+","+pq, cancelled[0][types.AttributeKeyAllowedKeyTypes],
		"the event names both schemes, which the cancellation leaves allowed")
	require.NoError(t, f.decommit(t, f.vals[3], pqPks[2]), "a cancelled transition no longer distrusts ed25519")
}

// TestDecommitRefusedForASchemeApprovedForRemoval refuses a decommitment
// signed by an active key of a scheme a scheduled key transition removes, from
// the block that schedules it until it is withdrawn.
func TestDecommitRefusedForASchemeApprovedForRemoval(t *testing.T) {
	f := newTransitionFixture(t)
	val := f.vals[1]
	standby := f.commitAt(t, 8, val, "standby")
	spare := f.commitAt(t, 8, val, "spare")
	f.atHeight(15)
	require.NoError(t, f.decommit(t, val, spare), "nothing is scheduled")
	spare = f.commitAt(t, 15, val, "spare")

	require.NoError(t, f.pass([]string{pq}, f.now().Add(f.notice())))
	require.ErrorIs(t, f.decommit(t, val, spare), types.ErrConsPubKeyNotEligible, "the approval block distrusts ed25519")
	f.atHeight(16)
	require.ErrorIs(t, f.decommit(t, val, spare), types.ErrConsPubKeyNotEligible)
	migrate, err := f.commit(t, val, pq, "migrate")
	require.NoError(t, err, "a distrusted active key may still commit")

	require.NoError(t, f.pass(nil, time.Time{}))
	require.NoError(t, f.decommit(t, val, spare), "a withdrawn transition no longer distrusts ed25519")

	require.NoError(t, f.pass([]string{pq}, f.now().Add(f.notice())))
	require.NoError(t, f.activate(t, val, standby))
	require.NoError(t, f.decommit(t, val, migrate), "a kept scheme's key may decommit")
}

// TestDecommitRefusedForASchemeRemovedAtGenesis refuses a decommitment signed
// by an active key of a scheme the genesis's scheduled key transition removes.
func TestDecommitRefusedForASchemeRemovedAtGenesis(t *testing.T) {
	f := newTransitionFixture(t)
	val := f.vals[1]
	standby := f.commitAt(t, 8, val, "standby")
	scheduled := types.KeyTransition{PubKeyTypes: []string{pq}, SwitchTime: f.now().Add(f.notice()).UTC()}
	f.app.StakingKeeper.InitKeyTransitionGenesis(f.sh.Ctx, &types.GenesisState{KeyTransition: &scheduled})
	require.ErrorIs(t, f.decommit(t, val, standby), types.ErrConsPubKeyNotEligible)
}

// noValidatorParams is a consensus parameters store without validator parameters.
type noValidatorParams struct{}

func (noValidatorParams) GetConsensusParams(sdk.Context) *tmproto.ConsensusParams {
	return &tmproto.ConsensusParams{}
}

func (noValidatorParams) StoreConsensusParams(sdk.Context, *tmproto.ConsensusParams) {
	panic("stored consensus parameters")
}

// TestKeyTransitionWithoutValidatorParams rejects a proposal, and leaves a
// scheduled transition in place, when the consensus parameters have no
// validator parameters.
func TestKeyTransitionWithoutValidatorParams(t *testing.T) {
	f := newTransitionFixture(t)
	k := &f.app.StakingKeeper
	f.commitAll(t, 8)
	f.atHeight(15)
	switchTime := f.now().Add(f.notice())
	require.NoError(t, f.pass([]string{pq}, switchTime))

	k.SetConsensusParamsStore(noValidatorParams{})
	err := f.pass([]string{pq}, switchTime.Add(time.Hour))
	require.Error(t, err)
	require.Contains(t, err.Error(), "no validator parameters")

	f.sh.Ctx = f.sh.Ctx.WithBlockTime(switchTime)
	require.Empty(t, f.endBlock(t, 30))
	scheduled, found := k.GetKeyTransition(f.sh.Ctx)
	require.True(t, found)
	require.False(t, scheduled.Widened)
}

// TestKeyCommitCutoff switches only to keys committed before a cutoff set in
// genesis, and freezes stake while it holds.
func TestKeyCommitCutoff(t *testing.T) {
	f := newTransitionFixture(t)
	k := f.app.StakingKeeper
	const cutoff = 11
	pqPks := f.commitAll(t, 8)
	late := f.commitAt(t, 12, f.vals[0], "pq-late")
	require.NoError(t, k.InitConsKeyGenesis(f.sh.Ctx, &types.GenesisState{KeyCommitCutoffHeight: cutoff}))
	require.ErrorIs(t, f.delegate(f.vals[1]), types.ErrStakeFrozen)

	f.atHeight(15)
	switchTime := f.now().Add(f.notice())
	require.NoError(t, f.pass([]string{pq}, switchTime))
	f.sh.Ctx = f.sh.Ctx.WithBlockTime(switchTime)
	require.Empty(t, f.endBlock(t, 20))
	updates := f.endBlock(t, 21)
	require.NotContains(t, updates, tmPk(t, late))
	require.Contains(t, updates, tmPk(t, pqPks[0]))
	f.sh.CheckValidator(f.vals[0], types.Unbonding, true)

	f.atHeight(22)
	require.ErrorIs(t, f.activate(t, f.vals[0], late), types.ErrConsPubKeyNotEligible)
	require.ErrorIs(t, f.app.SlashingKeeper.Unjail(f.sh.Ctx, f.vals[0]), slashingtypes.ErrValidatorJailed)
	require.Equal(t, int64(cutoff), k.KeyCommitCutoffHeight(f.sh.Ctx))
}

// TestCreateValidatorKeyRules creates validators only with an allowed key,
// proven by its signature when committable, and not with a scheme a scheduled
// key transition removes.
func TestCreateValidatorKeyRules(t *testing.T) {
	f := newFixture(t, 4)
	f.setStoredKeyTypes(string(tmcrypto.KeyTypeEd25519), string(tmcrypto.KeyTypeMLDSA44), string(tmcrypto.KeyTypeMLDSA65))
	addrs := seiapp.AddTestAddrsIncremental(f.app, f.sh.Ctx, 8, f.app.StakingKeeper.TokensFromConsensusPower(f.sh.Ctx, 1000))
	vals := seiapp.ConvertAddrsToValAddrs(addrs[4:])
	stake := f.app.StakingKeeper.TokensFromConsensusPower(f.sh.Ctx, 10)
	create := func(val sdk.ValAddress, pk cryptotypes.PubKey, proof []byte) error {
		msg := f.sh.CreateValidatorMsg(val, pk, stake)
		msg.PubkeyProof = proof
		_, err := f.msgs().CreateValidator(sdk.WrapSDKContext(f.sh.Ctx), msg)
		return err
	}
	prove := func(val sdk.ValAddress, priv tmcrypto.PrivKey, pk cryptotypes.PubKey) []byte {
		msg, err := types.KeyOpMessage(tmcrypto.AuthKindValPop, f.sh.Ctx.ChainID(), val, nil, 0, pk)
		require.NoError(t, err)
		return priv.SignRaw(msg).Bytes()
	}

	priv, pk := pqKey(t, string(tmcrypto.KeyTypeMLDSA44), "new-mldsa")
	require.ErrorIs(t, create(vals[0], pk, nil), types.ErrInvalidConsPubKeyProof)
	require.ErrorIs(t, create(vals[0], pk, prove(vals[1], priv, pk)), types.ErrInvalidConsPubKeyProof, "proof for another validator")
	mldsa65Priv, mldsa65 := pqKey(t, string(tmcrypto.KeyTypeMLDSA65), "new-mldsa65")
	require.NoError(t, create(vals[1], mldsa65, prove(vals[1], mldsa65Priv, mldsa65)))
	wrongNonce := f.sh.CreateValidatorMsg(vals[0], pk, stake)
	wrongNonce.PubkeyProof, wrongNonce.ValidatorKeyNonce = prove(vals[0], priv, pk), 1
	_, err := f.msgs().CreateValidator(sdk.WrapSDKContext(f.sh.Ctx), wrongNonce)
	require.ErrorIs(t, err, types.ErrInvalidConsPubKeyProof)
	require.NoError(t, create(vals[0], pk, prove(vals[0], priv, pk)))
	require.Equal(t, uint64(1), f.app.StakingKeeper.ConsKeySequence(f.sh.Ctx, vals[0]), "creation consumes the nonce")

	require.NoError(t, f.pass([]string{string(tmcrypto.KeyTypeMLDSA44)}, f.now().Add(f.notice())))
	_, ed := pqKey(t, string(tmcrypto.KeyTypeEd25519), "new-ed25519")
	require.ErrorIs(t, create(vals[2], ed, nil), types.ErrValidatorPubKeyTypeNotSupported, "a scheduled transition removes ed25519")
}

// TestKeyTransitionOutlook reports, for the validator whose active key this
// node holds, whether a transition switches it to a key the node holds, to one
// it does not, or jails it for want of a key or because of the cutoff.
func TestKeyTransitionOutlook(t *testing.T) {
	f := newTransitionFixture(t)
	k := f.app.StakingKeeper
	pqPks := f.commitAll(t, 8)
	f.atHeight(15)
	removeEd25519 := types.KeyTransition{PubKeyTypes: []string{pq}, SwitchTime: f.now().Add(f.notice())}
	outlook := func(t *testing.T, tr types.KeyTransition, local ...cryptotypes.PubKey) (keeper.KeyTransitionOutlook, cryptotypes.PubKey) {
		t.Helper()
		k.SetLocalConsPubKeys(local)
		o, pk, err := k.KeyTransitionOutlook(f.sh.Ctx, tr)
		require.NoError(t, err)
		return o, pk
	}

	o, pk := outlook(t, removeEd25519, f.oldPks[1], pqPks[0])
	require.Equal(t, keeper.OutlookSwitchHeld, o)
	require.True(t, pk.Equals(pqPks[0]))

	o, pk = outlook(t, removeEd25519, f.oldPks[2])
	require.Equal(t, keeper.OutlookSwitchNotHeld, o)
	require.True(t, pk.Equals(pqPks[1]))

	o, _ = outlook(t, removeEd25519, f.oldPks[0])
	require.Equal(t, keeper.OutlookJailNoKey, o)

	o, _ = outlook(t, types.KeyTransition{PubKeyTypes: []string{string(tmcrypto.KeyTypeEd25519), pq}, SwitchTime: removeEd25519.SwitchTime}, f.oldPks[1])
	require.Equal(t, keeper.OutlookUnaffected, o, "the active key stays eligible")
	o, _ = outlook(t, removeEd25519, pqPks[0])
	require.Equal(t, keeper.OutlookUnknown, o, "the node holds no validator's active key")
	o, _ = outlook(t, removeEd25519)
	require.Equal(t, keeper.OutlookUnknown, o, "a remote signer leaves the node no keys")

	late := f.commitAt(t, 12, f.vals[0], "pq-late")
	require.NoError(t, k.InitConsKeyGenesis(f.sh.Ctx, &types.GenesisState{KeyCommitCutoffHeight: 11}))
	f.atHeight(15)
	o, pk = outlook(t, removeEd25519, f.oldPks[0], late)
	require.Equal(t, keeper.OutlookJailCutoff, o)
	require.True(t, pk.Equals(late))
}

// TestKeyTransitionReadinessLog logs each outlook at its level.
func TestKeyTransitionReadinessLog(t *testing.T) {
	f := newTransitionFixture(t)
	k := f.app.StakingKeeper
	pqPks := f.commitAll(t, 8)
	f.atHeight(15)
	removeEd25519 := types.KeyTransition{PubKeyTypes: []string{pq}, SwitchTime: f.now().Add(f.notice())}
	logged := func(tr types.KeyTransition, local ...cryptotypes.PubKey) string {
		k.SetLocalConsPubKeys(local)
		return k.LogKeyTransitionReadiness(f.sh.Ctx, tr)
	}
	require.Empty(t, logged(types.KeyTransition{PubKeyTypes: []string{string(tmcrypto.KeyTypeEd25519), pq}, SwitchTime: removeEd25519.SwitchTime}, f.oldPks[1]))

	out := logged(removeEd25519, f.oldPks[1], pqPks[0])
	require.Contains(t, out, "level=INFO")
	require.Contains(t, out, "validator="+f.vals[1].String())
	require.Contains(t, out, "key="+sdk.GetConsAddress(pqPks[0]).String())
	require.Contains(t, logged(removeEd25519, f.oldPks[2]), "level=ERROR msg=\"key transition will switch this node's validator automatically to a committed key this node does not hold")
	require.Contains(t, logged(removeEd25519, f.oldPks[0]), "level=ERROR msg=\"key transition will jail this node's validator: it has no committed key")
	require.Contains(t, logged(removeEd25519), "level=WARN")

	late := f.commitAt(t, 12, f.vals[0], "pq-late")
	require.NoError(t, k.InitConsKeyGenesis(f.sh.Ctx, &types.GenesisState{KeyCommitCutoffHeight: 11}))
	f.atHeight(15)
	out = logged(removeEd25519, f.oldPks[0], late)
	require.Contains(t, out, "level=ERROR")
	require.Contains(t, out, "cutoff=11")
}
