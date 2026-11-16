package queue

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/log"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/metrics"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/observability"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/tracing"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// Observability 是任务投递与执行所需的日志、追踪和指标依赖。
// 三个依赖均为必需项，借用应用实例，由组装层管理生命周期。
type Observability = observability.Observability

// NewObservability 复用应用注入的观测依赖，供显式组装及 Wire 自动构造。
// 不创建资源、不读取全局实例、不改变启用状态；cleanup 仍由原 provider 负责。
func NewObservability(logger log.Logger, tracingProvider tracing.Provider, metricsProvider metrics.Provider) Observability {
	return observability.New(logger, tracingProvider, metricsProvider)
}

// RegisterStats 为一个固定业务队列名注册同步于指标采集的只读回调，无后台 goroutine。
// timeout 必须为正；source 必须遵守 Context 取消。Worker 默认在 Start 时自动注册（见 WorkerConfig.DisableStats），
// 通常不需要显式调用；为没有 Worker 的进程（只投递）或自定义采集超时时再显式调用。
//
// 同一 Provider/队列名重复注册时共享第一次注册的回调（source 与 timeout 以第一次为准），按引用计数在最后一个
// cleanup 调用时注销，因此显式注册与 Worker 自动注册可以并存，不会重复查询或重复输出。同一 Provider 下
// 同名队列必须指向同一个 Store。Provider 的动态类型不可比较时无法识别重复，每次注册独立的回调。
// 返回的 cleanup 由组装层在关闭 source 连接和 Provider 前调用，可重复调用；不释放借用资源。
func RegisterStats(name string, source StatsProvider, provider metrics.Provider, timeout time.Duration) (func() error, error) {
	if name == "" || strings.TrimSpace(name) != name || timeout <= 0 {
		return nil, errors.New("queue stats requires a queue name and positive timeout")
	}
	if source == nil || provider == nil {
		return nil, errors.New("queue stats requires a stats source and metrics provider")
	}
	if !reflect.TypeOf(provider).Comparable() {
		unregister, err := registerStatsCallback(name, source, provider, timeout)
		if err != nil {
			return nil, err
		}
		return onceCleanup(unregister), nil
	}
	key := statsKey{provider: provider, name: name}
	statsRegistry.Lock()
	defer statsRegistry.Unlock()
	entry := statsRegistry.entries[key]
	if entry == nil {
		unregister, err := registerStatsCallback(name, source, provider, timeout)
		if err != nil {
			return nil, err
		}
		entry = &statsEntry{unregister: unregister}
		statsRegistry.entries[key] = entry
	}
	entry.refs++
	return onceCleanup(func() error { return releaseStats(key, entry) }), nil
}

// statsKey 识别同一 Provider 下的一个逻辑队列。
type statsKey struct {
	// provider 是注册回调的指标 Provider，动态类型可比较时才作为键。
	provider metrics.Provider
	// name 是队列的逻辑目的地名称。
	name string
}

// statsEntry 是一个已注册的统计回调及其引用数。
type statsEntry struct {
	// refs 是尚未调用 cleanup 的注册次数。
	refs int
	// unregister 注销 OTel 回调。
	unregister func() error
}

// statsRegistry 按 Provider/队列名共享统计回调，进程内全局；只在注册和注销时加锁，不影响采集。
var statsRegistry = struct {
	sync.Mutex
	// entries 保存仍有引用的回调。
	entries map[statsKey]*statsEntry
}{entries: map[statsKey]*statsEntry{}}

// releaseStats 减少一次引用，最后一次引用时在锁外注销回调：注销会等待进行中的采集结束，不能阻塞其他注册。
func releaseStats(key statsKey, entry *statsEntry) error {
	statsRegistry.Lock()
	entry.refs--
	last := entry.refs == 0
	if last {
		delete(statsRegistry.entries, key)
	}
	statsRegistry.Unlock()
	if !last {
		return nil
	}
	return entry.unregister()
}

// onceCleanup 让 cleanup 可重复调用，只有第一次生效。
func onceCleanup(cleanup func() error) func() error {
	var once sync.Once
	var err error
	return func() error {
		once.Do(func() { err = cleanup() })
		return err
	}
}

// registerStatsCallback 创建统计指标并注册采集回调，返回注销函数。
func registerStatsCallback(name string, source StatsProvider, provider metrics.Provider, timeout time.Duration) (func() error, error) {
	meter := provider.Meter("github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/queue")
	tasks, err := meter.Int64ObservableGauge("queue_tasks")
	if err != nil {
		return nil, err
	}
	age, err := meter.Float64ObservableGauge("queue_oldest_ready_age_seconds", metric.WithUnit("s"))
	if err != nil {
		return nil, err
	}
	success, err := meter.Int64ObservableGauge("queue_stats_collection_success")
	if err != nil {
		return nil, err
	}
	known, err := meter.Int64ObservableGauge("queue_stats_oldest_ready_known")
	if err != nil {
		return nil, err
	}
	registration, err := meter.RegisterCallback(func(ctx context.Context, observer metric.Observer) error {
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		now := time.Now()
		stats, err := source.Stats(ctx, now)
		attrs := metric.WithAttributes(attribute.String("queue_destination", name))
		// 失败不输出任务数或年龄，不将不可用源误报为空队列；错误交给 OTel 错误处理边界。
		if err == nil {
			err = ctx.Err()
		}
		if err != nil {
			observer.ObserveInt64(success, 0, attrs)
			observer.ObserveInt64(known, 0, attrs)
			return err
		}
		observer.ObserveInt64(success, 1, attrs)
		for _, value := range []struct {
			// state 为固定任务状态标签，避免使用任务 ID 等高基数值。
			state string
			// count 为本次快照中该状态的任务数。
			count int64
		}{
			{"ready", stats.Ready}, {"scheduled", stats.Scheduled}, {"running", stats.Running}, {"failed", stats.Failed},
		} {
			observer.ObserveInt64(tasks, value.count, metric.WithAttributes(attribute.String("queue_destination", name), attribute.String("state", value.state)))
		}
		if !stats.OldestReadyKnown {
			observer.ObserveInt64(known, 0, attrs)
			return nil
		}
		observer.ObserveInt64(known, 1, attrs)
		seconds := float64(0)
		if stats.Ready > 0 {
			seconds = max(0, now.Sub(stats.OldestReadyAt).Seconds())
		}
		observer.ObserveFloat64(age, seconds, attrs)
		return nil
	}, tasks, age, success, known)
	if err != nil {
		return nil, err
	}
	return registration.Unregister, nil
}
