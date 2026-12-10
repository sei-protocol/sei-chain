package types

import (
	"errors"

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
	// LaneRangeCap is the maximum lane-block advance per lane in a road block.
	LaneRangeCap utils.Option[jsonutil.Uint64] `json:"lane_range_cap,omitzero"`
	// LaneBufferCap is the maximum number of buffered blocks per lane.
	LaneBufferCap utils.Option[jsonutil.Uint64] `json:"lane_buffer_cap,omitzero"`
	// DefaultEpochLength is the number of road blocks per epoch before any epoch-length override.
	DefaultEpochLength utils.Option[jsonutil.Uint64] `json:"default_epoch_length,omitzero"`
	// Deprecated: renamed to DefaultEpochLength. Setting it is rejected by Validate.
	EpochLength utils.Option[jsonutil.Uint64] `json:"epoch_length,omitzero"`
	// MaxGas is the maximum estimated gas per lane block.
	MaxGas utils.Option[jsonutil.Uint64] `json:"max_gas,omitzero"`
	// MaxGasWanted is the maximum gas wanted per lane block.
	MaxGasWanted utils.Option[jsonutil.Uint64] `json:"max_gas_wanted,omitzero"`
	// MaxTxs is the maximum number of transactions per lane block.
	MaxTxs utils.Option[jsonutil.Uint64] `json:"max_txs,omitzero"`
	// Deprecated: use RoadInterval. This field is ignored.
	MinRoadBlockInterval utils.Option[jsonutil.Duration] `json:"min_road_block_interval,omitzero"`
	// Deprecated: use RoadInterval. This field is ignored.
	LaneBlockInterval utils.Option[jsonutil.Duration] `json:"lane_block_interval,omitzero"`
}

// GetEpochParams returns the effective epoch consensus parameters.
func (p AutobahnParams) GetEpochParams() (*atypes.EpochParams, error) {
	defaults := atypes.DefaultEpochParams()
	return atypes.EpochParamsBuilder{
		ViewTimeout:   p.ViewTimeout.Or(jsonutil.Duration(defaults.ViewTimeout())).Duration(),
		RoadInterval:  p.RoadInterval.Or(jsonutil.Duration(defaults.RoadInterval())).Duration(),
		LaneRangeCap:  uint64(p.LaneRangeCap.Or(jsonutil.Uint64(defaults.LaneRangeCap()))),
		LaneBufferCap: uint64(p.LaneBufferCap.Or(jsonutil.Uint64(defaults.LaneBufferCap()))),
		MaxGas:        uint64(p.MaxGas.Or(jsonutil.Uint64(defaults.MaxGas()))),
		MaxGasWanted:  uint64(p.MaxGasWanted.Or(jsonutil.Uint64(defaults.MaxGasWanted()))),
		MaxTxs:        uint64(p.MaxTxs.Or(jsonutil.Uint64(defaults.MaxTxs()))),
	}.Build()
}

// GetEpochConfig returns the genesis epoch-length schedule starting at firstRoad.
func (p AutobahnParams) GetEpochConfig(firstRoad atypes.RoadHeight) (atypes.EpochConfig, error) {
	length := atypes.RoadHeight(p.DefaultEpochLength.Or(jsonutil.Uint64(atypes.DefaultEpochLength)))
	return atypes.NewEpochConfig(firstRoad, length)
}

// Validate checks the effective Autobahn parameters and their timing constraints.
func (p AutobahnParams) Validate() error {
	if p.EpochLength.IsPresent() {
		return errors.New("epoch_length was renamed to default_epoch_length")
	}
	if _, err := p.GetEpochParams(); err != nil {
		return err
	}
	_, err := p.GetEpochConfig(0)
	return err
}
