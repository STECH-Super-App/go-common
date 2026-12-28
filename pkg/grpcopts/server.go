package grpcopts

import (
	"context"
	"errors"
	"net/http"
	"runtime/debug"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/STECH-Super-App/go-common/pkg/actor"
	commonErrors "github.com/STECH-Super-App/go-common/pkg/errors"
	"github.com/STECH-Super-App/go-common/pkg/grpcerr"
	"github.com/STECH-Super-App/go-common/pkg/logger"
	"github.com/STECH-Super-App/go-common/pkg/middleware"
	"github.com/STECH-Super-App/go-common/pkg/requestid"
)

// ServerChain is the house interceptor chain of a gRPC server, in this order:
// metrics, request id, actor, logging, panic recovery, error mapping. domain
// names the service in every typed refusal; a nil log logs nothing.
//
//	srv := grpc.NewServer(grpcopts.ServerChain("order-service", log))
//
// A service's own interceptors go in a later grpc.ChainUnaryInterceptor: they
// then run inside the chain, so their errors are mapped and their panics caught.
//
// Unary only: no service that uses this serves a stream.
func ServerChain(domain string, log *zap.Logger) grpc.ServerOption {
	if log == nil {
		log = zap.NewNop()
	}
	return grpc.ChainUnaryInterceptor(
		middleware.MetricsUnaryServerInterceptor(),
		requestid.UnaryServerInterceptor(),
		actor.UnaryServerInterceptor(),
		logFailures(log),
		recoverPanics(domain),
		grpcerr.UnaryServerInterceptor(domain),
	)
}

// logFailures puts the request's logger on the context and logs every call that
// was not answered OK, with its Reason: a fault as Error, a refusal as Warn, as
// response.JSONError does for HTTP.
//
// It runs outside the error mapping, so it sees the answer's code; the mapped
// error still wraps the handler's own, which is what gets logged.
func logFailures(log *zap.Logger) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		fields := []zap.Field{zap.String("grpc_method", info.FullMethod)}
		if id := requestid.FromContext(ctx); id != "" {
			fields = append(fields, zap.String("request_id", id))
		}
		requestLog := log.With(fields...)

		resp, err := handler(logger.IntoContext(ctx, requestLog), req)

		if err == nil {
			return resp, nil
		}
		code := status.Code(err)
		level := zapcore.WarnLevel
		if code == codes.Internal || code == codes.Unknown {
			level = zapcore.ErrorLevel
		}
		cause := errors.Unwrap(err)
		if cause == nil {
			cause = err
		}
		refusal, _ := grpcerr.From(err)
		requestLog.Log(level, "grpc request failed",
			zap.Stringer("grpc_code", code), zap.String("reason", refusal.Reason), zap.Error(cause))
		return resp, err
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
