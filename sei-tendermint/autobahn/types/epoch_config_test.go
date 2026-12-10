package types

import (
	"math"
	"testing"

	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

func TestEpochConfigValidation(t *testing.T) {
	_, err := NewEpochConfig(0, 0)
	require.Error(t, err, "default length must be positive")

	overrides := make([]EpochLengthEntry, maxEpochOverrides+1)
	for i := range overrides {
		overrides[i] = EpochLengthEntry{StartEpoch: EpochIndex(i + 1), Length: 10}
	}
	_, err = NewEpochConfig(0, 10, overrides...)
	require.Error(t, err, "more overrides than the wire cap")
	_, err = NewEpochConfig(0, 10, overrides[:maxEpochOverrides]...)
	require.NoError(t, err, "the wire cap itself is accepted")

	_, err = NewEpochConfig(0, 10, EpochLengthEntry{StartEpoch: 0, Length: 20})
	require.Error(t, err, "override must start after epoch 0")

	_, err = NewEpochConfig(0, 10, EpochLengthEntry{StartEpoch: 5, Length: 0})
	require.Error(t, err, "override length must be positive")

	_, err = NewEpochConfig(0, 10,
		EpochLengthEntry{StartEpoch: 5, Length: 20},
		EpochLengthEntry{StartEpoch: 5, Length: 30},
	)
	require.Error(t, err, "override starts must be strictly increasing")

	_, err = NewEpochConfig(0, 10,
		EpochLengthEntry{StartEpoch: 5, Length: 20},
		EpochLengthEntry{StartEpoch: 3, Length: 30},
	)
	require.Error(t, err, "override starts must be strictly increasing")
}

func TestEpochConfigLength(t *testing.T) {
	// Section 7.2.2 example: 108000 until epoch 5032, then 54000.
	cfg, err := NewEpochConfig(0, 108_000, EpochLengthEntry{StartEpoch: 5032, Length: 54_000})
	require.NoError(t, err)

	require.Equal(t, RoadHeight(108_000), cfg.Length(0))
	require.Equal(t, RoadHeight(108_000), cfg.Length(5031))
	require.Equal(t, RoadHeight(54_000), cfg.Length(5032))
	require.Equal(t, RoadHeight(54_000), cfg.Length(10000))

	uniform := utils.OrPanic1(NewEpochConfig(42, 7))
	require.Equal(t, RoadHeight(42), uniform.FirstRoad())
	require.Equal(t, RoadHeight(7), uniform.Length(0))
	require.Equal(t, RoadHeight(7), uniform.Length(math.MaxUint64))
}

func TestEpochConfigProtoRoundTrip(t *testing.T) {
	cfg, err := NewEpochConfig(42, 100, EpochLengthEntry{StartEpoch: 3, Length: 50})
	require.NoError(t, err)

	decoded, err := EpochConfigConv.DecodeReq(EpochConfigConv.Encode(cfg))
	require.NoError(t, err)
	require.Equal(t, cfg.firstRoad, decoded.firstRoad)
	require.Equal(t, cfg.defaultLength, decoded.defaultLength)
	require.Equal(t, cfg.overrides, decoded.overrides)

	_, err = EpochConfigConv.DecodeReq(&pb.EpochConfig{DefaultLength: new(uint64(100))})
	require.Error(t, err, "first_road is required")

	_, err = EpochConfigConv.DecodeReq(&pb.EpochConfig{FirstRoad: new(uint64(42))})
	require.Error(t, err, "default_length is required")

	_, err = EpochConfigConv.DecodeReq(&pb.EpochConfig{
		FirstRoad:     new(uint64(42)),
		DefaultLength: new(uint64(100)),
		Overrides:     []*pb.EpochLengthEntry{{StartEpoch: new(uint64(3))}},
	})
	require.Error(t, err, "override length is required")
}

func TestEpochRegistryRoadsFollowSchedule(t *testing.T) {
	rng := utils.TestRng()
	committee := utils.OrPanic1(NewCommittee(map[PublicKey]uint64{GenSecretKey(rng).Public(): 1}))
	weights := weightsOf(committee)
	cfg, err := NewEpochConfig(100, 10,
		EpochLengthEntry{StartEpoch: 2, Length: 5},
		EpochLengthEntry{StartEpoch: 5, Length: 20},
	)
	require.NoError(t, err)
	registry, err := GenesisRegistry(weights, cfg, DefaultEpochParams())
	require.NoError(t, err)

	// Each Advance derives the epoch after the newest one on the road before the newest starts.
	want := []RoadRange{
		{First: 100, Next: 110},
		{First: 110, Next: 120},
		{First: 120, Next: 125},
		{First: 125, Next: 130},
		{First: 130, Next: 135},
		{First: 135, Next: 155},
	}
	for {
		newest := registry.Epochs()[len(registry.Epochs())-1]
		require.Equal(t, want[newest.EpochIndex()], newest.RoadRange())
		if int(newest.EpochIndex()) == len(want)-1 {
			break
		}
		next, err := registry.Advance(newest.RoadRange().First-1, weights)
		require.NoError(t, err)
		advanced, ok := next.Get()
		require.True(t, ok)
		registry = advanced
	}
}

func TestGenesisRegistryRejectsRoadOverflow(t *testing.T) {
	rng := utils.TestRng()
	committee := utils.OrPanic1(NewCommittee(map[PublicKey]uint64{GenSecretKey(rng).Public(): 1}))
	cfg := utils.OrPanic1(NewEpochConfig(RoadHeight(^uint64(0)-5), 10))
	_, err := GenesisRegistry(weightsOf(committee), cfg, DefaultEpochParams())
	require.Error(t, err)
}

func TestGenesisRegistryRejectsZeroConfig(t *testing.T) {
	rng := utils.TestRng()
	committee := utils.OrPanic1(NewCommittee(map[PublicKey]uint64{GenSecretKey(rng).Public(): 1}))
	_, err := GenesisRegistry(weightsOf(committee), EpochConfig{}, DefaultEpochParams())
	require.Error(t, err)
}

func TestAdvanceRejectsRoadOverflow(t *testing.T) {
	rng := utils.TestRng()
	committee := utils.OrPanic1(NewCommittee(map[PublicKey]uint64{GenSecretKey(rng).Public(): 1}))
	weights := weightsOf(committee)
	// Epochs 0 and 1 fit (20 roads total), but epoch 2 would overflow MaxUint64.
	cfg := utils.OrPanic1(NewEpochConfig(RoadHeight(math.MaxUint64-25), 10))
	reg, err := GenesisRegistry(weights, cfg, DefaultEpochParams())
	require.NoError(t, err)
	lastEpoch0Road := reg.Epochs()[0].RoadRange().Next - 1
	_, err = reg.Advance(lastEpoch0Road, weights)
	require.Error(t, err)
}

func TestEpochRegistryDecodeRejectsShiftedEpochZero(t *testing.T) {
	rng := utils.TestRng()
	committee := utils.OrPanic1(NewCommittee(map[PublicKey]uint64{GenSecretKey(rng).Public(): 1}))
	reg, err := GenesisRegistry(weightsOf(committee), utils.OrPanic1(NewEpochConfig(10, 5)), DefaultEpochParams())
	require.NoError(t, err)
	raw := EpochRegistryConv.Encode(reg)
	other := uint64(20)
	raw.Config.FirstRoad = &other
	_, err = EpochRegistryConv.Decode(raw)
	require.ErrorContains(t, err, "epoch 0 starts at road 10, config says 20")
}
