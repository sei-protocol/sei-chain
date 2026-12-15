package consensus

import (
	"context"
	"testing"

	"github.com/gogo/protobuf/proto"
	dbm "github.com/tendermint/tm-db"

	"github.com/sei-protocol/sei-chain/sei-tendermint/abci/example/kvstore"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto"
	tmpubsub "github.com/sei-protocol/sei-chain/sei-tendermint/internal/pubsub"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/store"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/test/factory"
	tmtime "github.com/sei-protocol/sei-chain/sei-tendermint/libs/time"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/scope"
	tmcons "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/consensus"
	tmproto "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

// excessivePowerBlockParts returns the parts of a block at height whose evidence holds a validator
// set of excessive total voting power.
func excessivePowerBlockParts(t *testing.T, height int64) *types.PartSet {
	t.Helper()
	block := testBlock(t)
	block.Header.Height = height
	pbb, err := block.ToProto()
	require.NoError(t, err)
	pbb.Evidence = tmproto.EvidenceList{Evidence: []tmproto.Evidence{factory.ExcessivePowerEvidence(t)}}
	bz, err := proto.Marshal(pbb)
	require.NoError(t, err)
	return types.NewPartSetFromData(bz, types.BlockPartSizeBytes)
}

// signedProposal returns a round 0 proposal at height for blockID, signed by pv, with pv as the
// proposer.
func signedProposal(ctx context.Context, t *testing.T, pv types.PrivValidator, chainID string, height int64, blockID types.BlockID) *types.Proposal {
	t.Helper()
	pubKey, err := pv.GetPubKey(ctx)
	require.NoError(t, err)
	header := testBlock(t).Header
	header.Height = height
	header.ProposerAddress = pubKey.Address()
	proposal := types.NewProposal(height, 0, -1, blockID, tmtime.Now(), nil, header, &types.Commit{}, types.EvidenceList{}, pubKey.Address())
	p := proposal.ToProto()
	require.NoError(t, pv.SignProposal(ctx, chainID, p))
	proposal.Signature, err = crypto.SigFromBytes(p.Signature)
	require.NoError(t, err)
	return proposal
}

// TestRejectProposalBlockPartsWithExcessiveValidatorSetPower checks that block parts holding
// evidence whose validator set exceeds the maximum total voting power are rejected with an
// error.
func TestRejectProposalBlockPartsWithExcessiveValidatorSetPower(t *testing.T) {
	config := configSetup(t)
	ctx := t.Context()

	cs1, _ := makeState(ctx, t, makeStateArgs{config: config})
	height, round := cs1.roundState.Height(), cs1.roundState.Round()

	parts := excessivePowerBlockParts(t, height)

	cs1.mtx.Lock()
	defer cs1.mtx.Unlock()
	cs1.state.ConsensusParams.Block.MaxBytes = parts.ByteSize() + 1
	cs1.roundState.SetProposalBlockParts(types.NewPartSetFromHeader(parts.Header()))

	var lastErr error
	for i := range int(parts.Total()) {
		_, lastErr = cs1.addProposalBlockPart(&BlockPartMessage{Height: height, Round: round, Part: parts.GetPart(i)}, "peer")
	}
	require.ErrorIs(t, lastErr, types.ErrTotalVotingPowerOverflow)
	require.Nil(t, cs1.roundState.ProposalBlock())
}

// TestWALReplaySkipsBlockPartsWithExcessiveValidatorSetPower checks that a node starts from a WAL
// whose last height holds a proposal and the parts of a block with evidence of excessive validator
// set power, and that the replay sets no proposal block.
func TestWALReplaySkipsBlockPartsWithExcessiveValidatorSetPower(t *testing.T) {
	ctx := t.Context()
	config := configSetup(t)
	state, privVals := makeGenesisState(ctx, t, config, genesisStateArgs{Params: factory.ConsensusParams(), Validators: 1})
	height := state.InitialHeight
	parts := excessivePowerBlockParts(t, height)
	blockID := types.BlockID{Hash: parts.Hash(), PartSetHeader: parts.Header()}
	proposal := signedProposal(ctx, t, privVals[0], state.ChainID, height, blockID)
	msgs := []WALMessage{NewWALMessage(msgInfo{Msg: &ProposalMessage{Proposal: proposal}, PeerID: "peer"})}
	for i := range int(parts.Total()) {
		part := &BlockPartMessage{Height: height, Round: proposal.Round, Part: parts.GetPart(i)}
		msgs = append(msgs, NewWALMessage(msgInfo{Msg: part, PeerID: "peer"}))
	}
	resetWAL(t, config.Consensus.WalFile(), msgs)
	// The restarted node holds no validator key, so it never proposes a block of its own.
	cs := newUnloadedState(t, config, state, kvstore.NewProxy(), store.NewBlockStore(dbm.NewMemDB()))
	newRound, err := cs.eventBus.SubscribeWithArgs(ctx, tmpubsub.SubscribeArgs{ClientID: testSubscriber, Query: types.EventQueryNewRound})
	require.NoError(t, err)

	// The first new round starts only after the WAL replay returns.
	require.NoError(t, scope.Run(ctx, func(ctx context.Context, s scope.Scope) error {
		s.SpawnBg(func() error { return utils.IgnoreCancel(cs.Run(ctx)) })
		_, err := newRound.Next(ctx)
		return err
	}))

	rs := cs.GetRoundState()
	require.NotNil(t, rs.Proposal)
	require.True(t, rs.ProposalBlockParts.IsComplete())
	require.Nil(t, rs.ProposalBlock)
}

// TestProposalMessageFromProtoRejectsExcessiveValidatorSetPower checks that decoding a Proposal
// message whose evidence holds a validator set of excessive total voting power returns
// ErrTotalVotingPowerOverflow.
func TestProposalMessageFromProtoRejectsExcessiveValidatorSetPower(t *testing.T) {
	ctx := t.Context()
	proposal := signedProposal(ctx, t, types.NewMockPV(), factory.DefaultTestChainID, 1, factory.MakeBlockID())
	pb := proposal.ToProto()
	pb.Evidence = &tmproto.EvidenceList{Evidence: []tmproto.Evidence{factory.ExcessivePowerEvidence(t)}}
	msg := &tmcons.Message{Sum: &tmcons.Message_Proposal{Proposal: &tmcons.Proposal{Proposal: *pb}}}

	_, err := MsgFromProto(msg)
	require.ErrorIs(t, err, types.ErrTotalVotingPowerOverflow)
}
