package security

import (
	"net/http/httptest"
	"testing"
)

func TestEnsureAuthTraceIDIsStableOnRequestContext(t *testing.T) {
	req := httptest.NewRequest("GET", "/_info", nil)
	first, firstID := EnsureAuthTraceID(req)
	if firstID == "" || firstID == "trace-unavailable" {
		t.Fatalf("expected generated trace ID, got %q", firstID)
	}
	if got := AuthTraceID(first); got != firstID {
		t.Fatalf("expected context trace ID %q, got %q", firstID, got)
	}
	second, secondID := EnsureAuthTraceID(first)
	if secondID != firstID || AuthTraceID(second) != firstID {
		t.Fatalf("expected trace ID to remain stable, first=%q second=%q", firstID, secondID)
	}
	if AuthTraceID(req) != "" {
		t.Fatal("expected original request context to remain unchanged")
	}
}
