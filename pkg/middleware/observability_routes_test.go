package middleware_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/STECH-Super-App/go-common/pkg/middleware"
)

// rootGroupEcho mirrors the services with group middleware (auth, draft,
// machinery, organisation, tenant, user): e.Group("").Use(...) makes Echo
// register RouteNotFound("") and RouteNotFound("/*"), so an unrouted request
// matches a not-found route instead of nothing. draft-service's root-level
// "/:key" routes capture any one-segment path, "livez" included.
func rootGroupEcho(use ...echo.MiddlewareFunc) *echo.Echo {
	e := echo.New()
	e.Use(use...)
	g := e.Group("")
	g.Use(func(next echo.HandlerFunc) echo.HandlerFunc { return next })
	ok := func(c echo.Context) error { return c.String(http.StatusOK, "ok") }
	g.PUT("/:key", ok)
	g.GET("/:key", ok)
	return e
}

func serve(e *echo.Echo, method, path string) int {
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	return rec.Code
}

// go-common#113: a business route whose raw path spells an operational name is
// a real request — metered, logged and traced under its template.
func TestObservability_RoutedRequestOnAnOperationalPathIsObserved(t *testing.T) {
	for _, path := range []string{"/livez", "/health", "/readyz", "/metrics"} {
		t.Run(path, func(t *testing.T) {
			exporter := recordingTracer(t)
			base, logs := observedLogger()
			e := rootGroupEcho(middleware.Tracing(), middleware.RequestLogger(base), middleware.Metrics())

			labels := map[string]string{"method": "PUT", "route": "/:key", "status_class": "2xx"}
			before := histCount(t, httpDurationFamily, labels)

			require.Equal(t, http.StatusOK, serve(e, http.MethodPut, path))

			assert.Equal(t, before+1, histCount(t, httpDurationFamily, labels), "the write must be metered")
			access := logs.FilterMessage("http request").All()
			require.Len(t, access, 1, "the write must be logged")
			assert.Equal(t, "/:key", fieldsOf(t, access[0])["route"])
			spans := exporter.GetSpans()
			require.Len(t, spans, 1, "the write must be traced")
			assert.Equal(t, "PUT /:key", spans[0].Name)
		})
	}
}

// go-common#114: an unrouted request that lands on the group's not-found route
// is labelled "unmatched", never "/*"; a routed one keeps its template.
// (No "/:key" here: with the group's "/*" present Echo lets a trailing param
// capture several segments, so draft's "/:key" would swallow the path.)
func TestObservability_NotFoundRouteClampsToUnmatched(t *testing.T) {
	exporter := recordingTracer(t)
	base, logs := observedLogger()
	e := echo.New()
	e.Use(middleware.Tracing(), middleware.RequestLogger(base), middleware.Metrics())
	g := e.Group("")
	g.Use(func(next echo.HandlerFunc) echo.HandlerFunc { return next })
	g.GET("/x/y", func(c echo.Context) error { return c.String(http.StatusOK, "ok") })

	unmatched := map[string]string{"method": "GET", "route": "unmatched", "status_class": "4xx"}
	star := map[string]string{"method": "GET", "route": "/*", "status_class": "4xx"}
	routed := map[string]string{"method": "GET", "route": "/x/y", "status_class": "2xx"}
	beforeUnmatched := histCount(t, httpDurationFamily, unmatched)
	beforeStar := histCount(t, httpDurationFamily, star)
	beforeRouted := histCount(t, httpDurationFamily, routed)

	require.Equal(t, http.StatusNotFound, serve(e, http.MethodGet, "/no/such/route"))
	require.Equal(t, http.StatusOK, serve(e, http.MethodGet, "/x/y"))

	assert.Equal(t, beforeUnmatched+1, histCount(t, httpDurationFamily, unmatched))
	assert.Equal(t, beforeStar, histCount(t, httpDurationFamily, star), `the not-found route "/*" must never be a label`)
	assert.Equal(t, beforeRouted+1, histCount(t, httpDurationFamily, routed))

	access := logs.FilterMessage("http request").All()
	require.Len(t, access, 2)
	assert.Equal(t, "unmatched", fieldsOf(t, access[0])["route"])
	assert.Equal(t, "/x/y", fieldsOf(t, access[1])["route"])

	spans := exporter.GetSpans()
	require.Len(t, spans, 2)
	assert.Equal(t, "GET unmatched", spans[0].Name)
	assert.Equal(t, "GET /x/y", spans[1].Name)
}

// An operational path no route serves stays skipped in a root-group service:
// it lands on the not-found route, and the raw-path check still applies.
func TestObservability_UnmountedProbeStaysSkippedWithGroupMiddleware(t *testing.T) {
	exporter := recordingTracer(t)
	base, logs := observedLogger()
	e := echo.New()
	e.Use(middleware.Tracing(), middleware.RequestLogger(base), middleware.Metrics())
	g := e.Group("")
	g.Use(func(next echo.HandlerFunc) echo.HandlerFunc { return next })
	g.GET("/x", func(c echo.Context) error { return c.String(http.StatusOK, "ok") })

	unmatched := map[string]string{"method": "GET", "route": "unmatched", "status_class": "4xx"}
	before := histCount(t, httpDurationFamily, unmatched)

	require.Equal(t, http.StatusNotFound, serve(e, http.MethodGet, "/livez"))

	assert.Equal(t, before, histCount(t, httpDurationFamily, unmatched), "a kubelet probe must mint no series")
	assert.Empty(t, logs.FilterMessage("http request").All())
	assert.Empty(t, exporter.GetSpans())
}

// The router prefers a real route over a not-found route on the same path: a
// GET "/" beside the group's RouteNotFound("") (normalised to "/") is matched,
// while a method no route serves there is unmatched.
func TestObservability_RealRouteOnANotFoundPathIsMatchedForItsMethodsOnly(t *testing.T) {
	e := echo.New()
	e.Use(middleware.Metrics())
	g := e.Group("")
	g.Use(func(next echo.HandlerFunc) echo.HandlerFunc { return next })
	g.GET("/", func(c echo.Context) error { return c.String(http.StatusOK, "ok") })

	root := map[string]string{"method": "GET", "route": "/", "status_class": "2xx"}
	unmatched := map[string]string{"method": "POST", "route": "unmatched", "status_class": "4xx"}
	beforeRoot := histCount(t, httpDurationFamily, root)
	beforeUnmatched := histCount(t, httpDurationFamily, unmatched)

	require.Equal(t, http.StatusOK, serve(e, http.MethodGet, "/"))
	require.Equal(t, http.StatusNotFound, serve(e, http.MethodPost, "/"))

	assert.Equal(t, beforeRoot+1, histCount(t, httpDurationFamily, root))
	assert.Equal(t, beforeUnmatched+1, histCount(t, httpDurationFamily, unmatched))
}

// Routes registered after the first request are still recognised: the cached
// route table is rebuilt when the router reports a path it does not hold.
func TestObservability_RoutesAddedAfterTheFirstRequest(t *testing.T) {
	e := echo.New()
	e.Use(middleware.Metrics())
	g := e.Group("")
	g.Use(func(next echo.HandlerFunc) echo.HandlerFunc { return next })
	g.GET("/a", func(c echo.Context) error { return c.String(http.StatusOK, "ok") })
	require.Equal(t, http.StatusOK, serve(e, http.MethodGet, "/a"))

	g.GET("/late/:id", func(c echo.Context) error { return c.String(http.StatusOK, "ok") })
	late := map[string]string{"method": "GET", "route": "/late/:id", "status_class": "2xx"}
	before := histCount(t, httpDurationFamily, late)

	require.Equal(t, http.StatusOK, serve(e, http.MethodGet, "/late/1"))
	assert.Equal(t, before+1, histCount(t, httpDurationFamily, late))
}
