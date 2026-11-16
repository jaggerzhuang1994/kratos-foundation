package client_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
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
	for _, code := range []int{200, 200, 201, 204, 404, 503} {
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
	// 默认 operation 是脱敏后的路径：/notify/123 记为 notify/{id}，查询串不进标签
	want := map[string]float64{
		"http /merchant-callback/notify/{id} 200": 2, "http /merchant-callback/notify/{id} 201": 1, "http /merchant-callback/notify/{id} 204": 1,
		"http /merchant-callback/notify/{id} 404": 1, "http /merchant-callback/notify/{id} 503": 1,
	}
	for key, value := range want {
		if got[key] != value {
			t.Errorf("%s = %v, want %v (all: %v)", key, got[key], value, got)
		}
	}
	if len(got) != len(want) {
		t.Errorf("unexpected series: %v", got)
	}
	if n := histogramCount(t, provider, "/merchant-callback/notify/{id}"); n != 6 {
		t.Errorf("duration samples = %d, want 6", n)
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
		t.Fatalf("empty operation and empty path should fall back to method: %v", clientRequests(t, provider))
	}

	for _, name := range []string{"", " node", "a/b", "bad\xff"} {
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

// 默认 operation 取 URL 路径并逐段脱敏：ID、地址、密钥类的段不进标签，方法名、固定路径保留。
func TestInstrumentHTTPSanitizesDefaultPath(t *testing.T) {
	cases := []struct {
		name, method, path, want string
	}{
		{"root falls back to method", http.MethodPost, "/", "POST"},
		{"fixed path kept", http.MethodGet, "/api/v3/ticker/price", "api/v3/ticker/price"},
		{"numeric id", http.MethodGet, "/orders/123456/items", "orders/{id}/items"},
		{"uuid", http.MethodGet, "/tasks/3f2504e0-4f89-11d3-9a0c-0305e82c3301", "tasks/{id}"},
		{"evm tx hash", http.MethodGet, "/tx/0x45ffd48fa48a1710a8db53adc80cdaec0fe4924e2490cef6336dcc0ad705768c", "tx/{id}"},
		{"api key in path", http.MethodPost, "/v2/k3yWith1Digits0000", "v2/{token}"},
		{"tron address", http.MethodGet, "/v1/accounts/TLyqzVGLV1srkB7dToTAEqgDSfPtXRJZYH", "v1/accounts/{token}"},
		{"long opaque without digit", http.MethodGet, "/hook/abcdefghijklmnopqrstuvwxyzABCDEF", "hook/{token}"},
		{"method name kept", http.MethodPost, "/rpc/getBlockByNumber", "rpc/getBlockByNumber"},
		{"trailing slash trimmed", http.MethodGet, "/status/", "status"},
	}
	provider := instrumentProvider(t)
	next := roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})
	rt, err := client.InstrumentHTTP(provider, next, client.HTTPInstrumentation{Name: "node"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, _ := http.NewRequest(tc.method, "http://node.invalid"+tc.path+"?apikey=secret", nil)
			if _, err := rt.RoundTrip(req); err != nil {
				t.Fatal(err)
			}
			key := "http /node/" + tc.want + " 200"
			if got := clientRequests(t, provider)[key]; got != 1 {
				t.Fatalf("%s = %v, all: %v", key, got, clientRequests(t, provider))
			}
		})
	}
	for key := range clientRequests(t, provider) {
		if strings.Contains(key, "secret") || strings.Contains(key, "k3yWith1Digits") || strings.Contains(key, "TLyqz") {
			t.Fatalf("sensitive value leaked into operation: %s", key)
		}
	}
}

// 显式 Operation 优先于路径，原样使用。
func TestInstrumentHTTPExplicitOperationWins(t *testing.T) {
	provider := instrumentProvider(t)
	next := roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})
	rt, err := client.InstrumentHTTP(provider, next, client.HTTPInstrumentation{
		Name:      "merchant-callback",
		Operation: func(r *http.Request) string { return r.Method },
	})
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPost, "https://merchant.example/any/path/987", nil)
	if _, err := rt.RoundTrip(req); err != nil {
		t.Fatal(err)
	}
	if got := clientRequests(t, provider)["http /merchant-callback/POST 200"]; got != 1 {
		t.Fatalf("explicit operation ignored: %v", clientRequests(t, provider))
	}
}

// 每一跳都按原始状态码登记：http.Client 跟随重定向时 302 与最终的 304 各记一次，不能被改写成 200 或 5xx。
func TestInstrumentHTTPRecordsRedirectHopsWithRawStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/old" {
			http.Redirect(w, r, "/new", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusNotModified)
	}))
	t.Cleanup(server.Close)
	provider := instrumentProvider(t)
	rt, err := client.InstrumentHTTP(provider, server.Client().Transport, client.HTTPInstrumentation{Name: "site"})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := (&http.Client{Transport: rt}).Get(server.URL + "/old")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotModified {
		t.Fatalf("status = %d, want 304 after redirect", resp.StatusCode)
	}
	got := clientRequests(t, provider)
	for key := range got {
		if strings.HasSuffix(key, " 500") {
			t.Fatalf("redirect or 304 recorded as failure: %v", got)
		}
	}
	if got["http /site/old 302"] != 1 || got["http /site/new 304"] != 1 || len(got) != 2 {
		t.Fatalf("redirect hops = %v, want old 302 and new 304 each recorded once", got)
	}
}

type idleCloser struct {
	http.RoundTripper
	closed int
}

func (c *idleCloser) CloseIdleConnections() { c.closed++ }

// http.Client.CloseIdleConnections 要能穿过包装关闭底层连接池（go-ethereum rpc 客户端 Close 时会调用）。
func TestInstrumentHTTPForwardsCloseIdleConnections(t *testing.T) {
	next := &idleCloser{RoundTripper: http.DefaultTransport}
	rt, err := client.InstrumentHTTP(instrumentProvider(t), next, client.HTTPInstrumentation{Name: "node"})
	if err != nil {
		t.Fatal(err)
	}
	(&http.Client{Transport: rt}).CloseIdleConnections()
	if next.closed != 1 {
		t.Fatalf("CloseIdleConnections forwarded %d times, want 1", next.closed)
	}
}

// 较短的字母数字编号与非法 UTF-8 的段也要脱敏，避免序列数随订单号增长、标签值不合法。
func TestInstrumentHTTPSanitizesShortIDsAndInvalidUTF8(t *testing.T) {
	provider := instrumentProvider(t)
	next := roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})
	rt, err := client.InstrumentHTTP(provider, next, client.HTTPInstrumentation{Name: "shop"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ raw, want string }{
		{"/orders/ORD20261115/detail", "orders/{id}/detail"},
		{"/v1/report/2026-11-15", "v1/report/{id}"},
		{"/files/%ff%fe", "files/{token}"},
		{"/v2/eth2/status", "v2/eth2/status"},
	} {
		req, _ := http.NewRequest(http.MethodGet, "http://shop.invalid"+tc.raw, nil)
		if _, err := rt.RoundTrip(req); err != nil {
			t.Fatal(err)
		}
		key := "http /shop/" + tc.want + " 200"
		if got := clientRequests(t, provider)[key]; got != 1 {
			t.Errorf("%s: %s = %v, all: %v", tc.raw, key, got, clientRequests(t, provider))
		}
	}
}

// Operation 返回非法 UTF-8 时替换掉坏字节：否则整个注册表采集失败，进程的 /metrics 整页不可用。
func TestInstrumentHTTPOperationInvalidUTF8KeepsMetricsScrapable(t *testing.T) {
	provider := instrumentProvider(t)
	next := roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})
	rt, err := client.InstrumentHTTP(provider, next, client.HTTPInstrumentation{
		Name:      "node",
		Operation: func(*http.Request) string { return "rpc\xff" },
	})
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPost, "http://node.invalid/", nil)
	if _, err := rt.RoundTrip(req); err != nil {
		t.Fatal(err)
	}
	if got := clientRequests(t, provider)["http /node/rpc? 200"]; got != 1 {
		t.Fatalf("invalid UTF-8 operation not replaced: %v", clientRequests(t, provider))
	}
}
