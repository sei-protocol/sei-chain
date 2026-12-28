package consensus

import (
	"sort"
	"testing"
	"time"

	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/test/factory"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

// TestReactorMixedSchemes runs a network whose validators sign with
// ed25519, ML-DSA-65 and SLH-DSA-SHA2-128s, and checks that it commits
// blocks whose commits hold each scheme's signatures.
func TestReactorMixedSchemes(t *testing.T) {
	ctx := t.Context()
	cfg := configSetup(t)

	keyTypes := []crypto.KeyType{crypto.KeyTypeEd25519, crypto.KeyTypeEd25519, crypto.KeyTypeMLDSA65, crypto.KeyTypeSLHDSASHA2128s}
	privVals := make([]types.PrivValidator, len(keyTypes))
	vals := make([]*types.Validator, len(keyTypes))
	for i, kt := range keyTypes {
		pv := types.NewMockPVWithParams(crypto.TestPrivKey(kt, []byte{byte(i)}), false, false)
		privVals[i] = pv
		vals[i] = types.NewValidator(pv.PrivKey.Public(), 30)
	}
	sort.Sort(types.PrivValidatorsByAddress(privVals))

	params := factory.ConsensusParams()
	params.Validator.PubKeyTypes = nil
	for _, kt := range crypto.KeyTypes {
		params.Validator.PubKeyTypes = append(params.Validator.PubKeyTypes, string(kt))
	}
	// SLH-DSA-SHA2-128s takes hundreds of milliseconds to sign a precommit.
	params.Timeout.Vote = 2 * time.Second
	params.Timeout.Propose = 2 * time.Second
	genDoc := factory.GenesisDoc(cfg, time.Now(), vals, params)

	states, cleanup := makeConsensusStateForGenesis(t, cfg, genDoc, privVals, "consensus_mixed_schemes_test", newMockTickerFunc(true))
	t.Cleanup(cleanup)
	rts := setup(ctx, t, len(keyTypes), unwrapTestStates(states), 100)
	for _, reactor := range rts.reactors {
		reactor.SwitchToConsensus(reactor.state.GetState(), false)
	}

	// Every node commits blocks whose commits verify and hold each scheme's
	// signatures.
	valSet := types.NewValidatorSet(vals)
	for _, sub := range rts.subs {
		for {
			block, err := nextBlock(ctx, sub, valSet)
			require.NoError(t, err)
			if block.Height < 3 {
				continue
			}
			sizes := map[int]bool{}
			for _, sig := range block.LastCommit.Signatures {
				if s, ok := sig.Signature.Get(); ok {
					sizes[len(s.Bytes())] = true
				}
			}
			for _, kt := range keyTypes {
				require.True(t, sizes[crypto.SignatureSize(kt)], "height %d: no %s signature in the last commit", block.Height, kt)
			}
			require.LessOrEqual(t, int64(block.LastCommit.ToProto().Size()), types.MaxCommitBytesForValidators(valSet))
			break
		}
	}
}
