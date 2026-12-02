package apiversion_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/STECH-Super-App/go-common/pkg/apiversion"
	"github.com/STECH-Super-App/go-common/pkg/response"
)

func TestParse(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want int
		ok   bool
	}{
		{"1", 1, true},
		{"42", 42, true},
		{"999", 999, true},
		{"", 0, false},
		{"0", 0, false},
		{"01", 0, false},
		{"1000", 0, false},
		{"-1", 0, false},
		{"+1", 0, false},
		{" 1", 0, false},
		{"1 ", 0, false},
		{"v1", 0, false},
		{"1.0", 0, false},
		{"١", 0, false}, // a non-ASCII digit is not a decimal digit here
	} {
		t.Run(tc.in, func(t *testing.T) {
			got, ok := apiversion.Parse(tc.in)
			assert.Equal(t, tc.ok, ok)
			assert.Equal(t, tc.want, got)
		})
	}
}

// named returns a handler that answers 200 with its own name, so a test can
// see which variant ran.
func named(name string) echo.HandlerFunc {
	return func(c echo.Context) error { return c.String(http.StatusOK, name) }
}

// serve runs h behind an Echo whose error handler is go-common's JSONError, as
// every service's is, and returns the recorder. version "" sends no header.
func serve(t *testing.T, h echo.HandlerFunc, version string, send bool) *httptest.ResponseRecorder {
	t.Helper()
	e := echo.New()
	e.HTTPErrorHandler = func(err error, c echo.Context) { _ = response.JSONError(c, err) }
	e.GET("/things", h)

	req := httptest.NewRequest(http.MethodGet, "/things", nil)
	if send {
		req.Header.Set(apiversion.Header, version)
	}
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	return rec
}

func reasonOf(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Error struct {
			Reason string `json:"reason"`
		} `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body), rec.Body.String())
	return body.Error.Reason
}

func TestConstants(t *testing.T) {
	assert.Equal(t, "X-Api-Version", apiversion.Header)
	assert.Equal(t, "COMMON_API_VERSION_MISSING", apiversion.ReasonMissing)
}

func TestHandler_PicksNewestSinceAtOrBelowVersion(t *testing.T) {
	h := apiversion.Handler(apiversion.Since(1, named("h1")), apiversion.Since(2, named("h2")))

	for version, want := range map[string]string{"1": "h1", "2": "h2", "3": "h2", "999": "h2"} {
		t.Run(version, func(t *testing.T) {
			rec := serve(t, h, version, true)
			assert.Equal(t, http.StatusOK, rec.Code)
			assert.Equal(t, want, rec.Body.String())
		})
	}
}

func TestHandler_BelowFirstSinceIs404(t *testing.T) {
	h := apiversion.Handler(apiversion.Since(2, named("h2")))

	rec := serve(t, h, "1", true)

	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, "COMMON_NOT_FOUND", reasonOf(t, rec))
}

func TestHandler_RemovedIs404(t *testing.T) {
	h := apiversion.Handler(apiversion.Since(1, named("h1")), apiversion.Removed(2))

	rec := serve(t, h, "1", true)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "h1", rec.Body.String())

	for _, version := range []string{"2", "3"} {
		rec = serve(t, h, version, true)
		assert.Equal(t, http.StatusNotFound, rec.Code, version)
		assert.Equal(t, "COMMON_NOT_FOUND", reasonOf(t, rec), version)
	}
}

// A route removed in one version may come back, with a new shape, in a later one.
func TestHandler_ARemovedRouteCanReturn(t *testing.T) {
	h := apiversion.Handler(apiversion.Since(1, named("h1")), apiversion.Removed(2), apiversion.Since(3, named("h3")))

	assert.Equal(t, "h1", serve(t, h, "1", true).Body.String())
	assert.Equal(t, http.StatusNotFound, serve(t, h, "2", true).Code)
	assert.Equal(t, "h3", serve(t, h, "3", true).Body.String())
}

func TestHandler_MissingOrMalformedHeaderIs400(t *testing.T) {
	h := apiversion.Handler(apiversion.Since(1, named("h1")))

	for name, tc := range map[string]struct {
		value string
		send  bool
	}{
		"no header": {"", false},
		"empty":     {"", true},
		"01":        {"01", true},
		"abc":       {"abc", true},
		"1000":      {"1000", true},
	} {
		t.Run(name, func(t *testing.T) {
			rec := serve(t, h, tc.value, tc.send)
			assert.Equal(t, http.StatusBadRequest, rec.Code)
			assert.Equal(t, apiversion.ReasonMissing, reasonOf(t, rec))
		})
	}
}

func TestHandler_PanicsOnBadVariants(t *testing.T) {
	ok := named("ok")
	for name, variants := range map[string][]apiversion.Variant{
		"no variants":        nil,
		"version 0":          {apiversion.Since(0, ok)},
		"negative version":   {apiversion.Since(-1, ok)},
		"above 999":          {apiversion.Since(1000, ok)},
		"descending":         {apiversion.Since(2, ok), apiversion.Since(1, ok)},
		"duplicate":          {apiversion.Since(1, ok), apiversion.Since(1, ok)},
		"removed first":      {apiversion.Removed(1)},
		"removed duplicates": {apiversion.Since(1, ok), apiversion.Removed(1)},
		"nil handler":        {apiversion.Since(1, nil)},
		"zero Variant":       {{}},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Panics(t, func() { apiversion.Handler(variants...) })
		})
	}
}
