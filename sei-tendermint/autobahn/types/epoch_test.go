package types

import (
	"fmt"
	"math"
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
		for _, length := range []RoadHeight{1, 10, DefaultEpochParams().EpochLength()} {
			t.Run(fmt.Sprintf("first=%d/length=%d", first, length), func(t *testing.T) {
				rng := utils.TestRng()
				committee := utils.OrPanic1(NewCommittee(TestChainID, map[PublicKey]uint64{GenPublicKey(rng): 1}))
				params := TestEpochParams(length)
				ep := NewEpoch(0, first, committee, params)
				require.Equal(t, RoadRange{First: first, Next: first + length}, ep.RoadRange())
				require.Equal(t, uint64(params.EpochLength()), ep.RoadRange().Len())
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

	ep1 := NewEpoch(1, 0, utils.OrPanic1(NewCommittee(TestChainID, map[PublicKey]uint64{a: 1, c: 1})), DefaultEpochParams())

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
		EpochLength:   108_000,
		ViewTimeout:   2 * time.Second,
		RoadInterval:  350 * time.Millisecond,
		LaneRangeCap:  17,
		LaneBufferCap: 23,
		MaxGas:        120_000_000,
		MaxGasWanted:  60_000_000,
		MaxTxs:        1_500,
	}.Build())
	weights := weightsOf(committee)
	paramsBuilder := params.ToBuilder()
	paramsBuilder.EpochLength = 3
	params = utils.OrPanic1(paramsBuilder.Build())
	registry, err := GenesisRegistry(TestChainID, weights, 1, params)
	require.NoError(t, err)
	next, err := registry.Advance(3, weights, params)
	require.NoError(t, err)
	encoded := protoutils.Marshal(EpochRegistryConv.Encode(next.OrPanic("next registry")))
	raw, err := protoutils.Unmarshal[*pb.EpochRegistry](encoded)
	require.NoError(t, err)
	restored, err := EpochRegistryConv.DecodeReq(raw)
	require.NoError(t, err)
	for _, e := range restored.Epochs() {
		require.Equal(t, params, e.Params())
		require.Equal(t, uint64(params.EpochLength()), e.RoadRange().Len())
		require.Equal(t, 3*params.LaneRangeCap(), e.MaxLaneBlocksInProposal())
		require.Equal(t, 3*params.LaneBufferCap(), e.TotalLaneBufferCap())
	}
}

func TestEpochRegistryDecodeRejectsEpochsOfTwoChains(t *testing.T) {
	rng := utils.TestRng()
	weights := map[PublicKey]uint64{GenSecretKey(rng).Public(): 1}
	registry := utils.OrPanic1(GenesisRegistry(TestChainID, weights, 1, DefaultEpochParams()))
	p := EpochRegistryConv.Encode(registry)
	p.Epochs[len(p.Epochs)-1].Committee.ChainId = new(uint64(OtherTestChainID))
	_, err := EpochRegistryConv.Decode(p)
	require.ErrorIs(t, err, ErrWrongChainID{Got: OtherTestChainID, Want: TestChainID})
}

func TestEpochDecodeRejectsInvalidParams(t *testing.T) {
	rng := utils.TestRng()
	ep := GenEpochWithCommittee(rng, utils.OrPanic1(NewCommittee(TestChainID, map[PublicKey]uint64{GenSecretKey(rng).Public(): 1})))
	for _, tc := range []struct {
		name   string
		change func(*pb.Epoch)
	}{
		{"missing params", func(p *pb.Epoch) { p.Params = nil }},
		{"missing epoch length", func(p *pb.Epoch) { p.Params.EpochLength = nil }},
		{"zero epoch length", func(p *pb.Epoch) { p.Params.EpochLength = new(uint64(0)) }},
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

func TestEpochDecodeChecksLength(t *testing.T) {
	for _, length := range []uint64{9, 10, 11} {
		t.Run(fmt.Sprint(length), func(t *testing.T) {
			rng := utils.TestRng()
			committee := utils.OrPanic1(NewCommittee(TestChainID, map[PublicKey]uint64{GenPublicKey(rng): 1}))
			params := DefaultEpochParams().ToBuilder()
			params.EpochLength = 10
			ep := NewEpoch(0, 20, committee, utils.OrPanic1(params.Build()))
			raw := EpochConv.Encode(ep)
			raw.Params.EpochLength = new(length)
			decoded, err := EpochConv.Decode(raw)
			if length != 10 {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, ep, decoded)
		})
	}
}

func TestEpochAcceptsLaneRangeCapForMaxValidators(t *testing.T) {
	rng := utils.TestRng()
	committee, _ := GenCommittee(rng, MaxValidators)
	params := DefaultEpochParams()
	paramsBuilder := params.ToBuilder()
	paramsBuilder.LaneRangeCap = MaxLaneRangeCap
	paramsBuilder.EpochLength = 3
	params = utils.OrPanic1(paramsBuilder.Build())
	registry, err := GenesisRegistry(TestChainID, weightsOf(committee), 1, params)
	require.NoError(t, err)
	e := registry.Epochs()[0]
	require.Equal(t, uint64(MaxValidators*MaxLaneRangeCap), e.MaxLaneBlocksInProposal())
	restored, err := EpochConv.Decode(EpochConv.Encode(e))
	require.NoError(t, err)
	require.Equal(t, params, restored.Params())
}

func TestEpochParamsBuilder(t *testing.T) {
	original := DefaultEpochParams()
	originalEpochLength := original.EpochLength()
	builder := original.ToBuilder()
	builder.EpochLength = 7
	params, err := builder.Build()
	require.NoError(t, err)
	require.Equal(t, builder, params.ToBuilder())
	require.Equal(t, RoadHeight(7), params.EpochLength())
	require.Equal(t, originalEpochLength, original.EpochLength())

	builder.EpochLength = 0
	_, err = builder.Build()
	require.Error(t, err)
	require.Equal(t, RoadHeight(7), params.EpochLength())
}

func TestAdvanceAdoptsTheGivenParams(t *testing.T) {
	rng := utils.TestRng()
	committee, _ := GenCommittee(rng, 3)
	weights := weightsOf(committee)
	genesisBuilder := DefaultEpochParams().ToBuilder()
	genesisBuilder.EpochLength = 3
	genesis := utils.OrPanic1(genesisBuilder.Build())
	nextBuilder := genesis.ToBuilder()
	nextBuilder.LaneRangeCap = 11
	next := utils.OrPanic1(nextBuilder.Build())
	registry, err := GenesisRegistry(TestChainID, weights, 1, genesis)
	require.NoError(t, err)

	advanced, err := registry.Advance(3, weights, next)
	require.NoError(t, err)
	epochs := advanced.OrPanic("advanced registry").Epochs()
	newest := epochs[len(epochs)-1]
	require.Equal(t, next, newest.Params())
	require.Equal(t, genesis, epochs[len(epochs)-2].Params())
}

func TestGenesisRegistryRejectsRoadOverflow(t *testing.T) {
	rng := utils.TestRng()
	committee, _ := GenCommittee(rng, 3)
	builder := DefaultEpochParams().ToBuilder()
	builder.EpochLength = 3
	params := utils.OrPanic1(builder.Build())
	_, err := GenesisRegistry(TestChainID, weightsOf(committee), math.MaxUint64-2, params)
	require.ErrorContains(t, err, "overflow RoadHeight")
}

func TestAdvanceRejectsRoadOverflow(t *testing.T) {
	rng := utils.TestRng()
	committee, _ := GenCommittee(rng, 3)
	weights := weightsOf(committee)
	builder := DefaultEpochParams().ToBuilder()
	builder.EpochLength = 3
	params := utils.OrPanic1(builder.Build())
	// Epoch 0: [Max-6, Max-3), epoch 1: [Max-3, Max). Advancing epoch 2 with length 3 overflows.
	registry, err := GenesisRegistry(TestChainID, weights, math.MaxUint64-6, params)
	require.NoError(t, err)
	_, err = registry.Advance(math.MaxUint64-4, weights, params)
	require.ErrorContains(t, err, "overflow RoadHeight")
}
