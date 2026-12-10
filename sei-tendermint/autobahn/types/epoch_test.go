package types

import (
	"fmt"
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

func TestNewEpochDerivesRoadRange(t *testing.T) {
	for _, first := range []RoadHeight{0, 37} {
		for _, length := range []RoadHeight{1, 10, DefaultEpochLength} {
			t.Run(fmt.Sprintf("first=%d/length=%d", first, length), func(t *testing.T) {
				rng := utils.TestRng()
				committee := utils.OrPanic1(NewCommittee(map[PublicKey]uint64{GenPublicKey(rng): 1}))
				roads := RoadRange{First: first, Next: first + length}
				ep := NewEpoch(0, roads, committee, DefaultEpochParams())
				require.Equal(t, roads, ep.RoadRange())
				require.Equal(t, uint64(length), ep.RoadRange().Len())
				decoded, err := EpochConv.Decode(EpochConv.Encode(ep))
				require.NoError(t, err)
				require.Equal(t, ep, decoded)
			})
		}
	}
}

func TestEpochIsClosed(t *testing.T) {
	rng := utils.TestRng()
	a := GenSecretKey(rng).Public()
	b := GenSecretKey(rng).Public()
	c := GenSecretKey(rng).Public()

	ep1 := NewEpoch(1, RoadRange{First: 0, Next: 10}, utils.OrPanic1(NewCommittee(map[PublicKey]uint64{a: 1, c: 1})), DefaultEpochParams())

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
	params := utils.OrPanic1(EpochParamsBuilder{
		ViewTimeout:   2 * time.Second,
		RoadInterval:  350 * time.Millisecond,
		LaneRangeCap:  17,
		LaneBufferCap: 23,
		MaxGas:        120_000_000,
		MaxGasWanted:  60_000_000,
		MaxTxs:        1_500,
	}.Build())
	weights := weightsOf(committee)
	config := utils.OrPanic1(NewEpochConfig(1, 3))
	registry, err := GenesisRegistry(weights, config, params)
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
		require.Equal(t, uint64(config.Length(e.EpochIndex())), e.RoadRange().Len())
		require.Equal(t, 3*params.LaneRangeCap(), e.MaxLaneBlocksInProposal())
		require.Equal(t, 3*params.LaneBufferCap(), e.TotalLaneBufferCap())
	}
}

func TestEpochDecodeRejectsInvalidParams(t *testing.T) {
	rng := utils.TestRng()
	ep := GenEpochWithCommittee(rng, utils.OrPanic1(NewCommittee(map[PublicKey]uint64{GenSecretKey(rng).Public(): 1})))
	for _, tc := range []struct {
		name   string
		change func(*pb.Epoch)
	}{
		{"missing params", func(p *pb.Epoch) { p.Params = nil }},
		{"missing view timeout", func(p *pb.Epoch) { p.Params.ViewTimeout = nil }},
		{"zero view timeout", func(p *pb.Epoch) { p.Params.ViewTimeout = new(int64(0)) }},
		{"negative view timeout", func(p *pb.Epoch) { p.Params.ViewTimeout = new(int64(-1)) }},
		{"road interval reaches view timeout", func(p *pb.Epoch) { p.Params.ViewTimeout = p.Params.RoadInterval }},
		{"missing interval", func(p *pb.Epoch) { p.Params.RoadInterval = nil }},
		{"zero interval", func(p *pb.Epoch) { p.Params.RoadInterval = new(int64(0)) }},
		{"negative interval", func(p *pb.Epoch) { p.Params.RoadInterval = new(int64(-1)) }},
		{"missing max gas", func(p *pb.Epoch) { p.Params.MaxGas = nil }},
		{"zero max gas", func(p *pb.Epoch) { p.Params.MaxGas = new(uint64(0)) }},
		{"missing max gas wanted", func(p *pb.Epoch) { p.Params.MaxGasWanted = nil }},
		{"zero max gas wanted", func(p *pb.Epoch) { p.Params.MaxGasWanted = new(uint64(0)) }},
		{"missing max txs", func(p *pb.Epoch) { p.Params.MaxTxs = nil }},
		{"zero max txs", func(p *pb.Epoch) { p.Params.MaxTxs = new(uint64(0)) }},
		{"max txs exceeds limit", func(p *pb.Epoch) { p.Params.MaxTxs = new(MaxTxsPerLaneBlock + 1) }},
		{"missing overload", func(p *pb.Epoch) { p.Params.LaneRangeCap = nil }},
		{"zero overload", func(p *pb.Epoch) { p.Params.LaneRangeCap = new(uint64(0)) }},
		{"overload above cap", func(p *pb.Epoch) { p.Params.LaneRangeCap = new(uint64(MaxLaneRangeCap + 1)) }},
		{"missing buffer", func(p *pb.Epoch) { p.Params.LaneBufferCap = nil }},
		{"buffer below overload", func(p *pb.Epoch) { p.Params.LaneBufferCap = new(uint64(1)) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := EpochConv.Encode(ep)
			tc.change(raw)
			_, err := EpochConv.Decode(raw)
			require.Error(t, err)
		})
	}
}

func TestEpochAcceptsLaneRangeCapForMaxValidators(t *testing.T) {
	rng := utils.TestRng()
	committee, _ := GenCommittee(rng, MaxValidators)
	params := DefaultEpochParams()
	paramsBuilder := params.ToBuilder()
	paramsBuilder.LaneRangeCap = MaxLaneRangeCap
	params = utils.OrPanic1(paramsBuilder.Build())
	config := utils.OrPanic1(NewEpochConfig(1, 3))
	registry, err := GenesisRegistry(weightsOf(committee), config, params)
	require.NoError(t, err)
	e := registry.Epochs()[0]
	require.Equal(t, uint64(MaxValidators*MaxLaneRangeCap), e.MaxLaneBlocksInProposal())
	restored, err := EpochConv.Decode(EpochConv.Encode(e))
	require.NoError(t, err)
	require.Equal(t, params, restored.Params())
}

func TestEpochParamsBuilder(t *testing.T) {
	original := DefaultEpochParams()
	originalMaxTxs := original.MaxTxs()
	builder := original.ToBuilder()
	builder.MaxTxs = 7
	params, err := builder.Build()
	require.NoError(t, err)
	require.Equal(t, builder, params.ToBuilder())
	require.Equal(t, uint64(7), params.MaxTxs())
	require.Equal(t, originalMaxTxs, original.MaxTxs())

	builder.MaxTxs = 0
	_, err = builder.Build()
	require.Error(t, err)
	require.Equal(t, uint64(7), params.MaxTxs())
}
