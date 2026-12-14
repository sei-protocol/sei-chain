package evmrpc

import (
	"bytes"
	"io"
	"net/http"
)

// bodyBuffer reads each request body in full, up to maxBody bytes, before calling inner, so
// inner reads the body from memory. A body over maxBody bytes is refused with 413.
type bodyBuffer struct {
	inner   http.Handler
	maxBody int64
}

// newBodyBuffer wraps inner in a bodyBuffer. maxBody <= 0 uses defaultMaxRequestBodyBytes.
func newBodyBuffer(inner http.Handler, maxBody int64) http.Handler {
	return &bodyBuffer{inner: inner, maxBody: effectiveMaxRequestBodyBytes(maxBody)}
}

func (b *bodyBuffer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := readBoundedBody(r.Body, b.maxBody)
	if err != nil {
		if isRequestBodyTooLarge(err) {
			recordRequestRejected(r.Context(), rejectReasonOversize)
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	b.inner.ServeHTTP(w, r)
}
