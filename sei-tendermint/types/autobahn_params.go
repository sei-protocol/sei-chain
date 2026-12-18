package types

import (
	"bytes"
	"encoding/json"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"

	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	jsonutil "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/json"
)

// AutobahnParams contains optional overrides for Autobahn's genesis parameters.
type AutobahnParams struct {
	// EVMAlloc is each listed EVM account's balance, nonce, code and storage at
	// the chain's initial height, and every other account starts empty. A node
	// refuses to start without one, or with one that funds no account.
	EVMAlloc map[common.Address]EVMGenesisAccount `json:"evm_alloc,omitempty"`
	// ViewTimeout is the base consensus view timeout and proposal timestamp window.
	ViewTimeout utils.Option[jsonutil.Duration] `json:"view_timeout,omitzero"`
	// RoadInterval is the target interval between road blocks and non-full lane blocks.
	RoadInterval utils.Option[jsonutil.Duration] `json:"road_interval,omitzero"`
	// LaneRangeCap is the maximum lane-block advance per lane in a road block.
	LaneRangeCap utils.Option[jsonutil.Uint64] `json:"lane_range_cap,omitzero"`
	// LaneBufferCap is the maximum number of buffered blocks per lane.
	LaneBufferCap utils.Option[jsonutil.Uint64] `json:"lane_buffer_cap,omitzero"`
	// EpochLength is the number of road blocks per epoch.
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
		EpochLength:   atypes.RoadHeight(p.EpochLength.Or(jsonutil.Uint64(defaults.EpochLength()))),
		ViewTimeout:   p.ViewTimeout.Or(jsonutil.Duration(defaults.ViewTimeout())).Duration(),
		RoadInterval:  p.RoadInterval.Or(jsonutil.Duration(defaults.RoadInterval())).Duration(),
		LaneRangeCap:  uint64(p.LaneRangeCap.Or(jsonutil.Uint64(defaults.LaneRangeCap()))),
		LaneBufferCap: uint64(p.LaneBufferCap.Or(jsonutil.Uint64(defaults.LaneBufferCap()))),
		MaxGas:        uint64(p.MaxGas.Or(jsonutil.Uint64(defaults.MaxGas()))),
		MaxGasWanted:  uint64(p.MaxGasWanted.Or(jsonutil.Uint64(defaults.MaxGasWanted()))),
		MaxTxs:        uint64(p.MaxTxs.Or(jsonutil.Uint64(defaults.MaxTxs()))),
	}.Build()
}

// Validate checks the effective Autobahn parameters and their timing constraints.
func (p AutobahnParams) Validate() error {
	_, err := p.GetEpochParams()
	return err
}

// EVMGenesisAccount is an evm_alloc entry: an account's balance, nonce, code
// and storage at the chain's initial height.
type EVMGenesisAccount struct {
	Balance utils.Option[hexutil.U256]  `json:"balance,omitzero"`
	Nonce   hexutil.Uint64              `json:"nonce,omitzero"`
	Code    hexutil.Bytes               `json:"code,omitempty"`
	Storage map[common.Hash]common.Hash `json:"storage,omitempty"`
}

// UnmarshalJSON reads an account object, or a hex string that is the account's
// balance alone. An object with an unknown field is refused.
func (a *EVMGenesisAccount) UnmarshalJSON(data []byte) error {
	// legacy parsing support
	if trimmed := bytes.TrimSpace(data); len(trimmed) > 0 && trimmed[0] == '"' {
		var balance hexutil.U256
		if err := json.Unmarshal(trimmed, &balance); err != nil {
			return err
		}
		*a = EVMGenesisAccount{Balance: utils.Some(balance)}
		return nil
	}
	type account EVMGenesisAccount
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var decoded account
	if err := decoder.Decode(&decoded); err != nil {
		return err
	}
	*a = EVMGenesisAccount(decoded)
	return nil
}
