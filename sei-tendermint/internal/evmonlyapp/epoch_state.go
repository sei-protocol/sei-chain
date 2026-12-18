package evmonlyapp

import (
	"fmt"

	abapp "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/app"

	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles"
	chainparams "github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/params"
	"github.com/sei-protocol/sei-chain/giga/evmonly/precompiles/staking"
	"github.com/sei-protocol/sei-chain/sei-db/bootstrap"
	gigatypes "github.com/sei-protocol/sei-chain/sei-db/state_db/giga/types"
	"github.com/sei-protocol/sei-chain/sei-db/state_db/sc/flatkv"
	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"
	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/epoch"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// epochRegistryModule is the FlatKV module the epoch registry row is stored under.
const epochRegistryModule = "autobahn"

// epochRegistryKey is the FlatKV key of the epoch registry row.
const epochRegistryKey = "epoch_registry"

// EpochRegistry is the retained epoch window an application advances.
type EpochRegistry struct {
	state     utils.Mutex[*epochRegistryState]
	firstRoad atypes.RoadHeight
	weights   map[atypes.PublicKey]uint64
}

type epochRegistryState struct{ registry *atypes.EpochRegistry }

// OpenEpochRegistry returns the epoch registry that storage holds. When storage holds none, it
// returns the genesis registry of chainID for validators, with epoch 0 at firstRoad and
// params.EpochLength() roads per epoch.
func OpenEpochRegistry(
	storage *bootstrap.GigaStorageManager,
	chainID abevm.ChainID,
	firstRoad atypes.RoadHeight,
	validators abapp.CommitteeWeights,
	params *atypes.EpochParams,
) (*EpochRegistry, error) {
	weights, err := epochWeights(validators)
	if err != nil {
		return nil, err
	}
	row, found := storage.StateDB().LiveStateDB().Get(epochRegistryModule, []byte(epochRegistryKey))
	var registry *atypes.EpochRegistry
	if found {
		registry, err = epoch.Decode(row)
		if err != nil {
			return nil, fmt.Errorf("open epoch registry: %w", err)
		}
	} else {
		registry, err = atypes.GenesisRegistry(chainID, weights, firstRoad, params)
		if err != nil {
			return nil, err
		}
	}
	return &EpochRegistry{state: utils.NewMutex(&epochRegistryState{registry: registry}), firstRoad: firstRoad, weights: weights}, nil
}

// ReadCheckpointEpochRegistry returns the epoch registry that the FlatKV checkpoint in dir holds.
// It returns an error when the checkpoint holds no epoch registry row.
func ReadCheckpointEpochRegistry(dir string) (*atypes.EpochRegistry, error) {
	row, found, err := flatkv.ReadSnapshotMiscValue(dir, epochRegistryModule, []byte(epochRegistryKey))
	if err != nil {
		return nil, fmt.Errorf("read the epoch registry row: %w", err)
	}
	if !found {
		return nil, fmt.Errorf("the checkpoint in %s holds no epoch registry row", dir)
	}
	return epoch.Decode(row)
}

// Registry returns the application's retained epoch window.
func (e *EpochRegistry) Registry() *atypes.EpochRegistry {
	for state := range e.state.Lock() {
		return state.registry
	}
	panic("unreachable")
}

// epochWeights maps each validator with positive power to its voting weight.
func epochWeights(validators abapp.CommitteeWeights) (map[atypes.PublicKey]uint64, error) {
	weights := make(map[atypes.PublicKey]uint64, len(validators))
	for key, weight := range validators {
		if weight > 0 {
			weights[key] = weight
		}
	}
	return weights, nil
}

// EpochOf returns the epoch road is in, when the retained window holds it.
func (e *EpochRegistry) EpochOf(road atypes.RoadHeight) utils.Option[atypes.EpochIndex] {
	for state := range e.state.Lock() {
		for _, epoch := range state.registry.Epochs() {
			if epoch.RoadRange().Has(road) {
				return utils.Some(epoch.EpochIndex())
			}
		}
		return utils.None[atypes.EpochIndex]()
	}
	panic("unreachable")
}

// ClosingEpoch returns the epoch road is the last road of, when the retained window holds it.
func (e *EpochRegistry) ClosingEpoch(road atypes.RoadHeight) utils.Option[atypes.EpochIndex] {
	for state := range e.state.Lock() {
		return closingEpoch(state.registry, road)
	}
	panic("unreachable")
}

// closingEpoch returns the epoch of registry that road is the last road of, if registry holds it.
func closingEpoch(registry *atypes.EpochRegistry, road atypes.RoadHeight) utils.Option[atypes.EpochIndex] {
	for _, epoch := range registry.Epochs() {
		if epoch.RoadRange().Next == road+1 {
			return utils.Some(epoch.EpochIndex())
		}
	}
	return utils.None[atypes.EpochIndex]()
}

// Changes returns the FlatKV write for road and advances the registry to the window that road
// produces. The genesis road and each road that closes an epoch write the registry row; the epoch
// a closing road derives is committed to the weights staked returns, or to the configured
// validators when it returns none. A repeat of the road that produced the newest epoch discards
// that epoch and derives it again. Other roads write nothing.
func (e *EpochRegistry) Changes(
	road atypes.RoadHeight,
	staked func() (map[atypes.PublicKey]uint64, error),
	nextParams func() (utils.Option[*atypes.EpochParams], error),
) ([]gigatypes.MiscChange, error) {
	for state := range e.state.Lock() {
		registry := state.registry
		if registry.DerivedOn(road) {
			var err error
			registry, err = registry.DiscardNewest()
			if err != nil {
				return nil, err
			}
		}
		weights, err := e.committeeWeights(registry, road, staked)
		if err != nil {
			return nil, err
		}
		params, err := e.epochParams(registry, road, nextParams)
		if err != nil {
			return nil, err
		}
		advanced, err := registry.Advance(road, weights, params)
		if err != nil {
			return nil, fmt.Errorf("advance epoch registry at road %d: %w", road, err)
		}
		if next, ok := advanced.Get(); ok {
			state.registry = next
		} else if road != e.firstRoad {
			return nil, nil
		}
		return []gigatypes.MiscChange{{
			Module: epochRegistryModule,
			Key:    []byte(epochRegistryKey),
			Value:  epoch.Encode(state.registry),
		}}, nil
	}
	panic("unreachable")
}

// committeeWeights returns the weights the epoch road derives is committed to: staked's when road
// closes an epoch of registry and staked returns some, and the configured validators' otherwise.
// staked is read only on a closing road.
func (e *EpochRegistry) committeeWeights(
	registry *atypes.EpochRegistry,
	road atypes.RoadHeight,
	staked func() (map[atypes.PublicKey]uint64, error),
) (map[atypes.PublicKey]uint64, error) {
	if !closingEpoch(registry, road).IsPresent() {
		return e.weights, nil
	}
	weights, err := staked()
	if err != nil {
		return nil, fmt.Errorf("read staking's committee at road %d: %w", road, err)
	}
	if len(weights) == 0 {
		return e.weights, nil
	}
	return weights, nil
}

// epochParams returns the params for the epoch road derives: nextParams' when road closes an
// epoch and nextParams returns Some, and the newest retained epoch's params otherwise.
func (e *EpochRegistry) epochParams(
	registry *atypes.EpochRegistry,
	road atypes.RoadHeight,
	nextParams func() (utils.Option[*atypes.EpochParams], error),
) (*atypes.EpochParams, error) {
	epochs := registry.Epochs()
	fallback := epochs[len(epochs)-1].Params()
	if !closingEpoch(registry, road).IsPresent() || nextParams == nil {
		return fallback, nil
	}
	got, err := nextParams()
	if err != nil {
		return nil, fmt.Errorf("read autobahn's params at road %d: %w", road, err)
	}
	return got.Or(fallback), nil
}

// autobahnEpochParams returns the autobahn params stored in state, or None when not yet written.
func autobahnEpochParams(state chainparams.StorageReader) (utils.Option[*atypes.EpochParams], error) {
	if !chainparams.HasAutobahn(state) {
		return utils.None[*atypes.EpochParams](), nil
	}
	ep, err := chainparams.ReadAutobahn(state).ToEpochParams()
	if err != nil {
		return utils.None[*atypes.EpochParams](), err
	}
	return utils.Some(ep), nil
}

// stakingWeights returns the voting weight of each member of the bonded set staking snapshotted
// at the end of the latest epoch in state, or none before its first snapshot.
func stakingWeights(state precompiles.State) (map[atypes.PublicKey]uint64, error) {
	members, err := staking.EpochValidators(state)
	if err != nil {
		return nil, err
	}
	weights := make(map[atypes.PublicKey]uint64, len(members))
	for _, member := range members {
		// PublicKeyFromBytes checks only the length, and a common.Hash is always 32 bytes.
		key := utils.OrPanic1(atypes.PublicKeyFromBytes(member.ConsensusPubkey[:]))
		if _, dup := weights[key]; dup {
			return nil, fmt.Errorf("duplicate consensus key %s in staking's epoch snapshot", key)
		}
		weights[key] = member.Power
	}
	return weights, nil
}

func (a *evmOnlyApplication) EpochRegistry() (*atypes.EpochRegistry, error) {
	return a.epochRegistry.Registry(), nil
}
