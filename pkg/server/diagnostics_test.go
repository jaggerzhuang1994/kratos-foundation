package server

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	fe "github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/errors"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/server/internal/middleware/validator"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/proto/kratos_foundation_pb/config_pb"
	"google.golang.org/protobuf/proto"
)

func TestLocalDiagnosticFieldsAtBoundary(t *testing.T) {
	t.Setenv("APP_ENV", "prod")
	logger, path := newBoundaryTestLogger(t)
	for _, tc := range []struct {
		name  string
		input error
		want  []string
	}{
		{"explicit rejection", fe.New(422, "VALIDATOR", "hidden").WithLogFields("field", "minimum_receive_amount").WithLogFields("rule", "non_negative", "field", "minimum_receive_amount"), []string{"WARN ", "error.field=minimum_receive_amount", "error.rule=non_negative"}},
		{"no cause", fe.New(422, "INVALID", "hidden").WithReasonCode(42).WithLogFields("field", "price", "rule", "decimal").WithErrStack(), []string{"WARN ", "reason_code=42", "error.source=diagnostics_test.go:", "error.field=price", "error.rule=decimal"}},
		{"wrapped", fmt.Errorf("adapter: %w", fe.New(403, "DENIED", "hidden").WithLogFields("stage", "membership").WithCause(errors.New("secret"))), []string{"WARN ", "error.stage=membership", "cause_type="}},
		{"storage", fe.New(500, "DB", "unavailable").WithCause(fe.WithStack(errors.New("driver failure"))).WithLogFields("resource_id", uint64(17)), []string{"ERROR ", "error.source=diagnostics_test.go:", "error.resource_id=17", "driver failure", "error.detail="}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := logSize(t, path)
			_, err := normalizeErrors(logger)(func(context.Context, any) (any, error) { return nil, tc.input })(t.Context(), "private request")
			if fe.Code(err) != fe.Code(tc.input) {
				t.Fatal(err)
			}
			line := logDelta(t, path, before)
			for _, want := range tc.want {
				if !strings.Contains(line, want) || (strings.HasPrefix(want, "error.") && strings.Count(line, want) != 1) {
					t.Errorf("missing or duplicate diagnostic %q in %s", want, line)
				}
			}
			if strings.Count(line, "event=server.request.failed ") != 1 || strings.Contains(line, "private request") || strings.Contains(line, "secret") || strings.Contains(line, "hidden") {
				t.Fatal(line)
			}
		})
	}
}

func TestCredentialFieldsAtBoundary(t *testing.T) {
	for _, env := range []string{"prod", "dev"} {
		t.Run(env, func(t *testing.T) {
			t.Setenv("APP_ENV", env)
			logger, path := newBoundaryTestLogger(t)
			rejected := fe.New(422, "INVALID", "invalid").WithLogFields(
				"access_tokens", "canary", "credentials", "canary", "api_keys", "canary", "auth", "canary")
			run := func(input error) string {
				before := logSize(t, path)
				_, err := normalizeErrors(logger)(func(context.Context, any) (any, error) { return nil, input })(t.Context(), nil)
				if fe.Code(err) != 422 {
					t.Fatal(err)
				}
				return logDelta(t, path, before)
			}
			if line := run(rejected); line != "" {
				t.Errorf("filtered fields triggered a log: %s", line)
			}
			line := run(rejected.WithLogFields("stage", "validation"))
			if strings.Contains(line, "canary") || !strings.Contains(line, "WARN ") || !strings.Contains(line, "error.stage=validation") {
				t.Fatal(line)
			}
		})
	}
}

func TestGeneratedValidationDiagnosticAtBoundary(t *testing.T) {
	t.Setenv("APP_ENV", "prod")
	logger, path := newBoundaryTestLogger(t)
	check := validator.Validator(nil)(func(context.Context, any) (any, error) { t.Fatal("accepted invalid input"); return nil, nil })
	before := logSize(t, path)
	_, err := normalizeErrors(logger)(check)(t.Context(), &config_pb.Middleware_Retry{MaxAttempts: proto.Int32(12345)})
	line := logDelta(t, path, before)
	if fe.Code(err) != 422 || !strings.Contains(line, "error.field=MaxAttempts") || !strings.Contains(line, "error.validation_count=1") || !strings.Contains(line, "error.rule=inside_range") || strings.Contains(line, "12345") {
		t.Fatal(err, line)
	}
	before = logSize(t, path)
	remote := fe.FromError(err).GRPCStatus().Err()
	_, _ = normalizeErrors(logger)(func(context.Context, any) (any, error) { return nil, remote })(t.Context(), nil)
	if line = logDelta(t, path, before); line != "" {
		t.Fatalf("remote diagnostics repeated: %s", line)
	}
}
