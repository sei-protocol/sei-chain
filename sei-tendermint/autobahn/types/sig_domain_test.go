package types

import (
	"errors"
	"strings"
	"testing"

	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto/ed25519"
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

// requireBadSig checks that err reports a signature that does not verify.
func requireBadSig(t *testing.T, err error) {
	t.Helper()
	_, ok := errors.AsType[ed25519.ErrBadSig](err)
	require.True(t, ok, "want ed25519.ErrBadSig, got %v", err)
}

func TestNewSigDomainRejectsBadChainIDs(t *testing.T) {
	_, err := NewSigDomain("")
	require.Error(t, err)
	_, err = NewSigDomain(strings.Repeat("x", 255-len(sigDomainPrefix)))
	require.NoError(t, err)
	_, err = NewSigDomain(strings.Repeat("x", 256-len(sigDomainPrefix)))
	require.Error(t, err)
	domain, err := NewSigDomain("pacific-1")
	require.NoError(t, err)
	require.Equal(t, "pacific-1", domain.ChainID())
}

func TestValidateRejectsEmptySigDomain(t *testing.T) {
	require.ErrorIs(t, SigDomain{}.Validate(), errEmptySigDomain)
	require.NoError(t, TestSigDomain.Validate())
}

func TestVerifySigRejectsEmptySigDomain(t *testing.T) {
	rng := utils.TestRng()
	signed := GenSecretKey(rng).Sign(GenLaneVote(rng))
	require.ErrorIs(t, signed.VerifySig(SigDomain{}), errEmptySigDomain)
}

func TestSignPanicsForEmptySigDomain(t *testing.T) {
	rng := utils.TestRng()
	key := SecretKeyFromED25519(GenSecretKey(rng).key, SigDomain{})
	vote := GenLaneVote(rng)
	require.Panics(t, func() { key.Sign(vote) })
}

// requireSignatureBoundToDomain checks that a signature of msg verifies only under the domain of
// its key, and that the domain does not change the hash of msg.
func requireSignatureBoundToDomain[T Msg](t *testing.T, key SecretKey, msg T) {
	t.Helper()
	here := key.Sign(msg)
	there := inDomain(otherSigDomain, key)[0].Sign(msg)
	require.NoError(t, here.VerifySig(TestSigDomain))
	requireBadSig(t, here.VerifySig(otherSigDomain))
	require.NoError(t, there.VerifySig(otherSigDomain))
	requireBadSig(t, there.VerifySig(TestSigDomain))
	require.Equal(t, here.Hash(), there.Hash())
}

func TestSignatureIsBoundToSigDomain(t *testing.T) {
	key := GenSecretKey(utils.TestRng())
	t.Run("LaneProposal", func(t *testing.T) {
		requireSignatureBoundToDomain(t, key, GenLaneProposal(utils.TestRng()))
	})
	t.Run("LaneVote", func(t *testing.T) { requireSignatureBoundToDomain(t, key, GenLaneVote(utils.TestRng())) })
	t.Run("AppVote", func(t *testing.T) { requireSignatureBoundToDomain(t, key, GenAppVote(utils.TestRng())) })
	t.Run("Proposal", func(t *testing.T) { requireSignatureBoundToDomain(t, key, GenProposal(utils.TestRng())) })
	t.Run("PrepareVote", func(t *testing.T) {
		requireSignatureBoundToDomain(t, key, GenPrepareVote(utils.TestRng()))
	})
	t.Run("CommitVote", func(t *testing.T) {
		requireSignatureBoundToDomain(t, key, GenCommitVote(utils.TestRng()))
	})
	t.Run("TimeoutVote", func(t *testing.T) {
		requireSignatureBoundToDomain(t, key, GenTimeoutVote(utils.TestRng()))
	})
	t.Run("Challenge", func(t *testing.T) { requireSignatureBoundToDomain(t, key, GetChallenge(utils.TestRng())) })
}

func TestVerifyIsBoundToSigDomain(t *testing.T) {
	rng := utils.TestRng()
	ep, keys := makeEpoch(rng)
	other := inDomain(otherSigDomain, keys...)
	view := View{EpochIndex: ep.EpochIndex(), Height: ep.RoadRange().First}
	proposal := ProposalAt(ep, view)
	none := utils.None[*CommitQC]()
	// prev and next give a TimeoutQC and a timeout vote a PrepareQC signed under otherSigDomain.
	prev := utils.Some(CommitQCAt(ep, keys))
	next := View{EpochIndex: ep.EpochIndex(), Height: ep.RoadRange().First + 1}
	locked := BuildPrepareQC(other, ProposalWithParent(ep, next, prev))

	t.Run("LaneQC", func(t *testing.T) {
		rng := utils.TestRng()
		lane := ep.Committee().Lane(keys[0].Public()).OrPanic("keys[0]")
		vote := NewLaneVote(ep.EpochIndex(), NewLaneBlock(lane, 0, GenLaneBlockHeaderHash(rng), GenPayload(rng)).Header())
		qc := NewLaneQC([]*Signed[*LaneVote]{other[0].Sign(vote)})
		require.NoError(t, qc.Verify(otherSigDomain, ep))
		requireBadSig(t, qc.Verify(TestSigDomain, ep))
	})
	t.Run("PrepareQC", func(t *testing.T) {
		qc := BuildPrepareQC(other, proposal)
		require.NoError(t, qc.Verify(otherSigDomain, ep, none))
		requireBadSig(t, qc.Verify(TestSigDomain, ep, none))
	})
	t.Run("CommitQC", func(t *testing.T) {
		vote := NewCommitVote(BuildPrepareQC(other, proposal))
		qc := NewCommitQC([]*Signed[*CommitVote]{other[0].Sign(vote)})
		require.NoError(t, qc.Verify(otherSigDomain, ep, none))
		requireBadSig(t, qc.Verify(TestSigDomain, ep, none))
	})
	t.Run("AppQC", func(t *testing.T) {
		rng := utils.TestRng()
		vote := NewAppVote(NewAppProposal(view, GenAppHash(rng)))
		qc := NewAppQC([]*Signed[*AppVote]{other[0].Sign(vote)})
		require.NoError(t, qc.Verify(otherSigDomain, ep.Committee()))
		requireBadSig(t, qc.Verify(TestSigDomain, ep.Committee()))
	})
	t.Run("TimeoutQC", func(t *testing.T) {
		qc := NewTimeoutQC([]*FullTimeoutVote{NewFullTimeoutVote(other[0], next, utils.Some(locked))})
		require.NoError(t, qc.Verify(otherSigDomain, ep, prev))
		requireBadSig(t, qc.Verify(TestSigDomain, ep, prev))
	})
	t.Run("FullTimeoutVote", func(t *testing.T) {
		vote := NewFullTimeoutVote(other[0], next, utils.Some(locked))
		require.NoError(t, vote.Verify(otherSigDomain, ep))
		requireBadSig(t, vote.Verify(TestSigDomain, ep))
	})
	t.Run("FullProposal", func(t *testing.T) {
		rng := utils.TestRng()
		fresh := ViewSpec{ConsensusSpec: ConsensusSpec{Epoch: genFreshEpoch(rng, ep.Committee())}}
		var votes []*FullTimeoutVote
		for _, k := range other {
			votes = append(votes, NewFullTimeoutVote(k, fresh.View(), utils.None[*PrepareQC]()))
		}
		vs := ViewSpec{ConsensusSpec: fresh.ConsensusSpec, TimeoutQC: utils.Some(NewTimeoutQC(votes))}
		fp := utils.OrPanic1(NewProposal(leaderKey(ep.Committee(), other, vs.View()), vs, vs.NextTimestamp(), nil))
		require.NoError(t, fp.Verify(otherSigDomain, vs, testViewTimeout))
		requireBadSig(t, fp.Verify(TestSigDomain, vs, testViewTimeout))
	})
	t.Run("RoadBlock", func(t *testing.T) {
		p, blocks := ProposalAtBlocks(ep, view, 1)
		vote := NewCommitVote(BuildPrepareQC(other, p))
		qc := NewFullCommitQC(NewCommitQC([]*Signed[*CommitVote]{other[0].Sign(vote)}), []*LaneBlockHeader{blocks[0].Header()})
		block := NewRoadBlock(qc, blocks)
		require.NoError(t, block.VerifyWithoutParent(otherSigDomain, ep))
		requireBadSig(t, block.VerifyWithoutParent(TestSigDomain, ep))
	})
}
