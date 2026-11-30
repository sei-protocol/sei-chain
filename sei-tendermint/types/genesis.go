package types

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	abci "github.com/sei-protocol/sei-chain/sei-tendermint/abci/types"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/crypto"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/epoch"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/jsontypes"
	tmbytes "github.com/sei-protocol/sei-chain/sei-tendermint/libs/bytes"
	tmtime "github.com/sei-protocol/sei-chain/sei-tendermint/libs/time"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

const (
	// MaxChainIDLen is a maximum length of the chain ID.
	MaxChainIDLen = 50
)

//------------------------------------------------------------
// core types for a genesis definition
// NOTE: any changes to the genesis definition should
// be reflected in the documentation:
// docs/tendermint-core/using-tendermint.md

// GenesisValidator is an initial validator.
type GenesisValidator struct {
	Address Address
	PubKey  crypto.PubKey
	Power   int64
	Name    string
}

type genesisValidatorJSON struct {
	Address Address         `json:"address"`
	PubKey  json.RawMessage `json:"pub_key"`
	Power   int64           `json:"power,string"`
	Name    string          `json:"name"`
}

func (g GenesisValidator) MarshalJSON() ([]byte, error) {
	pk, err := jsontypes.Marshal(g.PubKey)
	if err != nil {
		return nil, err
	}
	return json.Marshal(genesisValidatorJSON{
		Address: g.Address, PubKey: pk, Power: g.Power, Name: g.Name,
	})
}

func (g *GenesisValidator) UnmarshalJSON(data []byte) error {
	var gv genesisValidatorJSON
	if err := json.Unmarshal(data, &gv); err != nil {
		return err
	}
	if err := jsontypes.Unmarshal(gv.PubKey, &g.PubKey); err != nil {
		return err
	}
	g.Address = gv.Address
	g.Power = gv.Power
	g.Name = gv.Name
	return nil
}

// GenesisDoc defines the initial conditions for a tendermint blockchain, in particular its validator set.
type GenesisDoc struct {
	GenesisTime     time.Time                    `json:"genesis_time"`
	ChainID         string                       `json:"chain_id"`
	InitialHeight   int64                        `json:"initial_height,string"`
	ConsensusParams *ConsensusParams             `json:"consensus_params,omitempty"`
	Validators      []GenesisValidator           `json:"validators,omitempty"`
	AppHash         tmbytes.HexBytes             `json:"app_hash"`
	AppState        json.RawMessage              `json:"app_state,omitempty"`
	Autobahn        utils.Option[AutobahnParams] `json:"autobahn,omitzero"`
}

// AutobahnParams is the Autobahn section of a genesis doc.
type AutobahnParams struct {
	ViewTimeout time.Duration `json:"view_timeout,string"`
	// MinRoadBlockInterval is the minimum interval between this validator's
	// consensus instances. Zero means unlimited; it must be less than ViewTimeout.
	MinRoadBlockInterval time.Duration `json:"min_road_block_interval,string"`
	// EpochLength is the number of road blocks per epoch; zero selects the default.
	EpochLength atypes.RoadHeight `json:"epoch_length,string"`
	// LaneBlockInterval is the delay after which a non-full lane block is produced.
	// A zero value in a genesis document is replaced with the default during ValidateAndComplete.
	LaneBlockInterval time.Duration `json:"lane_block_interval,string"`
}

// DefaultAutobahnParams returns the default Autobahn genesis parameters.
func DefaultAutobahnParams() AutobahnParams {
	return AutobahnParams{
		ViewTimeout:          1500 * time.Millisecond,
		MinRoadBlockInterval: 200 * time.Millisecond,
		EpochLength:          epoch.DefaultEpochLength,
		LaneBlockInterval:    150 * time.Millisecond,
	}
}

// Validate checks Autobahn consensus parameters and their timing constraints.
func (p AutobahnParams) Validate() error {
	if p.ViewTimeout <= 0 {
		return fmt.Errorf("view_timeout must be greater than 0, got %v", p.ViewTimeout)
	}
	if p.MinRoadBlockInterval < 0 {
		return errors.New("min_road_block_interval must not be negative")
	}
	if p.MinRoadBlockInterval >= p.ViewTimeout {
		return errors.New("min_road_block_interval must be shorter than view_timeout")
	}
	if p.LaneBlockInterval <= 0 {
		return errors.New("lane_block_interval must be greater than 0")
	}
	return nil
}

func (genDoc *GenesisDoc) ToRequestInitChain() *abci.RequestInitChain {
	return &abci.RequestInitChain{
		Time:            genDoc.GenesisTime,
		ChainId:         genDoc.ChainID,
		InitialHeight:   genDoc.InitialHeight,
		ConsensusParams: new(genDoc.ConsensusParams.ToProto()),
		AppStateBytes:   genDoc.AppState,
	}
}

// SaveAs is a utility method for saving GenensisDoc as a JSON file.
func (genDoc *GenesisDoc) SaveAs(file string) error {
	genDocBytes, err := json.MarshalIndent(genDoc, "", "  ")
	if err != nil {
		return err
	}

	return os.WriteFile(file, genDocBytes, 0644) // nolint:gosec
}

func (genDoc *GenesisDoc) ValidatorSet() *ValidatorSet {
	vals := make([]*Validator, len(genDoc.Validators))
	for i, v := range genDoc.Validators {
		vals[i] = NewValidator(v.PubKey, v.Power)
	}
	return NewValidatorSet(vals)
}

func (genDoc *GenesisDoc) ValidatorUpdates() []abci.ValidatorUpdate {
	updates := make([]abci.ValidatorUpdate, len(genDoc.Validators))
	for i, val := range genDoc.Validators {
		updates[i] = TM2PB.ValidatorUpdate(NewValidator(val.PubKey, val.Power))
	}
	return updates
}

// ValidatorHash returns the hash of the validator set contained in the GenesisDoc
func (genDoc *GenesisDoc) ValidatorHash() []byte {
	return genDoc.ValidatorSet().Hash()
}

// ValidateAndComplete checks that all necessary fields are present
// and fills in defaults for optional fields left empty
func (genDoc *GenesisDoc) ValidateAndComplete() error {
	if genDoc.ChainID == "" {
		return errors.New("genesis doc must include non-empty chain_id")
	}
	if len(genDoc.ChainID) > MaxChainIDLen {
		return fmt.Errorf("chain_id in genesis doc is too long (max: %d)", MaxChainIDLen)
	}
	if genDoc.InitialHeight < 0 {
		return fmt.Errorf("initial_height cannot be negative (got %v)", genDoc.InitialHeight)
	}
	if genDoc.InitialHeight == 0 {
		genDoc.InitialHeight = 1
	}

	if genDoc.ConsensusParams == nil {
		genDoc.ConsensusParams = DefaultConsensusParams()
	}
	genDoc.ConsensusParams.Complete()

	if params, ok := genDoc.Autobahn.Get(); ok {
		if params.EpochLength == 0 {
			params.EpochLength = epoch.DefaultEpochLength
		}
		if params.LaneBlockInterval == 0 {
			params.LaneBlockInterval = DefaultAutobahnParams().LaneBlockInterval
		}
		genDoc.Autobahn = utils.Some(params)
		if err := params.Validate(); err != nil {
			return fmt.Errorf("autobahn: %w", err)
		}
	}

	if err := genDoc.ConsensusParams.ValidateConsensusParams(); err != nil {
		return err
	}

	for i, v := range genDoc.Validators {
		if v.Power == 0 {
			return fmt.Errorf("the genesis file cannot contain validators with no voting power: %v", v)
		}
		if len(v.Address) > 0 && !bytes.Equal(v.PubKey.Address(), v.Address) {
			return fmt.Errorf("incorrect address for validator %v in the genesis file, should be %v", v, v.PubKey.Address())
		}
		if len(v.Address) == 0 {
			genDoc.Validators[i].Address = v.PubKey.Address()
		}
	}

	if genDoc.GenesisTime.IsZero() {
		genDoc.GenesisTime = tmtime.Now()
	}

	return nil
}

//------------------------------------------------------------
// Make genesis state from file

// GenesisDocFromJSON unmarshalls JSON data into a GenesisDoc.
func GenesisDocFromJSON(jsonBlob []byte) (*GenesisDoc, error) {
	genDoc := GenesisDoc{}
	err := json.Unmarshal(jsonBlob, &genDoc)
	if err != nil {
		return nil, err
	}

	if err := genDoc.ValidateAndComplete(); err != nil {
		return nil, err
	}

	return &genDoc, err
}

// GenesisDocFromFile reads JSON data from a file and unmarshalls it into a GenesisDoc.
func GenesisDocFromFile(genDocFile string) (*GenesisDoc, error) {
	jsonBlob, err := os.ReadFile(filepath.Clean(genDocFile))
	if err != nil {
		return nil, fmt.Errorf("couldn't read GenesisDoc file: %w", err)
	}
	genDoc, err := GenesisDocFromJSON(jsonBlob)
	if err != nil {
		return nil, fmt.Errorf("error reading GenesisDoc at %s: %w", genDocFile, err)
	}
	return genDoc, nil
}
