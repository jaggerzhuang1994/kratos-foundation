package metrics

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/go-kratos/kratos/v2/middleware"
	metrics2 "github.com/go-kratos/kratos/v2/middleware/metrics"
	"github.com/go-kratos/kratos/v2/transport"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	foundationerrors "github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/errors"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/metrics"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/servicename"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/proto/kratos_foundation_pb/config_pb"
)

// Config 是指标中间件对应的 protobuf 配置类型。
type Config = *config_pb.Middleware_Metrics

const (
	meterName                  = "github.com/jaggerzhuang1994/kratos-foundation/v2/internal/middleware/metrics"
	serverSecondsHistogramName = "server_requests_seconds"
	// serverFrameworkCounterName 与 serverFrameworkSecondsHistogramName 统计健康检查、反射、Kratos 元数据等框架端点，
	// 与业务接口分开，避免探测流量抬高 QPS、拉低延迟分位数并稀释错误率。
	serverFrameworkCounterName          = "server_framework_requests_code_total"
	serverFrameworkSecondsHistogramName = "server_framework_requests_seconds"
	clientSecondsHistogramName          = "client_requests_seconds"
	// clientCallsCounterName 与 clientCallsSecondsHistogramName 按逻辑调用统计：重试结束后只记一次最终结果与总耗时。
	clientCallsCounterName          = "client_calls_code_total"
	clientCallsSecondsHistogramName = "client_calls_seconds"
)

// Server 创建使用应用私有 Meter 的服务端指标中间件；框架端点记入 server_framework_requests_*，其余记入 server_requests_*。
// code 标签：gRPC 为响应的 gRPC 状态名（OK、NotFound、Unavailable 等）；HTTP 为实际写出的状态码，
// 需要 HTTP Server 安装记录响应状态的 filter（见 WithDeferredRecord），未安装时按错误推导（成功 200，失败为归一化后的状态码）。
func Server(provider metrics.Provider, config Config) (middleware.Middleware, error) {
	if config.GetDisable() {
		return nil, nil
	}
	business, err := newRequestMetrics(provider, metrics2.DefaultServerRequestsCounterName, serverSecondsHistogramName)
	if err != nil {
		return nil, err
	}
	framework, err := newRequestMetrics(provider, serverFrameworkCounterName, serverFrameworkSecondsHistogramName)
	if err != nil {
		return nil, err
	}
	return splitFramework(observeServer(business), observeServer(framework)), nil
}

// splitFramework 按请求的 operation 选择指标：gRPC 框架服务（见 servicename.IsFramework）走 framework，其余走 business。
func splitFramework(business, framework middleware.Middleware) middleware.Middleware {
	return func(next middleware.Handler) middleware.Handler {
		businessHandler := business(next)
		frameworkHandler := framework(next)
		return func(ctx context.Context, req any) (any, error) {
			if info, ok := transport.FromServerContext(ctx); ok && servicename.IsFrameworkOperation(info.Operation()) {
				return frameworkHandler(ctx, req)
			}
			return businessHandler(ctx, req)
		}
	}
}

// Client 创建使用应用私有 Meter 的客户端指标中间件（client_requests_*，每次实际请求记一次）。
// code 标签：gRPC 为返回的 gRPC 状态名；HTTP 为收到的原始状态码，需要 HTTP 传输层调用 SetHTTPStatus，
// 没有收到响应（连接失败、超时、本地熔断）时为归一化后的状态码（取消 499、超时 504、其他 500）。
func Client(provider metrics.Provider, config Config) (middleware.Middleware, error) {
	if config.GetDisable() {
		return nil, nil
	}
	m, err := newRequestMetrics(provider, metrics2.DefaultClientRequestsCounterName, clientSecondsHistogramName)
	if err != nil {
		return nil, err
	}
	return observeClient(m), nil
}

// ClientCalls 创建按逻辑调用统计的客户端指标中间件，安装在重试之外：一次调用无论重试几次只记一次最终结果，
// 反映调用方实际感受到的失败率与耗时；client_requests_* 仍按每次尝试统计下游健康。标签与 client_requests_* 相同，
// HTTP 状态码取最后一次尝试收到的原始状态码。
func ClientCalls(provider metrics.Provider, config Config) (middleware.Middleware, error) {
	if config.GetDisable() {
		return nil, nil
	}
	m, err := newRequestMetrics(provider, clientCallsCounterName, clientCallsSecondsHistogramName)
	if err != nil {
		return nil, err
	}
	return observeClient(m), nil
}

// requestMetrics 是一组请求计数器与耗时直方图，与 Kratos 指标中间件的名称、单位、分桶和标签名一致。
type requestMetrics struct {
	// requests 记录请求次数，标签 kind、operation、code、reason。
	requests metric.Int64Counter
	// seconds 记录耗时，标签 kind、operation。
	seconds metric.Float64Histogram
}

// newRequestMetrics 在启动期创建固定指标，让命名冲突和非法配置尽早暴露，而不是等到第一个请求才失败。
// 同一 Provider 上重复创建同名指标返回同一个实例。
func newRequestMetrics(provider metrics.Provider, counterName, histogramName string) (*requestMetrics, error) {
	meter := provider.Meter(meterName)
	requests, err := metrics2.DefaultRequestsCounter(meter, counterName)
	if err != nil {
		return nil, fmt.Errorf("create metrics middleware requests counter: %w", err)
	}
	seconds, err := metrics2.DefaultSecondsHistogram(meter, histogramName)
	if err != nil {
		return nil, fmt.Errorf("create metrics middleware seconds histogram: %w", err)
	}
	return &requestMetrics{requests: requests, seconds: seconds}, nil
}

func (m *requestMetrics) record(ctx context.Context, kind, operation, code, reason string, duration time.Duration) {
	m.requests.Add(ctx, 1, metric.WithAttributes(
		attribute.String("kind", kind),
		attribute.String("operation", operation),
		attribute.String("code", code),
		attribute.String("reason", reason),
	))
	m.seconds.Record(ctx, duration.Seconds(), metric.WithAttributes(
		attribute.String("kind", kind),
		attribute.String("operation", operation),
	))
}

func observeServer(m *requestMetrics) middleware.Middleware {
	return func(next middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			var kind transport.Kind
			var operation string
			if info, ok := transport.FromServerContext(ctx); ok {
				kind, operation = info.Kind(), info.Operation()
			}
			started := time.Now()
			reply, err := next(ctx, req)
			duration := time.Since(started)
			code, reason := statusLabels(kind, err, 0)
			if kind == transport.KindHTTP {
				if deferred := deferredRecordFrom(ctx); deferred != nil {
					// 状态码在中间件返回之后才由编码器或业务路由写出：耗时按中间件口径，code 等响应写完再取
					deferred.deferRecord(func(written int) {
						if written > 0 {
							code = strconv.Itoa(written)
						}
						m.record(ctx, string(kind), operation, code, reason, duration)
					})
					return reply, err
				}
			}
			m.record(ctx, string(kind), operation, code, reason, duration)
			return reply, err
		}
	}
}

func observeClient(m *requestMetrics) middleware.Middleware {
	return func(next middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			var kind transport.Kind
			var operation string
			if info, ok := transport.FromClientContext(ctx); ok {
				kind, operation = info.Kind(), info.Operation()
			}
			var received *httpStatus
			if kind == transport.KindHTTP {
				ctx, received = withHTTPStatus(ctx)
			}
			started := time.Now()
			reply, err := next(ctx, req)
			duration := time.Since(started)
			code, reason := statusLabels(kind, err, received.get())
			m.record(ctx, string(kind), operation, code, reason, duration)
			return reply, err
		}
	}
}

// statusLabels 返回 code 与 reason 标签。gRPC 的 code 为状态名；HTTP 有原始状态码（httpStatus > 0）时原样使用，
// 否则成功为 200、失败为归一化后的状态码。reason 为业务错误原因（成功时为空）。
func statusLabels(kind transport.Kind, err error, httpStatus int) (code, reason string) {
	failedCode := http.StatusInternalServerError
	if err != nil {
		if state := foundationerrors.FromError(foundationerrors.Normalize(err)); state != nil {
			failedCode, reason = int(state.Code), state.Reason
		}
	}
	if kind == transport.KindGRPC {
		return grpcCode(err).String(), reason
	}
	switch {
	case httpStatus > 0:
		return strconv.Itoa(httpStatus), reason
	case err == nil:
		return strconv.Itoa(http.StatusOK), ""
	default:
		return strconv.Itoa(failedCode), reason
	}
}

// grpcCode 返回调用实际得到的 gRPC 状态：错误本身带 gRPC 状态（对端返回或框架错误）时直接使用；
// 没有状态的本地错误先按框架规则归一化再换算（取消为 Canceled、超时为 DeadlineExceeded、其他为 Internal）。
func grpcCode(err error) codes.Code {
	if err == nil {
		return codes.OK
	}
	if s, ok := status.FromError(err); ok {
		return s.Code()
	}
	return status.Code(foundationerrors.Normalize(err))
}
