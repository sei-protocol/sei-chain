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
		{"unlimited", time.Second, 0, true},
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
			params := AutobahnParams{ViewTimeout: utils.Some(jsonutil.Duration(tc.timeout)), MinRoadBlockInterval: utils.Some(jsonutil.Duration(tc.interval))}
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
		view  time.Duration
		road  time.Duration
		epoch atypes.RoadHeight
		lane  time.Duration
	}{
		{"empty", `{}`, AutobahnParams{}, 1500 * time.Millisecond, 200 * time.Millisecond, 108000, 150 * time.Millisecond},
		{"legacy view timeout", `{"view_timeout":"1500000000"}`, AutobahnParams{ViewTimeout: utils.Some(jsonutil.Duration(1500 * time.Millisecond))}, 1500 * time.Millisecond, 200 * time.Millisecond, 108000, 150 * time.Millisecond},
		{"view only", `{"view_timeout":"3s"}`, AutobahnParams{ViewTimeout: utils.Some(jsonutil.Duration(3 * time.Second))}, 3 * time.Second, 200 * time.Millisecond, 108000, 150 * time.Millisecond},
		{"road only", `{"min_road_block_interval":"500ms"}`, AutobahnParams{MinRoadBlockInterval: utils.Some(jsonutil.Duration(500 * time.Millisecond))}, 1500 * time.Millisecond, 500 * time.Millisecond, 108000, 150 * time.Millisecond},
		{"explicit unlimited", `{"min_road_block_interval":"0s"}`, AutobahnParams{MinRoadBlockInterval: utils.Some(jsonutil.Duration(0))}, 1500 * time.Millisecond, 0, 108000, 150 * time.Millisecond},
		{"legacy epoch", `{"epoch_length":"108000"}`, AutobahnParams{EpochLength: utils.Some(jsonutil.Uint64(108000))}, 1500 * time.Millisecond, 200 * time.Millisecond, 108000, 150 * time.Millisecond},
		{"epoch only", `{"epoch_length":"3"}`, AutobahnParams{EpochLength: utils.Some(jsonutil.Uint64(3))}, 1500 * time.Millisecond, 200 * time.Millisecond, 3, 150 * time.Millisecond},
		{"lane only", `{"lane_block_interval":"50ms"}`, AutobahnParams{LaneBlockInterval: utils.Some(jsonutil.Duration(50 * time.Millisecond))}, 1500 * time.Millisecond, 200 * time.Millisecond, 108000, 50 * time.Millisecond},
		{"null fields", `{"view_timeout":null,"min_road_block_interval":null,"epoch_length":null,"lane_block_interval":null}`, AutobahnParams{}, 1500 * time.Millisecond, 200 * time.Millisecond, 108000, 150 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := GenesisDocFromJSON([]byte(`{"chain_id":"test-chain","autobahn":` + tc.raw + `}`))
			require.NoError(t, err)
			params := doc.Autobahn.OrPanic("expected Autobahn params")
			require.Equal(t, tc.want, params)
			require.Equal(t, tc.view, params.GetViewTimeout())
			require.Equal(t, tc.road, params.GetMinRoadBlockInterval())
			require.Equal(t, tc.epoch, params.GetEpochLength())
			require.Equal(t, tc.lane, params.GetLaneBlockInterval())
			require.NoError(t, params.Validate())
			require.NoError(t, doc.ValidateAndComplete())
			require.Equal(t, utils.Some(tc.want), doc.Autobahn)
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
		`{"min_road_block_interval":"-1ns"}`,
		`{"epoch_length":"0"}`,
		`{"epoch_length":"-1"}`,
		`{"epoch_length":"18446744073709551616"}`,
		`{"epoch_length":0}`,
		`{"epoch_length":-1}`,
		`{"lane_block_interval":"0s"}`,
		`{"lane_block_interval":"-1ns"}`,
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
		{"all overrides", AutobahnParams{ViewTimeout: utils.Some(jsonutil.Duration(1500 * time.Millisecond)), MinRoadBlockInterval: utils.Some(jsonutil.Duration(500 * time.Millisecond)), EpochLength: utils.Some(jsonutil.Uint64(108000)), LaneBlockInterval: utils.Some(jsonutil.Duration(150 * time.Millisecond))}, `{"view_timeout":"1.5s","min_road_block_interval":"500ms","epoch_length":"108000","lane_block_interval":"150ms"}`},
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
	params := AutobahnParams{ViewTimeout: utils.Some(jsonutil.Duration(3 * time.Second)), MinRoadBlockInterval: utils.Some(jsonutil.Duration(0))}
	require.NoError(t, json.Unmarshal([]byte(`{"epoch_length":"3"}`), &params))
	require.Equal(t, 3*time.Second, params.GetViewTimeout())
	require.Equal(t, time.Duration(0), params.GetMinRoadBlockInterval())
	require.Equal(t, atypes.RoadHeight(3), params.GetEpochLength())
	require.NoError(t, json.Unmarshal([]byte(`{"min_road_block_interval":null}`), &params))
	require.False(t, params.MinRoadBlockInterval.IsPresent())
	require.Equal(t, 200*time.Millisecond, params.GetMinRoadBlockInterval())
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
