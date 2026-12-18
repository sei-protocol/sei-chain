package types

import (
	"testing"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

func TestChainIDVerify(t *testing.T) {
	require.NoError(t, VerifyChainID(TestChainID, TestChainID))
	require.ErrorIs(t, VerifyChainID(OtherTestChainID, TestChainID), ErrWrongChainID{Got: OtherTestChainID, Want: TestChainID})
	require.ErrorIs(t, VerifyChainID(abevm.ChainID(0), TestChainID), ErrWrongChainID{Got: 0, Want: TestChainID})
}

// msgsOnChain builds each of the 9 signed message types of chainID. Two calls with rngs of the
// same seed build messages that differ only in their chain ID.
func msgsOnChain(rng utils.Rng, chainID abevm.ChainID) map[string]Msg {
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
	here := msgsOnChain(utils.TestRng(), TestChainID)
	there := msgsOnChain(utils.TestRng(), OtherTestChainID)
	for name, msg := range here {
		t.Run(name, func(t *testing.T) {
			key := GenSecretKey(utils.TestRng())
			// The chain ID changes the hash of the message.
			require.NotEqual(t, NewHashed(msg).Hash(), NewHashed(there[name]).Hash())
			// A signature made for another chain does not verify on a message that names the local chain.
			forged := newSigned(msg, key.Sign(there[name]).sig)
			RequireBadSig(t, forged.VerifySig())
			require.NoError(t, key.Sign(msg).VerifySig())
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
		{"Committee", func(chainID *uint64) error {
			committee, _ := GenCommittee(rng, 3)
			p := CommitteeConv.Encode(committee)
			p.ChainId = chainID
			_, err := CommitteeConv.Unmarshal(protoutils.Marshal(p))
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

// forgedTimeoutVote returns v with the vote signature of ForgedForTesting.
func forgedTimeoutVote(v *FullTimeoutVote) *FullTimeoutVote {
	return &FullTimeoutVote{vote: ForgedForTesting(v.vote), latestPrepareQC: v.latestPrepareQC}
}

// Each message carries a forged signature, so only a chain ID check that runs before the
// signature check returns ErrWrongChainID.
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
	committeeChain, msgChain := OtherTestChainID, TestChainID
	// other is ep with a committee of another chain.
	other := TestEpochOnChain(ep, committeeChain)

	t.Run("LaneQC", func(t *testing.T) {
		rng := utils.TestRng()
		lane := ep.Committee().Lane(keys[0].Public()).OrPanic("keys[0]")
		vote := NewLaneVote(ep.EpochIndex(), NewLaneBlock(msgChain, lane, 0, GenLaneBlockHeaderHash(rng), GenPayload(rng)).Header())
		qc := NewLaneQC([]*Signed[*LaneVote]{ForgedForTesting(keys[0].Sign(vote))})
		RequireBadSig(t, qc.Verify(ep))
		require.ErrorIs(t, qc.Verify(other), ErrWrongChainID{Got: msgChain, Want: committeeChain})
	})
	t.Run("PrepareQC", func(t *testing.T) {
		qc := NewPrepareQC([]*Signed[*PrepareVote]{ForgedForTesting(keys[0].Sign(NewPrepareVote(proposal)))})
		RequireBadSig(t, qc.Verify(ep, none))
		require.ErrorIs(t, qc.Verify(other, none), ErrWrongChainID{Got: msgChain, Want: committeeChain})
	})
	t.Run("CommitQC", func(t *testing.T) {
		vote := NewCommitVote(BuildPrepareQC(keys, proposal))
		qc := NewCommitQC([]*Signed[*CommitVote]{ForgedForTesting(keys[0].Sign(vote))})
		RequireBadSig(t, qc.Verify(ep, none))
		require.ErrorIs(t, qc.Verify(other, none), ErrWrongChainID{Got: msgChain, Want: committeeChain})
	})
	t.Run("AppQC", func(t *testing.T) {
		rng := utils.TestRng()
		vote := NewAppVote(NewAppProposal(msgChain, view, GenAppHash(rng)))
		qc := NewAppQC([]*Signed[*AppVote]{ForgedForTesting(keys[0].Sign(vote))})
		RequireBadSig(t, qc.Verify(ep.Committee()))
		require.ErrorIs(t, qc.Verify(other.Committee()), ErrWrongChainID{Got: msgChain, Want: committeeChain})
	})
	t.Run("TimeoutQC", func(t *testing.T) {
		qc := NewTimeoutQC([]*FullTimeoutVote{forgedTimeoutVote(NewFullTimeoutVote(msgChain, keys[0], view, utils.None[*PrepareQC]()))})
		RequireBadSig(t, qc.Verify(ep, none))
		require.ErrorIs(t, qc.Verify(other, none), ErrWrongChainID{Got: msgChain, Want: committeeChain})
	})
	t.Run("FullTimeoutVote", func(t *testing.T) {
		vote := forgedTimeoutVote(NewFullTimeoutVote(msgChain, keys[0], next, utils.Some(locked)))
		RequireBadSig(t, vote.Verify(ep))
		require.ErrorIs(t, vote.Verify(other), ErrWrongChainID{Got: msgChain, Want: committeeChain})
	})
	t.Run("FullProposal", func(t *testing.T) {
		rng := utils.TestRng()
		fresh := ViewSpec{ConsensusSpec: ConsensusSpec{Epoch: genFreshEpoch(rng, ep.Committee())}}
		var votes []*FullTimeoutVote
		for _, k := range keys {
			votes = append(votes, NewFullTimeoutVote(msgChain, k, fresh.View(), utils.None[*PrepareQC]()))
		}
		vs := ViewSpec{ConsensusSpec: fresh.ConsensusSpec, TimeoutQC: utils.Some(NewTimeoutQC(votes))}
		fp := utils.OrPanic1(NewProposal(leaderKey(ep.Committee(), keys, vs.View()), vs, vs.NextTimestamp(), oneBlockLaneQCMap(vs, keys)))
		fp = &FullProposal{proposal: ForgedForTesting(fp.proposal), laneQCs: fp.laneQCs, timeoutQC: fp.timeoutQC}
		RequireBadSig(t, fp.Verify(vs))
		vs.Epoch = TestEpochOnChain(vs.Epoch, committeeChain)
		require.ErrorIs(t, fp.Verify(vs), ErrWrongChainID{Got: msgChain, Want: committeeChain})
	})
	t.Run("RoadBlock", func(t *testing.T) {
		p, blocks := ProposalAtBlocks(ep, view, 1)
		vote := NewCommitVote(BuildPrepareQC(keys, p))
		qc := NewFullCommitQC(NewCommitQC([]*Signed[*CommitVote]{ForgedForTesting(keys[0].Sign(vote))}), []*LaneBlockHeader{blocks[0].Header()})
		block := NewRoadBlock(qc, blocks)
		RequireBadSig(t, block.VerifyWithoutParent(ep))
		require.ErrorIs(t, block.VerifyWithoutParent(other), ErrWrongChainID{Got: msgChain, Want: committeeChain})
	})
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
	// Only the last vote names another chain, and its signature is forged, so only a chain ID check
	// of each vote that runs before the signature check of that vote returns ErrWrongChainID.
	votes[last] = forgedTimeoutVote(NewFullTimeoutVote(OtherTestChainID, keys[last], view, utils.None[*PrepareQC]()))
	qc := NewTimeoutQC(votes)
	require.ErrorIs(t, qc.Verify(ep, utils.None[*CommitQC]()), ErrWrongChainID{Got: OtherTestChainID, Want: TestChainID})
}

func TestMsgVerifyRejectsAnotherChain(t *testing.T) {
	rng := utils.TestRng()
	ep, keys := makeEpoch(rng)
	view := View{EpochIndex: ep.EpochIndex(), Height: ep.RoadRange().First}
	qc := CommitQCAt(ep, keys)
	lane := ep.Committee().Lanes().At(0)
	laneProposal := NewLaneProposal(NewLaneBlock(TestChainID, lane, 0, GenLaneBlockHeaderHash(rng), GenPayload(rng)))
	proposal := ProposalAt(ep, view)
	appVote := NewAppVote(NewAppProposal(TestChainID, qc.View(), GenAppHash(rng)))
	addrAnnouncement := GenValidatorAddrAnnouncement(rng)
	// other is ep with a committee of another chain.
	other := TestEpochOnChain(ep, OtherTestChainID)
	for name, verify := range map[string]func(ep *Epoch) error{
		"LaneProposal":              func(ep *Epoch) error { return laneProposal.Verify(ep) },
		"Proposal":                  func(ep *Epoch) error { return proposal.Verify(ep, utils.None[*CommitQC]()) },
		"AppVote":                   func(ep *Epoch) error { return appVote.Verify(ep.Committee(), qc) },
		"ValidatorAddrAnnouncement": func(ep *Epoch) error { return addrAnnouncement.Verify(ep.Committee()) },
	} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, verify(ep))
			require.ErrorIs(t, verify(other), ErrWrongChainID{Got: TestChainID, Want: OtherTestChainID})
		})
	}
}
