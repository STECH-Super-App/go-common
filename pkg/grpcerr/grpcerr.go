// Package grpcerr carries a typed AppError over gRPC. The server states it as a
// status with an errdetails.ErrorInfo (Status, UnaryServerInterceptor); the
// caller reads it back with From.
//
// Callers decide by the Reason, never by the code: the code only says what kind
// of failure it is, so there are no per-Reason exceptions in the table.
package grpcerr

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"unicode/utf8"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/protoadapt"

	commonErrors "github.com/STECH-Super-App/go-common/pkg/errors"
	"github.com/STECH-Super-App/go-common/pkg/input"
)

const (
	// reasonInternal is the Reason pkg/httpserver answers an unexpected failure with.
	reasonInternal = "COMMON_INTERNAL"
	reasonUnknown  = "COMMON_UNKNOWN"
	// statusClientClosedRequest is nginx's 499; net/http has no name for it.
	statusClientClosedRequest = 499
)

// Code is the one table from the HTTP status an AppError carries to a gRPC code.
func Code(httpStatus int) codes.Code {
	switch httpStatus {
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return codes.InvalidArgument
	case http.StatusUnauthorized:
		return codes.Unauthenticated
	case http.StatusForbidden:
		return codes.PermissionDenied
	case http.StatusNotFound:
		return codes.NotFound
	case http.StatusMethodNotAllowed, http.StatusNotImplemented:
		return codes.Unimplemented
	case http.StatusRequestTimeout, http.StatusGatewayTimeout:
		return codes.DeadlineExceeded
	case http.StatusConflict:
		return codes.Aborted
	case http.StatusRequestEntityTooLarge, http.StatusTooManyRequests:
		return codes.ResourceExhausted
	case statusClientClosedRequest:
		return codes.Canceled
	case http.StatusBadGateway, http.StatusServiceUnavailable:
		return codes.Unavailable
	}
	if httpStatus >= 400 && httpStatus < 500 {
		return codes.FailedPrecondition
	}
	return codes.Internal
}

// Status turns err into a gRPC status error. domain names the answering service
// ("order-service").
//
//   - An AppError anywhere in the chain wins: the table's code, its Message
//     (never its cause), ErrorInfo{Reason, domain, Params} and, with Details, a
//     BadRequest.
//   - A gRPC status (input.GRPC, a hand-built one) passes with its own code,
//     message and details; text wrapped around it is not sent. A field refusal
//     (input.GRPC) also gets an ErrorInfo with the first field's Reason.
//   - A context error is Canceled or DeadlineExceeded.
//   - Anything else is Internal / COMMON_INTERNAL, without the error's text.
//
// The returned error still wraps err, so the server can log the cause
// (errors.Unwrap) while grpc-go sends the status alone.
func Status(domain string, err error) error {
	if err == nil {
		return nil
	}
	return &mapped{status: statusOf(domain, err), cause: err}
}

// UnaryServerInterceptor applies Status to whatever a handler returns.
//
// A call can end before its handler does: the caller gives up or its deadline
// passes. The query under way then fails with the call's context error, and a
// repository reports that as its 500. It is no fault of this service, so the
// answer is Canceled or DeadlineExceeded.
func UnaryServerInterceptor(domain string) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		resp, err := handler(ctx, req)
		if ended := ctx.Err(); ended != nil && errors.Is(err, ended) {
			return resp, &mapped{status: status.FromContextError(ended), cause: err}
		}
		return resp, Status(domain, err)
	}
}

// mapped holds what crosses the wire (status) beside what stays on the server
// (cause).
type mapped struct {
	status *status.Status
	cause  error
}

func (m *mapped) Error() string              { return m.status.Err().Error() }
func (m *mapped) GRPCStatus() *status.Status { return m.status }
func (m *mapped) Unwrap() error              { return m.cause }

// grpcStatus is an error that already is, or wraps, a gRPC status.
type grpcStatus interface{ GRPCStatus() *status.Status }

func statusOf(domain string, err error) *status.Status {
	var app *commonErrors.AppError
	if errors.As(err, &app) {
		return appStatus(domain, app)
	}
	// Not status.FromError: for a wrapped status it puts the wrapper's text in
	// the message. An OK status on an error would answer success, so it is not one.
	var carrier grpcStatus
	if errors.As(err, &carrier) && carrier.GRPCStatus().Code() != codes.OK {
		return withFieldReason(domain, carrier.GRPCStatus())
	}
	switch {
	case errors.Is(err, context.Canceled):
		return status.New(codes.Canceled, context.Canceled.Error())
	case errors.Is(err, context.DeadlineExceeded):
		return status.New(codes.DeadlineExceeded, context.DeadlineExceeded.Error())
	}
	st := status.New(codes.Internal, "internal server error")
	return withDetail(st, &errdetails.ErrorInfo{Reason: reasonInternal, Domain: domain})
}

func appStatus(domain string, app *commonErrors.AppError) *status.Status {
	code := Code(app.Code)
	reason := app.Reason
	if strings.TrimSpace(reason) == "" {
		reason = reasonUnknown
		if code == codes.Internal {
			reason = reasonInternal
		}
	}
	// Invalid UTF-8 would fail the marshal and lose every detail on the way out.
	st := status.New(code, strings.ToValidUTF8(app.Message, string(utf8.RuneError)))
	st = withDetail(st, &errdetails.ErrorInfo{Reason: reason, Domain: domain, Metadata: metadata(app.Params)})
	if len(app.Details) > 0 {
		st = withDetail(st, input.BadRequest(app.Details))
	}
	return st
}

// withFieldReason states a field refusal's Reason where every caller looks for
// it. input.GRPC writes it into the BadRequest only: it does not know the domain.
func withFieldReason(domain string, st *status.Status) *status.Status {
	var reason string
	for _, detail := range st.Details() {
		switch d := detail.(type) {
		case *errdetails.ErrorInfo:
			return st
		case *errdetails.BadRequest:
			if fields := d.GetFieldViolations(); len(fields) > 0 {
				reason = fields[0].GetReason()
			}
		}
	}
	if reason == "" {
		return st
	}
	return withDetail(st, &errdetails.ErrorInfo{Reason: reason, Domain: domain})
}

// withDetail adds one detail; one that cannot be marshalled is dropped and the
// rest of the status kept.
func withDetail(st *status.Status, detail protoadapt.MessageV1) *status.Status {
	with, err := st.WithDetails(detail)
	if err != nil {
		return st
	}
	return with
}

// metadata writes Params as ErrorInfo's string map. A value that cannot be
// written is left out.
func metadata(params map[string]any) map[string]string {
	var out map[string]string
	for key, value := range params {
		text, ok := paramText(value)
		if !ok || !utf8.ValidString(key) || !utf8.ValidString(text) {
			continue
		}
		if out == nil {
			out = make(map[string]string, len(params))
		}
		out[key] = text
	}
	return out
}

// paramText writes a string as is, a scalar or a Stringer with fmt.Sprint and a
// composite value as compact JSON.
func paramText(value any) (string, bool) {
	v := reflect.ValueOf(value)
	if !v.IsValid() || (v.Kind() == reflect.Pointer && v.IsNil()) {
		return "", false
	}
	if _, ok := value.(fmt.Stringer); ok {
		return fmt.Sprint(value), true
	}
	switch v.Kind() {
	case reflect.Pointer:
		return paramText(v.Elem().Interface())
	case reflect.Slice, reflect.Array, reflect.Map, reflect.Struct:
		raw, err := json.Marshal(value)
		return string(raw), err == nil
	case reflect.Chan, reflect.Func, reflect.UnsafePointer:
		return "", false
	default:
		return fmt.Sprint(value), true
	}
}

// Refusal is another service's typed error, read back from a gRPC answer.
type Refusal struct {
	Code     codes.Code
	Reason   string
	Domain   string
	Message  string
	Metadata map[string]string
}

// From reads the refusal out of err, wrapped or not. ok is false when the other
// service did not state one: nil, a timeout, a dead connection, a bare status.
// A caller treats that as an outage.
func From(err error) (Refusal, bool) {
	var carrier grpcStatus
	if !errors.As(err, &carrier) {
		return Refusal{}, false
	}
	st := carrier.GRPCStatus()
	// A detail that does not decode comes back as an error value and is skipped.
	for _, detail := range st.Details() {
		info, ok := detail.(*errdetails.ErrorInfo)
		if !ok || strings.TrimSpace(info.GetReason()) == "" {
			continue
		}
		return Refusal{
			Code:     st.Code(),
			Reason:   info.GetReason(),
			Domain:   info.GetDomain(),
			Message:  st.Message(),
			Metadata: info.GetMetadata(),
		}, true
	}
	return Refusal{}, false
}
