package metrics

import (
	"context"
	"time"

	metrics2 "github.com/go-kratos/kratos/v2/middleware/metrics"
	"github.com/go-kratos/kratos/v2/transport"
	foundationerrors "github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/errors"

	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/metrics"
)

// ClientRecorder 直接记录一次 HTTP 客户端请求，供不经过 Kratos 中间件链的调用使用（pkg/client 的 InstrumentHTTP）。
// 与 Client 中间件写入同一组 client_requests_* 指标，标签与状态码规则一致。
type ClientRecorder struct {
	// metrics 与 Client 中间件同名同实例。
	metrics *requestMetrics
}

// NewClientRecorder 在启动期创建（或复用同一 Provider 上已创建的）客户端请求指标。
func NewClientRecorder(provider metrics.Provider) (*ClientRecorder, error) {
	m, err := newRequestMetrics(provider, metrics2.DefaultClientRequestsCounterName, clientSecondsHistogramName)
	if err != nil {
		return nil, err
	}
	return &ClientRecorder{metrics: m}, nil
}

// RecordHTTP 记录一次 HTTP 请求：收到响应时 status 为原始状态码、err 为 nil；没有响应时 err 非 nil，
// code 按与 Client 中间件相同的错误归一化得到（取消 499、超时 504、其他 500）。
func (r *ClientRecorder) RecordHTTP(ctx context.Context, operation string, status int, err error, duration time.Duration) {
	if err != nil {
		status = 0
	}
	code, reason := statusLabels(transport.KindHTTP, foundationerrors.ClientStatus(err, transport.KindHTTP, status))
	r.metrics.record(ctx, string(transport.KindHTTP), operation, code, reason, duration)
}
