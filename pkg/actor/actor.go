// Package actor says who did something: a person, an AI agent acting for a
// person, or the system with a named job. Every domain event carries one
// (events.v1.Actor); outbox.PublishProto takes it from the context, so a use
// case never fills it by hand.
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

	eventsv1 "github.com/STECH-Super-App/gen-go-lib/proto/events/v1"
	"github.com/google/uuid"

	"github.com/STECH-Super-App/go-common/pkg/errors"
)

// ReasonInvalid is the Reason of an actor that cannot be built. A 500: the ids
// come from a verified token or our own database, never from client input.
const ReasonInvalid = "COMMON_ACTOR_INVALID"

// Actor is who did it. The zero value is not an actor; build one with Person,
// Agent or System.
type Actor struct {
	kind    eventsv1.ActorKind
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
	return Actor{kind: eventsv1.ActorKind_ACTOR_KIND_PERSON, userID: id}, nil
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
	return Actor{kind: eventsv1.ActorKind_ACTOR_KIND_AGENT, userID: user, agentID: agent}, nil
}

var jobName = regexp.MustCompile(`^[a-z0-9-]+\.[a-z0-9-]+$`)

// System is a named job, "<service>.<job>". The name is a constant, never built
// from data; declare it as a package-level variable so a malformed one panics at
// start.
func System(job string) Actor {
	if !jobName.MatchString(job) {
		panic(`actor.System: job must look like "order-service.rent-deadlines", got "` + job + `"`)
	}
	return Actor{kind: eventsv1.ActorKind_ACTOR_KIND_SYSTEM, job: job}
}

// Kind is the kind of the actor.
func (a Actor) Kind() eventsv1.ActorKind { return a.kind }

// UserID is the person, or the person an agent acts for; empty for a job.
func (a Actor) UserID() string { return a.userID }

// AgentID is the agent; empty unless the actor is one.
func (a Actor) AgentID() string { return a.agentID }

// Job is the job name; empty unless the actor is the system.
func (a Actor) Job() string { return a.job }

// Proto is the wire form.
func (a Actor) Proto() *eventsv1.Actor {
	return &eventsv1.Actor{Kind: a.kind, UserId: a.userID, AgentId: a.agentID, Job: a.job}
}

// FromProto reads the wire form and refuses anything the constructors would.
func FromProto(p *eventsv1.Actor) (Actor, error) {
	return build(p.GetKind(), p.GetUserId(), p.GetAgentId(), p.GetJob())
}

func build(kind eventsv1.ActorKind, userID, agentID, job string) (Actor, error) {
	switch {
	case kind == eventsv1.ActorKind_ACTOR_KIND_PERSON && agentID == "" && job == "":
		return Person(userID)
	case kind == eventsv1.ActorKind_ACTOR_KIND_AGENT && job == "":
		return Agent(agentID, userID)
	case kind == eventsv1.ActorKind_ACTOR_KIND_SYSTEM && userID == "" && agentID == "" && jobName.MatchString(job):
		return System(job), nil
	}
	return Actor{}, invalid("kind " + kind.String() + " does not fit the other fields")
}

type contextKey struct{}

// With returns ctx carrying a; it replaces an actor already there.
func With(ctx context.Context, a Actor) context.Context {
	return context.WithValue(ctx, contextKey{}, a)
}

// From returns the actor of ctx.
func From(ctx context.Context) (Actor, bool) {
	a, ok := ctx.Value(contextKey{}).(Actor)
	return a, ok && a.kind != eventsv1.ActorKind_ACTOR_KIND_UNSPECIFIED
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
