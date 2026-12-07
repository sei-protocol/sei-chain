package types

import (
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"

	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// EpochIndex is the epoch number.
type EpochIndex uint64

// RoadRange is a half-open road range [First, Next).
type RoadRange struct {
	First RoadHeight
	Next  RoadHeight
}

// EpochRange is a half-open epoch-index range [First, Next).
type EpochRange struct {
	First EpochIndex
	Next  EpochIndex
}

// OpenRoadRange returns a RoadRange covering all road heights from 0.
func OpenRoadRange() RoadRange { return RoadRange{First: 0, Next: utils.Max[RoadHeight]()} }

// Len returns the number of road heights in the range.
func (r RoadRange) Len() uint64 { return uint64(r.Next - r.First) }

func (r RoadRange) Has(height RoadHeight) bool { return r.First <= height && height < r.Next }

func (r EpochRange) Has(idx EpochIndex) bool { return r.First <= idx && idx < r.Next }

// Epoch holds the complete context for a single epoch.
type Epoch struct {
	utils.ReadOnly
	epochIndex EpochIndex
	roads      RoadRange
	committee  *Committee
	params     *EpochParams
}

// MaxLaneOverload is the hardcoded cap for LaneOverload.
const MaxLaneOverload = 20

// EpochParams contains an epoch's consensus timing and buffering limits.
type EpochParams struct {
	utils.ReadOnly
	epochLength  RoadHeight
	viewTimeout  time.Duration
	roadInterval time.Duration
	// LaneOverload amortizes both elevated traffic (more frequent lane blocks)
	// and road consensus slow down (less frequent CommitQCs).
	laneOverload uint64
	// laneBuffer >= laneOverload.
	laneBuffer uint64
}

// NewEpochParams returns immutable epoch consensus parameters.
func NewEpochParams(epochLength RoadHeight, viewTimeout, roadInterval time.Duration, laneOverload, laneBuffer uint64) *EpochParams {
	return &EpochParams{epochLength: epochLength, viewTimeout: viewTimeout, roadInterval: roadInterval, laneOverload: laneOverload, laneBuffer: laneBuffer}
}

// EpochLength returns the number of road blocks per epoch.
func (p *EpochParams) EpochLength() RoadHeight { return p.epochLength }

// ViewTimeout returns the base consensus view timeout and proposal timestamp window.
func (p *EpochParams) ViewTimeout() time.Duration { return p.viewTimeout }

// RoadInterval returns the target interval between road blocks and non-full lane blocks.
func (p *EpochParams) RoadInterval() time.Duration { return p.roadInterval }

// LaneOverload returns the maximum lane-block advance per lane in a road block.
func (p *EpochParams) LaneOverload() uint64 { return p.laneOverload }

// LaneBuffer returns the maximum number of buffered blocks per lane.
func (p *EpochParams) LaneBuffer() uint64 { return p.laneBuffer }

// DefaultEpochParams returns the default epoch consensus parameters.
func DefaultEpochParams() *EpochParams {
	return NewEpochParams(108_000, 1500*time.Millisecond, 200*time.Millisecond, 10, 60)
}

// Validate checks the epoch consensus parameters.
func (p *EpochParams) Validate() error {
	if p.epochLength == 0 {
		return errors.New("epoch_length must be positive")
	}
	if p.viewTimeout <= 0 {
		return errors.New("view_timeout must be positive")
	}
	if p.roadInterval >= p.viewTimeout {
		return errors.New("road_interval must be shorter than view_timeout")
	}
	if p.roadInterval <= 0 {
		return errors.New("road_interval must be positive")
	}
	if p.laneOverload == 0 || p.laneOverload > MaxLaneOverload {
		return fmt.Errorf("lane_overload must be in 1..%d", MaxLaneOverload)
	}
	if p.laneBuffer < p.laneOverload || p.laneBuffer > math.MaxUint64/MaxValidators {
		return errors.New("lane_buffer must be at least lane_overload and fit the aggregate lane buffer")
	}
	return nil
}

// NewEpoch constructs an Epoch with params.
func NewEpoch(index EpochIndex, roads RoadRange, committee *Committee, params *EpochParams) *Epoch {
	return &Epoch{
		epochIndex: index,
		roads:      roads,
		committee:  committee,
		params:     params,
	}
}

// Params returns the epoch's consensus parameters.
func (e *Epoch) Params() *EpochParams {
	return e.params
}

// MaxLaneBlocksInProposal returns the maximum total lane blocks in a road proposal.
func (e *Epoch) MaxLaneBlocksInProposal() uint64 {
	return utils.Clamp[uint64](e.committee.Lanes().Len()) * e.params.LaneOverload()
}

// MaxBufferedLaneBlocks returns the epoch's aggregate lane-block buffer capacity.
func (e *Epoch) MaxBufferedLaneBlocks() uint64 {
	return utils.Clamp[uint64](e.committee.Lanes().Len()) * e.params.LaneBuffer()
}

func (e *Epoch) EpochIndex() EpochIndex { return e.epochIndex }
func (e *Epoch) RoadRange() RoadRange   { return e.roads }
func (e *Epoch) Committee() *Committee  { return e.committee }

// IsClosed reports whether the lane's previous membership period has ended in
// this epoch: Joined is strictly before this epoch and the lane is absent from
// this committee.
func (e *Epoch) IsClosed(lane LaneID) bool {
	return lane.Joined < e.epochIndex && !e.committee.HasLane(lane)
}

// EpochConv converts epochs to and from protobuf records.
var EpochConv = protoutils.Conv[*Epoch, *pb.Epoch]{
	Encode: func(e *Epoch) *pb.Epoch {
		return &pb.Epoch{
			Index:        new(uint64(e.epochIndex)),
			EpochLength:  new(uint64(e.params.EpochLength())),
			Committee:    CommitteeConv.Encode(e.committee),
			FirstRoad:    new(uint64(e.roads.First)),
			NextRoad:     new(uint64(e.roads.Next)),
			RoadInterval: new(int64(e.params.RoadInterval())),
			ViewTimeout:  new(int64(e.params.ViewTimeout())),
			LaneOverload: new(e.params.LaneOverload()),
			LaneBuffer:   new(e.params.LaneBuffer()),
		}
	},
	Decode: func(p *pb.Epoch) (*Epoch, error) {
		if p == nil {
			return nil, errors.New("missing")
		}
		if p.Index == nil {
			return nil, errors.New("index: missing")
		}
		if p.FirstRoad == nil || p.NextRoad == nil {
			return nil, errors.New("roads: missing")
		}
		roads := RoadRange{First: RoadHeight(*p.FirstRoad), Next: RoadHeight(*p.NextRoad)}
		if roads.First >= roads.Next {
			return nil, errors.New("roads: empty or reversed range")
		}
		committee, err := CommitteeConv.DecodeReq(p.Committee)
		if err != nil {
			return nil, fmt.Errorf("committee: %w", err)
		}
		idx := EpochIndex(*p.Index)
		for lane := range committee.Lanes().All() {
			if lane.Joined > idx {
				return nil, fmt.Errorf("member joined epoch %d after committee epoch %d", lane.Joined, idx)
			}
		}
		if p.EpochLength == nil || p.ViewTimeout == nil || p.RoadInterval == nil || p.LaneOverload == nil || p.LaneBuffer == nil {
			return nil, errors.New("epoch params: missing")
		}
		e := NewEpoch(idx, roads, committee, NewEpochParams(RoadHeight(*p.EpochLength), time.Duration(*p.ViewTimeout), time.Duration(*p.RoadInterval), *p.LaneOverload, *p.LaneBuffer))
		if err := e.params.Validate(); err != nil {
			return nil, err
		}
		return e, nil
	},
}
