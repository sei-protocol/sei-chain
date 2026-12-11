package params

import (
	"errors"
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
		{key: KeyAutobahnMaxGas, kind: uint64Kind, at: autobahnMaxGas},
		{key: KeyAutobahnMaxGasWanted, kind: uint64Kind, at: autobahnMaxGasWanted},
		{key: KeyAutobahnMaxTxs, kind: uint64Kind, at: autobahnMaxTxs},
	},
	check: checkAutobahn,
}

// Autobahn is ParamsStorage.Autobahn, the Autobahn epoch consensus parameters.
type Autobahn struct {
	EpochLength   uint64
	ViewTimeout   uint64
	RoadInterval  uint64
	LaneRangeCap  uint64
	LaneBufferCap uint64
	MaxGas        uint64
	MaxGasWanted  uint64
	MaxTxs        uint64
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
	v := a.values()
	if err := autobahnSubspace.validate(v); err != nil {
		return err
	}
	s := newStore(state)
	for _, p := range autobahnSubspace.params {
		autobahnSubspace.set(s, p, v[p.key])
	}
	return nil
}

// checkAutobahn requires the params to pass Autobahn.Validate.
func checkAutobahn(v values) error {
	return autobahnFrom(v).Validate()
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

// Validate checks that a builds a valid *atypes.EpochParams.
func (a Autobahn) Validate() error {
	_, err := a.ToEpochParams()
	return err
}
