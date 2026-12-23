// Package actor says who did something: a person, an AI agent acting for a
// person, or the system with a named job. Every domain event carries one
// (events.v1.Actor); outbox.PublishProto takes it from the context, so a use
// case never fills it by hand.
//
// This package must not import gen-go-lib: middleware, grpcopts and
// trustedheaders build on it, so services without any proto would need the
// private repo to compile. The wire form is in actorpb.
//
// Where the context gets it:
//   - a REST request: middleware.AuthMiddleware / OptionalAuthMiddleware;
//   - a gRPC call: UnaryClientInterceptor (in grpcopts.NewClient) and
//     UnaryServerInterceptor;
//   - an internal HTTP call: InjectHTTP;
//   - a consumed event: events.Dispatcher hands on the actor of the cause;
//   - a timer, sweep or command: its entry point, With(ctx, System("svc.job"));
//   - a write before the person holds a token (registration, sign-in): the use
//     case, With(ctx, Person(id)), once it knows the id.
package actor

import (
	"context"
	"net/http"
	"regexp"

	"github.com/google/uuid"

	"github.com/STECH-Super-App/go-common/pkg/errors"
)

// ReasonInvalid is the Reason of an actor that cannot be built. A 500: the ids
// come from a verified token or our own database, never from client input.
const ReasonInvalid = "COMMON_ACTOR_INVALID"

// Kind says what an actor is. The values are the names of events.v1.ActorKind
// (actorpb's test pins them).
type Kind string

// The kinds of actor; the empty Kind is none.
const (
	KindPerson Kind = "ACTOR_KIND_PERSON"
	KindAgent  Kind = "ACTOR_KIND_AGENT"
	KindSystem Kind = "ACTOR_KIND_SYSTEM"
)

// Actor is who did it. The zero value is not an actor; build one with Person,
// Agent or System.
type Actor struct {
	kind    Kind
	userID  string
	agentID string
	job     string
}

// Person is a signed-in person, or one whose identity a use case has just
// verified.
func Person(userID string) (Actor, error) {
	id, err := requireUUID("user id", userID)
	if err != nil {
		return Actor{}, err
	}
	return Actor{kind: KindPerson, userID: id}, nil
}

// Agent is an AI agent acting for a person.
func Agent(agentID, forUserID string) (Actor, error) {
	agent, err := requireUUID("agent id", agentID)
	if err != nil {
		return Actor{}, err
	}
	user, err := requireUUID("user id", forUserID)
	if err != nil {
		return Actor{}, err
	}
	return Actor{kind: KindAgent, userID: user, agentID: agent}, nil
}

var jobName = regexp.MustCompile(`^[a-z0-9-]+\.[a-z0-9-]+$`)

// System is a named job, "<service>.<job>". The name is a constant, never built
// from data; declare it as a package-level variable so a malformed one panics at
// start.
func System(job string) Actor {
	if !jobName.MatchString(job) {
		panic(`actor.System: job must look like "order-service.rent-deadlines", got "` + job + `"`)
	}
	return Actor{kind: KindSystem, job: job}
}

// Kind is the kind of the actor.
func (a Actor) Kind() Kind { return a.kind }

// UserID is the person, or the person an agent acts for; empty for a job.
func (a Actor) UserID() string { return a.userID }

// AgentID is the agent; empty unless the actor is one.
func (a Actor) AgentID() string { return a.agentID }

// Job is the job name; empty unless the actor is the system.
func (a Actor) Job() string { return a.job }

// Parse builds an actor from its parts, as they travel between services, and
// refuses anything the constructors would.
func Parse(kind Kind, userID, agentID, job string) (Actor, error) {
	switch {
	case kind == KindPerson && agentID == "" && job == "":
		return Person(userID)
	case kind == KindAgent && job == "":
		return Agent(agentID, userID)
	case kind == KindSystem && userID == "" && agentID == "" && jobName.MatchString(job):
		return System(job), nil
	}
	return Actor{}, invalid("kind " + string(kind) + " does not fit the other fields")
}

type contextKey struct{}

// With returns ctx carrying a; it replaces an actor already there.
func With(ctx context.Context, a Actor) context.Context {
	return context.WithValue(ctx, contextKey{}, a)
}

// From returns the actor of ctx.
func From(ctx context.Context) (Actor, bool) {
	a, ok := ctx.Value(contextKey{}).(Actor)
	return a, ok && a.kind != ""
}

func requireUUID(what, value string) (string, error) {
	id, err := uuid.Parse(value)
	if err != nil || id == uuid.Nil {
		return "", invalid(what + " is not a UUID")
	}
	return id.String(), nil
}

func invalid(message string) error {
	return errors.New(http.StatusInternalServerError).Reason(ReasonInvalid).Message("actor: " + message).Build()
}
