package config

import (
	"encoding/json"
	"math"
	"net/url"
	"testing"
	"time"

	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils"
	jsonutil "github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/json"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/require"
	"github.com/sei-protocol/sei-chain/sei-tendermint/libs/utils/tcp"
)

func TestURLJSONReencode(t *testing.T) {
	want := URL{URL: &url.URL{
		Scheme:   "wss",
		Host:     "example.com:8546",
		Path:     "/rpc",
		RawQuery: "foo=bar&baz=qux",
	}}

	encoded, err := json.Marshal(want)
	require.NoError(t, err)

	var got URL
	require.NoError(t, json.Unmarshal(encoded, &got))
	require.NotNil(t, got.URL)
	require.Equal(t, want.String(), got.String())
}

func TestURLUnmarshalAcceptsWebSocket(t *testing.T) {
	for _, raw := range []string{"ws://example.com:8546", "wss://example.com:8546"} {
		var got URL
		require.NoError(t, json.Unmarshal([]byte(`"`+raw+`"`), &got))
		require.NotNil(t, got.URL)
		require.Equal(t, raw, got.String())
	}
}

func TestURLUnmarshalRejectsNonWebSocket(t *testing.T) {
	for _, raw := range []string{`"http://example.com:8545"`, `"https://example.com:8545"`, `"file://localhost/rpc"`} {
		var got URL
		require.Error(t, json.Unmarshal([]byte(raw), &got))
	}
}

func validAutobahnFileConfig() AutobahnFileConfig {
	return AutobahnFileConfig{
		Validators:         []AutobahnValidator{{Address: tcp.HostPort{Hostname: "validator.example", Port: 26656}}},
		DialInterval:       jsonutil.Duration(time.Second),
		PersistentStateDir: "autobahn",
	}
}

func TestAutobahnFileConfig_ValidateMaxConcurrentCheckTx(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value utils.Option[uint64]
		ok    bool
	}{
		{"absent", utils.None[uint64](), true},
		{"one", utils.Some[uint64](1), true},
		{"max_int32", utils.Some[uint64](math.MaxInt32), true},
		{"zero", utils.Some[uint64](0), false},
		{"over_max_int32", utils.Some[uint64](math.MaxInt32 + 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fc := validAutobahnFileConfig()
			require.NoError(t, fc.Validate())
			fc.MaxConcurrentCheckTx = tc.value
			if tc.ok {
				require.NoError(t, fc.Validate())
			} else {
				require.Error(t, fc.Validate())
			}
		})
	}
}

func TestAutobahnFileConfig_IgnoresLegacyBlockDB(t *testing.T) {
	fc := validAutobahnFileConfig()
	require.NoError(t, json.Unmarshal([]byte(`{"block_db":{"retention":"30s","gc_period":"5s","write_cache_size":1048576}}`), &fc))
	require.NoError(t, fc.Validate())
}

func TestAutobahnFileConfig_LocalEVMRPC(t *testing.T) {
	fc := validAutobahnFileConfig()
	require.NoError(t, fc.Validate())
	fc.EVMRPC = utils.Some(URL{URL: &url.URL{Scheme: "ws", Host: "local.example:8546"}})
	require.NoError(t, fc.Validate())
	encoded, err := json.Marshal(fc)
	require.NoError(t, err)
	var wire map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(encoded, &wire))
	require.Equal(t, `"ws://local.example:8546"`, string(wire["evmrpc"]))
	fc.EVMRPC = utils.Some(URL{URL: &url.URL{Scheme: "http", Host: "local.example:8545"}})
	require.Error(t, fc.Validate())
}
