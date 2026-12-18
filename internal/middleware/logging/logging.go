package logging

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"time"

	kratoslog "github.com/go-kratos/kratos/v2/log"
	"github.com/go-kratos/kratos/v2/middleware"
	"github.com/go-kratos/kratos/v2/transport"
	"github.com/go-kratos/kratos/v2/transport/http"
	"github.com/gorilla/websocket"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/internal/deadline"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/internal/errstatus"
	foundationhttp "github.com/jaggerzhuang1994/kratos-foundation/v2/internal/transport/http"
	foundationerrors "github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/errors"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/log"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/request"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/servicename"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/proto/kratos_foundation_pb/config_pb"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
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

// accessLog 只记录请求结果摘要，不输出请求或响应正文，也不重复输出错误堆栈。
// 完整服务端故障由常驻错误边界记录，关闭访问日志不会关闭故障诊断。
// 服务端 gRPC 健康检查通过时不记录。其他框架端点与后台周期性调用成功时降为 Debug，失败仍按 Info 输出。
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
			requestLog := logger.WithContext(ctx)
			write := requestLog.Infow
			if err == nil && !client && kind == transport.KindGRPC && operation == healthpb.Health_Check_FullMethodName {
				// RPC 正常返回时仍可能未就绪，只有明确的 SERVING 才能省略访问日志。
				response, _ := reply.(*healthpb.HealthCheckResponse)
				status := response.GetStatus()
				if status == healthpb.HealthCheckResponse_SERVING {
					return reply, nil
				}
				write = requestLog.With("health.status", status.String()).Infow
			} else if err == nil && (background || (!client && servicename.IsFrameworkOperation(operation))) {
				write = requestLog.Debugw
			}
			attemptNumber := 1
			if attempt != nil {
				attemptNumber = attempt.number
			}
			state := requestStatus(ctx, err, client, kind)
			writeCompleted := func(final bool) {
				fields := []any{
					"event", component + ".request.completed",
					"transport", kind.String(),
					"operation", operation,
					"code", state.HTTPCode,
					"reason", state.Reason,
					"duration", duration,
					"msg", "request completed",
				}
				if !client && err != nil {
					var detail log.Valuer
					fields, detail = appendErrorFields(fields, err, state)
					// 请求调试沿用原摘要。普通请求由 DEBUG 事件遵守模块和各输出端的级别限制。
					if detail != nil && request.IsDebug(ctx) {
						fields = append(fields, "error.metadata", log.DebugOnly(detail))
					} else if detail != nil {
						requestLog.Debugw("event", "server.request.diagnosed",
							"transport", kind.String(), "operation", operation,
							"code", state.HTTPCode, "reason", state.Reason,
							"error.metadata", log.DebugOnly(detail), "msg", "request error metadata")
					}
				}
				if state.CancellationSource != "" {
					fields = append(fields, "cancellation.source", state.CancellationSource)
				}
				if state.ReceivedHTTPCode > 0 && state.ReceivedHTTPCode != state.HTTPCode {
					fields = append(fields, "http.status_code", state.ReceivedHTTPCode)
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

// 只认首帧的 Go 文件名和行号，不把目录、函数名或后续诊断文本写入访问日志。
var firstFrame = regexp.MustCompile(`^\n[^\r\n]+\n\t(?:[^\r\n]*[/\\])?([A-Za-z0-9_.-]+\.go:[1-9][0-9]*)(?:\n|$)`)

// 兼容普通字段和业务消息里的 {key} 占位符，忽略带空格、换行等自由文本的键。
var metadataKey = regexp.MustCompile(`^([a-zA-Z_][a-zA-Z0-9_.-]*|\{[a-zA-Z_][a-zA-Z0-9_.-]*\})$`)

const (
	maxMetadataKeys     = 16
	maxMetadataKeyBytes = 64
)

// 公开响应可能回显输入。只放行已知的固定校验文案，不根据字符集推断任意输入安全。
func diagnosticValue(key, value string) string {
	switch key {
	case "amount":
		if value == "use plain decimal notation without redundant zeros" {
			return value
		}
	case "field":
		if value == "amount" || value == "price" {
			return value
		}
	case "rule":
		if value == "positive" || value == "required" {
			return value
		}
	}
	return "[redacted]"
}

// appendErrorFields 只读取与出口状态一致的结构化错误，明细延迟到调试日志实际求值时编码。
func appendErrorFields(fields []any, err error, state foundationerrors.Status) ([]any, log.Valuer) {
	source := errstatus.Resolve(err).Local
	if source == nil || int(source.GetCode()) != state.HTTPCode || source.GetReason() != state.Reason {
		return fields, nil
	}
	se := foundationerrors.FromError(source)
	if se.Metadata["reason_code"] != "" {
		fields = append(fields, "reason_code", se.ReasonCode())
	}
	if frame := firstFrame.FindStringSubmatch(se.Metadata["err_stack"]); frame != nil {
		fields = append(fields, "error.source", frame[1])
	}
	// PublicMetadata 返回独立副本，过滤调试字段不会改变响应。
	md := se.PublicMetadata()
	keys := []string{}
	for key := range md {
		if len(key) > maxMetadataKeyBytes || !metadataKey.MatchString(key) {
			continue
		}
		keys = append(keys, key)
	}
	if len(keys) == 0 {
		return fields, nil
	}
	slices.Sort(keys)
	if len(keys) > maxMetadataKeys {
		keys = keys[:maxMetadataKeys]
		fields = append(fields, "error.metadata_truncated", true)
	}
	fields = append(fields, "error.metadata_keys", strings.Join(keys, ","))
	return fields, func(context.Context) any {
		details := make(map[string]string, len(keys))
		for _, key := range keys {
			details[key] = diagnosticValue(key, md[key])
		}
		data, _ := json.Marshal(details)
		return string(data)
	}
}

func requestStatus(ctx context.Context, err error, client bool, kind transport.Kind) foundationerrors.Status {
	if client {
		return foundationerrors.ClientStatus(err, kind, foundationhttp.ReceivedStatus(ctx))
	}
	return foundationerrors.ServerStatus(err, kind)
}
