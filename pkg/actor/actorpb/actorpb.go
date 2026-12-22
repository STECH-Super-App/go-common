// Package actorpb converts an actor.Actor to and from its wire form. It is apart
// from pkg/actor so that a service without protos does not need gen-go-lib.
package actorpb

import (
	eventsv1 "github.com/STECH-Super-App/gen-go-lib/proto/events/v1"

	"github.com/STECH-Super-App/go-common/pkg/actor"
)

// ToProto is the wire form of a.
func ToProto(a actor.Actor) *eventsv1.Actor {
	return &eventsv1.Actor{
		Kind:    eventsv1.ActorKind(eventsv1.ActorKind_value[string(a.Kind())]),
		UserId:  a.UserID(),
		AgentId: a.AgentID(),
		Job:     a.Job(),
	}
}

// FromProto reads the wire form and refuses anything actor's constructors would.
func FromProto(p *eventsv1.Actor) (actor.Actor, error) {
	return actor.Parse(actor.Kind(p.GetKind().String()), p.GetUserId(), p.GetAgentId(), p.GetJob())
}
