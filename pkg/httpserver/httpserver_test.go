package httpserver_test

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/STECH-Super-App/go-common/pkg/actor"
	"github.com/STECH-Super-App/go-common/pkg/auth"
	"github.com/STECH-Super-App/go-common/pkg/clientip"
	commonErrors "github.com/STECH-Super-App/go-common/pkg/errors"
	"github.com/STECH-Super-App/go-common/pkg/httpserver"
	"github.com/STECH-Super-App/go-common/pkg/middleware"
	"github.com/STECH-Super-App/go-common/pkg/requestid"
	"github.com/STECH-Super-App/go-common/pkg/response"
)

func do(e *echo.Echo, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	return rec
}

func errorOf(t *testing.T, rec *httptest.ResponseRecorder) response.Error {
	t.Helper()
	var res response.Response
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &res), "body: %s", rec.Body.String())
	require.NotNil(t, res.Error)
	return *res.Error
}

func TestNew_ServerTimeoutsAndLimitsHaveSaneDefaults(t *testing.T) {
	e := httpserver.New(httpserver.Config{})

	s := e.Server
	assert.Equal(t, httpserver.DefaultReadHeaderTimeout, s.ReadHeaderTimeout, "slowloris: headers must arrive in time")
	assert.Equal(t, httpserver.DefaultReadTimeout, s.ReadTimeout)
	assert.Equal(t, httpserver.DefaultIdleTimeout, s.IdleTimeout)
	assert.Equal(t, httpserver.DefaultMaxHeaderBytes, s.MaxHeaderBytes)
	assert.Zero(t, s.WriteTimeout, "no default write deadline: SSE and streams must keep working")
	assert.True(t, e.HideBanner)
	assert.True(t, e.HidePort)
}

func TestNew_ConfigOverridesDefaults(t *testing.T) {
	e := httpserver.New(httpserver.Config{
		ReadHeaderTimeout: time.Second, ReadTimeout: 2 * time.Second,
		WriteTimeout: 3 * time.Second, IdleTimeout: 4 * time.Second, MaxHeaderBytes: 4096,
	})

	assert.Equal(t, time.Second, e.Server.ReadHeaderTimeout)
	assert.Equal(t, 2*time.Second, e.Server.ReadTimeout)
	assert.Equal(t, 3*time.Second, e.Server.WriteTimeout)
	assert.Equal(t, 4*time.Second, e.Server.IdleTimeout)
	assert.Equal(t, 4096, e.Server.MaxHeaderBytes)
}

// A call to another service made while serving a public page then names a visitor.
func TestNew_ARequestIsAVisitorsUntilAuthSaysWho(t *testing.T) {
	const userID = "11111111-1111-4111-8111-111111111111"
	var visitor bool
	var got actor.Actor
	handler := func(c echo.Context) error {
		visitor = actor.IsVisitor(c.Request().Context())
		got, _ = actor.From(c.Request().Context())
		return c.NoContent(http.StatusNoContent)
	}
	e := httpserver.New(httpserver.Config{})
	e.GET("/page", handler, middleware.OptionalAuthMiddleware)

	do(e, httptest.NewRequest(http.MethodGet, "/page", nil))
	assert.True(t, visitor)

	signedIn := httptest.NewRequest(http.MethodGet, "/page", nil)
	signedIn.Header.Set(auth.HeaderUserID, userID)
	do(e, signedIn)
	assert.False(t, visitor)
	assert.Equal(t, userID, got.UserID())
}

func TestNew_BodyOverTheLimitIs413WithTheStandardEnvelope(t *testing.T) {
	e := httpserver.New(httpserver.Config{BodyLimit: 16})
	e.POST("/echo", func(c echo.Context) error {
		var in map[string]any
		if err := c.Bind(&in); err != nil {
			return err
		}
		return response.Success(c, in)
	})

	small := httptest.NewRequest(http.MethodPost, "/echo", strings.NewReader(`{"a":1}`))
	small.Header.Set("Content-Type", "application/json")
	assert.Equal(t, http.StatusOK, do(e, small).Code)

	big := httptest.NewRequest(http.MethodPost, "/echo", strings.NewReader(`{"a":"`+strings.Repeat("x", 100)+`"}`))
	big.Header.Set("Content-Type", "application/json")
	rec := do(e, big)

	assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
	assert.Equal(t, "COMMON_REQUEST_TOO_LARGE", errorOf(t, rec).Reason)
}

func TestNew_DefaultBodyLimitIsOneMiB(t *testing.T) {
	e := httpserver.New(httpserver.Config{})
	e.POST("/sink", func(c echo.Context) error {
		_, err := c.Request().Body.Read(make([]byte, 1))
		_ = err
		return response.Success(c, nil)
	})

	req := httptest.NewRequest(http.MethodPost, "/sink", bytes.NewReader(make([]byte, httpserver.DefaultBodyLimit+1)))
	assert.Equal(t, http.StatusRequestEntityTooLarge, do(e, req).Code)
}

func TestNew_PanicBecomesATyped500AndTheServerSurvives(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	e := httpserver.New(httpserver.Config{Logger: zap.New(core)})
	e.GET("/boom", func(echo.Context) error { panic("kaboom") })
	e.GET("/ok", func(c echo.Context) error { return response.Success(c, nil) })

	rec := do(e, httptest.NewRequest(http.MethodGet, "/boom", nil))

	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	out := errorOf(t, rec)
	assert.Equal(t, "COMMON_INTERNAL", out.Reason)
	assert.NotContains(t, rec.Body.String(), "kaboom", "a panic value never reaches a client")
	assert.Equal(t, http.StatusOK, do(e, httptest.NewRequest(http.MethodGet, "/ok", nil)).Code)

	var panicLogged, accessLogged bool
	for _, l := range logs.All() {
		if l.Message == "panic recovered" && l.Level == zapcore.ErrorLevel {
			panicLogged = true
			assert.NotEmpty(t, l.ContextMap()["stack"])
		}
		if l.Message == "http request" && l.ContextMap()["route"] == "/boom" {
			accessLogged = true
			assert.EqualValues(t, 500, l.ContextMap()["status"], "the access line must see the 500")
		}
	}
	assert.True(t, panicLogged, "the panic is logged with its stack")
	assert.True(t, accessLogged, "Recover sits inside the logger so the 500 is observed")
}

func TestNew_RouterErrorsUseTheStandardEnvelope(t *testing.T) {
	e := httpserver.New(httpserver.Config{})
	e.GET("/only-get", func(c echo.Context) error { return response.Success(c, nil) })

	rec := do(e, httptest.NewRequest(http.MethodGet, "/missing", nil))
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, "COMMON_NOT_FOUND", errorOf(t, rec).Reason)

	rec = do(e, httptest.NewRequest(http.MethodPost, "/only-get", nil))
	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
	assert.Equal(t, "COMMON_METHOD_NOT_ALLOWED", errorOf(t, rec).Reason)
}

func TestNew_RequestIDIsStampedAndEchoed(t *testing.T) {
	e := httpserver.New(httpserver.Config{})
	e.GET("/ok", func(c echo.Context) error { return response.Success(c, nil) })

	rec := do(e, httptest.NewRequest(http.MethodGet, "/ok", nil))
	assert.True(t, requestid.Valid(rec.Header().Get(requestid.Header)), "a minted id is echoed on the response")

	req := httptest.NewRequest(http.MethodGet, "/ok", nil)
	req.Header.Set(requestid.Header, "abc-123")
	assert.Equal(t, "abc-123", do(e, req).Header().Get(requestid.Header))
}

// The trusted client address is the gateway's job (spec §3.3): until it ships,
// a client-sent X-Forwarded-For must not be believed. Echo's default extractor
// reads it.
func TestNew_RealIPIgnoresClientSentForwardingHeaders(t *testing.T) {
	e := httpserver.New(httpserver.Config{})
	var got string
	e.GET("/ip", func(c echo.Context) error { got = c.RealIP(); return response.Success(c, nil) })

	req := httptest.NewRequest(http.MethodGet, "/ip", nil)
	req.RemoteAddr = "10.1.2.3:5555"
	req.Header.Set("X-Forwarded-For", "203.0.113.77")
	req.Header.Set("X-Real-IP", "203.0.113.88")
	do(e, req)

	assert.Equal(t, "10.1.2.3", got)
}

// The one address a service believes is the gateway's X-Client-IP; New parks it
// on the request context so the gRPC client interceptor can forward it.
func TestNew_ClientAddressFromXClientIPOnly(t *testing.T) {
	const peer = "10.1.2.3:5555"
	e := httpserver.New(httpserver.Config{})
	var got string
	var ok bool
	e.GET("/ip", func(c echo.Context) error {
		addr, found := clientip.FromContext(c.Request().Context())
		got, ok = addr.String(), found
		return response.Success(c, nil)
	})

	req := httptest.NewRequest(http.MethodGet, "/ip", nil)
	req.RemoteAddr = peer
	req.Header.Set("X-Forwarded-For", "203.0.113.77")
	req.Header.Set(clientip.Header, "203.0.113.9")
	do(e, req)
	assert.True(t, ok)
	assert.Equal(t, "203.0.113.9", got)

	req = httptest.NewRequest(http.MethodGet, "/ip", nil)
	req.RemoteAddr = peer
	req.Header.Set("X-Forwarded-For", "203.0.113.77")
	do(e, req)
	assert.False(t, ok, "no X-Client-IP: absent, not the peer")
}

func TestNew_NilLoggerIsAllowed(t *testing.T) {
	e := httpserver.New(httpserver.Config{})
	e.GET("/ok", func(c echo.Context) error { return response.Success(c, nil) })

	assert.Equal(t, http.StatusOK, do(e, httptest.NewRequest(http.MethodGet, "/ok", nil)).Code)
}

// A chunked body states no Content-Length, so only the read-time limit sees it.
func TestNew_ChunkedBodyOverTheLimitIs413(t *testing.T) {
	e := httpserver.New(httpserver.Config{BodyLimit: 16})
	e.POST("/echo", func(c echo.Context) error {
		var in map[string]any
		if err := c.Bind(&in); err != nil {
			return err
		}
		return response.Success(c, in)
	})
	req := httptest.NewRequest(http.MethodPost, "/echo", io.NopCloser(strings.NewReader(`{"a":"`+strings.Repeat("x", 100)+`"}`)))
	req.ContentLength = -1 // unknown, as for Transfer-Encoding: chunked
	req.Header.Set("Content-Type", "application/json")

	rec := do(e, req)

	assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code)
	assert.Equal(t, "COMMON_REQUEST_TOO_LARGE", errorOf(t, rec).Reason)
}

// go-common#100: net/http removes multipart temp files only from the request it
// built, while the middleware chain hands the handler WithContext copies — so a
// form parsed by the handler leaked its spilled parts in /tmp, on every
// outcome. Each arm parses a body whose file part spills to disk and checks the
// temp dir is empty once the response is back. It runs over a real listener so
// net/http's own cleanup of the original request is in play, as in production.
func TestNew_MultipartTempFilesAreRemovedOnEveryOutcome(t *testing.T) {
	for _, arm := range []struct {
		name   string
		status int
		finish func(c echo.Context) error
	}{
		{"rejected", http.StatusBadRequest, func(echo.Context) error {
			return commonErrors.New(http.StatusBadRequest).Reason("X_UPLOAD_REJECTED").Message("rejected").Build()
		}},
		{"created", http.StatusCreated, func(c echo.Context) error { return response.Created(c, nil) }},
		{"panicked", http.StatusInternalServerError, func(echo.Context) error { panic("boom") }},
	} {
		t.Run(arm.name, func(t *testing.T) {
			tmp := t.TempDir()
			t.Setenv("TMPDIR", tmp)

			e := httpserver.New(httpserver.Config{BodyLimit: 64 << 20})
			spilled := false
			var readErr error // asserted after the response: t.FailNow must not run on the server's goroutine
			e.POST("/upload", func(c echo.Context) error {
				if err := c.Request().ParseMultipartForm(1024); err != nil {
					return err
				}
				entries, err := os.ReadDir(tmp)
				readErr = err
				spilled = len(entries) > 0
				return arm.finish(c)
			})
			srv := httptest.NewServer(e)
			defer srv.Close()

			var body bytes.Buffer
			mw := multipart.NewWriter(&body)
			part, err := mw.CreateFormFile("file", "big.bin")
			require.NoError(t, err)
			_, err = part.Write(bytes.Repeat([]byte("x"), 1<<20))
			require.NoError(t, err)
			require.NoError(t, mw.Close())

			req, err := http.NewRequest(http.MethodPost, srv.URL+"/upload", &body)
			require.NoError(t, err)
			req.Header.Set("Content-Type", mw.FormDataContentType())
			res, err := srv.Client().Do(req)
			require.NoError(t, err)
			_, _ = io.Copy(io.Discard, res.Body)
			_ = res.Body.Close()

			assert.Equal(t, arm.status, res.StatusCode)
			require.NoError(t, readErr, "reading the temp dir inside the handler")
			require.True(t, spilled, "the file part must spill to disk, or the test proves nothing")
			entries, err := os.ReadDir(tmp)
			require.NoError(t, err)
			assert.Empty(t, entries, "spilled multipart parts must not outlive the request")
		})
	}
}
