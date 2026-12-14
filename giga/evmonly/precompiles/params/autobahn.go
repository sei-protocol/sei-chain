package params

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"time"

	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
)

// SubspaceAutobahn is the subspace name for Autobahn epoch consensus parameters.
const SubspaceAutobahn = "autobahn"

// The autobahn subspace's flat keys.
const (
	KeyAutobahnEpochLength   = "epoch_length"
	KeyAutobahnViewTimeout   = "view_timeout"
	KeyAutobahnRoadInterval  = "road_interval"
	KeyAutobahnLaneRangeCap  = "lane_range_cap"
	KeyAutobahnLaneBufferCap = "lane_buffer_cap"
	KeyAutobahnMaxGas        = "max_gas"
	KeyAutobahnMaxGasWanted  = "max_gas_wanted"
	KeyAutobahnMaxTxs        = "max_txs"
)

var autobahnSubspace = subspace{
	name: SubspaceAutobahn,
	slot: slotAutobahn,
	params: []param{
		{key: KeyAutobahnEpochLength, kind: uint64Kind, at: autobahnEpochLength},
		{key: KeyAutobahnViewTimeout, kind: durationKind, at: autobahnViewTimeout},
		{key: KeyAutobahnRoadInterval, kind: durationKind, at: autobahnRoadInterval},
		{key: KeyAutobahnLaneRangeCap, kind: uint64Kind, at: autobahnLaneRangeCap},
		{key: KeyAutobahnLaneBufferCap, kind: uint64Kind, at: autobahnLaneBufferCap},
		// WARNING: lowering max_gas or max_gas_wanted can invalidate lane blocks once
		// receivers check lane block gas against the epoch params. TODO: redesign how
		// these limits change before adding that check.
		{key: KeyAutobahnMaxGas, kind: uint64Kind, at: autobahnMaxGas},
		// WARNING: see max_gas above. TODO: redesign before adding a receiver-side gas check.
		{key: KeyAutobahnMaxGasWanted, kind: uint64Kind, at: autobahnMaxGasWanted},
		{key: KeyAutobahnMaxTxs, kind: uint64Kind, at: autobahnMaxTxs},
	},
	check: checkAutobahn,
}

// Autobahn is ParamsStorage.Autobahn, the Autobahn epoch consensus parameters.
type Autobahn struct {
	EpochLength   uint64 // road blocks per epoch
	ViewTimeout   uint64 // nanoseconds
	RoadInterval  uint64 // nanoseconds
	LaneRangeCap  uint64 // lane blocks per lane per road block
	LaneBufferCap uint64 // buffered lane blocks per lane
	MaxGas        uint64 // gas per lane block
	MaxGasWanted  uint64 // gas per lane block
	MaxTxs        uint64 // transactions per lane block
}

// AutobahnFromEpochParams converts p to its stored params representation.
func AutobahnFromEpochParams(p *atypes.EpochParams) Autobahn {
	return Autobahn{
		EpochLength:   uint64(p.EpochLength()),
		ViewTimeout:   uint64(p.ViewTimeout()),  //nolint:gosec // EpochParams.Build requires positive duration.
		RoadInterval:  uint64(p.RoadInterval()), //nolint:gosec // EpochParams.Build requires positive duration.
		LaneRangeCap:  p.LaneRangeCap(),
		LaneBufferCap: p.LaneBufferCap(),
		MaxGas:        p.MaxGas(),
		MaxGasWanted:  p.MaxGasWanted(),
		MaxTxs:        p.MaxTxs(),
	}
}

// ToEpochParams builds an *atypes.EpochParams from a.
func (a Autobahn) ToEpochParams() (*atypes.EpochParams, error) {
	if a.ViewTimeout > math.MaxInt64 {
		return nil, errors.New("view_timeout overflows int64")
	}
	if a.RoadInterval > math.MaxInt64 {
		return nil, errors.New("road_interval overflows int64")
	}
	return atypes.EpochParamsBuilder{
		EpochLength:   atypes.RoadHeight(a.EpochLength),
		ViewTimeout:   time.Duration(a.ViewTimeout),
		RoadInterval:  time.Duration(a.RoadInterval),
		LaneRangeCap:  a.LaneRangeCap,
		LaneBufferCap: a.LaneBufferCap,
		MaxGas:        a.MaxGas,
		MaxGasWanted:  a.MaxGasWanted,
		MaxTxs:        a.MaxTxs,
	}.Build()
}

// ReadAutobahn returns the autobahn subspace's params. They are all zero until written.
func ReadAutobahn(state StorageReader) Autobahn {
	return autobahnFrom(autobahnSubspace.read(storageWords{state}))
}

// autobahnEpochLengthParam is the param HasAutobahn reads.
var autobahnEpochLengthParam = autobahnSubspace.mustParam(KeyAutobahnEpochLength)

// HasAutobahn reports whether the autobahn subspace's params have been written.
func HasAutobahn(state StorageReader) bool {
	return autobahnSubspace.get(storageWords{state}, autobahnEpochLengthParam).Sign() != 0
}

var errAutobahnWritten = errors.New("autobahn's params are already written")

// WriteAutobahn writes a as the autobahn subspace's params, for genesis, if a is valid
// and they have not been written.
func WriteAutobahn(state precompiles.State, a Autobahn) error {
	if HasAutobahn(state) {
		return errAutobahnWritten
	}
	if err := a.Validate(); err != nil {
		return err
	}
	v := a.values()
	s := newStore(state)
	for _, p := range autobahnSubspace.params {
		autobahnSubspace.set(s, p, v[p.key])
	}
	return nil
}

// checkAutobahn requires the params to pass Autobahn.Validate and to keep epoch_length within
// MaxAutobahnEpochLength. Only governance changes run it, so genesis may set a longer epoch.
func checkAutobahn(v values) error {
	a := autobahnFrom(v)
	if a.EpochLength > MaxAutobahnEpochLength {
		return fmt.Errorf("epoch_length %d exceeds max %d", a.EpochLength, MaxAutobahnEpochLength)
	}
	return a.Validate()
}

func autobahnFrom(v values) Autobahn {
	return Autobahn{
		EpochLength:   v[KeyAutobahnEpochLength].Uint64(),
		ViewTimeout:   v[KeyAutobahnViewTimeout].Uint64(),
		RoadInterval:  v[KeyAutobahnRoadInterval].Uint64(),
		LaneRangeCap:  v[KeyAutobahnLaneRangeCap].Uint64(),
		LaneBufferCap: v[KeyAutobahnLaneBufferCap].Uint64(),
		MaxGas:        v[KeyAutobahnMaxGas].Uint64(),
		MaxGasWanted:  v[KeyAutobahnMaxGasWanted].Uint64(),
		MaxTxs:        v[KeyAutobahnMaxTxs].Uint64(),
	}
}

func (a Autobahn) values() values {
	return values{
		KeyAutobahnEpochLength:   new(big.Int).SetUint64(a.EpochLength),
		KeyAutobahnViewTimeout:   new(big.Int).SetUint64(a.ViewTimeout),
		KeyAutobahnRoadInterval:  new(big.Int).SetUint64(a.RoadInterval),
		KeyAutobahnLaneRangeCap:  new(big.Int).SetUint64(a.LaneRangeCap),
		KeyAutobahnLaneBufferCap: new(big.Int).SetUint64(a.LaneBufferCap),
		KeyAutobahnMaxGas:        new(big.Int).SetUint64(a.MaxGas),
		KeyAutobahnMaxGasWanted:  new(big.Int).SetUint64(a.MaxGasWanted),
		KeyAutobahnMaxTxs:        new(big.Int).SetUint64(a.MaxTxs),
	}
}

// MaxAutobahnEpochLength is the maximum epoch_length governance may set.
const MaxAutobahnEpochLength uint64 = 1_080_000

// Validate checks that a builds a valid *atypes.EpochParams.
func (a Autobahn) Validate() error {
	_, err := a.ToEpochParams()
	return err
}
