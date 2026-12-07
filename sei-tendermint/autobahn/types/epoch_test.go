package types

import (
	"testing"
	"time"

	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/autobahn/pb"
	"github.com/sei-protocol/sei-chain/sei-tendermint/internal/protoutils"

	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

func TestRoadRange_Has(t *testing.T) {
	r := RoadRange{First: 10, Next: 13}
	require.False(t, r.Has(9))
	require.True(t, r.Has(10))
	require.True(t, r.Has(12))
	require.False(t, r.Has(13))
}

func TestEpochIsClosed(t *testing.T) {
	rng := utils.TestRng()
	a := GenSecretKey(rng).Public()
	b := GenSecretKey(rng).Public()
	c := GenSecretKey(rng).Public()

	ep1 := NewEpoch(1, OpenRoadRange(), utils.OrPanic1(NewCommittee(map[PublicKey]uint64{a: 1, c: 1})), DefaultEpochParams())

	stay := LaneID{Validator: a, Joined: 0}
	leave := LaneID{Validator: b, Joined: 0}
	joiner := LaneID{Validator: c, Joined: 1}
	// Joined == this epoch and absent from committee: not closed
	// (IsClosed requires Joined < epoch index).
	sameEpochAbsent := LaneID{Validator: GenSecretKey(rng).Public(), Joined: 1}

	require.False(t, ep1.IsClosed(stay))
	require.True(t, ep1.IsClosed(leave))
	require.False(t, ep1.IsClosed(joiner))
	require.False(t, ep1.IsClosed(sameEpochAbsent))
}

func TestEpochParamsPersistAndAdvance(t *testing.T) {
	rng := utils.TestRng()
	committee, _ := GenCommittee(rng, 3)
	params := NewEpochParams(108_000, 2*time.Second, 350*time.Millisecond, 17, 23)
	weights := weightsOf(committee)
	params = NewEpochParams(3, params.ViewTimeout(), params.RoadInterval(), params.LaneOverload(), params.LaneBuffer())
	registry, err := GenesisRegistry(weights, 1, params)
	require.NoError(t, err)
	next, err := registry.Advance(3, weights)
	require.NoError(t, err)
	encoded := protoutils.Marshal(EpochRegistryConv.Encode(next.OrPanic("next registry")))
	raw, err := protoutils.Unmarshal[*pb.EpochRegistry](encoded)
	require.NoError(t, err)
	restored, err := EpochRegistryConv.DecodeReq(raw)
	require.NoError(t, err)
	for _, e := range restored.Epochs() {
		require.Equal(t, params, e.Params())
		require.Equal(t, uint64(params.EpochLength()), e.RoadRange().Len())
		require.Equal(t, 3*params.LaneOverload(), e.MaxLaneBlocksInProposal())
		require.Equal(t, 3*params.LaneBuffer(), e.MaxBufferedLaneBlocks())
	}
}

func TestEpochDecodeRejectsInvalidParams(t *testing.T) {
	rng := utils.TestRng()
	ep := GenEpochWithCommittee(rng, utils.OrPanic1(NewCommittee(map[PublicKey]uint64{GenSecretKey(rng).Public(): 1})))
	for _, tc := range []struct {
		name   string
		change func(*pb.Epoch)
	}{
		{"missing epoch length", func(p *pb.Epoch) { p.EpochLength = nil }},
		{"zero epoch length", func(p *pb.Epoch) { p.EpochLength = new(uint64(0)) }},
		{"missing view timeout", func(p *pb.Epoch) { p.ViewTimeout = nil }},
		{"zero view timeout", func(p *pb.Epoch) { p.ViewTimeout = new(int64(0)) }},
		{"negative view timeout", func(p *pb.Epoch) { p.ViewTimeout = new(int64(-1)) }},
		{"road interval reaches view timeout", func(p *pb.Epoch) { p.ViewTimeout = p.RoadInterval }},
		{"missing interval", func(p *pb.Epoch) { p.RoadInterval = nil }},
		{"zero interval", func(p *pb.Epoch) { p.RoadInterval = new(int64(0)) }},
		{"negative interval", func(p *pb.Epoch) { p.RoadInterval = new(int64(-1)) }},
		{"missing overload", func(p *pb.Epoch) { p.LaneOverload = nil }},
		{"zero overload", func(p *pb.Epoch) { p.LaneOverload = new(uint64(0)) }},
		{"overload above cap", func(p *pb.Epoch) { p.LaneOverload = new(uint64(MaxLaneOverload + 1)) }},
		{"missing buffer", func(p *pb.Epoch) { p.LaneBuffer = nil }},
		{"buffer below overload", func(p *pb.Epoch) { p.LaneBuffer = new(uint64(1)) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := EpochConv.Encode(ep)
			tc.change(raw)
			_, err := EpochConv.Decode(raw)
			require.Error(t, err)
		})
	}
}

func TestEpochAcceptsLaneOverloadForMaxValidators(t *testing.T) {
	rng := utils.TestRng()
	committee, _ := GenCommittee(rng, MaxValidators)
	params := DefaultEpochParams()
	params = NewEpochParams(params.EpochLength(), params.ViewTimeout(), params.RoadInterval(), MaxLaneOverload, params.LaneBuffer())
	params = NewEpochParams(3, params.ViewTimeout(), params.RoadInterval(), params.LaneOverload(), params.LaneBuffer())
	registry, err := GenesisRegistry(weightsOf(committee), 1, params)
	require.NoError(t, err)
	e := registry.Epochs()[0]
	require.Equal(t, uint64(MaxValidators*MaxLaneOverload), e.MaxLaneBlocksInProposal())
	restored, err := EpochConv.Decode(EpochConv.Encode(e))
	require.NoError(t, err)
	require.Equal(t, params, restored.Params())
}
