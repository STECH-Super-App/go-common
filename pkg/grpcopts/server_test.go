package grpcopts_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/STECH-Super-App/go-common/pkg/actor"
	commonErrors "github.com/STECH-Super-App/go-common/pkg/errors"
	"github.com/STECH-Super-App/go-common/pkg/grpcerr"
	"github.com/STECH-Super-App/go-common/pkg/grpcopts"
	"github.com/STECH-Super-App/go-common/pkg/logger"
	"github.com/STECH-Super-App/go-common/pkg/metrics"
	"github.com/STECH-Super-App/go-common/pkg/requestid"
)

// handlerFunc serves the health Check RPC, so a test needs no proto of its own.
type handlerFunc func(ctx context.Context) error

type healthStub struct {
	healthpb.UnimplementedHealthServer
	handle handlerFunc
}

func (s healthStub) Check(ctx context.Context, _ *healthpb.HealthCheckRequest) (*healthpb.HealthCheckResponse, error) {
	if err := s.handle(ctx); err != nil {
		return nil, err
	}
	return &healthpb.HealthCheckResponse{}, nil
}

// Watch is the same handler behind a method that streams its answer.
func (s healthStub) Watch(_ *healthpb.HealthCheckRequest, stream grpc.ServerStreamingServer[healthpb.HealthCheckResponse]) error {
	if err := s.handle(stream.Context()); err != nil {
		return err
	}
	return stream.Send(&healthpb.HealthCheckResponse{})
}

type newClient func(target string, opts ...grpc.DialOption) (*grpc.ClientConn, error)

// serve runs a server built by NewServer and returns a client of it.
func serve(t *testing.T, log *zap.Logger, handle handlerFunc, extra ...grpc.ServerOption) healthpb.HealthClient {
	t.Helper()
	return serveTo(t, grpcopts.NewClient, log, handle, extra...)
}

func serveTo(t *testing.T, dial newClient, log *zap.Logger, handle handlerFunc, extra ...grpc.ServerOption) healthpb.HealthClient {
	t.Helper()
	listener := bufconn.Listen(1 << 20)
	srv := grpcopts.NewServer("order-service", log, extra...)
	healthpb.RegisterHealthServer(srv, healthStub{handle: handle})
	go func() { _ = srv.Serve(listener) }()
	t.Cleanup(srv.Stop)

	conn, err := dial("passthrough:///bufnet",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return healthpb.NewHealthClient(conn)
}

func call(ctx context.Context, client healthpb.HealthClient) error {
	_, err := client.Check(ctx, &healthpb.HealthCheckRequest{})
	return err
}

func callStream(ctx context.Context, client healthpb.HealthClient) error {
	stream, err := client.Watch(ctx, &healthpb.HealthCheckRequest{})
	if err != nil {
		return err
	}
	_, err = stream.Recv()
	return err
}

func appError(code int, reason string) *commonErrors.AppError {
	return commonErrors.New(code).Reason(reason).Message("english").Build()
}

func TestNewServer_WhatTheCallerReadsAndWhatTheServerLogs(t *testing.T) {
	const noLog = zapcore.InvalidLevel

	for _, tc := range []struct {
		name   string
		err    error
		code   codes.Code
		reason string // "" means no refusal
		level  zapcore.Level
		cause  string // text the server log must hold and the caller must not see
	}{
		{"success", nil, codes.OK, "", noLog, ""},
		{"not found", appError(404, "ORDER_NOT_FOUND"), codes.NotFound, "ORDER_NOT_FOUND", zapcore.InfoLevel, ""},
		{"expected refusal", appError(409, "ORDER_STATE_CONFLICT"), codes.Aborted, "ORDER_STATE_CONFLICT", zapcore.WarnLevel, ""},
		{
			"internal", commonErrors.New(500).Reason("ORDER_INTERNAL").Message("english").Cause(errors.New("disk full")).Build(),
			codes.Internal, "ORDER_INTERNAL", zapcore.ErrorLevel, "disk full",
		},
		{
			"unavailable", commonErrors.New(503).Reason("ORDER_SALE_UNAVAILABLE").Message("english").Cause(errors.New("dial tcp")).Build(),
			codes.Unavailable, "ORDER_SALE_UNAVAILABLE", zapcore.WarnLevel, "dial tcp",
		},
		{"raw error", errors.New("secret detail"), codes.Internal, "COMMON_INTERNAL", zapcore.ErrorLevel, "secret detail"},
		{"unknown status", status.Error(codes.Unknown, "odd"), codes.Unknown, "", zapcore.ErrorLevel, "odd"},
		{"hand-built status", status.Error(codes.InvalidArgument, "bad"), codes.InvalidArgument, "", zapcore.WarnLevel, ""},
		{"canceled", context.Canceled, codes.Canceled, "", zapcore.WarnLevel, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			core, logs := observer.New(zapcore.DebugLevel)
			client := serve(t, zap.New(core), func(context.Context) error { return tc.err })
			ctx := metadata.AppendToOutgoingContext(context.Background(), requestid.MetadataKey, "req-1")

			err := call(ctx, client)

			assert.Equal(t, tc.code, status.Code(err))
			refusal, ok := grpcerr.From(err)
			assert.Equal(t, tc.reason != "", ok)
			assert.Equal(t, tc.reason, refusal.Reason)

			if tc.level == noLog {
				assert.Zero(t, logs.Len())
				return
			}
			require.Equal(t, 1, logs.Len())
			entry := logs.All()[0]
			assert.Equal(t, tc.level, entry.Level)
			fields := entry.ContextMap()
			assert.Equal(t, healthpb.Health_Check_FullMethodName, fields["grpc_method"])
			assert.Equal(t, "req-1", fields["request_id"])
			assert.Equal(t, tc.reason, fields["reason"])
			assert.Contains(t, fields["error"], tc.cause)
			assert.Equal(t, tc.code.String(), fields["grpc_code"])
			assert.NotContains(t, fields, "caller_gave_up")
			if tc.cause != "" && tc.name != "unknown status" { // a handler's own status crosses as written
				assert.NotContains(t, err.Error(), tc.cause)
			}
		})
	}
}

// Many servers answer Internal when the caller left and their query was cut short.
func TestNewServer_ACallerThatGaveUpIsNoErrorOfOurs(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	client := serve(t, zap.New(core), func(ctx context.Context) error {
		<-ctx.Done()
		return status.Error(codes.Internal, "internal error")
	})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	require.Equal(t, codes.DeadlineExceeded, status.Code(call(ctx, client)))

	require.Eventually(t, func() bool { return logs.Len() == 1 }, 5*time.Second, 5*time.Millisecond)
	entry := logs.All()[0]
	assert.Equal(t, zapcore.WarnLevel, entry.Level)
	assert.Contains(t, entry.ContextMap()["caller_gave_up"], "context")
}

func handledWith(t *testing.T, code codes.Code) uint64 {
	t.Helper()
	families, err := metrics.Registry.Gather()
	require.NoError(t, err)
	var count uint64
	for _, family := range families {
		if family.GetName() != "grpc_server_handling_seconds" {
			continue
		}
		for _, m := range family.GetMetric() {
			if hasLabel(m, "grpc_code", code.String()) && hasLabel(m, "grpc_method", "Check") {
				count += m.GetHistogram().GetSampleCount()
			}
		}
	}
	return count
}

func hasLabel(m *dto.Metric, name, value string) bool {
	for _, label := range m.GetLabel() {
		if label.GetName() == name {
			return label.GetValue() == value
		}
	}
	return false
}

func TestNewServer_APanicIsAnInternalAnswer(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	client := serve(t, zap.New(core), func(context.Context) error { panic("secret value") })
	before := handledWith(t, codes.Internal)

	for range 2 { // the server is still up for the second call
		err := call(context.Background(), client)

		assert.Equal(t, codes.Internal, status.Code(err))
		assert.NotContains(t, err.Error(), "secret value")
		refusal, ok := grpcerr.From(err)
		require.True(t, ok)
		assert.Equal(t, "COMMON_INTERNAL", refusal.Reason)
		assert.Equal(t, "order-service", refusal.Domain)
	}

	assert.Equal(t, before+2, handledWith(t, codes.Internal), "metrics sit outside the recovery")
	panics := logs.FilterMessage("panic recovered").All()
	require.Len(t, panics, 2)
	fields := panics[0].ContextMap()
	assert.Equal(t, "secret value", fields["panic"])
	assert.Equal(t, healthpb.Health_Check_FullMethodName, fields["grpc_method"])
	assert.Contains(t, fields["stack"], "server_test.go")
}

func TestNewServer_TheHandlerGetsTheRequestContext(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	userID := "7d444840-9dc0-41d1-b245-5ffdce74fad2"
	sent, err := actor.Person(userID)
	require.NoError(t, err)

	var got actor.Actor
	var requestID string
	client := serve(t, zap.New(core), func(ctx context.Context) error {
		got, _ = actor.From(ctx)
		requestID = requestid.FromContext(ctx)
		logger.FromContext(ctx).Info("handled")
		return nil
	})
	// NewClient sends both along from the calling context.
	ctx := requestid.IntoContext(actor.With(context.Background(), sent), "req-2")

	require.NoError(t, call(ctx, client))

	assert.Equal(t, sent, got)
	assert.Equal(t, "req-2", requestID)
	require.Equal(t, 1, logs.Len())
	assert.Equal(t, "req-2", logs.All()[0].ContextMap()["request_id"])
	assert.Equal(t, healthpb.Health_Check_FullMethodName, logs.All()[0].ContextMap()["grpc_method"])
}

// A service's own interceptor runs inside the house ones.
func TestNewServer_CoversTheServicesOwnInterceptors(t *testing.T) {
	refuse := func(context.Context, any, *grpc.UnaryServerInfo, grpc.UnaryHandler) (any, error) {
		return nil, appError(401, "ORDER_AUTH")
	}
	client := serve(t, nil, func(context.Context) error { return nil }, grpc.ChainUnaryInterceptor(refuse))

	refusal, ok := grpcerr.From(call(context.Background(), client))

	require.True(t, ok)
	assert.Equal(t, codes.Unauthenticated, refusal.Code)
	assert.Equal(t, "ORDER_AUTH", refusal.Reason)
}

const (
	personID = "7d444840-9dc0-41d1-b245-5ffdce74fad2"
	agentID  = "22222222-2222-4222-8222-222222222222"
)

func callsReceived(method, caller, kind string) float64 {
	return testutil.ToFloat64(metrics.GRPCServerCalls.WithLabelValues("grpc.health.v1.Health", method, caller, kind))
}

func TestNewServer_SaysWhoCalled(t *testing.T) {
	person, err := actor.Person(personID)
	require.NoError(t, err)
	agent, err := actor.Agent(agentID, personID)
	require.NoError(t, err)
	background := context.Background()

	for _, tc := range []struct {
		kind string
		ctx  context.Context
		ids  map[string]any // the log fields beside caller_service and actor_kind
	}{
		{"person", actor.With(background, person), map[string]any{"actor_user_id": personID}},
		{"agent", actor.With(background, agent), map[string]any{"actor_user_id": personID, "actor_agent_id": agentID}},
		{"system", actor.With(background, actor.System("a.b")), map[string]any{"actor_job": "a.b"}},
		{"visitor", actor.WithVisitor(background), map[string]any{}},
		{"missing", background, map[string]any{}},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			core, logs := observer.New(zapcore.DebugLevel)
			client := serve(t, zap.New(core), func(context.Context) error { return appError(404, "ORDER_NOT_FOUND") })
			before := callsReceived("Check", "go-common", tc.kind)

			require.Error(t, call(tc.ctx, client))

			assert.Equal(t, before+1, callsReceived("Check", "go-common", tc.kind))
			require.Equal(t, 1, logs.Len())
			fields := logs.All()[0].ContextMap()
			assert.Equal(t, "go-common", fields["caller_service"])
			assert.Equal(t, tc.kind, fields["actor_kind"])
			ids := map[string]any{}
			for name, value := range fields {
				if name != "actor_kind" && strings.HasPrefix(name, "actor_") {
					ids[name] = value
				}
			}
			assert.Equal(t, tc.ids, ids)
		})
	}
}

// zap writes names of its own («caller» is the line of code). A name that stands
// twice makes a line that Loki reads by the first and jq by the last.
func TestNewServer_NoNameStandsTwiceInALogLine(t *testing.T) {
	var out bytes.Buffer
	encoder := zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig())
	log := zap.New(zapcore.NewCore(encoder, zapcore.AddSync(&out), zapcore.DebugLevel), zap.AddCaller()).
		With(zap.String("service", "go-common"))
	client := serve(t, log, func(context.Context) error { return appError(404, "ORDER_NOT_FOUND") })

	require.Error(t, call(actor.With(context.Background(), actor.System("a.b")), client))

	line := json.NewDecoder(&out)
	_, err := line.Token() // the opening brace
	require.NoError(t, err)
	seen := map[any]bool{}
	for line.More() {
		name, err := line.Token()
		require.NoError(t, err)
		assert.False(t, seen[name], "%v stands twice", name)
		seen[name] = true
		var value json.RawMessage
		require.NoError(t, line.Decode(&value))
	}
	assert.True(t, seen["caller_service"])
}

// A program that does not use NewClient, like Centrifugo, says nothing.
func TestNewServer_AForeignClientIsUnknown(t *testing.T) {
	client := serveTo(t, grpc.NewClient, nil, func(context.Context) error { return nil })
	before := callsReceived("Check", "unknown", "missing")

	require.NoError(t, call(context.Background(), client))

	assert.Equal(t, before+1, callsReceived("Check", "unknown", "missing"))
}

func TestNewServer_AStreamIsServedLikeACall(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	job := actor.System("a.b")
	var got actor.Actor
	var requestID string
	answer := error(nil)
	client := serve(t, zap.New(core), func(ctx context.Context) error {
		got, _ = actor.From(ctx)
		requestID = requestid.FromContext(ctx)
		if answer == nil {
			return nil
		}
		if answer.Error() == "panic" {
			panic("secret value")
		}
		return answer
	})
	ctx := requestid.IntoContext(actor.With(context.Background(), job), "req-3")
	before := callsReceived("Watch", "go-common", "system")

	require.NoError(t, callStream(ctx, client))
	assert.Equal(t, job, got)
	assert.Equal(t, "req-3", requestID)
	assert.Zero(t, logs.Len())

	answer = appError(404, "ORDER_NOT_FOUND")
	refusal, ok := grpcerr.From(callStream(ctx, client))
	require.True(t, ok)
	assert.Equal(t, "ORDER_NOT_FOUND", refusal.Reason)
	require.Equal(t, 1, logs.Len())
	assert.Equal(t, "a.b", logs.All()[0].ContextMap()["actor_job"])

	answer = errors.New("panic")
	refusal, ok = grpcerr.From(callStream(ctx, client))
	require.True(t, ok)
	assert.Equal(t, "COMMON_INTERNAL", refusal.Reason)

	assert.Equal(t, before+3, callsReceived("Watch", "go-common", "system"))
}

func TestNewClient_ACallThatDoesNotSayWhoActs(t *testing.T) {
	missing := func(method string) float64 {
		return testutil.ToFloat64(metrics.GRPCClientActorMissing.WithLabelValues("grpc.health.v1.Health", method))
	}
	for _, tc := range []struct {
		mode string
		sent bool
	}{{"", true}, {"count", true}, {"refuse", false}} {
		for method, send := range map[string]func(context.Context, healthpb.HealthClient) error{"Check": call, "Watch": callStream} {
			t.Run(tc.mode+" "+method, func(t *testing.T) {
				t.Setenv(grpcopts.EnvClientActorMissing, tc.mode)
				reached := false
				client := serve(t, nil, func(context.Context) error { reached = true; return nil })
				before := missing(method)

				err := send(context.Background(), client)

				assert.Equal(t, before+1, missing(method), "counted in every mode")
				assert.Equal(t, tc.sent, reached)
				if tc.sent {
					require.NoError(t, err)
				} else {
					var app *commonErrors.AppError
					require.ErrorAs(t, err, &app)
					assert.Equal(t, grpcopts.ReasonActorMissing, app.Reason)
					assert.Contains(t, app.Message, "/grpc.health.v1.Health/"+method)
				}

				require.NoError(t, send(actor.WithVisitor(context.Background()), client))
				require.NoError(t, send(actor.With(context.Background(), actor.System("a.b")), client))
				assert.Equal(t, before+1, missing(method), "a visitor and a job say who acts")
			})
		}
	}
}

func TestNewClient_PanicsOnAnUnknownMode(t *testing.T) {
	t.Setenv(grpcopts.EnvClientActorMissing, "refsue")
	assert.PanicsWithValue(t, `grpcopts: GRPC_CLIENT_ACTOR_MISSING must be "count" or "refuse", got "refsue"`, func() {
		_, _ = grpcopts.NewClient("passthrough:///svc", grpc.WithTransportCredentials(insecure.NewCredentials()))
	})
}
