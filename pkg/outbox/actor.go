package outbox

import (
	"context"
	"os"
	"strings"

	eventsv1 "github.com/STECH-Super-App/gen-go-lib/proto/events/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/STECH-Super-App/go-common/pkg/actor"
	"github.com/STECH-Super-App/go-common/pkg/actor/actorpb"
)

// EnvActorMissing says what PublishProto does with a domain event published from
// a context without an actor: "refuse" (the default) fails the write with
// ReasonActorMissing; "count" publishes it without an actor. Both increment
// outbox_actor_missing_total. "count" exists only for the rollout on an
// environment with real clients.
const EnvActorMissing = "OUTBOX_ACTOR_MISSING"

func countMissingActor() bool {
	switch v := os.Getenv(EnvActorMissing); v {
	case "", "refuse":
		return false
	case "count":
		return true
	default:
		panic("outbox: " + EnvActorMissing + ` must be "refuse" or "count", got "` + v + `"`)
	}
}

// directivePackage holds the notification directives: messages to people, not
// domain events, so they name no actor.
const directivePackage = "events.notification."

var actorName = (&eventsv1.Actor{}).ProtoReflect().Descriptor().FullName()

// stampActor returns a copy of msg with the actor of ctx in its `actor` field.
// A copy, because a caller that retries its transaction publishes the same
// message again, and a message that already names an actor is refused.
func (p *Publisher) stampActor(ctx context.Context, msg proto.Message) (proto.Message, error) {
	name := string(proto.MessageName(msg))
	if strings.HasPrefix(name, directivePackage) {
		return msg, nil
	}
	fd := msg.ProtoReflect().Descriptor().Fields().ByName("actor")
	if fd == nil || fd.Message() == nil || fd.Message().FullName() != actorName || fd.IsList() {
		return nil, internalError(ReasonActorFieldMissing, "outbox: "+name+" has no `events.v1.Actor actor` field", nil)
	}
	if msg.ProtoReflect().Has(fd) {
		return nil, internalError(ReasonPublishInvalid, "outbox: "+name+": actor is set by PublishProto, never by hand", nil)
	}
	a, ok := actor.From(ctx)
	if !ok {
		actorMissing.WithLabelValues(name).Inc()
		if p.countNoActor {
			return msg, nil
		}
		return nil, internalError(ReasonActorMissing, "outbox: "+name+" published from a context without an actor", nil)
	}
	stamped := proto.Clone(msg)
	stamped.ProtoReflect().Set(fd, protoreflect.ValueOfMessage(actorpb.ToProto(a).ProtoReflect()))
	return stamped, nil
}
