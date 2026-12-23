package errors

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestLogFieldsNil(t *testing.T) {
	for _, err := range []error{nil, (*Error)(nil)} {
		se := FromError(err)
		if se.LogFields() != nil || se.WithLogFields("field", "quantity") != nil {
			t.Fatal("diagnostics must preserve nil")
		}
	}
}

func TestLogFieldsCredentialKeys(t *testing.T) {
	base := New(422, "INVALID", "invalid")
	for _, key := range []string{
		"access_token", "access_tokens", "refresh_tokens_count", "credential", "credentials",
		"api_keys", "client_apikey", "private_keys", "auth", "basic_auth", "auth_header",
		"cookies", "passwords", "secrets", "signatures", "otps", "request_bodies",
	} {
		if got := base.WithLogFields(key, "secret").LogFields(); len(got) != 0 {
			t.Errorf("accepted private key %q", key)
		}
	}
	got := base.WithLogFields("auth", "secret", "author", 1, "authority", 2, "tokenized", 3,
		"stage", 4, "field", 5, "rule", 6, "limit", 7, "attempt", 8).LogFields()
	want := []any{"error.author", 1, "error.authority", 2, "error.tokenized", 3,
		"error.stage", 4, "error.field", 5, "error.rule", 6, "error.limit", 7, "error.attempt", 8}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("safe fields = %v", got)
	}
}

func TestLogFieldsStayLocal(t *testing.T) {
	for _, env := range []string{"prod", "dev"} {
		t.Run(env, func(t *testing.T) {
			t.Setenv("APP_ENV", env)
			base := New(422, "INVALID", "invalid").WithLogFields("field", "quantity", "limit", 5)
			rejection := base.WithLogFields("limit", 7, "stage", "local_check").WithReasonCode(120).WithMetadata(map[string]string{"public": "ok"}).WithCause(stderrors.New("bad format"))
			fields := rejection.LogFields()
			fields[1] = "changed"
			if !reflect.DeepEqual(rejection.LogFields(), []any{"error.field", "quantity", "error.limit", 7, "error.stage", "local_check"}) || !reflect.DeepEqual(base.LogFields(), []any{"error.field", "quantity", "error.limit", 5}) {
				t.Fatalf("mutable fields: %v / %v", base.LogFields(), rejection.LogFields())
			}
			raw, err := json.Marshal(rejection)
			if err != nil {
				t.Fatal(err)
			}
			roundTrip := FromError(rejection.GRPCStatus().Err())
			if len(roundTrip.LogFields()) != 0 || roundTrip.Code != 422 || roundTrip.Metadata["public"] != "ok" {
				t.Fatalf("wire error %v", roundTrip)
			}
			for _, s := range []string{string(raw), rejection.Error(), fmt.Sprintf("%+v", rejection), fmt.Sprint(rejection.GRPCStatus().Details()), fmt.Sprint(rejection.PublicMetadata())} {
				if strings.Contains(s, "local_check") || strings.Contains(s, "quantity") {
					t.Fatalf("local diagnostics escaped: %s", s)
				}
			}
		})
	}
}

func TestLogFieldsBoundedScalarsOnly(t *testing.T) {
	if got := New(400, "INVALID", "bad").WithLogFields("label", "spoof trace.id=fake", "separator", "a\u2028b").LogFields(); len(got) != 0 {
		t.Fatal("ambiguous log fields accepted")
	}
	if got := New(400, "INVALID", "bad").WithLogFields("access_token", "secret", "password", "secret", "private_key", "secret").LogFields(); len(got) != 0 {
		t.Fatal("sensitive fields accepted")
	}
	bad := New(400, "INVALID", "bad").WithLogFields("detail", "unsafe", "source", "spoof", "key.bad", 1, "map", map[string]int{"a": 1}, "body", []byte("input"), "cause", stderrors.New("private"), "raw", "a\nb", "long", strings.Repeat("z", 129), "bad", math.Inf(1), "bad_float", float32(math.NaN()), 42, 42, "odd")
	if len(bad.LogFields()) != 0 {
		t.Fatal(bad.LogFields())
	}
	got := bad.WithLogFields("one", 1, "two", true, "three", uint64(3), "four", 4.5, "five", float32(0), "six", "ok", "seven", 7, "eight", 8, "nine", 9, "one", 0).LogFields()
	if len(got) != 16 || got[1] != 0 || got[15] != 8 {
		t.Fatal(got)
	}
}

func captureStorageFailure(err error) error { return WithStack(fmt.Errorf("read row: %w", err)) }

func TestWithStackPreservesChainAndLocation(t *testing.T) {
	var typedNil *Error
	if WithStack(nil) != nil || WithStack(typedNil) != nil {
		t.Fatal("nil changed")
	}
	root := &json.SyntaxError{}
	captured := captureStorageFailure(root)
	local := captured.(*stackError).LocalStack()
	if !strings.HasPrefix(local.Source, "diagnostics_test.go:") || !strings.Contains(local.Frames, "captureStorageFailure") || strings.ContainsAny(local.Frames, "\r\n") {
		t.Fatalf("local stack = %+v", local)
	}
	middle := fmt.Errorf("query: %w", captured)
	var target *json.SyntaxError
	if WithStack(middle) != middle || !stderrors.Is(middle, root) || !stderrors.As(middle, &target) || target != root {
		t.Fatal("error chain changed")
	}
	if fmt.Sprintf("%q", captured) != fmt.Sprintf("%q", captured.Error()) || strings.Contains(captured.Error(), "diagnostics_test.go") {
		t.Fatal("unexpected compact error")
	}
	for _, detail := range []string{fmt.Sprintf("%+v", captured), ErrStack(middle), FromError(Normalize(middle)).ErrStack()} {
		if strings.Count(detail, "pkg/errors.captureStorageFailure") != 1 || strings.Contains(detail, "pkg/errors.unknownError") {
			t.Fatal(detail)
		}
	}
	outer := wrapWithOuterStack(middle)
	if WithStack(outer) != outer || !strings.HasPrefix(outer.SourceLocation(), "diagnostics_test.go:") || strings.Count(outer.ErrStack(), "pkg/errors.captureStorageFailure") != 1 {
		t.Fatal(outer.SourceLocation(), outer.ErrStack())
	}
	if Code(Normalize(WithStack(context.Canceled))) != 499 || Code(Normalize(WithStack(context.DeadlineExceeded))) != 504 {
		t.Fatal("cancellation changed")
	}
	if Code(Normalize(WithStack(status.Error(codes.PermissionDenied, "no")))) != 403 {
		t.Fatal("rpc changed")
	}
}

func TestWithStackReadableBeforeNormalization(t *testing.T) {
	t.Setenv("APP_ENV", "prod")
	base := New(500, "STORAGE", "storage failure").WithReasonCode(51001).WithLogFields("stage", "read")
	for _, original := range []error{base, fmt.Errorf("lookup: %w", base), stderrors.New("driver")} {
		captured := WithStack(original)
		wrapped := fmt.Errorf("service: %w", captured)
		for _, err := range []error{captured, wrapped, Normalize(wrapped)} {
			se := FromError(err)
			if !strings.HasPrefix(se.SourceLocation(), "diagnostics_test.go:") || strings.Count(ErrStack(err), "pkg/errors.TestWithStackReadableBeforeNormalization") != 1 {
				t.Fatalf("source %q, detail %q", se.SourceLocation(), ErrStack(err))
			}
			if stderrors.Is(original, base) && (se.ReasonCode() != 51001 || !reflect.DeepEqual(se.LogFields(), base.LogFields()) || !stderrors.Is(err, original)) {
				t.Fatal("status or cause changed")
			}
		}
	}
	if base.ErrStack() != "" || base.SourceLocation() != "" {
		t.Fatal("mutated original error")
	}
}

func TestFromErrorKeepsExistingStatusAndCause(t *testing.T) {
	root := stderrors.New("driver failure")
	captured := captureStorageFailure(root)
	status := New(500, "STORAGE", "unavailable").WithCause(captured).WithErrStack()
	for _, input := range []error{status, fmt.Errorf("service: %w", status)} {
		got := FromError(input)
		if got != status || got.Unwrap() != captured || !stderrors.Is(got, root) {
			t.Fatalf("changed existing status or direct cause: %+v", got)
		}
		if WithStack(input) != input || got.SourceLocation() != captured.(*stackError).LocalStack().Source {
			t.Fatal("lost first capture or recorded an additional stack")
		}
	}
}

func TestCapturedStackOutsideRPCAndTypedNil(t *testing.T) {
	t.Setenv("APP_ENV", "prod")
	for _, original := range []error{
		status.Error(codes.Internal, "upstream"),
		fmt.Errorf("lookup: %w", status.Error(codes.Internal, "upstream")),
		stderrors.Join((*json.SyntaxError)(nil), stderrors.New("other")),
	} {
		captured := WithStack(original)
		if Code(captured) != Code(original) || !stderrors.Is(captured, original) {
			t.Fatal("lost status or cause")
		}
		if source := FromError(captured).SourceLocation(); !strings.HasPrefix(source, "diagnostics_test.go:") {
			t.Fatalf("unexpected source: %q", source)
		}
		if detail := ErrStack(captured); strings.Count(detail, "pkg/errors.TestCapturedStackOutsideRPCAndTypedNil") != 1 || strings.Contains(detail, "PANIC=") {
			t.Fatalf("unexpected diagnostics: %q", detail)
		}
	}
}

func TestFailureSourceStopsAtBoundaries(t *testing.T) {
	inner := New(500, "STORAGE", "err").WithMetadata(map[string]string{"err_stack": "\nread\n\t/src/row.go:12"})
	outer := New(500, "SERVICE", "err").WithMetadata(map[string]string{"err_stack": "\nservice\n\t/src/service.go:34"})
	remote := NewHTTPResponseError(500, "REMOTE", "err").WithCause(inner)
	for _, tc := range []struct {
		cause error
		want  string
	}{
		{fmt.Errorf("load: %w", inner), "row.go:12"},
		{remote, "service.go:34"},
		{stderrors.Join(inner, stderrors.New("other")), "service.go:34"},
		{status.Error(codes.Internal, "server"), "service.go:34"},
	} {
		if got := outer.WithCause(tc.cause).SourceLocation(); got != tc.want {
			t.Fatalf("got %s want %s", got, tc.want)
		}
	}
}
