package metrics

import (
	"context"
	"errors"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v2/transport"
	kratoshttp "github.com/go-kratos/kratos/v2/transport/http"

	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/appinfo"
	foundationmetrics "github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/metrics"
)

// clientSeries 返回 client_requests_code_total 与 client_requests_seconds 的全部序列（"指标名{标签}"）。
func clientSeries(t *testing.T, provider foundationmetrics.Provider) []string {
	t.Helper()
	families, err := provider.PrometheusGatherer().Gather()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, family := range families {
		if family.GetName() != "client_requests_code_total" && family.GetName() != "client_requests_seconds" {
			continue
		}
		for _, m := range family.GetMetric() {
			var labels []string
			for _, l := range m.GetLabel() {
				if strings.HasPrefix(l.GetName(), "otel_") {
					continue
				}
				labels = append(labels, l.GetName()+"="+l.GetValue())
			}
			out = append(out, family.GetName()+"{"+strings.Join(labels, ",")+"}")
		}
	}
	sort.Strings(out)
	return out
}

func testProvider(t *testing.T) foundationmetrics.Provider {
	t.Helper()
	provider, cleanup, err := foundationmetrics.NewProvider(appinfo.New("test"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	return provider
}

// httpOperation 是 operation 为 /node/rpc 的 HTTP 客户端 Transporter，用于对照 Client 中间件。
type httpOperation struct{ *kratoshttp.Transport }

func (httpOperation) Operation() string { return "/node/rpc" }

// 没有响应的同一错误经 Recorder 与 Client 中间件（HTTP）记录，得到完全相同的序列：两条路径落在同一组指标、同一套规则上。
func TestClientRecorderMatchesClientMiddleware(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"unknown", errors.New("dial tcp: connection refused")},
		{"canceled", context.Canceled},
		{"deadline", context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			middlewareProvider := testProvider(t)
			mw, err := Client(middlewareProvider, nil)
			if err != nil {
				t.Fatal(err)
			}
			ctx := transport.NewClientContext(context.Background(), httpOperation{&kratoshttp.Transport{}})
			_, _ = mw(func(context.Context, any) (any, error) { return nil, tc.err })(ctx, nil)

			recorderProvider := testProvider(t)
			recorder, err := NewClientRecorder(recorderProvider)
			if err != nil {
				t.Fatal(err)
			}
			recorder.RecordHTTP(context.Background(), "/node/rpc", 0, tc.err, time.Millisecond)

			viaMiddleware, viaRecorder := clientSeries(t, middlewareProvider), clientSeries(t, recorderProvider)
			if strings.Join(viaMiddleware, "\n") != strings.Join(viaRecorder, "\n") {
				t.Fatalf("series differ\nmiddleware:\n%s\nrecorder:\n%s", strings.Join(viaMiddleware, "\n"), strings.Join(viaRecorder, "\n"))
			}
		})
	}
}

// 收到响应时原样登记原始状态码（含 2xx 以外的成功码与 3xx）；err 非 nil 时忽略传入的状态码。
func TestClientRecorderKeepsRawStatusCode(t *testing.T) {
	provider := testProvider(t)
	recorder, err := NewClientRecorder(provider)
	if err != nil {
		t.Fatal(err)
	}
	for _, code := range []int{201, 204, 302, 304, 404, 503} {
		recorder.RecordHTTP(context.Background(), "/site/x", code, nil, time.Millisecond)
	}
	recorder.RecordHTTP(context.Background(), "/site/x", 200, context.DeadlineExceeded, time.Millisecond)
	got := strings.Join(clientSeries(t, provider), "\n")
	for _, code := range []string{"201", "204", "302", "304", "404", "503", "504"} {
		if !strings.Contains(got, "code="+code+",") {
			t.Errorf("code %s missing:\n%s", code, got)
		}
	}
	if strings.Contains(got, "code=200") || strings.Contains(got, "code=500") {
		t.Fatalf("raw status codes were rewritten:\n%s", got)
	}
}

// 同一 Provider 上中间件与 Recorder 记录相同标签时合并为一条序列（标签类型一致）；类型不一致会产生重复序列、采集报错。
func TestClientRecorderSharesSeriesWithMiddleware(t *testing.T) {
	provider := testProvider(t)
	mw, err := Client(provider, nil)
	if err != nil {
		t.Fatal(err)
	}
	recorder, err := NewClientRecorder(provider)
	if err != nil {
		t.Fatal(err)
	}
	ctx := transport.NewClientContext(context.Background(), httpOperation{&kratoshttp.Transport{}})
	_, _ = mw(func(context.Context, any) (any, error) { return nil, errors.New("refused") })(ctx, nil)
	recorder.RecordHTTP(context.Background(), "/node/rpc", 0, errors.New("refused"), time.Millisecond)
	families, err := provider.PrometheusGatherer().Gather()
	if err != nil {
		t.Fatalf("gather failed (duplicate series?): %v", err)
	}
	for _, family := range families {
		if family.GetName() != "client_requests_code_total" {
			continue
		}
		if len(family.GetMetric()) != 1 || family.GetMetric()[0].GetCounter().GetValue() != 2 {
			t.Fatalf("want one series with value 2, got %v", family.GetMetric())
		}
		return
	}
	t.Fatal("client_requests_code_total missing")
}
