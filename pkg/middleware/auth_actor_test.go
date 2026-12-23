package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/STECH-Super-App/go-common/pkg/actor"
	"github.com/STECH-Super-App/go-common/pkg/auth"
)

const (
	mwUser  = "11111111-1111-4111-8111-111111111111"
	mwAgent = "22222222-2222-4222-8222-222222222222"
)

// through runs one request and returns the status and what the handler saw.
func through(t *testing.T, mw echo.MiddlewareFunc, headers map[string]string) (status int, got *actor.Actor) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	require.NoError(t, mw(func(c echo.Context) error {
		if a, ok := actor.From(c.Request().Context()); ok {
			got = &a
		}
		return c.NoContent(http.StatusNoContent)
	})(echo.New().NewContext(req, rec)))
	return rec.Code, got
}

func TestAuthMiddlewares_StateTheActor(t *testing.T) {
	person, err := actor.Person(mwUser)
	require.NoError(t, err)
	agent, err := actor.Agent(mwAgent, mwUser)
	require.NoError(t, err)

	for name, mw := range map[string]echo.MiddlewareFunc{"required": AuthMiddleware, "optional": OptionalAuthMiddleware} {
		t.Run(name, func(t *testing.T) {
			status, got := through(t, mw, map[string]string{auth.HeaderUserID: mwUser})
			assert.Equal(t, http.StatusNoContent, status)
			assert.Equal(t, &person, got)

			status, got = through(t, mw, map[string]string{auth.HeaderUserID: mwUser, auth.HeaderAgentID: mwAgent})
			assert.Equal(t, http.StatusNoContent, status)
			assert.Equal(t, &agent, got)

			// An agent with no person cannot come from the gateway.
			status, _ = through(t, mw, map[string]string{auth.HeaderAgentID: mwAgent})
			assert.Equal(t, http.StatusUnauthorized, status)

			// A malformed id never becomes an actor, and a bad agent id never turns
			// an assistant's action into the person's own.
			for _, headers := range []map[string]string{
				{auth.HeaderUserID: "not-a-uuid"},
				{auth.HeaderUserID: mwUser, auth.HeaderAgentID: "not-a-uuid"},
			} {
				status, got = through(t, mw, headers)
				assert.Equal(t, http.StatusNoContent, status)
				assert.Nil(t, got)
			}
		})
	}

	status, got := through(t, OptionalAuthMiddleware, nil)
	assert.Equal(t, http.StatusNoContent, status)
	assert.Nil(t, got)
}
