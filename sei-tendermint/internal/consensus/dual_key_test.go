package consensus

import (
	"bytes"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/sei-tendermint/abci/example/kvstore"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/eventbus"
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

	// nextBlock verifies each commit against the validator set, so a signature
	// in the next key's slot is one the validator made with its next key. A
	// commit can close before a given precommit arrives, so not every commit
	// holds it.
	nextIdx, _, found := valSet.GetByAddress(nextKey.Public().Address())
	require.True(t, found)
	signed := 0
	for range 10 {
		block, err := nextBlock(ctx, subs[1], valSet)
		require.NoError(t, err)
		sig := block.LastCommit.Signatures[nextIdx]
		if sig.BlockIDFlag == types.BlockIDFlagCommit {
			require.True(t, bytes.Equal(nextKey.Public().Address(), sig.ValidatorAddress))
			signed++
		}
	}
	require.Positive(t, signed, "the validator did not sign with its next key after the rotation")
}
