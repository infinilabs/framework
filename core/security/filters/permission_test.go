package filters

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"infini.sh/framework/core/api"
	httprouter "infini.sh/framework/core/api/router"
	"infini.sh/framework/core/global"
	"infini.sh/framework/core/security"
)

func TestPermissionFilter403ShortCircuit(t *testing.T) {
	originalAuthEnabled := global.Env().SystemConfig.WebAppConfig.Security.Enabled
	global.Env().SystemConfig.WebAppConfig.Security.Enabled = true
	t.Cleanup(func() {
		global.Env().SystemConfig.WebAppConfig.Security.Enabled = originalAuthEnabled
	})

	user := &security.UserSessionInfo{
		Provider:               security.DefaultNativeAuthBackend,
		Login:                  "trace-test-user",
		UserID:                 "trace-test-user-id",
		UserAssignedPermission: security.NewUserAssignedPermission(nil, nil),
	}
	req := httptest.NewRequest(http.MethodGet, "/_license/info", nil)
	req, _ = security.EnsureAuthTraceID(req)
	req = req.WithContext(security.AddUserToContext(req.Context(), user))

	options := &api.HandlerOptions{}
	api.RequirePermission(security.GetOrInitPermission("trace_test", "license", "info"))(options)

	nextCalled := false
	handler := (&PermissionFilter{}).ApplyFilter(http.MethodGet, "/_license/info", options,
		func(http.ResponseWriter, *http.Request, httprouter.Params) {
			nextCalled = true
		})
	response := httptest.NewRecorder()
	handler(response, req, nil)

	if response.Code != http.StatusForbidden {
		t.Fatalf("expected permission filter to return 403, got %d: %s", response.Code, response.Body.String())
	}
	if nextCalled {
		t.Fatal("permission filter must short-circuit instead of invoking the next handler")
	}
	if security.AuthTraceID(req) == "" {
		t.Fatal("expected the short-circuited request to retain its trace ID")
	}
}
