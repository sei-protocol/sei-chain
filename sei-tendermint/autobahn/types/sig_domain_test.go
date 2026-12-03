package types

import (
	"strings"
	"testing"

	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

// otherSigDomain is the signing domain of a second chain whose validators hold the same keys.
var otherSigDomain = utils.OrPanic1(NewSigDomain("other"))

// inDomain returns keys bound to domain instead of their own domain.
func inDomain(domain SigDomain, keys ...SecretKey) []SecretKey {
	out := make([]SecretKey, len(keys))
	for i, k := range keys {
		out[i] = SecretKeyFromED25519(k.key, domain)
	}
	return out
}

func TestNewSigDomainRejectsBadChainIDs(t *testing.T) {
	_, err := NewSigDomain("")
	require.Error(t, err)
	_, err = NewSigDomain(strings.Repeat("x", 256))
	require.Error(t, err)
	domain, err := NewSigDomain("pacific-1")
	require.NoError(t, err)
	require.Equal(t, "pacific-1", domain.ChainID())
}

func TestVerifySigRejectsZeroSigDomain(t *testing.T) {
	rng := utils.TestRng()
	signed := GenSecretKey(rng).Sign(GenLaneVote(rng))
	require.ErrorIs(t, signed.VerifySig(SigDomain{}), errZeroSigDomain)
}

func TestSignPanicsForZeroSigDomain(t *testing.T) {
	rng := utils.TestRng()
	key := SecretKeyFromED25519(GenSecretKey(rng).key, SigDomain{})
	defer func() {
		if recover() == nil {
			t.Fatal("expected panic")
		}
	}()
	key.Sign(GenLaneVote(rng))
}

// requireSignatureBoundToDomain checks that a signature of msg verifies only under the domain of
// its key, and that the domain does not change the hash of msg.
func requireSignatureBoundToDomain[T Msg](t *testing.T, key SecretKey, msg T) {
	t.Helper()
	here := key.Sign(msg)
	there := inDomain(otherSigDomain, key)[0].Sign(msg)
	require.NoError(t, here.VerifySig(TestSigDomain))
	require.Error(t, here.VerifySig(otherSigDomain))
	require.NoError(t, there.VerifySig(otherSigDomain))
	require.Error(t, there.VerifySig(TestSigDomain))
	require.Equal(t, here.Hash(), there.Hash())
}

func TestSignatureIsBoundToSigDomain(t *testing.T) {
	rng := utils.TestRng()
	key := GenSecretKey(rng)
	t.Run("LaneProposal", func(t *testing.T) { requireSignatureBoundToDomain(t, key, GenLaneProposal(rng)) })
	t.Run("LaneVote", func(t *testing.T) { requireSignatureBoundToDomain(t, key, GenLaneVote(rng)) })
	t.Run("AppVote", func(t *testing.T) { requireSignatureBoundToDomain(t, key, GenAppVote(rng)) })
	t.Run("Proposal", func(t *testing.T) { requireSignatureBoundToDomain(t, key, GenProposal(rng)) })
	t.Run("PrepareVote", func(t *testing.T) { requireSignatureBoundToDomain(t, key, GenPrepareVote(rng)) })
	t.Run("CommitVote", func(t *testing.T) { requireSignatureBoundToDomain(t, key, GenCommitVote(rng)) })
	t.Run("TimeoutVote", func(t *testing.T) { requireSignatureBoundToDomain(t, key, GenTimeoutVote(rng)) })
	t.Run("Challenge", func(t *testing.T) { requireSignatureBoundToDomain(t, key, GetChallenge(rng)) })
}

func TestVerifyIsBoundToSigDomain(t *testing.T) {
	rng := utils.TestRng()
	ep, keys := makeEpoch(rng)
	other := inDomain(otherSigDomain, keys...)
	view := View{EpochIndex: ep.EpochIndex(), Height: ep.RoadRange().First}
	proposal := ProposalAt(ep, view)
	none := utils.None[*CommitQC]()

	t.Run("LaneQC", func(t *testing.T) {
		rng := utils.TestRng()
		lane := ep.Committee().Lane(keys[0].Public()).OrPanic("keys[0]")
		vote := NewLaneVote(ep.EpochIndex(), NewLaneBlock(lane, 0, GenLaneBlockHeaderHash(rng), GenPayload(rng)).Header())
		qc := NewLaneQC([]*Signed[*LaneVote]{other[0].Sign(vote)})
		require.NoError(t, qc.Verify(otherSigDomain, ep))
		require.Error(t, qc.Verify(TestSigDomain, ep))
	})
	t.Run("PrepareQC", func(t *testing.T) {
		qc := BuildPrepareQC(other, proposal)
		require.NoError(t, qc.Verify(otherSigDomain, ep, none))
		require.Error(t, qc.Verify(TestSigDomain, ep, none))
	})
	t.Run("CommitQC", func(t *testing.T) {
		vote := NewCommitVote(BuildPrepareQC(other, proposal))
		qc := NewCommitQC([]*Signed[*CommitVote]{other[0].Sign(vote)})
		require.NoError(t, qc.Verify(otherSigDomain, ep, none))
		require.Error(t, qc.Verify(TestSigDomain, ep, none))
	})
	t.Run("AppQC", func(t *testing.T) {
		rng := utils.TestRng()
		vote := NewAppVote(NewAppProposal(view, GenAppHash(rng)))
		qc := NewAppQC([]*Signed[*AppVote]{other[0].Sign(vote)})
		require.NoError(t, qc.Verify(otherSigDomain, ep.Committee()))
		require.Error(t, qc.Verify(TestSigDomain, ep.Committee()))
	})
	t.Run("TimeoutQC", func(t *testing.T) {
		prev := utils.Some(CommitQCAt(ep, keys))
		next := View{EpochIndex: ep.EpochIndex(), Height: ep.RoadRange().First + 1}
		qc := NewTimeoutQC([]*FullTimeoutVote{NewFullTimeoutVote(other[0], next, utils.None[*PrepareQC]())})
		require.NoError(t, qc.Verify(otherSigDomain, ep, prev))
		require.Error(t, qc.Verify(TestSigDomain, ep, prev))
	})
	t.Run("FullTimeoutVote", func(t *testing.T) {
		vote := NewFullTimeoutVote(other[0], view, utils.None[*PrepareQC]())
		require.NoError(t, vote.Verify(otherSigDomain, ep))
		require.Error(t, vote.Verify(TestSigDomain, ep))
	})
	t.Run("FullProposal", func(t *testing.T) {
		rng := utils.TestRng()
		vs := ViewSpec{ConsensusSpec: ConsensusSpec{Epoch: genFreshEpoch(rng, ep.Committee())}}
		fp := utils.OrPanic1(NewProposal(leaderKey(ep.Committee(), other, vs.View()), vs, vs.NextTimestamp(), nil))
		require.NoError(t, fp.Verify(otherSigDomain, vs, testViewTimeout))
		require.Error(t, fp.Verify(TestSigDomain, vs, testViewTimeout))
	})
	t.Run("RoadBlock", func(t *testing.T) {
		p, blocks := ProposalAtBlocks(ep, view, 1)
		vote := NewCommitVote(BuildPrepareQC(other, p))
		qc := NewFullCommitQC(NewCommitQC([]*Signed[*CommitVote]{other[0].Sign(vote)}), []*LaneBlockHeader{blocks[0].Header()})
		block := NewRoadBlock(qc, blocks)
		require.NoError(t, block.VerifyWithoutParent(otherSigDomain, ep))
		require.Error(t, block.VerifyWithoutParent(TestSigDomain, ep))
	})
}
