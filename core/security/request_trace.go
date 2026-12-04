package security

import (
	"net/http"

	"infini.sh/framework/core/security/requesttrace"
)

const AuthTraceHeader = requesttrace.AuthTraceHeader

// EnsureAuthTraceID attaches a per-request authentication trace ID.
func EnsureAuthTraceID(req *http.Request) (*http.Request, string) {
	return requesttrace.EnsureAuthTraceID(req)
}

// AuthTraceID returns the trace ID attached to the request context.
func AuthTraceID(req *http.Request) string {
	return requesttrace.AuthTraceID(req)
}
