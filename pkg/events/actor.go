package events

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"

	eventsv1 "github.com/STECH-Super-App/gen-go-lib/proto/events/v1"
	"github.com/segmentio/kafka-go"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/STECH-Super-App/go-common/pkg/actor"
	"github.com/STECH-Super-App/go-common/pkg/actor/actorpb"
)

const actorKey = "actor"

var notJobChar = regexp.MustCompile(`[^a-z0-9-]+`)

// causeActor is the actor a handler acts for: the one the consumed event names,
// else this consumer itself. Never a refusal — an event from before events
// carried an actor must stay processable — and never a guess at a person.
func (d *Dispatcher) causeActor(msg kafka.Message, eventType string) actor.Actor {
	var body struct {
		Actor json.RawMessage `json:"actor"`
	}
	if json.Unmarshal(msg.Value, &body) == nil && isObject(body.Actor) {
		wire := &eventsv1.Actor{}
		if (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(body.Actor, wire) == nil {
			if a, err := actorpb.FromProto(wire); err == nil {
				return a
			}
		}
	}
	if !strings.HasPrefix(eventType, "events.notification.") {
		causeWithoutActorTotal.WithLabelValues(msg.Topic).Inc()
	}
	return actor.System("consumer." + notJobChar.ReplaceAllString(strings.ToLower(d.group), "-"))
}

// withoutMismatchedActor removes the top-level `actor` key when its JSON type
// cannot fit that field of the message. On the marketplace listing events the
// name changed from the ListingActor enum to events.v1.Actor, so a producer, a
// consumer and a replayed message may disagree about it in any order; the rest
// of the event is still good.
func withoutMismatchedActor(raw []byte, desc protoreflect.MessageDescriptor) ([]byte, bool) {
	fd := desc.Fields().ByName(actorKey)
	if fd == nil {
		return nil, false
	}
	var body map[string]json.RawMessage
	if json.Unmarshal(raw, &body) != nil {
		return nil, false
	}
	value, ok := body[actorKey]
	if !ok || isObject(value) == (fd.Message() != nil) {
		return nil, false
	}
	delete(body, actorKey)
	rest, err := json.Marshal(body)
	return rest, err == nil
}

func isObject(raw json.RawMessage) bool {
	return bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{"))
}
