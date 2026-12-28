package keeper_test

import (
	"fmt"
	"strconv"
	"testing"
	"time"

	evidencetypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/evidence/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/slashing"

	abci "github.com/sei-protocol/sei-chain/sei-tendermint/abci/types"
	tmcrypto "github.com/sei-protocol/sei-chain/sei-tendermint/crypto"
	tmproto "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/types"
	"github.com/stretchr/testify/require"

	seiapp "github.com/sei-protocol/sei-chain/app"
	cryptocodec "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/codec"
	cryptotypes "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/types"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	slashingtypes "github.com/sei-protocol/sei-chain/sei-cosmos/x/slashing/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/staking"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/keeper"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/teststaking"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/types"
)

func pqKey(t *testing.T, keyType, seed string) (tmcrypto.PrivKey, cryptotypes.PubKey) {
	t.Helper()
	priv := tmcrypto.TestPrivKey(tmcrypto.KeyType(keyType), []byte(seed))
	pk, err := cryptocodec.FromTmPubKeyInterface(priv.Public())
	require.NoError(t, err)
	return priv, pk
}

func withKeyTypes(ctx sdk.Context, keyTypes ...string) sdk.Context {
	return ctx.WithConsensusParams(&tmproto.ConsensusParams{
		Validator: &tmproto.ValidatorParams{PubKeyTypes: keyTypes},
		Evidence:  &tmproto.EvidenceParams{MaxAgeNumBlocks: 100, MaxAgeDuration: time.Hour},
	})
}

// rotationFixture is an app with two bonded ed25519 validators.
type rotationFixture struct {
	app    *seiapp.App
	sh     *teststaking.Helper
	vals   []sdk.ValAddress
	oldPks []cryptotypes.PubKey
	privs  map[string]tmcrypto.PrivKey // by consensus address
	// created holds the events of the validators' creation, which the
	// handler emits into its own event manager.
	created sdk.Events
}

func newRotationFixture(t *testing.T) *rotationFixture {
	return newFixture(t, 2)
}

// newFixture returns an app with n bonded ed25519 validators of powers 10, 20, ...
func newFixture(t *testing.T, n int) *rotationFixture {
	app := seiapp.Setup(t, false, false, false)
	ctx := app.BaseApp.NewContext(false, tmproto.Header{Height: 10, Time: time.Unix(1_700_000_000, 0)})
	ctx = withKeyTypes(ctx, string(tmcrypto.KeyTypeEd25519), string(tmcrypto.KeyTypeMLDSA44))

	addrs := seiapp.AddTestAddrsIncremental(app, ctx, n, app.StakingKeeper.TokensFromConsensusPower(ctx, 1000))
	vals := seiapp.ConvertAddrsToValAddrs(addrs)
	sh := teststaking.NewHelper(t, ctx, app.StakingKeeper)
	sh.Denom = app.StakingKeeper.BondDenom(ctx)
	f := &rotationFixture{app: app, sh: sh, vals: vals, privs: map[string]tmcrypto.PrivKey{}}
	for i, v := range vals {
		_, pk := f.key(t, string(tmcrypto.KeyTypeEd25519), "validator-"+v.String())
		f.oldPks = append(f.oldPks, pk)
		res := sh.Handle(sh.CreateValidatorMsg(v, pk, app.StakingKeeper.TokensFromConsensusPower(ctx, int64(10*(i+1)))), true)
		f.created = append(f.created, res.GetEvents()...)
	}
	staking.EndBlocker(sh.Ctx, app.StakingKeeper)
	for _, v := range vals {
		sh.CheckValidator(v, types.Bonded, false)
	}
	return f
}

func (f *rotationFixture) msgs() types.MsgServer { return keeper.NewMsgServerImpl(f.app.StakingKeeper) }

// key returns the key of keyType made from seed, remembering its private key.
func (f *rotationFixture) key(t *testing.T, keyType, seed string) (tmcrypto.PrivKey, cryptotypes.PubKey) {
	t.Helper()
	priv, pk := pqKey(t, keyType, seed)
	f.privs[sdk.GetConsAddress(pk).String()] = priv
	return priv, pk
}

// priv returns the private key of pk, which key made.
func (f *rotationFixture) priv(t *testing.T, pk cryptotypes.PubKey) tmcrypto.PrivKey {
	t.Helper()
	priv, ok := f.privs[sdk.GetConsAddress(pk).String()]
	require.True(t, ok, "unknown key %s", sdk.GetConsAddress(pk))
	return priv
}

// activePriv returns the private key of val's active key.
func (f *rotationFixture) activePriv(t *testing.T, val sdk.ValAddress) tmcrypto.PrivKey {
	t.Helper()
	v, found := f.app.StakingKeeper.GetValidator(f.sh.Ctx, val)
	require.True(t, found)
	pk, err := v.ConsPubKey()
	require.NoError(t, err)
	return f.priv(t, pk)
}

func (f *rotationFixture) sequence(val sdk.ValAddress) uint64 {
	return f.app.StakingKeeper.ConsKeySequence(f.sh.Ctx, val)
}

// keyOpSig returns signer's signature over the key operation message of kind
// for val naming pk, at val's current sequence and active key, or nil when no
// key operation may name pk.
func (f *rotationFixture) keyOpSig(t *testing.T, kind byte, val sdk.ValAddress, pk cryptotypes.PubKey, signer tmcrypto.PrivKey) []byte {
	t.Helper()
	v, found := f.app.StakingKeeper.GetValidator(f.sh.Ctx, val)
	require.True(t, found)
	active, err := v.GetConsAddr()
	require.NoError(t, err)
	msg, err := types.KeyOpMessage(kind, f.sh.Ctx.ChainID(), val, active, f.sequence(val), pk)
	if err != nil {
		return nil
	}
	return signer.SignRaw(msg).Bytes()
}

// commitMsg returns val's operator's message committing val to pk, signed by
// pk's private key and by val's active key.
func (f *rotationFixture) commitMsg(t *testing.T, val sdk.ValAddress, pk cryptotypes.PubKey) *types.MsgCommitConsPubKey {
	t.Helper()
	msg, err := types.NewMsgCommitConsPubKey(sdk.AccAddress(val), val, pk,
		f.keyOpSig(t, tmcrypto.AuthKindValPop, val, pk, f.priv(t, pk)),
		f.keyOpSig(t, tmcrypto.AuthKindValRotate, val, pk, f.activePriv(t, val)))
	require.NoError(t, err)
	return msg
}

func (f *rotationFixture) sendCommit(msg *types.MsgCommitConsPubKey) error {
	_, err := f.msgs().CommitConsPubKey(sdk.WrapSDKContext(f.sh.Ctx), msg)
	return err
}

// commit commits val to the key of keyType made from seed.
func (f *rotationFixture) commit(t *testing.T, val sdk.ValAddress, keyType, seed string) (cryptotypes.PubKey, error) {
	t.Helper()
	_, pk := f.key(t, keyType, seed)
	return pk, f.sendCommit(f.commitMsg(t, val, pk))
}

// activateSignedBy makes pk val's active key with signer's signature.
func (f *rotationFixture) activateSignedBy(t *testing.T, val sdk.ValAddress, pk cryptotypes.PubKey, signer tmcrypto.PrivKey) error {
	t.Helper()
	proof := f.keyOpSig(t, tmcrypto.AuthKindValActivate, val, pk, signer)
	msg, err := types.NewMsgActivateConsPubKey(sdk.AccAddress(val), val, pk, proof)
	require.NoError(t, err)
	_, err = f.msgs().ActivateConsPubKey(sdk.WrapSDKContext(f.sh.Ctx), msg)
	return err
}

func (f *rotationFixture) activate(t *testing.T, val sdk.ValAddress, pk cryptotypes.PubKey) error {
	t.Helper()
	return f.activateSignedBy(t, val, pk, f.priv(t, pk))
}

// decommitSignedBy removes val's commitment to pk with signer's signature.
func (f *rotationFixture) decommitSignedBy(t *testing.T, val sdk.ValAddress, pk cryptotypes.PubKey, signer tmcrypto.PrivKey) error {
	t.Helper()
	proof := f.keyOpSig(t, tmcrypto.AuthKindValDecommit, val, pk, signer)
	msg, err := types.NewMsgDecommitConsPubKey(sdk.AccAddress(val), val, pk, proof)
	require.NoError(t, err)
	_, err = f.msgs().DecommitConsPubKey(sdk.WrapSDKContext(f.sh.Ctx), msg)
	return err
}

func (f *rotationFixture) decommit(t *testing.T, val sdk.ValAddress, pk cryptotypes.PubKey) error {
	t.Helper()
	return f.decommitSignedBy(t, val, pk, f.activePriv(t, val))
}

// rotate commits val to the key of keyType made from seed and activates it.
func (f *rotationFixture) rotate(t *testing.T, val sdk.ValAddress, keyType, seed string) (cryptotypes.PubKey, error) {
	t.Helper()
	pk, err := f.commit(t, val, keyType, seed)
	if err != nil {
		return pk, err
	}
	return pk, f.activate(t, val, pk)
}

func tmPk(t *testing.T, pk cryptotypes.PubKey) string {
	t.Helper()
	p, err := cryptocodec.ToTmProtoPublicKey(pk)
	require.NoError(t, err)
	return p.String()
}

func updatesByKey(t *testing.T, updates []abci.ValidatorUpdate) map[string]int64 {
	t.Helper()
	out := map[string]int64{}
	for _, u := range updates {
		out[u.PubKey.String()] = u.Power
	}
	return out
}

func TestCommitAndActivateConsPubKey(t *testing.T) {
	f := newRotationFixture(t)
	k := f.app.StakingKeeper
	val := f.vals[0]
	oldPk := f.oldPks[0]
	newPk, err := f.commit(t, val, string(tmcrypto.KeyTypeMLDSA44), "rotated")
	require.NoError(t, err)

	require.Empty(t, k.BlockValidatorUpdates(f.sh.Ctx), "committing does not change the validator set")

	require.NoError(t, f.activate(t, val, newPk))

	// Both the new and the old consensus address resolve to the validator.
	v, found := k.GetValidatorByConsAddr(f.sh.Ctx, sdk.GetConsAddress(newPk))
	require.True(t, found)
	require.Equal(t, val, v.GetOperator())
	v, found = k.GetValidatorByConsAddr(f.sh.Ctx, sdk.GetConsAddress(oldPk))
	require.True(t, found)
	require.Equal(t, val, v.GetOperator())
	gotPk, err := v.ConsPubKey()
	require.NoError(t, err)
	require.True(t, newPk.Equals(gotPk))

	// Slashing signing info moved to the new address.
	_, found = f.app.SlashingKeeper.GetValidatorSigningInfo(f.sh.Ctx, sdk.GetConsAddress(newPk))
	require.True(t, found)
	_, found = f.app.SlashingKeeper.GetValidatorSigningInfo(f.sh.Ctx, sdk.GetConsAddress(oldPk))
	require.False(t, found)

	// Tendermint is told to drop the old key and add the new one at the same power.
	updates := updatesByKey(t, k.BlockValidatorUpdates(f.sh.Ctx))
	require.Len(t, updates, 2)
	require.Equal(t, int64(0), updates[tmPk(t, oldPk)])
	require.Equal(t, v.ConsensusPower(k.PowerReduction(f.sh.Ctx)), updates[tmPk(t, newPk)])
	require.Empty(t, k.BlockValidatorUpdates(f.sh.Ctx), "the swap is sent once")
}

func TestConsPubKeyRejections(t *testing.T) {
	f := newRotationFixture(t)
	val := f.vals[0]

	// A committable scheme the consensus parameters do not allow may be committed, but not activated.
	mldsa65, err := f.commit(t, val, string(tmcrypto.KeyTypeMLDSA65), "mldsa65")
	require.NoError(t, err)
	require.ErrorIs(t, f.activate(t, val, mldsa65), types.ErrConsPubKeyNotEligible)
	// Likewise SLH-DSA-SHA2-128s.
	slh, err := f.commit(t, val, string(tmcrypto.KeyTypeSLHDSASHA2128s), "slh")
	require.NoError(t, err)
	require.ErrorIs(t, f.activate(t, val, slh), types.ErrConsPubKeyNotEligible)
	require.NoError(t, f.decommit(t, val, slh))
	// A scheme the consensus parameters stop allowing.
	outside, err := f.commit(t, val, string(tmcrypto.KeyTypeMLDSA44), "outside")
	require.NoError(t, err)
	f.sh.Ctx = withKeyTypes(f.sh.Ctx, string(tmcrypto.KeyTypeEd25519))
	require.ErrorIs(t, f.activate(t, val, outside), types.ErrConsPubKeyNotEligible)
	f.sh.Ctx = withKeyTypes(f.sh.Ctx, string(tmcrypto.KeyTypeEd25519), string(tmcrypto.KeyTypeMLDSA44))
	require.NoError(t, f.decommit(t, val, outside))
	// A scheme that is not committable.
	_, err = f.commit(t, val, string(tmcrypto.KeyTypeEd25519), "ed25519")
	require.ErrorIs(t, err, types.ErrValidatorPubKeyTypeNotSupported)
	// A key another validator has committed to.
	_, err = f.commit(t, f.vals[1], string(tmcrypto.KeyTypeMLDSA65), "mldsa65")
	require.ErrorIs(t, err, types.ErrValidatorPubKeyExists)
	// A key that is not committed.
	_, uncommitted := f.key(t, string(tmcrypto.KeyTypeMLDSA44), "uncommitted")
	require.ErrorIs(t, f.activate(t, val, uncommitted), types.ErrConsPubKeyNotCommitted)
	// The active key.
	require.ErrorIs(t, f.activate(t, val, f.oldPks[0]), types.ErrConsPubKeyActive)
	require.ErrorIs(t, f.decommit(t, val, f.oldPks[0]), types.ErrConsPubKeyActive)
	// A proof by another key.
	other, _ := f.key(t, string(tmcrypto.KeyTypeMLDSA44), "other")
	_, claimed := f.key(t, string(tmcrypto.KeyTypeMLDSA44), "claimed")
	msg := f.commitMsg(t, val, claimed)
	msg.Proof = f.keyOpSig(t, tmcrypto.AuthKindValPop, val, claimed, other)
	require.ErrorIs(t, f.sendCommit(msg), types.ErrInvalidConsPubKeyProof)

	_, err = f.rotate(t, val, string(tmcrypto.KeyTypeMLDSA44), "first")
	require.NoError(t, err)
	// Within the unbonding period.
	second, err := f.commit(t, val, string(tmcrypto.KeyTypeMLDSA44), "second")
	require.NoError(t, err)
	require.ErrorIs(t, f.activate(t, val, second), types.ErrConsPubKeyRotationLimit)

	// After the unbonding period the validator may activate again.
	f.sh.Ctx = f.sh.Ctx.WithBlockTime(f.sh.Ctx.BlockTime().Add(f.app.StakingKeeper.UnbondingTime(f.sh.Ctx)))
	require.NoError(t, f.activate(t, val, second))
	// The rotated-away key stays reserved, even for another validator.
	_, err = f.commit(t, f.vals[1], string(tmcrypto.KeyTypeMLDSA44), "first")
	require.ErrorIs(t, err, types.ErrValidatorPubKeyExists)
}

// TestKeyOpsNeedConsensusKeySignatures covers an attacker who controls the
// operator account but holds none of the validator's consensus keys.
func TestKeyOpsNeedConsensusKeySignatures(t *testing.T) {
	f := newRotationFixture(t)
	k := f.app.StakingKeeper
	val := f.vals[0]
	honest, err := f.commit(t, val, string(tmcrypto.KeyTypeMLDSA44), "honest")
	require.NoError(t, err)
	attackerPriv, attacker := f.key(t, string(tmcrypto.KeyTypeMLDSA44), "attacker")

	// A commit the active key did not sign.
	msg := f.commitMsg(t, val, attacker)
	msg.ActiveSignature = f.keyOpSig(t, tmcrypto.AuthKindValRotate, val, attacker, attackerPriv)
	require.ErrorIs(t, f.sendCommit(msg), types.ErrInvalidConsPubKeyProof)
	// An activation or decommitment the key did not sign.
	require.ErrorIs(t, f.activateSignedBy(t, val, honest, attackerPriv), types.ErrInvalidConsPubKeyProof)
	require.ErrorIs(t, f.decommitSignedBy(t, val, honest, attackerPriv), types.ErrInvalidConsPubKeyProof)
	require.ErrorIs(t, f.decommitSignedBy(t, val, honest, f.priv(t, honest)), types.ErrInvalidConsPubKeyProof)
	// A signature of one operation kind is not accepted for another.
	popAsActivation := f.keyOpSig(t, tmcrypto.AuthKindValPop, val, honest, f.priv(t, honest))
	activate, err := types.NewMsgActivateConsPubKey(sdk.AccAddress(val), val, honest, popAsActivation)
	require.NoError(t, err)
	_, err = f.msgs().ActivateConsPubKey(sdk.WrapSDKContext(f.sh.Ctx), activate)
	require.ErrorIs(t, err, types.ErrInvalidConsPubKeyProof)

	// A signed operation cannot be replayed once the sequence moves on.
	recommit := f.commitMsg(t, val, attacker)
	require.NoError(t, f.sendCommit(recommit))
	require.NoError(t, f.decommit(t, val, attacker))
	require.ErrorIs(t, f.sendCommit(recommit), types.ErrInvalidConsPubKeyProof)
	require.Equal(t, uint64(4), k.ConsKeySequence(f.sh.Ctx, val), "creation, commit, commit, decommit")
}

// TestKeyOpsNeedOperator covers an attacker who holds the validator's
// consensus keys but not its operator account.
func TestKeyOpsNeedOperator(t *testing.T) {
	f := newRotationFixture(t)
	val := f.vals[0]
	other := sdk.AccAddress(f.vals[1]).String()
	committed, err := f.commit(t, val, string(tmcrypto.KeyTypeMLDSA44), "committed")
	require.NoError(t, err)

	_, stolen := f.key(t, string(tmcrypto.KeyTypeMLDSA44), "stolen")
	msg := f.commitMsg(t, val, stolen)
	msg.Submitter = other
	require.ErrorIs(t, f.sendCommit(msg), types.ErrNotValidatorOperator)

	activeSig := f.keyOpSig(t, tmcrypto.AuthKindValDecommit, val, committed, f.activePriv(t, val))
	decommit, err := types.NewMsgDecommitConsPubKey(sdk.AccAddress(f.vals[1]), val, committed, activeSig)
	require.NoError(t, err)
	_, err = f.msgs().DecommitConsPubKey(sdk.WrapSDKContext(f.sh.Ctx), decommit)
	require.ErrorIs(t, err, types.ErrNotValidatorOperator)

	proof := f.keyOpSig(t, tmcrypto.AuthKindValActivate, val, committed, f.priv(t, committed))
	activate, err := types.NewMsgActivateConsPubKey(sdk.AccAddress(f.vals[1]), val, committed, proof)
	require.NoError(t, err)
	_, err = f.msgs().ActivateConsPubKey(sdk.WrapSDKContext(f.sh.Ctx), activate)
	require.ErrorIs(t, err, types.ErrNotValidatorOperator)
	require.NoError(t, f.activate(t, val, committed))
}

func TestConsPubKeyCommitmentLimitAndDecommit(t *testing.T) {
	f := newRotationFixture(t)
	val := f.vals[0]
	var committed []cryptotypes.PubKey
	for i := 1; i < types.MaxConsPubKeyCommitments; i++ {
		pk, err := f.commit(t, val, string(tmcrypto.KeyTypeMLDSA65), fmt.Sprintf("key-%d", i))
		require.NoError(t, err)
		committed = append(committed, pk)
	}
	_, err := f.commit(t, val, string(tmcrypto.KeyTypeMLDSA65), "one-too-many")
	require.ErrorIs(t, err, types.ErrMaxConsPubKeyCommitments)

	got, err := f.app.StakingKeeper.GetConsPubKeyCommitments(f.sh.Ctx, val)
	require.NoError(t, err)
	require.Len(t, got, types.MaxConsPubKeyCommitments)

	require.NoError(t, f.decommit(t, val, committed[0]))
	require.ErrorIs(t, f.decommit(t, val, committed[0]), types.ErrConsPubKeyNotCommitted)
	// The decommitted key is free again, for any validator.
	_, err = f.commit(t, f.vals[1], string(tmcrypto.KeyTypeMLDSA65), "key-1")
	require.NoError(t, err)
}

func TestConsPubKeyTombstoned(t *testing.T) {
	f := newRotationFixture(t)
	pk, err := f.commit(t, f.vals[0], string(tmcrypto.KeyTypeMLDSA44), "x")
	require.NoError(t, err)
	f.app.SlashingKeeper.Tombstone(f.sh.Ctx, sdk.GetConsAddress(f.oldPks[0]))
	_, err = f.commit(t, f.vals[0], string(tmcrypto.KeyTypeMLDSA44), "y")
	require.ErrorIs(t, err, types.ErrValidatorTombstoned)
	require.ErrorIs(t, f.activate(t, f.vals[0], pk), types.ErrValidatorTombstoned)
}

func TestSchemeRemovalSwitchesOrJailsValidators(t *testing.T) {
	f := newRotationFixture(t)
	k := f.app.StakingKeeper
	committed, stale := f.vals[0], f.vals[1]
	newPk, err := f.commit(t, committed, string(tmcrypto.KeyTypeMLDSA44), "committed")
	require.NoError(t, err)

	// ed25519 is no longer allowed.
	f.sh.Ctx = withKeyTypes(f.sh.Ctx, string(tmcrypto.KeyTypeMLDSA44))
	updates := updatesByKey(t, k.BlockValidatorUpdates(f.sh.Ctx))
	require.Equal(t, map[string]int64{
		tmPk(t, f.oldPks[0]): 0,
		tmPk(t, newPk):       f.sh.CheckValidator(committed, types.Bonded, false).ConsensusPower(k.PowerReduction(f.sh.Ctx)),
		tmPk(t, f.oldPks[1]): 0,
	}, updates, "the committed validator switches keys and the stale one is removed")
	f.sh.CheckValidator(stale, types.Unbonding, true)

	// It cannot unjail with an ed25519 key.
	require.ErrorIs(t, f.app.SlashingKeeper.Unjail(f.sh.Ctx, stale), slashingtypes.ErrValidatorJailed)

	// It may commit and activate while jailed, and then unjail.
	staleNewPk, err := f.rotate(t, stale, string(tmcrypto.KeyTypeMLDSA44), "stale-rotated")
	require.NoError(t, err)
	require.NoError(t, f.app.SlashingKeeper.Unjail(f.sh.Ctx, stale))
	updates = updatesByKey(t, k.BlockValidatorUpdates(f.sh.Ctx))
	require.Contains(t, updates, tmPk(t, staleNewPk))
	require.NotContains(t, updates, tmPk(t, f.oldPks[1]))
	f.sh.CheckValidator(stale, types.Bonded, false)
}

// TestIneligibleEntrantIsJailed jails a validator that enters the bonded set
// with a removed scheme's key after the set was checked under the removal.
func TestIneligibleEntrantIsJailed(t *testing.T) {
	f := newFixture(t, 3)
	k := f.app.StakingKeeper
	outside := f.vals[0]
	setMaxValidators := func(n uint32) {
		params := k.GetParams(f.sh.Ctx)
		params.MaxValidators = n
		k.SetParams(f.sh.Ctx, params)
	}
	setMaxValidators(2)
	k.BlockValidatorUpdates(f.sh.Ctx)
	f.sh.CheckValidator(outside, types.Unbonding, false)

	// ed25519 is removed while the validator is outside the set.
	for _, v := range f.vals[1:] {
		_, err := f.rotate(t, v, string(tmcrypto.KeyTypeMLDSA44), "entrant-"+v.String())
		require.NoError(t, err)
	}
	k.BlockValidatorUpdates(f.sh.Ctx)
	f.sh.Ctx = withKeyTypes(f.sh.Ctx, string(tmcrypto.KeyTypeMLDSA44))
	k.BlockValidatorUpdates(f.sh.Ctx)
	f.sh.CheckValidator(outside, types.Unbonding, false)

	setMaxValidators(3)
	require.NotContains(t, updatesByKey(t, k.BlockValidatorUpdates(f.sh.Ctx)), tmPk(t, f.oldPks[0]))
	f.sh.CheckValidator(outside, types.Unbonding, true)
}

// TestUnchangedKeyRulesSkipTheBondedSet leaves bonded validators unchecked
// while the key eligibility rules match those the set was last checked under.
func TestUnchangedKeyRulesSkipTheBondedSet(t *testing.T) {
	f := newRotationFixture(t)
	k := f.app.StakingKeeper
	store := func(ctx sdk.Context) sdk.KVStore { return ctx.KVStore(f.app.GetKey(types.StoreKey)) }

	// Record the rules that remove ed25519 without applying the removal.
	removed := withKeyTypes(f.sh.Ctx, string(tmcrypto.KeyTypeMLDSA44))
	cached, _ := removed.CacheContext()
	k.BlockValidatorUpdates(cached)
	rules := store(cached).Get(types.LastKeyEligibilityRulesKey)
	require.NotEqual(t, store(f.sh.Ctx).Get(types.LastKeyEligibilityRulesKey), rules)
	store(f.sh.Ctx).Set(types.LastKeyEligibilityRulesKey, rules)

	f.sh.Ctx = removed
	require.Empty(t, k.BlockValidatorUpdates(f.sh.Ctx))
	for _, v := range f.vals {
		f.sh.CheckValidator(v, types.Bonded, false)
	}
}

func TestOldConsAddrAfterRotation(t *testing.T) {
	f := newRotationFixture(t)
	val, oldPk := f.vals[0], f.oldPks[0]
	newPk, err := f.rotate(t, val, string(tmcrypto.KeyTypeMLDSA44), "rotated")
	require.NoError(t, err)
	f.app.StakingKeeper.BlockValidatorUpdates(f.sh.Ctx)
	oldAddr, newAddr := sdk.GetConsAddress(oldPk), sdk.GetConsAddress(newPk)

	// Tendermint reports the old address for two more heights; liveness is
	// recorded under the new one.
	before, found := f.app.SlashingKeeper.GetValidatorSigningInfo(f.sh.Ctx, newAddr)
	require.True(t, found)
	slashing.BeginBlocker(f.sh.Ctx, []abci.VoteInfo{{
		Validator:       abci.Validator{Address: oldAddr, Power: 10},
		SignedLastBlock: true,
	}}, f.app.SlashingKeeper)
	after, found := f.app.SlashingKeeper.GetValidatorSigningInfo(f.sh.Ctx, newAddr)
	require.True(t, found)
	require.NotEqual(t, before.IndexOffset, after.IndexOffset)

	// Evidence against the old key tombstones the validator under its new address.
	f.app.EvidenceKeeper.HandleEquivocationEvidence(f.sh.Ctx, &evidencetypes.Equivocation{
		Height:           f.sh.Ctx.BlockHeight() - 1,
		Time:             f.sh.Ctx.BlockTime(),
		Power:            10,
		ConsensusAddress: oldAddr.String(),
	})
	require.True(t, f.app.SlashingKeeper.IsTombstoned(f.sh.Ctx, newAddr))
	f.sh.CheckValidator(val, -1, true)
}

// TestActivationDropsAClassicalKey removes the replaced ed25519 key's
// commitment, freeing its slot.
func TestActivationDropsAClassicalKey(t *testing.T) {
	f := newRotationFixture(t)
	k := f.app.StakingKeeper
	val := f.vals[0]
	newPk, err := f.rotate(t, val, string(tmcrypto.KeyTypeMLDSA44), "rotated")
	require.NoError(t, err)

	commitments, err := k.GetConsPubKeyCommitments(f.sh.Ctx, val)
	require.NoError(t, err)
	require.Len(t, commitments, 1)
	pk, err := commitments[0].PubKey()
	require.NoError(t, err)
	require.True(t, newPk.Equals(pk))
	for i := 1; i < types.MaxConsPubKeyCommitments; i++ {
		_, err := f.commit(t, val, string(tmcrypto.KeyTypeMLDSA44), fmt.Sprintf("standby-%d", i))
		require.NoError(t, err)
	}
}

// TestDecommitNeedsAnEligibleActiveKey refuses a decommitment signed by an
// active key whose scheme is no longer allowed.
func TestDecommitNeedsAnEligibleActiveKey(t *testing.T) {
	f := newRotationFixture(t)
	val := f.vals[0]
	standby, err := f.commit(t, val, string(tmcrypto.KeyTypeMLDSA44), "standby")
	require.NoError(t, err)

	f.sh.Ctx = withKeyTypes(f.sh.Ctx, string(tmcrypto.KeyTypeMLDSA44))
	require.ErrorIs(t, f.decommit(t, val, standby), types.ErrConsPubKeyNotEligible)

	f.sh.Ctx = withKeyTypes(f.sh.Ctx, string(tmcrypto.KeyTypeEd25519), string(tmcrypto.KeyTypeMLDSA44))
	require.NoError(t, f.decommit(t, val, standby))
}

// TestDecommitLostKey covers a validator that lost a committed key's private key.
func TestDecommitLostKey(t *testing.T) {
	f := newRotationFixture(t)
	val := f.vals[0]
	lost, err := f.commit(t, val, string(tmcrypto.KeyTypeMLDSA44), "lost")
	require.NoError(t, err)
	delete(f.privs, sdk.GetConsAddress(lost).String())

	require.NoError(t, f.decommit(t, val, lost))
	decommits := eventsOfType(f.sh.Ctx.EventManager().Events(), types.EventTypeDecommitConsPubKey)
	require.Len(t, decommits, 1)
	require.Equal(t, sdk.GetConsAddress(lost).String(), decommits[0][types.AttributeKeyConsAddress])
	require.Equal(t, strconv.FormatInt(f.sh.Ctx.BlockHeight(), 10), decommits[0][types.AttributeKeyCommitHeight])
}

// endBlockAt ends the block at height and blockTime.
func (f *rotationFixture) endBlockAt(height int64, blockTime time.Time) {
	f.sh.Ctx = f.sh.Ctx.WithBlockHeight(height).WithBlockTime(blockTime)
	staking.EndBlocker(f.sh.Ctx, f.app.StakingKeeper)
}

// resolves reports whether addr still resolves to val.
func (f *rotationFixture) resolves(addr sdk.ConsAddress, val sdk.ValAddress) bool {
	v, found := f.app.StakingKeeper.GetValidatorByConsAddr(f.sh.Ctx, addr)
	return found && v.GetOperator().Equals(val)
}

// TestRotationHistoryOutlivesEvidenceAgainstTheLastSignedBlock covers the
// window from the block the old key last signs, a block after its rotation,
// with evidence still valid while its age equals the max age.
func TestRotationHistoryOutlivesEvidenceAgainstTheLastSignedBlock(t *testing.T) {
	f := newRotationFixture(t)
	val, oldAddr := f.vals[0], sdk.GetConsAddress(f.oldPks[0])
	_, err := f.rotate(t, val, string(tmcrypto.KeyTypeMLDSA44), "rotated")
	require.NoError(t, err)
	rotated, start := f.sh.Ctx.BlockHeight(), f.sh.Ctx.BlockTime()
	f.endBlockAt(rotated, start)

	// Evidence params: 100 blocks and an hour.
	lastSigned, lastSignedTime := rotated+1, start.Add(10*time.Minute)
	f.endBlockAt(lastSigned, lastSignedTime)

	f.endBlockAt(lastSigned+101, start.Add(time.Hour+time.Minute))
	require.True(t, f.resolves(oldAddr, val), "evidence from the last signed block is not yet an hour old")
	f.endBlockAt(lastSigned+102, lastSignedTime.Add(time.Hour))
	require.True(t, f.resolves(oldAddr, val), "evidence exactly an hour old is valid")
	f.endBlockAt(lastSigned+103, lastSignedTime.Add(time.Hour+time.Second))
	require.False(t, f.resolves(oldAddr, val))
}

// TestReplacedRotationHistoryKeepsItsOwnExpiry covers a key rotated away twice,
// whose first history's queue entry outlives the history that replaced it.
func TestReplacedRotationHistoryKeepsItsOwnExpiry(t *testing.T) {
	f := newRotationFixture(t)
	k := f.app.StakingKeeper
	val := f.vals[0]
	cooldown := k.UnbondingTime(f.sh.Ctx) + time.Second
	height, now := f.sh.Ctx.BlockHeight(), f.sh.Ctx.BlockTime()
	next := func(d time.Duration) {
		height, now = height+1, now.Add(d)
		f.endBlockAt(height, now)
	}

	firstPk, err := f.rotate(t, val, string(tmcrypto.KeyTypeMLDSA44), "first")
	require.NoError(t, err)
	firstAddr := sdk.GetConsAddress(firstPk)
	next(0)
	next(cooldown)
	secondPk, err := f.rotate(t, val, string(tmcrypto.KeyTypeMLDSA44), "second")
	require.NoError(t, err)
	next(0)
	next(time.Minute) // The first key's first history starts its expiry.
	next(cooldown)
	require.NoError(t, f.activate(t, val, firstPk))
	next(0)
	next(cooldown)
	require.NoError(t, f.activate(t, val, secondPk))
	next(0)
	next(time.Minute) // The first key's second history starts its expiry.
	replacedAt, replacedTime := height, now

	// Past the second history's height but not its time.
	f.endBlockAt(replacedAt+101, replacedTime.Add(30*time.Minute))
	require.True(t, f.resolves(firstAddr, val))
	f.endBlockAt(replacedAt+102, replacedTime.Add(time.Hour+time.Second))
	require.False(t, f.resolves(firstAddr, val))
}

// TestRemovedValidatorLeavesNoRotationState covers a validator recreated at the
// operator address of one that rotated keys and was removed.
func TestRemovedValidatorLeavesNoRotationState(t *testing.T) {
	f := newRotationFixture(t)
	k := f.app.StakingKeeper
	val, oldAddr := f.vals[0], sdk.GetConsAddress(f.oldPks[0])
	_, err := f.rotate(t, val, string(tmcrypto.KeyTypeMLDSA44), "rotated")
	require.NoError(t, err)
	f.endBlockAt(f.sh.Ctx.BlockHeight(), f.sh.Ctx.BlockTime())

	self, found := k.GetDelegation(f.sh.Ctx, sdk.AccAddress(val), val)
	require.True(t, found)
	f.sh.Undelegate(sdk.AccAddress(val), val, self.Shares.TruncateInt(), true)
	f.endBlockAt(f.sh.Ctx.BlockHeight()+1, f.sh.Ctx.BlockTime())
	f.endBlockAt(f.sh.Ctx.BlockHeight()+1, f.sh.Ctx.BlockTime().Add(k.UnbondingTime(f.sh.Ctx)+time.Second))
	_, found = k.GetValidator(f.sh.Ctx, val)
	require.False(t, found, "the validator was removed")
	require.False(t, f.resolves(oldAddr, val), "evidence against the removed validator's old key does not reach a new one")

	_, pk := f.key(t, string(tmcrypto.KeyTypeEd25519), "recreated")
	f.sh.Handle(f.sh.CreateValidatorMsg(val, pk, k.TokensFromConsensusPower(f.sh.Ctx, 10)), true)
	require.False(t, f.resolves(oldAddr, val))
	_, err = f.rotate(t, val, string(tmcrypto.KeyTypeMLDSA44), "recreated-rotated")
	require.NoError(t, err, "the removed validator's last activation does not limit the new one")
}

// recordingGasMeter records the gas consumed under each descriptor.
type recordingGasMeter struct {
	sdk.GasMeter
	consumed map[string]sdk.Gas
}

func (m *recordingGasMeter) ConsumeGas(amount sdk.Gas, descriptor string) {
	m.consumed[descriptor] += amount
	m.GasMeter.ConsumeGas(amount, descriptor)
}

// TestKeyOpSignaturesChargeVerifyGas commits an ed25519 validator to a key of
// each committable scheme, which verifies the new key's signature and the
// active key's.
func TestKeyOpSignaturesChargeVerifyGas(t *testing.T) {
	for _, keyType := range types.CommittableConsPubKeyTypes {
		t.Run(keyType, func(t *testing.T) {
			f := newRotationFixture(t)
			f.sh.Ctx = withKeyTypes(f.sh.Ctx, append([]string{string(tmcrypto.KeyTypeEd25519)}, types.CommittableConsPubKeyTypes...)...)
			meter := &recordingGasMeter{GasMeter: sdk.NewInfiniteGasMeter(1, 1), consumed: map[string]sdk.Gas{}}
			f.sh.Ctx = f.sh.Ctx.WithGasMeter(meter)
			_, err := f.commit(t, f.vals[0], keyType, "gas")
			require.NoError(t, err)
			require.Equal(t, types.ConsKeyVerifyGas[keyType], meter.consumed["consensus key signature verify: "+keyType])
			require.Equal(t, types.ConsKeyVerifyGas[string(tmcrypto.KeyTypeEd25519)],
				meter.consumed["consensus key signature verify: "+string(tmcrypto.KeyTypeEd25519)])
		})
	}
}

func TestJailInTheActivationBlockRemovesTheOldKey(t *testing.T) {
	f := newRotationFixture(t)
	k := f.app.StakingKeeper
	val := f.vals[0]
	newPk, err := f.rotate(t, val, string(tmcrypto.KeyTypeMLDSA44), "rotated")
	require.NoError(t, err)

	k.Jail(f.sh.Ctx, sdk.GetConsAddress(newPk))
	require.Equal(t, map[string]int64{tmPk(t, f.oldPks[0]): 0}, updatesByKey(t, k.BlockValidatorUpdates(f.sh.Ctx)),
		"Tendermint knows the validator only by its key before the rotation")
}

func TestSwitchAfterActivationInOneBlockReplacesTheOldKey(t *testing.T) {
	f := newRotationFixture(t)
	k := f.app.StakingKeeper
	val := f.vals[0]
	f.sh.Ctx = withKeyTypes(f.sh.Ctx, string(tmcrypto.KeyTypeEd25519), string(tmcrypto.KeyTypeMLDSA44), string(tmcrypto.KeyTypeMLDSA65))
	require.Empty(t, k.BlockValidatorUpdates(f.sh.Ctx), "the block that allows ML-DSA-65 ends")
	standby, err := f.commit(t, val, string(tmcrypto.KeyTypeMLDSA44), "standby")
	require.NoError(t, err)
	_, err = f.rotate(t, val, string(tmcrypto.KeyTypeMLDSA65), "rotated")
	require.NoError(t, err)

	// ML-DSA-65 is no longer allowed, so the validator switches again in the same block.
	f.sh.Ctx = withKeyTypes(f.sh.Ctx, string(tmcrypto.KeyTypeEd25519), string(tmcrypto.KeyTypeMLDSA44))
	v := f.sh.CheckValidator(val, types.Bonded, false)
	require.Equal(t, map[string]int64{
		tmPk(t, f.oldPks[0]): 0,
		tmPk(t, standby):     v.ConsensusPower(k.PowerReduction(f.sh.Ctx)),
	}, updatesByKey(t, k.BlockValidatorUpdates(f.sh.Ctx)), "Tendermint swaps the key it knows for the final one")
}
