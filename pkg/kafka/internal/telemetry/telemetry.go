package telemetry

import (
	"context"
	"time"

	"github.com/jaggerzhuang1994/kratos-foundation/v2/internal/observability"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/metrics"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/tracing"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

const instrumentationName = "github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/kafka"

// Telemetry 在对应能力启用时记录队列的 trace 和低基数 metrics。
type Telemetry struct {
	// tracer 消息生产与消费使用的 Tracer。
	tracer  trace.Tracer
	metrics *observability.MessageMetrics
}

// New 在启动阶段创建固定指标，使命名错误能阻止应用以残缺观测能力启动。
func New(
	tracingProvider tracing.Provider,
	metricsProvider metrics.Provider,
) (*Telemetry, error) {
	tracer := tracingProvider.Tracer(instrumentationName)
	instruments, err := observability.NewMessageMetrics(metricsProvider.Meter(instrumentationName), "kafka", "kafka_consumer_dead_letters_total")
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

func (t *Telemetry) RecordAttempt(
	ctx context.Context,
	span trace.Span,
	destination string,
	consumer string,
	attempt int,
	err error,
	duration time.Duration,
) {
	result := "success"
	if err != nil {
		result = "error"
		span.RecordError(err)
	}
	attributes := consumerMetricAttributes(destination, consumer, result)
	t.metrics.Attempts.Add(ctx, 1, attributes)
	t.metrics.AttemptDuration.Record(ctx, duration.Seconds(), attributes)
	span.AddEvent(
		"kafka.consume.attempt",
		trace.WithAttributes(
			attribute.Int("kafka.attempt", attempt),
			attribute.String("kafka.result", result),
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
		"kafka.consume.retry",
		trace.WithAttributes(attribute.Int("kafka.attempt", attempt)),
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
		event = "kafka.consume.permanent"
	case "retry_exhausted":
		event = "kafka.consume.retry_exhausted"
	default:
		return
	}
	span.AddEvent(
		event,
		trace.WithAttributes(attribute.Int("kafka.attempts", attempts)),
	)
}

func (t *Telemetry) RecordDeadLetter(
	ctx context.Context,
	span trace.Span,
	destination string,
	consumer string,
	result string,
) {
	t.metrics.Finalizations.Add(ctx, 1, consumerMetricAttributes(destination, consumer, result))
	event := "kafka.consume.dead_lettered"
	if result != "success" {
		event = "kafka.dead_letter.failed"
	}
	span.AddEvent(event)
}

// InitConsumer 在消费者启动时为低频结果写入 0：从未发生前没有序列，面板显示无数据而不是 0，
// increase(...) > 0 类告警也会因为没有起点而漏掉第一次。未配置死信时不初始化死信序列。
func (t *Telemetry) InitConsumer(ctx context.Context, destination, consumer string, deadLetter bool) {
	t.metrics.ConsumerRuntimeFailures.Add(ctx, 0, consumerMetricAttributes(destination, consumer, "error"))
	t.metrics.Retries.Add(ctx, 0, consumerMetricAttributes(destination, consumer, "scheduled"))
	if deadLetter {
		for _, result := range []string{"success", "error"} {
			t.metrics.Finalizations.Add(ctx, 0, consumerMetricAttributes(destination, consumer, result))
		}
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
		attribute.String("kafka.destination", destination),
		attribute.String("kafka.operation", operation),
		attribute.String("kafka.result", result),
	)
	t.metrics.ProducerMessages.Add(ctx, count, attributes)
	t.metrics.ProducerDuration.Record(ctx, duration.Seconds(), attributes)
}

func consumerMetricAttributes(destination, consumer, result string) metric.MeasurementOption {
	return metric.WithAttributes(
		attribute.String("kafka.destination", destination),
		attribute.String("kafka.consumer", consumer),
		attribute.String("kafka.result", result),
	)
}
