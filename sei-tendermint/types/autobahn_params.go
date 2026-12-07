package types

import (
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"

	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	jsonutil "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/json"
)

// AutobahnParams contains optional overrides for Autobahn's genesis parameters.
type AutobahnParams struct {
	// ViewTimeout is the base consensus view timeout and proposal timestamp window.
	ViewTimeout utils.Option[jsonutil.Duration] `json:"view_timeout,omitzero"`
	// RoadInterval is the target interval between road blocks and non-full lane blocks.
	RoadInterval utils.Option[jsonutil.Duration] `json:"road_interval,omitzero"`
	// LaneOverload is the maximum lane-block advance per lane in a road block.
	LaneOverload utils.Option[jsonutil.Uint64] `json:"lane_overload,omitzero"`
	// LaneBuffer is the maximum number of buffered blocks per lane.
	LaneBuffer utils.Option[jsonutil.Uint64] `json:"lane_buffer,omitzero"`
	// EpochLength is the number of road blocks per epoch.
	EpochLength utils.Option[jsonutil.Uint64] `json:"epoch_length,omitzero"`
	// Deprecated: use RoadInterval. This field is ignored.
	MinRoadBlockInterval utils.Option[jsonutil.Duration] `json:"min_road_block_interval,omitzero"`
	// Deprecated: use RoadInterval. This field is ignored.
	LaneBlockInterval utils.Option[jsonutil.Duration] `json:"lane_block_interval,omitzero"`
}

// GetEpochParams returns the effective epoch consensus parameters.
func (p AutobahnParams) GetEpochParams() *atypes.EpochParams {
	defaults := atypes.DefaultEpochParams()
	return atypes.NewEpochParams(
		atypes.RoadHeight(p.EpochLength.Or(jsonutil.Uint64(defaults.EpochLength()))),
		p.ViewTimeout.Or(jsonutil.Duration(defaults.ViewTimeout())).Duration(),
		p.RoadInterval.Or(jsonutil.Duration(defaults.RoadInterval())).Duration(),
		uint64(p.LaneOverload.Or(jsonutil.Uint64(defaults.LaneOverload()))),
		uint64(p.LaneBuffer.Or(jsonutil.Uint64(defaults.LaneBuffer()))),
	)
}

// Validate checks the effective Autobahn parameters and their timing constraints.
func (p AutobahnParams) Validate() error {
	return p.GetEpochParams().Validate()
}
