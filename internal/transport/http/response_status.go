package http

import (
	"context"
	"sync/atomic"
)

type responseStatusKey struct{}

// responseStatus 保存一次 HTTP 调用或尝试收到的响应头状态，0 表示未收到响应。
type responseStatus struct {
	code   atomic.Int32
	parent *responseStatus
}

// TrackResponseStatus 添加状态记录。逻辑调用使用独立记录，指标可为尝试建立关联到逻辑调用的记录。
func TrackResponseStatus(ctx context.Context, nested bool) context.Context {
	record := &responseStatus{}
	if nested {
		record.parent, _ = ctx.Value(responseStatusKey{}).(*responseStatus)
	}
	return context.WithValue(ctx, responseStatusKey{}, record)
}

// ReceivedStatus 返回传输层已收到的状态码，缺失时返回 0。
func ReceivedStatus(ctx context.Context) int {
	record, _ := ctx.Value(responseStatusKey{}).(*responseStatus)
	if record == nil {
		return 0
	}
	return int(record.code.Load())
}

// RecordResponseStatus 保存当前状态并同步给逻辑调用的记录。重试前传 0 可清除上一轮响应。
func RecordResponseStatus(ctx context.Context, code int) {
	for record, _ := ctx.Value(responseStatusKey{}).(*responseStatus); record != nil; record = record.parent {
		record.code.Store(int32(code))
	}
}
