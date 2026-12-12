package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	kratoserrors "github.com/go-kratos/kratos/v2/errors"
	kratoslog "github.com/go-kratos/kratos/v2/log"
	"github.com/go-kratos/kratos/v2/transport"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/internal/testlog"
	foundationerrors "github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/errors"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/log"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/request"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type boundaryLogger struct {
	log.Logger
	entries []string
	fields  []any
	context context.Context
}

type diagnosticBoundaryError struct {
	verboseFormats *int
}

func (e *diagnosticBoundaryError) Error() string { return "database unavailable" }

func (e *diagnosticBoundaryError) Format(state fmt.State, verb rune) {
	if verb == 'v' && state.Flag('+') {
		*e.verboseFormats++
		_, _ = fmt.Fprint(state, "database unavailable detail")
		return
	}
	_, _ = fmt.Fprint(state, e.Error())
}

func (l *boundaryLogger) WithContext(ctx context.Context) log.Logger {
	l.context = ctx
	return l
}
func (l *boundaryLogger) With(fields ...any) log.Logger {
	l.fields = append(l.fields, fields...)
	return l
}
func (l *boundaryLogger) Error(message ...any) {
	l.entries = append(l.entries, fmt.Sprint(message...)+fmt.Sprint(l.fields...))
	l.fields = nil
}

func (l *boundaryLogger) Warn(message ...any) {
	l.entries = append(l.entries, fmt.Sprint(message...)+fmt.Sprint(l.fields...))
	l.fields = nil
}

func TestNormalizeErrorsRecordsExplicitLocalCause(t *testing.T) {
	t.Setenv("APP_ENV", "dev")
	cause := errors.New("quota is invalid")
	var nilCause *kratoserrors.Error
	for _, tc := range []struct {
		name   string
		err    error
		logged bool
	}{
		{name: "foundation", err: foundationerrors.New(422, "VALIDATOR", "invalid").WithCause(cause), logged: true},
		{name: "legacy wrapped", err: fmt.Errorf("check quota: %w", kratoserrors.New(422, "VALIDATOR", "invalid").WithCause(cause)), logged: true},
		{name: "remote grpc", err: foundationerrors.New(422, "VALIDATOR", "invalid").GRPCStatus().Err()},
		{name: "no cause", err: foundationerrors.New(422, "VALIDATOR", "invalid")},
		{name: "typed nil cause", err: foundationerrors.New(422, "VALIDATOR", "invalid").WithCause(nilCause)},
		{name: "typed nil legacy cause", err: kratoserrors.New(422, "VALIDATOR", "invalid").WithCause(nilCause)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger := &boundaryLogger{}
			ctx := transport.NewServerContext(t.Context(), boundaryTransport{})
			next := func(context.Context, any) (any, error) { return nil, tc.err }
			_, err := normalizeErrors(logger)(next)(ctx, "private request body")
			if foundationerrors.Message(err) != "invalid" || foundationerrors.Code(err) != 422 {
				t.Fatalf("unexpected response error: %v", err)
			}
			if !tc.logged {
				if len(logger.entries) != 0 {
					t.Fatalf("unexpected rejection log: %v", logger.entries)
				}
				return
			}
			if len(logger.entries) != 1 || logger.context != ctx || !errors.Is(err, cause) {
				t.Fatalf("missing local cause, request context, or log: %v, %v", err, logger.entries)
			}
			if line := logger.entries[0]; !strings.Contains(line, cause.Error()) || strings.Contains(line, "private request body") {
				t.Fatalf("unexpected cause log: %s", line)
			}
		})
	}
}

func TestNormalizeErrorsLogsNestedLocalCause(t *testing.T) {
	t.Setenv("APP_ENV", "dev")
	logger, path := newBoundaryTestLogger(t)
	root := errors.New("invalid subscription pricing input")
	cause := foundationerrors.New(400, "PRICING", "invalid pricing").WithCause(root)
	rejected := foundationerrors.New(422, "VALIDATOR", "invalid").WithCause(fmt.Errorf("pricing service: %w", cause))
	before := logSize(t, path)
	_, err := normalizeErrors(logger)(func(context.Context, any) (any, error) {
		return nil, rejected
	})(t.Context(), nil)
	if foundationerrors.Code(err) != 422 || !errors.Is(err, root) ||
		strings.Contains(foundationerrors.Message(err), root.Error()) {
		t.Fatalf("response changed: %v", err)
	}
	logged := logDelta(t, path, before)
	if strings.Count(logged, "event=server.request.failed ") != 1 || !strings.Contains(logged, root.Error()) {
		t.Fatalf("missing nested cause in source log: %s", logged)
	}
}

func TestNormalizeErrorsRedactsProductionRejections(t *testing.T) {
	t.Setenv("APP_ENV", "prod")
	t.Setenv("APP_DEBUG", "true")
	logger, path := newBoundaryTestLogger(t)
	_, invalid := strconv.Atoi("synthetic-otp")
	expired := errors.New("session expired")
	legacy := kratoserrors.New(401, "DENIED", "denied").WithMetadata(map[string]string{
		"http_header": `{"Set-Cookie":"session=synthetic-cookie; HttpOnly"}`,
	}).WithCause(expired)
	for _, tc := range []struct {
		name  string
		err   error
		cause error
	}{
		{"parse", foundationerrors.New(400, "INVALID", "invalid").WithCause(invalid), invalid},
		{"legacy", fmt.Errorf("authentication: %w", legacy), expired},
		{"nested", foundationerrors.New(422, "INVALID", "invalid").WithCause(legacy), legacy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := logSize(t, path)
			_, got := normalizeErrors(logger)(func(context.Context, any) (any, error) {
				return nil, tc.err
			})(request.WithDebug(t.Context()), nil)
			if !errors.Is(got, tc.cause) || foundationerrors.Code(got) != foundationerrors.Code(tc.err) {
				t.Fatalf("rejection changed: %v", got)
			}
			line := logDelta(t, path, before)
			for _, private := range []string{"synthetic-otp", "synthetic-cookie", "session expired", "error.detail=", "error="} {
				if strings.Contains(line, private) {
					t.Fatalf("unexpected %q in production log: %s", private, line)
				}
			}
			for _, field := range []string{"WARN ", "event=server.request.failed ", "reason=" + foundationerrors.Reason(got), "cause_type=" + fmt.Sprintf("%T", tc.cause)} {
				if !strings.Contains(line, field) {
					t.Fatalf("missing %q in rejection log: %s", field, line)
				}
			}
		})
	}
}

type remoteBoundaryError struct {
	error
	state *status.Status
}

func (e remoteBoundaryError) GRPCStatus() *status.Status { return e.state }

func (e remoteBoundaryError) Unwrap() error { return e.error }

func TestNormalizeErrorsDoesNotDiagnoseCanceledOrRemoteRejections(t *testing.T) {
	caller, cancel := context.WithCancel(t.Context())
	cancel()
	gatewayCanceled := foundationerrors.NormalizeGateway(caller, context.Canceled, foundationerrors.UpstreamResult{})
	remote := foundationerrors.New(403, "FORBIDDEN", "denied").GRPCStatus().Err()
	confirmed := foundationerrors.UpstreamResult{ResponseReceived: true}
	gatewayRemote := foundationerrors.NormalizeGateway(t.Context(), remote, confirmed)
	bareRemote := status.Error(codes.PermissionDenied, "denied")
	gatewayBare := foundationerrors.NormalizeGateway(t.Context(), bareRemote, confirmed)
	gatewayUnconfirmed := foundationerrors.NormalizeGateway(t.Context(), bareRemote, foundationerrors.UpstreamResult{})
	httpResponse := foundationerrors.NewHTTPResponseError(403, "FORBIDDEN", "denied").WithCause(errors.New("remote read detail"))
	for _, tc := range []struct {
		name string
		err  error
		code int
	}{
		{name: "canceled infrastructure call", err: foundationerrors.New(503, "DEPENDENCY", "unavailable").WithCause(context.Canceled), code: 499},
		{name: "gateway caller canceled", err: gatewayCanceled, code: 499},
		{name: "gateway remote rejection", err: fmt.Errorf("gateway: %w", gatewayRemote), code: 403},
		{name: "gateway bare remote rejection", err: gatewayBare, code: 403},
		{name: "gateway unconfirmed bare remote rejection", err: gatewayUnconfirmed, code: 403},
		{name: "HTTP response with cause", err: httpResponse, code: 403},
		{name: "remote status wraps local cause", err: remoteBoundaryError{
			error: foundationerrors.New(403, "FORBIDDEN", "denied").WithCause(errors.New("inner detail")),
			state: status.New(codes.PermissionDenied, "denied"),
		}, code: 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger := &boundaryLogger{}
			next := func(context.Context, any) (any, error) { return nil, tc.err }
			_, err := normalizeErrors(logger)(next)(t.Context(), nil)
			if foundationerrors.Code(err) != tc.code || len(logger.entries) != 0 {
				t.Fatalf("error=%v, diagnostic logs=%v", err, logger.entries)
			}
		})
	}
}

func TestServerFailureWithTypedNilCauseLogsStatusSummary(t *testing.T) {
	var cause *foundationerrors.Error
	logger := &boundaryLogger{}
	original := foundationerrors.New(500, "FAILURE", "internal error").WithCause(cause)
	next := func(context.Context, any) (any, error) { return nil, original }
	_, err := normalizeErrors(logger)(next)(t.Context(), nil)
	if foundationerrors.Code(err) != 500 || len(logger.entries) != 1 || !strings.Contains(logger.entries[0], "error: code=500") {
		t.Fatalf("error=%v, logs=%v", err, logger.entries)
	}
}

func TestNormalizeErrorsWithoutExplicitCause(t *testing.T) {
	cause := errors.New("permission store unavailable")
	for _, tc := range []struct {
		name       string
		err        error
		code, logs int
	}{
		{"success", nil, 200, 0},
		{"rejected", foundationerrors.New(403, "FORBIDDEN", "denied"), 403, 0},
		{"cancelled", context.Canceled, 499, 0},
		{"storage", cause, 500, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger := &boundaryLogger{}
			ctx := transport.NewServerContext(context.Background(), boundaryTransport{})
			result, err := normalizeErrors(logger)(func(context.Context, any) (any, error) { return "reply", tc.err })(ctx, "secret-request")
			if result != "reply" || foundationerrors.Code(err) != tc.code || len(logger.entries) != tc.logs {
				t.Fatalf("reply=%v err=%v logs=%v", result, err, logger.entries)
			}
			if tc.logs > 0 {
				if logger.context != ctx || !errors.Is(err, cause) || !strings.Contains(logger.entries[0], cause.Error()) {
					t.Fatal("missing context or cause")
				}
				if strings.Contains(logger.entries[0], "secret-request") {
					t.Fatal("request leaked")
				}
				for _, field := range []string{"eventserver.request.failed", "transportgrpc", "operation/test/Call"} {
					if !strings.Contains(logger.entries[0], field) {
						t.Fatalf("request diagnostic missing %s: %s", field, logger.entries[0])
					}
				}
			}
		})
	}
}

// 恢复日志带 panic 值与堆栈用于定位，不带请求参数；返回给调用方的错误不带 panic 值。
func TestRecoveryLogsPanicValueButNotRequest(t *testing.T) {
	logger := &boundaryLogger{}
	handler := recoverRequests(logger)(normalizeErrors(logger)(func(context.Context, any) (any, error) { panic("secret-panic") }))
	reply, err := handler(context.Background(), "secret-request")
	if reply != nil || foundationerrors.Code(err) != 500 || len(logger.entries) != 1 {
		t.Fatalf("reply=%v err=%v logs=%v", reply, err, logger.entries)
	}
	if strings.Contains(logger.entries[0], "secret-request") || strings.Contains(err.Error(), "secret-") {
		t.Fatal("request or panic value leaked")
	}
	if !strings.Contains(logger.entries[0], "secret-panic") || !strings.Contains(logger.entries[0], "stack") {
		t.Fatalf("panic value or stack missing: %s", logger.entries[0])
	}
	// 非正式环境保留服务间诊断；prod 中 gRPC 响应不得携带 panic 堆栈。
	t.Setenv("APP_ENV", "local")
	if foundationerrors.FromError(foundationerrors.FromError(err).GRPCStatus().Err()).ErrStack() == "" {
		t.Fatal("panic stack lost in gRPC response")
	}
	t.Setenv("APP_ENV", "prod")
	if stack := foundationerrors.FromError(foundationerrors.FromError(err).GRPCStatus().Err()).ErrStack(); stack != "" {
		t.Fatalf("panic stack leaked in production gRPC response: %q", stack)
	}
	if !strings.Contains(logger.entries[0], "panic_type") || !strings.Contains(logger.entries[0], "eventserver.request.panic.recovered") {
		t.Fatal("panic type or event missing")
	}
}

type boundaryTransport struct{ transport.Transporter }

func (boundaryTransport) Kind() transport.Kind { return transport.KindGRPC }
func (boundaryTransport) Endpoint() string     { return "grpc://localhost:9000" }
func (boundaryTransport) Operation() string    { return "/test/Call" }

// 5xx 故障日志在默认级别就带完整错误链，不依赖请求级 debug。
func TestRequestFailureDiagnosticsAlwaysCarryErrorDetail(t *testing.T) {
	logger, path := newBoundaryTestLogger(t)
	for index, debug := range []bool{false, true} {
		ctx := context.Background()
		if debug {
			ctx = request.WithDebug(ctx)
		}
		before := logSize(t, path)
		verboseFormats := 0
		cause := &diagnosticBoundaryError{verboseFormats: &verboseFormats}
		_, err := normalizeErrors(logger)(func(context.Context, any) (any, error) {
			return nil, fmt.Errorf("load account: %w", cause)
		})(ctx, nil)
		if !errors.Is(err, cause) {
			t.Fatalf("case %d error = %v", index, err)
		}
		line := logDelta(t, path, before)
		if !strings.Contains(line, "error=load account: database unavailable") {
			t.Fatalf("case %d error summary missing: %s", index, line)
		}
		if !strings.Contains(line, "error.detail=") || verboseFormats == 0 {
			t.Fatalf("case %d debug=%v error.detail missing (verbose formats=%d): %s", index, debug, verboseFormats, line)
		}
	}
}

// panic 值与堆栈在默认级别就输出，不依赖请求级 debug。
func TestRequestPanicDiagnosticsAlwaysCarryValueAndStack(t *testing.T) {
	logger, path := newBoundaryTestLogger(t)
	for index, debug := range []bool{false, true} {
		ctx := context.Background()
		if debug {
			ctx = request.WithDebug(ctx)
		}
		before := logSize(t, path)
		_, _ = recoverRequests(logger)(func(context.Context, any) (any, error) {
			panic("private panic payload")
		})(ctx, nil)
		line := logDelta(t, path, before)
		if !strings.Contains(line, "panic_type=string") {
			t.Fatalf("case %d panic type missing: %s", index, line)
		}
		if !strings.Contains(line, "stack=") || !strings.Contains(line, "panic=private panic payload") {
			t.Fatalf("case %d debug=%v panic value or stack missing: %s", index, debug, line)
		}
	}
}

func newBoundaryTestLogger(t *testing.T, levels ...kratoslog.Level) (log.Logger, string) {
	t.Helper()
	level := kratoslog.LevelInfo
	if len(levels) > 0 {
		level = levels[0]
	}
	path := filepath.Join(t.TempDir(), "server.log")
	logger, cleanup, err := testlog.New(testlog.Config{
		Level:       level,
		FilterEmpty: true,
		TimeFormat:  time.RFC3339,
		Std:         testlog.OutputConfig{Disable: true, Level: level},
		File: testlog.FileConfig{
			OutputConfig: testlog.OutputConfig{Level: level},
			Path:         path,
			Rotating:     testlog.RotatingConfig{Disable: true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	return logger, path
}

func logSize(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return len(data)
}

func logDelta(t *testing.T, path string, offset int) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if offset > len(data) {
		t.Fatalf("log offset %d exceeds size %d", offset, len(data))
	}
	return string(data[offset:])
}
