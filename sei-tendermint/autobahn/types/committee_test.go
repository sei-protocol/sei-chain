package types

import (
	"math"
	"testing"
	"time"

	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

func TestNewCommittee_FiltersOutZeroWeightValidators(t *testing.T) {
	rng := utils.TestRng()
	zeroWeightKey := GenPublicKey(rng)
	nonZeroWeightKey := GenPublicKey(rng)

	committee, err := NewCommittee(TestChainID, map[PublicKey]uint64{
		zeroWeightKey:    0,
		nonZeroWeightKey: 7,
	})
	if err != nil {
		t.Fatalf("NewCommittee(): %v", err)
	}

	if committee.HasReplica(zeroWeightKey) {
		t.Fatal("HasReplica() = true for zero-weight validator, want false")
	}
	if !committee.HasLane(committee.Lane(nonZeroWeightKey).OrPanic("member")) {
		t.Fatal("HasLane(nonZero@e0) = false, want true")
	}
	if got := committee.Lanes().Len(); got != 1 {
		t.Fatalf("Lanes().Len() = %v, want 1", got)
	}
	if got := committee.Weight(nonZeroWeightKey); got != 7 {
		t.Fatalf("Weight() = %v, want 7", got)
	}
}

func TestCommitteeEqual_IgnoresMapOrder(t *testing.T) {
	rng := utils.TestRng()
	a := GenPublicKey(rng)
	b := GenPublicKey(rng)
	c1 := utils.OrPanic1(NewCommittee(TestChainID, map[PublicKey]uint64{a: 3, b: 1}))
	c2 := utils.OrPanic1(NewCommittee(TestChainID, map[PublicKey]uint64{b: 1, a: 3}))
	require.True(t, c1.Equal(c2))
}

func TestCommitteeEqual_IgnoresZeroWeights(t *testing.T) {
	rng := utils.TestRng()
	a := GenPublicKey(rng)
	b := GenPublicKey(rng)
	c1 := utils.OrPanic1(NewCommittee(TestChainID, map[PublicKey]uint64{a: 3}))
	c2 := utils.OrPanic1(NewCommittee(TestChainID, map[PublicKey]uint64{a: 3, b: 0}))
	require.True(t, c1.Equal(c2))
}

func TestCommitteeEqual_RejectsDifferentWeights(t *testing.T) {
	rng := utils.TestRng()
	a := GenPublicKey(rng)
	b := GenPublicKey(rng)
	c1 := utils.OrPanic1(NewCommittee(TestChainID, map[PublicKey]uint64{a: 3, b: 1}))
	c2 := utils.OrPanic1(NewCommittee(TestChainID, map[PublicKey]uint64{a: 3, b: 2}))
	require.False(t, c1.Equal(c2))
}

func TestNewCommittee_RejectsZeroTotalWeight(t *testing.T) {
	rng := utils.TestRng()

	_, err := NewCommittee(TestChainID, map[PublicKey]uint64{
		GenPublicKey(rng): 0,
		GenPublicKey(rng): 0,
	})
	if err == nil {
		t.Fatal("NewCommittee() succeeded, want error")
	}
}

func TestNewCommittee_RejectsWeightOverflow(t *testing.T) {
	rng := utils.TestRng()

	_, err := NewCommittee(TestChainID, map[PublicKey]uint64{
		GenPublicKey(rng): math.MaxUint64,
		GenPublicKey(rng): 1,
	})
	if err == nil {
		t.Fatal("NewCommittee() succeeded, want error")
	}
}

func TestNewCommittee_RejectsTooManyValidators(t *testing.T) {
	rng := utils.TestRng()

	weights := map[PublicKey]uint64{}
	for range MaxValidators + 1 {
		weights[GenPublicKey(rng)] = 1
	}

	_, err := NewCommittee(TestChainID, weights)
	if err == nil {
		t.Fatal("NewCommittee() succeeded, want error")
	}
}

func makeEpoch(rng utils.Rng) (*Epoch, []SecretKey) {
	keys := []SecretKey{
		TestSecretKey("heavy"),
		TestSecretKey("light1"),
		TestSecretKey("light2"),
	}
	committee := utils.OrPanic1(NewCommittee(TestChainID, map[PublicKey]uint64{
		keys[0].Public(): 5,
		keys[1].Public(): 1,
		keys[2].Public(): 1,
	}))
	return GenEpochWithCommittee(rng, committee), keys
}

func TestLaneQCVerifyChecksWeight(t *testing.T) {
	rng := utils.TestRng()
	ep, keys := makeEpoch(rng)
	lane := ep.Committee().Lane(keys[0].Public()).OrPanic("keys[0]")
	vote := NewLaneVote(ep.EpochIndex(), NewLaneBlock(TestChainID, lane, 0, GenLaneBlockHeaderHash(rng), GenPayload(rng)).Header())

	heavyOnly := NewLaneQC([]*Signed[*LaneVote]{
		keys[0].Sign(vote),
	})
	require.NoError(t, heavyOnly.Verify(TestChainID, ep))
	lightMajority := NewLaneQC([]*Signed[*LaneVote]{
		keys[1].Sign(vote),
		keys[2].Sign(vote),
	})
	require.Error(t, lightMajority.Verify(TestChainID, ep))
}

func TestPrepareQCVerifyChecksWeight(t *testing.T) {
	rng := utils.TestRng()
	ep, keys := makeEpoch(rng)
	voteProposal := ProposalAt(ep, View{EpochIndex: ep.EpochIndex(), Height: ep.RoadRange().First})
	vote := NewPrepareVote(voteProposal)

	heavyOnly := NewPrepareQC([]*Signed[*PrepareVote]{
		keys[0].Sign(vote),
	})
	require.NoError(t, heavyOnly.Verify(TestChainID, ep, utils.None[*CommitQC]()))
	lightMajority := NewPrepareQC([]*Signed[*PrepareVote]{
		keys[1].Sign(vote),
		keys[2].Sign(vote),
	})
	require.Error(t, lightMajority.Verify(TestChainID, ep, utils.None[*CommitQC]()))
}

func TestPrepareQCVerifyChecksEpochBinding(t *testing.T) {
	rng := utils.TestRng()
	ep, keys := makeEpoch(rng)
	sign := func(p *Proposal) *PrepareQC {
		return NewPrepareQC([]*Signed[*PrepareVote]{keys[0].Sign(NewPrepareVote(p))})
	}

	require.NoError(t, sign(ProposalAt(ep, View{Height: ep.RoadRange().First})).Verify(TestChainID, ep, utils.None[*CommitQC]()))

	wrongEpoch := &Proposal{header: newRoadBlockHeader(TestChainID, ep.EpochIndex()+1, ep.RoadRange().First, utils.None[RoadBlockHeaderHash](), time.Time{}, nil)}
	require.Error(t, sign(wrongEpoch).Verify(TestChainID, ep, utils.None[*CommitQC]()))

	outOfRoads := &Proposal{header: newRoadBlockHeader(TestChainID, ep.EpochIndex(), ep.RoadRange().Next, utils.None[RoadBlockHeaderHash](), time.Time{}, nil)}
	require.Error(t, sign(outOfRoads).Verify(TestChainID, ep, utils.None[*CommitQC]()))
}

func TestCommitQCVerifyChecksEpochBinding(t *testing.T) {
	rng := utils.TestRng()
	ep, keys := makeEpoch(rng)
	sign := func(p *Proposal) *CommitQC {
		return NewCommitQC([]*Signed[*CommitVote]{keys[0].Sign(NewCommitVote(BuildPrepareQC(keys, p)))})
	}

	require.NoError(t, sign(ProposalAt(ep, View{Height: ep.RoadRange().First})).Verify(TestChainID, ep, utils.None[*CommitQC]()))

	wrongEpoch := &Proposal{header: newRoadBlockHeader(TestChainID, ep.EpochIndex()+1, ep.RoadRange().First, utils.None[RoadBlockHeaderHash](), time.Time{}, nil)}
	require.Error(t, sign(wrongEpoch).Verify(TestChainID, ep, utils.None[*CommitQC]()))

	outOfRoads := &Proposal{header: newRoadBlockHeader(TestChainID, ep.EpochIndex(), ep.RoadRange().Next, utils.None[RoadBlockHeaderHash](), time.Time{}, nil)}
	require.Error(t, sign(outOfRoads).Verify(TestChainID, ep, utils.None[*CommitQC]()))
}

func TestCommitQCVerifyChecksWeight(t *testing.T) {
	rng := utils.TestRng()
	ep, keys := makeEpoch(rng)
	voteProposal := ProposalAt(ep, View{EpochIndex: ep.EpochIndex(), Height: ep.RoadRange().First})
	vote := NewCommitVote(BuildPrepareQC(keys, voteProposal))

	heavyOnly := NewCommitQC([]*Signed[*CommitVote]{
		keys[0].Sign(vote),
	})
	require.NoError(t, heavyOnly.Verify(TestChainID, ep, utils.None[*CommitQC]()))
	lightMajority := NewCommitQC([]*Signed[*CommitVote]{
		keys[1].Sign(vote),
		keys[2].Sign(vote),
	})
	require.Error(t, lightMajority.Verify(TestChainID, ep, utils.None[*CommitQC]()))
}

func TestAppQCVerifyChecksWeight(t *testing.T) {
	rng := utils.TestRng()
	ep, keys := makeEpoch(rng)
	vote := NewAppVote(NewAppProposal(TestChainID, ProposalAt(ep, View{EpochIndex: ep.EpochIndex(), Height: ep.RoadRange().First}).View(), GenAppHash(rng)))

	heavyOnly := NewAppQC([]*Signed[*AppVote]{
		keys[0].Sign(vote),
	})
	require.NoError(t, heavyOnly.Verify(TestChainID, ep.Committee()))

	lightMajority := NewAppQC([]*Signed[*AppVote]{
		keys[1].Sign(vote),
		keys[2].Sign(vote),
	})
	require.Error(t, lightMajority.Verify(TestChainID, ep.Committee()))
}

func TestTimeoutQCVerifyChecksEpochBinding(t *testing.T) {
	rng := utils.TestRng()
	ep, keys := makeEpoch(rng)
	prev := utils.Some(CommitQCAt(ep, keys))
	view := View{EpochIndex: ep.EpochIndex(), Height: ep.RoadRange().First + 1}

	correct := NewTimeoutQC([]*FullTimeoutVote{
		NewFullTimeoutVote(TestChainID, keys[0], view, utils.None[*PrepareQC]()),
	})
	require.NoError(t, correct.Verify(TestChainID, ep, prev))

	wrongEpoch := NewTimeoutQC([]*FullTimeoutVote{
		NewFullTimeoutVote(TestChainID, keys[0], View{EpochIndex: ep.EpochIndex() + 1, Height: view.Height}, utils.None[*PrepareQC]()),
	})
	require.Error(t, wrongEpoch.Verify(TestChainID, ep, prev))
}

func TestTimeoutQCVerifyChecksWeight(t *testing.T) {
	rng := utils.TestRng()
	ep, keys := makeEpoch(rng)
	prev := utils.Some(CommitQCAt(ep, keys))
	view := View{EpochIndex: ep.EpochIndex(), Height: ep.RoadRange().First + 1}

	heavyOnly := NewTimeoutQC([]*FullTimeoutVote{
		NewFullTimeoutVote(TestChainID, keys[0], view, utils.None[*PrepareQC]()),
	})
	require.NoError(t, heavyOnly.Verify(TestChainID, ep, prev))

	lightMajority := NewTimeoutQC([]*FullTimeoutVote{
		NewFullTimeoutVote(TestChainID, keys[1], view, utils.None[*PrepareQC]()),
		NewFullTimeoutVote(TestChainID, keys[2], view, utils.None[*PrepareQC]()),
	})
	require.Error(t, lightMajority.Verify(TestChainID, ep, prev))
}

func TestNewCommittee_RejectsEmptyWeights(t *testing.T) {
	_, err := NewCommittee(TestChainID, map[PublicKey]uint64{})
	if err == nil {
		t.Fatal("NewCommittee() succeeded with empty weights, want error")
	}
}

func TestDeriveNext_StayLeaveRejoin(t *testing.T) {
	rng := utils.TestRng()
	a := GenSecretKey(rng).Public()
	b := GenSecretKey(rng).Public()
	c := GenSecretKey(rng).Public()
	d := GenSecretKey(rng).Public()

	requireLanesSorted := func(t *testing.T, committee *Committee) {
		t.Helper()
		lanes := committee.Lanes()
		for i := 1; i < lanes.Len(); i++ {
			require.Less(t, lanes.At(i-1).Compare(lanes.At(i)), 0)
		}
	}

	// Epoch 0: A,B,D join.
	c0, err := NewCommittee(TestChainID, map[PublicKey]uint64{a: 1, b: 1, d: 1})
	require.NoError(t, err)
	require.Equal(t, LaneID{Validator: a, Joined: 0}, c0.Lane(a).OrPanic("a"))
	require.Equal(t, LaneID{Validator: b, Joined: 0}, c0.Lane(b).OrPanic("b"))
	require.Equal(t, LaneID{Validator: d, Joined: 0}, c0.Lane(d).OrPanic("d"))
	require.Equal(t, uint64(1), c0.Weight(a))
	require.Equal(t, uint64(1), c0.Weight(b))
	require.Equal(t, uint64(1), c0.Weight(d))
	require.False(t, c0.HasLane(LaneID{Validator: c, Joined: 0}))
	requireLanesSorted(t, c0)

	// Epoch 1: A, B, D remain (Joined stays 0); A and D weights increase.
	c1, err := c0.DeriveNext(map[PublicKey]uint64{a: 2, b: 1, d: 3}, 1)
	require.NoError(t, err)
	require.Equal(t, LaneID{Validator: a, Joined: 0}, c1.Lane(a).OrPanic("a"))
	require.Equal(t, LaneID{Validator: b, Joined: 0}, c1.Lane(b).OrPanic("b"))
	require.Equal(t, LaneID{Validator: d, Joined: 0}, c1.Lane(d).OrPanic("d"))
	require.Equal(t, uint64(2), c1.Weight(a))
	require.Equal(t, uint64(1), c1.Weight(b))
	require.Equal(t, uint64(3), c1.Weight(d))
	requireLanesSorted(t, c1)

	// Epoch 2: B and D leave; C joins with Joined=2; A remains with weight decreased.
	c2, err := c1.DeriveNext(map[PublicKey]uint64{a: 1, c: 4}, 2)
	require.NoError(t, err)
	require.Equal(t, LaneID{Validator: a, Joined: 0}, c2.Lane(a).OrPanic("a"))
	require.Equal(t, LaneID{Validator: c, Joined: 2}, c2.Lane(c).OrPanic("c"))
	require.Equal(t, uint64(1), c2.Weight(a))
	require.Equal(t, uint64(4), c2.Weight(c))
	require.Equal(t, uint64(0), c2.Weight(b))
	require.False(t, c2.HasLane(LaneID{Validator: b, Joined: 0}))
	require.False(t, c2.HasLane(LaneID{Validator: d, Joined: 0}))
	require.False(t, c2.HasReplica(b))
	requireLanesSorted(t, c2)

	// Epoch 3: D rejoins with Joined=3; C weight decreases; A weight increases.
	c3, err := c2.DeriveNext(map[PublicKey]uint64{a: 5, c: 2, d: 1}, 3)
	require.NoError(t, err)
	require.Equal(t, LaneID{Validator: a, Joined: 0}, c3.Lane(a).OrPanic("a"))
	require.Equal(t, LaneID{Validator: c, Joined: 2}, c3.Lane(c).OrPanic("c"))
	require.Equal(t, LaneID{Validator: d, Joined: 3}, c3.Lane(d).OrPanic("d"))
	require.Equal(t, uint64(5), c3.Weight(a))
	require.Equal(t, uint64(2), c3.Weight(c))
	require.Equal(t, uint64(1), c3.Weight(d))
	require.False(t, c3.HasLane(LaneID{Validator: d, Joined: 0}))
	requireLanesSorted(t, c3)
}

func TestCommitteeConv_RejectsZeroWeight(t *testing.T) {
	rng := utils.TestRng()
	lane := GenLaneID(rng)
	_, err := CommitteeConv.Decode(&pb.Committee{Members: []*pb.EpochMember{{
		LaneId: LaneIDConv.Encode(lane),
		Weight: new(uint64(0)),
	}}})
	require.Error(t, err)
}

func TestCommitteeConv_RejectsDuplicatePublicKey(t *testing.T) {
	rng := utils.TestRng()
	lane := GenLaneID(rng)
	member := &pb.EpochMember{
		LaneId: LaneIDConv.Encode(lane),
		Weight: new(uint64(1)),
	}
	_, err := CommitteeConv.Decode(&pb.Committee{Members: []*pb.EpochMember{member, member}})
	require.Error(t, err)
}

func TestCommitteeConv_PreservesJoined(t *testing.T) {
	rng := utils.TestRng()
	a := GenPublicKey(rng)
	b := GenPublicKey(rng)
	c := GenPublicKey(rng)
	d := GenPublicKey(rng)
	genesis := utils.OrPanic1(NewCommittee(TestChainID, map[PublicKey]uint64{a: 1, c: 3}))
	src := utils.OrPanic1(genesis.DeriveNext(map[PublicKey]uint64{a: 2, b: 4, c: 3}, 4))
	got, err := CommitteeConv.Decode(CommitteeConv.Encode(src))
	require.NoError(t, err)
	require.Equal(t, src.Lane(a).OrPanic("a"), got.Lane(a).OrPanic("a"))
	require.Equal(t, src.Lane(b).OrPanic("b"), got.Lane(b).OrPanic("b"))
	require.Equal(t, src.Lane(c).OrPanic("c"), got.Lane(c).OrPanic("c"))
	require.Equal(t, uint64(2), got.Weight(a))
	require.Equal(t, uint64(4), got.Weight(b))
	require.Equal(t, uint64(3), got.Weight(c))
	require.Equal(t, EpochIndex(4), got.Lane(b).OrPanic("b").Joined)
	require.False(t, got.HasReplica(d))
}
