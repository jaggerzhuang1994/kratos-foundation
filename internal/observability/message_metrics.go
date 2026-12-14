package observability

import "go.opentelemetry.io/otel/metric"

// MessageMetrics 保存消息投递与消费的指标。标签、记录时机和追踪由各领域决定。
type MessageMetrics struct {
	ConsumerMessages metric.Int64Counter
	ConsumerDuration metric.Float64Histogram
	Attempts         metric.Int64Counter
	AttemptDuration  metric.Float64Histogram
	Retries          metric.Int64Counter
	// Finalizations 记录 Kafka 死信投递或 Queue 失败归档的结果。
	Finalizations           metric.Int64Counter
	ConsumerRuntimeFailures metric.Int64Counter
	ProducerMessages        metric.Int64Counter
	ProducerDuration        metric.Float64Histogram
}

// NewMessageMetrics 按固定顺序注册指标。finalizationName 由各领域传入完整指标名。
func NewMessageMetrics(meter metric.Meter, prefix, finalizationName string) (*MessageMetrics, error) {
	m := new(MessageMetrics)
	var err error
	m.ConsumerMessages, err = meter.Int64Counter(prefix+"_consumer_messages_total", metric.WithUnit("{message}"))
	if err != nil {
		return nil, err
	}
	m.ConsumerDuration, err = meter.Float64Histogram(prefix+"_consumer_message_duration_seconds", metric.WithUnit("s"))
	if err != nil {
		return nil, err
	}
	m.Attempts, err = meter.Int64Counter(prefix+"_consumer_attempts_total", metric.WithUnit("{attempt}"))
	if err != nil {
		return nil, err
	}
	m.AttemptDuration, err = meter.Float64Histogram(prefix+"_consumer_attempt_duration_seconds", metric.WithUnit("s"))
	if err != nil {
		return nil, err
	}
	m.Retries, err = meter.Int64Counter(prefix+"_consumer_retries_total", metric.WithUnit("{retry}"))
	if err != nil {
		return nil, err
	}
	m.Finalizations, err = meter.Int64Counter(finalizationName, metric.WithUnit("{message}"))
	if err != nil {
		return nil, err
	}
	m.ConsumerRuntimeFailures, err = meter.Int64Counter(prefix+"_consumer_runtime_failures_total", metric.WithUnit("{failure}"))
	if err != nil {
		return nil, err
	}
	m.ProducerMessages, err = meter.Int64Counter(prefix+"_producer_messages_total", metric.WithUnit("{message}"))
	if err != nil {
		return nil, err
	}
	m.ProducerDuration, err = meter.Float64Histogram(prefix+"_producer_duration_seconds", metric.WithUnit("s"))
	if err != nil {
		return nil, err
	}
	return m, nil
}
