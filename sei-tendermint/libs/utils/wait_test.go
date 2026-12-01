package utils

import (
	"encoding/json"
	"testing"
	"time"
)

func TestJSON(t *testing.T) {
	var got, want struct{ X Duration }
	want.X = Duration(100 * time.Millisecond)
	j, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s", j)
	if err := json.Unmarshal(j, &got); err != nil {
		t.Fatal(err)
	}
	if err := TestDiff(want, got); err != nil {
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
	var got struct{ Timeout Duration }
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
			got := Duration(time.Second)
			if err := json.Unmarshal([]byte(tc.raw), &got); err != nil {
				t.Fatal(err)
			}
			if got.Duration() != tc.want {
				t.Fatalf("decoded duration = %v, want %v", got.Duration(), tc.want)
			}
		})
	}
}
