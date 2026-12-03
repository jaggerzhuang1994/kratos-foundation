package server

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v2/transport"
	kratoshttp "github.com/go-kratos/kratos/v2/transport/http"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/internal/testconfig"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/proto/kratos_foundation_pb/config_pb"
	"github.com/prometheus/client_golang/prometheus"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/protobuf/proto"
)

func TestMonitoringListenerPlacementAndRouteIsolation(t *testing.T) {
	for _, tt := range []struct {
		name, metricsAddr, healthAddr string
		disabled                      bool
		extras                        int
		mainMetrics, mainHealth       bool
	}{
		{name: "default", mainMetrics: true, mainHealth: true},
		{name: "same business address", metricsAddr: "127.0.0.1:8000", healthAddr: "127.0.0.1:8000", mainMetrics: true, mainHealth: true},
		{name: "metrics separate", metricsAddr: "127.0.0.1:9001", extras: 1, mainHealth: true},
		{name: "health separate", healthAddr: "127.0.0.1:9001", extras: 1, mainMetrics: true},
		{name: "shared monitoring", metricsAddr: "127.0.0.1:9001", healthAddr: "127.0.0.1:9001", extras: 1},
		{name: "two monitoring listeners", metricsAddr: "127.0.0.1:9001", healthAddr: "127.0.0.1:9002", extras: 2},
		{name: "business disabled defaults", disabled: true},
		{name: "business disabled explicit", disabled: true, metricsAddr: "127.0.0.1:8000", healthAddr: "127.0.0.1:8000", extras: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			config := proto.CloneOf(defaultConfig)
			config.Http.Addr = proto.String("127.0.0.1:8000")
			config.Http.Metrics.Addr = proto.String(tt.metricsAddr)
			config.Http.Health.Addr = proto.String(tt.healthAddr)
			var business HTTPServer
			if !tt.disabled {
				business = kratoshttp.NewServer()
				business.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/orders" {
						w.WriteHeader(204)
					} else {
						w.WriteHeader(404)
					}
				})
			}
			health := configuredHealth(config, NewSpec())
			health.applicationReady = func() bool { return true }
			extras, _, err := configureMonitoring(config, business, health, testMetricsProvider{registry: prometheus.NewRegistry()}, nil)
			if err != nil || len(extras) != tt.extras {
				t.Fatalf("extras=%d err=%v", len(extras), err)
			}
			probe := func(srv HTTPServer, path string, expected bool) {
				t.Helper()
				response := httptest.NewRecorder()
				srv.ServeHTTP(response, httptest.NewRequest("GET", path, nil))
				if (response.Code == 200) != expected {
					t.Fatalf("%s=%d expected mounted=%v", path, response.Code, expected)
				}
			}
			if business != nil {
				probe(business, "/metrics", tt.mainMetrics)
				probe(business, "/readyz", tt.mainHealth)
			}
			for i, srv := range extras {
				hasMetrics := tt.metricsAddr != "" && (i == 0)
				hasHealth := tt.healthAddr != "" && (tt.metricsAddr == "" || tt.metricsAddr == tt.healthAddr || i == 1)
				probe(srv.HTTPServer, "/metrics", hasMetrics)
				probe(srv.HTTPServer, "/readyz", hasHealth)
				probe(srv.HTTPServer, "/orders", false)
			}
		})
	}
}

func TestMonitoringRejectsInvalidAddressesAndSharedPaths(t *testing.T) {
	for _, addr := range []string{"localhost", "http://localhost:9001", "host:-1", "host:65536", "host:http", " host:123", "bad host:123"} {
		if _, err := canonicalMonitoringAddr(addr); err == nil {
			t.Fatalf("accepted %q", addr)
		}
	}
	for _, pair := range [][2]string{{"0.0.0.0:08000", ":8000"}, {"[0:0:0:0:0:0:0:1]:9001", "[::1]:9001"}} {
		got, err := canonicalMonitoringAddr(pair[0])
		if err != nil || got != pair[1] {
			t.Fatalf("%q => %q %v", pair[0], got, err)
		}
	}
	config := proto.CloneOf(defaultConfig)
	health := configuredHealth(config, NewSpec())
	health.config.LivenessPath = "/metrics"
	business := kratoshttp.NewServer()
	provider := testMetricsProvider{registry: prometheus.NewRegistry()}
	if _, _, err := configureMonitoring(config, business, health, provider, nil); err == nil {
		t.Fatal("shared path accepted")
	}
	health.config.Addr = "127.0.0.1:9001"
	if _, _, err := configureMonitoring(config, business, health, provider, nil); err != nil {
		t.Fatalf("different listeners may use same path: %v", err)
	}
	for _, kind := range []string{"metrics", "health"} {
		config := proto.CloneOf(defaultConfig)
		health := configuredHealth(config, NewSpec())
		if kind == "metrics" {
			config.Http.Metrics.Addr = proto.String("invalid")
		} else {
			health.config.Addr = "invalid"
		}
		if _, _, err := configureMonitoring(config, business, health, provider, nil); err == nil {
			t.Fatalf("invalid %s address accepted", kind)
		}
	}
	config.Http.Metrics.Path = proto.String("bad")
	if _, _, err := configureMonitoring(config, business, configuredHealth(config, NewSpec()), provider, nil); err == nil {
		t.Fatal("invalid metrics path accepted")
	}
}

func TestManagementHTTPRunsAndStopsExemptFromRegistration(t *testing.T) {
	config := proto.CloneOf(defaultConfig)
	config.Http.Disable, config.Grpc.Disable = proto.Bool(true), proto.Bool(true)
	config.Http.Metrics.Addr = proto.String("127.0.0.1:0")
	config.Http.Health.Addr = proto.String("127.0.0.1:0")
	spec := NewSpec()
	spec.Management().Handle(http.MethodGet, "/management/routes", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	runtime, cleanup, err := NewRuntime(testconfig.New(t, "server", config), newRuntimeTestLogger(t), testMetricsProvider{registry: prometheus.NewRegistry()}, runtimeTestTracingProvider{provider: tracenoop.NewTracerProvider()}, spec)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	runtime.SetReadinessSource(func() bool { return true })
	servers := runtime.ManagementServers()
	if len(servers) != 1 {
		t.Fatalf("servers=%d", len(servers))
	}
	if exempt, ok := servers[0].(interface{ RegistrationExempt() bool }); !ok || !exempt.RegistrationExempt() {
		t.Fatal("management port is not exempt from service registration")
	}
	endpoint, err := servers[0].(transport.Endpointer).Endpoint()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- servers[0].Start(context.Background()) }()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := servers[0].Stop(ctx); err != nil {
			t.Error(err)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-ctx.Done():
			t.Error("management server did not stop")
		}
	}()
	client := &http.Client{Timeout: time.Second}
	defer client.CloseIdleConnections()
	for _, path := range []string{"/healthz", "/readyz", "/metrics", "/management/routes"} {
		response, err := client.Get(endpoint.String() + path)
		if err != nil {
			t.Fatal(err)
		}
		if err := response.Body.Close(); err != nil {
			t.Fatal(err)
		}
		if response.StatusCode != 200 {
			t.Fatalf("%s=%d", path, response.StatusCode)
		}
	}
}

func TestManagementBindFailureIsReturned(t *testing.T) {
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := occupied.Close(); err != nil {
			t.Error(err)
		}
	}()
	config := proto.CloneOf(defaultConfig)
	config.Http.Metrics.Addr = proto.String(occupied.Addr().String())
	extras, _, err := configureMonitoring(config, nil, configuredHealth(config, NewSpec()), testMetricsProvider{registry: prometheus.NewRegistry()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	management := newManagementRuntime(withStopLifecycle(extras[0], 0, nil, configuredHealth(config, NewSpec())))
	if err := management.Start(context.Background()); err == nil || !errors.Is(err, syscall.EADDRINUSE) {
		t.Fatalf("bind error=%v", err)
	}
}

// pprof 默认关闭；开启后只能挂在独立管理端口，落到业务监听时构造失败。
func TestMonitoringPprofRequiresDedicatedListener(t *testing.T) {
	business := kratoshttp.NewServer()
	business.Handler = http.NotFoundHandler()
	newConfig := func(metricsAddr, pprofAddr string, enable bool) componentConfig {
		config := proto.CloneOf(defaultConfig)
		config.Http.Addr = proto.String("127.0.0.1:8000")
		config.Http.Metrics.Addr = proto.String(metricsAddr)
		config.Http.Health.Addr = proto.String(metricsAddr)
		config.Http.Pprof = &config_pb.HttpServerOption_Pprof{Enable: proto.Bool(enable), Addr: proto.String(pprofAddr)}
		return config
	}
	configure := func(config componentConfig) ([]*httpRuntime, []registeredEndpoint, error) {
		health := configuredHealth(config, NewSpec())
		return configureMonitoring(config, business, health, testMetricsProvider{registry: prometheus.NewRegistry()}, nil)
	}
	get := func(handler http.Handler, path string) int {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
		return recorder.Code
	}
	for _, tc := range []struct{ name, metricsAddr, pprofAddr string }{
		{"metrics on business listener", "", ""},
		{"pprof on business address", "127.0.0.1:9001", "127.0.0.1:8000"},
	} {
		if _, _, err := configure(newConfig(tc.metricsAddr, tc.pprofAddr, true)); err == nil || !strings.Contains(err.Error(), "dedicated management address") {
			t.Fatalf("%s: err = %v", tc.name, err)
		}
	}
	extras, endpoints, err := configure(newConfig("127.0.0.1:9001", "", true))
	if err != nil || len(extras) != 1 {
		t.Fatalf("extras=%d err=%v", len(extras), err)
	}
	if code := get(extras[0].Handler, "/debug/pprof/goroutine?debug=1"); code != http.StatusOK {
		t.Fatalf("pprof on management listener = %d", code)
	}
	if code := get(business.Handler, "/debug/pprof/"); code != http.StatusNotFound {
		t.Fatalf("pprof leaked to business listener = %d", code)
	}
	found := false
	for _, endpoint := range endpoints {
		found = found || (endpoint.service == "pprof" && endpoint.listener == "127.0.0.1:9001")
	}
	if !found {
		t.Fatalf("pprof endpoint not reported: %+v", endpoints)
	}
	extras, _, err = configure(newConfig("127.0.0.1:9001", "", false))
	if err != nil || get(extras[0].Handler, "/debug/pprof/") != http.StatusNotFound {
		t.Fatalf("pprof enabled by default: %v", err)
	}
}
