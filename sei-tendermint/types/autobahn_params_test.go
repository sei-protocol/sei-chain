package types

import (
	"encoding/json"
	"testing"
	"time"

	atypes "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/types"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	jsonutil "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/json"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

func TestAutobahnParamsValidate(t *testing.T) {
	for _, tc := range []struct {
		name     string
		timeout  time.Duration
		interval time.Duration
		valid    bool
	}{
		{"zero interval", time.Second, 0, false},
		{"zero timeout", 0, 0, false},
		{"negative timeout", -time.Second, 0, false},
		{"negative interval", time.Second, -time.Nanosecond, false},
		{"interval below timeout", time.Second, 500 * time.Millisecond, true},
		{"interval equals timeout", time.Second, time.Second, false},
		{"interval above timeout", time.Second, 2 * time.Second, false},
		{"subsecond timeout", 500 * time.Millisecond, 250 * time.Millisecond, true},
		{"just short enough", time.Second, time.Second - time.Nanosecond, true},
		{"just too long", time.Second, time.Second + time.Nanosecond, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params := AutobahnParams{ViewTimeout: utils.Some(jsonutil.Duration(tc.timeout)), RoadInterval: utils.Some(jsonutil.Duration(tc.interval))}
			doc := &GenesisDoc{ChainID: "test-chain", Autobahn: utils.Some(params)}
			if !tc.valid {
				require.Error(t, params.Validate())
				require.Error(t, doc.ValidateAndComplete())
				return
			}
			require.NoError(t, params.Validate())
			require.NoError(t, doc.ValidateAndComplete())
			data, err := json.Marshal(doc)
			require.NoError(t, err)
			decoded, err := GenesisDocFromJSON(data)
			require.NoError(t, err)
			require.Equal(t, utils.Some(params), decoded.Autobahn)
		})
	}
}

func TestAutobahnParamsPartialJSON(t *testing.T) {
	for _, tc := range []struct {
		name  string
		raw   string
		want  AutobahnParams
		epoch *atypes.EpochParams
	}{
		{"empty", `{}`, AutobahnParams{}, atypes.DefaultEpochParams()},
		{"epoch only", `{"epoch_length":"3"}`, AutobahnParams{EpochLength: utils.Some(jsonutil.Uint64(3))}, utils.OrPanic1(atypes.EpochParamsBuilder{
			EpochLength:   3,
			ViewTimeout:   1500 * time.Millisecond,
			RoadInterval:  150 * time.Millisecond,
			LaneRangeCap:  10,
			LaneBufferCap: 60,
		}.Build())},
		{"view only", `{"view_timeout":"3s"}`, AutobahnParams{ViewTimeout: utils.Some(jsonutil.Duration(3 * time.Second))}, utils.OrPanic1(atypes.EpochParamsBuilder{
			EpochLength:   108_000,
			ViewTimeout:   3 * time.Second,
			RoadInterval:  150 * time.Millisecond,
			LaneRangeCap:  10,
			LaneBufferCap: 60,
		}.Build())},
		{"road only", `{"road_interval":"500ms"}`, AutobahnParams{RoadInterval: utils.Some(jsonutil.Duration(500 * time.Millisecond))}, utils.OrPanic1(atypes.EpochParamsBuilder{
			EpochLength:   108_000,
			ViewTimeout:   1500 * time.Millisecond,
			RoadInterval:  500 * time.Millisecond,
			LaneRangeCap:  10,
			LaneBufferCap: 60,
		}.Build())},
		{"overload only", `{"lane_range_cap":"7"}`, AutobahnParams{LaneRangeCap: utils.Some(jsonutil.Uint64(7))}, utils.OrPanic1(atypes.EpochParamsBuilder{
			EpochLength:   108_000,
			ViewTimeout:   1500 * time.Millisecond,
			RoadInterval:  150 * time.Millisecond,
			LaneRangeCap:  7,
			LaneBufferCap: 60,
		}.Build())},
		{"buffer only", `{"lane_buffer_cap":"90"}`, AutobahnParams{LaneBufferCap: utils.Some(jsonutil.Uint64(90))}, utils.OrPanic1(atypes.EpochParamsBuilder{
			EpochLength:   108_000,
			ViewTimeout:   1500 * time.Millisecond,
			RoadInterval:  150 * time.Millisecond,
			LaneRangeCap:  10,
			LaneBufferCap: 90,
		}.Build())},
		{"deprecated intervals ignored", `{"min_road_block_interval":"-1s","lane_block_interval":"0s"}`, AutobahnParams{MinRoadBlockInterval: utils.Some(jsonutil.Duration(-time.Second)), LaneBlockInterval: utils.Some(jsonutil.Duration(0))}, atypes.DefaultEpochParams()},
		{"null fields", `{"road_interval":null,"lane_range_cap":null,"lane_buffer_cap":null}`, AutobahnParams{}, atypes.DefaultEpochParams()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := GenesisDocFromJSON([]byte(`{"chain_id":"test-chain","autobahn":` + tc.raw + `}`))
			require.NoError(t, err)
			params := doc.Autobahn.OrPanic("params")
			require.Equal(t, tc.want, params)
			require.Equal(t, tc.epoch, utils.OrPanic1(params.GetEpochParams()))
			require.NoError(t, doc.ValidateAndComplete())
			encoded, err := json.Marshal(doc)
			require.NoError(t, err)
			decoded, err := GenesisDocFromJSON(encoded)
			require.NoError(t, err)
			require.Equal(t, doc.Autobahn, decoded.Autobahn)
		})
	}
}

func TestAutobahnParamsInvalidOverrides(t *testing.T) {
	for _, raw := range []string{
		`{"view_timeout":"0s"}`,
		`{"view_timeout":"100ms"}`,
		`{"road_interval":"-1ns"}`,
		`{"epoch_length":"0"}`,
		`{"epoch_length":"-1"}`,
		`{"epoch_length":"18446744073709551616"}`,
		`{"epoch_length":0}`,
		`{"epoch_length":-1}`,
		`{"road_interval":"0s"}`,
		`{"lane_range_cap":"0"}`,
		`{"lane_buffer_cap":"0"}`,
		`{"lane_buffer_cap":"9"}`,
		`{"lane_range_cap":"21"}`,
		`{"lane_buffer_cap":"18446744073709551615"}`,
		`{"view_timeout":1500000000}`,
		`{"min_road_block_interval":200000000}`,
		`{"epoch_length":3}`,
		`{"lane_block_interval":150000000}`,
	} {
		t.Run(raw, func(t *testing.T) {
			_, err := GenesisDocFromJSON([]byte(`{"chain_id":"test-chain","autobahn":` + raw + `}`))
			require.Error(t, err)
		})
	}
}

func TestAutobahnParamsIntervalEncoding(t *testing.T) {
	for _, tc := range []struct {
		name   string
		params AutobahnParams
		want   string
	}{
		{"unset fields are omitted", AutobahnParams{}, `{}`},
		{"road override", AutobahnParams{MinRoadBlockInterval: utils.Some(jsonutil.Duration(200 * time.Millisecond))}, `{"min_road_block_interval":"200ms"}`},
		{"explicit zero is retained", AutobahnParams{MinRoadBlockInterval: utils.Some(jsonutil.Duration(0))}, `{"min_road_block_interval":"0s"}`},
		{"all overrides", AutobahnParams{ViewTimeout: utils.Some(jsonutil.Duration(1500 * time.Millisecond)), MinRoadBlockInterval: utils.Some(jsonutil.Duration(500 * time.Millisecond)), EpochLength: utils.Some(jsonutil.Uint64(108000)), LaneBlockInterval: utils.Some(jsonutil.Duration(150 * time.Millisecond))}, `{"view_timeout":"1.5s","epoch_length":"108000","min_road_block_interval":"500ms","lane_block_interval":"150ms"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			encoded, err := json.Marshal(tc.params)
			require.NoError(t, err)
			require.Equal(t, tc.want, string(encoded))
			var decoded AutobahnParams
			require.NoError(t, json.Unmarshal(encoded, &decoded))
			require.Equal(t, tc.params, decoded)
		})
	}
}

func TestAutobahnParamsJSONUpdates(t *testing.T) {
	params := AutobahnParams{RoadInterval: utils.Some(jsonutil.Duration(500 * time.Millisecond))}
	require.NoError(t, json.Unmarshal([]byte(`{"epoch_length":"3"}`), &params))
	require.Equal(t, 500*time.Millisecond, utils.OrPanic1(params.GetEpochParams()).RoadInterval())
	require.Equal(t, atypes.RoadHeight(3), utils.OrPanic1(params.GetEpochParams()).EpochLength())
	require.NoError(t, json.Unmarshal([]byte(`{"road_interval":null}`), &params))
	require.False(t, params.RoadInterval.IsPresent())
	defaults := atypes.DefaultEpochParams()
	defaultsBuilder := defaults.ToBuilder()
	defaultsBuilder.EpochLength = 3
	defaults = utils.OrPanic1(defaultsBuilder.Build())
	require.Equal(t, defaults, utils.OrPanic1(params.GetEpochParams()))
}

func TestGenesisPreservesAbsentAutobahn(t *testing.T) {
	for _, tc := range []struct{ name, raw string }{
		{"omitted", `{"chain_id":"test-chain"}`},
		{"null", `{"chain_id":"test-chain","autobahn":null}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := GenesisDocFromJSON([]byte(tc.raw))
			require.NoError(t, err)
			require.False(t, doc.Autobahn.IsPresent())
			require.NoError(t, doc.ValidateAndComplete())
			require.False(t, doc.Autobahn.IsPresent())
			data, err := json.Marshal(doc)
			require.NoError(t, err)
			var fields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(data, &fields))
			_, present := fields["autobahn"]
			require.False(t, present)
		})
	}
}
