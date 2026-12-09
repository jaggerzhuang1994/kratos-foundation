package client

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jaggerzhuang1994/kratos-foundation/v2/internal/observability"
	foundationhttp "github.com/jaggerzhuang1994/kratos-foundation/v2/internal/transport/http"
	foundationerrors "github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/errors"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/proto/kratos_foundation_pb/config_pb"
)

func TestRequestLifetimeClearsIntermediateRedirectStatus(t *testing.T) {
	ctx := foundationhttp.TrackResponseStatus(t.Context(), false)
	transport := roundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.URL.Path == "/final" {
			return nil, context.DeadlineExceeded
		}
		return &http.Response{
			StatusCode: http.StatusTemporaryRedirect,
			Header:     http.Header{"Location": {"/final"}},
			Body:       http.NoBody,
			Request:    request,
		}, nil
	})
	client := &http.Client{Transport: withRequestLifetime(t.Context(), transport)}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://upstream.invalid/start", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.Do(request)
	if response != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("unexpected redirect result: response=%v err=%v", response, err)
	}
	if got := foundationhttp.ReceivedStatus(ctx); got != 0 {
		t.Fatalf("failed redirect kept intermediate status %d", got)
	}
}

func TestRequestLifetimePreservesWritableBody(t *testing.T) {
	for _, writable := range []bool{false, true} {
		t.Run(map[bool]string{false: "read only", true: "writable"}[writable], func(t *testing.T) {
			var output strings.Builder
			body := io.NopCloser(strings.NewReader("response"))
			if writable {
				body = struct {
					io.ReadCloser
					io.Writer
				}{body, &output}
			}
			transport := withRequestLifetime(context.Background(), roundTripFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: http.StatusSwitchingProtocols, Body: body}, nil
			}))
			request, err := http.NewRequest(http.MethodGet, "http://example.test", nil)
			if err != nil {
				t.Fatal(err)
			}
			response, err := transport.RoundTrip(request)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			writer, ok := response.Body.(io.Writer)
			if ok != writable {
				t.Fatalf("body writable = %v, want %v", ok, writable)
			}
			if writable {
				if _, err := writer.Write([]byte("request")); err != nil {
					t.Fatal(err)
				}
				if output.String() != "request" {
					t.Fatalf("write not forwarded: %q", output.String())
				}
			}
			if got, err := io.ReadAll(response.Body); err != nil || string(got) != "response" {
				t.Fatalf("read = %q, %v", got, err)
			}
		})
	}
}

func TestClosingHTTPLifetimeCancelsErrorBodyWithoutChangingCallerContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := foundationhttp.TrackResponseStatus(t.Context(), false)
		lifetime, closeLifetime := context.WithCancel(t.Context())
		defer closeLifetime()
		transport := withRequestLifetime(lifetime, roundTripFunc(func(request *http.Request) (*http.Response, error) {
			body, writer := io.Pipe()
			context.AfterFunc(request.Context(), func() {
				if err := writer.CloseWithError(request.Context().Err()); err != nil {
					t.Error(err)
				}
			})
			return &http.Response{StatusCode: http.StatusForbidden, Status: "403 Forbidden", Body: body}, nil
		}))
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://upstream.invalid/", nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := transport.RoundTrip(request)
		if err != nil {
			t.Fatal(err)
		}
		closeLifetime()
		err = foundationhttp.Decoder()(ctx, response)
		if !errors.Is(err, context.Canceled) || ctx.Err() != nil || foundationerrors.HTTPResponseReceived(err) {
			t.Fatalf("read error=%v caller error=%v", err, ctx.Err())
		}
		if statusCode := foundationhttp.ReceivedStatus(ctx); statusCode != http.StatusForbidden {
			t.Fatalf("observed HTTP status=%d, want 403", statusCode)
		}
		if got := foundationerrors.Normalize(err); foundationerrors.Code(got) != 499 ||
			foundationerrors.Reason(got) != "CLIENT_CANCELED" {
			t.Fatalf("interrupted response was returned as an upstream rejection: %v", got)
		}
	})
}

// 验证真实 HTTP 网络调用，避免只断言 Close 被调用却没有中断在途请求。
func TestClosingBuiltHTTPClientCancelsResponseBody(t *testing.T) {
	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		close(started)
		<-r.Context().Done()
	}))
	t.Cleanup(server.Close)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result, err := newTestRealBuilder(t, nil).build(context.Background(), newClientSpec("orders", configWithTarget("orders", server.URL).Clients["orders"], nil, observability.Defaults{}))
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := result.httpClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	<-started
	if err := result.close(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := io.ReadAll(response.Body); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("body read survived client close")
		}
	default:
		// 新行为应最终取消请求；使用有界等待并在失败时清理测试请求。
		select {
		case err := <-done:
			if err == nil {
				t.Error("body read completed without cancellation")
			}
		case <-time.After(time.Second):
			cancel()
			<-done
			t.Error("client close did not cancel in-flight HTTP body")
		}
	}
}

// Factory 的 HTTP 客户端按收到的原始状态码登记：Invoke 把 2xx 都当成功、把非 2xx 转成错误，状态码由传输层交给指标中间件。
func TestRequestLifetimeReportsRawStatusToMetrics(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/created":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{}`))
		case "/accepted":
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"code":404,"reason":"NOT_FOUND","message":"missing"}`))
		}
	}))
	defer server.Close()
	builder := newTestRealBuilder(t, nil)
	result, err := builder.build(t.Context(), newClientSpec("raw-status", &config_pb.ClientOption{Protocol: config_pb.Protocol_HTTP.Enum(), Target: server.URL}, nil, observability.Defaults{}))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = result.close() }()
	for _, path := range []string{"/created", "/accepted"} {
		if err := result.httpClient.Invoke(t.Context(), http.MethodGet, path, nil, &map[string]any{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := result.httpClient.Invoke(t.Context(), http.MethodGet, "/missing", nil, &map[string]any{}); err == nil {
		t.Fatal("404 should be returned as error")
	}
	got := clientCodeCounts(t, builder, "client_requests_code_total")
	if got["201"] != 1 || got["202"] != 1 || got["404"] != 1 || got["200"] != 0 || len(got) != 3 {
		t.Fatalf("codes = %v, want raw 201, 202, 404", got)
	}
}
