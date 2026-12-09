package logging

import (
	"context"
	"errors"
	"time"

	kratoslog "github.com/go-kratos/kratos/v2/log"
	"github.com/go-kratos/kratos/v2/middleware"
	"github.com/go-kratos/kratos/v2/transport"
	"github.com/go-kratos/kratos/v2/transport/http"
	"github.com/gorilla/websocket"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/internal/deadline"
	foundationerrors "github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/errors"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/log"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/request"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/servicename"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/proto/kratos_foundation_pb/config_pb"
	rpccode "google.golang.org/genproto/googleapis/rpc/code"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Config 是访问日志中间件对应的 protobuf 配置类型。
type Config = *config_pb.Middleware_Logging

// Server 创建服务端访问日志中间件，并让 WebSocket 请求自行管理长连接日志。
func Server(log log.Logger, config Config) middleware.Middleware {
	if config.GetDisable() {
		return nil
	}

	m := accessLog(withDeadlineFields(log), false)

	return func(handler middleware.Handler) middleware.Handler {
		logHandler := m(handler)
		return func(ctx context.Context, req any) (any, error) {
			// WebSocket 生命周期远长于一次 RPC，在握手层记录耗时会产生误导性指标。
			request, ok := http.RequestFromServerContext(ctx)
			if !ok || !websocket.IsWebSocketUpgrade(request) {
				return logHandler(ctx, req)
			}
			return handler(ctx, req)
		}
	}
}

// Client 创建包含截止时间字段的客户端访问日志中间件。
func Client(log log.Logger, config Config) middleware.Middleware {
	if config.GetDisable() {
		return nil
	}
	return accessLog(withDeadlineFields(log), true)
}

// withDeadlineFields 为访问日志补充实际预算来源与关键时长。
func withDeadlineFields(logger log.Logger) log.Logger {
	return logger.With(deadlineFields()...)
}

func deadlineFields() []any {
	return []any{
		"deadline.source", log.DebugOnly(kratoslog.Valuer(func(ctx context.Context) any {
			info, ok := deadline.InfoFromContext(ctx)
			if !ok {
				return nil
			}
			return info.Source
		})),
		"deadline.remaining", log.DebugOnly(kratoslog.Valuer(func(ctx context.Context) any {
			effective, ok := ctx.Deadline()
			if !ok {
				return nil
			}
			return time.Until(effective).String()
		})),
	}
}

type clientAttemptKey struct{}

type clientAttempt struct {
	number int
	write  func(final bool)
}

// WithClientAttempt 在一次同步重试尝试内登记访问日志，由重试中间件在确定是否结束调用后写出。
func WithClientAttempt(ctx context.Context, number int) (context.Context, func(final bool)) {
	attempt := &clientAttempt{number: number}
	return context.WithValue(ctx, clientAttemptKey{}, attempt), func(final bool) {
		if attempt.write != nil {
			attempt.write(final)
		}
	}
}

// BackgroundHeader 是 HTTP 与 gRPC 共用的框架保留键；只有单个值 1 表示后台周期性调用。
// 它只把成功的访问摘要降为 Debug，不影响失败日志、指标和链路。
const BackgroundHeader = "x-foundation-background"

// accessLog 只记录请求结果摘要，不读取请求或响应正文，也不重复输出错误堆栈。
// 完整服务端故障由常驻错误边界记录，关闭访问日志不会关闭故障诊断。
// 服务端框架端点（健康检查、反射等）成功时降为 Debug：注册中心与探针高频轮询会淹没业务日志，失败仍按 Info 输出。
// 标记为后台周期性调用（request.WithBackground）的请求同样处理：客户端随请求头传给下游，两端成功时都降为 Debug。
func accessLog(logger log.Logger, client bool) middleware.Middleware {
	return func(next middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			started := time.Now()
			component := "server"
			info, ok := transport.FromServerContext(ctx)
			if client {
				component = "client"
				info, ok = transport.FromClientContext(ctx)
			}
			background := request.IsBackground(ctx)
			if ok {
				if header := info.RequestHeader(); header != nil {
					if client && background {
						header.Set(BackgroundHeader, "1")
					} else if !client && !background {
						// 多值、空值和非约定值均不采纳。
						if values := header.Values(BackgroundHeader); len(values) == 1 && values[0] == "1" {
							background = true
							ctx = request.WithBackground(ctx)
						}
					}
				}
			}
			var attempt *clientAttempt
			if client {
				attempt, _ = ctx.Value(clientAttemptKey{}).(*clientAttempt)
				if attempt != nil {
					// 该记录只属于当前尝试。下游中间件及嵌套调用不继承它。
					ctx = context.WithValue(ctx, clientAttemptKey{}, (*clientAttempt)(nil))
				}
			}
			reply, err := next(ctx, req)
			duration := time.Since(started)
			var operation string
			var kind transport.Kind
			if ok {
				operation = info.Operation()
				kind = info.Kind()
			}
			write := logger.WithContext(ctx).Infow
			if err == nil && (background || (!client && servicename.IsFrameworkOperation(operation))) {
				write = logger.WithContext(ctx).Debugw
			}
			attemptNumber := 1
			if attempt != nil {
				attemptNumber = attempt.number
			}
			writeCompleted := func(final bool) {
				code, reason := requestStatus(err, client, kind)
				fields := []any{
					"event", component + ".request.completed",
					"transport", kind.String(),
					"operation", operation,
					"code", code,
					"reason", reason,
					"duration", duration,
					"msg", "request completed",
				}
				if client {
					fields = append(fields, "attempt", attemptNumber)
					if final {
						result := "success"
						if err != nil {
							result = "failure"
						}
						fields = append(fields, "attempts", attemptNumber, "result", result)
					}
				}
				write(fields...)
			}
			if attempt != nil {
				attempt.write = writeCompleted
			} else {
				writeCompleted(true)
			}
			return reply, err
		}
	}
}

// requestStatus 优先使用客户端实际收到的状态，服务端和本地错误按框架规则归一化。
func requestStatus(err error, client bool, kind transport.Kind) (int, string) {
	if err != nil && client {
		switch kind {
		case transport.KindHTTP:
			var remote *foundationerrors.Error
			if errors.As(err, &remote) && remote != nil && remote.Code >= 400 && remote.Code <= 599 {
				return int(remote.Code), remote.Reason
			}
		case transport.KindGRPC:
			if native, ok := status.FromError(err); ok && native.Code() != codes.OK {
				remote := foundationerrors.FromError(err)
				if remote.Code < 400 || remote.Code > 599 {
					break
				}
				reason := remote.Reason
				if reason == "" {
					code := native.Code()
					switch {
					case code == codes.Canceled:
						reason = "CLIENT_CANCELED"
					case code <= codes.Unauthenticated:
						reason = rpccode.Code(code).String()
					default:
						reason = "UNKNOWN"
					}
				}
				return int(remote.Code), reason
			}
		}
	}
	normalized := foundationerrors.Normalize(err)
	return foundationerrors.Code(normalized), foundationerrors.Reason(normalized)
}
