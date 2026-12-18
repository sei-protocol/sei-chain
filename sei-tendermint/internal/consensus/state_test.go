package consensus

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"

	"github.com/sei-protocol/sei-chain/sei-tendermint/abci/example/kvstore"
	abci "github.com/sei-protocol/sei-chain/sei-tendermint/abci/types"
	abcimocks "github.com/sei-protocol/sei-chain/sei-tendermint/abci/types/mocks"
	tmconfig "github.com/sei-protocol/sei-chain/sei-tendermint/config"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	cstypes "github.com/sei-protocol/sei-chain/sei-tendermint/internal/consensus/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/eventbus"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/proxy"
	tmpubsub "github.com/sei-protocol/sei-chain/sei-tendermint/internal/pubsub"
	tmquery "github.com/sei-protocol/sei-chain/sei-tendermint/internal/pubsub/query"
	sm "github.com/sei-protocol/sei-chain/sei-tendermint/internal/state"
	tmbytes "github.com/sei-protocol/sei-chain/sei-tendermint/libs/bytes"
	tmrand "github.com/sei-protocol/sei-chain/sei-tendermint/libs/rand"
	tmtime "github.com/sei-protocol/sei-chain/sei-tendermint/libs/time"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	tmproto "github.com/sei-protocol/sei-chain/sei-tendermint/proto/tendermint/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/types"
)

/*

ProposeSuite
x * TestProposerSelection0 - round robin ordering, round 0
x * TestProposerSelection2 - round robin ordering, round 2++
x * TestEnterProposeNoValidator - timeout into prevote round
x * TestEnterPropose - finish propose without timing out (we have the proposal)
x * TestBadProposal - 2 vals, bad proposal (bad block state hash), should prevote and precommit nil
x * TestOversizedBlock - block with too many txs should be rejected
FullRoundSuite
x * TestFullRound1 - 1 val, full successful round
x * TestFullRoundNil - 1 val, full round of nil
x * TestFullRound2 - 2 vals, both required for full round
LockSuite
x * TestStateLock_NoPOL - 2 vals, 4 rounds. one val locked, precommits nil every round except first.
x * TestStateLock_POLUpdateLock - 4 vals, one precommits,
other 3 polka at next round, so we unlock and precomit the polka
x * TestStateLock_POLRelock - 4 vals, polka in round 1 and polka in round 2.
Ensure validator updates locked round.
x_*_TestStateLock_POLDoesNotUnlock 4 vals, one precommits, other 3 polka nil at
next round, so we precommit nil but maintain lock
x * TestStateLock_MissingProposalWhenPOLSeenDoesNotUpdateLock - 4 vals, 1 misses proposal but sees POL.
x * TestStateLock_MissingProposalWhenPOLSeenDoesNotUnlock - 4 vals, 1 misses proposal but sees POL.
x * TestStateLock_POLSafety1 - 4 vals. We shouldn't change lock based on polka at earlier round
x * TestStateLock_POLSafety2 - 4 vals. After unlocking, we shouldn't relock based on polka at earlier round
x_*_TestState_PrevotePOLFromPreviousRound 4 vals, prevote a proposal if a POL was seen for it in a previous round.
  * TestNetworkLock - once +1/3 precommits, network should be locked
  * TestNetworkLockPOL - once +1/3 precommits, the block with more recent polka is committed
SlashingSuite
x * TestStateSlashing_Prevotes - a validator prevoting twice in a round gets slashed
x * TestStateSlashing_Precommits - a validator precomitting twice in a round gets slashed
CatchupSuite
  * TestCatchup - if we might be behind and we've seen any 2/3 prevotes, round skip to new round, precommit, or prevote
HaltSuite
x * TestHalt1 - if we see +2/3 precommits after timing out into new round, we should still commit

*/

//----------------------------------------------------------------------------------------------------
// ProposeSuite

func TestStateProposerSelection0(t *testing.T) {
	ctx := t.Context()
	config := configSetup(t)
	chainID := tmconfig.TestLoadGenesis(config).ChainID

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config})
	height, round := cs1.roundState.Height(), cs1.roundState.Round()

	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)

	cs1.startTestRound(ctx, height, round)

	// Wait for new round so proposer is set.
	ensureNewRound(t, newRoundCh, height, round)

	// Commit a block and ensure proposer for the next height is correct.
	prop := cs1.GetRoundState().Validators.GetProposer()
	pv, _ := cs1.privValidator.Get()
	key, err := pv.GetPubKey(ctx)
	require.NoError(t, err)
	address := key.Address()
	require.NoError(t, utils.TestDiff(prop.Address, address))

	// Wait for complete proposal.
	ensureNewProposal(t, proposalCh, height, round)

	rs := cs1.GetRoundState()
	cs1.signAddVotes(ctx, t, tmproto.PrecommitType, chainID, types.BlockID{
		Hash:          rs.ProposalBlock.Hash(),
		PartSetHeader: rs.ProposalBlockParts.Header(),
	}, vss[1:]...)

	// Wait for new round so next validator is set.
	ensureNewRound(t, newRoundCh, height+1, 0)

	prop = cs1.GetRoundState().Validators.GetProposer()
	pv1, err := vss[1].GetPubKey(ctx)
	require.NoError(t, err)
	addr := pv1.Address()
	require.True(t, bytes.Equal(prop.Address, addr), "expected proposer to be validator %d. Got %X", 1, prop.Address)
}

// Now let's do it all again, but starting from round 2 instead of 0
func TestStateProposerSelection2(t *testing.T) {
	config := configSetup(t)
	chainID := tmconfig.TestLoadGenesis(config).ChainID

	ctx := t.Context()
	cs1, vss := makeState(ctx, t, makeStateArgs{config: config}) // test needs more work for more than 3 validators
	height := cs1.roundState.Height()
	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)

	// this time we jump in at round 2
	incrementRound(vss[1:]...)
	incrementRound(vss[1:]...)

	var round int32 = 2
	cs1.startTestRound(ctx, height, round)

	ensureNewRound(t, newRoundCh, height, round) // wait for the new round

	// everyone just votes nil. we get a new proposer each round
	for i := int32(0); int(i) < len(vss); i++ {
		prop := cs1.GetRoundState().Validators.GetProposer()
		pvk, err := vss[int(i+round)%len(vss)].GetPubKey(ctx)
		require.NoError(t, err)
		addr := pvk.Address()
		correctProposer := addr
		require.True(t, bytes.Equal(prop.Address, correctProposer),
			"expected RoundState.Validators.GetProposer() to be validator %d. Got %X",
			int(i+2)%len(vss),
			prop.Address)

		cs1.signAddVotes(ctx, t, tmproto.PrecommitType, chainID, types.BlockID{}, vss[1:]...)
		ensureNewRound(t, newRoundCh, height, i+round+1) // wait for the new round event each round
		incrementRound(vss[1:]...)
	}

}

// a non-validator should timeout into the prevote round
func TestStateEnterProposeNoPrivValidator(t *testing.T) {
	config := configSetup(t)
	ctx := t.Context()

	cs, _ := makeState(ctx, t, makeStateArgs{config: config, validators: 1})
	cs.SetPrivValidator(ctx, utils.None[types.PrivValidator]())
	height, round := cs.roundState.Height(), cs.roundState.Round()

	timeoutCh := subscribe(ctx, t, cs.eventBus, types.EventQueryTimeoutPropose)

	cs.startTestRound(ctx, height, round)
	ensureNewTimeout(t, timeoutCh, height, round)

	if cs.GetRoundState().Proposal != nil {
		t.Error("Expected to make no proposal, since no privValidator")
	}
}

// a validator should not timeout of the prevote round (TODO: unless the block is really big!)
func TestStateEnterProposeYesPrivValidator(t *testing.T) {
	config := configSetup(t)
	ctx := t.Context()

	cs, _ := makeState(ctx, t, makeStateArgs{config: config, validators: 1})
	height, round := cs.roundState.Height(), cs.roundState.Round()

	timeoutCh := subscribe(ctx, t, cs.eventBus, types.EventQueryTimeoutPropose)
	proposalCh := subscribe(ctx, t, cs.eventBus, types.EventQueryCompleteProposal)

	cs.enterNewRound(ctx, height, round, "")
	cs.startRoutines(ctx, 3)

	ensureNewProposal(t, proposalCh, height, round)

	rs := cs.GetRoundState()
	if rs.Proposal == nil {
		t.Error("rs.Proposal should be set")
	}
	if rs.ProposalBlock == nil {
		t.Error("rs.ProposalBlock should be set")
	}
	if rs.ProposalBlockParts.Total() == 0 {
		t.Error("rs.ProposalBlockParts should be set")
	}

	ensureNoNewTimeout(t, timeoutCh, cs.state.ConsensusParams.Timeout.ProposeTimeout(round).Nanoseconds())
}

func TestStateOversizedBlock(t *testing.T) {
	config := configSetup(t)
	chainID := tmconfig.TestLoadGenesis(config).ChainID
	ctx := t.Context()

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config, validators: 2})
	cs1.state.ConsensusParams.Block.MaxBytes = 2000
	height, round := cs1.roundState.Height(), cs1.roundState.Round()
	vs2 := vss[1]

	partSize := types.BlockPartSizeBytes
	timeoutProposeCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutPropose)
	voteCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryVote)

	propBlock, err := cs1.createProposalBlock(ctx)
	require.NoError(t, err)
	propBlock.Data.Txs = []types.Tx{tmrand.Bytes(2001)}
	propBlock.Header.DataHash = propBlock.Data.Hash(false)

	round++
	incrementRound(vss[1:]...)

	propBlockParts, err := propBlock.MakePartSet(partSize)
	require.NoError(t, err)
	blockID := types.BlockID{Hash: propBlock.Hash(), PartSetHeader: propBlockParts.Header()}
	pubKey, err := vss[1].PrivValidator.GetPubKey(ctx)
	require.NoError(t, err)
	proposal := types.NewProposal(height, round, -1, blockID, propBlock.Header.Time, propBlock.GetTxHashes(), propBlock.Header, propBlock.LastCommit, propBlock.Evidence, pubKey.Address())
	p := proposal.ToProto()
	require.NoError(t, vs2.SignProposal(ctx, chainID, p))
	proposal.Signature = utils.OrPanic1(crypto.SigFromBytes(p.Signature))

	err = cs1.SetProposalAndBlock(ctx, proposal, propBlock, propBlockParts, "some peer")
	require.NoError(t, err)

	cs1.startTestRound(ctx, height, round)
	ensureNewTimeout(t, timeoutProposeCh, height, round)
	ensurePrevoteMatch(t, voteCh, height, round, nil)
	cs1.signAddVotes(ctx, t, tmproto.PrevoteType, chainID, blockID, vs2)
	ensurePrevote(t, voteCh, height, round)
	ensurePrecommit(t, voteCh, height, round)
	cs1.validatePrecommit(ctx, t, round, -1, vss[0], nil, nil)
	cs1.signAddVotes(ctx, t, tmproto.PrecommitType, chainID, blockID, vs2)
}

//----------------------------------------------------------------------------------------------------
// FullRoundSuite

// propose, prevote, and precommit a block
func TestStateFullRound1(t *testing.T) {
	config := configSetup(t)
	ctx := t.Context()

	cs, vss := makeState(ctx, t, makeStateArgs{config: config, validators: 1})
	height, round := cs.roundState.Height(), cs.roundState.Round()

	voteCh := subscribe(ctx, t, cs.eventBus, types.EventQueryVote)
	propCh := subscribe(ctx, t, cs.eventBus, types.EventQueryCompleteProposal)
	newRoundCh := subscribe(ctx, t, cs.eventBus, types.EventQueryNewRound)

	cs.startTestRound(ctx, height, round)
	ensureNewRound(t, newRoundCh, height, round)
	propBlock := ensureNewProposal(t, propCh, height, round)
	ensurePrevoteMatch(t, voteCh, height, round, propBlock.Hash)
	ensurePrecommit(t, voteCh, height, round)
	ensureNewRound(t, newRoundCh, height+1, 0)
	cs.validateLastPrecommit(ctx, t, vss[0], propBlock.Hash)
}

func TestStateFreezesAfterTargetBlock(t *testing.T) {
	config := configSetup(t)
	ctx := t.Context()

	cs, _ := makeState(ctx, t, makeStateArgs{config: config, validators: 1})
	height, round := cs.roundState.Height(), cs.roundState.Round()
	cs.SetFreezeHeight(uint64(height + 1)) //nolint:gosec // consensus heights are non-negative.
	require.False(t, cs.frozen.Load())

	voteCh := subscribe(ctx, t, cs.eventBus, types.EventQueryVote)
	proposalCh := subscribe(ctx, t, cs.eventBus, types.EventQueryCompleteProposal)
	newRoundCh := subscribe(ctx, t, cs.eventBus, types.EventQueryNewRound)
	frozenHeightCh := make(chan *cstypes.RoundState, 1)
	cs.eventNewRoundStep = func(rs *cstypes.RoundState) {
		if rs.Height == height+1 {
			frozenHeightCh <- rs
		}
	}

	cs.startTestRound(ctx, height, round)
	ensureNewRound(t, newRoundCh, height, round)
	proposal := ensureNewProposal(t, proposalCh, height, round)
	ensurePrevoteMatch(t, voteCh, height, round, proposal.Hash)
	ensurePrecommit(t, voteCh, height, round)

	frozenState := <-frozenHeightCh
	require.True(t, cs.frozen.Load())
	require.Equal(t, height+1, frozenState.Height)
	require.Equal(t, cstypes.RoundStepNewHeight, frozenState.Step)
	walHeight, walMessages, err := cs.wal.ReadLastHeightMsgs()
	require.NoError(t, err)
	require.Equal(t, height+1, walHeight)
	require.Empty(t, walMessages)

	cs.enterNewRound(ctx, height+1, 0, "test")
	require.Equal(t, cstypes.RoundStepNewHeight, cs.GetRoundState().Step)
	select {
	case event := <-newRoundCh:
		t.Fatalf("consensus entered a round above the freeze height: %v", event)
	default:
	}
}

// nil is proposed, so prevote and precommit nil
func TestStateFullRoundNil(t *testing.T) {
	config := configSetup(t)
	ctx := t.Context()

	cs, _ := makeState(ctx, t, makeStateArgs{config: config, validators: 1})
	height, round := cs.roundState.Height(), cs.roundState.Round()
	voteCh := subscribe(ctx, t, cs.eventBus, types.EventQueryVote)

	cs.enterPrevote(ctx, height, round, "")
	cs.startRoutines(ctx, 4)

	ensurePrevoteMatch(t, voteCh, height, round, nil)
	ensurePrecommitMatch(t, voteCh, height, round, nil)
}

// run through propose, prevote, precommit commit with two validators
// where the first validator has to wait for votes from the second
func TestStateFullRound2(t *testing.T) {
	config := configSetup(t)
	chainID := tmconfig.TestLoadGenesis(config).ChainID
	ctx := t.Context()

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config, validators: 2})
	vs2 := vss[1]
	height, round := cs1.roundState.Height(), cs1.roundState.Round()

	voteCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryVote)
	newBlockCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewBlock)

	cs1.startTestRound(ctx, height, round)
	ensurePrevote(t, voteCh, height, round)

	rs := cs1.GetRoundState()
	blockID := types.BlockID{Hash: rs.ProposalBlock.Hash(), PartSetHeader: rs.ProposalBlockParts.Header()}

	cs1.signAddVotes(ctx, t, tmproto.PrevoteType, chainID, blockID, vs2)
	ensurePrevote(t, voteCh, height, round)
	ensurePrecommit(t, voteCh, height, round)
	cs1.validatePrecommit(ctx, t, 0, 0, vss[0], blockID.Hash, blockID.Hash)
	cs1.signAddVotes(ctx, t, tmproto.PrecommitType, chainID, blockID, vs2)
	ensurePrecommit(t, voteCh, height, round)
	ensureNewBlock(t, newBlockCh, height)
}

//------------------------------------------------------------------------------------------
// LockSuite

// two validators, 4 rounds.
// two vals take turns proposing. val1 locks on first one, precommits nil on everything else
func TestStateLock_NoPOL(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		testStateLockNoPOL(t)
	})
}

func testStateLockNoPOL(t *testing.T) {
	config := configSetup(t)
	chainID := tmconfig.TestLoadGenesis(config).ChainID
	ctx := t.Context()

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config, validators: 2})
	// Deflake: when cs1 is proposer in round 3, proposal construction can race
	// timeoutPropose on loaded CI runners and force an early prevote nil.
	cs1.state.ConsensusParams.Timeout.Propose = time.Second
	cs1.state.ConsensusParams.Timeout.ProposeDelta = time.Nanosecond
	cs1.state.ConsensusParams.Timeout.Commit = 50 * time.Millisecond
	vs2 := vss[1]
	height, round := cs1.roundState.Height(), cs1.roundState.Round()
	round = cs1.findStartRoundForLocalLeaderPattern(ctx, t, height, round, []bool{true, false, true, false}, 64)
	incrementRoundTo(round, vs2)
	initialLockRound := round

	partSize := types.BlockPartSizeBytes

	timeoutProposeCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutPropose)
	timeoutWaitCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutWait)
	voteCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryVote)
	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)

	/*
		Round1 (cs1, B) // B B // B B2
	*/

	// start round and wait for prevote
	cs1.enterNewRound(ctx, height, round, "")
	cs1.startRoutines(ctx, 0)

	ensureNewRound(t, newRoundCh, height, round)

	ensureNewProposal(t, proposalCh, height, round)
	roundState := cs1.GetRoundState()
	initialBlockID := types.BlockID{
		Hash:          roundState.ProposalBlock.Hash(),
		PartSetHeader: roundState.ProposalBlockParts.Header(),
	}

	ensurePrevote(t, voteCh, height, round) // prevote

	// we should now be stuck in limbo forever, waiting for more prevotes
	// prevote arrives from vs2:
	cs1.signAddVotes(ctx, t, tmproto.PrevoteType, chainID, initialBlockID, vs2)
	ensurePrevote(t, voteCh, height, round) // prevote
	cs1.validatePrevote(ctx, t, round, vss[0], initialBlockID.Hash)

	// the proposed block should now be locked and our precommit added
	ensurePrecommit(t, voteCh, height, round)
	cs1.validatePrecommit(ctx, t, round, round, vss[0], initialBlockID.Hash, initialBlockID.Hash)

	// we should now be stuck in limbo forever, waiting for more precommits
	// lets add one for a different block
	hash := make([]byte, len(initialBlockID.Hash))
	copy(hash, initialBlockID.Hash)
	hash[0] = (hash[0] + 1) % 255
	cs1.signAddVotes(ctx, t, tmproto.PrecommitType, chainID, types.BlockID{
		Hash:          hash,
		PartSetHeader: initialBlockID.PartSetHeader,
	}, vs2)
	ensurePrecommit(t, voteCh, height, round) // precommit

	// (note we're entering precommit for a second time this round)
	// but with invalid args. then we enterPrecommitWait, and the timeout to new round
	ensureNewTimeout(t, timeoutWaitCh, height, round)

	///

	round++ // moving to the next round
	ensureNewRound(t, newRoundCh, height, round)
	/*
		Round2 (cs1, B) // B B2
	*/

	incrementRound(vs2)

	// now we're on a new round and not the proposer, so wait for timeout
	ensureNewTimeout(t, timeoutProposeCh, height, round)

	rs := cs1.GetRoundState()

	require.Nil(t, rs.ProposalBlock, "Expected proposal block to be nil")

	// we should have prevoted nil since we did not see a proposal in the round.
	ensurePrevote(t, voteCh, height, round)
	cs1.validatePrevote(ctx, t, round, vss[0], nil)

	// add a conflicting prevote from the other validator
	partSet, err := rs.LockedBlock.MakePartSet(partSize)
	require.NoError(t, err)
	conflictingBlockID := types.BlockID{Hash: hash, PartSetHeader: partSet.Header()}
	cs1.signAddVotes(ctx, t, tmproto.PrevoteType, chainID, conflictingBlockID, vs2)
	ensurePrevote(t, voteCh, height, round)

	// now we're going to enter prevote again, but with invalid args
	// and then prevote wait, which should timeout. then wait for precommit
	ensureNewTimeout(t, timeoutWaitCh, height, round)
	// the proposed block should still be locked block.
	// we should precommit nil and be locked on the proposal.
	ensurePrecommit(t, voteCh, height, round)
	cs1.validatePrecommit(ctx, t, round, initialLockRound, vss[0], nil, initialBlockID.Hash)

	// add conflicting precommit from vs2
	cs1.signAddVotes(ctx, t, tmproto.PrecommitType, chainID, conflictingBlockID, vs2)
	ensurePrecommit(t, voteCh, height, round)

	// (note we're entering precommit for a second time this round, but with invalid args
	// then we enterPrecommitWait and timeout into NewRound
	ensureNewTimeout(t, timeoutWaitCh, height, round)

	round++ // entering new round
	ensureNewRound(t, newRoundCh, height, round)
	/*
		Round3 (vs2, _) // B, B2
	*/

	incrementRound(vs2)

	ensureNewProposal(t, proposalCh, height, round)
	rs = cs1.GetRoundState()

	// now we're on a new round and are the proposer
	require.True(t, bytes.Equal(rs.ProposalBlock.Hash(), rs.LockedBlock.Hash()),
		"Expected proposal block to be locked block. Got %v, Expected %v",
		rs.ProposalBlock,
		rs.LockedBlock)

	ensurePrevote(t, voteCh, height, round) // prevote
	cs1.validatePrevote(ctx, t, round, vss[0], rs.LockedBlock.Hash())
	partSet, err = rs.ProposalBlock.MakePartSet(partSize)
	require.NoError(t, err)
	newBlockID := types.BlockID{Hash: hash, PartSetHeader: partSet.Header()}
	cs1.signAddVotes(ctx, t, tmproto.PrevoteType, chainID, newBlockID, vs2)
	ensurePrevote(t, voteCh, height, round)

	ensureNewTimeout(t, timeoutWaitCh, height, round)
	ensurePrecommit(t, voteCh, height, round) // precommit

	cs1.validatePrecommit(ctx, t, round, initialLockRound, vss[0], nil, initialBlockID.Hash) // precommit nil but be locked on proposal

	cs1.signAddVotes(
		ctx,
		t,
		tmproto.PrecommitType,
		chainID,
		newBlockID,
		vs2) // NOTE: conflicting precommits at same height
	ensurePrecommit(t, voteCh, height, round)

	ensureNewTimeout(t, timeoutWaitCh, height, round)

	// cs1 is locked on a block at this point, so we must generate a new consensus
	// state to force a new proposal block to be generated.
	cs2 := newState(t, cs1.state, vs2, kvstore.NewProxy())
	// before we time out into new round, set next proposal block
	prop, propBlock := cs2.decideProposal(ctx, t, vs2, vs2.Height, vs2.Round+1)
	require.NotNil(t, propBlock, "Failed to create proposal block with vs2")
	require.NotNil(t, prop, "Failed to create proposal block with vs2")
	propBlockID := types.BlockID{
		Hash:          propBlock.Hash(),
		PartSetHeader: partSet.Header(),
	}

	incrementRound(vs2)

	round++ // entering new round
	ensureNewRound(t, newRoundCh, height, round)
	/*
		Round4 (vs2, C) // B C // B C
	*/

	// now we're on a new round and not the proposer
	// so set the proposal block
	bps3, err := propBlock.MakePartSet(partSize)
	require.NoError(t, err)
	err = cs1.SetProposalAndBlock(ctx, prop, propBlock, bps3, "")
	require.NoError(t, err)

	ensureNewProposal(t, proposalCh, height, round)

	// prevote for nil since we did not see a proposal for our locked block in the round.
	ensurePrevote(t, voteCh, height, round)
	cs1.validatePrevote(ctx, t, round, vss[0], nil)

	// prevote for proposed block
	cs1.signAddVotes(ctx, t, tmproto.PrevoteType, chainID, propBlockID, vs2)
	ensurePrevote(t, voteCh, height, round)

	ensureNewTimeout(t, timeoutWaitCh, height, round)
	ensurePrecommit(t, voteCh, height, round)
	cs1.validatePrecommit(ctx, t, round, initialLockRound, vss[0], nil, initialBlockID.Hash) // precommit nil but locked on proposal

	cs1.signAddVotes(
		ctx,
		t,
		tmproto.PrecommitType,
		chainID,
		propBlockID,
		vs2) // NOTE: conflicting precommits at same height
	ensurePrecommit(t, voteCh, height, round)
}

// TestStateLock_POLUpdateLock tests that a validator updates its locked
// block if the following conditions are met within a round:
// 1. The validator received a valid proposal for the block
// 2. The validator received prevotes representing greater than 2/3 of the voting
// power on the network for the block.
func TestStateLock_POLUpdateLock(t *testing.T) {
	config := configSetup(t)
	chainID := tmconfig.TestLoadGenesis(config).ChainID

	ctx := t.Context()

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config})
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	height, round := cs1.roundState.Height(), cs1.roundState.Round()
	round = cs1.findStartRoundForLocalLeaderPattern(ctx, t, height, round, []bool{true, false}, 64)
	incrementRoundTo(round, vss...)

	partSize := types.BlockPartSizeBytes

	timeoutWaitCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutWait)
	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
	addr := cs1.address(ctx)
	voteCh := cs1.subscribeToVoter(ctx, t, addr)
	lockCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryLock)
	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)

	/*
		Round 0:
		cs1 creates a proposal for block B.
		Send a prevote for B from each of the validators to cs1.
		Send a precommit for nil from all of the validators to cs1.

		This ensures that cs1 will lock on B in this round but not precommit it.
	*/

	// start round and wait for propose and prevote
	cs1.startTestRound(ctx, height, round)

	ensureNewRound(t, newRoundCh, height, round)
	ensureNewProposal(t, proposalCh, height, round)
	rs := cs1.GetRoundState()
	initialBlockID := types.BlockID{
		Hash:          rs.ProposalBlock.Hash(),
		PartSetHeader: rs.ProposalBlockParts.Header(),
	}

	ensurePrevote(t, voteCh, height, round)

	cs1.signAddVotes(ctx, t, tmproto.PrevoteType, chainID, initialBlockID, vs2, vs3, vs4)

	// check that the validator generates a Lock event.
	ensureLock(t, lockCh, height, round)

	// the proposed block should now be locked and our precommit added.
	ensurePrecommit(t, voteCh, height, round)
	cs1.validatePrecommit(ctx, t, round, round, vss[0], initialBlockID.Hash, initialBlockID.Hash)

	// add precommits from the rest of the validators.
	cs1.signAddVotes(ctx, t, tmproto.PrecommitType, chainID, types.BlockID{}, vs2, vs3, vs4)

	// timeout to new round.
	ensureNewTimeout(t, timeoutWaitCh, height, round)

	/*
		Round 1:
		Create a block, D and send a proposal for it to cs1
		Send a prevote for D from each of the validators to cs1.
		Send a precommit for nil from all of the validtors to cs1.

		Check that cs1 is now locked on the new block, D and no longer on the old block.
	*/
	round++
	incrementRound(vs2, vs3, vs4)
	leaderVS := cs1.leaderValidatorStubAtRound(ctx, t, vss, height, round)

	// Generate a new proposal block.
	cs2 := newState(t, cs1.state, leaderVS, kvstore.NewProxy())
	propR1, propBlockR1 := cs2.decideProposal(ctx, t, leaderVS, leaderVS.Height, leaderVS.Round)
	propBlockR1Parts, err := propBlockR1.MakePartSet(partSize)
	require.NoError(t, err)
	propBlockR1Hash := propBlockR1.Hash()
	r1BlockID := types.BlockID{
		Hash:          propBlockR1Hash,
		PartSetHeader: propBlockR1Parts.Header(),
	}
	require.NotEqual(t, propBlockR1Hash, initialBlockID.Hash)
	ensureNewRound(t, newRoundCh, height, round)

	err = cs1.SetProposalAndBlock(ctx, propR1, propBlockR1, propBlockR1Parts, "some peer")
	require.NoError(t, err)

	// ensure that the validator receives the proposal.
	ensureNewProposal(t, proposalCh, height, round)

	// Prevote our nil since the proposal does not match our locked block.
	ensurePrevoteMatch(t, voteCh, height, round, nil)

	// Add prevotes from the remainder of the validators for the new locked block.
	cs1.signAddVotes(ctx, t, tmproto.PrevoteType, chainID, r1BlockID, vs2, vs3, vs4)

	// Check that we lock on a new block.
	ensureLock(t, lockCh, height, round)

	ensurePrecommit(t, voteCh, height, round)

	// We should now be locked on the new block and prevote it since we saw a sufficient amount
	// prevote for the block.
	cs1.validatePrecommit(ctx, t, round, round, vss[0], propBlockR1Hash, propBlockR1Hash)
}

// TestStateLock_POLRelock tests that a validator updates its locked round if
// it receives votes representing over 2/3 of the voting power on the network
// for a block that it is already locked in.
func TestStateLock_POLRelock(t *testing.T) {
	ctx := t.Context()
	config := configSetup(t)
	chainID := tmconfig.TestLoadGenesis(config).ChainID

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config})
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	height, round := cs1.roundState.Height(), cs1.roundState.Round()
	round = cs1.findStartRoundForLocalLeaderPattern(ctx, t, height, round, []bool{true, false}, 64)
	incrementRoundTo(round, vss...)

	timeoutWaitCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutWait)
	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
	addr := cs1.address(ctx)
	voteCh := cs1.subscribeToVoter(ctx, t, addr)
	lockCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryLock)
	relockCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryRelock)
	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)

	/*
		Round 0:
		cs1 creates a proposal for block B.
		Send a prevote for B from each of the validators to cs1.
		Send a precommit for nil from all of the validators to cs1.
		This ensures that cs1 will lock on B in this round but not precommit it.
	*/

	cs1.startTestRound(ctx, height, round)

	ensureNewRound(t, newRoundCh, height, round)
	ensureNewProposal(t, proposalCh, height, round)
	rs := cs1.GetRoundState()
	theBlock := rs.ProposalBlock
	theBlockParts := rs.ProposalBlockParts
	blockID := types.BlockID{
		Hash:          rs.ProposalBlock.Hash(),
		PartSetHeader: rs.ProposalBlockParts.Header(),
	}

	ensurePrevote(t, voteCh, height, round)

	cs1.signAddVotes(ctx, t, tmproto.PrevoteType, chainID, blockID, vs2, vs3, vs4)

	// check that the validator generates a Lock event.
	ensureLock(t, lockCh, height, round)

	// the proposed block should now be locked and our precommit added.
	ensurePrecommit(t, voteCh, height, round)
	cs1.validatePrecommit(ctx, t, round, round, vss[0], blockID.Hash, blockID.Hash)

	// add precommits from the rest of the validators.
	cs1.signAddVotes(ctx, t, tmproto.PrecommitType, chainID, types.BlockID{}, vs2, vs3, vs4)

	// timeout to new round.
	ensureNewTimeout(t, timeoutWaitCh, height, round)

	/*
		Round 1:
		Create a proposal for block B, the same block from round 1.
		Send a prevote for B from each of the validators to cs1.
		Send a precommit for nil from all of the validtors to cs1.

		Check that cs1 updates its 'locked round' value to the current round.
	*/
	round++
	incrementRound(vs2, vs3, vs4)
	leaderVS := cs1.leaderValidatorStubAtRound(ctx, t, vss, height, round)
	pubKey, err := leaderVS.PrivValidator.GetPubKey(ctx)
	require.NoError(t, err)
	propR1 := types.NewProposal(height, round, cs1.roundState.ValidRound(), blockID, theBlock.Header.Time, theBlock.GetTxHashes(), theBlock.Header, theBlock.LastCommit, theBlock.Evidence, pubKey.Address())
	p := propR1.ToProto()
	require.NoError(t, leaderVS.SignProposal(ctx, cs1.state.ChainID, p))
	propR1.Signature = utils.OrPanic1(crypto.SigFromBytes(p.Signature))

	ensureNewRound(t, newRoundCh, height, round)

	err = cs1.SetProposalAndBlock(ctx, propR1, theBlock, theBlockParts, "")
	require.NoError(t, err)

	// ensure that the validator receives the proposal.
	ensureNewProposal(t, proposalCh, height, round)

	// Prevote our locked block since it matches the propsal seen in this round.
	ensurePrevote(t, voteCh, height, round)
	cs1.validatePrevote(ctx, t, round, vss[0], blockID.Hash)

	// Add prevotes from the remainder of the validators for the locked block.
	cs1.signAddVotes(ctx, t, tmproto.PrevoteType, chainID, blockID, vs2, vs3, vs4)

	// Check that we relock.
	ensureRelock(t, relockCh, height, round)

	ensurePrecommit(t, voteCh, height, round)

	// We should now be locked on the same block but with an updated locked round.
	cs1.validatePrecommit(ctx, t, round, round, vss[0], blockID.Hash, blockID.Hash)
}

// TestStateLock_PrevoteNilWhenLockedAndMissProposal tests that a validator prevotes nil
// if it is locked on a block and misses the proposal in a round.
func TestStateLock_PrevoteNilWhenLockedAndMissProposal(t *testing.T) {
	ctx := t.Context()
	config := configSetup(t)
	chainID := tmconfig.TestLoadGenesis(config).ChainID

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config})
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	height, round := cs1.roundState.Height(), cs1.roundState.Round()
	round = cs1.findStartRoundForLocalLeaderPattern(ctx, t, height, round, []bool{true, false}, 64)
	incrementRoundTo(round, vss...)

	timeoutWaitCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutWait)
	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
	addr := cs1.address(ctx)
	voteCh := cs1.subscribeToVoter(ctx, t, addr)
	lockCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryLock)
	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)

	/*
		Round 0:
		cs1 creates a proposal for block B.
		Send a prevote for B from each of the validators to cs1.
		Send a precommit for nil from all of the validators to cs1.

		This ensures that cs1 will lock on B in this round but not precommit it.
	*/

	cs1.startTestRound(ctx, height, round)

	ensureNewRound(t, newRoundCh, height, round)
	ensureNewProposal(t, proposalCh, height, round)
	rs := cs1.GetRoundState()
	blockID := types.BlockID{
		Hash:          rs.ProposalBlock.Hash(),
		PartSetHeader: rs.ProposalBlockParts.Header(),
	}

	ensurePrevote(t, voteCh, height, round)

	cs1.signAddVotes(ctx, t, tmproto.PrevoteType, chainID, blockID, vs2, vs3, vs4)

	// check that the validator generates a Lock event.
	ensureLock(t, lockCh, height, round)

	// the proposed block should now be locked and our precommit added.
	ensurePrecommit(t, voteCh, height, round)
	cs1.validatePrecommit(ctx, t, round, round, vss[0], blockID.Hash, blockID.Hash)

	// add precommits from the rest of the validators.
	cs1.signAddVotes(ctx, t, tmproto.PrecommitType, chainID, types.BlockID{}, vs2, vs3, vs4)

	// timeout to new round.
	ensureNewTimeout(t, timeoutWaitCh, height, round)

	/*
		Round 1:
		Send a prevote for nil from each of the validators to cs1.
		Send a precommit for nil from all of the validtors to cs1.

		Check that cs1 prevotes nil instead of its locked block, but ensure
		that it maintains its locked block.
	*/
	lockRound := round
	round++
	incrementRound(vs2, vs3, vs4)

	ensureNewRound(t, newRoundCh, height, round)

	// Prevote our nil.
	ensurePrevote(t, voteCh, height, round)
	cs1.validatePrevote(ctx, t, round, vss[0], nil)

	// Add prevotes from the remainder of the validators nil.
	cs1.signAddVotes(ctx, t, tmproto.PrevoteType, chainID, types.BlockID{}, vs2, vs3, vs4)
	ensurePrecommit(t, voteCh, height, round)
	// We should now be locked on the same block but with an updated locked round.
	cs1.validatePrecommit(ctx, t, round, lockRound, vss[0], nil, blockID.Hash)
}

// TestStateLock_PrevoteNilWhenLockedAndMissProposal tests that a validator prevotes nil
// if it is locked on a block and misses the proposal in a round.
func TestStateLock_PrevoteNilWhenLockedAndDifferentProposal(t *testing.T) {
	ctx := t.Context()

	config := configSetup(t)
	chainID := tmconfig.TestLoadGenesis(config).ChainID
	/*
		All of the assertions in this test occur on the `cs1` validator.
		The test sends signed votes from the other validators to cs1 and
		cs1's state is then examined to verify that it now matches the expected
		state.
	*/

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config})
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	height, round := cs1.roundState.Height(), cs1.roundState.Round()
	round = cs1.findStartRoundForLocalLeaderPattern(ctx, t, height, round, []bool{true, false}, 64)
	incrementRoundTo(round, vss...)

	timeoutWaitCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutWait)
	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
	addr := cs1.address(ctx)
	voteCh := cs1.subscribeToVoter(ctx, t, addr)
	lockCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryLock)
	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)

	/*
		Round 0:
		cs1 creates a proposal for block B.
		Send a prevote for B from each of the validators to cs1.
		Send a precommit for nil from all of the validators to cs1.

		This ensures that cs1 will lock on B in this round but not precommit it.
	*/
	cs1.startTestRound(ctx, height, round)

	ensureNewRound(t, newRoundCh, height, round)
	ensureNewProposal(t, proposalCh, height, round)
	rs := cs1.GetRoundState()
	blockID := types.BlockID{
		Hash:          rs.ProposalBlock.Hash(),
		PartSetHeader: rs.ProposalBlockParts.Header(),
	}

	ensurePrevote(t, voteCh, height, round)

	cs1.signAddVotes(ctx, t, tmproto.PrevoteType, chainID, blockID, vs2, vs3, vs4)

	// check that the validator generates a Lock event.
	ensureLock(t, lockCh, height, round)

	// the proposed block should now be locked and our precommit added.
	ensurePrecommit(t, voteCh, height, round)
	cs1.validatePrecommit(ctx, t, round, round, vss[0], blockID.Hash, blockID.Hash)

	// add precommits from the rest of the validators.
	cs1.signAddVotes(ctx, t, tmproto.PrecommitType, chainID, types.BlockID{}, vs2, vs3, vs4)

	// timeout to new round.
	ensureNewTimeout(t, timeoutWaitCh, height, round)

	/*
		Round 1:
		Create a proposal for a new block.
		Send a prevote for nil from each of the validators to cs1.
		Send a precommit for nil from all of the validtors to cs1.

		Check that cs1 prevotes nil instead of its locked block, but ensure
		that it maintains its locked block.
	*/
	lockRound := round
	round++
	incrementRound(vs2, vs3, vs4)
	leaderVS := cs1.leaderValidatorStubAtRound(ctx, t, vss, height, round)
	cs2 := newState(t, cs1.state, leaderVS, kvstore.NewProxy())
	propR1, propBlockR1 := cs2.decideProposal(ctx, t, leaderVS, leaderVS.Height, leaderVS.Round)
	propBlockR1Parts, err := propBlockR1.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)
	propBlockR1Hash := propBlockR1.Hash()
	require.NotEqual(t, propBlockR1Hash, blockID.Hash)
	ensureNewRound(t, newRoundCh, height, round)

	err = cs1.SetProposalAndBlock(ctx, propR1, propBlockR1, propBlockR1Parts, "some peer")
	require.NoError(t, err)
	ensureNewProposal(t, proposalCh, height, round)

	// Prevote our nil.
	ensurePrevote(t, voteCh, height, round)
	cs1.validatePrevote(ctx, t, round, vss[0], nil)

	// Add prevotes from the remainder of the validators for nil.
	cs1.signAddVotes(ctx, t, tmproto.PrevoteType, chainID, types.BlockID{}, vs2, vs3, vs4)

	// We should now be locked on the same block but prevote nil.
	ensurePrecommit(t, voteCh, height, round)
	cs1.validatePrecommit(ctx, t, round, lockRound, vss[0], nil, blockID.Hash)
}

// TestStateLock_POLDoesNotUnlock tests that a validator maintains its locked block
// despite receiving +2/3 nil prevotes and nil precommits from other validators.
// Tendermint used to 'unlock' its locked block when greater than 2/3 prevotes
// for a nil block were seen. This behavior has been removed and this test ensures
// that it has been completely removed.
func TestStateLock_POLDoesNotUnlock(t *testing.T) {
	config := configSetup(t)
	chainID := tmconfig.TestLoadGenesis(config).ChainID

	ctx := t.Context()
	/*
		All of the assertions in this test occur on the `cs1` validator.
		The test sends signed votes from the other validators to cs1 and
		cs1's state is then examined to verify that it now matches the expected
		state.
	*/

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config})
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	height, round := cs1.roundState.Height(), cs1.roundState.Round()
	round = cs1.findStartRoundForLocalLeaderPattern(ctx, t, height, round, []bool{true, false, false}, 128)
	incrementRoundTo(round, vss...)

	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
	timeoutWaitCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutWait)
	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
	lockCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryLock)
	addr := cs1.address(ctx)
	voteCh := cs1.subscribeToVoter(ctx, t, addr)

	/*
		Round 0:
		Create a block, B
		Send a prevote for B from each of the validators to `cs1`.
		Send a precommit for B from one of the validtors to `cs1`.

		This ensures that cs1 will lock on B in this round.
	*/

	// start round and wait for propose and prevote
	cs1.startTestRound(ctx, height, round)
	ensureNewRound(t, newRoundCh, height, round)

	ensureNewProposal(t, proposalCh, height, round)
	rs := cs1.GetRoundState()
	blockID := types.BlockID{
		Hash:          rs.ProposalBlock.Hash(),
		PartSetHeader: rs.ProposalBlockParts.Header(),
	}

	ensurePrevoteMatch(t, voteCh, height, round, blockID.Hash)

	cs1.signAddVotes(ctx, t, tmproto.PrevoteType, chainID, blockID, vs2, vs3, vs4)

	// the validator should have locked a block in this round.
	ensureLock(t, lockCh, height, round)

	ensurePrecommit(t, voteCh, height, round)
	// the proposed block should now be locked and our should be for this locked block.

	cs1.validatePrecommit(ctx, t, round, round, vss[0], blockID.Hash, blockID.Hash)

	// Add precommits from the other validators.
	// We only issue 1/2 Precommits for the block in this round.
	// This ensures that the validator being tested does not commit the block.
	// We do not want the validator to commit the block because we want the test
	// test to proceeds to the next consensus round.
	cs1.signAddVotes(ctx, t, tmproto.PrecommitType, chainID, types.BlockID{}, vs2, vs4)
	cs1.signAddVotes(ctx, t, tmproto.PrecommitType, chainID, blockID, vs3)

	// timeout to new round
	ensureNewTimeout(t, timeoutWaitCh, height, round)

	/*
		Round 1:
		Send a prevote for nil from >2/3 of the validators to `cs1`.
		Check that cs1 maintains its lock on B but precommits nil.
		Send a precommit for nil from >2/3 of the validators to `cs1`.
	*/
	lockRound := round
	round++
	incrementRound(vs2, vs3, vs4)
	leaderVS := cs1.leaderValidatorStubAtRound(ctx, t, vss, height, round)
	cs2 := newState(t, cs1.state, leaderVS, kvstore.NewProxy())
	prop, propBlock := cs2.decideProposal(ctx, t, leaderVS, leaderVS.Height, leaderVS.Round)
	propBlockParts, err := propBlock.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)
	require.NotEqual(t, propBlock.Hash(), blockID.Hash)
	ensureNewRound(t, newRoundCh, height, round)

	err = cs1.SetProposalAndBlock(ctx, prop, propBlock, propBlockParts, "")
	require.NoError(t, err)

	ensureNewProposal(t, proposalCh, height, round)

	// Prevote for nil since the proposed block does not match our locked block.
	ensurePrevoteMatch(t, voteCh, height, round, nil)

	// add >2/3 prevotes for nil from all other validators
	cs1.signAddVotes(ctx, t, tmproto.PrevoteType, chainID, types.BlockID{}, vs2, vs3, vs4)

	ensurePrecommit(t, voteCh, height, round)

	// verify that we haven't update our locked block since the first round
	cs1.validatePrecommit(ctx, t, round, lockRound, vss[0], nil, blockID.Hash)

	cs1.signAddVotes(ctx, t, tmproto.PrecommitType, chainID, types.BlockID{}, vs2, vs3, vs4)
	ensureNewTimeout(t, timeoutWaitCh, height, round)

	/*
		Round 2:
		The validator cs1 saw >2/3 precommits for nil in the previous round.
		Send the validator >2/3 prevotes for nil and ensure that it did not
		unlock its block at the end of the previous round.
	*/
	round++
	incrementRound(vs2, vs3, vs4)
	leaderVS = cs1.leaderValidatorStubAtRound(ctx, t, vss, height, round)
	cs3 := newState(t, cs1.state, leaderVS, kvstore.NewProxy())
	prop, propBlock = cs3.decideProposal(ctx, t, leaderVS, leaderVS.Height, leaderVS.Round)
	propBlockParts, err = propBlock.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)
	ensureNewRound(t, newRoundCh, height, round)

	err = cs1.SetProposalAndBlock(ctx, prop, propBlock, propBlockParts, "")
	require.NoError(t, err)

	ensureNewProposal(t, proposalCh, height, round)

	// Prevote for nil since the proposal does not match our locked block.
	ensurePrevote(t, voteCh, height, round)
	cs1.validatePrevote(ctx, t, round, vss[0], nil)

	cs1.signAddVotes(ctx, t, tmproto.PrevoteType, chainID, types.BlockID{}, vs2, vs3, vs4)

	ensurePrecommit(t, voteCh, height, round)

	// verify that we haven't update our locked block since the first round
	cs1.validatePrecommit(ctx, t, round, lockRound, vss[0], nil, blockID.Hash)
}

// TestStateLock_MissingProposalWhenPOLSeenDoesNotUnlock tests that observing
// a two thirds majority for a block does not cause a validator to upate its lock on the
// new block if a proposal was not seen for that block.
func TestStateLock_MissingProposalWhenPOLSeenDoesNotUpdateLock(t *testing.T) {
	config := configSetup(t)
	chainID := tmconfig.TestLoadGenesis(config).ChainID

	ctx := t.Context()

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config})
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	height, round := cs1.roundState.Height(), cs1.roundState.Round()
	round = cs1.findStartRoundForLocalLeaderPattern(ctx, t, height, round, []bool{true, false}, 64)
	incrementRoundTo(round, vss...)

	partSize := types.BlockPartSizeBytes

	timeoutWaitCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutWait)
	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)

	addr := cs1.address(ctx)
	voteCh := cs1.subscribeToVoter(ctx, t, addr)
	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
	/*
		Round 0:
		cs1 creates a proposal for block B.
		Send a prevote for B from each of the validators to cs1.
		Send a precommit for nil from all of the validators to cs1.

		This ensures that cs1 will lock on B in this round but not precommit it.
	*/
	cs1.startTestRound(ctx, height, round)

	ensureNewRound(t, newRoundCh, height, round)
	ensureNewProposal(t, proposalCh, height, round)
	rs := cs1.GetRoundState()
	firstBlockID := types.BlockID{
		Hash:          rs.ProposalBlock.Hash(),
		PartSetHeader: rs.ProposalBlockParts.Header(),
	}

	ensurePrevote(t, voteCh, height, round) // prevote

	cs1.signAddVotes(ctx, t, tmproto.PrevoteType, chainID, firstBlockID, vs2, vs3, vs4)

	ensurePrecommit(t, voteCh, height, round) // our precommit
	// the proposed block should now be locked and our precommit added
	cs1.validatePrecommit(ctx, t, round, round, vss[0], firstBlockID.Hash, firstBlockID.Hash)

	// add precommits from the rest
	cs1.signAddVotes(ctx, t, tmproto.PrecommitType, chainID, types.BlockID{}, vs2, vs3, vs4)

	// timeout to new round
	ensureNewTimeout(t, timeoutWaitCh, height, round)

	/*
		Round 1:
		Create a new block, D but do not send it to cs1.
		Send a prevote for D from each of the validators to cs1.

		Check that cs1 does not update its locked block to this missed block D.
	*/
	lockRound := round
	round++
	incrementRound(vs2, vs3, vs4)
	leaderVS := cs1.leaderValidatorStubAtRound(ctx, t, vss, height, round)
	cs2 := newState(t, cs1.state, leaderVS, kvstore.NewProxy())
	prop, propBlock := cs2.decideProposal(ctx, t, leaderVS, leaderVS.Height, leaderVS.Round)
	require.NotNil(t, propBlock, "failed to create proposal block")
	require.NotNil(t, prop, "failed to create proposal")
	partSet, err := propBlock.MakePartSet(partSize)
	require.NoError(t, err)
	secondBlockID := types.BlockID{
		Hash:          propBlock.Hash(),
		PartSetHeader: partSet.Header(),
	}
	require.NotEqual(t, secondBlockID.Hash, firstBlockID.Hash)

	ensureNewRound(t, newRoundCh, height, round)

	// prevote for nil since the proposal was not seen.
	ensurePrevoteMatch(t, voteCh, height, round, nil)

	// now lets add prevotes from everyone else for the new block
	cs1.signAddVotes(ctx, t, tmproto.PrevoteType, chainID, secondBlockID, vs2, vs3, vs4)

	ensurePrecommit(t, voteCh, height, round)
	cs1.validatePrecommit(ctx, t, round, lockRound, vss[0], nil, firstBlockID.Hash)
}

// TestStateLock_DoesNotLockOnOldProposal tests that observing
// a two thirds majority for a block does not cause a validator to lock on the
// block if a proposal was not seen for that block in the current round, but
// was seen in a previous round.
func TestStateLock_DoesNotLockOnOldProposal(t *testing.T) {
	ctx := t.Context()
	config := configSetup(t)
	chainID := tmconfig.TestLoadGenesis(config).ChainID

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config})
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	height, round := cs1.roundState.Height(), cs1.roundState.Round()
	round = cs1.findStartRoundForLocalLeaderPattern(ctx, t, height, round, []bool{true, false}, 64)
	incrementRoundTo(round, vss...)

	timeoutWaitCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutWait)
	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
	addr := cs1.address(ctx)
	voteCh := cs1.subscribeToVoter(ctx, t, addr)
	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
	/*
		Round 0:
		cs1 creates a proposal for block B.
		Send a prevote for nil from each of the validators to cs1.
		Send a precommit for nil from all of the validators to cs1.

		This ensures that cs1 will not lock on B.
	*/
	cs1.startTestRound(ctx, height, round)

	ensureNewRound(t, newRoundCh, height, round)
	ensureNewProposal(t, proposalCh, height, round)
	rs := cs1.GetRoundState()
	firstBlockID := types.BlockID{
		Hash:          rs.ProposalBlock.Hash(),
		PartSetHeader: rs.ProposalBlockParts.Header(),
	}

	ensurePrevote(t, voteCh, height, round)

	cs1.signAddVotes(ctx, t, tmproto.PrevoteType, chainID, types.BlockID{}, vs2, vs3, vs4)

	// The proposed block should not have been locked.
	ensurePrecommit(t, voteCh, height, round)
	cs1.validatePrecommit(ctx, t, round, -1, vss[0], nil, nil)

	cs1.signAddVotes(ctx, t, tmproto.PrecommitType, chainID, types.BlockID{}, vs2, vs3, vs4)

	incrementRound(vs2, vs3, vs4)

	// timeout to new round
	ensureNewTimeout(t, timeoutWaitCh, height, round)

	/*
		Round 1:
		No proposal new proposal is created.
		Send a prevote for B, the block from round 0, from each of the validators to cs1.
		Send a precommit for nil from all of the validators to cs1.
		cs1 saw a POL for the block it saw in round 0. We ensure that it does not
		lock on this block, since it did not see a proposal for it in this round.
	*/
	round++
	ensureNewRound(t, newRoundCh, height, round)

	ensurePrevote(t, voteCh, height, round)
	cs1.validatePrevote(ctx, t, round, vss[0], nil) // All validators prevote for the old block.

	// All validators prevote for the old block.
	cs1.signAddVotes(ctx, t, tmproto.PrevoteType, chainID, firstBlockID, vs2, vs3, vs4)

	// Make sure that cs1 did not lock on the block since it did not receive a proposal for it.
	ensurePrecommit(t, voteCh, height, round)
	cs1.validatePrecommit(ctx, t, round, -1, vss[0], nil, nil)
}

// 4 vals
// a polka at round 1 but we miss it
// then a polka at round 2 that we lock on
// then we see the polka from round 1 but shouldn't unlock
func TestStateLock_POLSafety1(t *testing.T) {
	config := configSetup(t)
	chainID := tmconfig.TestLoadGenesis(config).ChainID

	ctx := t.Context()

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config})
	// Deflake: SetProposalAndBlock in round 2 can race timeoutPropose under CI load.
	cs1.state.ConsensusParams.Timeout.Propose = time.Second
	cs1.state.ConsensusParams.Timeout.ProposeDelta = time.Nanosecond
	cs1.state.ConsensusParams.Timeout.Commit = 50 * time.Millisecond
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	height, round := cs1.roundState.Height(), cs1.roundState.Round()
	round = cs1.findStartRoundForLocalLeaderPattern(ctx, t, height, round, []bool{true, false, false}, 128)
	incrementRoundTo(round, vss...)

	partSize := types.BlockPartSizeBytes

	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
	timeoutProposeCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutPropose)
	timeoutWaitCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutWait)
	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
	addr := cs1.address(ctx)
	voteCh := cs1.subscribeToVoter(ctx, t, addr)

	// start round and wait for propose and prevote
	cs1.startTestRound(ctx, cs1.roundState.Height(), round)
	ensureNewRound(t, newRoundCh, height, round)

	ensureNewProposal(t, proposalCh, height, round)
	rs := cs1.GetRoundState()
	propBlock := rs.ProposalBlock

	ensurePrevoteMatch(t, voteCh, height, round, propBlock.Hash())
	partSet, err := propBlock.MakePartSet(partSize)
	require.NoError(t, err)
	blockID := types.BlockID{Hash: propBlock.Hash(), PartSetHeader: partSet.Header()}
	// Pre-build the next-round proposal before cs1 transitions rounds to avoid
	// burning the propose timeout budget under CI load.
	nextRound := round + 1
	leaderVS := cs1.leaderValidatorStubAtRound(ctx, t, vss, height, nextRound)
	cs2 := newState(t, cs1.state, leaderVS, kvstore.NewProxy())
	prop, propBlock := cs2.decideProposal(ctx, t, leaderVS, leaderVS.Height, nextRound)
	propBlockParts, err := propBlock.MakePartSet(partSize)
	require.NoError(t, err)
	r2BlockID := types.BlockID{
		Hash:          propBlock.Hash(),
		PartSetHeader: propBlockParts.Header(),
	}
	// the others sign a polka but we don't see it
	prevotes := signVotes(ctx, t, tmproto.PrevoteType, chainID,
		blockID,
		vs2, vs3, vs4)

	// we do see them precommit nil
	cs1.signAddVotes(ctx, t, tmproto.PrecommitType, chainID, types.BlockID{}, vs2, vs3, vs4)

	// cs1 precommit nil
	ensurePrecommit(t, voteCh, height, round)
	ensureNewTimeout(t, timeoutWaitCh, height, round)

	incrementRound(vs2, vs3, vs4)
	round++ // moving to the next round
	require.Equal(t, nextRound, round)

	ensureNewRound(t, newRoundCh, height, round)

	//XXX: this isnt guaranteed to get there before the timeoutPropose ...
	err = cs1.SetProposalAndBlock(ctx, prop, propBlock, propBlockParts, "some peer")
	require.NoError(t, err)
	/*Round2
	// we timeout and prevote our lock
	// a polka happened but we didn't see it!
	*/

	ensureNewProposal(t, proposalCh, height, round)

	rs = cs1.GetRoundState()

	require.Nil(t, rs.LockedBlock, "we should not be locked!")

	// go to prevote, prevote for proposal block
	ensurePrevoteMatch(t, voteCh, height, round, r2BlockID.Hash)

	// now we see the others prevote for it, so we should lock on it
	cs1.signAddVotes(ctx, t, tmproto.PrevoteType, chainID, r2BlockID, vs2, vs3, vs4)

	ensurePrecommit(t, voteCh, height, round)
	// we should have precommitted
	cs1.validatePrecommit(ctx, t, round, round, vss[0], r2BlockID.Hash, r2BlockID.Hash)

	cs1.signAddVotes(ctx, t, tmproto.PrecommitType, chainID, types.BlockID{}, vs2, vs3, vs4)

	ensureNewTimeout(t, timeoutWaitCh, height, round)

	incrementRound(vs2, vs3, vs4)
	round++ // moving to the next round

	ensureNewRound(t, newRoundCh, height, round)

	/*Round3
	we see the polka from round 1 but we shouldn't unlock!
	*/

	// timeout of propose
	ensureNewTimeout(t, timeoutProposeCh, height, round)

	// finish prevote
	ensurePrevoteMatch(t, voteCh, height, round, nil)

	newStepCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRoundStep)

	// before prevotes from the previous round are added
	// add prevotes from the earlier round
	cs1.addVotes(prevotes...)

	ensureNoNewRoundStep(t, newStepCh)
}

// 4 vals.
// polka P0 at R0, P1 at R1, and P2 at R2,
// we lock on P0 at R0, don't see P1, and unlock using P2 at R2
// then we should make sure we don't lock using P1

// What we want:
// dont see P0, lock on P1 at R1, dont unlock using P0 at R2
func TestStateLock_POLSafety2(t *testing.T) {
	config := configSetup(t)
	chainID := tmconfig.TestLoadGenesis(config).ChainID
	ctx := t.Context()

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config})
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	height, round := cs1.roundState.Height(), cs1.roundState.Round()
	round = cs1.findStartRoundForLocalLeaderPattern(ctx, t, height, round, []bool{false, false, false}, 128)
	incrementRoundTo(round, vss...)

	partSize := types.BlockPartSizeBytes

	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
	timeoutWaitCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutWait)
	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
	addr := cs1.address(ctx)
	voteCh := cs1.subscribeToVoter(ctx, t, addr)

	// the block for R0: gets polkad but we miss it
	baseRound := round
	leaderR0 := cs1.leaderValidatorStubAtRound(ctx, t, vss, height, round)
	csR0 := newState(t, cs1.state, leaderR0, kvstore.NewProxy())
	_, propBlock0 := csR0.decideProposal(ctx, t, leaderR0, height, round)
	propBlockHash0 := propBlock0.Hash()
	propBlockParts0, err := propBlock0.MakePartSet(partSize)
	require.NoError(t, err)
	propBlockID0 := types.BlockID{Hash: propBlockHash0, PartSetHeader: propBlockParts0.Header()}

	// the others sign a polka but we don't see it
	prevotes := signVotes(ctx, t, tmproto.PrevoteType, chainID, propBlockID0, vs2, vs3, vs4)

	// the block for round 1
	nextRound := round + 1
	leaderR1 := cs1.leaderValidatorStubAtRound(ctx, t, vss, height, nextRound)
	csR1 := newState(t, cs1.state, leaderR1, kvstore.NewProxy())
	prop1, propBlock1 := csR1.decideProposal(ctx, t, leaderR1, leaderR1.Height, nextRound)
	propBlockParts1, err := propBlock1.MakePartSet(partSize)
	require.NoError(t, err)
	propBlockID1 := types.BlockID{Hash: propBlock1.Hash(), PartSetHeader: propBlockParts1.Header()}

	incrementRound(vs2, vs3, vs4)

	round++ // moving to the next round

	// jump in at round 1
	cs1.startTestRound(ctx, height, round)
	ensureNewRound(t, newRoundCh, height, round)

	err = cs1.SetProposalAndBlock(ctx, prop1, propBlock1, propBlockParts1, "some peer")
	require.NoError(t, err)
	ensureNewProposal(t, proposalCh, height, round)

	ensurePrevoteMatch(t, voteCh, height, round, propBlockID1.Hash)

	cs1.signAddVotes(ctx, t, tmproto.PrevoteType, chainID, propBlockID1, vs2, vs3, vs4)

	ensurePrecommit(t, voteCh, height, round)
	// the proposed block should now be locked and our precommit added
	cs1.validatePrecommit(ctx, t, round, round, vss[0], propBlockID1.Hash, propBlockID1.Hash)

	// add precommits from the rest
	cs1.signAddVotes(ctx, t, tmproto.PrecommitType, chainID, types.BlockID{}, vs2, vs4)
	cs1.signAddVotes(ctx, t, tmproto.PrecommitType, chainID, propBlockID1, vs3)

	incrementRound(vs2, vs3, vs4)

	// timeout of precommit wait to new round
	ensureNewTimeout(t, timeoutWaitCh, height, round)

	round++ // moving to the next round

	// Add the old POL votes and wait for the state machine to enter the round
	// before deriving the expected proposer. In stateful leader election, the
	// proposer priority only becomes stable once the round transition is applied.
	cs1.addVotes(prevotes...)
	ensureNewRound(t, newRoundCh, height, round)

	// in round 2 we see the polkad block from round 0
	leaderR2 := cs1.leaderValidatorStubAtRound(ctx, t, vss, height, round)
	pubKey, err := leaderR2.PrivValidator.GetPubKey(ctx)
	require.NoError(t, err)
	newProp := types.NewProposal(height, round, baseRound, propBlockID0, propBlock0.Header.Time, propBlock0.GetTxHashes(), propBlock0.Header, propBlock0.LastCommit, propBlock0.Evidence, pubKey.Address())
	p := newProp.ToProto()
	err = leaderR2.SignProposal(ctx, chainID, p)
	require.NoError(t, err)

	newProp.Signature = utils.OrPanic1(crypto.SigFromBytes(p.Signature))

	err = cs1.SetProposalAndBlock(ctx, newProp, propBlock0, propBlockParts0, "some peer")
	require.NoError(t, err)

	/*Round2
	// now we see the polka from round 1, but we shouldnt unlock
	*/
	ensureNewProposal(t, proposalCh, height, round)

	ensurePrevote(t, voteCh, height, round)
	cs1.validatePrevote(ctx, t, round, vss[0], nil)
}

// TestState_PrevotePOLFromPreviousRound tests that a validator will prevote
// for a block if it is locked on a different block but saw a POL for the block
// it is not locked on in a previous round.
func TestState_PrevotePOLFromPreviousRound(t *testing.T) {
	ctx := t.Context()
	config := configSetup(t)
	chainID := tmconfig.TestLoadGenesis(config).ChainID

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config})
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	height, round := cs1.roundState.Height(), cs1.roundState.Round()
	round = cs1.findStartRoundForLocalLeaderPattern(ctx, t, height, round, []bool{true, false, false}, 128)
	incrementRoundTo(round, vss...)
	lockRound := round

	partSize := types.BlockPartSizeBytes

	timeoutWaitCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutWait)
	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
	addr := cs1.address(ctx)
	voteCh := cs1.subscribeToVoter(ctx, t, addr)
	lockCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryLock)
	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)

	/*
		Round 0:
		cs1 creates a proposal for block B.
		Send a prevote for B from each of the validators to cs1.
		Send a precommit for nil from all of the validators to cs1.

		This ensures that cs1 will lock on B in this round but not precommit it.
	*/

	cs1.startTestRound(ctx, height, round)

	ensureNewRound(t, newRoundCh, height, round)
	ensureNewProposal(t, proposalCh, height, round)
	rs := cs1.GetRoundState()
	r0BlockID := types.BlockID{
		Hash:          rs.ProposalBlock.Hash(),
		PartSetHeader: rs.ProposalBlockParts.Header(),
	}

	ensurePrevote(t, voteCh, height, round)

	cs1.signAddVotes(ctx, t, tmproto.PrevoteType, chainID, r0BlockID, vs2, vs3, vs4)

	// check that the validator generates a Lock event.
	ensureLock(t, lockCh, height, round)

	// the proposed block should now be locked and our precommit added.
	ensurePrecommit(t, voteCh, height, round)
	cs1.validatePrecommit(ctx, t, round, round, vss[0], r0BlockID.Hash, r0BlockID.Hash)

	// add precommits from the rest of the validators.
	cs1.signAddVotes(ctx, t, tmproto.PrecommitType, chainID, types.BlockID{}, vs2, vs3, vs4)

	// timeout to new round.
	ensureNewTimeout(t, timeoutWaitCh, height, round)

	/*
		Round 1:
		Create a block, D but do not send a proposal for it to cs1.
		Send a prevote for D from each of the validators to cs1 so that cs1 sees a POL.
		Send a precommit for nil from all of the validtors to cs1.

		cs1 has now seen greater than 2/3 of the voting power prevote D in this round
		but cs1 did not see the proposal for D in this round so it will not prevote or precommit it.
	*/

	incrementRound(vs2, vs3, vs4)
	round++
	leaderR1 := cs1.leaderValidatorStubAtRound(ctx, t, vss, height, round)
	// Generate a new proposal block.
	cs2 := newState(t, cs1.state, leaderR1, kvstore.NewProxy())
	cs2.roundState.SetValidRound(round)
	propR1, propBlockR1 := cs2.decideProposal(ctx, t, leaderR1, leaderR1.Height, round)

	assert.EqualValues(t, round, propR1.POLRound)

	propBlockR1Parts, err := propBlockR1.MakePartSet(partSize)
	require.NoError(t, err)
	r1BlockID := types.BlockID{
		Hash:          propBlockR1.Hash(),
		PartSetHeader: propBlockR1Parts.Header(),
	}
	require.NotEqual(t, r1BlockID.Hash, r0BlockID.Hash)

	ensureNewRound(t, newRoundCh, height, round)

	cs1.signAddVotes(ctx, t, tmproto.PrevoteType, chainID, r1BlockID, vs2, vs3, vs4)

	ensurePrevote(t, voteCh, height, round)
	cs1.validatePrevote(ctx, t, round, vss[0], nil)

	cs1.signAddVotes(ctx, t, tmproto.PrecommitType, chainID, types.BlockID{}, vs2, vs3, vs4)

	ensurePrecommit(t, voteCh, height, round)

	// timeout to new round.
	ensureNewTimeout(t, timeoutWaitCh, height, round)

	/*
		Create a new proposal for D, the same block from Round 1.
		cs1 already saw greater than 2/3 of the voting power on the network vote for
		D in a previous round, so it should prevote D once it receives a proposal for it.

		cs1 does not need to receive prevotes from other validators before the proposal
		in this round. It will still prevote the block.

		Send cs1 prevotes for nil and check that it still prevotes its locked block
		and not the block that it prevoted.
	*/
	incrementRound(vs2, vs3, vs4)
	round++
	leaderR2 := cs1.leaderValidatorStubAtRound(ctx, t, vss, height, round)
	pubKey, err := leaderR2.PrivValidator.GetPubKey(ctx)
	require.NoError(t, err)
	propR2 := types.NewProposal(height, round, round-1, r1BlockID, propBlockR1.Header.Time, propBlockR1.GetTxHashes(), propBlockR1.Header, propBlockR1.LastCommit, propBlockR1.Evidence, pubKey.Address())
	p := propR2.ToProto()
	err = leaderR2.SignProposal(ctx, cs1.state.ChainID, p)
	require.NoError(t, err)
	propR2.Signature = utils.OrPanic1(crypto.SigFromBytes(p.Signature))

	ensureNewRound(t, newRoundCh, height, round)

	// cs1 receives a proposal for D, the block that received a POL in round 1.
	err = cs1.SetProposalAndBlock(ctx, propR2, propBlockR1, propBlockR1Parts, "")
	require.NoError(t, err)

	ensureNewProposal(t, proposalCh, height, round)

	// We should now prevote this block, despite being locked on the block from
	// round 0.
	ensurePrevote(t, voteCh, height, round)
	cs1.validatePrevote(ctx, t, round, vss[0], r1BlockID.Hash)

	cs1.signAddVotes(ctx, t, tmproto.PrevoteType, chainID, types.BlockID{}, vs2, vs3, vs4)

	// cs1 did not receive a POL within this round, so it should remain locked
	// on the block from round 0.
	ensurePrecommit(t, voteCh, height, round)
	cs1.validatePrecommit(ctx, t, round, lockRound, vss[0], nil, r0BlockID.Hash)
}

// 4 vals.
// polka P0 at R0 for B0. We lock B0 on P0 at R0.

// What we want:
// P0 proposes B0 at R3.
func TestProposeValidBlock(t *testing.T) {
	config := configSetup(t)
	chainID := tmconfig.TestLoadGenesis(config).ChainID
	ctx := t.Context()

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config})
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	height, round := cs1.roundState.Height(), cs1.roundState.Round()
	round = cs1.findStartRoundForLocalLeaderPattern(ctx, t, height, round, []bool{true, false, false, false, true}, 128)
	incrementRoundTo(round, vs2, vs3, vs4)
	lockRound := round

	partSize := types.BlockPartSizeBytes

	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
	timeoutWaitCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutWait)
	timeoutProposeCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutPropose)
	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
	addr := cs1.address(ctx)
	voteCh := cs1.subscribeToVoter(ctx, t, addr)

	// start round and wait for propose and prevote
	cs1.startTestRound(ctx, cs1.roundState.Height(), round)
	ensureNewRound(t, newRoundCh, height, round)

	ensureNewProposal(t, proposalCh, height, round)
	rs := cs1.GetRoundState()
	propBlock := rs.ProposalBlock
	partSet, err := propBlock.MakePartSet(partSize)
	require.NoError(t, err)
	blockID := types.BlockID{
		Hash:          propBlock.Hash(),
		PartSetHeader: partSet.Header(),
	}

	ensurePrevoteMatch(t, voteCh, height, round, blockID.Hash)

	// the others sign a polka
	cs1.signAddVotes(ctx, t, tmproto.PrevoteType, chainID, blockID, vs2, vs3, vs4)

	ensurePrecommit(t, voteCh, height, round)
	// we should have precommitted the proposed block in this round.

	cs1.validatePrecommit(ctx, t, round, round, vss[0], blockID.Hash, blockID.Hash)

	cs1.signAddVotes(ctx, t, tmproto.PrecommitType, chainID, types.BlockID{}, vs2, vs3, vs4)

	ensureNewTimeout(t, timeoutWaitCh, height, round)

	incrementRound(vs2, vs3, vs4)
	round++ // moving to the next round

	ensureNewRound(t, newRoundCh, height, round)

	// timeout of propose
	ensureNewTimeout(t, timeoutProposeCh, height, round)

	// We did not see a valid proposal within this round, so prevote nil.
	ensurePrevoteMatch(t, voteCh, height, round, nil)

	cs1.signAddVotes(ctx, t, tmproto.PrecommitType, chainID, types.BlockID{}, vs2, vs3, vs4)

	ensurePrecommit(t, voteCh, height, round)
	// we should have precommitted nil during this round because we received
	// >2/3 precommits for nil from the other validators.
	cs1.validatePrecommit(ctx, t, round, lockRound, vss[0], nil, blockID.Hash)

	incrementRound(vs2, vs3, vs4)
	incrementRound(vs2, vs3, vs4)

	cs1.signAddVotes(ctx, t, tmproto.PrecommitType, chainID, types.BlockID{}, vs2, vs3, vs4)

	round += 2 // increment by multiple rounds

	ensureNewRound(t, newRoundCh, height, round)

	ensureNewTimeout(t, timeoutWaitCh, height, round)

	round++ // moving to the next round

	ensureNewRound(t, newRoundCh, height, round)

	ensureNewProposal(t, proposalCh, height, round)

	rs = cs1.GetRoundState()
	assert.True(t, bytes.Equal(rs.ProposalBlock.Hash(), blockID.Hash))
	assert.True(t, bytes.Equal(rs.ProposalBlock.Hash(), rs.ValidBlock.Hash()))
	assert.True(t, rs.Proposal.POLRound == rs.ValidRound)
	assert.True(t, bytes.Equal(rs.Proposal.BlockID.Hash, rs.ValidBlock.Hash()))
}

// What we want:
// P0 miss to lock B but set valid block to B after receiving delayed prevote.
func TestSetValidBlockOnDelayedPrevote(t *testing.T) {
	config := configSetup(t)
	chainID := tmconfig.TestLoadGenesis(config).ChainID
	ctx := t.Context()

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config})
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	height, round := cs1.roundState.Height(), cs1.roundState.Round()
	round = cs1.nextRoundForLocalLeader(ctx, t, height, round, len(vss)*4)
	incrementRoundTo(round, vss[1:]...)

	partSize := types.BlockPartSizeBytes

	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
	timeoutWaitCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutWait)
	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
	validBlockCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryValidBlock)
	addr := cs1.address(ctx)
	voteCh := cs1.subscribeToVoter(ctx, t, addr)

	cs1.startTestRound(ctx, cs1.roundState.Height(), round)
	ensureNewRound(t, newRoundCh, height, round)

	ensureNewProposal(t, proposalCh, height, round)
	rs := cs1.GetRoundState()
	propBlock := rs.ProposalBlock
	partSet, err := propBlock.MakePartSet(partSize)
	require.NoError(t, err)
	blockID := types.BlockID{
		Hash:          propBlock.Hash(),
		PartSetHeader: partSet.Header(),
	}

	ensurePrevoteMatch(t, voteCh, height, round, blockID.Hash)

	cs1.signAddVotes(ctx, t, tmproto.PrevoteType, chainID, blockID, vs2)
	cs1.signAddVotes(ctx, t, tmproto.PrevoteType, chainID, types.BlockID{}, vs3)

	ensureNewTimeout(t, timeoutWaitCh, height, round)
	ensurePrecommit(t, voteCh, height, round)
	cs1.validatePrecommit(ctx, t, round, -1, vss[0], nil, nil)

	rs = cs1.GetRoundState()
	assert.True(t, rs.ValidBlock == nil)
	assert.True(t, rs.ValidBlockParts == nil)
	assert.True(t, rs.ValidRound == -1)

	cs1.signAddVotes(ctx, t, tmproto.PrevoteType, chainID, blockID, vs4)
	ensureNewValidBlock(t, validBlockCh, height, round)

	rs = cs1.GetRoundState()
	assert.True(t, bytes.Equal(rs.ValidBlock.Hash(), blockID.Hash))
	assert.True(t, rs.ValidBlockParts.Header().Equals(blockID.PartSetHeader))
	assert.True(t, rs.ValidRound == round)
}

// What we want:
// P0 miss to lock B as Proposal Block is missing, but set valid block to B after
// receiving delayed Block Proposal.
func TestSetValidBlockOnDelayedProposal(t *testing.T) {
	config := configSetup(t)
	chainID := tmconfig.TestLoadGenesis(config).ChainID
	ctx := t.Context()

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config})
	height, round := cs1.roundState.Height(), cs1.roundState.Round()
	round = cs1.nextRoundForNonLocalLeader(ctx, t, height, round, len(vss)*4)
	incrementRoundTo(round, vss[1:]...)

	partSize := types.BlockPartSizeBytes

	timeoutWaitCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutWait)
	timeoutProposeCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutPropose)
	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
	validBlockCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryValidBlock)
	addr := cs1.address(ctx)
	voteCh := cs1.subscribeToVoter(ctx, t, addr)
	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)

	cs1.startTestRound(ctx, cs1.roundState.Height(), round)
	ensureNewRound(t, newRoundCh, height, round)
	ensureNewTimeout(t, timeoutProposeCh, height, round)
	ensurePrevoteMatch(t, voteCh, height, round, nil)

	leaderVS := cs1.leaderValidatorStubAtRound(ctx, t, vss, height, round)
	prop, propBlock := cs1.decideProposal(ctx, t, leaderVS, height, round)
	partSet, err := propBlock.MakePartSet(partSize)
	require.NoError(t, err)
	blockID := types.BlockID{
		Hash:          propBlock.Hash(),
		PartSetHeader: partSet.Header(),
	}

	cs1.signAddVotes(ctx, t, tmproto.PrevoteType, chainID, blockID, vss[1:]...)
	ensureNewValidBlock(t, validBlockCh, height, round)

	ensureNewTimeout(t, timeoutWaitCh, height, round)
	ensurePrecommit(t, voteCh, height, round)
	cs1.validatePrecommit(ctx, t, round, -1, vss[0], nil, nil)

	partSet, err = propBlock.MakePartSet(partSize)
	require.NoError(t, err)
	err = cs1.SetProposalAndBlock(ctx, prop, propBlock, partSet, "some peer")
	require.NoError(t, err)

	ensureNewProposal(t, proposalCh, height, round)
	time.Sleep(2 * time.Second)
	rs := cs1.GetRoundState()

	assert.True(t, bytes.Equal(rs.ValidBlock.Hash(), blockID.Hash))
	assert.True(t, rs.ValidBlockParts.Header().Equals(blockID.PartSetHeader))
	assert.True(t, rs.ValidRound == round)
}

func TestProcessProposalAccept(t *testing.T) {
	for _, testCase := range []struct {
		name               string
		accept             bool
		expectedNilPrevote bool
	}{
		{
			name:               "accepted block is prevoted",
			accept:             true,
			expectedNilPrevote: false,
		},
		{
			name:               "rejected block is not prevoted",
			accept:             false,
			expectedNilPrevote: true,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			config := configSetup(t)
			ctx := t.Context()

			m := abcimocks.NewApplication(t)
			status := abci.ResponseProcessProposal_REJECT
			if testCase.accept {
				status = abci.ResponseProcessProposal_ACCEPT
			}
			m.On("ProcessProposal", mock.Anything, mock.Anything).Return(&abci.ResponseProcessProposal{Status: status}, nil)
			cs1, vss := makeState(ctx, t, makeStateArgs{
				config:      config,
				application: proxy.New(m),
			})
			height, round := cs1.roundState.Height(), cs1.roundState.Round()
			round = cs1.nextRoundForLocalLeader(ctx, t, height, round, len(vss)*4)

			proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
			newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
			addr := cs1.address(ctx)
			voteCh := cs1.subscribeToVoter(ctx, t, addr)

			cs1.startTestRound(ctx, cs1.roundState.Height(), round)
			ensureNewRound(t, newRoundCh, height, round)
			ensureNewProposal(t, proposalCh, height, round)
			rs := cs1.GetRoundState()
			var prevoteHash tmbytes.HexBytes
			if !testCase.expectedNilPrevote {
				prevoteHash = rs.ProposalBlock.Hash()
			}
			ensurePrevoteMatch(t, voteCh, height, round, prevoteHash)
		})
	}
}

func TestFinalizeBlockCalled(t *testing.T) {
	for _, testCase := range []struct {
		name         string
		voteNil      bool
		expectCalled bool
	}{
		{
			name:         "finalize block called when block committed",
			voteNil:      false,
			expectCalled: true,
		},
		{
			name:         "not called when block not committed",
			voteNil:      true,
			expectCalled: false,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			config := configSetup(t)
			chainID := tmconfig.TestLoadGenesis(config).ChainID
			ctx := t.Context()

			m := abcimocks.NewApplication(t)
			m.On("ProcessProposal", mock.Anything, mock.Anything).Return(&abci.ResponseProcessProposal{
				Status: abci.ResponseProcessProposal_ACCEPT,
			}, nil)
			r := &abci.ResponseFinalizeBlock{AppHash: []byte("the_hash")}
			m.On("FinalizeBlock", mock.Anything, mock.Anything).Return(r, nil).Maybe()
			m.On("Commit", mock.Anything).Return(&abci.ResponseCommit{}, nil).Maybe()

			cs1, vss := makeState(ctx, t, makeStateArgs{
				config:      config,
				application: proxy.New(m),
			})
			height, round := cs1.roundState.Height(), cs1.roundState.Round()
			round = cs1.nextRoundForLocalLeader(ctx, t, height, round, len(vss)*4)
			incrementRoundTo(round, vss...)

			proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
			newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
			addr := cs1.address(ctx)
			voteCh := cs1.subscribeToVoter(ctx, t, addr)

			cs1.startTestRound(ctx, cs1.roundState.Height(), round)
			ensureNewRound(t, newRoundCh, height, round)
			ensureNewProposal(t, proposalCh, height, round)
			rs := cs1.GetRoundState()

			blockID := types.BlockID{}
			nextRound := round + 1
			nextHeight := height
			if !testCase.voteNil {
				nextRound = 0
				nextHeight = height + 1
				blockID = types.BlockID{
					Hash:          rs.ProposalBlock.Hash(),
					PartSetHeader: rs.ProposalBlockParts.Header(),
				}
			}

			cs1.signAddVotes(ctx, t, tmproto.PrevoteType, chainID, blockID, vss[1:]...)
			ensurePrevoteMatch(t, voteCh, height, round, rs.ProposalBlock.Hash())

			cs1.signAddVotes(ctx, t, tmproto.PrecommitType, chainID, blockID, vss[1:]...)
			ensurePrecommit(t, voteCh, height, round)

			ensureNewRound(t, newRoundCh, nextHeight, nextRound)
			m.AssertExpectations(t)

			if !testCase.expectCalled {
				m.AssertNotCalled(t, "FinalizeBlock", mock.Anything, mock.Anything)
			} else {
				m.AssertCalled(t, "FinalizeBlock", mock.Anything, mock.Anything)
			}
		})
	}
}

// 4 vals, 3 Prevotes for nil from the higher round.
// What we want:
// P0 waits for timeoutPropose in the next round before entering prevote
func TestWaitingTimeoutProposeOnNewRound(t *testing.T) {
	config := configSetup(t)
	chainID := tmconfig.TestLoadGenesis(config).ChainID
	ctx := t.Context()

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config})
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	height, round := cs1.roundState.Height(), cs1.roundState.Round()
	round = cs1.findStartRoundForLocalLeaderPattern(ctx, t, height, round, []bool{false, false}, 64)
	incrementRoundTo(round, vss...)

	timeoutWaitCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutPropose)
	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
	addr := cs1.address(ctx)
	voteCh := cs1.subscribeToVoter(ctx, t, addr)

	// start round
	cs1.startTestRound(ctx, height, round)
	ensureNewRound(t, newRoundCh, height, round)

	ensurePrevote(t, voteCh, height, round)
	ensureNewTimeout(t, timeoutWaitCh, height, round)

	incrementRound(vss[1:]...)
	cs1.signAddVotes(ctx, t, tmproto.PrevoteType, chainID, types.BlockID{}, vs2, vs3, vs4)

	round++ // moving to the next round
	ensureNewRound(t, newRoundCh, height, round)
	rs := cs1.GetRoundState()
	assert.Equal(t, true, rs.Step == cstypes.RoundStepPropose || rs.Step == cstypes.RoundStepNewRound)

	ensureNewTimeout(t, timeoutWaitCh, height, round)

	ensurePrevoteMatch(t, voteCh, height, round, nil)
}

// 4 vals, 3 Precommits for nil from the higher round.
// What we want:
// P0 jump to higher round, precommit and start precommit wait
func TestRoundSkipOnNilPolkaFromHigherRound(t *testing.T) {
	config := configSetup(t)
	chainID := tmconfig.TestLoadGenesis(config).ChainID
	ctx := t.Context()

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config})
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	height, round := cs1.roundState.Height(), cs1.roundState.Round()

	timeoutWaitCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutWait)
	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
	addr := cs1.address(ctx)
	voteCh := cs1.subscribeToVoter(ctx, t, addr)

	// start round
	cs1.startTestRound(ctx, height, round)
	ensureNewRound(t, newRoundCh, height, round)

	ensurePrevote(t, voteCh, height, round)

	incrementRound(vss[1:]...)
	cs1.signAddVotes(ctx, t, tmproto.PrecommitType, chainID, types.BlockID{}, vs2, vs3, vs4)

	round++ // moving to the next round
	ensureNewRound(t, newRoundCh, height, round)

	ensurePrecommit(t, voteCh, height, round)
	cs1.validatePrecommit(ctx, t, round, -1, vss[0], nil, nil)

	ensureNewTimeout(t, timeoutWaitCh, height, round)

	round++ // moving to the next round
	ensureNewRound(t, newRoundCh, height, round)
}

// 4 vals, 3 Prevotes for nil in the current round.
// What we want:
// P0 wait for timeoutPropose to expire before sending prevote.
func TestWaitTimeoutProposeOnNilPolkaForTheCurrentRound(t *testing.T) {
	config := configSetup(t)
	chainID := tmconfig.TestLoadGenesis(config).ChainID
	ctx := t.Context()

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config})
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	height, round := cs1.roundState.Height(), int32(1)

	timeoutProposeCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutPropose)
	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
	addr := cs1.address(ctx)
	voteCh := cs1.subscribeToVoter(ctx, t, addr)

	// start round in which PO is not proposer
	cs1.startTestRound(ctx, height, round)
	ensureNewRound(t, newRoundCh, height, round)

	incrementRound(vss[1:]...)
	cs1.signAddVotes(ctx, t, tmproto.PrevoteType, chainID, types.BlockID{}, vs2, vs3, vs4)

	ensureNewTimeout(t, timeoutProposeCh, height, round)

	ensurePrevoteMatch(t, voteCh, height, round, nil)
}

// What we want:
// P0 emit NewValidBlock event upon receiving 2/3+ Precommit for B but hasn't received block B yet
func TestEmitNewValidBlockEventOnCommitWithoutBlock(t *testing.T) {
	config := configSetup(t)
	chainID := tmconfig.TestLoadGenesis(config).ChainID
	ctx := t.Context()

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config})
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	height, round := cs1.roundState.Height(), int32(1)

	incrementRound(vs2, vs3, vs4)

	partSize := types.BlockPartSizeBytes

	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
	validBlockCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryValidBlock)

	_, propBlock := cs1.decideProposal(ctx, t, vs2, vs2.Height, vs2.Round)
	partSet, err := propBlock.MakePartSet(partSize)
	require.NoError(t, err)
	blockID := types.BlockID{
		Hash:          propBlock.Hash(),
		PartSetHeader: partSet.Header(),
	}

	// start round in which PO is not proposer
	cs1.startTestRound(ctx, height, round)
	ensureNewRound(t, newRoundCh, height, round)

	// vs2, vs3 and vs4 send precommit for propBlock
	cs1.signAddVotes(ctx, t, tmproto.PrecommitType, chainID, blockID, vs2, vs3, vs4)
	ensureNewValidBlock(t, validBlockCh, height, round)
}

// What we want:
// P0 receives 2/3+ Precommit for B for round 0, while being in round 1. It emits NewValidBlock event.
// After receiving block, it executes block and moves to the next height.
func TestCommitFromPreviousRound(t *testing.T) {
	config := configSetup(t)
	chainID := tmconfig.TestLoadGenesis(config).ChainID
	ctx := t.Context()

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config})
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]

	partSize := types.BlockPartSizeBytes

	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
	validBlockCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryValidBlock)
	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)

	prop, propBlock := cs1.decideProposal(ctx, t, vs2, vs2.Height, vs2.Round)
	partSet, err := propBlock.MakePartSet(partSize)
	require.NoError(t, err)
	blockID := types.BlockID{
		Hash:          propBlock.Hash(),
		PartSetHeader: partSet.Header(),
	}

	// start round in which P0 is not proposer
	height := cs1.roundState.Height()
	round := int32(1)
	cs1.startTestRound(ctx, height, round)
	ensureNewRound(t, newRoundCh, height, round)

	// vs2, vs3 and vs4 send precommit for propBlock for the previous round
	cs1.signAddVotes(ctx, t, tmproto.PrecommitType, chainID, blockID, vs2, vs3, vs4)

	ensureNewValidBlock(t, validBlockCh, height, round)
	partSet, err = propBlock.MakePartSet(partSize)
	require.NoError(t, err)
	require.NoError(t, cs1.SetProposalAndBlock(ctx, prop, propBlock, partSet, "some peer"))
	ensureNewProposal(t, proposalCh, height, round)
	ensureNewRound(t, newRoundCh, height+1, 0)
}

// 2 vals precommit votes for a block but node times out waiting for the third. Move to next round
// and third precommit arrives which leads to the commit of that header and the correct
// start of the next round
func TestStartNextHeightCorrectlyAfterTimeout(t *testing.T) {
	config := configSetup(t)
	chainID := tmconfig.TestLoadGenesis(config).ChainID
	ctx := t.Context()

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config})
	cs1.state.ConsensusParams.Timeout.BypassCommitTimeout = false

	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	height, round := cs1.roundState.Height(), cs1.roundState.Round()
	round = cs1.nextRoundForLocalLeader(ctx, t, height, round, len(vss)*4)
	incrementRoundTo(round, vss...)

	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
	timeoutProposeCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutPropose)
	precommitTimeoutCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutWait)

	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
	newBlockHeader := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewBlockHeader)
	addr := cs1.address(ctx)
	voteCh := cs1.subscribeToVoter(ctx, t, addr)

	// start round and wait for propose and prevote
	cs1.startTestRound(ctx, height, round)
	ensureNewRound(t, newRoundCh, height, round)

	ensureNewProposal(t, proposalCh, height, round)
	rs := cs1.GetRoundState()
	blockID := types.BlockID{
		Hash:          rs.ProposalBlock.Hash(),
		PartSetHeader: rs.ProposalBlockParts.Header(),
	}

	ensurePrevoteMatch(t, voteCh, height, round, blockID.Hash)

	cs1.signAddVotes(ctx, t, tmproto.PrevoteType, chainID, blockID, vs2, vs3, vs4)

	ensurePrecommit(t, voteCh, height, round)
	// the proposed block should now be locked and our precommit added
	cs1.validatePrecommit(ctx, t, round, round, vss[0], blockID.Hash, blockID.Hash)

	// add precommits
	cs1.signAddVotes(ctx, t, tmproto.PrecommitType, chainID, types.BlockID{}, vs2)
	cs1.signAddVotes(ctx, t, tmproto.PrecommitType, chainID, blockID, vs3)

	// wait till timeout occurs
	ensureNewTimeout(t, precommitTimeoutCh, height, round)

	ensureNewRound(t, newRoundCh, height, round+1)

	// majority is now reached
	cs1.signAddVotes(ctx, t, tmproto.PrecommitType, chainID, blockID, vs4)

	ensureNewBlockHeader(t, newBlockHeader, height, blockID.Hash)

	_, err := cs1.txMempool.CheckTx(ctx, types.Tx("test-key=test-value"))
	require.NoError(t, err, "failed to seed the mempool with a transaction")

	ensureNewTimeout(t, timeoutProposeCh, height+1, 0)
	ensureNewRound(t, newRoundCh, height+1, 0)

	rs = cs1.GetRoundState()
	assert.False(
		t,
		rs.TriggeredTimeoutPrecommit,
		"triggeredTimeoutPrecommit should be false at the beginning of each round")
}

func TestResetTimeoutPrecommitUponNewHeight(t *testing.T) {
	config := configSetup(t)
	chainID := tmconfig.TestLoadGenesis(config).ChainID
	ctx := t.Context()

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config})
	cs1.state.ConsensusParams.Timeout.BypassCommitTimeout = false

	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	height, round := cs1.roundState.Height(), cs1.roundState.Round()
	round = cs1.nextRoundForLocalLeader(ctx, t, height, round, len(vss)*4)
	incrementRoundTo(round, vss...)

	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)

	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
	newBlockHeader := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewBlockHeader)
	addr := cs1.address(ctx)
	voteCh := cs1.subscribeToVoter(ctx, t, addr)

	// start round and wait for propose and prevote
	cs1.startTestRound(ctx, height, round)
	ensureNewRound(t, newRoundCh, height, round)

	ensureNewProposal(t, proposalCh, height, round)
	rs := cs1.GetRoundState()
	blockID := types.BlockID{
		Hash:          rs.ProposalBlock.Hash(),
		PartSetHeader: rs.ProposalBlockParts.Header(),
	}

	ensurePrevoteMatch(t, voteCh, height, round, blockID.Hash)

	cs1.signAddVotes(ctx, t, tmproto.PrevoteType, chainID, blockID, vs2, vs3, vs4)

	ensurePrecommit(t, voteCh, height, round)
	cs1.validatePrecommit(ctx, t, round, round, vss[0], blockID.Hash, blockID.Hash)

	// add precommits
	cs1.signAddVotes(ctx, t, tmproto.PrecommitType, chainID, types.BlockID{}, vs2)
	cs1.signAddVotes(ctx, t, tmproto.PrecommitType, chainID, blockID, vs3)
	cs1.signAddVotes(ctx, t, tmproto.PrecommitType, chainID, blockID, vs4)

	ensureNewBlockHeader(t, newBlockHeader, height, blockID.Hash)
	ensureNewRound(t, newRoundCh, height+1, 0)
	leaderVS := cs1.leaderValidatorStubAtRound(ctx, t, vss, height+1, 0)
	prop, propBlock := cs1.decideProposal(ctx, t, leaderVS, height+1, 0)
	propBlockParts, err := propBlock.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)

	require.NoError(t, cs1.SetProposalAndBlock(ctx, prop, propBlock, propBlockParts, "some peer"))
	ensureNewProposal(t, proposalCh, height+1, 0)

	rs = cs1.GetRoundState()
	assert.False(
		t,
		rs.TriggeredTimeoutPrecommit,
		"triggeredTimeoutPrecommit should be false at the beginning of each height")
}

//------------------------------------------------------------------------------------------
// CatchupSuite

//------------------------------------------------------------------------------------------
// HaltSuite

// 4 vals.
// we receive a final precommit after going into next round, but others might have gone to commit already!
func TestStateHalt1(t *testing.T) {
	config := configSetup(t)
	chainID := tmconfig.TestLoadGenesis(config).ChainID
	ctx := t.Context()

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config})
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]
	height, round := cs1.roundState.Height(), cs1.roundState.Round()
	round = cs1.findStartRoundForLocalLeaderPattern(ctx, t, height, round, []bool{true, false}, 64)
	incrementRoundTo(round, vss...)
	partSize := types.BlockPartSizeBytes

	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
	timeoutWaitCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryTimeoutWait)
	newRoundCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewRound)
	newBlockCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryNewBlock)
	addr := cs1.address(ctx)
	voteCh := cs1.subscribeToVoter(ctx, t, addr)

	// start round and wait for propose and prevote
	cs1.startTestRound(ctx, height, round)
	ensureNewRound(t, newRoundCh, height, round)

	ensureNewProposal(t, proposalCh, height, round)
	rs := cs1.GetRoundState()
	propBlock := rs.ProposalBlock
	partSet, err := propBlock.MakePartSet(partSize)
	require.NoError(t, err)
	blockID := types.BlockID{
		Hash:          propBlock.Hash(),
		PartSetHeader: partSet.Header(),
	}

	ensurePrevote(t, voteCh, height, round)

	cs1.signAddVotes(ctx, t, tmproto.PrevoteType, chainID, blockID, vs2, vs3, vs4)

	ensurePrecommit(t, voteCh, height, round)
	// the proposed block should now be locked and our precommit added
	cs1.validatePrecommit(ctx, t, round, round, vss[0], propBlock.Hash(), propBlock.Hash())

	// add precommits from the rest
	cs1.signAddVotes(ctx, t, tmproto.PrecommitType, chainID, types.BlockID{}, vs2) // didnt receive proposal
	cs1.signAddVotes(ctx, t, tmproto.PrecommitType, chainID, blockID, vs3)
	// we receive this later, but vs3 might receive it earlier and with ours will go to commit!
	precommit4 := signVote(ctx, t, vs4, tmproto.PrecommitType, chainID, blockID)

	incrementRound(vs2, vs3, vs4)

	// timeout to new round
	ensureNewTimeout(t, timeoutWaitCh, height, round)

	round++ // moving to the next round

	ensureNewRound(t, newRoundCh, height, round)

	/*Round2
	// we timeout and prevote
	// a polka happened but we didn't see it!
	*/

	// prevote for nil since we did not receive a proposal in this round.
	ensurePrevoteMatch(t, voteCh, height, round, rs.LockedBlock.Hash())

	// now we receive the precommit from the previous round
	cs1.addVotes(precommit4)

	// receiving that precommit should take us straight to commit
	ensureNewBlock(t, newBlockCh, height)

	ensureNewRound(t, newRoundCh, height+1, 0)
}

func TestStateOutputsBlockPartsStats(t *testing.T) {
	config := configSetup(t)
	ctx := t.Context()

	// create dummy peer
	cs, _ := makeState(ctx, t, makeStateArgs{config: config, validators: 1})
	peerID, err := types.NewNodeID("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
	require.NoError(t, err)

	// 1) new block part
	parts := types.NewPartSetFromData(tmrand.Bytes(100), 10)
	msg := &BlockPartMessage{
		Height: 1,
		Round:  0,
		Part:   parts.GetPart(0),
	}

	cs.roundState.SetProposalBlockParts(types.NewPartSetFromHeader(parts.Header()))
	cs.handleMsg(ctx, msgInfo{msg, peerID, tmtime.Now()}, false)

	// sending the same part from different peer
	cs.handleMsg(ctx, msgInfo{msg, "peer2", tmtime.Now()}, false)

	// sending the part with the same height, but different round
	msg.Round = 1
	cs.handleMsg(ctx, msgInfo{msg, peerID, tmtime.Now()}, false)

	// sending the part from the smaller height
	msg.Height = 0
	cs.handleMsg(ctx, msgInfo{msg, peerID, tmtime.Now()}, false)

	// sending the part from the bigger height
	msg.Height = 3
	cs.handleMsg(ctx, msgInfo{msg, peerID, tmtime.Now()}, false)
}

func TestGossipTransactionKeyOnlyConfig(t *testing.T) {
	config := configSetup(t)
	chainID := tmconfig.TestLoadGenesis(config).ChainID
	ctx := t.Context()

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config, validators: 2})
	vs2 := vss[1]
	cs1.config.GossipTransactionKeyOnly = true
	propBlock, err := cs1.createProposalBlock(ctx)
	require.NoError(t, err)
	height, round := cs1.roundState.Height(), cs1.roundState.Round()

	// make the second validator the proposer by incrementing the round
	round++
	incrementRound(vss[1:]...)
	propBlockParts, err := propBlock.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)
	blockID := types.BlockID{Hash: propBlock.Hash(), PartSetHeader: propBlockParts.Header()}
	pubKey, err := vss[1].PrivValidator.GetPubKey(ctx)
	require.NoError(t, err)
	proposal := *types.NewProposal(height, round, -1, blockID, propBlock.Time, propBlock.GetTxHashes(), propBlock.Header, propBlock.LastCommit, propBlock.Evidence, pubKey.Address())
	p := proposal.ToProto()
	err = vs2.SignProposal(ctx, chainID, p)
	require.NoError(t, err)
	proposal.Signature = utils.OrPanic1(crypto.SigFromBytes(p.Signature))

	proposalMsg := ProposalMessage{&proposal}
	peerID, err := types.NewNodeID("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
	require.NoError(t, err)
	cs1.startTestRound(ctx, height, round)
	cs1.handleMsg(ctx, msgInfo{&proposalMsg, peerID, time.Now()}, false)
	rs := cs1.GetRoundState()
	// Proposal, ProposalBlock and ProposalBlockParts sohuld be set since gossip-tx-key is true
	if rs.Proposal == nil {
		t.Error("rs.Proposal should be set")
	}
	if rs.ProposalBlock == nil {
		t.Error("rs.ProposalBlock should be set")
	}
	if rs.ProposalBlockParts.Total() == 0 {
		t.Error("rs.ProposalBlockParts should be set")
	}
}

func TestProposalBlockIsNotRecreatedAfterCommitMismatch(t *testing.T) {
	config := configSetup(t)
	chainID := tmconfig.TestLoadGenesis(config).ChainID
	ctx := t.Context()

	cs, vss := makeState(ctx, t, makeStateArgs{config: config})
	cs.config.GossipTransactionKeyOnly = true

	height, round := cs.roundState.Height(), cs.roundState.Round()
	round++
	incrementRound(vss[1:]...)
	cs.startTestRound(ctx, height, round)

	proposal, _ := cs.decideProposal(ctx, t, vss[1], height, round)
	peerID, err := types.NewNodeID("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
	require.NoError(t, err)

	cs.handleMsg(ctx, msgInfo{&ProposalMessage{proposal}, peerID, tmtime.Now()}, false)
	rs := cs.GetRoundState()
	require.NotNil(t, rs.ProposalBlock, "expected proposal block to be created from tx keys")
	originalPartSetHeader := rs.ProposalBlockParts.Header()

	wrongParts := types.NewPartSetFromData(tmrand.Bytes(256), types.BlockPartSizeBytes)
	wrongBlockID := types.BlockID{
		Hash:          tmrand.Bytes(crypto.HashSize),
		PartSetHeader: wrongParts.Header(),
	}

	for _, vs := range vss[1:] {
		vs.Height = height
		vs.Round = round
		precommit := signVote(ctx, t, vs, tmproto.PrecommitType, chainID, wrongBlockID)
		cs.handleMsg(ctx, msgInfo{&VoteMessage{precommit}, peerID, tmtime.Now()}, false)
	}

	rs = cs.GetRoundState()
	require.Nil(t, rs.ProposalBlock, "proposal block should be cleared when commit cert mismatches")
	require.Equal(t, wrongBlockID.PartSetHeader, rs.ProposalBlockParts.Header(), "part set header should match commit certificate")

	cs.handleMsg(ctx, msgInfo{&ProposalMessage{proposal}, peerID, tmtime.Now()}, false)

	rs = cs.GetRoundState()
	require.Nil(t, rs.ProposalBlock, "proposal block must stay nil until matching commit block parts arrive")
	require.Equal(t, wrongBlockID.PartSetHeader, rs.ProposalBlockParts.Header(), "part set header should keep pointing to commit certificate despite duplicate proposals")
	require.NotEqual(t, originalPartSetHeader, rs.ProposalBlockParts.Header(), "should not revert back to mismatching proposal block parts")
}

// nonLocalValidatorStubs returns the stubs of vss that do not sign for cs.
func (cs *testState) nonLocalValidatorStubs(ctx context.Context, t *testing.T, vss []*validatorStub) []*validatorStub {
	t.Helper()
	localAddr := cs.address(ctx)
	var others []*validatorStub
	for _, vs := range vss {
		pubKey, err := vs.GetPubKey(ctx)
		require.NoError(t, err)
		if !bytes.Equal(pubKey.Address(), localAddr) {
			others = append(others, vs)
		}
	}
	return others
}

func TestIgnoredProposalInCommitStepDoesNotCompleteStoredProposal(t *testing.T) {
	ctx := t.Context()
	config := configSetup(t)
	chainID := tmconfig.TestLoadGenesis(config).ChainID

	cs, vss := makeState(ctx, t, makeStateArgs{config: config, nonLeaderLocal: true})
	cs.config.GossipTransactionKeyOnly = true
	height, round := cs.roundState.Height(), cs.roundState.Round()
	tx := types.Tx("ignored-proposal-tx")
	_, err := cs.txMempool.CheckTx(ctx, tx)
	require.NoError(t, err)
	leader := cs.leaderValidatorStubAtRound(ctx, t, vss, height, round)
	proposal, _ := cs.decideProposal(ctx, t, leader, height, round)
	cs.txMempool.Flush()
	cs.startTestRound(ctx, height, round)
	peerID, err := types.NewNodeID("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
	require.NoError(t, err)

	// The node stores the proposal but cannot rebuild its block without the tx.
	cs.handleMsg(ctx, msgInfo{&ProposalMessage{proposal}, peerID, tmtime.Now()}, false)
	// The other validators precommit the block, so the node enters the commit step.
	for _, precommit := range signVotes(ctx, t, tmproto.PrecommitType, chainID, proposal.BlockID, cs.nonLocalValidatorStubs(ctx, t, vss)...) {
		cs.handleMsg(ctx, msgInfo{&VoteMessage{precommit}, peerID, tmtime.Now()}, false)
	}
	// The missing tx arrives after the node entered the commit step.
	_, err = cs.txMempool.CheckTx(ctx, tx)
	require.NoError(t, err)

	ignored := *proposal
	ignored.Height = height + 1
	cs.handleMsg(ctx, msgInfo{&ProposalMessage{&ignored}, peerID, tmtime.Now()}, false)

	rs := cs.GetRoundState()
	// The ignored proposal completes nothing, so the node still waits in the commit step at its height.
	require.Equal(t, height, rs.Height)
	require.Equal(t, cstypes.RoundStepCommit, rs.Step)
	// The ignored proposal starts no rebuild of the stored proposal block.
	require.Nil(t, rs.ProposalBlock)
}

func TestInstalledProposalInCommitStepFinalizesBlock(t *testing.T) {
	ctx := t.Context()
	config := configSetup(t)
	chainID := tmconfig.TestLoadGenesis(config).ChainID

	cs, vss := makeState(ctx, t, makeStateArgs{config: config, nonLeaderLocal: true})
	cs.config.GossipTransactionKeyOnly = true
	height, round := cs.roundState.Height(), cs.roundState.Round()
	_, err := cs.txMempool.CheckTx(ctx, types.Tx("installed-proposal-tx"))
	require.NoError(t, err)
	leader := cs.leaderValidatorStubAtRound(ctx, t, vss, height, round)
	proposal, _ := cs.decideProposal(ctx, t, leader, height, round)
	cs.startTestRound(ctx, height, round)
	peerID, err := types.NewNodeID("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
	require.NoError(t, err)

	// The other validators precommit the block before the node has the proposal, so the node enters the commit step.
	for _, precommit := range signVotes(ctx, t, tmproto.PrecommitType, chainID, proposal.BlockID, cs.nonLocalValidatorStubs(ctx, t, vss)...) {
		cs.handleMsg(ctx, msgInfo{&VoteMessage{precommit}, peerID, tmtime.Now()}, false)
	}
	// Rejects a guard that never reports an install, which no ignored-proposal test can detect.
	cs.handleMsg(ctx, msgInfo{&ProposalMessage{proposal}, peerID, tmtime.Now()}, false)

	require.Equal(t, height+1, cs.GetRoundState().Height)
}

func TestProposalMismatchingCommitCertificateInCommitStepIsIgnored(t *testing.T) {
	ctx := t.Context()
	config := configSetup(t)
	chainID := tmconfig.TestLoadGenesis(config).ChainID

	cs, vss := makeState(ctx, t, makeStateArgs{config: config, nonLeaderLocal: true})
	height, round := cs.roundState.Height(), cs.roundState.Round()
	leader := cs.leaderValidatorStubAtRound(ctx, t, vss, height, round)
	proposal, _ := cs.decideProposal(ctx, t, leader, height, round)
	cs.startTestRound(ctx, height, round)
	peerID, err := types.NewNodeID("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
	require.NoError(t, err)
	committed := types.BlockID{
		Hash:          tmrand.Bytes(crypto.HashSize),
		PartSetHeader: types.NewPartSetFromData(tmrand.Bytes(256), types.BlockPartSizeBytes).Header(),
	}

	// The other validators precommit another block before the node has the proposal, so the node enters the commit step.
	for _, precommit := range signVotes(ctx, t, tmproto.PrecommitType, chainID, committed, cs.nonLocalValidatorStubs(ctx, t, vss)...) {
		cs.handleMsg(ctx, msgInfo{&VoteMessage{precommit}, peerID, tmtime.Now()}, false)
	}
	cs.handleMsg(ctx, msgInfo{&ProposalMessage{proposal}, peerID, tmtime.Now()}, false)

	rs := cs.GetRoundState()
	// The node does not store a proposal for a block other than the committed one.
	require.Nil(t, rs.Proposal)
	// The node still waits in the commit step for the parts of the committed block.
	require.Equal(t, height, rs.Height)
	require.Equal(t, cstypes.RoundStepCommit, rs.Step)
	require.Equal(t, committed.PartSetHeader, rs.ProposalBlockParts.Header())
}

func TestSetProposal_InvalidProposer(t *testing.T) {
	ctx := t.Context()
	config := configSetup(t)
	chainID := tmconfig.TestLoadGenesis(config).ChainID

	cs, vss := makeState(ctx, t, makeStateArgs{config: config, nonLeaderLocal: true})
	height, round := cs.roundState.Height(), cs.roundState.Round()

	want := cs.GetRoundState().Leader()
	var proposer *validatorStub
	var badProposer *validatorStub
	for _, vs := range vss {
		got, err := vs.GetPubKey(ctx)
		require.NoError(t, err)
		if want == got {
			proposer = vs
			continue
		}
		if badProposer == nil {
			badProposer = vs
		}
	}
	require.NotNil(t, proposer)
	require.NotNil(t, badProposer)

	proposal, _ := cs.decideProposal(ctx, t, proposer, height, round)

	badPubKey, err := badProposer.GetPubKey(ctx)
	require.NoError(t, err)
	proposal.ProposerAddress = badPubKey.Address()

	p := proposal.ToProto()
	require.NoError(t, proposer.SignProposal(ctx, chainID, p))
	proposal.Signature = utils.OrPanic1(crypto.SigFromBytes(p.Signature))
	installed, err := cs.setProposal(proposal, tmtime.Now())
	require.ErrorIs(t, err, ErrInvalidProposer)
	require.False(t, installed)
	require.Nil(t, cs.roundState.Proposal())
}

func TestSetProposal_InvalidHeaderProposer(t *testing.T) {
	ctx := t.Context()
	config := configSetup(t)
	chainID := tmconfig.TestLoadGenesis(config).ChainID

	cs, vss := makeState(ctx, t, makeStateArgs{config: config, nonLeaderLocal: true})
	height, round := cs.roundState.Height(), cs.roundState.Round()

	want := cs.GetRoundState().Leader()
	var proposer *validatorStub
	for _, vs := range vss {
		got, err := vs.GetPubKey(ctx)
		require.NoError(t, err)
		if want == got {
			proposer = vs
			break
		}
	}
	require.NotNil(t, proposer)

	proposal, _ := cs.decideProposal(ctx, t, proposer, height, round)

	proposal.Header.ProposerAddress = ed25519.GenerateSecretKey().Public().Address()

	p := proposal.ToProto()
	require.NoError(t, proposer.SignProposal(ctx, chainID, p))
	proposal.Signature = utils.OrPanic1(crypto.SigFromBytes(p.Signature))
	installed, err := cs.setProposal(proposal, tmtime.Now())
	require.ErrorIs(t, err, ErrInvalidHeaderProposer)
	require.False(t, installed)
	require.Nil(t, cs.roundState.Proposal())
}

func TestTryCreateProposalBlockSkipsOnPartSetHeaderMismatch(t *testing.T) {
	config := configSetup(t)
	ctx := t.Context()

	cs, vss := makeState(ctx, t, makeStateArgs{config: config})
	cs.config.GossipTransactionKeyOnly = true

	height, round := cs.roundState.Height(), cs.roundState.Round()
	round++
	incrementRound(vss[1:]...)
	cs.startTestRound(ctx, height, round)

	proposal, block := cs.decideProposal(ctx, t, vss[1], height, round)
	cs.roundState.SetProposal(proposal)

	parts, err := block.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)
	cs.roundState.SetProposalBlockParts(types.NewPartSetFromHeader(parts.Header()))
	cs.roundState.SetProposalBlock(nil)

	mismatchedParts := types.NewPartSetFromData(tmrand.Bytes(256), types.BlockPartSizeBytes)
	cs.roundState.SetProposalBlockParts(mismatchedParts)

	created := cs.tryCreateProposalBlock(ctx)
	require.False(t, created, "tryCreateProposalBlock should fail when part set header differs from proposal")
	require.Nil(t, cs.roundState.ProposalBlock(), "proposal block should remain nil when header mismatches")
}

func TestTryCreateProposalBlock_PartsMismatch(t *testing.T) {
	config := configSetup(t)
	ctx := t.Context()

	cs, vss := makeState(ctx, t, makeStateArgs{config: config})
	cs.config.GossipTransactionKeyOnly = true

	height, round := cs.roundState.Height(), cs.roundState.Round()
	round++
	incrementRound(vss[1:]...)
	cs.startTestRound(ctx, height, round)

	_, err := cs.txMempool.CheckTx(ctx, types.Tx("test-key=test-value"))
	require.NoError(t, err, "failed to seed the mempool with a transaction")

	proposal, block := cs.decideProposal(ctx, t, vss[1], height, round)
	require.NotEmpty(t, block.Data.Txs, "expected proposal block to contain at least one transaction")
	t.Log("Malform the TxHashes list.")
	proposal.TxHashes = proposal.TxHashes[:len(proposal.TxHashes)-1]
	cs.roundState.SetProposal(proposal)

	parts := types.NewPartSetFromHeader(proposal.BlockID.PartSetHeader)
	cs.roundState.SetProposalBlockParts(parts)
	cs.roundState.SetProposalBlock(nil)

	proposal.BlockID.Hash = tmrand.Bytes(crypto.HashSize)

	created := cs.tryCreateProposalBlock(ctx)
	require.False(t, created, "tryCreateProposalBlock should fail when rebuilt block hash mismatches the block parts")
	require.Nil(t, cs.roundState.ProposalBlock(), "proposal block should remain nil when hash mismatches")
}

func TestStateOutputVoteStats(t *testing.T) {
	config := configSetup(t)
	chainID := tmconfig.TestLoadGenesis(config).ChainID
	ctx := t.Context()

	cs, vss := makeState(ctx, t, makeStateArgs{config: config, validators: 2})
	// create dummy peer
	peerID, err := types.NewNodeID("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA")
	require.NoError(t, err)

	randBytes := tmrand.Bytes(crypto.HashSize)
	blockID := types.BlockID{
		Hash: randBytes,
	}

	vote := signVote(ctx, t, vss[1], tmproto.PrecommitType, chainID, blockID)

	voteMessage := &VoteMessage{vote}
	cs.handleMsg(ctx, msgInfo{voteMessage, peerID, tmtime.Now()}, false)

	// sending the same part from different peer
	cs.handleMsg(ctx, msgInfo{&VoteMessage{vote}, "peer2", tmtime.Now()}, false)

	// sending the vote for the bigger height
	incrementHeight(vss[1])
	vote = signVote(ctx, t, vss[1], tmproto.PrecommitType, chainID, blockID)

	cs.handleMsg(ctx, msgInfo{&VoteMessage{vote}, peerID, tmtime.Now()}, false)
}

func TestSignSameVoteTwice(t *testing.T) {
	config := configSetup(t)
	chainID := tmconfig.TestLoadGenesis(config).ChainID
	ctx := t.Context()

	_, vss := makeState(ctx, t, makeStateArgs{config: config, validators: 2})

	randBytes := tmrand.Bytes(crypto.HashSize)

	vote := signVote(
		ctx,
		t,
		vss[1],
		tmproto.PrecommitType,
		chainID,

		types.BlockID{
			Hash:          randBytes,
			PartSetHeader: types.PartSetHeader{Total: 10, Hash: randBytes},
		},
	)
	vote2 := signVote(
		ctx,
		t,
		vss[1],
		tmproto.PrecommitType,
		chainID,

		types.BlockID{
			Hash:          randBytes,
			PartSetHeader: types.PartSetHeader{Total: 10, Hash: randBytes},
		},
	)

	require.Equal(t, vote, vote2)
}

// TestStateTimestamp_ProposalNotMatch tests that a validator does not prevote a
// proposed block if the timestamp in the block does not matche the timestamp in the
// corresponding proposal message.
func TestStateTimestamp_ProposalNotMatch(t *testing.T) {
	config := configSetup(t)
	chainID := tmconfig.TestLoadGenesis(config).ChainID
	ctx := t.Context()

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config})
	height, round := cs1.roundState.Height(), cs1.roundState.Round()
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]

	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
	addr := cs1.address(ctx)
	voteCh := cs1.subscribeToVoter(ctx, t, addr)

	propBlock, err := cs1.createProposalBlock(ctx)
	require.NoError(t, err)
	round++
	incrementRound(vss[1:]...)

	propBlockParts, err := propBlock.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)
	blockID := types.BlockID{Hash: propBlock.Hash(), PartSetHeader: propBlockParts.Header()}

	// Create a proposal with a timestamp that does not match the timestamp of the block.
	pubKey, err := vs2.PrivValidator.GetPubKey(ctx)
	require.NoError(t, err)
	proposal := types.NewProposal(vs2.Height, round, -1, blockID, propBlock.Header.Time.Add(time.Millisecond), propBlock.GetTxHashes(), propBlock.Header, propBlock.LastCommit, propBlock.Evidence, pubKey.Address())
	p := proposal.ToProto()
	err = vs2.SignProposal(ctx, chainID, p)
	require.NoError(t, err)
	proposal.Signature = utils.OrPanic1(crypto.SigFromBytes(p.Signature))
	require.NoError(t, cs1.SetProposalAndBlock(ctx, proposal, propBlock, propBlockParts, "some peer"))

	cs1.startTestRound(ctx, height, round)
	ensureProposal(t, proposalCh, height, round, blockID)

	cs1.signAddVotes(ctx, t, tmproto.PrevoteType, chainID, blockID, vs2, vs3, vs4)

	// ensure that the validator prevotes nil.
	ensurePrevote(t, voteCh, height, round)
	cs1.validatePrevote(ctx, t, round, vss[0], nil)

	ensurePrecommit(t, voteCh, height, round)
	cs1.validatePrecommit(ctx, t, round, -1, vss[0], nil, nil)
}

// TestStateTimestamp_ProposalMatch tests that a validator prevotes a
// proposed block if the timestamp in the block matches the timestamp in the
// corresponding proposal message.
func TestStateTimestamp_ProposalMatch(t *testing.T) {
	config := configSetup(t)
	chainID := tmconfig.TestLoadGenesis(config).ChainID
	ctx := t.Context()

	cs1, vss := makeState(ctx, t, makeStateArgs{config: config})
	height, round := cs1.roundState.Height(), cs1.roundState.Round()
	vs2, vs3, vs4 := vss[1], vss[2], vss[3]

	proposalCh := subscribe(ctx, t, cs1.eventBus, types.EventQueryCompleteProposal)
	addr := cs1.address(ctx)
	voteCh := cs1.subscribeToVoter(ctx, t, addr)

	propBlock, err := cs1.createProposalBlock(ctx)
	require.NoError(t, err)
	round++
	incrementRound(vss[1:]...)

	propBlockParts, err := propBlock.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)
	blockID := types.BlockID{Hash: propBlock.Hash(), PartSetHeader: propBlockParts.Header()}

	// Create a proposal with a timestamp that matches the timestamp of the block.
	pubKey, err := vs2.PrivValidator.GetPubKey(ctx)
	require.NoError(t, err)
	proposal := types.NewProposal(vs2.Height, round, -1, blockID, propBlock.Header.Time, propBlock.GetTxHashes(), propBlock.Header, propBlock.LastCommit, propBlock.Evidence, pubKey.Address())
	p := proposal.ToProto()
	err = vs2.SignProposal(ctx, chainID, p)
	require.NoError(t, err)
	proposal.Signature = utils.OrPanic1(crypto.SigFromBytes(p.Signature))
	require.NoError(t, cs1.SetProposalAndBlock(ctx, proposal, propBlock, propBlockParts, "some peer"))

	cs1.startTestRound(ctx, height, round)
	ensureProposal(t, proposalCh, height, round, blockID)

	cs1.signAddVotes(ctx, t, tmproto.PrevoteType, chainID, blockID, vs2, vs3, vs4)

	// ensure that the validator prevotes the block.
	ensurePrevote(t, voteCh, height, round)
	cs1.validatePrevote(ctx, t, round, vss[0], propBlock.Hash())

	ensurePrecommit(t, voteCh, height, round)
	cs1.validatePrecommit(ctx, t, round, 1, vss[0], propBlock.Hash(), propBlock.Hash())
}

// subscribe subscribes test client to the given query and returns a buffered channel.
// Uses buffered subscription and channel to prevent message loss during fast consensus rounds.
func subscribe(
	ctx context.Context,
	t *testing.T,
	eventBus *eventbus.EventBus,
	q *tmquery.Query,
) <-chan tmpubsub.Message {
	t.Helper()
	sub, err := eventBus.SubscribeWithArgs(ctx, tmpubsub.SubscribeArgs{
		ClientID: testSubscriber,
		Query:    q,
		Limit:    10,
	})
	require.NoError(t, err)
	ch := make(chan tmpubsub.Message, 10)
	go func() {
		for {
			next, err := sub.Next(ctx)
			if err != nil {
				// ErrTerminated is expected when the event bus is stopped during test cleanup.
				// context.Canceled is expected when the test context is cancelled.
				if !errors.Is(err, tmpubsub.ErrTerminated) && !errors.Is(err, context.Canceled) {
					t.Errorf("Subscription for %v unexpectedly terminated: %v", q, err)
				}
				return
			}
			select {
			case ch <- next:
			case <-ctx.Done():
				return
			}
		}
	}()
	return ch
}

func TestAddProposalBlockPartMemoryLimit(t *testing.T) {
	config := configSetup(t)
	ctx := t.Context()

	cs1, _ := makeState(ctx, t, makeStateArgs{config: config})
	height, round := cs1.roundState.Height(), cs1.roundState.Round()

	// Create a large block that exceeds the maximum bytes
	// First, create a normal block
	cs1.mtx.Lock()
	block, err := cs1.createProposalBlock(ctx)
	require.NoError(t, err)
	cs1.mtx.Unlock()

	// Make the consensus parameters have a very small MaxBytes limit to trigger the validation
	cs1.state.ConsensusParams.Block.MaxBytes = 100 // Very small limit

	// Create part set from the block
	partSet, err := block.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)

	// Initialize the proposal block parts in the round state
	cs1.mtx.Lock()
	cs1.roundState.SetProposalBlockParts(partSet)
	cs1.mtx.Unlock()

	// Create a block part message
	part := partSet.GetPart(0)
	msg := &BlockPartMessage{
		Height: height,
		Round:  round,
		Part:   part,
	}

	// Test addProposalBlockPart - should return error due to byte size limit
	peerID := types.NodeID("test-peer")
	added, err := cs1.addProposalBlockPart(msg, peerID)

	// Should not add the part and should return an error
	require.False(t, added, "Part should not be added when exceeding byte limit")
	require.Error(t, err, "Expected error when block parts exceed maximum bytes")
	require.Contains(t, err.Error(), "exceeds maximum block bytes", "Error should mention exceeding maximum block bytes")
}

func TestAddProposalBlockPartWrongHeight(t *testing.T) {
	config := configSetup(t)
	ctx := t.Context()

	cs1, _ := makeState(ctx, t, makeStateArgs{config: config})
	height, round := cs1.roundState.Height(), cs1.roundState.Round()

	// Create a valid block part but with wrong height
	block, err := cs1.createProposalBlock(ctx)
	require.NoError(t, err)

	partSet, err := block.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)
	part := partSet.GetPart(0)

	msg := &BlockPartMessage{
		Height: height + 1, // Wrong height
		Round:  round,
		Part:   part,
	}

	peerID := types.NodeID("test-peer")
	added, err := cs1.addProposalBlockPart(msg, peerID)

	// Should not add the part and should not return an error (just a debug log)
	require.False(t, added, "Part should not be added for wrong height")
	require.NoError(t, err, "No error expected for wrong height, just debug logging")
}

func TestAddProposalBlockPartNilProposalBlockParts(t *testing.T) {
	config := configSetup(t)
	ctx := t.Context()

	cs1, _ := makeState(ctx, t, makeStateArgs{config: config})
	height, round := cs1.roundState.Height(), cs1.roundState.Round()

	// Ensure ProposalBlockParts is nil
	cs1.mtx.Lock()
	cs1.roundState.SetProposalBlockParts(nil)
	cs1.mtx.Unlock()

	// Create a valid block part
	block, err := cs1.createProposalBlock(ctx)
	require.NoError(t, err)

	partSet, err := block.MakePartSet(types.BlockPartSizeBytes)
	require.NoError(t, err)
	part := partSet.GetPart(0)

	msg := &BlockPartMessage{
		Height: height,
		Round:  round,
		Part:   part,
	}

	peerID := types.NodeID("test-peer")
	added, err := cs1.addProposalBlockPart(msg, peerID)

	// Should not add the part and should not return an error (just a debug log)
	require.False(t, added, "Part should not be added when ProposalBlockParts is nil")
	require.NoError(t, err, "No error expected when ProposalBlockParts is nil, just debug logging")
}

func TestStateTimeoutResolution(t *testing.T) {
	baseTime := time.Unix(100, 0)

	newState := func(cfg *tmconfig.ConsensusConfig, params types.TimeoutParams) *State {
		return &State{
			config:  cfg,
			metrics: utils.NewMutex(&latencyMetrics{}),
			state: sm.State{
				ConsensusParams: types.ConsensusParams{
					Timeout: params,
				},
			},
		}
	}

	onchain := types.TimeoutParams{
		Propose:             2 * time.Second,
		ProposeDelta:        250 * time.Millisecond,
		Vote:                3 * time.Second,
		VoteDelta:           350 * time.Millisecond,
		Commit:              4 * time.Second,
		BypassCommitTimeout: false,
	}
	withBypass := func(params types.TimeoutParams) types.TimeoutParams {
		params.BypassCommitTimeout = true
		return params
	}

	testCases := []struct {
		name     string
		cfg      *tmconfig.ConsensusConfig
		params   types.TimeoutParams
		expected types.TimeoutParams
	}{
		{"uses onchain params", tmconfig.DefaultConsensusConfig(), onchain, onchain},
		{"fills onchain defaults", tmconfig.DefaultConsensusConfig(), types.TimeoutParams{}, types.DefaultTimeoutParams()},
		{"uses onchain bypass", tmconfig.DefaultConsensusConfig(), withBypass(onchain), withBypass(onchain)},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			cs := newState(tc.cfg, tc.params)

			require.Equal(t, tc.expected.ProposeTimeout(1), cs.proposeTimeout(1))
			require.Equal(t, tc.expected.VoteTimeout(2), cs.voteTimeout(2))
			require.Equal(t, baseTime.Add(tc.expected.Commit), cs.commitTime(baseTime))
			require.Equal(t, tc.expected.BypassCommitTimeout, cs.bypassCommitTimeout())
		})
	}

}

// maxBlockTxs matches the max_count on tendermint.types.Data.txs.
const maxBlockTxs = 1_000_000

// proposalBlockPartsWithTxs returns a complete part set of a proposal block whose Data
// holds n empty txs. The header comes from cs and its data hash is recomputed for the txs.
func proposalBlockPartsWithTxs(ctx context.Context, t *testing.T, cs *State, n int) *types.PartSet {
	t.Helper()
	cs.mtx.Lock()
	block, err := cs.createProposalBlock(ctx)
	cs.mtx.Unlock()
	require.NoError(t, err)
	block.Data.Txs = make(types.Txs, n)
	for i := range block.Data.Txs {
		block.Data.Txs[i] = types.Tx{}
	}
	block.DataHash = block.Data.Hash(true)
	pb, err := block.ToProto()
	require.NoError(t, err)
	bz, err := pb.Marshal()
	require.NoError(t, err)
	return types.NewPartSetFromData(bz, types.BlockPartSizeBytes)
}

// TestDecodeProposalBlockPartsTxCap checks that a proposal with exactly the Data.txs cap
// decodes and one with a single extra tx is rejected by the txs cap.
func TestDecodeProposalBlockPartsTxCap(t *testing.T) {
	config := configSetup(t)
	ctx := t.Context()
	cs1, _ := makeState(ctx, t, makeStateArgs{config: config})

	parts := proposalBlockPartsWithTxs(ctx, t, cs1.State, maxBlockTxs)
	cs1.mtx.Lock()
	cs1.roundState.SetProposalBlockParts(parts)
	cs1.mtx.Unlock()
	block, err := cs1.decodeProposalBlockParts()
	require.NoError(t, err)
	require.Equal(t, maxBlockTxs, len(block.Data.Txs))

	parts = proposalBlockPartsWithTxs(ctx, t, cs1.State, maxBlockTxs+1)
	cs1.mtx.Lock()
	cs1.roundState.SetProposalBlockParts(parts)
	cs1.mtx.Unlock()
	_, err = cs1.decodeProposalBlockParts()
	require.ErrorContains(t, err, "exceeds max 1000000 entries")
}
