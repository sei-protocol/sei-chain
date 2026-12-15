package json_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	jsonutil "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/json"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
)

func TestJSON(t *testing.T) {
	var got, want struct{ X jsonutil.Duration }
	want.X = jsonutil.Duration(100 * time.Millisecond)
	j, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s", j)
	if err := json.Unmarshal(j, &got); err != nil {
		t.Fatal(err)
	}
	if err := utils.TestDiff(want, got); err != nil {
		t.Fatal(err)
	}
}

func TestDurationLegacyJSON(t *testing.T) {
	legacy := struct {
		Timeout time.Duration `json:",string"`
	}{1500 * time.Millisecond}
	data, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	var got struct{ Timeout jsonutil.Duration }
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got.Timeout.Duration() != legacy.Timeout {
		t.Fatalf("decoded duration = %v, want %v", got.Timeout.Duration(), legacy.Timeout)
	}
}

func TestDurationJSONValues(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want time.Duration
	}{
		{`"1.5s"`, 1500 * time.Millisecond},
		{`"-1"`, -time.Nanosecond},
		{`"0"`, 0},
		{`"9223372036854775807"`, time.Duration(1<<63 - 1)},
		{`"-9223372036854775808"`, time.Duration(-1 << 63)},
		{`null`, time.Second},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			got := jsonutil.Duration(time.Second)
			if err := json.Unmarshal([]byte(tc.raw), &got); err != nil {
				t.Fatal(err)
			}
			if got.Duration() != tc.want {
				t.Fatalf("decoded duration = %v, want %v", got.Duration(), tc.want)
			}
		})
	}
}

func TestUint64JSON(t *testing.T) {
	for _, value := range []uint64{0, 3, 108000, 1<<53 + 1, 1<<64 - 1} {
		legacy := struct {
			Value uint64 `json:",string"`
		}{value}
		encoded, err := json.Marshal(legacy)
		require.NoError(t, err)
		var got struct{ Value jsonutil.Uint64 }
		require.NoError(t, json.Unmarshal(encoded, &got))
		require.Equal(t, jsonutil.Uint64(value), got.Value)
		roundTrip, err := json.Marshal(got)
		require.NoError(t, err)
		require.Equal(t, string(encoded), string(roundTrip))
		standalone, err := json.Marshal(got.Value)
		require.NoError(t, err)
		require.JSONEq(t, string(encoded), `{"Value":`+string(standalone)+`}`)
	}
}

func TestUint64InvalidJSON(t *testing.T) {
	for _, raw := range []string{`"-1"`, `"18446744073709551616"`, `"1.5"`, `"1e3"`, `""`, `"abc"`, `3`, `true`, `{}`, `[]`} {
		t.Run(raw, func(t *testing.T) {
			value := jsonutil.Uint64(7)
			require.Error(t, json.Unmarshal([]byte(raw), &value))
			require.Equal(t, jsonutil.Uint64(7), value)
		})
	}
}

func TestUint64NullJSON(t *testing.T) {
	value := jsonutil.Uint64(7)
	require.NoError(t, json.Unmarshal([]byte(`null`), &value))
	require.Equal(t, jsonutil.Uint64(7), value)
}
