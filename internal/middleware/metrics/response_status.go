package metrics

import (
	"context"
	"sync"
	"sync/atomic"
)

// httpStatus 记录 HTTP 客户端收到的原始状态码。重试时每次尝试一个，parent 指向外层（逻辑调用）的记录，
// 写入时一并更新，外层因此得到最后一次尝试的状态码。RoundTrip 可能与读取不在同一 goroutine，用原子值保存。
type httpStatus struct {
	// code 为 0 表示还没有收到响应。
	code atomic.Int32
	// parent 是外层指标中间件的记录，没有时为 nil。
	parent *httpStatus
}

type httpStatusKey struct{}

// withHTTPStatus 为一次客户端请求创建状态码记录，嵌套在已有记录之内。
func withHTTPStatus(ctx context.Context) (context.Context, *httpStatus) {
	parent, _ := ctx.Value(httpStatusKey{}).(*httpStatus)
	status := &httpStatus{parent: parent}
	return context.WithValue(ctx, httpStatusKey{}, status), status
}

// get 返回收到的状态码，没有记录或还没收到响应时为 0。
func (s *httpStatus) get() int {
	if s == nil {
		return 0
	}
	return int(s.code.Load())
}

// SetHTTPStatus 由 HTTP 客户端传输层在收到响应头时调用，把原始状态码交给 ctx 里的客户端指标中间件
// （包括外层的逻辑调用统计）。ctx 里没有记录时什么也不做。跟随重定向时后一跳覆盖前一跳。
func SetHTTPStatus(ctx context.Context, code int) {
	for s, _ := ctx.Value(httpStatusKey{}).(*httpStatus); s != nil; s = s.parent {
		s.code.Store(int32(code))
	}
}

// DeferredRecord 让 HTTP 服务端指标在响应写完后再提交：状态码由编码器或业务路由在中间件返回之后写出。
// 由 HTTP Server 的 filter 创建，Finish 传入实际写出的状态码。
type DeferredRecord struct {
	mu sync.Mutex
	// finished 表示 Finish 已调用。
	finished bool
	// written 是 Finish 传入的状态码。
	written int
	// pending 是中间件登记、等待状态码的记录函数。
	pending func(written int)
}

type deferredRecordKey struct{}

// WithDeferredRecord 返回带延迟记录的 ctx；filter 在 next.ServeHTTP 返回后调用 Finish。
func WithDeferredRecord(ctx context.Context) (context.Context, *DeferredRecord) {
	record := &DeferredRecord{}
	return context.WithValue(ctx, deferredRecordKey{}, record), record
}

func deferredRecordFrom(ctx context.Context) *DeferredRecord {
	record, _ := ctx.Value(deferredRecordKey{}).(*DeferredRecord)
	return record
}

// Finish 传入实际写出的状态码（0 表示未知），提交中间件登记的记录。重复调用只有第一次生效。
func (d *DeferredRecord) Finish(written int) {
	d.mu.Lock()
	if d.finished {
		d.mu.Unlock()
		return
	}
	d.finished, d.written = true, written
	pending := d.pending
	d.pending = nil
	d.mu.Unlock()
	if pending != nil {
		pending(written)
	}
}

// deferRecord 登记等待状态码的记录；Finish 已经调用过（中间件晚于响应结束返回）时立即用已知状态码提交。
func (d *DeferredRecord) deferRecord(record func(written int)) {
	d.mu.Lock()
	if d.finished {
		written := d.written
		d.mu.Unlock()
		record(written)
		return
	}
	d.pending = record
	d.mu.Unlock()
}
