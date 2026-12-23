package consensus

import (
	"bytes"
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	dbm "github.com/tendermint/tm-db"

	"github.com/sei-protocol/sei-chain/sei-tendermint/abci/example/kvstore"
	"github.com/sei-protocol/sei-chain/sei-tendermint/config"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/eventbus"
	tmpubsub "github.com/sei-protocol/sei-chain/sei-tendermint/internal/pubsub"
	sm "github.com/sei-protocol/sei-chain/sei-tendermint/internal/state"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/store"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/test/factory"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/privval"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

func TestActivePubKey(t *testing.T) {
	current := crypto.TestEd25519PrivKey([]byte("current")).Public()
	next := crypto.TestEd25519PrivKey([]byte("next")).Public()
	other := crypto.TestEd25519PrivKey([]byte("other")).Public()
	keys := []crypto.PubKey{current, next}
	valSet := func(pks ...crypto.PubKey) *types.ValidatorSet {
		vals := make([]*types.Validator, len(pks))
		for i, pk := range pks {
			vals[i] = types.NewValidator(pk, 10)
		}
		return types.NewValidatorSet(vals)
	}

	require.Equal(t, current, activePubKey(keys, valSet(current, other)))
	require.Equal(t, next, activePubKey(keys, valSet(next, other)))
	require.Equal(t, current, activePubKey(keys, valSet(current, next)))
	require.Equal(t, current, activePubKey(keys, valSet(other)))
	require.Equal(t, current, activePubKey(keys, nil))
}

// TestReactorDualKeyRotationWithoutRestart runs a network in which one
// validator's signer holds its current and next key. The validator set moves
// that validator to the next key, and the validator keeps signing without a
// restart.
func TestReactorDualKeyRotationWithoutRestart(t *testing.T) {
	ctx := t.Context()
	cfg := configSetup(t)

	const nVals = 4
	const power = 10
	currentKey := crypto.TestEd25519PrivKey([]byte("dual-key-current"))
	nextKey := crypto.TestEd25519PrivKey([]byte("dual-key-next"))
	dir := t.TempDir()
	dualPV := privval.NewFilePV(currentKey, filepath.Join(dir, "key.json"), filepath.Join(dir, "state.json"))
	dualPV.NextKey = utils.Some(privval.FilePVKey{
		Address: nextKey.Public().Address(),
		PubKey:  nextKey.Public(),
		PrivKey: nextKey,
	})

	privVals := []types.PrivValidator{dualPV}
	vals := []*types.Validator{types.NewValidator(currentKey.Public(), power)}
	for i := 1; i < nVals; i++ {
		pv := types.NewMockPVWithParams(crypto.TestEd25519PrivKey([]byte{byte(i)}), false, false)
		privVals = append(privVals, pv)
		vals = append(vals, types.NewValidator(pv.PrivKey.Public(), power))
	}
	genDoc := factory.GenesisDoc(cfg, time.Now(), vals, factory.ConsensusParams())

	states, cleanup := makeConsensusStateForGenesis(t, cfg, genDoc, privVals, "consensus_dual_key_test",
		func() TimeoutTicker { return NewTimeoutTicker() })
	t.Cleanup(cleanup)
	rts := setup(ctx, t, nVals, unwrapTestStates(states), 1024)
	for _, reactor := range rts.reactors {
		reactor.SwitchToConsensus(reactor.state.GetState(), false)
	}
	var subs []eventbus.Subscription
	for _, sub := range rts.subs {
		subs = append(subs, sub)
	}
	valSet := genDoc.ValidatorSet()

	// A vote carrying the next key's address is added only once its signature
	// verifies, so another node receiving one shows the validator signed with
	// its next key. Votes arrive whether or not they make it into a commit.
	nextAddr := nextKey.Public().Address()
	signedWithNext := make(chan struct{})
	var once sync.Once
	require.NoError(t, states[1].eventBus.Observe(ctx, func(msg tmpubsub.Message) error {
		if bytes.Equal(nextAddr, msg.Data().(types.EventDataVote).Vote.ValidatorAddress) {
			once.Do(func() { close(signedWithNext) })
		}
		return nil
	}, types.EventQueryVote))

	// Add the next key, then remove the current one.
	for _, update := range []*types.Validator{
		types.NewValidator(nextKey.Public(), power),
		types.NewValidator(currentKey.Public(), 0),
	} {
		tx := kvstore.MakeValSetChangeTx(crypto.PubKeyToProto(update.PubKey), update.VotingPower)
		require.NoError(t, finalizeTx(ctx, valSet, subs, unwrapTestStates(states), tx))
		require.NoError(t, valSet.UpdateWithChangeSet(utils.Slice(update)))
	}
	require.False(t, valSet.HasAddress(currentKey.Public().Address()))
	require.True(t, valSet.HasAddress(nextKey.Public().Address()))

	select {
	case <-signedWithNext:
	case <-ctx.Done():
		t.Fatal("the validator did not sign with its next key after the rotation")
	}
}

// TestRestartSignsWithTheKeyTheValidatorSetHolds covers a node that starts after
// the validator set moved it to its next key. As at node startup, the signer is
// set before the state is loaded.
func TestRestartSignsWithTheKeyTheValidatorSetHolds(t *testing.T) {
	cfg := configSetup(t)
	currentKey := crypto.TestEd25519PrivKey([]byte("restart-current"))
	nextKey := crypto.TestEd25519PrivKey([]byte("restart-next"))
	dir := t.TempDir()
	dualPV := privval.NewFilePV(currentKey, filepath.Join(dir, "key.json"), filepath.Join(dir, "state.json"))
	dualPV.NextKey = utils.Some(privval.FilePVKey{
		Address: nextKey.Public().Address(),
		PubKey:  nextKey.Public(),
		PrivKey: nextKey,
	})
	genDoc := factory.GenesisDoc(cfg, time.Now(), []*types.Validator{types.NewValidator(nextKey.Public(), 10)}, factory.ConsensusParams())
	state, err := sm.MakeGenesisState(genDoc)
	require.NoError(t, err)
	thisConfig, err := config.ResetTestRoot(t.TempDir(), "consensus_dual_key_restart_test")
	require.NoError(t, err)

	cs := newUnloadedState(t, thisConfig, state, kvstore.NewProxy(), store.NewBlockStore(dbm.NewMemDB()))
	cs.SetPrivValidator(t.Context(), utils.Some[types.PrivValidator](dualPV))
	require.NoError(t, cs.updateStateFromStore())

	key, ok := cs.privValidatorPubKey.Get()
	require.True(t, ok)
	require.Equal(t, nextKey.Public(), key)
}

// noKeysPV is a signer that reports no keys.
type noKeysPV struct{ types.MockPV }

func (noKeysPV) GetPubKeys(context.Context) ([]crypto.PubKey, error) { return nil, nil }

func TestUpdatePrivValidatorPubKeyErrors(t *testing.T) {
	cfg := configSetup(t)
	key := crypto.TestEd25519PrivKey([]byte("update-errors"))
	genDoc := factory.GenesisDoc(cfg, time.Now(), []*types.Validator{types.NewValidator(key.Public(), 10)}, factory.ConsensusParams())
	state, err := sm.MakeGenesisState(genDoc)
	require.NoError(t, err)
	thisConfig, err := config.ResetTestRoot(t.TempDir(), "consensus_update_pubkey_errors_test")
	require.NoError(t, err)
	cs := newUnloadedState(t, thisConfig, state, kvstore.NewProxy(), store.NewBlockStore(dbm.NewMemDB()))

	cs.privValidator = utils.Some[types.PrivValidator](types.NewErroringMockPV())
	require.ErrorIs(t, cs.updatePrivValidatorPubKey(t.Context()), types.ErroringMockPVErr)

	cs.privValidator = utils.Some[types.PrivValidator](noKeysPV{types.NewMockPVWithParams(key, false, false)})
	err = cs.updatePrivValidatorPubKey(t.Context())
	require.Error(t, err)
	require.Contains(t, err.Error(), "returned no keys")
	require.False(t, cs.privValidatorPubKey.IsPresent())
}
