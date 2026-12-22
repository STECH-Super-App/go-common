package actor_test

import (
	"context"
	"net/http"
	"testing"

	eventsv1 "github.com/STECH-Super-App/gen-go-lib/proto/events/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"

	"github.com/STECH-Super-App/go-common/pkg/actor"
	"github.com/STECH-Super-App/go-common/pkg/errors"
)

const (
	userID  = "11111111-1111-4111-8111-111111111111"
	agentID = "22222222-2222-4222-8222-222222222222"
)

func person(t *testing.T) actor.Actor {
	t.Helper()
	a, err := actor.Person(userID)
	require.NoError(t, err)
	return a
}

func agent(t *testing.T) actor.Actor {
	t.Helper()
	a, err := actor.Agent(agentID, userID)
	require.NoError(t, err)
	return a
}

func assertInvalid(t *testing.T, err error) {
	t.Helper()
	var app *errors.AppError
	require.ErrorAs(t, err, &app)
	assert.Equal(t, actor.ReasonInvalid, app.Reason)
}

func TestPerson_RefusesEmptyAndNilUUID(t *testing.T) {
	for _, id := range []string{"", "x", "00000000-0000-0000-0000-000000000000"} {
		_, err := actor.Person(id)
		assertInvalid(t, err)
	}
}

func TestAgent_NeedsBothIDs(t *testing.T) {
	_, err := actor.Agent("", userID)
	assertInvalid(t, err)
	_, err = actor.Agent(agentID, "")
	assertInvalid(t, err)
}

func TestSystem_PanicsOnBadName(t *testing.T) {
	for _, job := range []string{"", "sweep", "Order.Sweep", "a.b.c"} {
		assert.Panics(t, func() { actor.System(job) }, job)
	}
}

func TestProtoRoundTrip(t *testing.T) {
	for _, want := range []actor.Actor{person(t), agent(t), actor.System("a.b")} {
		got, err := actor.FromProto(want.Proto())
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
	assert.True(t, proto.Equal(&eventsv1.Actor{
		Kind: eventsv1.ActorKind_ACTOR_KIND_AGENT, UserId: userID, AgentId: agentID,
	}, agent(t).Proto()))
}

func TestFromProto_RefusesWhatNoConstructorBuilds(t *testing.T) {
	for _, p := range []*eventsv1.Actor{
		nil, {},
		{UserId: userID},
		{Kind: eventsv1.ActorKind_ACTOR_KIND_PERSON, UserId: userID, AgentId: agentID},
		{Kind: eventsv1.ActorKind_ACTOR_KIND_SYSTEM, Job: "x"},
		{Kind: 99, UserId: userID},
	} {
		_, err := actor.FromProto(p)
		assertInvalid(t, err)
	}
}

func TestFrom_EmptyContextAndZeroValue(t *testing.T) {
	_, ok := actor.From(context.Background())
	assert.False(t, ok)
	_, ok = actor.From(actor.With(context.Background(), actor.Actor{}))
	assert.False(t, ok)
}

// overGRPC sends ctx through the client and the server interceptor.
func overGRPC(ctx context.Context, t *testing.T) (metadata.MD, actor.Actor, bool) {
	t.Helper()
	var sent metadata.MD
	err := actor.UnaryClientInterceptor()(ctx, "/m", nil, nil, nil,
		func(ctx context.Context, _ string, _, _ any, _ *grpc.ClientConn, _ ...grpc.CallOption) error {
			sent, _ = metadata.FromOutgoingContext(ctx)
			return nil
		})
	require.NoError(t, err)
	a, ok := received(t, sent)
	return sent, a, ok
}

func received(t *testing.T, md metadata.MD) (got actor.Actor, ok bool) {
	t.Helper()
	called := false
	_, err := actor.UnaryServerInterceptor()(metadata.NewIncomingContext(context.Background(), md), nil, nil,
		func(ctx context.Context, _ any) (any, error) {
			called = true
			got, ok = actor.From(ctx)
			return nil, nil
		})
	require.NoError(t, err)
	require.True(t, called, "the call is never refused")
	return got, ok
}

func TestGRPC_CarriesTheActor(t *testing.T) {
	for _, want := range []actor.Actor{person(t), agent(t), actor.System("a.b")} {
		_, got, ok := overGRPC(actor.With(context.Background(), want), t)
		require.True(t, ok)
		assert.Equal(t, want, got)
	}
}

func TestGRPC_OverwritesHandWrittenMetadata(t *testing.T) {
	ctx := metadata.AppendToOutgoingContext(context.Background(), "x-actor-job", "evil.job", "x-other", "kept")

	sent, _, ok := overGRPC(ctx, t)
	assert.False(t, ok)
	assert.Empty(t, sent.Get("x-actor-job"))
	assert.Equal(t, []string{"kept"}, sent.Get("x-other"))

	_, got, ok := overGRPC(actor.With(ctx, person(t)), t)
	require.True(t, ok)
	assert.Equal(t, person(t), got)
}

func TestGRPC_MalformedMetadataMeansNoActor(t *testing.T) {
	for _, md := range []metadata.MD{
		{},
		metadata.Pairs("x-actor-kind", "ACTOR_KIND_PERSON"),
		metadata.Pairs("x-actor-kind", "nonsense", "x-actor-user-id", userID),
		metadata.Pairs("x-actor-kind", "ACTOR_KIND_PERSON", "x-actor-user-id", userID, "x-actor-user-id", agentID),
	} {
		_, ok := received(t, md)
		assert.False(t, ok, md)
	}
}

func TestInjectHTTP_WritesOnlyWhatIsSet(t *testing.T) {
	h := http.Header{}
	h.Set(actor.HeaderJob, "evil.job")
	actor.InjectHTTP(actor.With(context.Background(), agent(t)), h)
	assert.Equal(t, http.Header{
		"X-Actor-Kind":     {"ACTOR_KIND_AGENT"},
		"X-Actor-User-Id":  {userID},
		"X-Actor-Agent-Id": {agentID},
	}, h)

	actor.InjectHTTP(context.Background(), h)
	assert.Empty(t, h)
}
