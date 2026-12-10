package types

import (
	"errors"
	"fmt"
	"slices"

	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
)

// DefaultEpochLength is the number of road blocks per epoch when genesis does not set
// default_epoch_length. A genesis default_epoch_length overrides it.
const DefaultEpochLength RoadHeight = 108_000

// maxEpochOverrides caps the overrides of an EpochConfig. It must equal the wireguard.max_count
// of EpochConfig.overrides in autobahn.proto, so a config that encodes always decodes.
const maxEpochOverrides = 100

// EpochLengthEntry overrides the epoch length in road blocks for all epochs
// starting at StartEpoch until the next override.
type EpochLengthEntry struct {
	StartEpoch EpochIndex
	Length     RoadHeight
}

// EpochConfig is the epoch-length schedule: defaultLength applies from firstRoad until the
// first override. Neither firstRoad nor defaultLength changes after genesis.
type EpochConfig struct {
	utils.ReadOnly
	firstRoad     RoadHeight
	defaultLength RoadHeight
	overrides     []EpochLengthEntry
}

// NewEpochConfig returns the EpochConfig starting at firstRoad with defaultLength and
// overrides. defaultLength and each override's Length must be positive. Override StartEpoch
// values must be positive and strictly increasing.
func NewEpochConfig(firstRoad, defaultLength RoadHeight, overrides ...EpochLengthEntry) (EpochConfig, error) {
	if defaultLength == 0 {
		return EpochConfig{}, errors.New("epoch config: default length must be positive")
	}
	if len(overrides) > maxEpochOverrides {
		return EpochConfig{}, fmt.Errorf("epoch config: %d overrides, at most %d allowed", len(overrides), maxEpochOverrides)
	}
	for i, e := range overrides {
		if e.StartEpoch == 0 {
			return EpochConfig{}, fmt.Errorf("epoch config: override %d must start after epoch 0", i)
		}
		if e.Length == 0 {
			return EpochConfig{}, fmt.Errorf("epoch config: override %d (epoch %d) length must be positive", i, e.StartEpoch)
		}
		if i > 0 && e.StartEpoch <= overrides[i-1].StartEpoch {
			return EpochConfig{}, fmt.Errorf("epoch config: override start epochs must be strictly increasing (%d <= %d)", e.StartEpoch, overrides[i-1].StartEpoch)
		}
	}
	return EpochConfig{
		firstRoad:     firstRoad,
		defaultLength: defaultLength,
		overrides:     slices.Clone(overrides),
	}, nil
}

// FirstRoad returns the genesis first road height of epoch 0.
func (c EpochConfig) FirstRoad() RoadHeight { return c.firstRoad }

// Equal reports whether c and other have the same first road, default length, and overrides.
func (c EpochConfig) Equal(other EpochConfig) bool {
	return c.firstRoad == other.firstRoad &&
		c.defaultLength == other.defaultLength &&
		slices.Equal(c.overrides, other.overrides)
}

// Length returns the number of road blocks in epoch idx.
func (c EpochConfig) Length(idx EpochIndex) RoadHeight {
	length := c.defaultLength
	for _, e := range c.overrides {
		if e.StartEpoch > idx {
			break
		}
		length = e.Length
	}
	return length
}

// EpochConfigConv converts epoch configs to and from protobuf records.
var EpochConfigConv = protoutils.Conv[EpochConfig, *pb.EpochConfig]{
	Encode: func(c EpochConfig) *pb.EpochConfig {
		overrides := make([]*pb.EpochLengthEntry, len(c.overrides))
		for i, e := range c.overrides {
			overrides[i] = &pb.EpochLengthEntry{
				StartEpoch: new(uint64(e.StartEpoch)),
				Length:     new(uint64(e.Length)),
			}
		}
		return &pb.EpochConfig{
			FirstRoad:     new(uint64(c.firstRoad)),
			DefaultLength: new(uint64(c.defaultLength)),
			Overrides:     overrides,
		}
	},
	Decode: func(p *pb.EpochConfig) (EpochConfig, error) {
		if p == nil {
			return EpochConfig{}, errors.New("missing")
		}
		if p.FirstRoad == nil {
			return EpochConfig{}, errors.New("first_road: missing")
		}
		if p.DefaultLength == nil {
			return EpochConfig{}, errors.New("default_length: missing")
		}
		overrides := make([]EpochLengthEntry, len(p.Overrides))
		for i, e := range p.Overrides {
			if e == nil || e.StartEpoch == nil || e.Length == nil {
				return EpochConfig{}, fmt.Errorf("overrides[%d]: missing", i)
			}
			overrides[i] = EpochLengthEntry{
				StartEpoch: EpochIndex(*e.StartEpoch),
				Length:     RoadHeight(*e.Length),
			}
		}
		return NewEpochConfig(RoadHeight(*p.FirstRoad), RoadHeight(*p.DefaultLength), overrides...)
	},
}
