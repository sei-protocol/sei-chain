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

// MaxLaneRangeCap is the hardcoded cap for LaneRangeCap.
const MaxLaneRangeCap = 20

// EpochParamsBuilder builds epoch consensus parameters.
type EpochParamsBuilder struct {
	EpochLength  RoadHeight
	ViewTimeout  time.Duration
	RoadInterval time.Duration
	// LaneRangeCap amortizes both elevated traffic (more frequent lane blocks)
	// and road consensus slow down (less frequent CommitQCs).
	LaneRangeCap uint64
	// LaneBufferCap >= LaneRangeCap.
	LaneBufferCap uint64
	// MaxGas is the maximum estimated gas per lane block.
	MaxGas uint64
	// MaxGasWanted is the maximum gas wanted per lane block.
	MaxGasWanted uint64
	// MaxTxs is the maximum number of transactions per lane block (1..MaxTxsPerLaneBlock).
	MaxTxs uint64
}

// EpochParams contains an epoch's consensus timing and buffering limits.
type EpochParams struct {
	utils.ReadOnly
	p EpochParamsBuilder
}

// ToBuilder converts the epoch parameters to a builder.
func (p *EpochParams) ToBuilder() EpochParamsBuilder { return p.p }

// EpochLength returns the number of road blocks per epoch.
func (p *EpochParams) EpochLength() RoadHeight { return p.p.EpochLength }

// ViewTimeout returns the base consensus view timeout and proposal timestamp window.
func (p *EpochParams) ViewTimeout() time.Duration { return p.p.ViewTimeout }

// RoadInterval returns the target interval between road blocks and non-full lane blocks.
func (p *EpochParams) RoadInterval() time.Duration { return p.p.RoadInterval }

// LaneRangeCap returns the maximum lane-block advance per lane in a road block.
func (p *EpochParams) LaneRangeCap() uint64 { return p.p.LaneRangeCap }

// LaneBufferCap returns the maximum number of buffered blocks per lane.
func (p *EpochParams) LaneBufferCap() uint64 { return p.p.LaneBufferCap }

// MaxGas returns the maximum estimated gas per lane block.
func (p *EpochParams) MaxGas() uint64 { return p.p.MaxGas }

// MaxGasWanted returns the maximum gas wanted per lane block.
func (p *EpochParams) MaxGasWanted() uint64 { return p.p.MaxGasWanted }

// MaxTxs returns the maximum number of transactions per lane block.
func (p *EpochParams) MaxTxs() uint64 { return p.p.MaxTxs }

// MaxEpochLength is the maximum number of road blocks per epoch.
const MaxEpochLength RoadHeight = 1_080_000

// DefaultEpochParams returns the default epoch consensus parameters.
func DefaultEpochParams() *EpochParams {
	return utils.OrPanic1(EpochParamsBuilder{
		EpochLength:   108_000,
		ViewTimeout:   1500 * time.Millisecond,
		RoadInterval:  150 * time.Millisecond,
		LaneRangeCap:  10,
		LaneBufferCap: 40,
		MaxGas:        100_000_000,
		MaxGasWanted:  50_000_000,
		MaxTxs:        MaxTxsPerLaneBlock,
	}.Build())
}

// Build builds the epoch consensus parameters.
func (b EpochParamsBuilder) Build() (*EpochParams, error) {
	if b.EpochLength == 0 || b.EpochLength > MaxEpochLength {
		return nil, fmt.Errorf("epoch_length must be in 1..%d", MaxEpochLength)
	}
	if b.ViewTimeout <= 0 {
		return nil, errors.New("view_timeout must be positive")
	}
	if b.RoadInterval >= b.ViewTimeout {
		return nil, errors.New("road_interval must be shorter than view_timeout")
	}
	if b.RoadInterval <= 0 {
		return nil, errors.New("road_interval must be positive")
	}
	if b.LaneRangeCap == 0 || b.LaneRangeCap > MaxLaneRangeCap {
		return nil, fmt.Errorf("lane_range_cap must be in 1..%d", MaxLaneRangeCap)
	}
	if b.LaneBufferCap < b.LaneRangeCap || b.LaneBufferCap > math.MaxUint64/MaxValidators {
		return nil, errors.New("lane_buffer_cap must be at least lane_range_cap and fit the aggregate lane capacity")
	}
	if b.MaxGas == 0 {
		return nil, errors.New("max_gas must be positive")
	}
	if b.MaxGasWanted == 0 {
		return nil, errors.New("max_gas_wanted must be positive")
	}
	if b.MaxTxs == 0 || b.MaxTxs > MaxTxsPerLaneBlock {
		return nil, fmt.Errorf("max_txs must be in 1..%d", MaxTxsPerLaneBlock)
	}
	return &EpochParams{p: b}, nil
}

// EpochParamsConv converts epoch parameters to and from protobuf records.
var EpochParamsConv = protoutils.Conv[*EpochParams, *pb.EpochParams]{
	Encode: func(p *EpochParams) *pb.EpochParams {
		return &pb.EpochParams{
			EpochLength:   new(uint64(p.EpochLength())),
			ViewTimeout:   new(int64(p.ViewTimeout())),
			RoadInterval:  new(int64(p.RoadInterval())),
			LaneRangeCap:  new(p.LaneRangeCap()),
			LaneBufferCap: new(p.LaneBufferCap()),
			MaxGas:        new(p.MaxGas()),
			MaxGasWanted:  new(p.MaxGasWanted()),
			MaxTxs:        new(p.MaxTxs()),
		}
	},
	Decode: func(p *pb.EpochParams) (*EpochParams, error) {
		if p == nil {
			return nil, errors.New("missing")
		}
		if p.EpochLength == nil || p.ViewTimeout == nil || p.RoadInterval == nil || p.LaneRangeCap == nil || p.LaneBufferCap == nil || p.MaxGas == nil || p.MaxGasWanted == nil || p.MaxTxs == nil {
			return nil, errors.New("epoch params: missing")
		}
		return EpochParamsBuilder{
			EpochLength:   RoadHeight(*p.EpochLength),
			ViewTimeout:   time.Duration(*p.ViewTimeout),
			RoadInterval:  time.Duration(*p.RoadInterval),
			LaneRangeCap:  *p.LaneRangeCap,
			LaneBufferCap: *p.LaneBufferCap,
			MaxGas:        *p.MaxGas,
			MaxGasWanted:  *p.MaxGasWanted,
			MaxTxs:        *p.MaxTxs,
		}.Build()
	},
}

// NewEpoch constructs an epoch starting at first and spanning params.EpochLength() roads.
func NewEpoch(index EpochIndex, first RoadHeight, committee *Committee, params *EpochParams) *Epoch {
	return &Epoch{
		epochIndex: index,
		roads:      RoadRange{First: first, Next: first + params.EpochLength()},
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
	return utils.Clamp[uint64](e.committee.Lanes().Len()) * e.params.LaneRangeCap()
}

// TotalLaneBufferCap returns the epoch's aggregate lane-block buffer capacity.
func (e *Epoch) TotalLaneBufferCap() uint64 {
	return utils.Clamp[uint64](e.committee.Lanes().Len()) * e.params.LaneBufferCap()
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
			Index:     new(uint64(e.epochIndex)),
			Committee: CommitteeConv.Encode(e.committee),
			FirstRoad: new(uint64(e.roads.First)),
			NextRoad:  new(uint64(e.roads.Next)),
			Params:    EpochParamsConv.Encode(e.params),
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
		params, err := EpochParamsConv.DecodeReq(p.Params)
		if err != nil {
			return nil, fmt.Errorf("params: %w", err)
		}
		if roads.Len() != uint64(params.EpochLength()) {
			return nil, errors.New("roads: length does not match epoch_length")
		}
		return NewEpoch(idx, roads.First, committee, params), nil
	},
}
