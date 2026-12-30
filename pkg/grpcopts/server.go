package grpcopts

import (
	"context"
	"errors"
	"net/http"
	"runtime/debug"
	"strings"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/STECH-Super-App/go-common/pkg/actor"
	commonErrors "github.com/STECH-Super-App/go-common/pkg/errors"
	"github.com/STECH-Super-App/go-common/pkg/grpcerr"
	"github.com/STECH-Super-App/go-common/pkg/logger"
	"github.com/STECH-Super-App/go-common/pkg/metrics"
	"github.com/STECH-Super-App/go-common/pkg/middleware"
	"github.com/STECH-Super-App/go-common/pkg/requestid"
)

// NewServer is the fleet's one gRPC server constructor: grpc.NewServer with the
// house interceptors, then the service's own options. Around every call, a stream
// too, in this order: who acts, the count of callers (metrics.GRPCServerCalls),
// metrics, request id, logging, panic recovery, error mapping. domain names the
// service in every typed refusal; a nil log logs nothing.
//
//	srv := grpcopts.NewServer("order-service", log, grpc.StatsHandler(otelgrpc.NewServerHandler()))
//
// A service's own interceptors go in as grpc.ChainUnaryInterceptor: they then run
// inside the house ones, so their errors are mapped and their panics caught.
//
// lintguards.GRPCServers bans a bare grpc.NewServer, so no service can forget to
// read who calls it.
func NewServer(domain string, log *zap.Logger, opts ...grpc.ServerOption) *grpc.Server {
	if log == nil {
		log = zap.NewNop()
	}
	house := []grpc.UnaryServerInterceptor{
		actor.UnaryServerInterceptor(),
		countCaller,
		middleware.MetricsUnaryServerInterceptor(),
		requestid.UnaryServerInterceptor(),
		logFailures(log),
		recoverPanics(domain),
		grpcerr.UnaryServerInterceptor(domain),
	}
	houseStream := make([]grpc.StreamServerInterceptor, len(house))
	for i, interceptor := range house {
		houseStream[i] = aroundStream(interceptor)
	}
	return grpc.NewServer(append([]grpc.ServerOption{
		grpc.ChainUnaryInterceptor(house...), grpc.ChainStreamInterceptor(houseStream...),
	}, opts...)...)
}

// aroundStream runs a unary server interceptor around a whole stream. The house
// ones fit: they read the context, the method and the error, never a message.
func aroundStream(interceptor grpc.UnaryServerInterceptor) grpc.StreamServerInterceptor {
	return func(srv any, stream grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		_, err := interceptor(stream.Context(), nil, &grpc.UnaryServerInfo{Server: srv, FullMethod: info.FullMethod},
			func(ctx context.Context, _ any) (any, error) {
				return nil, handler(srv, streamWithContext{ServerStream: stream, ctx: ctx})
			})
		return err
	}
}

// streamWithContext hands a stream's handler the context the interceptors built.
type streamWithContext struct {
	grpc.ServerStream
	ctx context.Context
}

func (s streamWithContext) Context() context.Context { return s.ctx }

// countCaller counts the call by the calling service and by who acts.
func countCaller(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	metrics.GRPCServerCalls.WithLabelValues(append(splitMethod(info.FullMethod), callerName(ctx), actorKind(ctx))...).Inc()
	return handler(ctx, req)
}

func callerName(ctx context.Context) string {
	if name := actor.CallerService(ctx); name != "" {
		return name
	}
	return "unknown"
}

// actorKind is who acts in one word: person, agent, system, visitor or missing.
func actorKind(ctx context.Context) string {
	if a, ok := actor.From(ctx); ok {
		return strings.ToLower(strings.TrimPrefix(string(a.Kind()), "ACTOR_KIND_"))
	}
	if actor.IsVisitor(ctx) {
		return "visitor"
	}
	return "missing"
}

// callerFields names the calling service and who acts, for the request's logger.
// The service is «caller_service», because «caller» is zap's own name for the line
// of code that wrote the entry.
func callerFields(ctx context.Context) []zap.Field {
	a, _ := actor.From(ctx)
	fields := []zap.Field{zap.String("caller_service", callerName(ctx)), zap.String("actor_kind", actorKind(ctx))}
	for _, id := range [...]struct{ name, value string }{
		{"actor_user_id", a.UserID()}, {"actor_agent_id", a.AgentID()}, {"actor_job", a.Job()},
	} {
		if id.value != "" {
			fields = append(fields, zap.String(id.name, id.value))
		}
	}
	return fields
}

// logFailures puts the request's logger on the context and logs every call that
// was not answered OK, with its Reason and at failureLevel.
//
// It runs outside the error mapping, so it sees the answer's code; the mapped
// error still wraps the handler's own, which is what gets logged.
func logFailures(log *zap.Logger) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		fields := append(callerFields(ctx), zap.String("grpc_method", info.FullMethod))
		if id := requestid.FromContext(ctx); id != "" {
			fields = append(fields, zap.String("request_id", id))
		}
		requestLog := log.With(fields...)

		resp, err := handler(logger.IntoContext(ctx, requestLog), req)

		if err == nil {
			return resp, nil
		}
		code, gaveUp := status.Code(err), ctx.Err()
		cause := errors.Unwrap(err)
		if cause == nil {
			cause = err
		}
		refusal, _ := grpcerr.From(err)
		requestLog.Log(failureLevel(code, gaveUp), "grpc request failed",
			zap.Stringer("grpc_code", code), zap.String("reason", refusal.Reason), zap.Error(cause),
			zap.NamedError("caller_gave_up", gaveUp))
		return resp, err
	}
}

// failureLevel is a fault as Error and a refusal as Warn, as response.JSONError
// does for HTTP. NotFound is Info: between services it is mostly the plain answer
// to «do you have this?» (a free slot, a new phone number), and as a Warn it would
// bury the refusals that matter. A fault after the caller cancelled or ran out of
// time is a Warn: mostly it is our own query, cut short by that.
func failureLevel(code codes.Code, gaveUp error) zapcore.Level {
	switch {
	case code == codes.NotFound:
		return zapcore.InfoLevel
	case gaveUp == nil && (code == codes.Internal || code == codes.Unknown):
		return zapcore.ErrorLevel
	default:
		return zapcore.WarnLevel
	}
}

// recoverPanics turns a handler panic into Internal / COMMON_INTERNAL: grpc-go
// does not recover, so one panic would end the process. The panic value is
// logged with its stack and never sent to the caller.
func recoverPanics(domain string) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (resp any, err error) {
		defer func() {
			r := recover()
			if r == nil {
				return
			}
			logger.FromContext(ctx).Error("panic recovered",
				zap.Any("panic", r),
				zap.ByteString("stack", debug.Stack()),
			)
			resp, err = nil, grpcerr.Status(domain, commonErrors.New(http.StatusInternalServerError).
				Reason("COMMON_INTERNAL").
				Message("internal server error").
				Build())
		}()
		return handler(ctx, req)
	}
}
