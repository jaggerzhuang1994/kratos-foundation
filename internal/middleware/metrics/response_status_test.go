package metrics

import (
	"context"
	"errors"
	"io"
	"net/http"
	"testing"

	"github.com/go-kratos/kratos/v2/middleware"
	"github.com/go-kratos/kratos/v2/transport"
	kratoshttp "github.com/go-kratos/kratos/v2/transport/http"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	foundationhttp "github.com/jaggerzhuang1994/kratos-foundation/v2/internal/transport/http"
	foundationerrors "github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/errors"
	foundationmetrics "github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/metrics"
)

// codesOf 返回指定计数器按 "operation code" 汇总的值。
func codesOf(t *testing.T, provider foundationmetrics.Provider, name string) map[string]float64 {
	t.Helper()
	families, err := provider.PrometheusGatherer().Gather()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]float64{}
	for _, family := range families {
		if family.GetName() != name {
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
	return got
}

// gRPC 两端的 code 为状态名：对端返回的状态原样记录；框架错误按其 gRPC 状态；没有状态的本地错误先归一化再换算。
func TestGRPCCodeUsesStatusName(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"ok", nil, "OK"},
		{"remote not found", status.Error(codes.NotFound, "missing"), "NotFound"},
		{"remote unavailable", status.Error(codes.Unavailable, "down"), "Unavailable"},
		{"framework error", foundationerrors.New(http.StatusTooManyRequests, "LIMITED", "slow down"), "ResourceExhausted"},
		{"business code without grpc mapping", foundationerrors.New(422, "VALIDATOR", "invalid"), "Unknown"},
		{"canceled", context.Canceled, "Canceled"},
		{"deadline", context.DeadlineExceeded, "DeadlineExceeded"},
		{"plain error", errors.New("private failure"), "Internal"},
	}
	for _, side := range []string{"server", "client"} {
		for _, tc := range cases {
			t.Run(side+"/"+tc.name, func(t *testing.T) {
				provider := testProvider(t)
				var mw middleware.Middleware
				var err error
				ctx := context.Background()
				if side == "server" {
					mw, err = Server(provider, nil)
					ctx = transport.NewServerContext(ctx, operationTransport{operation: "/pkg.Svc/Get"})
				} else {
					mw, err = Client(provider, nil)
					ctx = transport.NewClientContext(ctx, operationTransport{operation: "/pkg.Svc/Get"})
				}
				if err != nil {
					t.Fatal(err)
				}
				if _, got := mw(func(context.Context, any) (any, error) { return nil, tc.err })(ctx, nil); got != tc.err {
					t.Fatalf("error changed: %v", got)
				}
				name := "server_requests_code_total"
				if side == "client" {
					name = "client_requests_code_total"
				}
				if got := codesOf(t, provider, name); got["/pkg.Svc/Get "+tc.want] != 1 || len(got) != 1 {
					t.Fatalf("codes = %v, want %s", got, tc.want)
				}
			})
		}
	}
}

func TestClientMetricKeepsNativeStatusAndSharedReason(t *testing.T) {
	err := status.Error(codes.Unavailable, "upstream unavailable")
	state := foundationerrors.ClientStatus(err, transport.KindGRPC, 0)
	if code, reason := statusLabels(transport.KindGRPC, state); code != "Unavailable" || reason != "UNAVAILABLE" {
		t.Fatalf("gRPC labels = %s/%s, want Unavailable/UNAVAILABLE", code, reason)
	}
}

func TestClientMetricKeepsReceivedHTTPStatusOnBodyFailure(t *testing.T) {
	state := foundationerrors.ClientStatus(io.ErrUnexpectedEOF, transport.KindHTTP, http.StatusOK)
	if code, reason := statusLabels(transport.KindHTTP, state); code != "200" || reason != "UNKNOWN" {
		t.Fatalf("HTTP labels = %s/%s, want 200/UNKNOWN", code, reason)
	}
}

// HTTP 客户端：传输层登记的原始状态码优先于错误推导；重试时每次尝试各记自己的状态码，外层逻辑调用记最后一次。
func TestClientHTTPUsesReceivedStatus(t *testing.T) {
	provider := testProvider(t)
	requests, err := Client(provider, nil)
	if err != nil {
		t.Fatal(err)
	}
	calls, err := ClientCalls(provider, nil)
	if err != nil {
		t.Fatal(err)
	}
	attempts := []int{http.StatusServiceUnavailable, http.StatusCreated}
	attempt := 0
	// 模拟传输层：每次尝试收到一个响应；第一次 503 被 Invoke 转成错误，第二次 201 成功
	transportCall := func(ctx context.Context, _ any) (any, error) {
		code := attempts[attempt]
		attempt++
		foundationhttp.RecordResponseStatus(ctx, code)
		if code >= 400 {
			return nil, foundationerrors.New(code, "UNAVAILABLE", "try again")
		}
		return "ok", nil
	}
	perAttempt := requests(transportCall)
	retry := func(ctx context.Context, req any) (any, error) {
		if _, err := perAttempt(ctx, req); err == nil {
			return nil, errors.New("first attempt should fail")
		}
		return perAttempt(ctx, req)
	}
	ctx := transport.NewClientContext(context.Background(), httpOperation{&kratoshttp.Transport{}})
	if _, err := calls(retry)(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if got := codesOf(t, provider, "client_requests_code_total"); got["/node/rpc 503"] != 1 || got["/node/rpc 201"] != 1 || len(got) != 2 {
		t.Fatalf("per attempt codes = %v", got)
	}
	if got := codesOf(t, provider, "client_calls_code_total"); got["/node/rpc 201"] != 1 || len(got) != 1 {
		t.Fatalf("logical call codes = %v", got)
	}
}

// HTTP 服务端：有延迟记录时等 Finish 传入实际写出的状态码；Finish 传 0 时退回错误推导；Finish 早于中间件返回时立即提交。
func TestServerHTTPDefersUntilWritten(t *testing.T) {
	cases := []struct {
		name         string
		finishFirst  bool
		written      int
		handlerError error
		want         string
	}{
		{"written status", false, http.StatusCreated, nil, "201"},
		{"unknown written falls back to error", false, 0, foundationerrors.New(http.StatusConflict, "EXISTS", "exists"), "409"},
		{"finished before middleware returned", true, http.StatusAccepted, nil, "202"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			provider := testProvider(t)
			mw, err := Server(provider, nil)
			if err != nil {
				t.Fatal(err)
			}
			ctx, record := WithDeferredRecord(transport.NewServerContext(context.Background(), httpOperation{&kratoshttp.Transport{}}))
			handler := mw(func(context.Context, any) (any, error) {
				if tc.finishFirst {
					record.Finish(tc.written)
				}
				return nil, tc.handlerError
			})
			_, _ = handler(ctx, nil)
			if !tc.finishFirst {
				if got := codesOf(t, provider, "server_requests_code_total"); len(got) != 0 {
					t.Fatalf("recorded before response finished: %v", got)
				}
				record.Finish(tc.written)
			}
			record.Finish(http.StatusTeapot) // 重复调用不生效
			if got := codesOf(t, provider, "server_requests_code_total"); got["/node/rpc "+tc.want] != 1 || len(got) != 1 {
				t.Fatalf("codes = %v, want %s", got, tc.want)
			}
		})
	}
}
