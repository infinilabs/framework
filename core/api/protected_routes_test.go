package api

import (
	"net/http"
	"testing"

	httprouter "infini.sh/framework/core/api/router"
)

func TestWalkMissingAPIMethodUIRoutesSkipsExistingUIRoute(t *testing.T) {
	const routePath = "/_test/protected-routes/existing-ui"

	HandleAPIMethod(GET, routePath, func(http.ResponseWriter, *http.Request, httprouter.Params) {})
	HandleUIMethod(GET, routePath, func(http.ResponseWriter, *http.Request, httprouter.Params) {}, RequireLogin())

	found := false
	WalkMissingAPIMethodUIRoutes(func(route MissingAPIMethodUIRoute) {
		if route.Route.Method == GET && route.Route.Path == routePath {
			found = true
		}
	})

	if found {
		t.Fatalf("existing UI route %s should not be reported as a missing UI route", routePath)
	}
}

func TestWalkMissingAPIMethodUIRoutesIncludesRouteWithoutUIHandler(t *testing.T) {
	const routePath = "/_test/protected-routes/missing-ui"

	HandleAPIMethod(GET, routePath, func(http.ResponseWriter, *http.Request, httprouter.Params) {})

	found := false
	WalkMissingAPIMethodUIRoutes(func(route MissingAPIMethodUIRoute) {
		if route.Route.Method == GET && route.Route.Path == routePath {
			found = true
		}
	})

	if !found {
		t.Fatalf("API route %s without a UI handler should be reported", routePath)
	}
}
