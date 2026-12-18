package types

import (
	"errors"
	"fmt"
	"math"
	"slices"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// keptEpochs is the number of newest epochs a registry retains.
const keptEpochs = 3

// EpochRegistry is the retained epoch window, oldest first.
type EpochRegistry struct {
	utils.ReadOnly
	epochs []*Epoch
}

// Epochs returns the retained epochs, oldest first.
func (r *EpochRegistry) Epochs() []*Epoch { return r.epochs }

// VerifyChainID returns ErrWrongChainID when the committees of the registry name a chain ID other than want.
func (r *EpochRegistry) VerifyChainID(want abevm.ChainID) error {
	// checkEpochs rejects a committee that is not derived from the one before, and a derived
	// committee keeps the chain ID, so every epoch has the chain ID of the first.
	if err := VerifyChainID(r.epochs[0].Committee().ChainID(), want); err != nil {
		return fmt.Errorf("epoch registry: %w", err)
	}
	return nil
}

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

// GenesisRegistry returns a registry of chainID holding genesis epochs 0 and 1, both committed to weights.
// Epoch 0 starts at firstRoad and each epoch lasts params.EpochLength() roads.
func GenesisRegistry(chainID abevm.ChainID, weights map[PublicKey]uint64, firstRoad RoadHeight, params *EpochParams) (*EpochRegistry, error) {
	length := params.EpochLength()
	first1, err := roadEnd(firstRoad, length)
	if err != nil {
		return nil, fmt.Errorf("epoch 0: %w", err)
	}
	if _, err := roadEnd(first1, length); err != nil {
		return nil, fmt.Errorf("epoch 1: %w", err)
	}
	committee, err := NewCommittee(chainID, weights)
	if err != nil {
		return nil, fmt.Errorf("genesis committee: %w", err)
	}
	return newEpochRegistry([]*Epoch{
		NewEpoch(0, firstRoad, committee, params),
		NewEpoch(1, first1, committee, params),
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
	return newEpochRegistry(slices.Clone(r.epochs[:len(r.epochs)-1]))
}

// Advance derives the next epoch on the road immediately before the newest epoch starts,
// using params and retaining up to three epochs. It returns None for earlier roads and an
// error for roads in or beyond the newest epoch.
func (r *EpochRegistry) Advance(road RoadHeight, weights map[PublicKey]uint64, params *EpochParams) (utils.Option[*EpochRegistry], error) {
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
	first := newest.RoadRange().Next
	if _, err := roadEnd(first, params.EpochLength()); err != nil {
		return utils.None[*EpochRegistry](), fmt.Errorf("epoch %d: %w", next, err)
	}
	window := make([]*Epoch, len(r.epochs), len(r.epochs)+1)
	copy(window, r.epochs)
	window = append(window, NewEpoch(next, first, committee, params))
	registry, err := newEpochRegistry(retainNewest(window))
	if err != nil {
		return utils.None[*EpochRegistry](), err
	}
	return utils.Some(registry), nil
}

// roadEnd returns the road after the last of length roads starting at first.
// It returns an error when that road does not fit in RoadHeight.
func roadEnd(first, length RoadHeight) (RoadHeight, error) {
	if length > math.MaxUint64-first {
		return 0, fmt.Errorf("roads [%d, +%d) overflow RoadHeight", first, length)
	}
	return first + length, nil
}

// EpochRegistryConv converts an epoch registry to and from its protobuf record.
var EpochRegistryConv = protoutils.Conv[*EpochRegistry, *pb.EpochRegistry]{
	Encode: func(r *EpochRegistry) *pb.EpochRegistry {
		return &pb.EpochRegistry{Epochs: EpochConv.EncodeSlice(r.epochs)}
	},
	Decode: func(p *pb.EpochRegistry) (*EpochRegistry, error) {
		epochs, err := EpochConv.DecodeSlice(p.Epochs)
		if err != nil {
			return nil, err
		}
		return newEpochRegistry(epochs)
	},
}

// newEpochRegistry returns a registry holding epochs.
// epochs must be non-empty, consecutive, contiguous, and derived from one another.
func newEpochRegistry(epochs []*Epoch) (*EpochRegistry, error) {
	if err := checkEpochs(epochs); err != nil {
		return nil, err
	}
	return &EpochRegistry{epochs: epochs}, nil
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
// contiguous, and derived from one another.
func checkEpochs(epochs []*Epoch) error {
	if len(epochs) == 0 {
		return errors.New("no epochs")
	}
	for i := 1; i < len(epochs); i++ {
		prev, cur := epochs[i-1], epochs[i]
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

// checkDerived returns an error if b's committee is not derived from a's.
func checkDerived(a, b *Epoch) error {
	if err := VerifyChainID(b.Committee().ChainID(), a.Committee().ChainID()); err != nil {
		return fmt.Errorf("chain_id: %w", err)
	}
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
