package metrics

import (
	"context"
	"fmt"
	"time"

	metrics2 "github.com/go-kratos/kratos/v2/middleware/metrics"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	foundationerrors "github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/errors"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/metrics"
)

// ClientRecorder 直接记录一次客户端请求，供不经过 Kratos 中间件链、需要按原始状态码登记的调用使用。
// 指标与 Client 中间件同名同实例：client_requests_code_total{kind,operation,code,reason}、
// client_requests_seconds{kind,operation}；标签名与类型（code 为整数）和 Kratos 指标中间件一致。
type ClientRecorder struct {
	// requests 是 client_requests_code_total。
	requests metric.Int64Counter
	// seconds 是 client_requests_seconds。
	seconds metric.Float64Histogram
}

// NewClientRecorder 在启动期创建（或复用同一 Provider 上已创建的）客户端请求指标。
func NewClientRecorder(provider metrics.Provider) (*ClientRecorder, error) {
	meter := provider.Meter(meterName)
	requests, err := metrics2.DefaultRequestsCounter(meter, metrics2.DefaultClientRequestsCounterName)
	if err != nil {
		return nil, fmt.Errorf("create client requests counter: %w", err)
	}
	seconds, err := metrics2.DefaultSecondsHistogram(meter, clientSecondsHistogramName)
	if err != nil {
		return nil, fmt.Errorf("create client seconds histogram: %w", err)
	}
	return &ClientRecorder{requests: requests, seconds: seconds}, nil
}

// Record 记录一次请求。err 非 nil 表示没有拿到响应，code 与 reason 按与 Client 中间件相同的错误归一化得到
// （取消 499、超时 504、其他 500），忽略传入的 code；err 为 nil 时原样使用 code（原始 HTTP 状态码），reason 为空。
func (r *ClientRecorder) Record(ctx context.Context, kind, operation string, code int, err error, duration time.Duration) {
	reason := ""
	if err != nil {
		state := foundationerrors.FromError(foundationerrors.Normalize(err))
		code, reason = int(state.Code), state.Reason
	}
	r.requests.Add(ctx, 1, metric.WithAttributes(
		attribute.String("kind", kind),
		attribute.String("operation", operation),
		attribute.Int("code", code),
		attribute.String("reason", reason),
	))
	r.seconds.Record(ctx, duration.Seconds(), metric.WithAttributes(
		attribute.String("kind", kind),
		attribute.String("operation", operation),
	))
}
