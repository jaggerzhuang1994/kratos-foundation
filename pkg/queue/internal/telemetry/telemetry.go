package telemetry

import (
	"context"
	"errors"
	"time"

	"github.com/jaggerzhuang1994/kratos-foundation/v2/internal/observability"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/metrics"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/tracing"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

const instrumentationName = "github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/queue"

// Telemetry 在对应能力启用时记录队列的 trace 和低基数 metrics。
type Telemetry struct {
	// tracer 创建队列投递与消费 Span。
	tracer  trace.Tracer
	metrics *observability.MessageMetrics
}

// New 在启动阶段创建固定指标，使命名错误能阻止应用以残缺观测能力启动。
func New(
	tracingProvider tracing.Provider,
	metricsProvider metrics.Provider,
) (*Telemetry, error) {
	tracer := tracingProvider.Tracer(instrumentationName)
	instruments, err := observability.NewMessageMetrics(metricsProvider.Meter(instrumentationName), "queue", "queue_consumer_failed_tasks_total")
	if err != nil {
		return nil, err
	}
	return &Telemetry{tracer: tracer, metrics: instruments}, nil
}

// Tracer 返回队列运行时使用的 tracer。
func (t *Telemetry) Tracer() trace.Tracer {
	return t.tracer
}

func (t *Telemetry) RecordMessage(
	ctx context.Context,
	destination string,
	consumer string,
	result string,
	duration time.Duration,
) {
	attributes := consumerMetricAttributes(destination, consumer, result)
	t.metrics.ConsumerMessages.Add(ctx, 1, attributes)
	t.metrics.ConsumerDuration.Record(ctx, duration.Seconds(), attributes)
}

// RecordAttempt 记录本次尝试。cause 仅传框架分类，空串表示成功。
func (t *Telemetry) RecordAttempt(
	ctx context.Context,
	span trace.Span,
	destination string,
	consumer string,
	attempt int,
	cause string,
	duration time.Duration,
) {
	result := "success"
	if cause == "stopped" {
		result = "stopped"
	} else if cause != "" {
		result = "error"
		span.RecordError(errors.New(cause))
	}
	attributes := consumerMetricAttributes(destination, consumer, result)
	t.metrics.Attempts.Add(ctx, 1, attributes)
	t.metrics.AttemptDuration.Record(ctx, duration.Seconds(), attributes)
	span.AddEvent(
		"queue.consume.attempt",
		trace.WithAttributes(
			attribute.Int("queue.attempt", attempt),
			attribute.String("queue.result", result),
		),
	)
}

func (t *Telemetry) RecordRetry(
	ctx context.Context,
	span trace.Span,
	destination string,
	consumer string,
	attempt int,
) {
	t.metrics.Retries.Add(ctx, 1, consumerMetricAttributes(destination, consumer, "scheduled"))
	span.AddEvent(
		"queue.consume.retry",
		trace.WithAttributes(attribute.Int("queue.attempt", attempt)),
	)
}

// RecordFinalClassification 只接受固定失败分类作为事件名，并且不附加原始错误文本。
func (t *Telemetry) RecordFinalClassification(
	span trace.Span,
	classification string,
	attempts int,
) {
	var event string
	switch classification {
	case "permanent":
		event = "queue.consume.permanent"
	case "retry_exhausted":
		event = "queue.consume.retry_exhausted"
	default:
		return
	}
	span.AddEvent(
		event,
		trace.WithAttributes(attribute.Int("queue.attempts", attempts)),
	)
}

func (t *Telemetry) RecordFailure(
	ctx context.Context,
	span trace.Span,
	destination string,
	consumer string,
	result string,
) {
	t.metrics.Finalizations.Add(ctx, 1, consumerMetricAttributes(destination, consumer, result))
	event := "queue.task.failed"
	if result != "success" {
		event = "queue.failure.persist_failed"
	}
	span.AddEvent(event)
}

// InitConsumer 在消费者启动时为低频结果写入 0：从未发生前没有序列，面板显示无数据而不是 0，
// increase(...) > 0 类告警也会因为没有起点而漏掉第一次。
func (t *Telemetry) InitConsumer(ctx context.Context, destination, consumer string) {
	t.metrics.ConsumerRuntimeFailures.Add(ctx, 0, consumerMetricAttributes(destination, consumer, "error"))
	t.metrics.Retries.Add(ctx, 0, consumerMetricAttributes(destination, consumer, "scheduled"))
	for _, result := range []string{"success", "error"} {
		t.metrics.Finalizations.Add(ctx, 0, consumerMetricAttributes(destination, consumer, result))
	}
}

func (t *Telemetry) RecordRuntimeFailure(ctx context.Context, destination, consumer string) {
	t.metrics.ConsumerRuntimeFailures.Add(
		ctx,
		1,
		consumerMetricAttributes(destination, consumer, "error"),
	)
}

// RecordProducer 记录一次生产者调用的结果和耗时。
func (t *Telemetry) RecordProducer(
	ctx context.Context,
	destination string,
	operation string,
	result string,
	count int64,
	duration time.Duration,
) {
	attributes := metric.WithAttributes(
		attribute.String("queue.destination", destination),
		attribute.String("queue.operation", operation),
		attribute.String("queue.result", result),
	)
	t.metrics.ProducerMessages.Add(ctx, count, attributes)
	t.metrics.ProducerDuration.Record(ctx, duration.Seconds(), attributes)
}

func consumerMetricAttributes(destination, consumer, result string) metric.MeasurementOption {
	return metric.WithAttributes(
		attribute.String("queue.destination", destination),
		attribute.String("queue.consumer", consumer),
		attribute.String("queue.result", result),
	)
}
