package client

import (
	"context"
	"io"
	"net/http"

	metricsmiddleware "github.com/jaggerzhuang1994/kratos-foundation/v2/internal/middleware/metrics"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) { return f(request) }

// withRequestLifetime 使资源关闭同时取消 Invoke、Do 和响应体读取，不重放请求；收到响应时向客户端指标登记原始状态码。
// 取消函数必须保留到 Body.Close；RoundTrip 返回只表示收到响应头，不能提前取消正文。
func withRequestLifetime(lifetime context.Context, transport http.RoundTripper) http.RoundTripper {
	return roundTripFunc(func(request *http.Request) (*http.Response, error) {
		if err := lifetime.Err(); err != nil {
			return nil, err
		}
		ctx, cancel := context.WithCancel(request.Context())
		stop := context.AfterFunc(lifetime, cancel)
		release := func() { stop(); cancel() }
		response, err := transport.RoundTrip(request.WithContext(ctx))
		if err != nil {
			release()
			return response, err
		}
		// 把原始状态码交给客户端指标中间件：Invoke 把非 2xx 转成错误、把 2xx 都当成功，中间件自己拿不到原始状态码
		metricsmiddleware.SetHTTPStatus(request.Context(), response.StatusCode)
		if response.Body == nil {
			release()
			return response, nil
		}
		body := &lifetimeBody{ReadCloser: response.Body, release: release}
		// 协议升级响应可能支持双向读写；包装不能丢失底层已有的 Writer 契约。
		if writer, ok := response.Body.(io.Writer); ok {
			response.Body = struct {
				// lifetimeBody 在关闭响应体时结束关联请求上下文。
				*lifetimeBody
				// Writer 保留原始响应体的写入能力。
				io.Writer
			}{body, writer}
		} else {
			response.Body = body
		}
		return response, nil
	})
}

type lifetimeBody struct {
	// ReadCloser 原始响应体，调用方仍须显式关闭。
	io.ReadCloser
	// release 停止资源生命周期监听并取消请求上下文。
	release func()
}

func (body *lifetimeBody) Close() error {
	body.release()
	return body.ReadCloser.Close()
}
