package validator

import (
	"context"
	stderrors "errors"
	"reflect"
	"testing"

	foundationerrors "github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/errors"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/proto/kratos_foundation_pb/config_pb"
	"google.golang.org/protobuf/proto"
)

type validatingRequest struct{ err error }

func (r validatingRequest) ValidateAll() error { return r.err }

func TestValidationLogFields(t *testing.T) {
	_, err := Validator(nil)(nil)(t.Context(), &config_pb.Middleware_Retry{MaxAttempts: proto.Int32(12345)})
	want := []any{"error.validation_count", 1, "error.field", "MaxAttempts", "error.rule", "inside_range"}
	if got := foundationerrors.FromError(err).LogFields(); !reflect.DeepEqual(got, want) {
		t.Fatalf("fields = %v, want %v", got, want)
	}
	for _, tc := range []struct {
		field, reason string
		fields        []any
	}{
		{"Items[private]", "value must be greater than or equal to 123", []any{"field", "Items", "rule", "greater_than_or_equal_to"}},
		{"unknown", "untrusted match suffix", nil},
		{"foo\nbar", "custom error", nil},
	} {
		got := validationFields([]*foundationerrors.ValidationError{{Field: tc.field, Reason: tc.reason}})
		if !reflect.DeepEqual(got, append([]any{"validation_count", 1}, tc.fields...)) {
			t.Fatalf("unexpected fields %v", got)
		}
	}
}

func TestValidatorDisabledReturnsNil(t *testing.T) {
	disabled := true
	if got := Validator(&config_pb.Middleware_Validator{Disable: &disabled}); got != nil {
		t.Fatalf("Validator(disabled) = %v, want nil", got)
	}
}

func TestValidatorPassesRequestsWithoutValidationErrors(t *testing.T) {
	mw := Validator(nil)
	request := validatingRequest{}
	want := "response"
	got, err := mw(func(_ context.Context, received any) (any, error) {
		if received != request {
			t.Fatalf("handler request = %#v, want %#v", received, request)
		}
		return want, nil
	})(context.Background(), request)
	if err != nil || got != want {
		t.Fatalf("middleware result = (%v, %v), want (%q, nil)", got, err, want)
	}
}

func TestValidatorBlocksInvalidRequestAndPreservesCause(t *testing.T) {
	cause := stderrors.New("field is invalid")
	called := false
	_, err := Validator(nil)(func(context.Context, any) (any, error) {
		called = true
		return nil, nil
	})(context.Background(), validatingRequest{err: cause})
	if called {
		t.Fatal("handler ran for invalid request")
	}
	var foundationErr *foundationerrors.Error
	if !stderrors.As(err, &foundationErr) {
		t.Fatalf("error = %T %v, want foundation error", err, err)
	}
	if !stderrors.Is(err, cause) || foundationErr.Message != "request invalid" {
		t.Fatalf("validation error did not preserve cause and stable message: %v", err)
	}
}
