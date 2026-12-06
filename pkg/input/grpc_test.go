package input_test

import (
	"testing"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonErrors "github.com/STECH-Super-App/go-common/pkg/errors"
	"github.com/STECH-Super-App/go-common/pkg/input"
)

// go-common#124: a violation's Description is the English sentence with the
// limits, never the Reason code; Reason and the status message stay the code,
// because that is what callers branch on.
func TestGRPC_DescriptionIsASentenceWithLimits(t *testing.T) {
	cases := []struct {
		name  string
		field commonErrors.FieldError
		want  string
	}{
		{"range", fe(input.ReasonNumberOutOfRange, "", map[string]any{"min": 1900, "max": 2026}),
			"value is out of the allowed range (1900–2026)"},
		{"max only", fe(input.ReasonTextTooLong, "", map[string]any{"max": 50}),
			"value is too long (max 50)"},
		{"min only", fe(input.ReasonNumberOutOfRange, "", map[string]any{"min": int64(1)}),
			"value is out of the allowed range (min 1)"},
		{"float limit is positional", fe(input.ReasonNumberOutOfRange, "", map[string]any{"min": 1e-06, "max": 1e+12}),
			"value is out of the allowed range (0.000001–1000000000000)"},
		{"float32 limit", fe(input.ReasonNumberOutOfRange, "", map[string]any{"max": float32(2.5)}),
			"value is out of the allowed range (max 2.5)"},
		{"no params is the bare sentence", fe(input.ReasonUUIDInvalid, "", nil),
			input.MessageFor(input.ReasonUUIDInvalid)},
		{"the field's own message wins", fe(input.ReasonTextTooLong, "name is too long", map[string]any{"max": 5}),
			"name is too long (max 5)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st, ok := status.FromError(input.GRPC(tc.field))
			if !ok || st.Code() != codes.InvalidArgument || st.Message() != tc.field.Reason {
				t.Fatalf("status: %v", st)
			}
			v := st.Details()[0].(*errdetails.BadRequest).GetFieldViolations()[0]
			if v.GetDescription() != tc.want {
				t.Errorf("Description = %q, want %q", v.GetDescription(), tc.want)
			}
			if v.GetReason() != tc.field.Reason || v.GetField() != "f" {
				t.Errorf("Reason/Field = %q/%q, want %q/f", v.GetReason(), v.GetField(), tc.field.Reason)
			}
		})
	}
}

// The real path: a validator's Failure pinned with At carries MessageFor and
// the params, and comes out as the sentence with the limits.
func TestGRPC_FromAValidatorFailure(t *testing.T) {
	_, f := input.Int32(3000, 1900, 2026)
	st, _ := status.FromError(input.GRPC(input.Collect(f.At("year"))...))
	v := st.Details()[0].(*errdetails.BadRequest).GetFieldViolations()[0]
	if want := "value is out of the allowed range (1900–2026)"; v.GetDescription() != want {
		t.Errorf("Description = %q, want %q", v.GetDescription(), want)
	}
	if v.GetReason() != input.ReasonNumberOutOfRange {
		t.Errorf("Reason = %q", v.GetReason())
	}
}

func fe(reason, message string, params map[string]any) commonErrors.FieldError {
	return commonErrors.FieldError{Field: "f", Reason: reason, Message: message, Params: params}
}
