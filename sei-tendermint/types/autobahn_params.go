package types

import (
	"errors"
	"fmt"
	"time"

	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/epoch"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	jsonutil "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/json"
)

// AutobahnParams contains optional overrides for Autobahn's genesis parameters.
type AutobahnParams struct {
	ViewTimeout utils.Option[jsonutil.Duration] `json:"view_timeout,omitzero"`
	// MinRoadBlockInterval is the minimum interval between this validator's
	// consensus instances. An explicit zero means that consensus is rate limited
	// solely by network latency. Set to zero if your chain is truly decentralized
	// (i.e. less than 2/3 nodes are run in the same geographical region).
	MinRoadBlockInterval utils.Option[jsonutil.Duration] `json:"min_road_block_interval,omitzero"`
	// EpochLength is the number of road blocks per epoch.
	EpochLength utils.Option[jsonutil.Uint64] `json:"epoch_length,omitzero"`
	// LaneBlockInterval is the delay after which a non-full lane block is produced.
	LaneBlockInterval utils.Option[jsonutil.Duration] `json:"lane_block_interval,omitzero"`
}

// GetViewTimeout returns the configured view timeout, or 1500 ms when unset.
func (p AutobahnParams) GetViewTimeout() time.Duration {
	return p.ViewTimeout.Or(jsonutil.Duration(1500 * time.Millisecond)).Duration()
}

// GetMinRoadBlockInterval returns the configured road interval, or 200 ms when unset.
func (p AutobahnParams) GetMinRoadBlockInterval() time.Duration {
	return p.MinRoadBlockInterval.Or(jsonutil.Duration(200 * time.Millisecond)).Duration()
}

// GetEpochLength returns the configured epoch length, or the default epoch length when unset.
func (p AutobahnParams) GetEpochLength() atypes.RoadHeight {
	return atypes.RoadHeight(p.EpochLength.Or(jsonutil.Uint64(epoch.DefaultEpochLength)))
}

// GetLaneBlockInterval returns the configured lane interval, or 150 ms when unset.
func (p AutobahnParams) GetLaneBlockInterval() time.Duration {
	return p.LaneBlockInterval.Or(jsonutil.Duration(150 * time.Millisecond)).Duration()
}

// Validate checks the effective Autobahn parameters and their timing constraints.
func (p AutobahnParams) Validate() error {
	if p.GetViewTimeout() <= 0 {
		return fmt.Errorf("view_timeout must be greater than 0, got %v", p.GetViewTimeout())
	}
	if p.GetMinRoadBlockInterval() < 0 {
		return errors.New("min_road_block_interval must not be negative")
	}
	if p.GetMinRoadBlockInterval() >= p.GetViewTimeout() {
		return errors.New("min_road_block_interval must be shorter than view_timeout")
	}
	if p.GetEpochLength() == 0 {
		return errors.New("epoch_length must be greater than 0")
	}
	if p.GetLaneBlockInterval() <= 0 {
		return errors.New("lane_block_interval must be greater than 0")
	}
	return nil
}
