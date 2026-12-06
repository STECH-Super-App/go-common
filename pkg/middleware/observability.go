package middleware

import (
	"errors"
	"net/http"
	"runtime"
	"sync"
	"weak"

	"github.com/labstack/echo/v4"

	commonErrors "github.com/STECH-Super-App/go-common/pkg/errors"
	"github.com/STECH-Super-App/go-common/pkg/metrics"
)

// operationalRoutes are skipped by every observability middleware in this
// package (§3.1). Otherwise every 15s scrape and every kubelet probe mints
// request-rate series that swamp the RED panels and log lines that swamp Loki,
// and 14 repos would each decide this differently.
//
// sale-service adds /up and its per-vertical */health on the PHP side; those
// are not Echo routes and never reach this code.
var operationalRoutes = map[string]struct{}{
	"/metrics": {},
	"/health":  {},
	"/livez":   {},
	"/readyz":  {},
}

// isOperationalRoute reports whether the request targets one of the skipped
// operational routes. The matched route template is checked first; the raw
// request path only when the request matched no business route (see
// unmatched). An unmounted probe path (a kubelet polling /livez on a service
// that does not serve it) matches nothing, and without the raw-path check every
// such poll would land in the "unmatched" bucket. But a business route that
// merely CAPTURES such a path — draft-service's PUT /:key with key "livez" — is
// a real request and is metered, logged and traced like any other
// (go-common#113).
func isOperationalRoute(c echo.Context) bool {
	if _, ok := operationalRoutes[c.Path()]; ok {
		return true
	}
	if !unmatched(c) {
		return false
	}
	_, ok := operationalRoutes[c.Request().URL.Path]
	return ok
}

// routeTemplate returns the Echo route template for the request, clamped to
// metrics.RouteUnmatched when the router matched no business route (see
// unmatched).
//
// The same value is used as a metric label, a log field and a span-name
// component: raw URLs carry uuids, which makes them both a cardinality bomb
// and a PII leak (§3.6, §9.18).
func routeTemplate(c echo.Context) string {
	if unmatched(c) {
		return metrics.RouteUnmatched
	}
	return c.Path()
}

// unmatched reports whether the router matched no business route. Two cases:
//
//   - c.Path() is empty: nothing matched at all;
//   - c.Path() is the path of a not-found route (Method echo.RouteNotFound)
//     and no real route serves the request's method at that path. Echo's
//     Group.Use registers RouteNotFound("") and RouteNotFound("/*") for the
//     group, so in every service with group middleware an unrouted request
//     carries c.Path() "/*" (or "<prefix>/*"), not "" — the old empty-path
//     check never clamped it (go-common#114).
//
// A path both a real route and a not-found route sit on (a GET "/" beside the
// group's RouteNotFound("")) counts as matched only for the real route's
// methods: that is the router's own precedence.
func unmatched(c echo.Context) bool {
	path := c.Path()
	if path == "" {
		return true
	}
	e := c.Echo()
	if e == nil {
		return false
	}
	idx := routeIndexFor(e, path)
	if _, notFound := idx.notFound[path]; !notFound {
		return false
	}
	_, served := idx.served[c.Request().Method+" "+path]
	return !served
}

// routeIndex is an immutable snapshot of an Echo's route table: the paths of
// its not-found routes, the "METHOD path" pairs of its real routes, and every
// path either one uses.
type routeIndex struct {
	notFound map[string]struct{}
	served   map[string]struct{}
	paths    map[string]struct{}
}

// routeIndexes caches one routeIndex per *echo.Echo, so the route table is not
// walked on every request. Keys are weak pointers and a cleanup drops an
// entry once its Echo is collected, so tests that build many servers do not
// grow the cache.
var routeIndexes sync.Map // weak.Pointer[echo.Echo] → *routeIndex

// routeIndexFor returns e's route index, rebuilding it when path is not in it:
// every path the router puts on a context belongs to some registered route, so
// a miss means routes were added after the snapshot. A path still missing after
// a rebuild (a route on a host router, which e.Routes() does not list) is
// recorded as matched, so it does not trigger a rebuild on every request.
func routeIndexFor(e *echo.Echo, path string) *routeIndex {
	key := weak.Make(e)
	if v, ok := routeIndexes.Load(key); ok {
		if idx := v.(*routeIndex); hasPath(idx, path) {
			return idx
		}
	}
	idx := buildRouteIndex(e)
	if !hasPath(idx, path) {
		idx.paths[path] = struct{}{}
	}
	if _, loaded := routeIndexes.Swap(key, idx); !loaded {
		runtime.AddCleanup(e, func(k weak.Pointer[echo.Echo]) { routeIndexes.Delete(k) }, key)
	}
	return idx
}

func hasPath(idx *routeIndex, path string) bool {
	_, ok := idx.paths[path]
	return ok
}

func buildRouteIndex(e *echo.Echo) *routeIndex {
	idx := &routeIndex{
		notFound: map[string]struct{}{},
		served:   map[string]struct{}{},
		paths:    map[string]struct{}{},
	}
	for _, r := range e.Routes() {
		idx.paths[r.Path] = struct{}{}
		if r.Method == echo.RouteNotFound {
			idx.notFound[r.Path] = struct{}{}
			continue
		}
		idx.served[r.Method+" "+r.Path] = struct{}{}
	}
	return idx
}

// responseStatus resolves the status code a request actually ends with.
//
// Echo runs its HTTPErrorHandler in ServeHTTP, i.e. AFTER the middleware chain
// returns, so a handler that returns an error rather than writing a response
// leaves Response().Status at its 200 default while the client receives the
// error's code. Reading the code off the returned error closes that gap
// without invoking the error handler ourselves (which would change response
// semantics for every service at once).
func responseStatus(c echo.Context, err error) int {
	if err == nil || c.Response().Committed {
		return c.Response().Status
	}

	var httpErr *echo.HTTPError
	if errors.As(err, &httpErr) {
		return httpErr.Code
	}

	var appErr *commonErrors.AppError
	if errors.As(err, &appErr) {
		return appErr.Code
	}

	return http.StatusInternalServerError
}
