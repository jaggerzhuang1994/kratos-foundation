package client_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/go-kratos/kratos/v2/transport"
	stdgrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/appinfo"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/client"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/metrics"
)

func instrumentProvider(t *testing.T) metrics.Provider {
	t.Helper()
	provider, cleanup, err := metrics.NewProvider(appinfo.New("client-instrument-test"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	return provider
}

// clientRequests 采集一次指标，返回 client_requests_code_total 按 "kind operation code" 汇总的计数。
func clientRequests(t *testing.T, provider metrics.Provider) map[string]float64 {
	t.Helper()
	families, err := provider.PrometheusGatherer().Gather()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]float64{}
	for _, family := range families {
		if family.GetName() != "client_requests_code_total" {
			continue
		}
		for _, m := range family.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			got[labels["kind"]+" "+labels["operation"]+" "+labels["code"]] += m.GetCounter().GetValue()
		}
	}
	return got
}

// histogramCount 返回 client_requests_seconds 指定 operation 的样本数。
func histogramCount(t *testing.T, provider metrics.Provider, operation string) uint64 {
	t.Helper()
	families, err := provider.PrometheusGatherer().Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() != "client_requests_seconds" {
			continue
		}
		for _, m := range family.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "operation" && l.GetValue() == operation {
					return m.GetHistogram().GetSampleCount()
				}
			}
		}
	}
	return 0
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestInstrumentHTTPRecordsStatusAndKeepsResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		code, _ := strconv.Atoi(r.URL.Query().Get("code"))
		w.WriteHeader(code)
	}))
	t.Cleanup(server.Close)
	provider := instrumentProvider(t)
	rt, err := client.InstrumentHTTP(provider, server.Client().Transport, client.HTTPInstrumentation{Name: "merchant-callback"})
	if err != nil {
		t.Fatal(err)
	}
	httpClient := &http.Client{Transport: rt}
	for _, code := range []int{200, 200, 404, 503} {
		resp, err := httpClient.Post(server.URL+"/notify/123?code="+strconv.Itoa(code), "application/json", nil)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != code {
			t.Fatalf("status = %d, want original %d", resp.StatusCode, code)
		}
	}
	got := clientRequests(t, provider)
	want := map[string]float64{"http /merchant-callback/POST 200": 2, "http /merchant-callback/POST 404": 1, "http /merchant-callback/POST 503": 1}
	for key, value := range want {
		if got[key] != value {
			t.Errorf("%s = %v, want %v (all: %v)", key, got[key], value, got)
		}
	}
	if len(got) != len(want) {
		t.Errorf("unexpected series: %v", got)
	}
	if n := histogramCount(t, provider, "/merchant-callback/POST"); n != 4 {
		t.Errorf("duration samples = %d, want 4", n)
	}
}

func TestInstrumentHTTPNormalizesTransportErrors(t *testing.T) {
	provider := instrumentProvider(t)
	cases := []struct {
		name string
		err  error
		code string
	}{
		{"canceled", context.Canceled, "499"},
		{"deadline", context.DeadlineExceeded, "504"},
		{"refused", errors.New("dial tcp: connection refused"), "500"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			next := roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, tc.err })
			rt, err := client.InstrumentHTTP(provider, next, client.HTTPInstrumentation{
				Name:      "eth-node",
				Operation: func(*http.Request) string { return tc.name },
			})
			if err != nil {
				t.Fatal(err)
			}
			req, _ := http.NewRequest(http.MethodPost, "http://node.invalid/", nil)
			if _, err := rt.RoundTrip(req); !errors.Is(err, tc.err) {
				t.Fatalf("error = %v, want original %v", err, tc.err)
			}
			if got := clientRequests(t, provider)["http /eth-node/"+tc.name+" "+tc.code]; got != 1 {
				t.Fatalf("code %s count = %v, all: %v", tc.code, got, clientRequests(t, provider))
			}
		})
	}
}

func TestInstrumentHTTPDefaultsAndValidation(t *testing.T) {
	provider := instrumentProvider(t)
	// next 为 nil 时用 http.DefaultTransport，可以直接发请求
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(server.Close)
	rt, err := client.InstrumentHTTP(provider, nil, client.HTTPInstrumentation{Name: "exchange", Operation: func(*http.Request) string { return "" }})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := (&http.Client{Transport: rt}).Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if got := clientRequests(t, provider)["http /exchange/GET 200"]; got != 1 {
		t.Fatalf("empty operation should fall back to method: %v", clientRequests(t, provider))
	}

	for _, name := range []string{"", " node", "a/b"} {
		if _, err := client.InstrumentHTTP(provider, nil, client.HTTPInstrumentation{Name: name}); err == nil {
			t.Errorf("name %q accepted", name)
		}
		if _, err := client.InstrumentGRPC(provider, name); err == nil {
			t.Errorf("grpc name %q accepted", name)
		}
	}
}

func TestInstrumentGRPCRecordsStatus(t *testing.T) {
	provider := instrumentProvider(t)
	interceptor, err := client.InstrumentGRPC(provider, "tron-node")
	if err != nil {
		t.Fatal(err)
	}
	conn, err := stdgrpc.NewClient("passthrough:///tron.invalid:50051", stdgrpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	const method = "/protocol.Wallet/GetNowBlock"
	for _, want := range []error{nil, status.Error(codes.NotFound, "missing"), status.Error(codes.Unavailable, "down")} {
		invoker := func(ctx context.Context, _ string, _, _ any, _ *stdgrpc.ClientConn, _ ...stdgrpc.CallOption) error {
			// 实际调用拿到的是调用方原始 ctx，不带只给指标中间件用的 Transporter
			if _, ok := transport.FromClientContext(ctx); ok {
				t.Error("invoker received instrumentation transporter")
			}
			return want
		}
		if got := interceptor(context.Background(), method, nil, nil, conn, invoker); !errors.Is(got, want) {
			t.Fatalf("error = %v, want original %v", got, want)
		}
	}
	got := clientRequests(t, provider)
	// 状态码经与 Factory 客户端相同的错误归一化：NotFound 为 404；没有结构化详情的 Unavailable 归为 500，与 Factory 客户端的 client_requests_* 一致
	for _, key := range []string{"grpc /tron-node/protocol.Wallet/GetNowBlock 200", "grpc /tron-node/protocol.Wallet/GetNowBlock 404", "grpc /tron-node/protocol.Wallet/GetNowBlock 500"} {
		if got[key] != 1 {
			t.Errorf("%s = %v, all: %v", key, got[key], got)
		}
	}
}
