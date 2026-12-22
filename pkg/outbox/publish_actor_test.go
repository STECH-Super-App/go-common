package outbox_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/wrapperspb"

	notificationv1 "github.com/STECH-Super-App/gen-go-lib/proto/events/notification/v1"
	salev1 "github.com/STECH-Super-App/gen-go-lib/proto/events/sale/v1"
	usersv1 "github.com/STECH-Super-App/gen-go-lib/proto/events/users/v1"
	"github.com/STECH-Super-App/go-common/pkg/actor"
	"github.com/STECH-Super-App/go-common/pkg/actor/actorpb"
	"github.com/STECH-Super-App/go-common/pkg/actor/actortest"
	"github.com/STECH-Super-App/go-common/pkg/errors"
	"github.com/STECH-Super-App/go-common/pkg/metrics"
	"github.com/STECH-Super-App/go-common/pkg/outbox"
)

const (
	actorUser  = "11111111-1111-4111-8111-111111111111"
	actorAgent = "22222222-2222-4222-8222-222222222222"
)

func publish(ctx context.Context, msg proto.Message) (*outbox.TestStore, error) {
	store := outbox.NewTestStore()
	err := outbox.NewPublisher(store, "user.events").PublishProto(ctx, nil, outbox.PublishProtoOptions{
		AggregateType: "user", AggregateID: "u1", Message: msg,
	})
	return store, err
}

func requireReason(t *testing.T, err error, reason string) {
	t.Helper()
	var app *errors.AppError
	require.ErrorAs(t, err, &app)
	assert.Equal(t, reason, app.Reason)
	assert.Equal(t, 500, app.Code)
}

func payloadKeys(t *testing.T, store *outbox.TestStore) map[string]json.RawMessage {
	t.Helper()
	require.Len(t, store.Messages, 1)
	var body map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(store.Messages[0].Payload, &body))
	return body
}

func missing(t *testing.T) float64 {
	t.Helper()
	n, err := testutil.GatherAndCount(metrics.Registry, "outbox_actor_missing_total")
	require.NoError(t, err)
	if n == 0 {
		return 0
	}
	families, err := metrics.Registry.Gather()
	require.NoError(t, err)
	var sum float64
	for _, f := range families {
		if f.GetName() == "outbox_actor_missing_total" {
			for _, m := range f.GetMetric() {
				sum += m.GetCounter().GetValue()
			}
		}
	}
	return sum
}

func TestPublishProto_StampsTheContextActor(t *testing.T) {
	a, err := actor.Agent(actorAgent, actorUser)
	require.NoError(t, err)
	store, err := publish(actor.With(t.Context(), a), &usersv1.UserUpdated{UserId: "u1"})
	require.NoError(t, err)
	assert.JSONEq(t, `{"kind":"ACTOR_KIND_AGENT","user_id":"`+actorUser+`","agent_id":"`+actorAgent+`"}`,
		string(payloadKeys(t, store)["actor"]))
}

func TestPublishProto_RefusesWithoutActor(t *testing.T) {
	before := missing(t)
	store, err := publish(context.Background(), &usersv1.UserUpdated{UserId: "u1"})
	requireReason(t, err, outbox.ReasonActorMissing)
	assert.Empty(t, store.Messages)
	assert.InDelta(t, before+1, missing(t), 0, "a refusal is counted too")
}

func TestPublishProto_CountModePublishesAndCounts(t *testing.T) {
	t.Setenv(outbox.EnvActorMissing, "count")
	before := missing(t)
	store, err := publish(context.Background(), &usersv1.UserUpdated{UserId: "u1"})
	require.NoError(t, err)
	assert.NotContains(t, payloadKeys(t, store), "actor")
	assert.InDelta(t, before+1, missing(t), 0)
}

func TestPublishProto_RefusesHandSetActorAndAMessageWithoutTheField(t *testing.T) {
	for _, mode := range []string{"", "refuse", "count"} {
		t.Setenv(outbox.EnvActorMissing, mode)
		_, err := publish(actortest.Context(t), &usersv1.UserUpdated{Actor: actorpb.ToProto(actor.System("a.b"))})
		requireReason(t, err, outbox.ReasonPublishInvalid)
		_, err = publish(actortest.Context(t), wrapperspb.String("x"))
		requireReason(t, err, outbox.ReasonActorFieldMissing)
		// Its `actor` is still the listing role enum, which is not an actor.
		_, err = publish(actortest.Context(t), &salev1.ListingUpdated{})
		requireReason(t, err, outbox.ReasonActorFieldMissing)
	}
}

func TestNewPublisher_PanicsOnAnUnknownMode(t *testing.T) {
	t.Setenv(outbox.EnvActorMissing, "cuont")
	assert.Panics(t, func() { outbox.NewPublisher(outbox.NewTestStore(), "x") })
}

func TestPublishProto_LeavesDirectivesAlone(t *testing.T) {
	t.Setenv(outbox.EnvActorMissing, "count")
	before := missing(t)
	store, err := publish(context.Background(), &notificationv1.NotificationEnvelope{})
	require.NoError(t, err)
	assert.Len(t, store.Messages, 1)
	assert.InDelta(t, before, missing(t), 0)
}

func TestPublishProto_UsesKeyWhenSet(t *testing.T) {
	store := outbox.NewTestStore()
	require.NoError(t, outbox.NewPublisher(store, "t").PublishProto(actortest.Context(t), nil, outbox.PublishProtoOptions{
		AggregateType: "user", AggregateID: "u1", Key: "one-stream", Message: &usersv1.UserUpdated{},
	}))
	assert.Equal(t, "one-stream", store.Messages[0].Key)
	assert.Equal(t, "u1", store.Messages[0].AggregateID)
	assert.Equal(t, "u1", store.Messages[0].Headers["aggregate_id"])
}

func TestPublishProto_ARetriedTransactionPublishesTheSameMessageAgain(t *testing.T) {
	msg := &usersv1.UserUpdated{UserId: "u1"}
	for range 2 {
		_, err := publish(actortest.Context(t), msg)
		require.NoError(t, err)
	}
	assert.Nil(t, msg.GetActor())
}
