package types

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"slices"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	"github.com/holiman/uint256"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/im"
)

// Committee represents the consensus committee.
// Lanes carry membership (validator + joined); weights are voting stake.
type Committee struct {
	chainID     abevm.ChainID
	validators  im.Slice[PublicKey] // ordered list
	laneIDs     im.Slice[LaneID]    // same order as validators
	lanes       map[PublicKey]LaneID
	weights     map[PublicKey]uint64
	totalWeight uint64
}

const MaxValidators = 100

// ChainID returns the chain ID of the chain the committee validates.
func (c *Committee) ChainID() abevm.ChainID { return c.chainID }

func (c *Committee) HasReplica(k PublicKey) bool {
	_, ok := c.weights[k]
	return ok
}

func (c *Committee) HasLane(l LaneID) bool {
	got, ok := c.lanes[l.Validator]
	return ok && got.Joined == l.Joined
}

func (c *Committee) Lane(v PublicKey) utils.Option[LaneID] {
	lane, ok := c.lanes[v]
	if !ok {
		return utils.None[LaneID]()
	}
	return utils.Some(lane)
}

func (c *Committee) Lanes() im.Slice[LaneID] {
	return c.laneIDs
}

// Deterministic random oracle selecting a replica with probability proportional to the weight.
// Walks validators membership order so seed → PublicKey is network-wide deterministic.
func (c *Committee) randomReplica(seed []byte) PublicKey {
	h := sha256.Sum256(seed[:])
	var x, total uint256.Int
	x.SetBytes32(h[:])
	total.SetUint64(c.totalWeight)
	y := x.Mod(&x, &total).Uint64()
	// TODO(gprusak): this can be optimized to O(1) lookup
	for k := range c.validators.All() {
		w := c.weights[k]
		if y < w {
			return k
		}
		y -= w
	}
	panic("unreachable")
}

// Weight of validator k.
func (c *Committee) Weight(k PublicKey) uint64 { return c.weights[k] }

// Leader for the consensus round with the given index.
func (c *Committee) Leader(view View) PublicKey {
	// TODO(gprusak): this needs domain separation.
	d := binary.BigEndian.AppendUint64(nil, uint64(view.Height))
	d = binary.BigEndian.AppendUint64(d, uint64(view.Number))
	return c.randomReplica(d)
}

// Faulty is the maximal total weight of faulty replicas that consensus can tolerate.
func (c *Committee) Faulty() uint64 {
	// 3f < N
	return (c.totalWeight - 1) / 3
}

// CommitQuorum is the weight of the quorum required for CommitQC.
func (c *Committee) CommitQuorum() uint64 {
	return c.totalWeight - c.Faulty()
}

// AppQuorum is the weight of the quorum required for AppQC.
func (c *Committee) AppQuorum() uint64 {
	// This needs to be in range (c.Faulty(), c.CommitQuorum()]
	return c.CommitQuorum()
}

// PrepareQuorum is the weight of the quorum required for PrepareQC.
func (c *Committee) PrepareQuorum() uint64 {
	return c.CommitQuorum()
}

// TimeoutQuorum is the size of the quorum required for TimeoutQC.
func (c *Committee) TimeoutQuorum() uint64 {
	return c.CommitQuorum()
}

// LaneQuorum is the weight of the quorum required for LaneQC.
func (c *Committee) LaneQuorum() uint64 {
	return c.Faulty() + 1
}

// NewCommittee is genesis: Joined = 0 for every member.
func NewCommittee(chainID abevm.ChainID, weights map[PublicKey]uint64) (*Committee, error) {
	return newCommittee(chainID, nil, weights, 0)
}

// Equal reports whether c and other have the same chain ID, validators, join epochs, and weights.
func (c *Committee) Equal(other *Committee) bool {
	return c.chainID == other.chainID && maps.Equal(c.weights, other.weights) && maps.Equal(c.lanes, other.lanes)
}

var CommitteeConv = protoutils.Conv[*Committee, *pb.Committee]{
	Encode: func(c *Committee) *pb.Committee {
		record := &pb.Committee{ChainId: new(uint64(c.chainID)), Members: make([]*pb.EpochMember, 0, c.Lanes().Len())}
		for lane := range c.Lanes().All() {
			record.Members = append(record.Members, &pb.EpochMember{
				LaneId: LaneIDConv.Encode(lane),
				Weight: new(c.Weight(lane.Validator)),
			})
		}
		return record
	},
	Decode: func(record *pb.Committee) (*Committee, error) {
		if record == nil {
			return nil, errors.New("missing")
		}
		if record.ChainId == nil {
			return nil, errors.New("chain_id: missing")
		}
		weights := make(map[PublicKey]uint64, len(record.Members))
		lanes := make(map[PublicKey]LaneID, len(record.Members))
		for i, member := range record.Members {
			if member == nil {
				return nil, fmt.Errorf("member %d: missing", i)
			}
			if member.Weight == nil {
				return nil, fmt.Errorf("member %d weight: missing", i)
			}
			if *member.Weight == 0 {
				return nil, fmt.Errorf("member %d weight is 0", i)
			}
			lane, err := LaneIDConv.DecodeReq(member.LaneId)
			if err != nil {
				return nil, fmt.Errorf("members[%d].lane_id: %w", i, err)
			}
			validator := lane.Validator
			if _, ok := weights[validator]; ok {
				return nil, fmt.Errorf("duplicate public key %s", validator)
			}
			weights[validator] = *member.Weight
			lanes[validator] = lane
		}
		return newCommittee(abevm.ChainID(*record.ChainId), lanes, weights, 0)
	},
}

// DeriveNext builds the committee for epoch e>0 from this committee:
// validators that remain keep Joined; new members get Joined = e.
func (c *Committee) DeriveNext(weights map[PublicKey]uint64, e EpochIndex) (*Committee, error) {
	if e <= 0 {
		return nil, errors.New("DeriveNext: epoch must be > 0")
	}
	return newCommittee(c.chainID, c.lanes, weights, e)
}

// newCommittee builds a committee of chainID from weights for epoch e.
// prev is the prior epoch's lanes (nil for genesis).
//
// Weight handling: drop zero-weights, sum stake (error on overflow or empty total),
// reject more than MaxValidators members.
func newCommittee(chainID abevm.ChainID, prev map[PublicKey]LaneID, weights map[PublicKey]uint64, e EpochIndex) (*Committee, error) {
	weights = maps.Clone(weights)
	totalWeight := uint64(0)
	for k, w := range weights {
		if w == 0 {
			delete(weights, k)
			continue
		}
		if utils.Max[uint64]()-totalWeight < w {
			return nil, fmt.Errorf("total weight overflow")
		}
		totalWeight += w
	}
	if totalWeight == 0 {
		return nil, errors.New("total weight is 0")
	}
	if len(weights) > MaxValidators {
		return nil, fmt.Errorf("too many validators: got %d, want <= %d", len(weights), MaxValidators)
	}

	lanes := make(map[PublicKey]LaneID, len(weights))
	for v := range weights {
		if old, ok := prev[v]; ok {
			lanes[v] = old
		} else {
			lanes[v] = LaneID{Validator: v, Joined: e}
		}
	}
	validators := slices.Collect(maps.Keys(lanes))
	slices.SortFunc(validators, PublicKey.Compare)
	laneIDs := make([]LaneID, len(validators))
	for i, v := range validators {
		laneIDs[i] = lanes[v]
	}
	return &Committee{
		chainID:     chainID,
		validators:  im.NewSlice(validators),
		laneIDs:     im.NewSlice(laneIDs),
		lanes:       lanes,
		weights:     weights,
		totalWeight: totalWeight,
	}, nil
}
