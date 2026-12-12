package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	kratoshttp "github.com/go-kratos/kratos/v2/transport/http"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/proto/kratos_foundation_pb/config_pb"
	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/protobuf/proto"
)

func TestManagementRouteIsolationAndMethods(t *testing.T) {
	config := proto.CloneOf(defaultConfig)
	config.Http.Metrics.Disable = proto.Bool(true)
	config.Http.Health.Disable = proto.Bool(true)
	config.Http.PathPrefix = proto.String("/api")
	business := kratoshttp.NewServer()
	business.Handler = http.NotFoundHandler()
	probe := func(handler http.Handler, method, path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(method, path, nil))
		return w
	}
	spec := NewSpec()
	sendStatus := func(status int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }
	}
	spec.Management().Handle("GET", "/routes", sendStatus(200)).
		Handle("POST", "/routes", sendStatus(202)).
		Handle("GET", "/other", sendStatus(200)).
		Handle("HEAD", "/other", sendStatus(204))
	extras, endpoints, err := configureMonitoring(config, business, configuredHealth(config, spec), testMetricsProvider{registry: prometheus.NewRegistry()}, spec.management.routes)
	if err != nil || len(extras) != 1 {
		t.Fatalf("listeners = %d, err = %v", len(extras), err)
	}
	if len(endpoints) != 4 || endpoints[0].listener != ":8001" || endpoints[0].service != "management" {
		t.Fatalf("endpoints = %+v", endpoints)
	}
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{"GET", "/routes", 200}, {"GET", "/routes?format=json", 200}, {"POST", "/routes", 202},
		{"HEAD", "/routes", 200}, {"HEAD", "/other", 204}, {"DELETE", "/routes", 405},
		{"GET", "/routes/", 404}, {"GET", "/api/routes", 404}, {"GET", "/metrics", 404},
	} {
		got := probe(extras[0], tc.method, tc.path)
		if got.Code != tc.want || (tc.want == 405 && got.Header().Get("Allow") != "GET, HEAD, POST") {
			t.Errorf("%s %s = %d, Allow = %q", tc.method, tc.path, got.Code, got.Header().Get("Allow"))
		}
	}
	if got := probe(business, "GET", "/routes"); got.Code != http.StatusNotFound {
		t.Fatalf("management route on business port = %d", got.Code)
	}
}

func TestManagementRejectsInvalidDeclarationsAndListenerConflicts(t *testing.T) {
	handler := http.NotFoundHandler()
	for _, tc := range []struct {
		name, method, path, addr string
		handler                  http.Handler
		duplicate                bool
		want                     string
	}{
		{"empty method", "", "/a", ":8001", handler, false, "method"},
		{"invalid method", "G ET", "/a", ":8001", handler, false, "method"},
		{"relative path", "GET", "routes", ":8001", handler, false, "path"},
		{"query", "GET", "/a?", ":8001", handler, false, "path"},
		{"nil handler", "GET", "/a", ":8001", nil, false, "nil"},
		{"nil func", "GET", "/a", ":8001", http.HandlerFunc(nil), false, "nil"},
		{"nil pointer", "GET", "/a", ":8001", (*http.ServeMux)(nil), false, "nil management handler for GET /a"},
		{"non-nil pointer", "GET", "/a", ":8001", http.NewServeMux(), false, ""},
		{"duplicate", "GET", "/a", ":8001", handler, true, "duplicate"},
		{"empty address", "GET", "/a", "", handler, false, "dedicated"},
		{"business address", "GET", "/a", ":8000", handler, false, "dedicated"},
		{"invalid address", "GET", "/a", "bad", handler, false, "addr"},
		{"metrics", "POST", "/metrics", ":8001", handler, false, "conflicts with metrics"},
		{"readiness", "GET", "/readyz", ":8001", handler, false, "conflicts with health"},
		{"pprof subtree", "GET", "/debug/pprof/heap", ":8001", handler, false, "conflicts with pprof"},
		{"health on different listener", "GET", "/readyz", ":8002", handler, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := proto.CloneOf(defaultConfig)
			config.Http.Metrics.Addr = proto.String(tc.addr)
			config.Http.Pprof = &config_pb.HttpServerOption_Pprof{Enable: proto.Bool(true), Addr: proto.String(":8001")}
			spec := NewSpec()
			spec.Management().Handle(tc.method, tc.path, tc.handler)
			if tc.duplicate {
				spec.Management().Handle(tc.method, tc.path, tc.handler)
			}
			_, _, err := configureMonitoring(config, kratoshttp.NewServer(), configuredHealth(config, spec), testMetricsProvider{registry: prometheus.NewRegistry()}, spec.management.routes)
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}
