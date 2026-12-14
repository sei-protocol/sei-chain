package evmrpc

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/require"
)

// TestBodyBuffer_RaisedBodyLimitNotTruncated guards against bodyBuffer truncating a request
// body at the 5MiB go-ethereum default when the configured max_request_body_bytes is raised
// above it. With a raised limit the full body must reach the inner JSON-RPC handler intact.
func TestBodyBuffer_RaisedBodyLimitNotTruncated(t *testing.T) {
	const maxBody = 8 * 1024 * 1024 // raised above the 5MiB go-ethereum default
	var gotLen int
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("inner read: %v", err)
		}
		gotLen = len(b)
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x1"}`))
	})
	h := newBodyBuffer(inner, maxBody)

	// A padded param pushes the body well past 5MiB.
	pad := strings.Repeat("a", 6*1024*1024)
	body := `{"jsonrpc":"2.0","id":1,"method":"eth_call","params":["` + pad + `"]}`
	if int64(len(body)) <= defaultMaxRequestBodyBytes {
		t.Fatalf("test body %d must exceed 5MiB to exercise truncation", len(body))
	}
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if gotLen != len(body) {
		t.Fatalf("inner saw %d bytes, want full body %d (truncated at bodyBuffer)", gotLen, len(body))
	}
}

func TestBodyBuffer_OverLimitBodyRejectedNotTruncated(t *testing.T) {
	const maxBody = 1024
	innerCalled := false
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		innerCalled = true
	})
	h := newBodyBuffer(inner, maxBody)

	// Body exceeds maxBody. bodyBuffer must reject with 413 rather than silently
	// truncating to maxBody and forwarding to the inner handler.
	pad := strings.Repeat("a", maxBody)
	body := `{"jsonrpc":"2.0","id":1,"method":"eth_call","params":["` + pad + `"]}`
	if int64(len(body)) <= maxBody {
		t.Fatalf("test body %d must exceed maxBody %d", len(body), maxBody)
	}
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("got status %d, want 413", rec.Code)
	}
	if innerCalled {
		t.Fatal("inner handler must not be invoked for an over-limit body")
	}
}

func TestBodyBuffer_BodyExactlyAtLimitForwarded(t *testing.T) {
	const maxBody = 4096
	var gotLen int
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("inner read: %v", err)
		}
		gotLen = len(b)
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x1"}`))
	})
	h := newBodyBuffer(inner, maxBody)

	prefix := `{"jsonrpc":"2.0","id":1,"method":"eth_call","params":["`
	suffix := `"]}`
	pad := strings.Repeat("a", maxBody-len(prefix)-len(suffix))
	body := prefix + pad + suffix
	if int64(len(body)) != maxBody {
		t.Fatalf("test body %d must equal maxBody %d", len(body), maxBody)
	}
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("got status %d, want 200 for body exactly at limit", rec.Code)
	}
	if gotLen != len(body) {
		t.Fatalf("inner saw %d bytes, want full body %d", gotLen, len(body))
	}
}

// TestComposedStack_OverLimitRejectedConsistently exercises the production wrapping with rate
// limiting disabled (requestSizeLimiter -> bodyBuffer -> base) so bodyBuffer and the limiter are
// tested in composition, not just in isolation. Both an over-limit chunked body (ContentLength ==
// -1, which slips past the limiter's header-only check) and an over-limit declared-length body
// must be rejected with 413 without reaching the inner handler, and an at-limit body must pass.
func TestComposedStack_OverLimitRejectedConsistently(t *testing.T) {
	const maxBody = 1024
	prefix := `{"jsonrpc":"2.0","id":1,"method":"eth_call","params":["`
	suffix := `"]}`

	mkBody := func(total int) string {
		return prefix + strings.Repeat("a", total-len(prefix)-len(suffix)) + suffix
	}

	cases := []struct {
		name          string
		bodyLen       int
		chunked       bool // ContentLength == -1
		wantStatus    int
		wantForwarded bool
	}{
		{"chunked oversize", maxBody + 64, true, http.StatusRequestEntityTooLarge, false},
		{"declared oversize", maxBody + 64, false, http.StatusRequestEntityTooLarge, false},
		{"at limit forwarded", maxBody, false, http.StatusOK, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			forwarded := false
			base := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				forwarded = true
				_, _ = io.ReadAll(r.Body)
				_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x1"}`))
			})
			stack := newRequestSizeLimiter(newBodyBuffer(base, maxBody), maxBody, 0, 0)

			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(mkBody(tc.bodyLen)))
			req.Header.Set("Content-Type", "application/json")
			if tc.chunked {
				req.ContentLength = -1
			}
			rec := httptest.NewRecorder()
			stack.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body %q)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if forwarded != tc.wantForwarded {
				t.Fatalf("forwarded to inner = %v, want %v", forwarded, tc.wantForwarded)
			}
		})
	}
}

// heldRequestService is a JSON-RPC service whose test_hold method stays in flight until
// release is closed.
type heldRequestService struct {
	admitted chan struct{}
	release  chan struct{}
}

func (s *heldRequestService) Hold(_ string) string {
	s.admitted <- struct{}{}
	<-s.release
	return "ok"
}

// TestEnableRPC_BodyRejectionsWithoutRateLimiting runs the stack EnableRPC builds, with rate
// limiting disabled, against go-ethereum's rpc.Server over a real connection. A body over the
// cap is refused with 413 even when it declares no length, and a body that finds the byte
// budget held by an in-flight request is refused with 429.
func TestEnableRPC_BodyRejectionsWithoutRateLimiting(t *testing.T) {
	const maxBody = 1000
	svc := &heldRequestService{admitted: make(chan struct{}, 1), release: make(chan struct{})}
	cfg := HTTPConfig{Vhosts: []string{"*"}}
	cfg.maxRequestBodyBytes = maxBody
	cfg.maxConcurrentRequestBytes = 1500 // room for exactly one max-size body at a time
	url := startBehaviorHTTPServer(t, []rpc.API{{Namespace: "test", Service: svc}}, cfg)

	prefix := `{"jsonrpc":"2.0","id":1,"method":"test_hold","params":["`
	suffix := `"]}`
	fullSizeBody := prefix + strings.Repeat("x", maxBody-len(prefix)-len(suffix)) + suffix
	require.Len(t, fullSizeBody, maxBody)

	post := func(body io.Reader) int {
		req, err := http.NewRequest(http.MethodPost, url, body)
		if err != nil {
			return 0
		}
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0
		}
		defer func() { _ = res.Body.Close() }()
		_, _ = io.Copy(io.Discard, res.Body)
		return res.StatusCode
	}

	t.Run("chunked body over the cap", func(t *testing.T) {
		// A reader of unknown length is sent chunked, so the limiter's Content-Length check
		// cannot refuse it. The padding keeps the first maxBody bytes from parsing as a request.
		oversize := prefix + strings.Repeat("x", 2*maxBody) + suffix
		require.Equal(t, http.StatusRequestEntityTooLarge, post(io.NopCloser(strings.NewReader(oversize))))
	})

	t.Run("byte budget held by an in-flight request", func(t *testing.T) {
		first := make(chan int, 1)
		go func() { first <- post(strings.NewReader(fullSizeBody)) }()
		select {
		case <-svc.admitted:
		case code := <-first:
			t.Fatalf("first request finished with %d before reaching the service", code)
		}

		second := post(strings.NewReader(fullSizeBody))
		close(svc.release)
		require.Equal(t, http.StatusTooManyRequests, second)
		require.Equal(t, http.StatusOK, <-first)
	})
}
