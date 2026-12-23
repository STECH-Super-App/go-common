package events_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/segmentio/kafka-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	notificationv1 "github.com/STECH-Super-App/gen-go-lib/proto/events/notification/v1"
	salev1 "github.com/STECH-Super-App/gen-go-lib/proto/events/sale/v1"
	usersv1 "github.com/STECH-Super-App/gen-go-lib/proto/events/users/v1"
	"github.com/STECH-Super-App/go-common/pkg/actor"
	"github.com/STECH-Super-App/go-common/pkg/envelope"
	"github.com/STECH-Super-App/go-common/pkg/events"
	"github.com/STECH-Super-App/go-common/pkg/metrics"
)

const (
	causeUser  = "11111111-1111-4111-8111-111111111111"
	causeAgent = "22222222-2222-4222-8222-222222222222"
	personJSON = `{"kind":"ACTOR_KIND_PERSON","user_id":"` + causeUser + `"}`
)

func raw(id, eventType, body string) kafka.Message {
	return kafka.Message{
		Topic:   "actor-test",
		Headers: kafkaHeaders(map[string]string{envelope.HeaderEventID: id, envelope.HeaderEventType: eventType}),
		Value:   []byte(body),
	}
}

func userUpdated(id, actorJSON string) kafka.Message {
	if actorJSON == "" {
		return raw(id, "events.users.v1.UserUpdated", `{"user_id":"u1"}`)
	}
	return raw(id, "events.users.v1.UserUpdated", `{"user_id":"u1","actor":`+actorJSON+`}`)
}

// consume runs the dispatcher until n values came out of the handlers.
func consume[T any](t *testing.T, n int, msgs []kafka.Message, register func(*events.Dispatcher, func(T)), opts ...events.DispatcherOption) ([]T, *fakeWriter) {
	t.Helper()
	dlq := &fakeWriter{}
	disp := newDisp(&fakeReader{msgs: msgs}, dlq, opts...)
	out := make(chan T, 16)
	register(disp, func(v T) { out <- v })
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	go func() { _ = disp.Run(ctx) }()
	var got []T
	for len(got) < n {
		select {
		case v := <-out:
			got = append(got, v)
		case <-ctx.Done():
			t.Fatalf("got %d handler values, want %d; dead letters: %d", len(got), n, len(dlq.captured()))
		}
	}
	return got, dlq
}

func actorOf(ctx context.Context) actor.Actor {
	a, _ := actor.From(ctx)
	return a
}

func onUserUpdated(d *events.Dispatcher, emit func(actor.Actor)) {
	events.HandleTx(d, func(ctx context.Context, _ events.Tx, _ *usersv1.UserUpdated) error {
		emit(actorOf(ctx))
		return nil
	})
}

func causesWithoutActor(t *testing.T) float64 {
	t.Helper()
	families, err := metrics.Registry.Gather()
	require.NoError(t, err)
	for _, f := range families {
		if f.GetName() != "events_cause_without_actor_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			if m.GetLabel()[0].GetValue() == "actor-test" {
				return m.GetCounter().GetValue()
			}
		}
	}
	return 0
}

func TestDispatcher_HandlerContextCarriesTheCausesActor(t *testing.T) {
	person, err := actor.Person(causeUser)
	require.NoError(t, err)
	agent, err := actor.Agent(causeAgent, causeUser)
	require.NoError(t, err)

	msgs := []kafka.Message{
		userUpdated("e1", personJSON),
		userUpdated("e2", `{"kind":"ACTOR_KIND_AGENT","user_id":"`+causeUser+`","agent_id":"`+causeAgent+`"}`),
		userUpdated("e3", `{"kind":"ACTOR_KIND_SYSTEM","job":"a.b"}`),
	}
	got, _ := consume(t, 3, msgs, onUserUpdated)
	assert.Equal(t, []actor.Actor{person, agent, actor.System("a.b")}, got)

	got, _ = consume(t, 2, msgs[:1], func(d *events.Dispatcher, emit func(actor.Actor)) {
		events.HandlePrepared(d,
			func(ctx context.Context, _ *usersv1.UserUpdated) (struct{}, error) {
				emit(actorOf(ctx))
				return struct{}{}, nil
			},
			func(ctx context.Context, _ events.Tx, _ *usersv1.UserUpdated, _ struct{}) error {
				emit(actorOf(ctx))
				return nil
			})
	})
	assert.Equal(t, []actor.Actor{person, person}, got, "prepare and apply")
}

func TestDispatcher_NoActorIsTheConsumerGroup(t *testing.T) {
	causes := []string{"", `"LISTING_ACTOR_OWNER"`, `null`, `{"kind":"ACTOR_KIND_ROBOT","job":"a.b"}`, `{}`}
	msgs := make([]kafka.Message, 0, len(causes))
	for i, c := range causes {
		msgs = append(msgs, userUpdated(fmt.Sprintf("n%d", i), c))
	}
	before := causesWithoutActor(t)
	got, dlq := consume(t, len(causes), msgs, onUserUpdated)
	for i, a := range got {
		assert.Equal(t, actor.System("consumer.test-group"), a, causes[i])
	}
	assert.Empty(t, dlq.captured())
	assert.InDelta(t, before+float64(len(causes)), causesWithoutActor(t), 0)
}

func TestDispatcher_ANotificationIsNotCountedAndAnOddGroupNameStillWorks(t *testing.T) {
	before := causesWithoutActor(t)
	got, _ := consume(t, 1, []kafka.Message{raw("d1", "events.notification.v1.NotificationEnvelope", `{}`)},
		func(d *events.Dispatcher, emit func(actor.Actor)) {
			events.HandleTx(d, func(ctx context.Context, _ events.Tx, _ *notificationv1.NotificationEnvelope) error {
				emit(actorOf(ctx))
				return nil
			})
		}, events.WithGroup("Odd_group.name"))
	assert.Equal(t, []actor.Actor{actor.System("consumer.odd-group-name")}, got)
	assert.InDelta(t, before, causesWithoutActor(t), 0)
}

func TestDispatcher_SecondMessageDoesNotInheritTheFirst(t *testing.T) {
	got, _ := consume(t, 2, []kafka.Message{userUpdated("s1", personJSON), userUpdated("s2", "")}, onUserUpdated)
	assert.Equal(t, causeUser, got[0].UserID())
	assert.Equal(t, actor.System("consumer.test-group"), got[1])
}

func TestDecode_EnumTextIntoActorObjectIsDropped(t *testing.T) {
	got, dlq := consume(t, 1, []kafka.Message{userUpdated("m1", `"LISTING_ACTOR_OWNER"`)},
		func(d *events.Dispatcher, emit func(*usersv1.UserUpdated)) {
			events.HandleTx(d, func(_ context.Context, _ events.Tx, m *usersv1.UserUpdated) error { emit(m); return nil })
		})
	assert.Equal(t, "u1", got[0].GetUserId())
	assert.Nil(t, got[0].GetActor())
	assert.Empty(t, dlq.captured())
}

func TestDecode_ActorObjectIntoEnumIsDropped(t *testing.T) {
	body := `{"listing_id":"l1","price":"9007199254740993","title":"A \"b\" <c>","actor":` + personJSON + `,"actor_role":"LISTING_ACTOR_OWNER"}`
	require.True(t, json.Valid([]byte(body)))
	got, dlq := consume(t, 1, []kafka.Message{raw("m2", "events.sale.v1.ListingUpdated", body)},
		func(d *events.Dispatcher, emit func(*salev1.ListingUpdated)) {
			events.HandleTx(d, func(_ context.Context, _ events.Tx, m *salev1.ListingUpdated) error { emit(m); return nil })
		})
	assert.Equal(t, "l1", got[0].GetListingId())
	assert.Equal(t, int64(9007199254740993), got[0].GetPrice())
	assert.Equal(t, `A "b" <c>`, got[0].GetTitle())
	assert.Equal(t, "LISTING_ACTOR_OWNER", got[0].GetActorRole().String())
	assert.Zero(t, got[0].GetActor())
	assert.Empty(t, dlq.captured())
}

func TestDecode_OtherBadFieldsStillDeadLetter(t *testing.T) {
	// The good message after the bad ones proves they were taken to their end.
	_, dlq := consume(t, 1, []kafka.Message{
		raw("b1", "events.users.v1.UserUpdated", `{"user_id":{"x":1}}`),
		raw("b2", "events.users.v1.UserUpdated", `{"user_id":{"x":1},"actor":"LISTING_ACTOR_OWNER"}`),
		userUpdated("b3", personJSON),
	}, onUserUpdated)
	assert.Len(t, dlq.captured(), 2)
}
