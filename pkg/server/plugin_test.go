package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/jaggerzhuang1994/kratos-foundation/v2/internal/testconfig"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/plugin"
	"github.com/prometheus/client_golang/prometheus"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoregistry"
)

func TestPluginHTTPBindingsAndSnapshotIsolation(t *testing.T) {
	useHTTPMethodTestProto(t)
	config := proto.CloneOf(defaultConfig)
	config.Http.PathPrefix = proto.String("/api")
	spec := NewSpec()
	var got []plugin.Endpoint
	spec.Use(func(host plugin.Host) error {
		if len(host.GRPCServices()) != 0 {
			t.Fatal("HTTP-only service advertised as gRPC")
		}
		host.Endpoints()[0].Path = "/modified"
		return nil
	}, func(host plugin.Host) error {
		got = host.Endpoints()
		return nil
	})
	spec.HTTP().Register(HandleMethod(methodCancel, func(context.Context, *HTTPRequest) (any, error) { return nil, nil }),
		HandleHTTP("GET", "/manual", func(*http.Request) (any, error) { return nil, nil })).
		WebSocketMethod(methodJoin, runtimeHandshakeHandler{})
	_, cleanup, err := NewRuntime(testconfig.New(t, "server", config), newRuntimeTestLogger(t),
		testMetricsProvider{registry: prometheus.NewRegistry()}, runtimeTestTracingProvider{provider: tracenoop.NewTracerProvider()}, spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	var routes []string
	for _, endpoint := range got {
		entry := endpoint.Method + " " + endpoint.Path
		if endpoint.HTTPBinding != nil {
			entry += " " + string(endpoint.HTTPBinding.FullName())
		}
		if endpoint.Transport != "http" || endpoint.GRPCMethod != nil {
			t.Fatal(endpoint)
		}
		routes = append(routes, entry)
	}
	want := []string{
		"GET /api/manual",
		"GET /api/method-ws/join http_method_service.MethodService.Join",
		"GET /api/orders/{id}/cancel http_method_service.MethodService.Cancel",
		"POST /api/orders/{id}:cancel http_method_service.MethodService.Cancel",
	}
	if !reflect.DeepEqual(routes, want) {
		t.Fatalf("routes = %v, want %v", routes, want)
	}
}

func TestPluginHTTPBindingAmbiguousWithinService(t *testing.T) {
	files := new(protoregistry.Files)
	registerTestProto(t, files, "ambiguous/api.proto", "ambiguous", "Orders",
		testMethod{name: "First", rule: get("/orders")}, testMethod{name: "Second", rule: get("/orders")})
	snapshot := pluginEndpoints([]registeredEndpoint{{transport: "http", method: "GET", path: "/orders", serviceName: "ambiguous"}},
		"", newHTTPRouteIndex(files), nil)
	if len(snapshot) != 1 || snapshot[0].HTTPBinding != nil || snapshot[0].ServiceName != "ambiguous" {
		t.Fatal(snapshot)
	}
}

func TestPluginAssemblyFailureAndRetry(t *testing.T) {
	config := proto.CloneOf(defaultConfig)
	config.Http.Disable = proto.Bool(true)
	config.Http.Health.Disable = proto.Bool(true)
	config.Http.Metrics.Disable = proto.Bool(true)
	manager := testconfig.New(t, "server", config)
	logger := newRuntimeTestLogger(t)
	provider := testMetricsProvider{registry: prometheus.NewRegistry()}
	tracer := runtimeTestTracingProvider{provider: tracenoop.NewTracerProvider()}
	assemble := func(spec *Spec) (*Runtime, error) {
		rt, cleanup, err := NewRuntime(manager, logger, provider, tracer, spec)
		if cleanup != nil {
			t.Cleanup(cleanup)
		}
		return rt, err
	}
	rejected := errors.New("manifest invalid")
	reject := true
	called := 0
	spec := NewSpec().Use(func(host plugin.Host) error {
		if len(host.Endpoints()) != 0 {
			t.Fatal("unexpected business endpoints")
		}
		host.HandleManagement("GET", "/from-plugin", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
		if reject {
			return rejected
		}
		return nil
	}, func(plugin.Host) error { called++; return nil })
	if rt, err := assemble(spec); rt != nil || !errors.Is(err, rejected) || called != 0 {
		t.Fatalf("runtime=%v err=%v calls=%d", rt, err, called)
	}
	reject = false
	rt, err := assemble(spec)
	if err != nil || called != 1 {
		t.Fatalf("err=%v calls=%d", err, called)
	}
	recorder := httptest.NewRecorder()
	rt.management[0].Handler.ServeHTTP(recorder, httptest.NewRequest("GET", "/from-plugin", nil))
	if recorder.Code != http.StatusNoContent {
		t.Fatal(recorder.Code)
	}
	if other, err := assemble(NewSpec()); err != nil || len(other.ManagementServers()) != 0 {
		t.Fatalf("unrelated spec picked up plugin: %v", err)
	}
	if _, err := assemble(NewSpec().Use(nil)); err == nil {
		t.Fatal("nil plugin accepted")
	}
	spec.Management().Handle("GET", "/from-plugin", http.NotFoundHandler())
	if _, err := assemble(spec); err == nil || !strings.Contains(err.Error(), "duplicate management route") {
		t.Fatalf("duplicate: %v", err)
	}
}
