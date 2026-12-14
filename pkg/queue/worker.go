package queue

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/jaggerzhuang1994/kratos-foundation/v2/internal/backoff"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/internal/errtree"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/internal/lifecycle"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/log"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/metrics"
	internaltelemetry "github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/queue/internal/telemetry"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/errgroup"
)

// WorkerConfig 控制任务处理，构造时固化，不支持热更新；零值启用处理并使用默认参数。
// 回调由并发消费循环共享，须并发安全；带 Context 的回调必须响应取消。
type WorkerConfig struct {
	// Name 为 Worker 的观测名称；空值使用 Definition.Queue。
	Name string
	// DisableProcessing 禁止领取任务，Start 仅等待停止；仍校验配置和依赖，不影响发布。
	DisableProcessing bool
	// Concurrency 为并发领取循环数，默认 1，最大 1024。
	Concurrency int
	// Timeout 为从领取开始的协作执行预算，零值默认 30s，负值无效。
	// 包含解码、校验、限流和处理，不含确认/归档；不能强制终止不响应取消的 Handler。
	Timeout time.Duration
	// MaxAttempts 为总领取次数上限，零值默认 3，有效范围 1–1000；Retry 非 nil 时必须为零。
	MaxAttempts int
	// PollInterval 为未领取到任务后的等待间隔，零值默认 200ms，负值无效。
	PollInterval time.Duration
	// StorageTimeout 为单次存储操作及失败通知的协作超时，零值默认 5s，负值无效。
	StorageTimeout time.Duration
	// Lease 为领取租约时长，至少 1ms。未开启 RenewLease 时须大于 Timeout + StorageTimeout，
	// 零值默认 max(60s, Timeout + StorageTimeout + 1s)；开启时须大于 3×StorageTimeout，零值默认 max(30s, 3×StorageTimeout + 1s)。
	Lease time.Duration
	// RenewLease 在 Handler 执行期间每 Lease/3 续租一次，Timeout 不再受 Lease 限制；续租发现租约已被他人取得时
	// 取消 Handler Context。要求 Store 实现 LeaseRenewer 且 CanRenewLease 为 true，否则构造失败。
	RenewLease bool
	// Retry 可选；nil 使用 MaxAttempts 和 500ms/30s 退避，非 nil 时不补齐其中的零值。
	Retry *RetryPolicy
	// BeforeHandle 在解码校验后、处理中间件前执行，可用于等待限流器；失败消耗本次领取。
	BeforeHandle func(context.Context) error
	// ClassifyError 分类 BeforeHandle/Handler 的非永久错误；返回 nil 保留原错误。
	// 解码、校验失败和 panic 不经过分类器；执行上下文超时或取消仍优先于分类结果。
	ClassifyError func(error) error
	// OnFailed 在归档成功后同步通知，独立使用 StorageTimeout 预算；失败不重试通知或回滚归档。
	OnFailed func(context.Context, FailureEvent) error
	// DisableStats 关闭积压统计的自动注册。默认在 Start 时为 Definition.Queue 注册 RegisterStats，Start 返回时注销；
	// 只在 Store 实现 StatsProvider（且实现 StatsCapability 时 CanReportStats 为 true）时注册，否则静默跳过。
	// DisableProcessing 时仍注册，暂停消费期间也能看到积压。
	DisableStats bool
	// StatsTimeout 为单次指标采集读取积压的上限，零值默认 2s，负值无效；超时只让这一次采集缺少该队列的数据。
	StatsTimeout time.Duration
}

// defaultStatsTimeout 是自动注册积压统计时单次采集的默认上限：统计查询正常在毫秒级，
// 多个队列串行采集时不能拖过抓取超时。
const defaultStatsTimeout = 2 * time.Second

func (c WorkerConfig) workerConfig(queue string) (workerConfig, error) {
	if c.Name == "" {
		c.Name = queue
	}
	if c.Retry != nil && c.MaxAttempts != 0 {
		return workerConfig{}, errors.New("queue processing max attempts conflicts with retry policy")
	}
	if c.StatsTimeout < 0 {
		return workerConfig{}, fmt.Errorf("queue worker stats timeout %s must not be negative", c.StatsTimeout)
	}
	if c.Retry == nil {
		if c.MaxAttempts == 0 {
			c.MaxAttempts = defaultMaxAttempts
		}
		c.Retry = &RetryPolicy{MaxAttempts: c.MaxAttempts, MinBackoff: defaultMinBackoff, MaxBackoff: defaultMaxBackoff}
	}
	// 时长默认值与执行窗口校验统一由 resolve 完成。
	return workerConfig{Name: c.Name, Queue: queue, Concurrency: c.Concurrency, PollInterval: c.PollInterval, Timeout: c.Timeout, StorageTimeout: c.StorageTimeout, Lease: c.Lease, RenewLease: c.RenewLease, Retry: c.Retry}, nil
}

// workerConfig 保存供底层消费循环解析和校验的参数。
type workerConfig struct {
	// Name 为日志和指标中的 Worker 名称。
	Name string
	// Queue 为当前 Worker 消费的逻辑队列名称。
	Queue string
	// Concurrency 为并发领取循环数，默认 1，范围 1–1024。
	Concurrency int
	// PollInterval 为没有到期任务时的轮询间隔，默认 200ms。
	PollInterval time.Duration
	// Timeout 为从领取开始计算的协作执行窗口，默认 30s。
	Timeout time.Duration
	// Lease 为领取租约时长，默认 max(60s, Timeout + StorageTimeout + 1s)，须大于 Timeout + StorageTimeout。
	Lease time.Duration
	// StorageTimeout 为单次存储操作及失败通知的协作超时，零值默认 5s，负值无效。
	StorageTimeout time.Duration
	// RenewLease 为执行期间是否续租。
	RenewLease bool
	// Retry 为重试策略；nil 使用 3 次领取、500ms 初始退避和 30s 最大退避。
	Retry *RetryPolicy
}

func (config workerConfig) resolve() (workerConfig, error) {
	config.Name, config.Queue = strings.TrimSpace(config.Name), strings.TrimSpace(config.Queue)
	if config.Name == "" || config.Queue == "" {
		return workerConfig{}, errors.New("queue worker name and queue are required")
	}
	if config.Concurrency == 0 {
		config.Concurrency = 1
	}
	if config.PollInterval == 0 {
		config.PollInterval = 200 * time.Millisecond
	}
	if config.Timeout == 0 {
		config.Timeout = 30 * time.Second
	}
	if config.StorageTimeout == 0 {
		config.StorageTimeout = 5 * time.Second
	}
	if config.Lease == 0 {
		// 极大时长相加溢出时得到的租约无法覆盖执行窗口，会被下面的校验拒绝。
		config.Lease = max(60*time.Second, config.Timeout+config.StorageTimeout+time.Second)
		if config.RenewLease {
			config.Lease = max(30*time.Second, 3*config.StorageTimeout+time.Second)
		}
	}
	// 逐项校验，错误说明违反的约束与实际值，便于直接修正配置。
	switch {
	case config.Concurrency < 1 || config.Concurrency > 1024:
		return workerConfig{}, fmt.Errorf("queue worker concurrency %d must be between 1 and 1024", config.Concurrency)
	case config.PollInterval < 0 || config.Timeout < 0 || config.StorageTimeout < 0:
		return workerConfig{}, fmt.Errorf("queue worker poll interval %s, timeout %s and storage timeout %s must not be negative", config.PollInterval, config.Timeout, config.StorageTimeout)
	case config.Lease < time.Millisecond:
		return workerConfig{}, fmt.Errorf("queue worker lease %s must be at least 1ms", config.Lease)
	case config.RenewLease && config.Lease <= 3*config.StorageTimeout:
		// 续租时每 Lease/3 写一次，单次写入受 StorageTimeout 限制，必须在租约到期前完成。
		return workerConfig{}, fmt.Errorf("queue worker lease %s must exceed 3 x storage timeout %s when renewing leases", config.Lease, config.StorageTimeout)
	case !config.RenewLease && (config.Lease <= config.Timeout || config.Lease-config.Timeout <= config.StorageTimeout):
		return workerConfig{}, fmt.Errorf("queue worker lease %s must exceed timeout %s + storage timeout %s (or enable RenewLease)", config.Lease, config.Timeout, config.StorageTimeout)
	}
	return config, nil
}

// taskHandler 是底层原始任务处理器；依赖由业务注入，必须响应 Context 取消并自行保证业务幂等。
type taskHandler func(context.Context, *Task) error

// Worker 是类型化消费运行时，管理领取、租约和重试，由 Queue.Worker 创建。
// 实现应用 Runtime 的 Start/Stop 契约，消息类型使不同 Worker 可由 Wire 区分。
// 一个实例只启动一次，关闭由应用组装层负责，Store 的连接仍由原拥有者释放。
type Worker[T any] struct {
	// config 保存已解析的消费参数。
	config workerConfig
	// store 为并发领取循环共享的存储后端。
	store Store
	// handlers 按完整消息版本匹配处理器，构造时复制后只读。
	handlers map[string]taskHandler
	// retry 保存已校验的领取次数与退避策略。
	retry retryPolicy
	// log 为队列模块日志入口。
	log log.Logger
	// telemetry 记录处理、重试和归档的追踪及指标。
	telemetry *internaltelemetry.Telemetry
	// runner 协调单次启动、停止信号和等待 Start 返回。
	runner *lifecycle.Runner
	// disabled 在构造期固化；为 true 时不领取任务。
	disabled bool
	// onFailed 为归档成功后的可选通知回调，不保证可靠投递。
	onFailed func(context.Context, FailureEvent) error
	// renewer 在 RenewLease 开启时为 Store 的续租能力，否则为 nil。
	renewer LeaseRenewer
	// recorder 为 Store 的执行错误记录能力；未实现时为 nil，错误只写日志。
	recorder ErrorRecorder
	// aborted 在排空预算耗尽时取消；Start 通过 AfterFunc 把它转为执行 Context 的取消。
	aborted context.Context
	// abort 取消 aborted。
	abort context.CancelFunc
	// abortOnce 确保中止日志只记录一次。
	abortOnce sync.Once
	// metrics 为注册积压统计使用的指标 Provider。
	metrics metrics.Provider
	// statsDisabled 为 true 时 Start 不自动注册积压统计。
	statsDisabled bool
	// statsTimeout 为单次积压采集的上限。
	statsTimeout time.Duration
}

// newWorker 复制 Handler 表并校验执行窗口，构造阶段不调用 Store。
func newWorker[T any](config workerConfig, store Store, handlers map[string]taskHandler, observability Observability) (*Worker[T], error) {
	config, err := config.resolve()
	if err != nil {
		return nil, err
	}
	if len(handlers) == 0 {
		return nil, errors.New("queue worker handlers are empty")
	}
	for name, handler := range handlers {
		if name == "" || strings.TrimSpace(name) != name || handler == nil {
			return nil, errors.New("queue worker handler is invalid")
		}
	}
	retry, err := resolveRetryPolicy(config.Retry)
	if err != nil {
		return nil, err
	}
	telemetry, err := internaltelemetry.New(observability.Tracing, observability.Metrics)
	if err != nil {
		return nil, fmt.Errorf("create queue worker telemetry: %w", err)
	}
	var renewer LeaseRenewer
	if config.RenewLease {
		var ok bool
		if renewer, ok = store.(LeaseRenewer); !ok || !renewer.CanRenewLease() {
			return nil, errors.New("queue store does not support lease renewal")
		}
	}
	recorder, _ := store.(ErrorRecorder)
	aborted, abort := context.WithCancel(context.Background())
	return &Worker[T]{config: config, store: store, handlers: maps.Clone(handlers), retry: retry, log: observability.Logger.WithModule("queue"), telemetry: telemetry, runner: lifecycle.NewRunner(), renewer: renewer, recorder: recorder, aborted: aborted, abort: abort, metrics: observability.Metrics, statsTimeout: defaultStatsTimeout}, nil
}

// Start 阻塞运行所有领取循环；存储瞬时故障在循环内退避重试，只有 Store 违反契约时取消同实例其他循环并返回错误。
// 同一实例只能启动一次；Stop 先于 Start 时直接返回 nil。在途 Handler 只在 ctx 取消或 Stop 排空超时时被取消。
func (w *Worker[T]) Start(ctx context.Context) error {
	err := w.runner.Run(ctx, func(runCtx context.Context) error {
		// 生命周期事件每个实例只输出一次，不能依赖高频任务日志判断 Worker 是否启动。
		w.telemetry.InitConsumer(ctx, w.config.Queue, w.config.Name)
		w.log.WithContext(ctx).Infow("event", "queue.worker.started", "msg", "queue worker started", "queue", w.config.Queue, "worker", w.config.Name, "concurrency", w.config.Concurrency, "processing_enabled", !w.disabled)
		defer w.log.WithContext(ctx).Infow("event", "queue.worker.stopped", "msg", "queue worker stopped", "queue", w.config.Queue, "worker", w.config.Name)
		if unregister := w.registerStats(ctx); unregister != nil {
			defer func() {
				if err := unregister(); err != nil {
					w.log.WithContext(ctx).Warnw("event", "queue.stats.unregister_failed", "msg", "queue stats unregister failed", "queue", w.config.Queue, "worker", w.config.Name, "error", err)
				}
			}()
		}
		if w.disabled {
			// 复用 Runner 的停止信号，禁用消费不构造伪 Store，也不进入领取循环。
			w.log.WithContext(ctx).Debugw("event", "queue.worker.disabled", "msg", "queue worker processing disabled", "queue", w.config.Queue, "worker", w.config.Name)
			<-runCtx.Done()
			return nil
		}
		// 停止信号只结束领取（runCtx）；在途任务使用独立的执行 Context，与 HTTP Shutdown 一样先排空。
		execCtx, cancelExec := context.WithCancel(ctx)
		defer cancelExec()
		unwatch := context.AfterFunc(w.aborted, cancelExec)
		defer unwatch()
		group, groupCtx := errgroup.WithContext(runCtx)
		for range w.config.Concurrency {
			group.Go(func() error { return w.run(groupCtx, execCtx) })
		}
		if err := group.Wait(); err != nil {
			w.telemetry.RecordRuntimeFailure(ctx, w.config.Queue, w.config.Name)
			w.log.WithContext(ctx).Errorw("event", "queue.storage.failed", "msg", "queue storage failed", "queue", w.config.Queue, "worker", w.config.Name, "error", err)
			return err
		}
		return nil
	})
	if errors.Is(err, lifecycle.ErrAlreadyStarted) {
		return errors.New("queue worker already started")
	}
	return err
}

// registerStats 在 Store 支持统计时为本队列注册积压采集，返回注销函数；不支持、已关闭或注册失败时返回 nil。
// 注册失败只影响监控，记录日志后继续消费，不让 Worker 启动失败。
func (w *Worker[T]) registerStats(ctx context.Context) func() error {
	if w.statsDisabled || w.metrics == nil {
		return nil
	}
	source, ok := w.store.(StatsProvider)
	if !ok {
		return nil
	}
	if capability, ok := w.store.(StatsCapability); ok && !capability.CanReportStats() {
		return nil
	}
	unregister, err := RegisterStats(w.config.Queue, source, w.metrics, w.statsTimeout)
	if err != nil {
		w.log.WithContext(ctx).Warnw("event", "queue.stats.register_failed", "msg", "queue stats register failed", "queue", w.config.Queue, "worker", w.config.Name, "error", err)
		return nil
	}
	return unregister
}

// Stop 幂等停止领取新任务，并等待在途 Handler 执行完成及确认（排空）。
// ctx 带截止时间时，排空最多持续到截止时间前 StorageTimeout；超时后取消在途 Handler，
// 并用剩余的 StorageTimeout 立即释放其任务供重新领取。全部循环在 ctx 结束前退出时返回 nil，否则返回 ctx 的错误。
func (w *Worker[T]) Stop(ctx context.Context) error {
	drainCtx, cancel := w.drainContext(ctx)
	err := w.runner.Stop(drainCtx)
	cancel()
	if err == nil {
		return nil
	}
	w.abortOnce.Do(func() {
		w.log.WithContext(ctx).Warnw("event", "queue.worker.drain_aborted", "msg", "worker drain timed out; canceling tasks", "queue", w.config.Queue, "worker", w.config.Name)
		w.abort()
	})
	return w.runner.Stop(ctx)
}

// drainContext 为排空预留 StorageTimeout，确保中止后释放任务的存储操作仍在调用方预算内完成。
func (w *Worker[T]) drainContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if deadline, ok := ctx.Deadline(); ok {
		return context.WithDeadline(ctx, deadline.Add(-w.config.StorageTimeout))
	}
	return context.WithCancel(ctx)
}

// 存储瞬时故障（断连、超时、主从切换）按倍增退避重试，不退出 Worker；
// 未确认的任务由持久化租约到期恢复，不会被当作成功。
const (
	storageRetryMinBackoff = 500 * time.Millisecond
	storageRetryMaxBackoff = 30 * time.Second
)

// errInvalidReservation 表示 Store 实现返回了不满足契约的领取结果，属于实现缺陷，不重试。
var errInvalidReservation = errors.New("queue store returned an invalid reservation")

// run 用 ctx 控制领取与等待，用 execCtx 执行已领取的任务；ctx 取消后不再领取，但当前任务继续执行完。
func (w *Worker[T]) run(ctx, execCtx context.Context) error {
	failures := 0
	var retryDelay time.Duration
	for {
		if ctx.Err() != nil {
			return nil
		}
		now := time.Now()
		operationCtx, cancel := context.WithTimeout(ctx, w.config.StorageTimeout)
		reservation, err := w.store.Reserve(operationCtx, now.UTC(), w.config.Lease)
		cancel()
		if err == nil && reservation != nil {
			err = w.execute(execCtx, reservation, now)
			if err != nil && errtree.Only(err, ErrLeaseLost) {
				logger, _ := w.storageFailureLogger(ctx, err)
				logger.Warnw(
					"event", "queue.lease.lost", "msg", "task lease lost",
					"queue", w.config.Queue, "worker", w.config.Name,
				)
				err = nil
			}
		}
		if ctx.Err() != nil {
			// 停止后不再重试存储故障，未确认任务由租约恢复。
			var writeback *writebackError
			if errors.As(err, &writeback) {
				w.writebackLogger(ctx, writeback).Warnw(
					"event", "queue.storage.failed", "msg", "queue storage failed during shutdown",
					"queue", w.config.Queue, "worker", w.config.Name, "error", writeback.error,
				)
			}
			return nil
		}
		if errors.Is(err, errInvalidReservation) {
			return err
		}
		if err != nil {
			failures++
			if retryDelay == 0 {
				retryDelay = storageRetryMinBackoff
			} else {
				retryDelay = backoff.Next(retryDelay, storageRetryMaxBackoff)
			}
			w.telemetry.RecordRuntimeFailure(ctx, w.config.Queue, w.config.Name)
			logger, storageErr := w.storageFailureLogger(ctx, err)
			logger.Warnw(
				"event", "queue.storage.retrying", "msg", "queue storage failed; retrying",
				"queue", w.config.Queue, "worker", w.config.Name,
				"failures", failures, "retry_after", retryDelay, "error", storageErr,
			)
			if backoff.Wait(ctx, retryDelay) != nil {
				return nil
			}
			continue
		}
		if failures > 0 {
			w.log.WithContext(ctx).Infow("event", "queue.storage.recovered", "msg", "queue storage recovered", "queue", w.config.Queue, "worker", w.config.Name, "failures", failures)
			failures, retryDelay = 0, 0
		}
		if reservation == nil {
			if backoff.Wait(ctx, w.config.PollInterval) != nil {
				return nil
			}
		}
	}
}

// storageFailureLogger 恢复已结束任务的 trace，领取阶段的失败继续使用 Worker 上下文。
func (w *Worker[T]) storageFailureLogger(ctx context.Context, err error) (log.Logger, error) {
	var writeback *writebackError
	if errors.As(err, &writeback) {
		return w.writebackLogger(ctx, writeback), writeback.error
	}
	return w.log.WithContext(ctx), err
}

func (w *Worker[T]) writebackLogger(ctx context.Context, writeback *writebackError) log.Logger {
	ctx = trace.ContextWithSpanContext(ctx, writeback.span)
	return w.log.WithContext(ctx).With("task.id", writeback.taskID, "operation", writeback.operation)
}
