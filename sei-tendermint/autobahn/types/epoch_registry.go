package types

import (
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// keptEpochs is the number of newest epochs a registry retains.
const keptEpochs = 3

// EpochRegistry is the retained epoch window, oldest first.
type EpochRegistry struct {
	utils.ReadOnly
	config EpochConfig
	epochs []*Epoch
}

// Config returns the epoch-length schedule for this registry.
func (r *EpochRegistry) Config() EpochConfig { return r.config }

// Epochs returns the retained epochs, oldest first.
func (r *EpochRegistry) Epochs() []*Epoch { return r.epochs }

// Epoch returns the retained epoch at idx.
// ErrPruned means idx is older than the window. ErrNotFound means idx is newer.
func (r *EpochRegistry) Epoch(idx EpochIndex) (*Epoch, error) {
	if idx < r.epochs[0].EpochIndex() {
		return nil, fmt.Errorf("epoch %d: %w", idx, ErrPruned)
	}
	for _, e := range r.epochs {
		if e.EpochIndex() == idx {
			return e, nil
		}
	}
	return nil, fmt.Errorf("epoch %d: %w", idx, ErrNotFound)
}

// ForAnchor returns the epoch containing road and the epoch after it.
// The bool is false when the window does not hold both.
func (r *EpochRegistry) ForAnchor(road RoadHeight) ([2]*Epoch, bool) {
	if road < r.epochs[0].RoadRange().First {
		return [2]*Epoch{}, false
	}
	for i, e := range r.epochs {
		if !e.RoadRange().Has(road) {
			continue
		}
		if i+1 == len(r.epochs) {
			return [2]*Epoch{}, false
		}
		return [2]*Epoch{e, r.epochs[i+1]}, true
	}
	return [2]*Epoch{}, false
}

// GenesisRegistry returns a registry holding genesis epochs 0 and 1, both committed to weights.
// Epoch 0 starts at config.FirstRoad() and epoch lengths come from config.
func GenesisRegistry(weights map[PublicKey]uint64, config EpochConfig, params *EpochParams) (*EpochRegistry, error) {
	first0 := config.FirstRoad()
	next0, err := roadEnd(first0, config.Length(0))
	if err != nil {
		return nil, fmt.Errorf("genesis epoch 0 roads: %w", err)
	}
	next1, err := roadEnd(next0, config.Length(1))
	if err != nil {
		return nil, fmt.Errorf("genesis epoch 1 roads: %w", err)
	}
	committee, err := NewCommittee(weights)
	if err != nil {
		return nil, fmt.Errorf("genesis committee: %w", err)
	}
	return newEpochRegistry(config, []*Epoch{
		NewEpoch(0, RoadRange{First: first0, Next: next0}, committee, params),
		NewEpoch(1, RoadRange{First: next0, Next: next1}, committee, params),
	})
}

// DerivedOn reports whether road is the closing road that produced the newest epoch.
// It reports false when the window does not retain that epoch.
func (r *EpochRegistry) DerivedOn(road RoadHeight) bool {
	if len(r.epochs) < keptEpochs {
		return false
	}
	return road+1 == r.epochs[len(r.epochs)-keptEpochs].RoadRange().Next
}

// DiscardNewest returns the window without its newest epoch.
func (r *EpochRegistry) DiscardNewest() (*EpochRegistry, error) {
	if len(r.epochs) < 2 {
		return nil, errors.New("epoch registry: no epoch to discard")
	}
	return newEpochRegistry(r.config, slices.Clone(r.epochs[:len(r.epochs)-1]))
}

// Advance derives the next epoch on the road immediately before the newest epoch starts,
// inheriting the newest epoch's parameters and retaining up to three epochs. It returns None
// for earlier roads and an error for roads in or beyond the newest epoch.
func (r *EpochRegistry) Advance(road RoadHeight, weights map[PublicKey]uint64) (utils.Option[*EpochRegistry], error) {
	newest := r.epochs[len(r.epochs)-1]
	boundary := newest.RoadRange().First
	if road >= boundary {
		return utils.None[*EpochRegistry](), fmt.Errorf("road %d: epoch %d is already registered, need weights at %d", road, newest.EpochIndex(), boundary-1)
	}
	if road+1 != boundary {
		return utils.None[*EpochRegistry](), nil
	}
	next := newest.EpochIndex() + 1
	committee, err := newest.Committee().DeriveNext(weights, next)
	if err != nil {
		return utils.None[*EpochRegistry](), fmt.Errorf("DeriveNext(%d): %w", next, err)
	}
	nextFirst := newest.RoadRange().Next
	nextNext, err := roadEnd(nextFirst, r.config.Length(next))
	if err != nil {
		return utils.None[*EpochRegistry](), fmt.Errorf("epoch %d roads: %w", next, err)
	}
	window := make([]*Epoch, len(r.epochs), len(r.epochs)+1)
	copy(window, r.epochs)
	window = append(window, NewEpoch(next, RoadRange{First: nextFirst, Next: nextNext}, committee, newest.Params()))
	registry, err := newEpochRegistry(r.config, retainNewest(window))
	if err != nil {
		return utils.None[*EpochRegistry](), err
	}
	return utils.Some(registry), nil
}

// EpochRegistryConv converts an epoch registry to and from its protobuf record.
var EpochRegistryConv = protoutils.Conv[*EpochRegistry, *pb.EpochRegistry]{
	Encode: func(r *EpochRegistry) *pb.EpochRegistry {
		return &pb.EpochRegistry{
			Epochs: EpochConv.EncodeSlice(r.epochs),
			Config: EpochConfigConv.Encode(r.config),
		}
	},
	Decode: func(p *pb.EpochRegistry) (*EpochRegistry, error) {
		config, err := EpochConfigConv.DecodeReq(p.Config)
		if err != nil {
			return nil, fmt.Errorf("config: %w", err)
		}
		epochs, err := EpochConv.DecodeSlice(p.Epochs)
		if err != nil {
			return nil, err
		}
		return newEpochRegistry(config, epochs)
	},
}

// newEpochRegistry returns a registry holding config and epochs.
// epochs must be non-empty, consecutive, contiguous, have config's lengths, and be derived from one another.
func newEpochRegistry(config EpochConfig, epochs []*Epoch) (*EpochRegistry, error) {
	if config.defaultLength == 0 {
		return nil, errors.New("epoch config: default length must be positive")
	}
	if err := checkEpochs(config, epochs); err != nil {
		return nil, err
	}
	return &EpochRegistry{config: config, epochs: epochs}, nil
}

// retainNewest returns the newest epochs of window, at most keptEpochs.
// Closing epoch N-1 drops N-2. The anchor stays at N-1 while that road runs, so the dropped epoch
// is behind the anchor.
func retainNewest(window []*Epoch) []*Epoch {
	if len(window) > keptEpochs {
		return window[len(window)-keptEpochs:]
	}
	return window
}

// checkEpochs returns an error when epochs is empty, or when the epochs are not consecutive,
// contiguous, sized by config, and derived from one another.
func checkEpochs(config EpochConfig, epochs []*Epoch) error {
	if len(epochs) == 0 {
		return errors.New("no epochs")
	}
	for i, cur := range epochs {
		if cur.EpochIndex() == 0 && cur.RoadRange().First != config.FirstRoad() {
			return fmt.Errorf("epoch 0 starts at road %d, config says %d", cur.RoadRange().First, config.FirstRoad())
		}
		if got, want := cur.RoadRange().Len(), uint64(config.Length(cur.EpochIndex())); got != want {
			return fmt.Errorf("epoch %d has %d roads, config says %d", cur.EpochIndex(), got, want)
		}
		if i == 0 {
			continue
		}
		prev := epochs[i-1]
		if cur.EpochIndex() != prev.EpochIndex()+1 {
			return fmt.Errorf("epoch %d does not follow %d", cur.EpochIndex(), prev.EpochIndex())
		}
		if prev.RoadRange().Next != cur.RoadRange().First {
			return fmt.Errorf("epoch %d roads are not contiguous", cur.EpochIndex())
		}
		if err := checkDerived(prev, cur); err != nil {
			return fmt.Errorf("epoch %d: %w", cur.EpochIndex(), err)
		}
	}
	return nil
}

// roadEnd returns the road after the last of length roads starting at first.
// It returns an error when that road does not fit in RoadHeight.
func roadEnd(first, length RoadHeight) (RoadHeight, error) {
	if length > math.MaxUint64-first {
		return 0, fmt.Errorf("roads from %d with length %d overflow", first, length)
	}
	return first + length, nil
}

// checkDerived returns an error if b's committee is not derived from a's.
func checkDerived(a, b *Epoch) error {
	want, err := a.Committee().DeriveNext(weightsOf(b.Committee()), b.EpochIndex())
	if err != nil {
		return err
	}
	if !want.Equal(b.Committee()) {
		return fmt.Errorf("does not follow epoch %d", a.EpochIndex())
	}
	return nil
}

// weightsOf returns the voting weights of c.
func weightsOf(c *Committee) map[PublicKey]uint64 {
	weights := make(map[PublicKey]uint64, c.Lanes().Len())
	for lane := range c.Lanes().All() {
		weights[lane.Validator] = c.Weight(lane.Validator)
	}
	return weights
}
