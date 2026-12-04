package security

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http"
)

const authTraceContextKey = "infini-auth-trace-id"
const AuthTraceHeader = "X-Auth-Trace-ID"

// EnsureAuthTraceID attaches a per-request authentication trace ID and returns
// a request-local copy. A caller-supplied ID is deliberately not trusted.
func EnsureAuthTraceID(req *http.Request) (*http.Request, string) {
	if req == nil {
		return req, ""
	}
	if id, ok := req.Context().Value(authTraceContextKey).(string); ok && id != "" {
		return req, id
	}
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return req, "trace-unavailable"
	}
	id := hex.EncodeToString(raw[:])
	return req.WithContext(context.WithValue(req.Context(), authTraceContextKey, id)), id
}

// AuthTraceID returns the trace ID attached by EnsureAuthTraceID.
func AuthTraceID(req *http.Request) string {
	if req == nil {
		return ""
	}
	id, _ := req.Context().Value(authTraceContextKey).(string)
	return id
}
