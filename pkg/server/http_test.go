package server

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/appinfo"
	foundationmetrics "github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/metrics"
	"google.golang.org/protobuf/proto"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	kratosmetadata "github.com/go-kratos/kratos/v2/metadata"
	"github.com/go-kratos/kratos/v2/middleware"
	"github.com/go-kratos/kratos/v2/transport"
	kratoshttp "github.com/go-kratos/kratos/v2/transport/http"
	"github.com/gorilla/mux"
	deadlinecontext "github.com/jaggerzhuang1994/kratos-foundation/v2/internal/deadline"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/internal/testconfig"
	foundationerrors "github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/errors"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/proto/kratos_foundation_pb/config_pb"
	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/protobuf/types/known/durationpb"
)

func TestHandleHTTPUsesRequestMiddlewareAndResponseEncoder(t *testing.T) {
	type requestKey struct{}
	const operation = "/files/{id}"

	spec := NewSpec()
	spec.HTTP().Register(HandleHTTP(http.MethodPost, operation, func(request *http.Request) (any, error) {
		if got := request.Context().Value(requestKey{}); got != "upload" {
			t.Fatalf("middleware context value = %v, want upload", got)
		}
		if got := request.Header.Get("X-Middleware"); got != "replaced" {
			t.Fatalf("middleware request header = %q, want replaced", got)
		}
		info, ok := transport.FromServerContext(request.Context())
		if !ok || info.Operation() != operation {
			t.Fatalf("transport operation = %q, want %q", info.Operation(), operation)
		}
		return mux.Vars(request)["id"], nil
	}))

	server := kratoshttp.NewServer(
		kratoshttp.ResponseEncoder(func(w http.ResponseWriter, _ *http.Request, reply any) error {
			w.WriteHeader(http.StatusCreated)
			_, err := w.Write([]byte("encoded:" + reply.(string)))
			return err
		}),
		kratoshttp.Middleware(func(next middleware.Handler) middleware.Handler {
			return func(ctx context.Context, req any) (any, error) {
				request, ok := req.(*http.Request)
				if !ok {
					t.Fatalf("middleware request has type %T, want *http.Request", req)
				}
				ctx = context.WithValue(ctx, requestKey{}, "upload")
				request = request.Clone(ctx)
				request.Header.Set("X-Middleware", "replaced")
				return next(ctx, request)
			}
		}),
	)
	if err := spec.http.registrations[0].endpoint(server); err != nil {
		t.Fatal(err)
	}

	response := httptest.NewRecorder()
	server.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/files/42", nil))
	if response.Code != http.StatusCreated || response.Body.String() != "encoded:42" {
		t.Fatalf(
			"response = (%d, %q), want (%d, %q)",
			response.Code,
			response.Body.String(),
			http.StatusCreated,
			"encoded:42",
		)
	}
}

func TestHandleHTTPEncodesMiddlewareReply(t *testing.T) {
	var handlerCalled bool
	spec := NewSpec()
	spec.HTTP().Register(HandleHTTP(http.MethodGet, "/cached", func(*http.Request) (any, error) {
		handlerCalled = true
		return nil, nil
	}))

	server := kratoshttp.NewServer(kratoshttp.Middleware(func(middleware.Handler) middleware.Handler {
		return func(context.Context, any) (any, error) {
			return map[string]string{"source": "middleware"}, nil
		}
	}))
	if err := spec.http.registrations[0].endpoint(server); err != nil {
		t.Fatal(err)
	}

	response := httptest.NewRecorder()
	server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/cached", nil))
	var reply map[string]string
	if err := json.Unmarshal(response.Body.Bytes(), &reply); err != nil {
		t.Fatalf("decode middleware reply: %v", err)
	}
	if handlerCalled || reply["source"] != "middleware" {
		t.Fatalf("handler called = %t, reply = %v", handlerCalled, reply)
	}
}

func TestHandleHTTPReturnsErrorsToHTTPEncoder(t *testing.T) {
	wantErr := errors.New("upload failed")
	var encodedErr error
	spec := NewSpec()
	spec.HTTP().Register(HandleHTTP(http.MethodPost, "/upload", func(*http.Request) (any, error) {
		return nil, wantErr
	}))

	server := kratoshttp.NewServer(kratoshttp.ErrorEncoder(func(w http.ResponseWriter, _ *http.Request, err error) {
		encodedErr = err
		w.WriteHeader(http.StatusTeapot)
	}))
	if err := spec.http.registrations[0].endpoint(server); err != nil {
		t.Fatal(err)
	}

	response := httptest.NewRecorder()
	server.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/upload", nil))
	if !errors.Is(encodedErr, wantErr) || response.Code != http.StatusTeapot {
		t.Fatalf("encoded error = %v, status = %d", encodedErr, response.Code)
	}
}

func TestHandleHTTPWriterWritesCustomResponse(t *testing.T) {
	type requestKey struct{}
	const operation = "/files/{id}"

	spec := NewSpec()
	spec.HTTP().Register(HandleHTTPWriter(
		http.MethodPost,
		operation,
		func(w http.ResponseWriter, request *http.Request) error {
			if got := request.Context().Value(requestKey{}); got != "upload" {
				t.Fatalf("middleware context value = %v, want upload", got)
			}
			w.Header().Set("X-Handler", "writer")
			w.WriteHeader(http.StatusAccepted)
			_, err := w.Write([]byte(mux.Vars(request)["id"]))
			return err
		},
	))

	server := kratoshttp.NewServer(kratoshttp.Middleware(func(next middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			request := req.(*http.Request)
			ctx = context.WithValue(ctx, requestKey{}, "upload")
			return next(ctx, request.Clone(ctx))
		}
	}))
	if err := spec.http.registrations[0].endpoint(server); err != nil {
		t.Fatal(err)
	}

	response := httptest.NewRecorder()
	server.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/files/42", nil))
	if response.Code != http.StatusAccepted {
		t.Fatalf("response status = %d, want %d", response.Code, http.StatusAccepted)
	}
	if response.Body.String() != "42" || response.Header().Get("X-Handler") != "writer" {
		t.Fatalf(
			"response body and header = (%q, %q), want (%q, %q)",
			response.Body.String(),
			response.Header().Get("X-Handler"),
			"42",
			"writer",
		)
	}
}

func TestHandleHTTPWriterReturnsErrorsToHTTPEncoder(t *testing.T) {
	wantErr := errors.New("writer failed")
	var encodedErr error
	spec := NewSpec()
	spec.HTTP().Register(HandleHTTPWriter(http.MethodPost, "/writer", func(http.ResponseWriter, *http.Request) error {
		return wantErr
	}))

	server := kratoshttp.NewServer(kratoshttp.ErrorEncoder(func(w http.ResponseWriter, _ *http.Request, err error) {
		encodedErr = err
		w.WriteHeader(http.StatusTeapot)
	}))
	if err := spec.http.registrations[0].endpoint(server); err != nil {
		t.Fatal(err)
	}

	response := httptest.NewRecorder()
	server.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/writer", nil))
	if !errors.Is(encodedErr, wantErr) || response.Code != http.StatusTeapot {
		t.Fatalf("encoded error = %v, status = %d", encodedErr, response.Code)
	}
}

func TestHandleHTTPWriterEncodesMiddlewareReply(t *testing.T) {
	var handlerCalled bool
	spec := NewSpec()
	spec.HTTP().Register(HandleHTTPWriter(
		http.MethodGet,
		"/cached-writer",
		func(http.ResponseWriter, *http.Request) error {
			handlerCalled = true
			return nil
		},
	))

	server := kratoshttp.NewServer(kratoshttp.Middleware(func(middleware.Handler) middleware.Handler {
		return func(context.Context, any) (any, error) {
			return map[string]string{"source": "middleware"}, nil
		}
	}))
	if err := spec.http.registrations[0].endpoint(server); err != nil {
		t.Fatal(err)
	}

	response := httptest.NewRecorder()
	server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/cached-writer", nil))
	var reply map[string]string
	if err := json.Unmarshal(response.Body.Bytes(), &reply); err != nil {
		t.Fatalf("decode middleware reply: %v", err)
	}
	if handlerCalled || reply["source"] != "middleware" {
		t.Fatalf("handler called = %t, reply = %v", handlerCalled, reply)
	}
}

func TestHTTPAndWebSocketRoutesFollowSpecRegistrationOrder(t *testing.T) {
	spec := NewSpec()
	spec.HTTP().
		Register(HandleHTTP(http.MethodGet, "/first", func(*http.Request) (any, error) { return nil, nil })).
		WebSocket("/socket", testSocketHandler{}).
		Register(HandleHTTP(http.MethodGet, "/last", func(*http.Request) (any, error) { return nil, nil }))

	server, err := newHTTPServer(nil, nil, spec, newRuntimeTestLogger(t), newTestWebSocketHub(t))
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	if err := server.WalkRoute(func(route kratoshttp.RouteInfo) error {
		paths = append(paths, route.Path)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(paths, ","), "/first,/socket,/last"; got != want {
		t.Fatalf("route order = %q, want %q", got, want)
	}
}

// TestIntegrationHTTPRoutes 验证正式构造链、路由选项、业务中间件及错误编码器的组合契约。
func TestIntegrationHTTPRoutes(t *testing.T) {
	t.Setenv("APP_ENV", "prod")
	type request struct {
		Name string `json:"name"`
		Mode string `json:"mode"`
	}
	type requestKey struct{}
	spec := NewSpec()
	var handler HTTPServer
	spec.HTTP().Option(kratoshttp.PathPrefix("/v1"))
	spec.HTTP().Middleware(func(next middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			return next(context.WithValue(ctx, requestKey{}, "orders"), req)
		}
	})
	spec.HTTP().Register(func(srv HTTPServer) error {
		handler = srv
		srv.Route("/orders").POST("/", func(ctx kratoshttp.Context) error {
			var input request
			if err := ctx.Bind(&input); err != nil {
				return err
			}
			// 原生 Route handler 须显式调用 Middleware，保持与生成 HTTP handler 一致。
			reply, err := ctx.Middleware(func(callCtx context.Context, req any) (any, error) {
				input := req.(*request)
				switch input.Mode {
				case "business-error":
					return nil, foundationerrors.New(http.StatusConflict, "ORDER_EXISTS", "order already exists").
						WithReasonCode(40901).WithHTTPHeaders(http.Header{"Retry-After": {"3"}})
				case "unexpected-error":
					return nil, errors.New("internal storage location /private/order.db")
				case "panic":
					panic("private panic details")
				case "context":
					md, _ := kratosmetadata.FromServerContext(callCtx)
					deadlineInfo, _ := deadlinecontext.InfoFromContext(callCtx)
					return map[string]any{
						"tenant":          md.Get("x-md-tenant"),
						"trace_id":        trace.SpanContextFromContext(callCtx).TraceID().String(),
						"deadline_source": string(deadlineInfo.Source),
					}, nil
				}
				return map[string]any{"name": input.Name, "module": callCtx.Value(requestKey{})}, nil
			})(ctx, &input)
			if err != nil {
				return err
			}
			return ctx.Result(http.StatusCreated, reply)
		})
		return nil
	})
	// PathPrefix 原生 option 逐层创建子路由，因此代码前缀与配置前缀叠加。
	manager := testconfig.New(t, "server", &config_pb.Server{Http: &config_pb.HttpServerOption{
		PathPrefix: strp("/configured"),
	}})
	runtime, cleanup, err := NewRuntime(manager, newRuntimeTestLogger(t),
		testMetricsProvider{registry: prometheus.NewRegistry()},
		runtimeTestTracingProvider{provider: tracenoop.NewTracerProvider()}, spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	if httpRuntime, grpcRuntime := runtime.Servers(); httpRuntime == nil || grpcRuntime != nil {
		t.Fatalf("protocol selection: HTTP=%v gRPC=%v", httpRuntime, grpcRuntime)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client := server.Client()
	client.Timeout = runtimeTestTimeout
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	for _, test := range []struct {
		name, method, path, body string
		status                   int
		reason                   string
	}{
		{"json with middleware", http.MethodPost, "/configured/v1/orders", `{"name":"订单甲"}`, http.StatusCreated, ""},
		{"v1 context contract", http.MethodPost, "/configured/v1/orders", `{"mode":"context"}`, http.StatusCreated, ""},
		{"empty JSON object", http.MethodPost, "/configured/v1/orders", `{}`, http.StatusCreated, ""},
		{"business error", http.MethodPost, "/configured/v1/orders", `{"mode":"business-error"}`, http.StatusConflict, "ORDER_EXISTS"},
		{"unknown error redacted", http.MethodPost, "/configured/v1/orders", `{"mode":"unexpected-error"}`, http.StatusInternalServerError, "UNKNOWN"},
		{"panic recovered", http.MethodPost, "/configured/v1/orders", `{"mode":"panic"}`, http.StatusInternalServerError, "UNKNOWN"},
		{"malformed JSON", http.MethodPost, "/configured/v1/orders", `{"name":`, http.StatusBadRequest, ""},
		{"method not allowed", http.MethodGet, "/configured/v1/orders", "", http.StatusMethodNotAllowed, ""},
		{"missing configured prefix", http.MethodPost, "/v1/orders", `{}`, http.StatusNotFound, ""},
		{"strict slash redirect", http.MethodPost, "/configured/v1/orders/", `{}`, http.StatusMovedPermanently, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), test.method, server.URL+test.path, strings.NewReader(test.body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			if strings.Contains(test.body, `"mode":"context"`) {
				req.Header.Set("x-md-tenant", "acme%2Blegacy")
				req.Header.Set("traceparent", "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01")
			}
			response, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
			if err != nil {
				t.Fatal(err)
			}
			if response.StatusCode != test.status {
				t.Fatalf("status=%d want=%d body=%s", response.StatusCode, test.status, body)
			}
			if strings.Contains(string(body), "/private/order.db") || strings.Contains(string(body), "private panic details") || strings.Contains(string(body), `"err_stack"`) {
				t.Fatalf("internal error leaked: %s", body)
			}
			if test.status == http.StatusMovedPermanently {
				if response.Header.Get("Location") != "/configured/v1/orders" {
					t.Fatalf("redirect=%q", response.Header.Get("Location"))
				}
			}
			if test.status == http.StatusCreated || test.reason != "" {
				var result map[string]any
				if err := json.Unmarshal(body, &result); err != nil {
					t.Fatal(err)
				}
				if test.status == http.StatusCreated {
					var input request
					if err := json.Unmarshal([]byte(test.body), &input); err != nil {
						t.Fatal(err)
					}
					if input.Mode == "context" {
						if result["tenant"] != "acme+legacy" || result["trace_id"] != "0af7651916cd43dd8448eb211c80319c" || result["deadline_source"] != string(deadlinecontext.SourceFallback) {
							t.Fatalf("v1 HTTP context observed by v2 server=%v", result)
						}
					} else if result["name"] != input.Name || result["module"] != "orders" {
						t.Fatalf("response=%v", result)
					}
				} else if result["reason"] != test.reason {
					t.Fatalf("reason=%v want=%s", result["reason"], test.reason)
				}
				if test.status == http.StatusConflict && (result["code"] != float64(40901) || response.Header.Get("Retry-After") != "3") {
					t.Fatalf("business error contract: body=%s headers=%v", body, response.Header)
				}
			}
		})
	}
}

// 业务 HTTP 默认限制读取请求头与空闲连接时长，配置可覆盖。
func TestHTTPServerConnectionTimeouts(t *testing.T) {
	spec := NewSpec()
	spec.HTTP()
	server, err := newHTTPServer(nil, nil, spec, newRuntimeTestLogger(t), newTestWebSocketHub(t))
	if err != nil {
		t.Fatal(err)
	}
	if server.ReadHeaderTimeout != 10*time.Second || server.IdleTimeout != 120*time.Second {
		t.Fatalf("default timeouts = %v / %v", server.ReadHeaderTimeout, server.IdleTimeout)
	}
	config := &config_pb.Server{Http: &config_pb.HttpServerOption{ReadHeaderTimeout: durationpb.New(2 * time.Second), IdleTimeout: durationpb.New(30 * time.Second)}}
	server, err = newHTTPServer(config, nil, spec, newRuntimeTestLogger(t), newTestWebSocketHub(t))
	if err != nil {
		t.Fatal(err)
	}
	if server.ReadHeaderTimeout != 2*time.Second || server.IdleTimeout != 30*time.Second {
		t.Fatalf("configured timeouts = %v / %v", server.ReadHeaderTimeout, server.IdleTimeout)
	}
}

// pkg/server 导入了 net/http/pprof（会在 DefaultServeMux 注册剖析端点）；业务端口仍回退 DefaultServeMux，但不暴露 /debug/pprof。
func TestHTTPServerDoesNotExposeDefaultMuxPprof(t *testing.T) {
	original := http.DefaultServeMux
	http.DefaultServeMux = http.NewServeMux()
	t.Cleanup(func() { http.DefaultServeMux = original })
	http.DefaultServeMux.Handle("/", original)
	http.DefaultServeMux.HandleFunc("/foundation-test-default-mux", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	spec := NewSpec()
	spec.HTTP()
	server, err := newHTTPServer(nil, nil, spec, newRuntimeTestLogger(t), newTestWebSocketHub(t))
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]int{"/debug/pprof/": http.StatusNotFound, "/debug/pprof/heap": http.StatusNotFound, "/debug/pprof": http.StatusNotFound, "/foundation-test-default-mux": http.StatusTeapot} {
		recorder := httptest.NewRecorder()
		server.Handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
		if recorder.Code != want {
			t.Errorf("%s = %d, want %d", path, recorder.Code, want)
		}
	}
}

// 业务用 http.Filter 注册自己的 filter（如 CORS）时，框架的请求体上限与状态码记录仍然生效：
// http.Filter 是覆盖式选项，框架 filter 不再经由它注册，而是包在 Server Handler 的最外层。
func TestHTTPBusinessFilterKeepsFrameworkFilters(t *testing.T) {
	provider, closeProvider, err := foundationmetrics.NewProvider(appinfo.New("business-filter-test"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeProvider)
	spec := NewSpec()
	var handler HTTPServer
	spec.HTTP().Option(kratoshttp.Filter(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Business-Filter", "1")
			next.ServeHTTP(w, r)
		})
	}))
	spec.HTTP().Register(func(srv HTTPServer) error {
		handler = srv
		srv.Route("/items").POST("/", func(ctx kratoshttp.Context) error {
			var input map[string]any
			if err := ctx.Bind(&input); err != nil {
				return err
			}
			reply, err := ctx.Middleware(func(context.Context, any) (any, error) { return input, nil })(ctx, &input)
			if err != nil {
				return err
			}
			return ctx.Result(http.StatusCreated, reply)
		})
		return nil
	})
	manager := testconfig.New(t, "server", &config_pb.Server{Http: &config_pb.HttpServerOption{
		RequestBody: &config_pb.HttpServerOption_RequestBody{MaxBytes: proto.Int64(32)},
	}})
	_, cleanup, err := NewRuntime(manager, newRuntimeTestLogger(t), provider,
		runtimeTestTracingProvider{provider: tracenoop.NewTracerProvider()}, spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)

	post := func(body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/items", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, req)
		return recorder
	}
	if got := post(`{"name":"a"}`); got.Code != http.StatusCreated || got.Header().Get("X-Business-Filter") != "1" {
		t.Fatalf("small body: status=%d business filter=%q", got.Code, got.Header().Get("X-Business-Filter"))
	}
	if got := post(`{"name":"` + strings.Repeat("x", 64) + `"}`); got.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("request body limit dropped by business filter: status=%d", got.Code)
	}
	families, err := provider.PrometheusGatherer().Gather()
	if err != nil {
		t.Fatal(err)
	}
	created := 0.0
	for _, family := range families {
		if family.GetName() != "server_requests_code_total" {
			continue
		}
		for _, m := range family.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "code" && l.GetValue() == "201" {
					created += m.GetCounter().GetValue()
				}
			}
		}
	}
	if created != 1 {
		t.Fatalf("status recording dropped by business filter: code=201 count=%v", created)
	}
}
