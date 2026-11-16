package server

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	kratoshttp "github.com/go-kratos/kratos/v2/transport/http"
	tracenoop "go.opentelemetry.io/otel/trace/noop"

	"github.com/jaggerzhuang1994/kratos-foundation/v2/internal/testconfig"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/appinfo"
	foundationerrors "github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/errors"
	foundationmetrics "github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/metrics"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/proto/kratos_foundation_pb/config_pb"
)

// 服务端请求指标记录实际写出的状态码：业务路由在中间件返回后用 ctx.Result / Response 写出的 201、204 不再记成 200。
func TestHTTPServerMetricsRecordWrittenStatus(t *testing.T) {
	provider, closeProvider, err := foundationmetrics.NewProvider(appinfo.New("server-status-test"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeProvider)
	spec := NewSpec()
	var handler HTTPServer
	spec.HTTP().Register(func(srv HTTPServer) error {
		handler = srv
		route := srv.Route("/items")
		call := func(ctx kratoshttp.Context, fail bool) (any, error) {
			return ctx.Middleware(func(context.Context, any) (any, error) {
				if fail {
					return nil, foundationerrors.New(http.StatusConflict, "ITEM_EXISTS", "item exists")
				}
				return map[string]string{"id": "1"}, nil
			})(ctx, nil)
		}
		route.POST("/created", func(ctx kratoshttp.Context) error {
			reply, err := call(ctx, false)
			if err != nil {
				return err
			}
			return ctx.Result(http.StatusCreated, reply)
		})
		route.DELETE("/gone", func(ctx kratoshttp.Context) error {
			if _, err := call(ctx, false); err != nil {
				return err
			}
			ctx.Response().WriteHeader(http.StatusNoContent)
			return nil
		})
		route.POST("/conflict", func(ctx kratoshttp.Context) error {
			_, err := call(ctx, true)
			return err
		})
		return nil
	})
	manager := testconfig.New(t, "server", &config_pb.Server{Http: &config_pb.HttpServerOption{}})
	_, cleanup, err := NewRuntime(manager, newRuntimeTestLogger(t), provider,
		runtimeTestTracingProvider{provider: tracenoop.NewTracerProvider()}, spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	for _, call := range []struct {
		method, path string
		status       int
	}{
		{http.MethodPost, "/items/created", http.StatusCreated},
		{http.MethodDelete, "/items/gone", http.StatusNoContent},
		{http.MethodPost, "/items/conflict", http.StatusConflict},
	} {
		req, _ := http.NewRequestWithContext(t.Context(), call.method, server.URL+call.path, strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != call.status {
			t.Fatalf("%s %s status=%d want %d", call.method, call.path, resp.StatusCode, call.status)
		}
	}

	families, err := provider.PrometheusGatherer().Gather()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]float64{}
	for _, family := range families {
		if family.GetName() != "server_requests_code_total" {
			continue
		}
		for _, m := range family.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			got[labels["operation"]+" "+labels["code"]] += m.GetCounter().GetValue()
		}
	}
	for _, key := range []string{"/items/created 201", "/items/gone 204", "/items/conflict 409"} {
		if got[key] != 1 {
			t.Errorf("%s = %v, all: %v", key, got[key], got)
		}
	}
	for key := range got {
		if strings.HasSuffix(key, " 200") {
			t.Fatalf("written status rewritten to 200: %v", got)
		}
	}
}

type fakeHijacker struct {
	*httptest.ResponseRecorder
	hijacked bool
}

func (f *fakeHijacker) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	f.hijacked = true
	return nil, nil, nil
}

// statusRecorder 只记录第一次的最终状态码，Flush / Hijack / Unwrap 原样转发，WebSocket 与流式响应不受影响。
func TestStatusRecorderForwardsWriterCapabilities(t *testing.T) {
	t.Run("default 200 on write", func(t *testing.T) {
		recorder := &statusRecorder{ResponseWriter: httptest.NewRecorder()}
		if recorder.written() != http.StatusOK {
			t.Fatal("nothing written should report 200")
		}
		_, _ = recorder.Write([]byte("ok"))
		recorder.WriteHeader(http.StatusTeapot)
		if recorder.written() != http.StatusOK {
			t.Fatalf("status after body = %d, want 200", recorder.written())
		}
	})
	t.Run("informational then final", func(t *testing.T) {
		recorder := &statusRecorder{ResponseWriter: httptest.NewRecorder()}
		recorder.WriteHeader(http.StatusEarlyHints)
		recorder.WriteHeader(http.StatusAccepted)
		if recorder.written() != http.StatusAccepted {
			t.Fatalf("status = %d, want final 202", recorder.written())
		}
	})
	t.Run("flush", func(t *testing.T) {
		underlying := httptest.NewRecorder()
		recorder := &statusRecorder{ResponseWriter: underlying}
		recorder.Flush()
		if !underlying.Flushed || recorder.written() != http.StatusOK {
			t.Fatalf("flushed=%v status=%d", underlying.Flushed, recorder.written())
		}
	})
	t.Run("hijack", func(t *testing.T) {
		underlying := &fakeHijacker{ResponseRecorder: httptest.NewRecorder()}
		recorder := &statusRecorder{ResponseWriter: underlying}
		if _, _, err := recorder.Hijack(); err != nil || !underlying.hijacked {
			t.Fatalf("hijack err=%v forwarded=%v", err, underlying.hijacked)
		}
		if recorder.written() != http.StatusSwitchingProtocols {
			t.Fatalf("status after hijack = %d, want 101", recorder.written())
		}
		if _, _, err := (&statusRecorder{ResponseWriter: httptest.NewRecorder()}).Hijack(); err == nil {
			t.Fatal("hijack without support should fail")
		}
	})
	t.Run("unwrap", func(t *testing.T) {
		underlying := httptest.NewRecorder()
		recorder := &statusRecorder{ResponseWriter: underlying}
		if recorder.Unwrap() != underlying {
			t.Fatal("unwrap must return the underlying writer")
		}
		if err := http.NewResponseController(recorder).Flush(); err != nil || !underlying.Flushed {
			t.Fatalf("response controller flush err=%v flushed=%v", err, underlying.Flushed)
		}
	})
}
