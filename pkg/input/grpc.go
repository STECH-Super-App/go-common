package input

import (
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonErrors "github.com/STECH-Super-App/go-common/pkg/errors"
)

// GRPC turns validation failures into a gRPC status error: code
// InvalidArgument, the first failure's Reason as the status message, and every
// field in an errdetails.BadRequest (Field, Description = Reason, Reason).
// It returns nil when fields is empty, so a handler can write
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

// BadRequest is the gRPC detail for field errors: Field, Description = Reason,
// Reason. GRPC and pkg/grpcerr both state fields this way.
func BadRequest(fields []commonErrors.FieldError) *errdetails.BadRequest {
	violations := make([]*errdetails.BadRequest_FieldViolation, 0, len(fields))
	for _, f := range fields {
		violations = append(violations, &errdetails.BadRequest_FieldViolation{
			Field:       f.Field,
			Description: f.Reason,
			Reason:      f.Reason,
		})
	}
	return &errdetails.BadRequest{FieldViolations: violations}
}
