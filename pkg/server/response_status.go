package server

import (
	"bufio"
	"errors"
	"net"
	nethttp "net/http"

	metricsmiddleware "github.com/jaggerzhuang1994/kratos-foundation/v2/internal/middleware/metrics"
)

// recordResponseStatus 记录实际写出的 HTTP 状态码，交给服务端指标中间件：proto 接口由编码器、业务路由由
// ctx.Result 等在中间件返回之后才写出状态码，中间件自己看不到。没有经过指标中间件的请求（路由未匹配、
// filter 直接返回）不产生记录，与此前一致。
func recordResponseStatus(next nethttp.Handler) nethttp.Handler {
	return nethttp.HandlerFunc(func(w nethttp.ResponseWriter, r *nethttp.Request) {
		ctx, record := metricsmiddleware.WithDeferredRecord(r.Context())
		recorder := &statusRecorder{ResponseWriter: w}
		// panic 继续向上传递时也提交：状态码未知（0）时按错误推导
		defer func() { record.Finish(recorder.written()) }()
		next.ServeHTTP(recorder, r.WithContext(ctx))
	})
}

// statusRecorder 记录第一次写出的状态码，其余行为原样转发给底层 ResponseWriter。
type statusRecorder struct {
	nethttp.ResponseWriter
	// status 是第一次 WriteHeader 的状态码；写正文前没有调用 WriteHeader 时为 200，连接被接管时为 101。
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	// 1xx 信息响应之后还会有最终状态码，只记录最终的
	if r.status == 0 && (code >= 200 || code == nethttp.StatusSwitchingProtocols) {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(body []byte) (int, error) {
	if r.status == 0 {
		r.status = nethttp.StatusOK
	}
	return r.ResponseWriter.Write(body)
}

// written 返回实际写出的状态码；处理器什么也没写时 net/http 会补 200。
func (r *statusRecorder) written() int {
	if r.status == 0 {
		return nethttp.StatusOK
	}
	return r.status
}

// Flush 转发给底层：流式响应（SSE 等）依赖 http.Flusher。
func (r *statusRecorder) Flush() {
	if r.status == 0 {
		r.status = nethttp.StatusOK
	}
	if flusher, ok := r.ResponseWriter.(nethttp.Flusher); ok {
		flusher.Flush()
	}
}

// Hijack 转发给底层：WebSocket 升级依赖 http.Hijacker。接管成功后记为 101。
func (r *statusRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hijacker, ok := r.ResponseWriter.(nethttp.Hijacker)
	if !ok {
		return nil, nil, errors.New("response writer does not support hijacking")
	}
	conn, rw, err := hijacker.Hijack()
	if err == nil && r.status == 0 {
		r.status = nethttp.StatusSwitchingProtocols
	}
	return conn, rw, err
}

// Unwrap 让 http.ResponseController 能找到底层 ResponseWriter 的其余能力（读写截止时间等）。
func (r *statusRecorder) Unwrap() nethttp.ResponseWriter { return r.ResponseWriter }
