package rpc

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	abevm "github.com/sei-protocol/sei-chain/sei-tendermint/autobahn/evm"

	"github.com/stretchr/testify/require"

	"github.com/sei-protocol/sei-chain/giga/evmonly"
)

// gzipServer serves a test backend through the HTTP listener's handler.
func gzipServer(t *testing.T) *httptest.Server {
	t.Helper()
	backend := &testBackend{chainID: func() abevm.ChainID { return 713700 }}
	handler, err := newFixtureHandler(backend, evmonly.NewMemoryReceiptStore(), noRPCLimits)
	require.NoError(t, err)
	t.Cleanup(handler.Stop)
	server := httptest.NewServer(httpHandler(backend, handler, noRPCLimits.MaxRequestBodyBytes))
	t.Cleanup(server.Close)
	return server
}

// postJSON posts body as a JSON-RPC request with the given Content-Encoding, and returns the
// response status and body.
func postJSON(t *testing.T, url string, body []byte, encoding string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	if encoding != "" {
		req.Header.Set("Content-Encoding", encoding)
	}
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	got, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, got
}

func gzipBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	_, err := w.Write(data)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	return buf.Bytes()
}

func TestHTTPAcceptsGzipRequestBodies(t *testing.T) {
	server := gzipServer(t)
	request := []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_chainId","params":[]}`)
	for _, encoding := range []string{"gzip", "GZIP"} {
		status, body := postJSON(t, server.URL, gzipBytes(t, request), encoding)
		require.Equal(t, http.StatusOK, status, string(body))
		var resp struct {
			Result string `json:"result"`
		}
		require.NoError(t, json.Unmarshal(body, &resp))
		require.Equal(t, "0xae3e4", resp.Result)
	}
}

func TestHTTPRejectsInvalidGzipRequestBodies(t *testing.T) {
	server := gzipServer(t)
	status, body := postJSON(t, server.URL, []byte(`{"jsonrpc":"2.0","id":1,"method":"eth_chainId"}`), "gzip")
	require.Equal(t, http.StatusBadRequest, status)
	require.Contains(t, string(body), "invalid gzip request body")
}

// The body limit applies to the decompressed body, so a small compressed body cannot expand past it,
// even when the bytes past the limit are whitespace that truncation would leave as valid JSON.
func TestHTTPLimitsDecompressedGzipRequestBodies(t *testing.T) {
	server := gzipServer(t)
	limit := noRPCLimits.MaxRequestBodyBytes
	call := `{"jsonrpc":"2.0","id":1,"method":"eth_chainId","params":[]}`
	for _, tc := range []struct {
		name    string
		request string
		want    int
	}{
		{name: "oversized param", request: `{"jsonrpc":"2.0","id":1,"method":"eth_chainId","params":["` + strings.Repeat("a", limit) + `"]}`, want: http.StatusRequestEntityTooLarge},
		{name: "trailing whitespace past the limit", request: call + strings.Repeat(" ", limit+1-len(call)), want: http.StatusRequestEntityTooLarge},
		{name: "exactly at the limit", request: call + strings.Repeat(" ", limit-len(call)), want: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			compressed := gzipBytes(t, []byte(tc.request))
			require.Less(t, len(compressed), limit)
			status, body := postJSON(t, server.URL, compressed, "gzip")
			require.Equal(t, tc.want, status, string(body))
		})
	}
}
