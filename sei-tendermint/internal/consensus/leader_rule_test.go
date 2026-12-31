package consensus

import (
	"context"
	"fmt"
	"testing"

	"github.com/sei-protocol/sei-chain/sei-tendermint/abci/example/kvstore"
	abci "github.com/sei-protocol/sei-chain/sei-tendermint/abci/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/config"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto"
	cstypes "github.com/sei-protocol/sei-chain/sei-tendermint/internal/consensus/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/proxy"
	sm "github.com/sei-protocol/sei-chain/sei-tendermint/internal/state"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/test/factory"
	tmtime "github.com/sei-protocol/sei-chain/sei-tendermint/libs/time"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	tmproto "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

func firstLeader(state sm.State, rule types.LeaderRule) crypto.PubKey {
	return (&cstypes.RoundState{
		HRS:        cstypes.HRS{Height: state.InitialHeight},
		Validators: state.Validators,
		LeaderRule: rule,
	}).Leader()
}

// makeLeaderRuleState returns a genesis state with 4 validators under rule, where the two leader
// rules pick different leaders for the first round, and the stubs of the validators with the leader
// under rule first.
func makeLeaderRuleState(ctx context.Context, t *testing.T, cfg *config.Config, rule types.LeaderRule) (sm.State, []*validatorStub) {
	t.Helper()
	params := factory.ConsensusParams()
	params.Validator.LeaderRule = rule
	// The keys are random, so the rules agree on about one state in 4.
	for range 100 {
		state, privVals := makeGenesisState(ctx, t, cfg, genesisStateArgs{Params: params, Validators: 4})
		if firstLeader(state, types.LeaderRuleSingleDraw) == firstLeader(state, types.LeaderRuleValidatorDraws) {
			continue
		}
		vss := make([]*validatorStub, len(privVals))
		leader := 0
		for i, pv := range privVals {
			vss[i] = newValidatorStub(pv, int32(i))
			vss[i].Height = state.InitialHeight
			pubKey, err := pv.GetPubKey(ctx)
			require.NoError(t, err)
			if pubKey == firstLeader(state, rule) {
				leader = i
			}
		}
		vss[0], vss[leader] = vss[leader], vss[0]
		return state, vss
	}
	t.Fatal("the leader rules pick the same leader for every generated state")
	return sm.State{}, nil
}

// proposalMsgs returns the messages of proposal and of the parts of its block.
func proposalMsgs(t *testing.T, proposal *types.Proposal, block *types.Block) []msgInfo {
	t.Helper()
	parts, err := block.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)
	msgs := []msgInfo{{Msg: &ProposalMessage{proposal}, PeerID: "peer", ReceiveTime: tmtime.Now()}}
	for i := range int(parts.Total()) {
		part := &BlockPartMessage{Height: proposal.Height, Round: proposal.Round, Part: parts.GetPart(i)}
		msgs = append(msgs, msgInfo{Msg: part, PeerID: "peer"})
	}
	return msgs
}

// TestRestartKeepsLockedBlock locks a block, and checks that a node that starts from the stored state
// and the WAL of the same height locks the same block.
func TestRestartKeepsLockedBlock(t *testing.T) {
	for _, rule := range []types.LeaderRule{types.LeaderRuleSingleDraw, types.LeaderRuleValidatorDraws} {
		t.Run(fmt.Sprintf("leader rule %d", rule), func(t *testing.T) {
			ctx := t.Context()
			cfg := configSetup(t)
			state, vss := makeLeaderRuleState(ctx, t, cfg, rule)
			leader, local, others := vss[0], vss[1], []*validatorStub{vss[0], vss[2], vss[3]}
			height := state.InitialHeight

			cs := newStateWithConfig(t, cfg, state, local.PrivValidator, kvstore.NewProxy())
			proposal, block := cs.decideProposal(ctx, t, leader, height, 0)
			start := timeoutInfo{Height: height, Step: cstypes.RoundStepNewHeight}
			msgs := proposalMsgs(t, proposal, block)
			for _, prevote := range signVotes(ctx, t, tmproto.PrevoteType, state.ChainID, proposal.BlockID, others...) {
				msgs = append(msgs, msgInfo{Msg: &VoteMessage{prevote}, PeerID: "peer"})
			}

			cs.handleTimeout(ctx, start, *cs.GetRoundState())
			for _, msg := range msgs {
				cs.handleMsg(ctx, msg, false)
			}
			before := cs.GetRoundState()
			require.Equal(t, int32(0), before.LockedRound)

			restartCfg := configSetup(t)
			walMsgs := []WALMessage{NewWALMessage(start)}
			for _, msg := range msgs {
				walMsgs = append(walMsgs, NewWALMessage(msg))
			}
			resetWAL(t, restartCfg.Consensus.WalFile(), walMsgs)
			restarted := newStateWithConfig(t, restartCfg, state, local.PrivValidator, kvstore.NewProxy())
			require.NoError(t, restarted.catchupReplay(ctx, height))

			after := restarted.GetRoundState()
			require.Equal(t, before.LockedRound, after.LockedRound)
			require.Equal(t, before.LockedBlock.Hash(), after.LockedBlock.Hash())
		})
	}
}

// leaderRuleApp is an application that returns leaderRule with every block.
type leaderRuleApp struct {
	*kvstore.Application
	leaderRule types.LeaderRule
}

func (app *leaderRuleApp) FinalizeBlock(ctx context.Context, req *abci.RequestFinalizeBlock) (*abci.ResponseFinalizeBlock, error) {
	resp, err := app.Application.FinalizeBlock(ctx, req)
	if err != nil {
		return nil, err
	}
	params := factory.ConsensusParams()
	params.Validator.LeaderRule = app.leaderRule
	resp.ConsensusParamUpdates = &tmproto.ConsensusParams{Validator: params.ToProto().Validator}
	return resp, nil
}

// TestLeaderRuleUpdateAppliesFromNextHeight checks that a height keeps its leader rule until its block
// is committed, and that the leader rule the app returns with that block picks the leaders of the next
// height.
func TestLeaderRuleUpdateAppliesFromNextHeight(t *testing.T) {
	ctx := t.Context()
	cfg := configSetup(t)
	state, vss := makeLeaderRuleState(ctx, t, cfg, types.LeaderRuleSingleDraw)
	leader, local, others := vss[0], vss[1], []*validatorStub{vss[0], vss[2], vss[3]}
	height := state.InitialHeight
	app := &leaderRuleApp{Application: kvstore.NewApplication(), leaderRule: types.LeaderRuleValidatorDraws}
	cs := newStateWithConfig(t, cfg, state, local.PrivValidator, proxy.New(app))
	proposal, block := cs.decideProposal(ctx, t, leader, height, 0)
	cs.startTestRound(ctx, height, 0)

	for _, msg := range proposalMsgs(t, proposal, block) {
		cs.handleMsg(ctx, msg, false)
	}
	require.Equal(t, types.LeaderRuleSingleDraw, cs.GetRoundState().LeaderRule)

	for _, precommit := range signVotes(ctx, t, tmproto.PrecommitType, state.ChainID, proposal.BlockID, others...) {
		cs.handleMsg(ctx, msgInfo{Msg: &VoteMessage{precommit}, PeerID: "peer"}, false)
	}
	rs := cs.GetRoundState()
	require.Equal(t, height+1, rs.Height)
	require.Equal(t, types.LeaderRuleValidatorDraws, rs.LeaderRule)
}
