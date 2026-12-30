package actor_test

import (
	"context"
	"net/http"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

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
	for _, job := range []string{"", "sweep", "Order.Sweep", "a.b.c", "order-service." + strings.Repeat("a", 101)} {
		assert.Panics(t, func() { actor.System(job) }, job)
	}
}

func TestParse_RefusesAnEndlessJobName(t *testing.T) {
	longest := "order-service." + strings.Repeat("a", 100)
	got, err := actor.Parse(actor.KindSystem, "", "", longest)
	require.NoError(t, err)
	assert.Equal(t, longest, got.Job())

	_, err = actor.Parse(actor.KindSystem, "", "", longest+"a")
	assertInvalid(t, err)
}

// Services without any proto build on these packages; gen-go-lib is private, so
// needing it would break their lint and image builds.
func TestPackagesEveryServiceUses_DoNotNeedGenGoLib(t *testing.T) {
	const module = "github.com/STECH-Super-App/go-common/pkg/"
	args := []string{"list", "-deps"}
	for _, pkg := range []string{"actor", "trustedheaders", "middleware", "httpserver", "grpcopts"} {
		args = append(args, module+pkg)
	}
	deps, err := exec.Command("go", args...).Output()
	require.NoError(t, err)
	assert.Contains(t, string(deps), module+"actor\n")
	assert.NotContains(t, string(deps), "STECH-Super-App/gen-go-lib")
}

func TestFrom_EmptyContextAndZeroValue(t *testing.T) {
	_, ok := actor.From(context.Background())
	assert.False(t, ok)
	_, ok = actor.From(actor.With(context.Background(), actor.Actor{}))
	assert.False(t, ok)
}

func TestVisitor_IsNoActor(t *testing.T) {
	ctx := actor.WithVisitor(context.Background())
	_, ok := actor.From(ctx)
	assert.False(t, ok, "an event must not name a visitor")
	assert.True(t, actor.IsVisitor(ctx))
	assert.False(t, actor.IsVisitor(context.Background()))

	ctx = actor.With(ctx, person(t))
	got, ok := actor.From(ctx)
	assert.True(t, ok)
	assert.Equal(t, person(t), got)
	assert.False(t, actor.IsVisitor(ctx))
}

func TestParse_RefusesTheVisitor(t *testing.T) {
	_, err := actor.Parse("ACTOR_KIND_VISITOR", "", "", "")
	assertInvalid(t, err)
}

// overGRPC sends ctx through the client and the server interceptor. It returns
// what went over the wire and the context of the handler.
func overGRPC(ctx context.Context, t *testing.T) (metadata.MD, context.Context) {
	t.Helper()
	var sent metadata.MD
	err := actor.UnaryClientInterceptor()(ctx, "/m", nil, nil, nil,
		func(ctx context.Context, _ string, _, _ any, _ *grpc.ClientConn, _ ...grpc.CallOption) error {
			sent, _ = metadata.FromOutgoingContext(ctx)
			return nil
		})
	require.NoError(t, err)
	return sent, received(t, sent)
}

func received(t *testing.T, md metadata.MD) (handler context.Context) {
	t.Helper()
	_, err := actor.UnaryServerInterceptor()(metadata.NewIncomingContext(context.Background(), md), nil, nil,
		func(ctx context.Context, _ any) (any, error) {
			handler = ctx
			return nil, nil
		})
	require.NoError(t, err)
	require.NotNil(t, handler, "the call is never refused")
	return handler
}

func TestGRPC_CarriesTheActor(t *testing.T) {
	for _, want := range []actor.Actor{person(t), agent(t), actor.System("a.b")} {
		_, handler := overGRPC(actor.With(context.Background(), want), t)
		got, ok := actor.From(handler)
		require.True(t, ok)
		assert.Equal(t, want, got)
	}
}

func TestGRPC_CarriesTheVisitor(t *testing.T) {
	sent, handler := overGRPC(actor.WithVisitor(context.Background()), t)
	assert.Equal(t, []string{"ACTOR_KIND_VISITOR"}, sent.Get("x-actor-kind"))
	assert.Empty(t, sent.Get("x-actor-user-id"))
	assert.True(t, actor.IsVisitor(handler))

	sent, handler = overGRPC(context.Background(), t)
	assert.Empty(t, sent.Get("x-actor-kind"), "nothing stated is not a visitor")
	assert.False(t, actor.IsVisitor(handler))
}

func TestGRPC_OverwritesHandWrittenMetadata(t *testing.T) {
	ctx := metadata.AppendToOutgoingContext(context.Background(),
		"x-actor-job", "evil.job", "x-caller-service", "evil", "x-other", "kept")

	sent, handler := overGRPC(ctx, t)
	_, ok := actor.From(handler)
	assert.False(t, ok)
	assert.Empty(t, sent.Get("x-actor-job"))
	assert.Equal(t, []string{"kept"}, sent.Get("x-other"))
	assert.Equal(t, []string{"go-common"}, sent.Get("x-caller-service"), "the module's own name")
	assert.Equal(t, "go-common", actor.CallerService(handler))

	_, handler = overGRPC(actor.With(ctx, person(t)), t)
	got, ok := actor.From(handler)
	require.True(t, ok)
	assert.Equal(t, person(t), got)
}

func TestCallerService_TakesOneWellFormedName(t *testing.T) {
	const key = actor.MetadataCallerService
	for _, md := range []metadata.MD{
		{},
		metadata.Pairs(key, ""),
		metadata.Pairs(key, "two words"),
		metadata.Pairs(key, strings.Repeat("a", 65)),
		metadata.Pairs(key, "order-service", key, "chat-service"),
	} {
		assert.Empty(t, actor.CallerService(metadata.NewIncomingContext(context.Background(), md)), md)
	}
	assert.Empty(t, actor.CallerService(context.Background()))
}

func TestGRPC_MalformedMetadataMeansNoActor(t *testing.T) {
	for _, md := range []metadata.MD{
		{},
		metadata.Pairs("x-actor-kind", "ACTOR_KIND_PERSON"),
		metadata.Pairs("x-actor-kind", "nonsense", "x-actor-user-id", userID),
		metadata.Pairs("x-actor-kind", "ACTOR_KIND_PERSON", "x-actor-user-id", userID, "x-actor-user-id", agentID),
		metadata.Pairs("x-actor-kind", "ACTOR_KIND_VISITOR", "x-actor-user-id", userID),
	} {
		handler := received(t, md)
		_, ok := actor.From(handler)
		assert.False(t, ok, md)
		assert.False(t, actor.IsVisitor(handler), md)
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
