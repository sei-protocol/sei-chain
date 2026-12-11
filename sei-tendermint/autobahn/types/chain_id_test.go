package types

import (
	"testing"

	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

func TestVerify(t *testing.T) {
	require.NoError(t, TestChainID.Verify(TestChainID))
	require.ErrorIs(t, OtherTestChainID.Verify(TestChainID), ErrWrongChainID{Got: OtherTestChainID, Want: TestChainID})
	require.ErrorIs(t, ChainID(0).Verify(TestChainID), ErrWrongChainID{Got: 0, Want: TestChainID})
}

// msgsOfChain builds each of the 9 signed message types of chainID. Two calls with rngs of the
// same seed build messages that differ only in their chain ID.
func msgsOfChain(rng utils.Rng, chainID ChainID) map[string]Msg {
	ep, keys := makeEpoch(rng)
	view := View{EpochIndex: ep.EpochIndex(), Height: ep.RoadRange().First}
	lane := ep.Committee().Lanes().At(0)
	block := NewLaneBlock(chainID, lane, 0, GenLaneBlockHeaderHash(rng), GenPayload(rng))
	proposal := &Proposal{header: newRoadBlockHeader(chainID, view.EpochIndex, view.Height, utils.None[RoadBlockHeaderHash](), utils.GenTimestamp(rng), []*LaneRange{NewLaneRange(lane, 0, utils.Some(block.Header()))})}
	return map[string]Msg{
		"LaneProposal": NewLaneProposal(block),
		"LaneVote":     NewLaneVote(ep.EpochIndex(), block.Header()),
		"AppVote":      NewAppVote(NewAppProposal(chainID, view, GenAppHash(rng))),
		"Proposal":     proposal,
		"PrepareVote":  NewPrepareVote(proposal),
		"CommitVote":   NewCommitVote(BuildPrepareQC(keys, proposal)),
		"TimeoutVote":  NewTimeoutVote(chainID, view, utils.Some(GenViewNumber(rng))),
		"Challenge":    Challenge{SessionKey: SessionKey(utils.GenBytes(rng, len(SessionKey{}))), IsServer: utils.GenBool(rng), ChainID: chainID},
		"ValidatorAddrAnnouncement": func() ValidatorAddrAnnouncement {
			ann := GenValidatorAddrAnnouncement(rng)
			ann.ChainID = chainID
			return ann
		}(),
	}
}

func TestSignatureCoversChainID(t *testing.T) {
	here := msgsOfChain(utils.TestRng(), TestChainID)
	there := msgsOfChain(utils.TestRng(), OtherTestChainID)
	for name, msg := range here {
		t.Run(name, func(t *testing.T) {
			key := GenSecretKey(utils.TestRng())
			// The chain ID changes the hash of the message.
			require.NotEqual(t, NewHashed(msg).Hash(), NewHashed(there[name]).Hash())
			// A signature made for another chain does not verify on a message that names the local chain.
			forged := newSigned(msg, key.Sign(there[name]).sig)
			RequireBadSig(t, forged.VerifySig(TestChainID))
			require.NoError(t, key.Sign(msg).VerifySig(TestChainID))
		})
	}
}

func TestVerifySigRejectsWrongChainIDBeforeTheSignature(t *testing.T) {
	rng := utils.TestRng()
	for name, msg := range msgsOfChain(rng, OtherTestChainID) {
		t.Run(name, func(t *testing.T) {
			// The signature does not verify, so only a chain ID check that runs first returns ErrWrongChainID.
			signed := SignedForTesting(msg, GenSignature(rng))
			require.ErrorIs(t, signed.VerifySig(TestChainID), ErrWrongChainID{Got: OtherTestChainID, Want: TestChainID})
		})
	}
}

func TestSignatureUsesTheFixedTag(t *testing.T) {
	rng := utils.TestRng()
	signed := GenSecretKey(rng).Sign(GenLaneVote(rng))
	tag := utils.OrPanic1(ed25519.NewTag("sei_giga_autobahn"))
	require.NoError(t, signed.Key().ED25519().VerifyWithTag(tag, signed.hashed.hash[:], signed.sig.sig))
}

func TestHeaderHashCoversChainID(t *testing.T) {
	rng := utils.TestRng()
	t.Run("LaneBlockHeader", func(t *testing.T) {
		lane, parent, payload := GenLaneID(rng), GenLaneBlockHeaderHash(rng), GenPayload(rng)
		here := NewLaneBlock(TestChainID, lane, 0, parent, payload).Header()
		there := NewLaneBlock(OtherTestChainID, lane, 0, parent, payload).Header()
		require.NotEqual(t, here.Hash(), there.Hash())
	})
	t.Run("RoadBlockHeader", func(t *testing.T) {
		view, parent, timestamp, ranges := GenView(rng), utils.Some(GenRoadBlockHeaderHash(rng)), utils.GenTimestamp(rng), rng.GenSlice(GenLaneRange)
		here := newRoadBlockHeader(TestChainID, view.EpochIndex, view.Height, parent, timestamp, ranges)
		there := newRoadBlockHeader(OtherTestChainID, view.EpochIndex, view.Height, parent, timestamp, ranges)
		require.NotEqual(t, here.Hash(), there.Hash())
	})
}

func TestChildMessageCarriesTheChainIDOfItsParent(t *testing.T) {
	rng := utils.TestRng()
	ep, keys := makeEpoch(rng)
	view := View{EpochIndex: ep.EpochIndex(), Height: ep.RoadRange().First}
	lane := ep.Committee().Lanes().At(0)
	header := NewLaneBlock(OtherTestChainID, lane, 0, GenLaneBlockHeaderHash(rng), GenPayload(rng)).Header()
	proposal := &Proposal{header: newRoadBlockHeader(OtherTestChainID, view.EpochIndex, view.Height, utils.None[RoadBlockHeaderHash](), utils.GenTimestamp(rng), nil)}
	want := OtherTestChainID
	require.Equal(t, want, NewLaneVote(ep.EpochIndex(), header).msgChainID())
	require.Equal(t, want, NewPrepareVote(proposal).msgChainID())
	require.Equal(t, want, NewCommitVote(BuildPrepareQC(keys, proposal)).msgChainID())
}

func TestDecodeRejectsMissingChainID(t *testing.T) {
	rng := utils.TestRng()
	// Each case encodes a valid message with chain_id set to chainID and decodes it from the wire.
	cases := []struct {
		name   string
		decode func(chainID *uint64) error
	}{
		{"LaneBlockHeader", func(chainID *uint64) error {
			p := LaneBlockHeaderConv.Encode(GenLaneBlockHeader(rng))
			p.ChainId = chainID
			_, err := LaneBlockHeaderConv.Unmarshal(protoutils.Marshal(p))
			return err
		}},
		{"RoadBlockHeader", func(chainID *uint64) error {
			p := RoadBlockHeaderConv.Encode(GenProposal(rng).Header())
			p.ChainId = chainID
			_, err := RoadBlockHeaderConv.Unmarshal(protoutils.Marshal(p))
			return err
		}},
		{"TimeoutVote", func(chainID *uint64) error {
			p := TimeoutVoteConv.Encode(GenTimeoutVote(rng))
			p.ChainId = chainID
			_, err := TimeoutVoteConv.Unmarshal(protoutils.Marshal(p))
			return err
		}},
		{"AppProposal", func(chainID *uint64) error {
			p := AppProposalConv.Encode(GenAppProposal(rng))
			p.ChainId = chainID
			_, err := AppProposalConv.Unmarshal(protoutils.Marshal(p))
			return err
		}},
		{"Challenge", func(chainID *uint64) error {
			p := ChallengeConv.Encode(GetChallenge(rng))
			p.ChainId = chainID
			_, err := ChallengeConv.Unmarshal(protoutils.Marshal(p))
			return err
		}},
		{"ValidatorAddrAnnouncement", func(chainID *uint64) error {
			p := ValidatorAddrAnnouncementConv.Encode(GenValidatorAddrAnnouncement(rng))
			p.ChainId = chainID
			_, err := ValidatorAddrAnnouncementConv.Unmarshal(protoutils.Marshal(p))
			return err
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// A missing chain_id fails decode, as every other required field does.
			require.Error(t, tc.decode(nil))
			// A present chain_id decodes.
			require.NoError(t, tc.decode(new(uint64(TestChainID))))
		})
	}
}

func TestVerifyRejectsAnotherChain(t *testing.T) {
	rng := utils.TestRng()
	ep, keys := makeEpoch(rng)
	view := View{EpochIndex: ep.EpochIndex(), Height: ep.RoadRange().First}
	proposal := ProposalAt(ep, view)
	none := utils.None[*CommitQC]()
	// prev and next give a timeout vote a PrepareQC.
	prev := utils.Some(CommitQCAt(ep, keys))
	next := View{EpochIndex: ep.EpochIndex(), Height: ep.RoadRange().First + 1}
	locked := BuildPrepareQC(keys, ProposalWithParent(ep, next, prev))
	want, got := OtherTestChainID, TestChainID

	t.Run("LaneQC", func(t *testing.T) {
		rng := utils.TestRng()
		lane := ep.Committee().Lane(keys[0].Public()).OrPanic("keys[0]")
		vote := NewLaneVote(ep.EpochIndex(), NewLaneBlock(TestChainID, lane, 0, GenLaneBlockHeaderHash(rng), GenPayload(rng)).Header())
		qc := NewLaneQC([]*Signed[*LaneVote]{keys[0].Sign(vote)})
		require.NoError(t, qc.Verify(TestChainID, ep))
		require.ErrorIs(t, qc.Verify(want, ep), ErrWrongChainID{Got: got, Want: want})
	})
	t.Run("PrepareQC", func(t *testing.T) {
		qc := BuildPrepareQC(keys, proposal)
		require.NoError(t, qc.Verify(TestChainID, ep, none))
		require.ErrorIs(t, qc.Verify(want, ep, none), ErrWrongChainID{Got: got, Want: want})
	})
	t.Run("CommitQC", func(t *testing.T) {
		vote := NewCommitVote(BuildPrepareQC(keys, proposal))
		qc := NewCommitQC([]*Signed[*CommitVote]{keys[0].Sign(vote)})
		require.NoError(t, qc.Verify(TestChainID, ep, none))
		require.ErrorIs(t, qc.Verify(want, ep, none), ErrWrongChainID{Got: got, Want: want})
	})
	t.Run("AppQC", func(t *testing.T) {
		rng := utils.TestRng()
		vote := NewAppVote(NewAppProposal(TestChainID, view, GenAppHash(rng)))
		qc := NewAppQC([]*Signed[*AppVote]{keys[0].Sign(vote)})
		require.NoError(t, qc.Verify(TestChainID, ep.Committee()))
		require.ErrorIs(t, qc.Verify(want, ep.Committee()), ErrWrongChainID{Got: got, Want: want})
	})
	t.Run("TimeoutQC", func(t *testing.T) {
		// The QC holds no PrepareQC, so only the chain ID check of the timeout votes can fail.
		qc := NewTimeoutQC([]*FullTimeoutVote{NewFullTimeoutVote(TestChainID, keys[0], view, utils.None[*PrepareQC]())})
		require.NoError(t, qc.Verify(TestChainID, ep, none))
		require.ErrorIs(t, qc.Verify(want, ep, none), ErrWrongChainID{Got: got, Want: want})
	})
	t.Run("FullTimeoutVote", func(t *testing.T) {
		vote := NewFullTimeoutVote(TestChainID, keys[0], next, utils.Some(locked))
		require.NoError(t, vote.Verify(TestChainID, ep))
		require.ErrorIs(t, vote.Verify(want, ep), ErrWrongChainID{Got: got, Want: want})
	})
	t.Run("FullProposal", func(t *testing.T) {
		rng := utils.TestRng()
		fresh := ViewSpec{ConsensusSpec: ConsensusSpec{Epoch: genFreshEpoch(rng, ep.Committee())}}
		var votes []*FullTimeoutVote
		for _, k := range keys {
			votes = append(votes, NewFullTimeoutVote(TestChainID, k, fresh.View(), utils.None[*PrepareQC]()))
		}
		vs := ViewSpec{ConsensusSpec: fresh.ConsensusSpec, TimeoutQC: utils.Some(NewTimeoutQC(votes))}
		fp := utils.OrPanic1(NewProposal(TestChainID, leaderKey(ep.Committee(), keys, vs.View()), vs, vs.NextTimestamp(), oneBlockLaneQCMap(vs, keys)))
		require.NoError(t, fp.Verify(TestChainID, vs))
		require.ErrorIs(t, fp.Verify(want, vs), ErrWrongChainID{Got: got, Want: want})
	})
	t.Run("RoadBlock", func(t *testing.T) {
		p, blocks := ProposalAtBlocks(ep, view, 1)
		vote := NewCommitVote(BuildPrepareQC(keys, p))
		qc := NewFullCommitQC(NewCommitQC([]*Signed[*CommitVote]{keys[0].Sign(vote)}), []*LaneBlockHeader{blocks[0].Header()})
		block := NewRoadBlock(qc, blocks)
		require.NoError(t, block.VerifyWithoutParent(TestChainID, ep))
		require.ErrorIs(t, block.VerifyWithoutParent(want, ep), ErrWrongChainID{Got: got, Want: want})
	})
}

func TestQCWithWrongChainIDIsRejectedBeforeItsSignatures(t *testing.T) {
	rng := utils.TestRng()
	ep, keys := makeEpoch(rng)
	proposal := ProposalAt(ep, View{EpochIndex: ep.EpochIndex(), Height: ep.RoadRange().First})
	vote := NewPrepareVote(proposal)
	// Each signature signs another vote, so only a chain ID check that runs first returns ErrWrongChainID.
	votes := make([]*Signed[*PrepareVote], len(keys))
	for i, k := range keys {
		votes[i] = SignedForTesting(vote, k.Sign(GenPrepareVote(rng)).sig)
	}
	qc := NewPrepareQC(votes)
	require.ErrorIs(t, qc.Verify(OtherTestChainID, ep, utils.None[*CommitQC]()), ErrWrongChainID{Got: TestChainID, Want: OtherTestChainID})
}

func TestTimeoutQCWithAVoteOfAnotherChainIsRejected(t *testing.T) {
	rng := utils.TestRng()
	ep, keys := makeEpoch(rng)
	view := View{EpochIndex: ep.EpochIndex(), Height: ep.RoadRange().First}
	last := len(keys) - 1
	votes := make([]*FullTimeoutVote, len(keys))
	for i, k := range keys[:last] {
		votes[i] = NewFullTimeoutVote(TestChainID, k, view, utils.None[*PrepareQC]())
	}
	// Every vote has a valid signature, and only the last one names another chain.
	votes[last] = NewFullTimeoutVote(OtherTestChainID, keys[last], view, utils.None[*PrepareQC]())
	qc := NewTimeoutQC(votes)
	require.ErrorIs(t, qc.Verify(TestChainID, ep, utils.None[*CommitQC]()), ErrWrongChainID{Got: OtherTestChainID, Want: TestChainID})
}

func TestAppProposalOfAnotherChainThanItsCommitQCIsRejected(t *testing.T) {
	rng := utils.TestRng()
	ep, keys := makeEpoch(rng)
	qc := CommitQCAt(ep, keys)
	require.NoError(t, NewAppProposal(TestChainID, qc.View(), GenAppHash(rng)).Verify(qc))
	err := NewAppProposal(OtherTestChainID, qc.View(), GenAppHash(rng)).Verify(qc)
	require.ErrorIs(t, err, ErrWrongChainID{Got: OtherTestChainID, Want: TestChainID})
}
