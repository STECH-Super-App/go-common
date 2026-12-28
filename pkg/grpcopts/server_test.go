package grpcopts_test

import (
	"context"
	"errors"
	"net"
	"testing"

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

// serve runs a server with ServerChain and returns a client of it.
func serve(t *testing.T, log *zap.Logger, handle handlerFunc, extra ...grpc.ServerOption) healthpb.HealthClient {
	t.Helper()
	listener := bufconn.Listen(1 << 20)
	srv := grpc.NewServer(append([]grpc.ServerOption{grpcopts.ServerChain("order-service", log)}, extra...)...)
	healthpb.RegisterHealthServer(srv, healthStub{handle: handle})
	go func() { _ = srv.Serve(listener) }()
	t.Cleanup(srv.Stop)

	conn, err := grpcopts.NewClient("passthrough:///bufnet",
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

func appError(code int, reason string) *commonErrors.AppError {
	return commonErrors.New(code).Reason(reason).Message("english").Build()
}

func TestServerChain_WhatTheCallerReadsAndWhatTheServerLogs(t *testing.T) {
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
		{"expected refusal", appError(404, "ORDER_NOT_FOUND"), codes.NotFound, "ORDER_NOT_FOUND", zapcore.WarnLevel, ""},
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
			if tc.cause != "" && tc.name != "unknown status" { // a handler's own status crosses as written
				assert.NotContains(t, err.Error(), tc.cause)
			}
		})
	}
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

func TestServerChain_APanicIsAnInternalAnswer(t *testing.T) {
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

func TestServerChain_TheHandlerGetsTheRequestContext(t *testing.T) {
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

// An interceptor a service adds after ServerChain runs inside it.
func TestServerChain_CoversLaterInterceptors(t *testing.T) {
	refuse := func(context.Context, any, *grpc.UnaryServerInfo, grpc.UnaryHandler) (any, error) {
		return nil, appError(401, "ORDER_AUTH")
	}
	client := serve(t, nil, func(context.Context) error { return nil }, grpc.ChainUnaryInterceptor(refuse))

	refusal, ok := grpcerr.From(call(context.Background(), client))

	require.True(t, ok)
	assert.Equal(t, codes.Unauthenticated, refusal.Code)
	assert.Equal(t, "ORDER_AUTH", refusal.Reason)
}
