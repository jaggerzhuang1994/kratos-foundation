package metrics

import (
	"context"
	"sync"
)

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
