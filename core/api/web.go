// Copyright (C) INFINI Labs & INFINI LIMITED.
//
// The INFINI Framework is offered under the GNU Affero General Public License v3.0
// and as commercial software.
//
// For commercial licensing, contact us at:
//   - Website: infinilabs.com
//   - Email: hello@infini.ltd
//
// Open Source licensed under AGPL V3:
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program. If not, see <http://www.gnu.org/licenses/>.

/* Copyright © INFINI LTD. All rights reserved.
 * Web: https://infinilabs.com
 * Email: hello#infini.ltd */

package api

import (
	ctx "context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	_ "net/http/pprof"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	log "github.com/cihub/seelog"
	"github.com/felixge/httpsnoop"
	"github.com/gorilla/context"
	"golang.org/x/net/http2"
	"infini.sh/framework/core/api/gzip"
	httprouter "infini.sh/framework/core/api/router"
	"infini.sh/framework/core/api/websocket"
	"infini.sh/framework/core/config"
	"infini.sh/framework/core/global"
	_ "infini.sh/framework/core/logging"
	"infini.sh/framework/core/security/requesttrace"
	"infini.sh/framework/core/util"
)

var uiRouter *httprouter.Router
var uiServeMux *http.ServeMux
var uiMutex sync.Mutex

var bindAddress string

func ServeRegisteredUIRequest(w http.ResponseWriter, req *http.Request) error {
	if uiRouter == nil {
		return fmt.Errorf("web router is not initialized")
	}
	uiRouter.ServeHTTP(w, req)
	return nil
}

func StopWeb(cfg config.WebAppConfig) {
	if srv != nil {
		ctx1, cancel := ctx.WithTimeout(ctx.Background(), webShutdownTimeout)
		defer cancel()
		err := srv.Shutdown(ctx1)
		if err != nil {
			log.Warnf("graceful web shutdown timed out or failed: %v, forcing close", err)
			closeErr := srv.Close()
			if closeErr != nil && !errors.Is(closeErr, http.ErrServerClosed) {
				log.Errorf("force closing web server failed: %v", closeErr)
			}
		}

		log.Debug("stopping web server")
		srv = nil
	}
}

func StartWeb(cfg config.WebAppConfig) {
	//start web ui
	uiServeMux = http.NewServeMux()

	uiRouter = httprouter.New(uiServeMux)
	//uiRouter.RedirectTrailingSlash=false
	//uiRouter.RedirectFixedPath=false

	uiRouter.NotFound = http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Write([]byte("Page Not Found"))
		rw.WriteHeader(404)
	})

	//registered handlers
	if registeredUIHandler != nil {
		for k, v := range registeredUIHandler {
			log.Debug("register http handler: ", k)
			uiServeMux.Handle(k, v)
		}
	}
	//if registeredUIFuncHandler != nil {
	//	for k, v := range registeredUIFuncHandler {
	//		log.Debug("register http handler: ", k)
	//		uiServeMux.HandleFunc(k, v)
	//	}
	//}
	if registeredUIMethodHandler != nil {
		for k, v := range registeredUIMethodHandler {
			for m, n := range v {
				log.Debug("register http handler: ", k, " ", m)
				//wrap additional filters
				handler := getWrappedHandler(string(k), m, n)
				uiRouter.Handle(string(k), m, handler)
			}
		}
	}

	if cfg.EmbeddingAPI {
		if registeredAPIMethodHandler != nil {
			for k, v := range registeredAPIMethodHandler {
				for m, n := range v {
					if shouldSkipEmbeddedAPIRoute(k, m) {
						continue
					}
					log.Debug("register http handler: ", k, " ", m)
					uiRouter.Handle(k, m, n)
				}
			}
		}
		if registeredAPIFuncHandler != nil {
			for k, v := range registeredAPIFuncHandler {
				if shouldSkipEmbeddedAPIRoute("", k) {
					continue
				}
				log.Debug("register http handler: ", k)
				uiServeMux.HandleFunc(k, v)
			}
		}
	}

	if cfg.WebsocketConfig.Enabled {
		websocket.InitWebSocket(cfg.WebsocketConfig)
		websocketPath := getWebsocketRegistrationPath(cfg)
		if shouldRegisterWebsocketOnWeb(cfg) {
			uiServeMux.HandleFunc(websocketPath, websocket.ServeWs)
		}
		if registeredWebSocketCommandHandler != nil {
			for k, v := range registeredWebSocketCommandHandler {
				log.Debug("register websocket handler: ", k, " ", v)
				websocket.HandleWebSocketCommand(k, webSocketCommandUsage[k], v)
			}
		}
	}

	schema := "http://"

	if cfg.NetworkConfig.SkipOccupiedPort {
		bindAddress = util.AutoGetAddress(cfg.NetworkConfig.GetBindingAddr())
	} else {
		bindAddress = cfg.NetworkConfig.GetBindingAddr()
	}
	syncRuntimePublishAddress(&cfg.NetworkConfig, bindAddress)

	handler := context.ClearHandler(uiRouter)
	if cfg.Gzip.Enabled {
		log.Debug("gzip enabled")
		wrapper, _ := gzip.NewGzipLevelHandler(cfg.Gzip.Level)
		handler = wrapper(handler)
	}
	if cfg.TLSConfig.TLSEnabled {
		log.Debug("tls enabled")

		schema = "https://"

		serverTLSCfg, err := GetServerTLSConfig(&cfg.TLSConfig)
		if err != nil {
			panic(err)
		}

		srv = &http.Server{
			Addr:         bindAddress,
			Handler:      globalInterceptorHandler.Handler(RecoveryHandler()(StripPrefix(cfg.BasePath, handler))),
			TLSConfig:    serverTLSCfg,
			TLSNextProto: make(map[string]func(*http.Server, *tls.Conn, http.Handler)),
		}

		http2.ConfigureServer(srv, &http2.Server{
			MaxHandlers:          1000,
			MaxConcurrentStreams: 1000,
		})

		go func(srv *http.Server) {
			defer func() {
				if !global.Env().IsDebug {
					if r := recover(); r != nil {
						var v string
						switch r.(type) {
						case error:
							v = r.(error).Error()
						case runtime.Error:
							v = r.(runtime.Error).Error()
						case string:
							v = r.(string)
						}
						log.Error(v)
					}
				}
			}()
			err := srv.ListenAndServeTLS("", "")
			if err != nil && err != http.ErrServerClosed {
				log.Error(err)
				panic(err)
			}
		}(srv)

	} else {
		srv = &http.Server{Addr: bindAddress, Handler: globalInterceptorHandler.Handler(RecoveryHandler()(StripPrefix(cfg.BasePath, handler)))}
		go func(srv *http.Server) {
			defer func() {
				if !global.Env().IsDebug {
					if r := recover(); r != nil {
						var v string
						switch r.(type) {
						case error:
							v = r.(error).Error()
						case runtime.Error:
							v = r.(runtime.Error).Error()
						case string:
							v = r.(string)
						}
						log.Error(v)
					}
				}
			}()

			err := srv.ListenAndServe()
			if err != nil && err != http.ErrServerClosed {
				log.Error(err)
				panic(err)
			}
		}(srv)
	}

	err := util.WaitServerUp(bindAddress, 30*time.Second)
	if err != nil {
		panic(err)
	}

	log.Info("web server listen at: ", schema, bindAddress)

}

// StripPrefix removes the specified prefix from the request URL path
// and serves the request using the provided handler.
// Unlike http.StripPrefix, it passes the request to the handler unmodified
// if the prefix does not match, instead of returning a 404.
func StripPrefix(prefix string, h http.Handler) http.Handler {
	prefixHandler := http.StripPrefix(prefix, h)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, prefix)
		if len(p) < len(r.URL.Path) && (len(p) == 0 || p[0] == '/') {
			prefixHandler.ServeHTTP(w, r)
			return
		}
		h.ServeHTTP(w, r)
	})
}

type UIFilters interface {
	// ApplyFilter wraps an HTTP handler with filter logic
	ApplyFilter(
		method string,
		pattern string,
		options *HandlerOptions, // Use actual type if available
		next httprouter.Handle,
	) httprouter.Handle

	// GetPriority determines execution order (lower values execute first)
	GetPriority() int
}

// RegisterUIFilter adds a filter to the chain (typically called during initialization)
func RegisterUIFilter(filter UIFilters) {
	uiFilters = append(uiFilters, filter)
	filterName, nameSource := uiFilterTraceNameDetails(filter)
	log.Debug("auth-trace stage=filter-register filter=", filterName,
		" filter_type=", fmt.Sprintf("%T", filter),
		" priority=", filter.GetPriority(), " trace_name_source=", nameSource)
}

// Sort filters by priority (ascending order)
func sortFilters() {
	sort.Slice(uiFilters, func(i, j int) bool {
		return uiFilters[i].GetPriority() > uiFilters[j].GetPriority()
	})
}

var uiFilters []UIFilters

func getWrappedHandler(method string, pattern string, handler RegisteredAPIHandler) (handle httprouter.Handle) {

	newHandler := func(w http.ResponseWriter, r *http.Request, ps httprouter.Params) {
		traceID := requesttrace.AuthTraceID(r)
		started := time.Now()
		status := http.StatusOK
		headerWritten := false
		tracked := httpsnoop.Wrap(w, httpsnoop.Hooks{
			WriteHeader: func(next httpsnoop.WriteHeaderFunc) httpsnoop.WriteHeaderFunc {
				return func(code int) {
					if !headerWritten && code >= 200 {
						status = code
						headerWritten = true
					}
					next(code)
				}
			},
			Write: func(next httpsnoop.WriteFunc) httpsnoop.WriteFunc {
				return func(data []byte) (int, error) {
					if !headerWritten {
						headerWritten = true
					}
					return next(data)
				}
			},
		})
		log.Debug("auth-trace stage=route-handler-enter trace_id=", traceID, " method=", method, " route=", pattern, " path=", r.URL.Path)
		defer func() {
			if recovered := recover(); recovered != nil {
				log.Errorf("auth-trace stage=route-handler-exit trace_id=%s method=%s route=%s status=%d duration_ms=%d outcome=panic panic=%v", traceID, method, pattern, status, time.Since(started).Milliseconds(), recovered)
				panic(recovered)
			}
			log.Debug("auth-trace stage=route-handler-exit trace_id=", traceID, " method=", method, " route=", pattern, " status=", status, " duration_ms=", time.Since(started).Milliseconds(), " outcome=completed")
		}()
		handler.Handler(tracked, r, ps)
	}
	if len(uiFilters) > 0 {
		sortFilters() // Wrappers are applied from high to low; execution is low to high.
		log.Debug("auth-trace stage=filter-chain-build method=", method, " route=", pattern, " filter_count=", len(uiFilters))
		for index, filter := range uiFilters {
			filterName, nameSource := uiFilterTraceNameDetails(filter)
			filterType := fmt.Sprintf("%T", filter)
			filterPriority := filter.GetPriority()
			log.Debug("auth-trace stage=filter-chain-item method=", method, " route=", pattern,
				" wrapper_index=", index, " filter=", filterName, " filter_type=", filterType,
				" priority=", filterPriority, " trace_name_source=", nameSource)
			previousHandler := newHandler
			filterNext := func(w http.ResponseWriter, r *http.Request, ps httprouter.Params) {
				if state, ok := r.Context().Value(uiFilterTraceStateKey{}).(*uiFilterTraceState); ok {
					state.nextCalled = true
				}
				previousHandler(w, r, ps)
			}
			filtered := filter.ApplyFilter(method, pattern, handler.Options, filterNext)
			newHandler = func(w http.ResponseWriter, r *http.Request, ps httprouter.Params) {
				state := &uiFilterTraceState{}
				r = r.WithContext(ctx.WithValue(r.Context(), uiFilterTraceStateKey{}, state))
				traceID := requesttrace.AuthTraceID(r)
				log.Debug("auth-trace stage=filter-enter trace_id=", traceID, " filter=", filterName,
					" filter_type=", filterType, " priority=", filterPriority,
					" trace_name_source=", nameSource, " method=", method, " route=", pattern)
				filtered(w, r, ps)
				outcome := "short-circuit"
				if state.nextCalled {
					outcome = "continued"
				}
				log.Debug("auth-trace stage=filter-exit trace_id=", traceID, " filter=", filterName,
					" filter_type=", filterType, " priority=", filterPriority,
					" method=", method, " route=", pattern, " outcome=", outcome)
			}
		}
	}
	return wrapUIRequestTrace(method, pattern, newHandler)
}

type uiFilterTraceStateKey struct{}
type uiFilterTraceState struct{ nextCalled bool }

// UITraceNamer optionally gives a UI filter a stable name in request traces.
type UITraceNamer interface {
	TraceName() string
}

func uiFilterTraceName(filter UIFilters) string {
	name, _ := uiFilterTraceNameDetails(filter)
	return name
}

func uiFilterTraceNameDetails(filter UIFilters) (name, source string) {
	if named, ok := filter.(UITraceNamer); ok {
		return named.TraceName(), "TraceName"
	}
	return fmt.Sprintf("%T", filter), "concrete-type-fallback"
}

// wrapUIRequestTrace is the outermost route wrapper: it creates the trace ID
// before any authentication or permission filter can short-circuit the request.
func wrapUIRequestTrace(method, pattern string, next httprouter.Handle) httprouter.Handle {
	return func(w http.ResponseWriter, r *http.Request, ps httprouter.Params) {
		r, traceID := requesttrace.EnsureAuthTraceID(r)
		w.Header().Set(requesttrace.AuthTraceHeader, traceID)
		started := time.Now()
		status := http.StatusOK
		bytesWritten := int64(0)
		headerWritten := false
		tracked := httpsnoop.Wrap(w, httpsnoop.Hooks{
			WriteHeader: func(next httpsnoop.WriteHeaderFunc) httpsnoop.WriteHeaderFunc {
				return func(code int) {
					if !headerWritten && code >= 200 {
						status = code
						headerWritten = true
					}
					next(code)
				}
			},
			Write: func(next httpsnoop.WriteFunc) httpsnoop.WriteFunc {
				return func(data []byte) (int, error) {
					n, err := next(data)
					bytesWritten += int64(n)
					if !headerWritten {
						headerWritten = true
					}
					return n, err
				}
			},
			WriteString: func(next httpsnoop.WriteStringFunc) httpsnoop.WriteStringFunc {
				return func(data string) (int, error) {
					n, err := next(data)
					bytesWritten += int64(n)
					if !headerWritten {
						headerWritten = true
					}
					return n, err
				}
			},
			ReadFrom: func(next httpsnoop.ReadFromFunc) httpsnoop.ReadFromFunc {
				return func(src io.Reader) (int64, error) {
					n, err := next(src)
					bytesWritten += n
					if !headerWritten {
						headerWritten = true
					}
					return n, err
				}
			},
		})
		log.Debug("auth-trace stage=route-request-enter trace_id=", traceID, " method=", method, " route=", pattern, " path=", r.URL.Path)
		defer func() {
			if recovered := recover(); recovered != nil {
				log.Errorf("auth-trace stage=route-request-exit trace_id=%s method=%s route=%s status=%d bytes=%d duration_ms=%d outcome=panic panic=%v", traceID, method, pattern, status, bytesWritten, time.Since(started).Milliseconds(), recovered)
				panic(recovered)
			}
			if status >= http.StatusBadRequest {
				log.Warn("auth-trace stage=route-request-exit trace_id=", traceID, " method=", method, " route=", pattern, " status=", status, " bytes=", bytesWritten, " duration_ms=", time.Since(started).Milliseconds())
			} else {
				log.Debug("auth-trace stage=route-request-exit trace_id=", traceID, " method=", method, " route=", pattern, " status=", status, " bytes=", bytesWritten, " duration_ms=", time.Since(started).Milliseconds())
			}
		}()
		next(tracked, r, ps)
	}
}

type Interceptor interface {
	Match(request *http.Request) bool
	PreHandle(c ctx.Context, writer http.ResponseWriter, request *http.Request) (ctx.Context, error)
	PostHandle(c ctx.Context, writer http.ResponseWriter, request *http.Request)
	Name() string
}

type InterceptorHandler struct {
	interceptors []Interceptor
}

func (i *InterceptorHandler) AddInterceptors(interceptors ...Interceptor) {
	for _, interceptor := range interceptors {
		if interceptor != nil {
			i.interceptors = append(i.interceptors, interceptor)
		}
	}
}

func getWebsocketRegistrationPath(cfg config.WebAppConfig) string {
	if cfg.WebsocketConfig.BasePath != "" {
		return cfg.WebsocketConfig.BasePath
	}
	return "/ws"
}

func shouldRegisterWebsocketOnWeb(cfg config.WebAppConfig) bool {
	if !cfg.WebsocketConfig.Enabled {
		return false
	}
	if !cfg.EmbeddingAPI || registeredAPIFuncHandler == nil {
		return true
	}
	return registeredAPIFuncHandler[getWebsocketRegistrationPath(cfg)] == nil
}

func shouldSkipEmbeddedAPIRoute(method, path string) bool {
	if registeredUIHandler != nil {
		if _, exists := registeredUIHandler[path]; exists {
			return true
		}
	}
	if registeredUIMethodHandler == nil {
		return false
	}
	if method == "" {
		for _, handlers := range registeredUIMethodHandler {
			if _, exists := handlers[path]; exists {
				return true
			}
		}
		return false
	}
	methodHandlers, exists := registeredUIMethodHandler[Method(method)]
	if !exists {
		return false
	}
	_, exists = methodHandlers[path]
	return exists
}

func (i *InterceptorHandler) Handler(handler http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var appliedInterceptors []Interceptor
		var appliedContexts []ctx.Context
		for _, interceptor := range i.interceptors {
			if !interceptor.Match(request) {
				continue
			}
			appliedInterceptors = append(appliedInterceptors, interceptor)
			if c, err := interceptor.PreHandle(ctx.Background(), writer, request); err != nil {
				log.Errorf("error on filter: %s, path: %v, err: %s",
					interceptor.Name(), request.URL.Path, err.Error())
				return
			} else {
				appliedContexts = append(appliedContexts, c)
			}
		}
		handler.ServeHTTP(writer, request)
		for i := len(appliedInterceptors) - 1; i >= 0; i-- {
			interceptor := appliedInterceptors[i]
			c := appliedContexts[i]
			interceptor.PostHandle(c, writer, request)
		}
	})
}

func NewInterceptorHandler() *InterceptorHandler {
	return &InterceptorHandler{}
}

var globalInterceptorHandler = NewInterceptorHandler()
var globalInterceptorHandlerMtx sync.Mutex

func AddGlobalInterceptors(interceptors ...Interceptor) {
	globalInterceptorHandlerMtx.Lock()
	defer globalInterceptorHandlerMtx.Unlock()
	globalInterceptorHandler.AddInterceptors(interceptors...)
}

var srv *http.Server
var webShutdownTimeout = 10 * time.Second

// RegisteredUIHandler is a hub for registered ui handler
var registeredUIHandler map[string]http.Handler

//// RegisteredUIFuncHandler is a hub for registered ui handler
//var registeredUIFuncHandler map[string]func(http.ResponseWriter, *http.Request)

type RegisteredAPIHandler struct {
	Options *HandlerOptions
	Handler func(w http.ResponseWriter, req *http.Request, ps httprouter.Params)
}

// RegisteredUIMethodHandler is a hub for registered ui handler
var registeredUIMethodHandler map[Method]map[string]RegisteredAPIHandler //method,pattern

var registeredWebSocketCommandHandler map[string]func(c *websocket.WebsocketConnection, array []string)
var webSocketCommandUsage map[string]string

//// HandleUIFunc register ui request handler
//func HandleUIFunc(pattern string, handler func(http.ResponseWriter, *http.Request)) {
//	uiMutex.Lock()
//	if registeredUIFuncHandler == nil {
//		registeredUIFuncHandler = map[string]func(http.ResponseWriter, *http.Request){}
//	}
//	registeredUIFuncHandler[pattern] = handler
//	uiMutex.Unlock()
//}

// HandleUI register ui request handler
func HandleUI(pattern string, handler http.Handler) {
	//TODO handle specify cors config setting first
	if global.Env().SystemConfig.WebAppConfig.UI.BypassCORSCheck {
		handler = BypassCORSCheck(handler)
	}

	uiMutex.Lock()
	defer uiMutex.Unlock()
	if registeredUIHandler == nil {
		registeredUIHandler = map[string]http.Handler{}
	}
	registeredUIHandler[pattern] = handler

}

// HandleUIMethod register ui request handler
func HandleUIFuncMethod(method Method, pattern string, handler func(w http.ResponseWriter, req *http.Request), options ...Option) {
	// Wrap the handler to match httprouter signature
	wrapped := func(w http.ResponseWriter, req *http.Request, _ httprouter.Params) {
		handler(w, req)
	}

	// Delegate to the existing HandleUIMethod
	HandleUIMethod(method, pattern, wrapped, options...)
}

func HandleUIMethod(method Method, pattern string, handler func(w http.ResponseWriter, req *http.Request, ps httprouter.Params), options ...Option) {
	uiMutex.Lock()
	defer uiMutex.Unlock()

	if registeredUIMethodHandler == nil {
		registeredUIMethodHandler = map[Method]map[string]RegisteredAPIHandler{}
	}

	m := registeredUIMethodHandler[method]
	if m == nil {
		registeredUIMethodHandler[method] = map[string]RegisteredAPIHandler{}
	}

	// Default options
	opts := &HandlerOptions{}
	if len(options) > 0 {

		// Apply options to the HandlerOptions
		for _, option := range options {
			option(opts)
		}

		apiOptions.Register(method, pattern, opts)
	}

	if !opts.Override {
		//check previous handler
		previous, ok := registeredUIMethodHandler[method][pattern]
		if ok {
			if previous.Options.Priority > opts.Priority {
				log.Tracef("skip api: [%v] [%v], priority: [%v] < [%v]", method, pattern, opts.Priority, previous.Options.Priority)
				return
			} else {
				log.Tracef("replace api: [%v] [%v], priority: [%v] >= [%v]", method, pattern, opts.Priority, previous.Options.Priority)
			}
		} else {
			if global.Env().IsDebug {
				log.Tracef("no previous api found, create: [%v] [%v], priority: [%v]", method, pattern, opts.Priority)
			}
		}
	} else {
		// Override is set, but still respect priority if previous also has Override
		previous, ok := registeredUIMethodHandler[method][pattern]
		if ok && previous.Options.Override && previous.Options.Priority > opts.Priority {
			log.Tracef("skip override api: [%v] [%v], previous override has higher priority: [%v] > [%v]", method, pattern, previous.Options.Priority, opts.Priority)
			return
		}
		log.Tracef("override api: [%v] [%v], priority: [%v]", method, pattern, opts.Priority)
	}

	_, hadPrevious := registeredUIMethodHandler[method][pattern]
	myHandler := RegisteredAPIHandler{Handler: handler, Options: opts}
	registeredUIMethodHandler[method][pattern] = myHandler
	registerLiveUIMethodHandler(method, pattern, myHandler, hadPrevious)
	if opts.AllowOPTIONS {
		m := registeredUIMethodHandler[OPTIONS]
		hadOptionsPrevious := false
		if m == nil {
			registeredUIMethodHandler[OPTIONS] = map[string]RegisteredAPIHandler{}
		} else {
			_, hadOptionsPrevious = m[pattern]
		}
		registeredUIMethodHandler[OPTIONS][pattern] = myHandler
		registerLiveUIMethodHandler(OPTIONS, pattern, myHandler, hadOptionsPrevious)
	}

}

func registerLiveUIMethodHandler(method Method, pattern string, handler RegisteredAPIHandler, alreadyRegistered bool) {
	if uiRouter == nil {
		return
	}
	// The live router's conflict-resolving map replaces literal method/path
	// entries on Handle. Refresh those entries on replacement; otherwise the
	// metadata map and live handler diverge. The tree router does not support
	// replacing wildcard routes, so preserve its existing duplicate behavior.
	if alreadyRegistered && strings.ContainsAny(pattern, "*:") {
		return
	}
	uiRouter.Handle(string(method), pattern, getWrappedHandler(string(method), pattern, handler))
}

// HandleWebSocketCommand register websocket command handler
func HandleWebSocketCommand(command string, usage string, handler func(c *websocket.WebsocketConnection, array []string)) {

	uiMutex.Lock()
	defer uiMutex.Unlock()

	if registeredWebSocketCommandHandler == nil {
		registeredWebSocketCommandHandler = map[string]func(c *websocket.WebsocketConnection, array []string){}
		webSocketCommandUsage = map[string]string{}
	}

	command = strings.ToLower(strings.TrimSpace(command))
	registeredWebSocketCommandHandler[command] = handler
	webSocketCommandUsage[command] = usage

}
