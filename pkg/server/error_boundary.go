package server

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"

	kratoslog "github.com/go-kratos/kratos/v2/log"
	"github.com/go-kratos/kratos/v2/middleware"
	"github.com/go-kratos/kratos/v2/transport"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/internal/errtree"
	serverlogging "github.com/jaggerzhuang1994/kratos-foundation/v2/internal/middleware/logging"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/env"
	foundationerrors "github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/errors"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/log"
	stdgrpc "google.golang.org/grpc"
)

// normalizeErrors 统一传输错误，在访问日志关闭时仍保留一次服务端故障诊断。
func normalizeErrors(logger log.Logger) middleware.Middleware {
	return func(next middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			reply, original := next(ctx, req)
			info, _ := transport.FromServerContext(ctx)
			normalize := foundationerrors.Normalize
			if info != nil && info.Kind() == transport.KindGRPC {
				normalize = foundationerrors.NormalizeGRPC
			}
			normalized := normalize(original)
			err := foundationerrors.FromError(normalized)
			// 内层恢复的 panic 已记录过类型、panic 值与堆栈，这里不再重复记录。
			if err == nil {
				return reply, nil
			}
			fields := err.LogFields()
			if err.Code >= 500 {
				if normalized != err {
					err = err.WithCause(original)
				}
				var summary error = err
				if cause := err.Unwrap(); !errtree.IsNil(cause) {
					if errtree.Is(cause, errRequestPanicked) {
						return reply, normalized
					}
					summary = cause
				}
				failureLogger(logger, ctx, err, fields).With(
					"error", summary,
					// 完整错误链与堆栈随故障日志输出，不依赖 Debug 级别：线上默认 Info 也要能直接定位。
					"error.detail", kratoslog.Valuer(func(context.Context) any {
						return fmt.Sprintf("%+v", err)
					}),
				).Error("request failed")
			} else if cause := foundationerrors.LocalRejectionCause(original, err.Code); cause != nil || len(fields) > 0 {
				rejection := failureLogger(logger, ctx, err, fields)
				// 解析错误可能包含输入原文，旧错误的格式化还可能展开响应头。
				if cause != nil && env.ExposeDiagnostics() {
					rejection = rejection.With("error", cause,
						"error.detail", kratoslog.Valuer(func(context.Context) any { return err.ErrStack() }))
				} else if cause != nil {
					rejection = rejection.With("cause_type", fmt.Sprintf("%T", cause))
				}
				rejection.Warn("request failed")
			}
			return reply, normalized
		}
	}
}

func failureLogger(logger log.Logger, ctx context.Context, err *foundationerrors.Error, fields []any) log.Logger {
	return requestLogger(logger, ctx).With(
		"event", "server.request.failed",
		"code", int(err.Code),
		"reason", err.Reason,
	).With(serverlogging.AppendErrorFields(fields, err)...)
}

// errRequestPanicked 标记由 panic 恢复出的 500，供外层错误边界识别，避免同一次 panic 记录两条故障日志。
var errRequestPanicked = errors.New("request panicked")

// recoverRequests 防止请求 panic 终止服务，记录 panic 类型、panic 值与堆栈，不记录请求参数或正文。
// panic 会越过内层错误边界，只能在此处记录；堆栈不依赖 Debug 级别，线上默认 Info 也要能直接定位。
// 链上登记两层：最外层兜住所有中间件的 panic；访问日志之内的一层让业务 panic 的日志带上 trace.id，
// 并让恢复出的 500 经过访问日志与请求指标。
func recoverRequests(logger log.Logger) middleware.Middleware {
	return func(next middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (reply any, err error) {
			defer func() {
				if recovered := recover(); recovered != nil {
					stack := string(debug.Stack())
					requestLogger(logger, ctx).With(
						"event", "server.request.panic.recovered",
						"panic_type", fmt.Sprintf("%T", recovered),
						"panic", fmt.Sprint(recovered),
						"stack", stack,
					).Error("request panic recovered")
					reply = nil
					err = foundationerrors.New(500, "UNKNOWN", "Internal Server Error").WithCause(errRequestPanicked).WithMetadata(map[string]string{"err_stack": stack})
				}
			}()
			return next(ctx, req)
		}
	}
}

// recoverStreams 恢复 gRPC 流式处理器的 panic。Kratos 的流拦截器不把中间件链套在流处理器外，
// recoverRequests 覆盖不到流式接口；grpc-go 也不恢复处理器 panic，未恢复时整个进程退出。
func recoverStreams(logger log.Logger) stdgrpc.StreamServerInterceptor {
	return func(srv any, stream stdgrpc.ServerStream, info *stdgrpc.StreamServerInfo, handler stdgrpc.StreamHandler) (err error) {
		defer func() {
			if recovered := recover(); recovered != nil {
				stack := string(debug.Stack())
				logger.WithContext(stream.Context()).With(
					"event", "server.request.panic.recovered",
					"transport", "grpc",
					"operation", info.FullMethod,
					"panic_type", fmt.Sprintf("%T", recovered),
					"panic", fmt.Sprint(recovered),
					"stack", stack,
				).Error("request panic recovered")
				err = foundationerrors.New(500, "UNKNOWN", "Internal Server Error").WithMetadata(map[string]string{"err_stack": stack})
			}
		}()
		return handler(srv, stream)
	}
}

// requestLogger 只使用传输契约中的协议、端点和操作名，不读取请求参数或正文。
func requestLogger(logger log.Logger, ctx context.Context) log.Logger {
	logger = logger.WithContext(ctx)
	if info, ok := transport.FromServerContext(ctx); ok {
		return logger.With("transport", info.Kind().String(), "operation", info.Operation())
	}
	return logger
}
