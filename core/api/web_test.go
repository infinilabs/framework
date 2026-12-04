package api

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	httprouter "infini.sh/framework/core/api/router"
	"infini.sh/framework/core/config"
	"infini.sh/framework/core/security/requesttrace"
)

func newTestBinding(t *testing.T) string {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen on random port: %v", err)
	}
	defer listener.Close()

	return listener.Addr().String()
}

func TestWebsocketRegistrationPath(t *testing.T) {
	cfg := config.WebAppConfig{}
	cfg.WebsocketConfig.Enabled = true
	cfg.WebsocketConfig.BasePath = "/custom-ws"

	if got := getWebsocketRegistrationPath(cfg); got != "/custom-ws" {
		t.Fatalf("unexpected websocket path: %s", got)
	}

	cfg.WebsocketConfig.BasePath = ""
	if got := getWebsocketRegistrationPath(cfg); got != "/ws" {
		t.Fatalf("unexpected default websocket path: %s", got)
	}
}

func TestShouldRegisterWebsocketOnWeb(t *testing.T) {
	originalHandlers := registeredAPIFuncHandler
	t.Cleanup(func() {
		registeredAPIFuncHandler = originalHandlers
	})

	cfg := config.WebAppConfig{}
	cfg.WebsocketConfig.Enabled = true
	cfg.WebsocketConfig.BasePath = "/ws"
	cfg.EmbeddingAPI = true

	registeredAPIFuncHandler = map[string]func(http.ResponseWriter, *http.Request){
		"/ws": func(http.ResponseWriter, *http.Request) {},
	}

	if shouldRegisterWebsocketOnWeb(cfg) {
		t.Fatal("expected embedded API websocket registration to suppress duplicate web registration")
	}

	delete(registeredAPIFuncHandler, "/ws")
	if !shouldRegisterWebsocketOnWeb(cfg) {
		t.Fatal("expected websocket registration when no embedded API websocket handler exists")
	}

	cfg.EmbeddingAPI = false
	if !shouldRegisterWebsocketOnWeb(cfg) {
		t.Fatal("expected websocket registration when embedding_api is disabled")
	}
}

func TestShouldSkipEmbeddedAPIRoute(t *testing.T) {
	originalUIHandlers := registeredUIHandler
	originalUIMethodHandlers := registeredUIMethodHandler
	t.Cleanup(func() {
		registeredUIHandler = originalUIHandlers
		registeredUIMethodHandler = originalUIMethodHandlers
	})

	registeredUIHandler = map[string]http.Handler{
		"/": http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
	}
	registeredUIMethodHandler = map[Method]map[string]RegisteredAPIHandler{
		GET: {
			"/stats": {
				Handler: func(http.ResponseWriter, *http.Request, httprouter.Params) {},
			},
		},
	}

	if !shouldSkipEmbeddedAPIRoute("", "/") {
		t.Fatal("expected API root route to be skipped when UI root is registered")
	}
	if !shouldSkipEmbeddedAPIRoute(string(GET), "/stats") {
		t.Fatal("expected method-based UI route to suppress embedded API registration")
	}
	if !shouldSkipEmbeddedAPIRoute("", "/stats") {
		t.Fatal("expected UI method route to suppress embedded API func registration on same path")
	}
	if shouldSkipEmbeddedAPIRoute(string(GET), "/_info") {
		t.Fatal("expected unrelated API route not to be skipped")
	}
}

func TestRegisterMissingAPIMethodUIRoutesSkipsExistingUIRoutes(t *testing.T) {
	originalAPIHandlers := registeredAPIMethodHandler
	originalUIHandlers := registeredUIMethodHandler
	originalServer := srv
	originalRouter := uiRouter
	originalServeMux := uiServeMux
	t.Cleanup(func() {
		registeredAPIMethodHandler = originalAPIHandlers
		registeredUIMethodHandler = originalUIHandlers
		srv = originalServer
		uiRouter = originalRouter
		uiServeMux = originalServeMux
	})

	registeredAPIMethodHandler = map[string]map[string]func(http.ResponseWriter, *http.Request, httprouter.Params){
		http.MethodGet: {
			"/api-only": func(w http.ResponseWriter, _ *http.Request, _ httprouter.Params) {
				w.WriteHeader(http.StatusAccepted)
			},
			"/stats": func(w http.ResponseWriter, _ *http.Request, _ httprouter.Params) {
				w.WriteHeader(http.StatusNoContent)
			},
		},
	}
	registeredUIMethodHandler = map[Method]map[string]RegisteredAPIHandler{
		GET: {
			"/stats": {
				Handler: func(w http.ResponseWriter, _ *http.Request, _ httprouter.Params) {
					w.WriteHeader(http.StatusCreated)
				},
				Options: &HandlerOptions{},
			},
		},
	}

	RegisterMissingAPIMethodUIRoutes(func(w http.ResponseWriter, _ *http.Request, _ httprouter.Params) {
		w.WriteHeader(http.StatusOK)
	})

	webCfg := config.WebAppConfig{}
	webCfg.NetworkConfig.Binding = newTestBinding(t)
	StartWeb(webCfg)
	defer StopWeb(webCfg)

	resp := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api-only", nil)
	if err := ServeRegisteredUIRequest(resp, req); err != nil {
		t.Fatalf("serve api-only ui route: %v", err)
	}
	if resp.Code != http.StatusOK {
		t.Fatalf("expected missing API route to be mirrored onto web, got %d", resp.Code)
	}

	resp = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/stats", nil)
	if err := ServeRegisteredUIRequest(resp, req); err != nil {
		t.Fatalf("serve stats ui route: %v", err)
	}
	if resp.Code != http.StatusCreated {
		t.Fatalf("expected existing UI route to win over mirrored API route, got %d", resp.Code)
	}
}

func TestHandleUIMethodRegistersRouteAfterStartWeb(t *testing.T) {
	originalUIHandlers := registeredUIMethodHandler
	originalServer := srv
	originalRouter := uiRouter
	originalServeMux := uiServeMux
	t.Cleanup(func() {
		registeredUIMethodHandler = originalUIHandlers
		srv = originalServer
		uiRouter = originalRouter
		uiServeMux = originalServeMux
	})

	registeredUIMethodHandler = map[Method]map[string]RegisteredAPIHandler{}

	webCfg := config.WebAppConfig{}
	webCfg.NetworkConfig.Binding = newTestBinding(t)
	StartWeb(webCfg)
	defer StopWeb(webCfg)

	HandleUIMethod(GET, "/late-ui-route", func(w http.ResponseWriter, _ *http.Request, _ httprouter.Params) {
		w.WriteHeader(http.StatusAccepted)
	})

	resp := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/late-ui-route", nil)
	if err := ServeRegisteredUIRequest(resp, req); err != nil {
		t.Fatalf("serve late ui route: %v", err)
	}
	if resp.Code != http.StatusAccepted {
		t.Fatalf("expected late ui route to be available after web start, got %d", resp.Code)
	}
}

func TestStopWebFallsBackToCloseWhenGracefulShutdownTimesOut(t *testing.T) {
	originalUIHandlers := registeredUIMethodHandler
	originalServer := srv
	originalRouter := uiRouter
	originalServeMux := uiServeMux
	originalTimeout := webShutdownTimeout
	t.Cleanup(func() {
		registeredUIMethodHandler = originalUIHandlers
		srv = originalServer
		uiRouter = originalRouter
		uiServeMux = originalServeMux
		webShutdownTimeout = originalTimeout
	})

	registeredUIMethodHandler = map[Method]map[string]RegisteredAPIHandler{}
	webCfg := config.WebAppConfig{}
	webCfg.NetworkConfig.Binding = newTestBinding(t)
	StartWeb(webCfg)

	started := make(chan struct{})
	release := make(chan struct{})
	HandleUIMethod(GET, "/shutdown-timeout", func(w http.ResponseWriter, req *http.Request, _ httprouter.Params) {
		close(started)
		select {
		case <-release:
		case <-req.Context().Done():
		}
		w.WriteHeader(http.StatusOK)
	})

	clientDone := make(chan struct{})
	go func() {
		defer close(clientDone)
		_, _ = http.Get("http://" + webCfg.NetworkConfig.Binding + "/shutdown-timeout")
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("request did not reach blocking handler")
	}

	webShutdownTimeout = 50 * time.Millisecond

	stopDone := make(chan struct{})
	go func() {
		defer close(stopDone)
		StopWeb(webCfg)
	}()

	select {
	case <-stopDone:
	case <-time.After(2 * time.Second):
		t.Fatal("StopWeb did not return after graceful shutdown timeout")
	}

	close(release)
	<-clientDone
}

func TestGetWrappedHandlerTracksRouteResponse(t *testing.T) {
	originalFilters := uiFilters
	uiFilters = nil
	t.Cleanup(func() { uiFilters = originalFilters })

	called := false
	handler := RegisteredAPIHandler{Handler: func(w http.ResponseWriter, r *http.Request, _ httprouter.Params) {
		called = true
		traceID := requesttrace.AuthTraceID(r)
		if traceID == "" {
			t.Error("request trace ID was not attached before route handler")
		}
		if got := w.Header().Get(requesttrace.AuthTraceHeader); got != traceID {
			t.Errorf("trace header does not match request context: header=%q context=%q", got, traceID)
		}
		w.WriteHeader(http.StatusTeapot)
		_, _ = w.Write([]byte("handler response"))
	}}

	wrapped := getWrappedHandler(http.MethodGet, "/_trace-test", handler)
	req := httptest.NewRequest(http.MethodGet, "/_trace-test", nil)
	recorder := httptest.NewRecorder()
	recorder.Header().Set("X-Auth-Trace-ID", "caller-supplied-id")
	wrapped(recorder, req, nil)

	if !called {
		t.Fatal("route handler was not called")
	}
	if recorder.Header().Get(requesttrace.AuthTraceHeader) == "caller-supplied-id" {
		t.Fatal("caller-supplied trace ID must not be trusted")
	}
	if recorder.Code != http.StatusTeapot {
		t.Fatalf("unexpected response status: got %d, want %d", recorder.Code, http.StatusTeapot)
	}
	if got := recorder.Body.String(); got != "handler response" {
		t.Fatalf("unexpected response body: %q", got)
	}
}

type traceTestFilter struct {
	name         string
	priority     int
	order        *[]string
	shortCircuit bool
}

func (f *traceTestFilter) GetPriority() int  { return f.priority }
func (f *traceTestFilter) TraceName() string { return f.name }
func (f *traceTestFilter) ApplyFilter(method, pattern string, options *HandlerOptions, next httprouter.Handle) httprouter.Handle {
	return func(w http.ResponseWriter, r *http.Request, ps httprouter.Params) {
		*f.order = append(*f.order, f.name)
		if f.shortCircuit {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"reason":"no permission"},"status":403}`))
			return
		}
		next(w, r, ps)
	}
}

func TestUIRequestTraceCoversFilterShortCircuit(t *testing.T) {
	originalFilters := uiFilters
	uiFilters = nil
	order := []string{}
	uiFilters = []UIFilters{
		&traceTestFilter{name: "framework-permission", priority: 500, order: &order, shortCircuit: true},
		&traceTestFilter{name: "console-auth", priority: 201, order: &order},
		&traceTestFilter{name: "framework-auth", priority: 200, order: &order},
	}
	t.Cleanup(func() { uiFilters = originalFilters })

	handlerCalled := false
	wrapped := getWrappedHandler(http.MethodGet, "/trace-short-circuit", RegisteredAPIHandler{
		Handler: func(http.ResponseWriter, *http.Request, httprouter.Params) {
			handlerCalled = true
		},
		Options: &HandlerOptions{},
	})
	resp := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/trace-short-circuit", nil)
	wrapped(resp, req, nil)

	if resp.Code != http.StatusForbidden {
		t.Fatalf("expected short-circuit status 403, got %d", resp.Code)
	}
	if resp.Header().Get("X-Auth-Trace-ID") == "" {
		t.Fatal("expected trace ID response header on filter short-circuit")
	}
	if handlerCalled {
		t.Fatal("route handler must not run after permission filter short-circuit")
	}
	wantOrder := []string{"framework-auth", "console-auth", "framework-permission"}
	if len(order) != len(wantOrder) {
		t.Fatalf("unexpected filter execution order: got %v, want %v", order, wantOrder)
	}
	for i := range wantOrder {
		if order[i] != wantOrder[i] {
			t.Fatalf("unexpected filter execution order: got %v, want %v", order, wantOrder)
		}
	}
}

func TestHandleUIMethodReplacesExistingLiveRoute(t *testing.T) {
	originalRouter := uiRouter
	originalFilters := uiFilters
	originalHandlers := registeredUIMethodHandler
	uiRouter = httprouter.New(nil)
	uiFilters = nil
	registeredUIMethodHandler = nil
	t.Cleanup(func() {
		uiRouter = originalRouter
		uiFilters = originalFilters
		registeredUIMethodHandler = originalHandlers
	})

	HandleUIMethod(GET, "/_info", func(w http.ResponseWriter, _ *http.Request, _ httprouter.Params) {
		w.WriteHeader(http.StatusAccepted)
	})
	HandleUIMethod(GET, "/_info", func(w http.ResponseWriter, _ *http.Request, _ httprouter.Params) {
		w.WriteHeader(http.StatusOK)
	})

	h, _, _ := uiRouter.Lookup(http.MethodGet, "/_info")
	if h == nil {
		t.Fatal("expected registered live route")
	}
	resp := httptest.NewRecorder()
	h(resp, httptest.NewRequest(http.MethodGet, "/_info", nil), nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("expected replacement handler status 200, got %d", resp.Code)
	}
}
