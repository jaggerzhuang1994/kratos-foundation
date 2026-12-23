package job

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"time"

	"github.com/jaggerzhuang1994/kratos-foundation/v2/internal/errtree"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/internal/observability"
	fe "github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/errors"
	foundationmetrics "github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/metrics"
	foundationtracing "github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/tracing"
	"go.opentelemetry.io/otel/trace"
)

// Handler 是任务中间件包装的可执行函数。
type Handler func(context.Context) error

// Middleware 为任务 Handler 增加横切能力。
type Middleware func(Handler) Handler

type jobNameKey struct{}

func withJobName(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, jobNameKey{}, name)
}

// JobNameFromContext 返回当前任务的注册名称；非任务 Context 返回空字符串。
// 名称由任务执行器注入，可在任务实现和中间件中读取。
func JobNameFromContext(ctx context.Context) string {
	name, _ := ctx.Value(jobNameKey{}).(string)
	return name
}

func chainMiddlewares(middlewares ...Middleware) Middleware {
	return func(next Handler) Handler {
		for index := len(middlewares) - 1; index >= 0; index-- {
			next = middlewares[index](next)
		}
		return next
	}
}

// middlewareChain 保留任务中间件的声明顺序。
type middlewareChain []Middleware

// errJobPanicked 是观测层在下层未正常返回时记录的失败标记。
// 这里只识别异常退出，不调用 recover；具体 panic 与堆栈由最外层统一转换。
var errJobPanicked = errors.New("job panic")

func jobFailure(err error) string {
	switch {
	case errtree.Is(err, errJobPanicked):
		return "panic"
	case errtree.Is(err, errDaemonExited):
		return "unexpected_exit"
	case errtree.Is(err, errClusterLockLost):
		return "lock_lost"
	case errtree.Is(err, context.DeadlineExceeded):
		return "timeout"
	default:
		return "execution_error"
	}
}

func executionResult(ctx context.Context, err error) string {
	switch {
	case errors.Is(context.Cause(ctx), errClusterLockLost):
		return "failure"
	case err == nil:
		return "success"
	case stoppedByContext(ctx, err):
		return "stopped"
	default:
		return "failure"
	}
}

// newMiddlewares 按 tracing、metrics、logging 的顺序构造观测链。
// recovery 由 newManagedJob 固定在整个执行链最外层，不属于可选观测能力。
func newMiddlewares(
	log moduleLog,
	options managerOptions,
	tracingProvider foundationtracing.Provider,
	metricsProvider foundationmetrics.Provider,
) (middlewareChain, error) {
	middlewares, _, err := newMiddlewaresWithMetrics(log, options, tracingProvider, metricsProvider)
	return middlewares, err
}

func newMiddlewaresWithMetrics(
	log moduleLog,
	options managerOptions,
	tracingProvider foundationtracing.Provider,
	metricsProvider foundationmetrics.Provider,
) (middlewareChain, jobMetrics, error) {
	tp := newJobTracingProvider(
		tracingProvider,
		options.TracingEnabled,
	)
	mp, err := newJobMetricsProvider(
		metricsProvider,
		options.MetricsEnabled,
	)
	if err != nil {
		return nil, nil, err
	}
	var middlewares middlewareChain
	if options.TracingEnabled {
		middlewares = append(middlewares, tracingMiddleware(tp))
	}
	if options.MetricsEnabled {
		middlewares = append(middlewares, metricsMiddleware(mp))
	}
	if options.LoggingEnabled {
		middlewares = append(middlewares, loggingMiddleware(log))
	}
	return middlewares, mp, nil
}

func loggingMiddleware(log moduleLog) Middleware {
	return func(next Handler) Handler {
		return func(ctx context.Context) (err error) {
			// return next(ctx) 只有正常返回才会覆盖 err；panic 展开时保留失败标记。
			err = errJobPanicked
			started := time.Now()
			logger := log.WithContext(ctx)
			// 逐次执行为高频观测，默认由指标统计，按需打开 Debug 排障。
			logger.With("event", "job.execution.started").Debug("job execution started")
			defer func() {
				result := executionResult(ctx, err)
				// 失败详情仍只交给最终 ErrorHandler，结束事件保持稳定且不泄漏业务错误。
				logger.With("event", "job.execution.finished", "result", result, "duration", time.Since(started)).Debug("job execution finished")
			}()
			return next(ctx)
		}
	}
}

func recoveryMiddleware() Middleware {
	return func(next Handler) Handler {
		return func(ctx context.Context) (err error) {
			defer func() {
				if recovered := recover(); recovered != nil {
					err = fe.WithStack(fmt.Errorf("%w: %v\n%s", errJobPanicked, recovered, debug.Stack()))
				}
			}()
			return next(ctx)
		}
	}
}

func metricsMiddleware(provider jobMetrics) Middleware {
	return func(next Handler) Handler {
		return func(ctx context.Context) (err error) {
			err = errJobPanicked
			started := time.Now()
			provider.reportStart(ctx)
			defer func() { provider.reportDone(ctx, err, time.Since(started)) }()
			return next(ctx)
		}
	}
}

type executionSpanKey struct{}

// runJob 每次执行独占一份关联信息，执行链退出后只保留 span 标识。
func runJob(ctx context.Context, task Task, tracing bool) (trace.SpanContext, error) {
	var sc trace.SpanContext
	if tracing {
		ctx = context.WithValue(ctx, executionSpanKey{}, &sc)
	}
	err := task.Run(ctx)
	return sc, err
}

func withExecutionSpan(ctx context.Context, sc trace.SpanContext) context.Context {
	if sc.IsValid() {
		return trace.ContextWithSpanContext(ctx, sc)
	}
	return ctx
}

func tracingMiddleware(provider jobTracing) Middleware {
	return func(next Handler) Handler {
		return func(ctx context.Context) (err error) {
			err = errJobPanicked
			ctx, span := provider.recordStart(ctx)
			if sc, ok := ctx.Value(executionSpanKey{}).(*trace.SpanContext); ok {
				*sc = span.SpanContext()
			}
			defer func() { provider.recordEnd(ctx, span, err) }()
			return next(ctx)
		}
	}
}

// guardErrorHandler 隔离业务 ErrorHandler 的 panic：它在调度器或任务协程中调用，未恢复的 panic 会终止进程。
// nil 保持 nil，由组装层使用默认错误日志。
func guardErrorHandler(log moduleLog, handler func(context.Context, string, error)) func(context.Context, string, error) {
	if handler == nil {
		return nil
	}
	return func(ctx context.Context, name string, err error) {
		defer func() {
			if recovered := recover(); recovered != nil {
				log.WithContext(ctx).With(observability.TaskErrorFields(fe.WithStack(errJobPanicked))...).With("event", "job.error_handler.panicked", "job", name, "panic_type", fmt.Sprintf("%T", recovered)).
					Error("job error handler panicked")
			}
		}()
		handler(ctx, name, err)
	}
}
