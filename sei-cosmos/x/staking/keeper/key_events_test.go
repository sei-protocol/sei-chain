package keeper_test

import (
	"encoding/base64"
	"strconv"
	"testing"

	tmcrypto "github.com/sei-protocol/sei-chain/sei-tendermint/crypto"
	"github.com/stretchr/testify/require"

	cryptotypes "github.com/sei-protocol/sei-chain/sei-cosmos/crypto/types"
	sdk "github.com/sei-protocol/sei-chain/sei-cosmos/types"
	"github.com/sei-protocol/sei-chain/sei-cosmos/x/staking/types"
)

// validatorKeys is a validator's key history as rebuilt from staking events.
type validatorKeys struct {
	committed map[string]int64 // base64 public key to commit height
	active    string           // base64 public key
}

func eventAttrs(e sdk.Event) map[string]string {
	out := map[string]string{}
	for _, a := range e.Attributes {
		out[string(a.Key)] = string(a.Value)
	}
	return out
}

// rebuildKeys replays the key events in events, checking that each activation
// after the first starts from the key the previous one left active.
func rebuildKeys(t *testing.T, events sdk.Events) map[string]*validatorKeys {
	t.Helper()
	out := map[string]*validatorKeys{}
	get := func(val string) *validatorKeys {
		if out[val] == nil {
			out[val] = &validatorKeys{committed: map[string]int64{}}
		}
		return out[val]
	}
	for _, e := range events {
		a := eventAttrs(e)
		switch e.Type {
		case types.EventTypeCommitConsPubKey:
			h, err := strconv.ParseInt(a[types.AttributeKeyCommitHeight], 10, 64)
			require.NoError(t, err)
			get(a[types.AttributeKeyValidator]).committed[a[types.AttributeKeyConsPubKey]] = h
		case types.EventTypeDecommitConsPubKey:
			delete(get(a[types.AttributeKeyValidator]).committed, a[types.AttributeKeyConsPubKey])
		case types.EventTypeActivateConsPubKey:
			v := get(a[types.AttributeKeyValidator])
			if v.active != "" {
				require.Equal(t, v.active, a[types.AttributeKeyOldConsPubKey], "activation starts from the active key")
			}
			v.active = a[types.AttributeKeyNewConsPubKey]
		}
	}
	return out
}

func b64(pk cryptotypes.PubKey) string { return base64.StdEncoding.EncodeToString(pk.Bytes()) }

// requireKeysMatchState checks that the rebuilt history of val matches its
// stored commitments and active key.
func (f *rotationFixture) requireKeysMatchState(t *testing.T, rebuilt map[string]*validatorKeys, val sdk.ValAddress) {
	t.Helper()
	k := f.app.StakingKeeper
	commitments, err := k.GetConsPubKeyCommitments(f.sh.Ctx, val)
	require.NoError(t, err)
	want := map[string]int64{}
	for _, c := range commitments {
		pk, err := c.PubKey()
		require.NoError(t, err)
		want[b64(pk)] = c.Height
	}
	got := rebuilt[val.String()]
	require.NotNil(t, got)
	require.Equal(t, want, got.committed)
	v, found := k.GetValidator(f.sh.Ctx, val)
	require.True(t, found)
	active, err := v.ConsPubKey()
	require.NoError(t, err)
	require.Equal(t, b64(active), got.active)
}

func eventsOfType(events sdk.Events, typ string) []map[string]string {
	var out []map[string]string
	for _, e := range events {
		if e.Type == typ {
			out = append(out, eventAttrs(e))
		}
	}
	return out
}

func TestKeyEventsRebuildCommittedKeys(t *testing.T) {
	f := newRotationFixture(t)
	k := f.app.StakingKeeper
	manual, forced := f.vals[0], f.vals[1]

	kept, err := f.commit(t, manual, string(tmcrypto.KeyTypeMLDSA44), "kept")
	require.NoError(t, err)
	dropped, err := f.commit(t, manual, string(tmcrypto.KeyTypeMLDSA44), "dropped")
	require.NoError(t, err)
	require.NoError(t, f.decommit(t, manual, dropped))
	require.NoError(t, f.activate(t, manual, kept))
	switched, err := f.commit(t, forced, string(tmcrypto.KeyTypeMLDSA44), "switched")
	require.NoError(t, err)

	// ed25519 is no longer allowed, so forced switches to its committed key.
	f.sh.Ctx = withKeyTypes(f.sh.Ctx, string(tmcrypto.KeyTypeMLDSA44))
	k.BlockValidatorUpdates(f.sh.Ctx)

	events := f.sh.Ctx.EventManager().Events()
	rebuilt := rebuildKeys(t, append(append(sdk.Events{}, f.created...), events...))
	f.requireKeysMatchState(t, rebuilt, manual)
	f.requireKeysMatchState(t, rebuilt, forced)

	// Creating a validator commits its first key.
	creations := eventsOfType(f.created, types.EventTypeCommitConsPubKey)
	require.Len(t, creations, 2)
	for i, a := range creations {
		require.Equal(t, f.vals[i].String(), a[types.AttributeKeyValidator])
		require.Equal(t, b64(f.oldPks[i]), a[types.AttributeKeyConsPubKey])
		require.Equal(t, string(tmcrypto.KeyTypeEd25519), a[types.AttributeKeyKeyType])
	}

	decommits := eventsOfType(events, types.EventTypeDecommitConsPubKey)
	require.Len(t, decommits, 1)
	require.Equal(t, b64(dropped), decommits[0][types.AttributeKeyConsPubKey])
	require.Equal(t, string(tmcrypto.KeyTypeMLDSA44), decommits[0][types.AttributeKeyKeyType])

	activations := eventsOfType(events, types.EventTypeActivateConsPubKey)
	require.Len(t, activations, 2)
	for i, want := range []struct {
		val       sdk.ValAddress
		oldPk     cryptotypes.PubKey
		newPk     cryptotypes.PubKey
		automatic string
	}{
		{manual, f.oldPks[0], kept, "false"},
		{forced, f.oldPks[1], switched, "true"},
	} {
		a := activations[i]
		require.Equal(t, want.val.String(), a[types.AttributeKeyValidator])
		require.Equal(t, b64(want.oldPk), a[types.AttributeKeyOldConsPubKey])
		require.Equal(t, b64(want.newPk), a[types.AttributeKeyNewConsPubKey])
		require.Equal(t, string(tmcrypto.KeyTypeEd25519), a[types.AttributeKeyOldKeyType])
		require.Equal(t, string(tmcrypto.KeyTypeMLDSA44), a[types.AttributeKeyNewKeyType])
		require.Equal(t, want.automatic, a[types.AttributeKeyAutomatic])
	}

	// Each swap Tendermint applies names both addresses.
	applied := map[string]map[string]string{}
	for _, a := range eventsOfType(events, types.EventTypeApplyConsPubKeyRotation) {
		applied[a[types.AttributeKeyValidator]] = a
	}
	require.Len(t, applied, 2)
	require.Equal(t, sdk.GetConsAddress(f.oldPks[1]).String(), applied[forced.String()][types.AttributeKeyOldConsAddress])
	require.Equal(t, sdk.GetConsAddress(switched).String(), applied[forced.String()][types.AttributeKeyNewConsAddress])

	requireKeyEventLayouts(t, append(append(sdk.Events{}, f.created...), events...))
}

// requireKeyEventLayouts checks that every consensus key event in events has
// exactly the attributes of its layout, in order.
func requireKeyEventLayouts(t *testing.T, events sdk.Events) {
	t.Helper()
	for _, e := range events {
		layout, ok := types.KeyEventLayouts[e.Type]
		if !ok {
			continue
		}
		var got []string
		for _, a := range e.Attributes {
			got = append(got, string(a.Key))
		}
		require.Equal(t, layout.Attributes(), got, "attributes of %s", e.Type)
	}
}

func TestKeyEventsRecordPredatingCommitment(t *testing.T) {
	f := newRotationFixture(t)
	val, oldPk := f.vals[0], f.oldPks[0]

	// val predates commitments: its active key has no commitment record.
	store := f.sh.Ctx.KVStore(f.app.GetKey(types.StoreKey))
	store.Delete(types.GetConsPubKeyCommitmentKey(val, sdk.GetConsAddress(oldPk)))
	store.Delete(types.GetCommittedConsAddrKey(sdk.GetConsAddress(oldPk)))
	f.sh.Ctx = f.sh.Ctx.WithEventManager(sdk.NewEventManager())

	newPk, err := f.rotate(t, val, string(tmcrypto.KeyTypeMLDSA44), "rotated")
	require.NoError(t, err)

	commits := eventsOfType(f.sh.Ctx.EventManager().Events(), types.EventTypeCommitConsPubKey)
	require.Len(t, commits, 2)
	require.Equal(t, b64(newPk), commits[0][types.AttributeKeyConsPubKey])
	require.Equal(t, strconv.FormatInt(f.sh.Ctx.BlockHeight(), 10), commits[0][types.AttributeKeyCommitHeight])
	require.Equal(t, b64(oldPk), commits[1][types.AttributeKeyConsPubKey], "activation records the predating key")
	require.Equal(t, "0", commits[1][types.AttributeKeyCommitHeight])
	require.Equal(t, string(tmcrypto.KeyTypeEd25519), commits[1][types.AttributeKeyKeyType])
}
