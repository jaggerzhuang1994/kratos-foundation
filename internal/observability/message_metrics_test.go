package observability

import (
	"errors"
	"testing"

	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
)

type failingMeter struct {
	metric.Meter
	name string
	err  error
}

func (m failingMeter) Int64Counter(name string, opts ...metric.Int64CounterOption) (metric.Int64Counter, error) {
	if name == m.name {
		return nil, m.err
	}
	return m.Meter.Int64Counter(name, opts...)
}

func (m failingMeter) Float64Histogram(name string, opts ...metric.Float64HistogramOption) (metric.Float64Histogram, error) {
	if name == m.name {
		return nil, m.err
	}
	return m.Meter.Float64Histogram(name, opts...)
}

func TestMessageMetricsRegistration(t *testing.T) {
	meter := noop.NewMeterProvider().Meter("test")
	const failure = "queue_consumer_failed_tasks_total"
	if _, err := NewMessageMetrics(meter, "queue", failure); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{
		"queue_consumer_messages_total", "queue_consumer_message_duration_seconds",
		"queue_consumer_attempts_total", "queue_consumer_attempt_duration_seconds",
		"queue_consumer_retries_total", failure, "queue_consumer_runtime_failures_total",
		"queue_producer_messages_total", "queue_producer_duration_seconds",
	} {
		t.Run(name, func(t *testing.T) {
			want := errors.New("instrument registration failed")
			got, err := NewMessageMetrics(failingMeter{Meter: meter, name: name, err: want}, "queue", failure)
			if got != nil || !errors.Is(err, want) {
				t.Fatalf("registration returned %v, %v", got, err)
			}
		})
	}
}
