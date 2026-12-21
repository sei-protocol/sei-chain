package p2p

import (
	"fmt"
	"math"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/scope"
)

// laneRingSizes are the committee sizes that the lane ring spread test and benchmarks use.
var laneRingSizes = []int{40, 100}

func genLaneSeed(rng utils.Rng) laneSeed {
	return laneSeed(utils.GenBytes(rng, len(laneSeed{})))
}

func genSenders(rng utils.Rng, n int) []common.Address {
	return rng.GenSliceN(n, func(rng utils.Rng) common.Address {
		return common.BytesToAddress(utils.GenBytes(rng, common.AddressLength))
	})
}

// genEqualStakeCommittee returns a committee of n random validators that all have weight 1.
func genEqualStakeCommittee(rng utils.Rng, n int) *atypes.Committee {
	weights := make(map[atypes.PublicKey]uint64, n)
	for range n {
		weights[atypes.GenPublicKey(rng)] = 1
	}
	return utils.OrPanic1(atypes.NewCommittee(atypes.TestChainID, weights))
}

// committeeWithout returns committee c without validator v.
func committeeWithout(c *atypes.Committee, v atypes.PublicKey) *atypes.Committee {
	weights := map[atypes.PublicKey]uint64{}
	for lane := range c.Lanes().All() {
		if lane.Validator != v {
			weights[lane.Validator] = c.Weight(lane.Validator)
		}
	}
	return utils.OrPanic1(atypes.NewCommittee(atypes.TestChainID, weights))
}

// committeeWith returns committee c with validator v added at weight 1.
func committeeWith(c *atypes.Committee, v atypes.PublicKey) *atypes.Committee {
	weights := map[atypes.PublicKey]uint64{v: 1}
	for lane := range c.Lanes().All() {
		weights[lane.Validator] = c.Weight(lane.Validator)
	}
	return utils.OrPanic1(atypes.NewCommittee(atypes.TestChainID, weights))
}

// committeeWithWeightsPlusOne returns committee c with each weight raised by one.
func committeeWithWeightsPlusOne(c *atypes.Committee) *atypes.Committee {
	weights := map[atypes.PublicKey]uint64{}
	for lane := range c.Lanes().All() {
		weights[lane.Validator] = c.Weight(lane.Validator) + 1
	}
	return utils.OrPanic1(atypes.NewCommittee(atypes.TestChainID, weights))
}

// lanesOf returns the validators of c, except down, as a lane map for Pick.
func lanesOf(c *atypes.Committee, down ...atypes.PublicKey) map[atypes.PublicKey]struct{} {
	lanes := map[atypes.PublicKey]struct{}{}
	for lane := range c.Lanes().All() {
		lanes[lane.Validator] = struct{}{}
	}
	for _, v := range down {
		delete(lanes, v)
	}
	return lanes
}

// pickLanes returns the lane that r picks for each sender among lanes.
func pickLanes(r *laneRing, senders []common.Address, lanes map[atypes.PublicKey]struct{}) []atypes.PublicKey {
	picked := make([]atypes.PublicKey, len(senders))
	for i, s := range senders {
		picked[i] = r.Pick(s, lanes).OrPanic("no lane in lanes")
	}
	return picked
}

func TestLaneRing_SameInputsGiveSameLane(t *testing.T) {
	rng := utils.TestRng()
	c, _ := atypes.GenCommittee(rng, 40)
	seed := genLaneSeed(rng)
	senders := genSenders(rng, 1000)

	got := pickLanes(newLaneRing(seed, c), senders, lanesOf(c))

	require.Equal(t, got, pickLanes(newLaneRing(seed, c), senders, lanesOf(c)))
}

func TestLaneRing_SeedsMapSendersIndependently(t *testing.T) {
	rng := utils.TestRng()
	const n = 40
	c, _ := atypes.GenCommittee(rng, n)
	senders := genSenders(rng, 20000)

	a := pickLanes(newLaneRing(genLaneSeed(rng), c), senders, lanesOf(c))
	b := pickLanes(newLaneRing(genLaneSeed(rng), c), senders, lanesOf(c))

	// Independent mappings agree on about 1/n of the senders.
	same := 0
	for i := range senders {
		if a[i] == b[i] {
			same++
		}
	}
	require.Less(t, float64(same)/float64(len(senders)), 2.0/n)
}

func TestLaneRing_SpreadsSendersEvenly(t *testing.T) {
	for _, n := range laneRingSizes {
		t.Run(fmt.Sprintf("N=%d", n), func(t *testing.T) {
			rng := utils.TestRng()
			c, _ := atypes.GenCommittee(rng, n)
			senders := genSenders(rng, 200000)

			lanes := pickLanes(newLaneRing(genLaneSeed(rng), c), senders, lanesOf(c))

			counts := map[atypes.PublicKey]int{}
			for _, l := range lanes {
				counts[l]++
			}
			avg := float64(len(senders)) / float64(n)
			variance := 0.0
			for lane := range c.Lanes().All() {
				d := float64(counts[lane.Validator])/avg - 1
				variance += d * d
			}
			require.Less(t, math.Sqrt(variance/float64(n)), 0.10)
		})
	}
}

func TestLaneRing_LeavingValidatorMovesOnlyItsSenders(t *testing.T) {
	rng := utils.TestRng()
	c, _ := atypes.GenCommittee(rng, 40)
	seed := genLaneSeed(rng)
	senders := genSenders(rng, 20000)
	gone := c.Lanes().At(7).Validator

	before := pickLanes(newLaneRing(seed, c), senders, lanesOf(c))
	after := pickLanes(newLaneRing(seed, committeeWithout(c, gone)), senders, lanesOf(c, gone))

	for i := range senders {
		if before[i] != gone {
			require.Equal(t, before[i], after[i])
		}
	}
}

func TestLaneRing_JoiningValidatorTakesSendersOnlyForItself(t *testing.T) {
	rng := utils.TestRng()
	c, _ := atypes.GenCommittee(rng, 40)
	seed := genLaneSeed(rng)
	senders := genSenders(rng, 20000)
	joined := atypes.GenPublicKey(rng)

	before := pickLanes(newLaneRing(seed, c), senders, lanesOf(c))
	after := pickLanes(newLaneRing(seed, committeeWith(c, joined)), senders, lanesOf(committeeWith(c, joined)))

	for i := range senders {
		if after[i] != joined {
			require.Equal(t, before[i], after[i])
		}
	}
}

func TestLaneRing_UnreachableLaneMovesOnlyItsSenders(t *testing.T) {
	rng := utils.TestRng()
	c, _ := atypes.GenCommittee(rng, 40)
	seed := genLaneSeed(rng)
	r := newLaneRing(seed, c)
	senders := genSenders(rng, 20000)
	down := c.Lanes().At(3).Validator

	before := pickLanes(r, senders, lanesOf(c))
	after := pickLanes(r, senders, lanesOf(c, down))

	for i := range senders {
		require.NotEqual(t, down, after[i])
		if before[i] != down {
			require.Equal(t, before[i], after[i])
		}
	}
	// An unreachable lane sends each of its senders where the ring without that
	// lane's validator sends it.
	want := pickLanes(newLaneRing(seed, committeeWithout(c, down)), senders, lanesOf(c, down))
	for i := range senders {
		require.Equal(t, want[i], after[i], "sender %v", senders[i])
	}
}

func TestLaneRing_UnreachableLanesSendSendersWhereTheRingWithoutThemDoes(t *testing.T) {
	rng := utils.TestRng()
	const n = 40
	c, _ := atypes.GenCommittee(rng, n)
	seed := genLaneSeed(rng)
	r := newLaneRing(seed, c)
	senders := genSenders(rng, 20000)

	for _, k := range []int{2, n / 3, n - 1} {
		t.Run(fmt.Sprintf("down=%d", k), func(t *testing.T) {
			order := make([]int, n)
			for i := range order {
				order[i] = i
			}
			rng.Shuffle(n, func(i, j int) { order[i], order[j] = order[j], order[i] })
			var down []atypes.PublicKey
			without := c
			for _, i := range order[:k] {
				v := c.Lanes().At(i).Validator
				down = append(down, v)
				without = committeeWithout(without, v)
			}
			ref := newLaneRing(seed, without)
			up := lanesOf(c, down...)

			for _, s := range senders {
				require.Equal(t, ref.Pick(s, up), r.Pick(s, up))
			}
		})
	}
}

func TestLaneRing_NoLaneInLanesGivesNone(t *testing.T) {
	rng := utils.TestRng()
	c, _ := atypes.GenCommittee(rng, 10)
	r := newLaneRing(genLaneSeed(rng), c)

	got := r.Pick(genSenders(rng, 1)[0], map[atypes.PublicKey]struct{}{})

	require.False(t, got.IsPresent())
}

func TestLaneRing_MatchesOnlyCommitteesWithItsValidators(t *testing.T) {
	rng := utils.TestRng()
	c, _ := atypes.GenCommittee(rng, 40)
	r := newLaneRing(genLaneSeed(rng), c)
	v := c.Lanes().At(5).Validator

	require.True(t, r.MatchesValidators(committeeWithWeightsPlusOne(c)))
	require.False(t, r.MatchesValidators(committeeWithout(c, v)))
	require.False(t, r.MatchesValidators(committeeWith(c, atypes.GenPublicKey(rng))))
	require.False(t, r.MatchesValidators(committeeWith(committeeWithout(c, v), atypes.GenPublicKey(rng))))

	// A change at the end of the key order leaves every earlier lane in place.
	last := c.Lanes().At(c.Lanes().Len() - 1).Validator
	after := atypes.GenPublicKey(rng)
	for after.Compare(last) <= 0 {
		after = atypes.GenPublicKey(rng)
	}
	require.False(t, r.MatchesValidators(committeeWith(c, after)))
	require.False(t, r.MatchesValidators(committeeWithout(c, last)))
}

// epochOf returns epoch index with committee c.
func epochOf(index atypes.EpochIndex, c *atypes.Committee) *atypes.Epoch {
	return atypes.NewEpoch(index, 0, c, atypes.DefaultEpochParams())
}

func TestLaneRingCache_RebuildsOnlyWhenValidatorsChange(t *testing.T) {
	rng := utils.TestRng()
	c, _ := atypes.GenCommittee(rng, 10)
	reweighted := committeeWithWeightsPlusOne(c)
	changed := committeeWithout(c, c.Lanes().At(0).Validator)
	seed := genLaneSeed(rng)
	cache := newLaneRingCache(seed)

	// An epoch builds once, also when the caller passes another Epoch object for
	// it, and a next epoch with the same validators and other weights reuses that
	// build.
	first := cache.ForEpoch(epochOf(0, c))
	require.Equal(t, newLaneRing(seed, c), first)
	require.True(t, first == cache.ForEpoch(epochOf(0, c)), "epoch 0 was built again")
	require.True(t, first == cache.ForEpoch(epochOf(1, reweighted)), "same validators got a new ring")
	// An epoch with other validators builds again.
	require.Equal(t, newLaneRing(seed, changed), cache.ForEpoch(epochOf(2, changed)))
}

func TestLaneRingCache_PreviousEpochKeepsItsRing(t *testing.T) {
	rng := utils.TestRng()
	c1, _ := atypes.GenCommittee(rng, 10)
	c2 := committeeWithout(c1, c1.Lanes().At(0).Validator)
	cache := newLaneRingCache(genLaneSeed(rng))

	first := cache.ForEpoch(epochOf(0, c1))
	second := cache.ForEpoch(epochOf(1, c2))
	require.True(t, first != second, "other validators reused the ring")

	// A caller that still holds the epoch before the latest one gets its ring
	// without a build.
	require.True(t, first == cache.ForEpoch(epochOf(0, c1)), "previous epoch was built again")
	require.True(t, second == cache.ForEpoch(epochOf(1, c2)), "latest epoch was built again")
}

func TestLaneRingCache_SimultaneousCallersBuildOnce(t *testing.T) {
	rng := utils.TestRng()
	oldCommittee, _ := atypes.GenCommittee(rng, 100)
	old := epochOf(0, oldCommittee)
	e := epochOf(1, committeeWithout(oldCommittee, oldCommittee.Lanes().At(0).Validator))
	cache := newLaneRingCache(genLaneSeed(rng))
	oldRing := cache.ForEpoch(old)
	gate := make(chan struct{})
	got := make([]*laneRing, 32)

	// The callers wait at the gate, so they ask for the new epoch together.
	err := scope.Parallel(func(s scope.ParallelScope) error {
		for i := range got {
			s.Spawn(func() error {
				if _, _, err := utils.RecvOrClosed(t.Context(), gate); err != nil {
					return err
				}
				got[i] = cache.ForEpoch(e)
				return nil
			})
		}
		close(gate)
		return nil
	})
	require.NoError(t, err)
	// Each build returns a new ring to its caller, so one ring means one build.
	for i, r := range got {
		require.True(t, r == got[0], "caller %d got another ring", i)
	}
	// The callers that waited for the build kept the old epoch's ring.
	require.True(t, oldRing == cache.ForEpoch(old), "old epoch was built again")
}

func TestLaneRingCache_ConcurrentLookups(t *testing.T) {
	rng := utils.TestRng()
	c1, _ := atypes.GenCommittee(rng, 10)
	c2 := committeeWithout(c1, c1.Lanes().At(0).Validator)
	e1, e2 := epochOf(0, c1), epochOf(1, c2)
	seed := genLaneSeed(rng)
	cache := newLaneRingCache(seed)
	senders := genSenders(rng, 100)
	// lanes holds every lane of both epochs, because c2 is c1 without one validator.
	lanes := lanesOf(c1)
	want1 := pickLanes(newLaneRing(seed, c1), senders, lanes)
	want2 := pickLanes(newLaneRing(seed, c2), senders, lanes)
	const workers = 8
	rings := make([]map[atypes.EpochIndex]map[*laneRing]bool, workers)

	// Lookups from eight goroutines alternate between two epochs. Each lookup
	// must use its own epoch's committee, and the cache builds each epoch once.
	err := scope.Parallel(func(s scope.ParallelScope) error {
		for w := range workers {
			rings[w] = map[atypes.EpochIndex]map[*laneRing]bool{e1.EpochIndex(): {}, e2.EpochIndex(): {}}
			s.Spawn(func() error {
				for i, sender := range senders {
					e, want := e1, want1
					if (i+w)%2 == 1 {
						e, want = e2, want2
					}
					r := cache.ForEpoch(e)
					rings[w][e.EpochIndex()][r] = true
					if got := r.Pick(sender, lanes).OrPanic("no lane"); got != want[i] {
						return fmt.Errorf("sender %d: lane %v, want %v", i, got, want[i])
					}
				}
				return nil
			})
		}
		return nil
	})
	require.NoError(t, err)
	// Each build returns a new ring to its caller, so one ring per epoch means one
	// build per epoch.
	for _, e := range []*atypes.Epoch{e1, e2} {
		seen := map[*laneRing]bool{}
		for _, perWorker := range rings {
			for r := range perWorker[e.EpochIndex()] {
				seen[r] = true
			}
		}
		require.Equal(t, 1, len(seen), "rings of epoch %v", e.EpochIndex())
	}
}

func BenchmarkLaneRingBuild(b *testing.B) {
	for _, n := range laneRingSizes {
		b.Run(fmt.Sprintf("N=%d", n), func(b *testing.B) {
			rng := utils.TestRng()
			c := genEqualStakeCommittee(rng, n)
			seed := genLaneSeed(rng)
			b.ReportAllocs()
			var r *laneRing
			for b.Loop() {
				r = newLaneRing(seed, c)
			}
			b.ReportMetric(float64(len(r.positions)*8+len(r.owners)), "ring-bytes")
		})
	}
}

// BenchmarkLaneLookup measures a lane ring lookup with 0, 1, a third, and all
// but one of the lanes unreachable.
func BenchmarkLaneLookup(b *testing.B) {
	for _, n := range laneRingSizes {
		rng := utils.TestRng()
		c := genEqualStakeCommittee(rng, n)
		r := newLaneRing(genLaneSeed(rng), c)
		senders := genSenders(rng, 1024)

		for _, dc := range []struct {
			name  string
			nDown int
		}{
			{"all-up", 0},
			{"one-down", 1},
			{"third-down", n / 3},
			{"all-but-one-down", n - 1},
		} {
			var down []atypes.PublicKey
			for i := range dc.nDown {
				down = append(down, c.Lanes().At(i).Validator)
			}
			up := lanesOf(c, down...)
			b.Run(fmt.Sprintf("ring-%s/N=%d", dc.name, n), func(b *testing.B) {
				b.ReportAllocs()
				i := 0
				for b.Loop() {
					r.Pick(senders[i%len(senders)], up)
					i++
				}
			})
		}
	}
}
