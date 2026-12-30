package input

import (
	"fmt"
	"strconv"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonErrors "github.com/STECH-Super-App/go-common/pkg/errors"
)

// GRPC turns validation failures into a gRPC status error: code
// InvalidArgument, the first failure's Reason as the status message, and every
// field in an errdetails.BadRequest — Field, Reason (the COMMON_* code callers
// branch on) and Description, an English sentence a person can read (see
// describe). It returns nil when fields is empty, so a handler can write
//
//	if err := input.GRPC(input.Collect(a.At("name"), b.At("phone"))...); err != nil {
//		return nil, err
//	}
//
// It states validation failures only; pkg/grpcerr maps AppErrors.
func GRPC(fields ...commonErrors.FieldError) error {
	if len(fields) == 0 {
		return nil
	}
	st := status.New(codes.InvalidArgument, fields[0].Reason)
	withDetails, err := st.WithDetails(BadRequest(fields))
	if err != nil {
		// WithDetails fails only if the detail cannot be marshalled into an
		// Any, which a generated BadRequest always can; keep the code and
		// message rather than lose the error.
		return st.Err()
	}
	return withDetails.Err()
}

// rangeDash joins the two limits of a range in a description: U+2013 EN DASH,
// "(1900–2026)".
const rangeDash = "–"

// describe is the English sentence of one violation: the FieldError's Message
// (MessageFor(Reason) when it has none), followed by the limits its params
// carry — " (min–max)" when both "min" and "max" are present, " (max N)" or
// " (min N)" when only one is, nothing when neither is:
//
//	COMMON_NUMBER_OUT_OF_RANGE {min 1900, max 2026} → "value is out of the allowed range (1900–2026)"
//	COMMON_TEXT_TOO_LONG {max 50}                   → "value is too long (max 50)"
//
// Description used to repeat the Reason code, and a client that shows a
// violation's description (sale-service relays it under the form field)
// displayed «COMMON_NUMBER_OUT_OF_RANGE» to a person (go-common#124). The shape
// is machinery-service's inputerr.Description, so the two read the same.
func describe(f commonErrors.FieldError) string {
	msg := f.Message
	if msg == "" {
		msg = MessageFor(f.Reason)
	}
	lo, hasMin := f.Params["min"]
	hi, hasMax := f.Params["max"]
	switch {
	case hasMin && hasMax:
		return msg + " (" + formatLimit(lo) + rangeDash + formatLimit(hi) + ")"
	case hasMax:
		return msg + " (max " + formatLimit(hi) + ")"
	case hasMin:
		return msg + " (min " + formatLimit(lo) + ")"
	default:
		return msg
	}
}

// formatLimit renders one params limit as a plain decimal: an integer as it
// is, a float in positional notation with no exponent and no trailing zeros
// (1e-06 → "0.000001"), so a person reads the limit the way they would type it.
func formatLimit(v any) string {
	switch n := v.(type) {
	case float64:
		return strconv.FormatFloat(n, 'f', -1, 64)
	case float32:
		return strconv.FormatFloat(float64(n), 'f', -1, 32)
	default:
		return fmt.Sprint(v)
	}
}

// BadRequest is the gRPC detail for field errors: Field, Reason and an English
// sentence as the Description. GRPC and pkg/grpcerr both state fields this way.
func BadRequest(fields []commonErrors.FieldError) *errdetails.BadRequest {
	violations := make([]*errdetails.BadRequest_FieldViolation, 0, len(fields))
	for _, f := range fields {
		violations = append(violations, &errdetails.BadRequest_FieldViolation{
			Field:       f.Field,
			Description: describe(f),
			Reason:      f.Reason,
		})
	}
	return &errdetails.BadRequest{FieldViolations: violations}
}
