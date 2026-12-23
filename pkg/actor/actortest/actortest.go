// Package actortest gives unit tests a context with an actor, for code that
// publishes domain events.
package actortest

import (
	"context"
	"testing"

	"github.com/STECH-Super-App/go-common/pkg/actor"
)

// Context is t.Context() with the actor System("test.unit").
func Context(t testing.TB) context.Context {
	t.Helper()
	return actor.With(t.Context(), actor.System("test.unit"))
}
