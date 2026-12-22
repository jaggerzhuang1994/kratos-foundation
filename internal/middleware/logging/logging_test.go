package logging

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jaggerzhuang1994/kratos-foundation/v2/internal/testlog"

	kratoserrors "github.com/go-kratos/kratos/v2/errors"
	kratoslog "github.com/go-kratos/kratos/v2/log"
	"github.com/go-kratos/kratos/v2/middleware"
	"github.com/go-kratos/kratos/v2/transport"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/internal/deadline"
	foundationhttp "github.com/jaggerzhuang1994/kratos-foundation/v2/internal/transport/http"
	foundationerrors "github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/errors"
	foundationlog "github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/log"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/request"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/proto/kratos_foundation_pb/config_pb"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
)

func TestDeadlineFieldsDeclareDiagnosticKeys(t *testing.T) {
	fields := deadlineFields()
	if len(fields) != 4 || fields[0] != "deadline.source" || fields[2] != "deadline.remaining" {
		t.Fatalf("deadline fields = %#v", fields)
	}
}

func TestDeadlineDiagnosticsStayEmptyWithoutBudget(t *testing.T) {
	logger, path := newTestLogger(t)
	middleware := Client(logger, nil)
	ctx := request.WithDebug(context.Background())
	if _, err := middleware(func(context.Context, any) (any, error) { return nil, nil })(ctx, nil); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "deadline.source=") || strings.Contains(string(data), "deadline.remaining=") {
		t.Fatalf("deadline diagnostics without budget: %s", data)
	}
}

func TestDeadlineDiagnosticsOnlyAppearForRequestDebug(t *testing.T) {
	store, err := deadline.NewStore(&config_pb.Middleware_Deadline{
		FallbackTimeout: durationpb.New(time.Second),
	})
	if err != nil {
		t.Fatal(err)
	}
	logger, path := newTestLogger(t)
	middleware := Client(logger, nil)
	for index, debug := range []bool{false, true} {
		ctx, cancel, err := store.Derive(context.Background(), "/logging.Test/Call")
		if err != nil {
			t.Fatal(err)
		}
		if debug {
			ctx = request.WithDebug(ctx)
		}
		if _, err := middleware(func(context.Context, any) (any, error) { return nil, nil })(ctx, nil); err != nil {
			cancel()
			t.Fatal(err)
		}
		cancel()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSpace(string(data)), "\n")
		line := lines[len(lines)-1]
		for _, field := range []string{"deadline.source=", "deadline.remaining="} {
			if got := strings.Contains(line, field); got != debug {
				t.Fatalf("case %d debug=%v %s present=%v: %s", index, debug, field, got, line)
			}
		}
	}
}

func TestMiddlewareDisableAndTransportBranchesPreserveHandlerContract(t *testing.T) {
	disabled := true
	if Server(nil, &config_pb.Middleware_Logging{Disable: &disabled}) != nil {
		t.Fatal("disabled server logging returned middleware")
	}
	if Client(nil, &config_pb.Middleware_Logging{Disable: &disabled}) != nil {
		t.Fatal("disabled client logging returned middleware")
	}

	logger, logPath := newTestLogger(t)
	wantErr := errors.New("handler failed")
	server := Server(logger, nil)
	client := Client(logger, nil)
	if server == nil || client == nil {
		t.Fatal("enabled logging returned nil middleware")
	}

	tests := []struct {
		name    string
		wrap    middleware.Middleware
		ctx     context.Context
		wantLog bool
	}{
		{name: "server without transport", wrap: server, ctx: context.Background(), wantLog: true},
		{
			name: "server websocket upgrade",
			wrap: server,
			ctx: transport.NewServerContext(
				context.Background(),
				newWebSocketTransport(),
			),
		},
		{name: "client", wrap: client, ctx: context.Background(), wantLog: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			before, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			called := 0
			response, err := test.wrap(middleware.Handler(func(context.Context, any) (any, error) {
				called++
				return "response", wantErr
			}))(test.ctx, "request")
			if called != 1 || response != "response" || !errors.Is(err, wantErr) {
				t.Fatalf("middleware result = (%v, %v), calls=%d", response, err, called)
			}
			after, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			if test.wantLog && len(after) <= len(before) {
				t.Fatal("enabled middleware did not write an access log")
			}
			if test.wantLog && !strings.Contains(string(after[len(before):]), "caller=logging/logging.go:") {
				t.Fatalf("access log caller did not identify the middleware: %s", after[len(before):])
			}
			if !test.wantLog && len(after) != len(before) {
				t.Fatalf("WebSocket request wrote %d unexpected log bytes", len(after)-len(before))
			}
		})
	}
}

type testHTTPTransport struct {
	request *http.Request
}

func newWebSocketTransport() *testHTTPTransport {
	request := httptest.NewRequest("GET", "/socket", nil)
	request.Header.Set("Connection", "upgrade")
	request.Header.Set("Upgrade", "websocket")
	return &testHTTPTransport{request: request}
}

func (*testHTTPTransport) Kind() transport.Kind            { return transport.KindHTTP }
func (*testHTTPTransport) Endpoint() string                { return "http://localhost" }
func (*testHTTPTransport) Operation() string               { return "/socket" }
func (*testHTTPTransport) RequestHeader() transport.Header { return nil }
func (*testHTTPTransport) ReplyHeader() transport.Header   { return nil }
func (t *testHTTPTransport) Request() *http.Request        { return t.request }
func (*testHTTPTransport) PathTemplate() string            { return "/socket" }

func newTestLogger(t *testing.T) (foundationlog.Logger, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "access.log")
	shared, cleanup, err := testlog.New(testlog.Config{
		Level:       kratoslog.LevelInfo,
		FilterEmpty: true,
		TimeFormat:  time.RFC3339,
		Std: testlog.OutputConfig{
			Disable: true,
			Level:   kratoslog.LevelInfo,
		},
		File: testlog.FileConfig{
			OutputConfig: testlog.OutputConfig{Level: kratoslog.LevelDebug},
			Path:         path,
			Rotating:     testlog.RotatingConfig{Disable: true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	return shared, path
}

// sensitiveRequest 的 String 不应被日志调用，防止完整认证材料被格式化。
type sensitiveRequest struct{}

func (sensitiveRequest) String() string { panic("request must not be formatted") }

func TestAccessLogsOmitBodiesAndErrorDetails(t *testing.T) {
	logger, path := newTestLogger(t)
	for _, wrap := range []middleware.Middleware{Server(logger, nil), Client(logger, nil)} {
		_, err := wrap(func(context.Context, any) (any, error) { return sensitiveRequest{}, errors.New("private-error-secret") })(context.Background(), sensitiveRequest{})
		if err == nil {
			t.Fatal("handler error lost")
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "private-error-secret") || strings.Contains(string(data), "args=") || strings.Contains(string(data), "stack=") {
		t.Fatalf("access log disclosed details: %s", data)
	}
	if !strings.Contains(string(data), "code=500") {
		t.Fatalf("status missing: %s", data)
	}
	if strings.Count(string(data), "event=server.request.completed") != 1 || strings.Count(string(data), "event=client.request.completed") != 1 {
		t.Fatalf("access event missing: %s", data)
	}
	// 访问日志与错误边界日志共用 transport/duration 字段名，不再输出 kind/latency；无传输上下文时 transport 为空被过滤。
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if !strings.Contains(line, " duration=") || strings.Contains(line, " kind=") || strings.Contains(line, " latency=") || !strings.Contains(line, "msg=request completed") {
			t.Fatalf("access log fields = %s", line)
		}
	}
}

func TestServerAccessLogErrorMetadata(t *testing.T) {
	t.Setenv("APP_ENV", "prod")
	md := map[string]string{
		"amount": "raw-input", "ga_code": "secret-otp", "reason_code": "42201",
		"err_stack": "\nprivate-function\n\t/private-dir/api_project.go:925\nprivate-stack", "http_code": "422", "http_header": "private-header",
		"http_headers": "private-headers", "http_data": "private-data", "validation_error": "private-validation",
		"bad\nkey": "private-value", "{accuracy}": "private-accuracy",
	}
	legacy := kratoserrors.New(422, "VALIDATOR", "private-message").WithMetadata(md)
	local := foundationerrors.New(422, "VALIDATOR", "private-message").WithMetadata(md).WithCause(errors.New("private-cause"))
	for _, tc := range []struct {
		name string
		tr   transport.Transporter
		err  error
	}{
		{"legacy http", &testHTTPTransport{request: httptest.NewRequest("POST", "/test", nil)}, fmt.Errorf("wrapped: %w", legacy)},
		{"foundation grpc", &testGRPCTransport{operation: "/test/Call"}, local},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger, path := newTestLogger(t)
			ctx := transport.NewServerContext(t.Context(), tc.tr)
			handler := Server(logger, nil)(func(context.Context, any) (any, error) { return "reply", tc.err })
			if reply, err := handler(ctx, sensitiveRequest{}); reply != "reply" || err != tc.err {
				t.Fatalf("handler result changed: %v, %v", reply, err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			line := string(data)
			for _, want := range []string{"code=422 reason=VALIDATOR ", "reason_code=42201", "error.source=api_project.go:925", "error.metadata_keys=amount,ga_code,{accuracy}"} {
				if !strings.Contains(line, want) {
					t.Fatalf("missing %q: %s", want, line)
				}
			}
			if strings.Count(line, "event=server.request.completed") != 1 || strings.ContainsAny(strings.TrimSpace(line), "\r\n") {
				t.Fatalf("expected a single access event: %s", line)
			}
			for _, private := range []string{"raw-input", "secret-otp", "private-"} {
				if strings.Contains(line, private) {
					t.Fatalf("access log disclosed %q: %s", private, line)
				}
			}
		})
	}
}

func TestAccessLogMetadataDebugModes(t *testing.T) {
	t.Setenv("APP_ENV", "prod")
	const hint = "use plain decimal notation without redundant zeros"
	md := map[string]string{
		"amount": hint, "field": "price", "reason_code": "422",
		"err_stack": "private-stack", "http_headers": "private-headers",
		"ga_code": "private-otp", "email": "private-email", "accessToken": "private-token",
		"custom": "private-input", "password": "private-password", "bad\nkey": "private-key",
	}
	legacy := kratoserrors.New(422, "VALIDATOR", "private-message").WithMetadata(md)
	local := foundationerrors.New(422, "VALIDATOR", "private-message").WithMetadata(md)
	for _, tc := range []struct {
		name                string
		debug, requestDebug bool
		err                 error
		wantEvent           string
	}{
		{"info", false, false, legacy, ""},
		{"debug", true, false, fmt.Errorf("wrapped: %w", legacy), "server.request.diagnosed"},
		{"request debug", false, true, local, "server.request.completed"},
		{"both", true, true, legacy, "server.request.completed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger, path := newTestLogger(t)
			if tc.debug {
				logger = logger.WithLevel(kratoslog.LevelDebug)
			}
			ctx := transport.NewServerContext(t.Context(), &testGRPCTransport{operation: "/orders/Create"})
			if tc.requestDebug {
				ctx = request.WithDebug(ctx)
			}
			handler := Server(logger, nil)(func(context.Context, any) (any, error) { return nil, tc.err })
			if _, err := handler(ctx, sensitiveRequest{}); err != tc.err {
				t.Fatalf("handler error changed: %v", err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			logs := string(data)
			if strings.Contains(logs, "private-") || strings.Count(logs, "event=server.request.completed") != 1 {
				t.Fatalf("sensitive data or duplicate summary: %s", logs)
			}
			if tc.wantEvent == "" {
				if strings.Contains(logs, "error.metadata=") || strings.Contains(logs, hint) {
					t.Fatalf("ordinary info contains detail: %s", logs)
				}
				return
			}
			if strings.Count(logs, "error.metadata=") != 1 || strings.Count(logs, hint) != 1 {
				t.Fatalf("expected detail exactly once: %s", logs)
			}
			for line := range strings.SplitSeq(logs, "\n") {
				if strings.Contains(line, hint) && (!strings.Contains(line, "event="+tc.wantEvent) ||
					!strings.Contains(line, "operation=/orders/Create") || !strings.Contains(line, `"field":"price"`) ||
					!tc.requestDebug && !strings.HasPrefix(line, "DEBUG ")) {
					t.Fatalf("unexpected diagnostic: %s", line)
				}
			}
		})
	}
	if legacy.Metadata["ga_code"] != "private-otp" || local.Metadata["email"] != "private-email" {
		t.Fatal("logging changed response metadata")
	}
}

func TestConcurrentRequestDebugIsolation(t *testing.T) {
	logger, path := newTestLogger(t)
	rejected := kratoserrors.New(422, "VALIDATOR", "invalid").WithMetadata(map[string]string{"field": "price", "input": "private-value"})
	handler := Server(logger, nil)(func(context.Context, any) (any, error) { return nil, rejected })
	var group sync.WaitGroup
	for i := range 32 {
		group.Go(func() {
			ctx := t.Context()
			if i%2 == 0 {
				ctx = request.WithDebug(ctx)
			}
			ctx = foundationlog.WithKv(ctx, "selected", i%2 == 0)
			if _, err := handler(ctx, nil); err != rejected {
				t.Error("response changed")
			}
		})
	}
	group.Wait()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(data), "error.metadata=") != 16 || strings.Count(string(data), "server.request.completed") != 32 {
		t.Fatal("unexpected diagnostic count")
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		if strings.Contains(line, "private-value") || strings.Contains(line, "selected=true") != strings.Contains(line, "price") {
			t.Fatalf("diagnostic escaped request: %s", line)
		}
	}
}

func TestRequestDebugMasksRejectedInputAndHonorsFilters(t *testing.T) {
	logger, path := newTestLogger(t)
	rejected := kratoserrors.New(422, "VALIDATOR", "invalid").WithMetadata(map[string]string{
		"amount": "raw-input", "rule": "positive\namount",
	}).WithCause(errors.New("parse failed"))
	for _, l := range []foundationlog.Logger{logger, logger.WithFilterKeys("error.metadata"), logger.WithFilterKeys("error.metadata*")} {
		handler := Server(l, nil)(func(context.Context, any) (any, error) { return nil, rejected })
		if _, err := handler(request.WithDebug(t.Context()), nil); err != rejected {
			t.Fatalf("handler error changed: %v", err)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	logs := string(data)
	if strings.Contains(logs, "raw-input") || strings.Contains(logs, "parse failed") ||
		strings.Count(logs, "error.metadata=") != 1 || strings.Count(logs, "error.metadata_keys=") != 2 ||
		strings.Count(logs, "event=server.request.completed") != 3 ||
		!strings.Contains(logs, `"amount":"[redacted]","rule":"[redacted]"`) {
		t.Fatalf("unexpected filtered diagnostics: %s", logs)
	}
}

func TestDiagnosticMetadataBounds(t *testing.T) {
	md := map[string]string{"amount": strings.Repeat("private-", 1024), strings.Repeat("x", 65): "private-key"}
	for i := range 30 {
		md[fmt.Sprintf("custom%02d", i)] = "private-value"
	}
	rejected := kratoserrors.New(422, "VALIDATOR", "invalid").WithMetadata(md)
	logger, path := newTestLogger(t)
	handler := Server(logger, nil)(func(context.Context, any) (any, error) { return nil, rejected })
	if _, err := handler(request.WithDebug(t.Context()), nil); err != rejected {
		t.Fatal("response changed")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	line := string(data)
	if !strings.Contains(line, "error.metadata_truncated=true") || strings.Contains(line, "private-") ||
		strings.Contains(line, "custom15") || strings.Count(line, "[redacted]") != 16 ||
		len(rejected.Metadata["amount"]) != 8192 || rejected.Metadata["custom29"] != "private-value" {
		t.Fatalf("unexpected bounded metadata: %s", line)
	}
}

func TestAccessLogErrorSourceScope(t *testing.T) {
	t.Setenv("APP_ENV", "prod")
	local := foundationerrors.New(422, "VALIDATOR", "invalid").WithReasonCode(422).WithErrStack()
	remoteHTTP := foundationhttp.Decoder()(t.Context(), &http.Response{
		StatusCode: http.StatusUnprocessableEntity,
		Body:       io.NopCloser(strings.NewReader("{\"reason\":\"VALIDATOR\",\"metadata\":{\"err_stack\":\"\\nfn\\n\\t/remote/http.go:42\"}}")),
	})
	if !foundationerrors.HTTPResponseReceived(remoteHTTP) || !strings.Contains(foundationerrors.ErrStack(remoteHTTP), "http.go:42") {
		t.Fatal("missing remote HTTP stack")
	}
	remoteGRPC, err := status.New(codes.InvalidArgument, "invalid").WithDetails(&errdetails.ErrorInfo{
		Reason: "VALIDATOR", Metadata: map[string]string{"err_stack": "\nfn\n\t/remote/grpc.go:42"},
	})
	if err != nil {
		t.Fatal(err)
	}
	restored := foundationerrors.FromError(remoteGRPC.Err()).WithReasonCode(40001)
	if !strings.Contains(restored.ErrStack(), "grpc.go:42") {
		t.Fatal("missing remote gRPC stack")
	}
	for _, tc := range []struct {
		name   string
		err    error
		client bool
		want   string
	}{
		{"captured", local, false, "error.source=logging_test.go:"},
		{"no stack", foundationerrors.New(400, "INVALID", "invalid"), false, ""},
		{"malformed", local.WithMetadata(map[string]string{"err_stack": "cause\nprivate\n\t/other/secret.go:5"}), false, ""},
		{"long filename", local.WithMetadata(map[string]string{"err_stack": "\nfn\n\t/" + strings.Repeat("x", 8192) + ".go:1"}), false, ""},
		{"long line number", local.WithMetadata(map[string]string{"err_stack": "\nfn\n\t/app.go:" + strings.Repeat("9", 100)}), false, ""},
		{"decoded HTTP", fmt.Errorf("upstream: %w", remoteHTTP), false, ""},
		{"restored gRPC", restored, false, ""},
		{"local wrapping remote", local.WithCause(restored), false, "error.source=logging_test.go:"},
		{"normalized cancellation", foundationerrors.New(503, "DB", "unavailable").WithErrStack().WithCause(context.Canceled), false, ""},
		{"client", local, true, ""},
		{"success", nil, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger, path := newTestLogger(t)
			wrap := Server(logger, nil)
			if tc.client {
				wrap = Client(logger, nil)
			}
			if _, err := wrap(func(context.Context, any) (any, error) { return nil, tc.err })(t.Context(), nil); err != tc.err {
				t.Fatalf("unexpected error: %v", err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			line := string(data)
			if strings.Contains(line, "error.source=") != (tc.want != "") || !strings.Contains(line, tc.want) ||
				strings.Contains(line, "error.metadata_keys=") || (tc.client && strings.Contains(line, "reason_code=")) {
				t.Fatalf("unexpected access fields: %s", line)
			}
		})
	}
}

func TestAccessLogMetadataFollowsNormalizedTimeout(t *testing.T) {
	t.Setenv("APP_ENV", "prod")
	original := foundationerrors.New(504, "DEADLINE_EXCEEDED", "timeout").
		WithReasonCode(50401).WithMetadata(map[string]string{"field": "price"}).WithErrStack()
	for _, tc := range []struct {
		name     string
		err      error
		wantCode int
	}{
		{"business timeout", original, 50401},
		{"normalized timeout", original.WithCause(context.DeadlineExceeded), 504},
		{"joined timeout", errors.Join(original, context.DeadlineExceeded), 504},
		{"delivered timeout", foundationerrors.NewHTTPResponseError(504, "DEADLINE_EXCEEDED", "timeout").
			WithReasonCode(50401).WithMetadata(map[string]string{"field": "price"}).WithCause(context.DeadlineExceeded), 50401},
	} {
		req := httptest.NewRequest(http.MethodGet, "/test", nil)
		for _, tr := range []transport.Transporter{&testHTTPTransport{request: req}, &testGRPCTransport{operation: "/test/Timeout"}} {
			t.Run(tc.name+"/"+tr.Kind().String(), func(t *testing.T) {
				logger, path := newTestLogger(t)
				ctx := transport.NewServerContext(request.WithDebug(t.Context()), tr)
				handler := Server(logger, nil)(func(context.Context, any) (any, error) { return nil, tc.err })
				_, err := handler(ctx, nil)
				if err != tc.err {
					t.Fatal("access log changed the error")
				}
				if tr.Kind() == transport.KindGRPC {
					wire := foundationerrors.FromError(foundationerrors.GRPCStatus(foundationerrors.NormalizeGRPC(err)).Err())
					if wire.ReasonCode() != tc.wantCode || (wire.Metadata["field"] == "price") != (tc.wantCode == 50401) {
						t.Fatalf("unexpected gRPC response: %v", wire)
					}
				} else {
					response := httptest.NewRecorder()
					foundationhttp.Encoder()(response, req, foundationerrors.Normalize(err))
					if response.Code != 504 || !strings.Contains(response.Body.String(), fmt.Sprintf("\"code\":%d,", tc.wantCode)) {
						t.Fatalf("unexpected HTTP response: %s", response.Body)
					}
				}
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				line := string(data)
				if !strings.Contains(line, "code=504 reason=DEADLINE_EXCEEDED") {
					t.Fatalf("missing timeout summary: %s", line)
				}
				for _, field := range []string{"reason_code=50401", "error.metadata_keys=field", "error.metadata="} {
					if strings.Contains(line, field) != (tc.wantCode == 50401) {
						t.Errorf("unexpected %q in %s", field, line)
					}
				}
				if tc.wantCode == 504 && strings.Contains(line, "error.source=") {
					t.Errorf("discarded stack in %s", line)
				}
			})
		}
	}
}

func TestAccessLogsUseNormalizedCodeAndReason(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		code   string
		reason string
	}{
		{name: "canceled", err: context.Canceled, code: "499", reason: "CLIENT_CANCELED"},
		{name: "timeout", err: context.DeadlineExceeded, code: "504", reason: "DEADLINE_EXCEEDED"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger, path := newTestLogger(t)
			for _, wrap := range []middleware.Middleware{Server(logger, nil), Client(logger, nil)} {
				_, err := wrap(func(context.Context, any) (any, error) { return nil, tc.err })(t.Context(), nil)
				if !errors.Is(err, tc.err) {
					t.Fatalf("handler error = %v, want %v", err, tc.err)
				}
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Count(string(data), "code="+tc.code+" reason="+tc.reason+" ") != 2 {
				t.Fatalf("client and server logs must both include normalized code and reason: %s", data)
			}
		})
	}
}

func TestClientLogStatusPrefersReceivedProtocolState(t *testing.T) {
	for _, tc := range []struct {
		name   string
		kind   transport.Kind
		err    error
		code   int
		reason string
	}{
		{"delivered HTTP response with local timeout", transport.KindHTTP, foundationerrors.NewHTTPResponseError(503, "BUSY", "busy").WithCause(context.DeadlineExceeded), 503, "BUSY"},
		{"HTTP timeout before response", transport.KindHTTP, context.DeadlineExceeded, 504, "DEADLINE_EXCEEDED"},
		{"gRPC unavailable", transport.KindGRPC, status.Error(codes.Unavailable, "bad connection"), 503, "UNAVAILABLE"},
		{"gRPC permission denied", transport.KindGRPC, status.Error(codes.PermissionDenied, "denied"), 403, "PERMISSION_DENIED"},
		{"gRPC cancellation", transport.KindGRPC, status.Error(codes.Canceled, "canceled"), 499, "CLIENT_CANCELED"},
		{"gRPC invalid business code", transport.KindGRPC, foundationerrors.New(0, "INVALID", "internal"), 500, "UNKNOWN"},
		{"gRPC success status attached to error", transport.KindGRPC, foundationerrors.New(200, "INVALID", "internal"), 500, "UNKNOWN"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := requestStatus(t.Context(), tc.err, true, tc.kind)
			if got.HTTPCode != tc.code || got.Reason != tc.reason {
				t.Fatalf("status = %d %s, want %d %s", got.HTTPCode, got.Reason, tc.code, tc.reason)
			}
		})
	}
}

func TestClientLogsIncompleteHTTPResponseAsFailure(t *testing.T) {
	for _, tc := range []struct {
		name     string
		wireCode int
		err      error
		fields   []string
	}{
		{name: "success headers", wireCode: http.StatusOK, err: io.ErrUnexpectedEOF,
			fields: []string{"code=500 ", "reason=UNKNOWN ", "http.status_code=200 ", "result=failure"}},
		{name: "error headers and read timeout", wireCode: 499, err: foundationerrors.New(499, "", "closed").WithCause(context.DeadlineExceeded),
			fields: []string{"code=504 ", "reason=DEADLINE_EXCEEDED ", "http.status_code=499 ", "result=failure"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger, path := newTestLogger(t)
			ctx := transport.NewClientContext(t.Context(), &testHTTPTransport{})
			ctx = foundationhttp.TrackResponseStatus(ctx, false)
			_, err := Client(logger, nil)(func(ctx context.Context, _ any) (any, error) {
				foundationhttp.RecordResponseStatus(ctx, tc.wireCode)
				return nil, tc.err
			})(ctx, nil)
			if err != tc.err {
				t.Fatalf("handler error changed: %v", err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			for _, field := range tc.fields {
				if !strings.Contains(string(data), field) {
					t.Fatalf("missing %q in access log: %s", field, data)
				}
			}
		})
	}
}

func TestClientAttemptCompletionBelongsToCurrentCall(t *testing.T) {
	logger, path := newTestLogger(t)
	ctx, complete := WithClientAttempt(t.Context(), 2)
	ctx = transport.NewClientContext(ctx, &testGRPCTransport{operation: "/test/Outer"})
	client := Client(logger, nil)
	inner := client(func(context.Context, any) (any, error) { return "reply", nil })
	outer := client(func(ctx context.Context, req any) (any, error) {
		ctx = transport.NewClientContext(ctx, &testGRPCTransport{operation: "/test/Inner"})
		return inner(ctx, req)
	})
	if reply, err := outer(ctx, nil); reply != "reply" || err != nil {
		t.Fatalf("reply=%v error=%v", reply, err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	line := string(data)
	if !strings.Contains(line, "operation=/test/Inner ") || !strings.Contains(line, "attempt=1 attempts=1 result=success") || strings.Contains(line, "operation=/test/Outer ") {
		t.Fatalf("only the nested call should have logged a result: %s", line)
	}
	complete(true)
	data, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	line = string(data[len(line):])
	if !strings.Contains(line, "operation=/test/Outer ") || !strings.Contains(line, "attempt=2 attempts=2 result=success") {
		t.Fatalf("missing the outer call's final attempt: %s", line)
	}
}

type testGRPCTransport struct {
	operation string
}

func (*testGRPCTransport) Kind() transport.Kind            { return transport.KindGRPC }
func (*testGRPCTransport) Endpoint() string                { return "grpc://localhost" }
func (t *testGRPCTransport) Operation() string             { return t.operation }
func (*testGRPCTransport) RequestHeader() transport.Header { return nil }
func (*testGRPCTransport) ReplyHeader() transport.Header   { return nil }

func TestFrameworkAccessLogsAtDebug(t *testing.T) {
	logger, path := newTestLogger(t)
	logger = logger.WithLevel(kratoslog.LevelDebug)
	const check = healthpb.Health_Check_FullMethodName
	serving := &healthpb.HealthCheckResponse{Status: healthpb.HealthCheckResponse_SERVING}
	tests := []struct {
		name      string
		operation string
		client    bool
		reply     any
		err       error
		wantLevel string
		wantField string
	}{
		{name: "serving", operation: check, reply: serving},
		{name: "not serving", operation: check, reply: &healthpb.HealthCheckResponse{Status: healthpb.HealthCheckResponse_NOT_SERVING}, wantLevel: "INFO", wantField: "health.status=NOT_SERVING"},
		{name: "unknown status", operation: check, reply: &healthpb.HealthCheckResponse{}, wantLevel: "INFO", wantField: "health.status=UNKNOWN"},
		{name: "rpc error", operation: check, err: status.Error(codes.NotFound, "unknown service"), wantLevel: "INFO", wantField: "code=404"},
		{name: "client check", operation: check, client: true, reply: serving, wantLevel: "INFO", wantField: "result=success"},
		{name: "reflection", operation: "/grpc.reflection.v1.ServerReflection/ServerReflectionInfo", wantLevel: "DEBUG"},
		{name: "business check", operation: "/wallet_service.WalletService/Check", reply: serving, wantLevel: "INFO"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			tr := &testGRPCTransport{operation: test.operation}
			ctx, wrap := transport.NewServerContext(t.Context(), tr), Server(logger, nil)
			if test.client {
				ctx, wrap = transport.NewClientContext(t.Context(), tr), Client(logger, nil)
			}
			reply, err := wrap(func(context.Context, any) (any, error) { return test.reply, test.err })(ctx, nil)
			if reply != test.reply || err != test.err {
				t.Fatalf("handler result changed: %v, %v", reply, err)
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			line := string(after[len(before):])
			if test.wantLevel == "" {
				if line != "" {
					t.Fatalf("unexpected access log: %s", line)
				}
				return
			}
			if !strings.HasPrefix(line, test.wantLevel+" ") || !strings.Contains(line, "operation="+test.operation) || !strings.Contains(line, test.wantField) {
				t.Fatalf("want %s access log with %q, got %q", test.wantLevel, test.wantField, line)
			}
		})
	}
}

// backgroundTransport 是带可写请求头的 gRPC 传输替身。
type backgroundTransport struct {
	testGRPCTransport
	header backgroundHeader
}

func (t *backgroundTransport) RequestHeader() transport.Header { return t.header }

type backgroundHeader map[string][]string

func (h backgroundHeader) Get(key string) string {
	if values := h[key]; len(values) > 0 {
		return values[0]
	}
	return ""
}
func (h backgroundHeader) Set(key, value string)      { h[key] = []string{value} }
func (h backgroundHeader) Add(key, value string)      { h[key] = append(h[key], value) }
func (h backgroundHeader) Values(key string) []string { return h[key] }
func (h backgroundHeader) Keys() []string {
	keys := []string{}
	for key := range h {
		keys = append(keys, key)
	}
	return keys
}

// 后台周期性调用成功时两端的访问摘要都降为 Debug，标记随请求头传给下游；失败照常按 Info 记录。
func TestBackgroundCallsLogSuccessAtDebugOnBothSides(t *testing.T) {
	logger, path := newTestLogger(t)
	const operation = "/base_service.BaseService/GetCurrencyInfos"
	written := func(run func()) string {
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		run()
		after, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(after[len(before):])
	}
	failure := errors.New("upstream unavailable")

	// 客户端：标记的调用写入请求头，成功不记 Info，失败照常记录；未标记的调用不写头。
	client := Client(logger, nil)
	header := backgroundHeader{}
	marked := transport.NewClientContext(request.WithBackground(context.Background()), &backgroundTransport{testGRPCTransport: testGRPCTransport{operation: operation}, header: header})
	if logs := written(func() { _, _ = client(func(context.Context, any) (any, error) { return nil, nil })(marked, nil) }); logs != "" {
		t.Fatalf("background client success logged at info: %s", logs)
	}
	if got := header.Values(BackgroundHeader); len(got) != 1 || got[0] != "1" {
		t.Fatalf("background header = %v", got)
	}
	if logs := written(func() { _, _ = client(func(context.Context, any) (any, error) { return nil, failure })(marked, nil) }); !strings.Contains(logs, "operation="+operation) {
		t.Fatalf("background client failure not logged: %s", logs)
	}
	plainHeader := backgroundHeader{}
	plain := transport.NewClientContext(context.Background(), &backgroundTransport{testGRPCTransport: testGRPCTransport{operation: operation}, header: plainHeader})
	if logs := written(func() { _, _ = client(func(context.Context, any) (any, error) { return nil, nil })(plain, nil) }); !strings.Contains(logs, "operation="+operation) || len(plainHeader) != 0 {
		t.Fatalf("ordinary client call must log at info without the header: %s %v", logs, plainHeader)
	}

	// 服务端：收到单值 1 时成功不记 Info，并把标记带入处理上下文；失败、多值与其他取值照常记录。
	server := Server(logger, nil)
	for _, tc := range []struct {
		name    string
		values  []string
		err     error
		wantLog bool
	}{
		{"marked success", []string{"1"}, nil, false},
		{"marked failure", []string{"1"}, failure, true},
		{"duplicated header", []string{"1", "1"}, nil, true},
		{"other value", []string{"true"}, nil, true},
		{"unmarked", nil, nil, true},
	} {
		incoming := backgroundHeader{}
		if tc.values != nil {
			incoming[BackgroundHeader] = tc.values
		}
		ctx := transport.NewServerContext(context.Background(), &backgroundTransport{testGRPCTransport: testGRPCTransport{operation: operation}, header: incoming})
		handlerBackground := false
		logs := written(func() {
			_, _ = server(func(ctx context.Context, _ any) (any, error) {
				handlerBackground = request.IsBackground(ctx)
				return nil, tc.err
			})(ctx, nil)
		})
		if got := strings.Contains(logs, "operation="+operation); got != tc.wantLog {
			t.Fatalf("%s: info access log written=%v, want %v: %s", tc.name, got, tc.wantLog, logs)
		}
		if wantMark := len(tc.values) == 1 && tc.values[0] == "1"; handlerBackground != wantMark {
			t.Fatalf("%s: handler background=%v, want %v", tc.name, handlerBackground, wantMark)
		}
	}
}
