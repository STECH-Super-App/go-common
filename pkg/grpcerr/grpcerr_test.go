package grpcerr_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/protoadapt"

	commonErrors "github.com/STECH-Super-App/go-common/pkg/errors"
	"github.com/STECH-Super-App/go-common/pkg/grpcerr"
	"github.com/STECH-Super-App/go-common/pkg/input"
)

const domain = "order-service"

func TestCode(t *testing.T) {
	for httpStatus, want := range map[int]codes.Code{
		400: codes.InvalidArgument, 422: codes.InvalidArgument,
		401: codes.Unauthenticated,
		403: codes.PermissionDenied,
		404: codes.NotFound,
		405: codes.Unimplemented, 501: codes.Unimplemented,
		408: codes.DeadlineExceeded, 504: codes.DeadlineExceeded,
		409: codes.Aborted,
		413: codes.ResourceExhausted, 429: codes.ResourceExhausted,
		499: codes.Canceled,
		502: codes.Unavailable, 503: codes.Unavailable,
		402: codes.FailedPrecondition, 410: codes.FailedPrecondition, 423: codes.FailedPrecondition,
		500: codes.Internal, 505: codes.Internal, 200: codes.Internal, 0: codes.Internal,
	} {
		assert.Equal(t, want, grpcerr.Code(httpStatus), "HTTP %d", httpStatus)
	}
}

func notFound() *commonErrors.AppError {
	return commonErrors.New(404).Reason("ORDER_NOT_FOUND").Message("order not found").Build()
}

func TestStatus(t *testing.T) {
	downstream := status.Error(codes.Unavailable, "sale is down")

	for _, tc := range []struct {
		name    string
		err     error
		code    codes.Code
		message string
		reason  string // "" means no ErrorInfo
	}{
		{"app error", notFound(), codes.NotFound, "order not found", "ORDER_NOT_FOUND"},
		{"wrapped app error", fmt.Errorf("load: %w", notFound()), codes.NotFound, "order not found", "ORDER_NOT_FOUND"},
		{
			"app error over a gRPC cause",
			commonErrors.New(503).Reason("ORDER_SALE_UNAVAILABLE").Message("try later").Cause(downstream).Build(),
			codes.Unavailable, "try later", "ORDER_SALE_UNAVAILABLE",
		},
		{"no reason, internal", commonErrors.New(500).Message("boom").Build(), codes.Internal, "boom", "COMMON_INTERNAL"},
		{"no reason, other", commonErrors.New(404).Message("gone").Build(), codes.NotFound, "gone", "COMMON_UNKNOWN"},
		{"a status", downstream, codes.Unavailable, "sale is down", ""},
		{"a wrapped status loses the wrapper's text", fmt.Errorf("dial 10.0.0.7: %w", downstream), codes.Unavailable, "sale is down", ""},
		{"canceled", fmt.Errorf("query: %w", context.Canceled), codes.Canceled, "context canceled", ""},
		{"deadline", fmt.Errorf("query: %w", context.DeadlineExceeded), codes.DeadlineExceeded, "context deadline exceeded", ""},
		{"anything else", errors.New("pq: password is hunter2"), codes.Internal, "internal server error", "COMMON_INTERNAL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := grpcerr.Status(domain, tc.err)

			st, ok := status.FromError(got)
			require.True(t, ok)
			assert.Equal(t, tc.code, st.Code())
			assert.Equal(t, tc.message, st.Message())
			assert.ErrorIs(t, got, tc.err, "the server keeps the original to log it")

			refusal, stated := grpcerr.From(got)
			assert.Equal(t, tc.reason != "", stated)
			if stated {
				assert.Equal(t, tc.reason, refusal.Reason)
				assert.Equal(t, domain, refusal.Domain)
			}
		})
	}
}

func TestStatus_Nil(t *testing.T) {
	assert.NoError(t, grpcerr.Status(domain, nil))
}

func TestStatus_AFieldRefusalNamesItsReason(t *testing.T) {
	in := input.GRPC(
		commonErrors.FieldError{Field: "name", Reason: "COMMON_REQUIRED"},
		commonErrors.FieldError{Field: "phone", Reason: "COMMON_PHONE_INVALID"},
	)

	got := grpcerr.Status(domain, in)

	want, _ := status.FromError(in)
	st, _ := status.FromError(got)
	assert.Equal(t, want.Code(), st.Code())
	assert.Equal(t, want.Message(), st.Message())
	require.Len(t, st.Details(), 2)
	assert.Equal(t, want.Details()[0].(*errdetails.BadRequest).String(), st.Details()[0].(*errdetails.BadRequest).String())

	refusal, ok := grpcerr.From(got)
	require.True(t, ok)
	assert.Equal(t, "COMMON_REQUIRED", refusal.Reason, "the first field's")
	assert.Equal(t, domain, refusal.Domain)
}

func TestStatus_FieldDetailsMatchInputGRPC(t *testing.T) {
	fields := []commonErrors.FieldError{{Field: "name", Reason: "COMMON_REQUIRED"}}
	app := commonErrors.New(422).Reason("ORDER_INVALID").Details(fields).Build()

	st, _ := status.FromError(grpcerr.Status(domain, app))
	want, _ := status.FromError(input.GRPC(fields...))

	require.Len(t, st.Details(), 2)
	require.IsType(t, &errdetails.ErrorInfo{}, st.Details()[0])
	assert.Equal(t, want.Details()[0].(*errdetails.BadRequest).String(), st.Details()[1].(*errdetails.BadRequest).String())
}

type label string

type shown struct{}

func (shown) String() string { return "shown" }

func TestStatus_ParamsBecomeMetadata(t *testing.T) {
	id := uuid.New()
	count := 3
	app := commonErrors.New(409).Reason("ORDER_LIMIT").Params(map[string]any{
		"text":     "a b",
		"named":    label("x"),
		"int":      16,
		"float":    1.5,
		"bool":     true,
		"pointer":  &count,
		"stringer": shown{},
		"uuid":     id,
		"slice":    []string{"a", "b"},
		"map":      map[string]int{"n": 1},
		"struct": struct {
			A int `json:"a"`
		}{2},
		"nil":         nil,
		"nil pointer": (*int)(nil),
		"func":        func() {},
		"unwritable":  []any{make(chan int)},
		"not utf-8":   "\xff",
	}).Build()

	refusal, ok := grpcerr.From(grpcerr.Status(domain, app))

	require.True(t, ok, "one unwritable value must not lose the refusal")
	assert.Equal(t, map[string]string{
		"text": "a b", "named": "x", "int": "16", "float": "1.5", "bool": "true", "pointer": "3",
		"stringer": "shown", "uuid": id.String(),
		"slice": `["a","b"]`, "map": `{"n":1}`, "struct": `{"a":2}`,
	}, refusal.Metadata)
}

func TestStatus_NoParamsNoMetadata(t *testing.T) {
	refusal, ok := grpcerr.From(grpcerr.Status(domain, notFound()))

	require.True(t, ok)
	assert.Nil(t, refusal.Metadata)
}

func withDetails(t *testing.T, details ...protoadapt.MessageV1) error {
	t.Helper()
	st, err := status.New(codes.NotFound, "gone").WithDetails(details...)
	require.NoError(t, err)
	return st.Err()
}

func TestFrom(t *testing.T) {
	stated := withDetails(t,
		&errdetails.BadRequest{},
		&errdetails.ErrorInfo{Reason: " "},
		&errdetails.ErrorInfo{Reason: "ORDER_NOT_FOUND", Domain: domain, Metadata: map[string]string{"id": "1"}},
	)

	t.Run("reads a wrapped refusal, without the wrapper's text", func(t *testing.T) {
		refusal, ok := grpcerr.From(fmt.Errorf("get order: %w", stated))

		require.True(t, ok)
		assert.Equal(t, grpcerr.Refusal{
			Code: codes.NotFound, Reason: "ORDER_NOT_FOUND", Domain: domain,
			Message: "gone", Metadata: map[string]string{"id": "1"},
		}, refusal)
	})

	for name, err := range map[string]error{
		"nil":            nil,
		"plain error":    errors.New("boom"),
		"context":        context.DeadlineExceeded,
		"bare status":    status.Error(codes.Unavailable, "connection refused"),
		"blank reason":   withDetails(t, &errdetails.ErrorInfo{Reason: "  "}),
		"another detail": withDetails(t, &errdetails.RetryInfo{}),
	} {
		t.Run(name+" is not a refusal", func(t *testing.T) {
			_, ok := grpcerr.From(err)
			assert.False(t, ok)
		})
	}
}

func TestUnaryServerInterceptor(t *testing.T) {
	intercept := grpcerr.UnaryServerInterceptor(domain)

	resp, err := intercept(context.Background(), nil, nil, func(context.Context, any) (any, error) {
		return "ok", nil
	})
	assert.Equal(t, "ok", resp)
	assert.NoError(t, err)

	_, err = intercept(context.Background(), nil, nil, func(context.Context, any) (any, error) {
		return nil, notFound()
	})
	assert.Equal(t, codes.NotFound, status.Code(err))
}

func TestUnaryServerInterceptor_AnAbandonedCallIsNoFault(t *testing.T) {
	// What a repository makes of a query that ended with an error.
	fault := func(cause error) error {
		return commonErrors.New(500).Reason("ORDER_INTERNAL").Message("english").Cause(fmt.Errorf("count deals: %w", cause)).Build()
	}
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	late, cancelLate := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelLate()

	for _, tc := range []struct {
		name string
		ctx  context.Context
		err  error
		code codes.Code
	}{
		{"the caller has gone", gone, fault(context.Canceled), codes.Canceled},
		{"the caller's deadline has passed", late, fault(context.DeadlineExceeded), codes.DeadlineExceeded},
		{"a timeout of the service's own", context.Background(), fault(context.DeadlineExceeded), codes.Internal},
		{"another fault while the caller leaves", gone, fault(errors.New("disk full")), codes.Internal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := grpcerr.UnaryServerInterceptor(domain)(tc.ctx, nil, nil, func(context.Context, any) (any, error) {
				return nil, tc.err
			})

			assert.Equal(t, tc.code, status.Code(err))
			assert.ErrorIs(t, err, tc.err, "the server keeps the original to log it")
		})
	}
}
