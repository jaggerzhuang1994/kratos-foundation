package kafka

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/twmb/franz-go/pkg/kgo"
)

// producerClient 是 Producer 独占的 franz-go 网络与关闭边界。
type producerClient interface {
	ProduceSync(context.Context, ...*kgo.Record) kgo.ProduceResults
	Close()
}

// newProducer 将已创建的 Client 交给单个 Producer，并返回仅关闭一次的 cleanup。
func newProducer(client producerClient, topic string) (*producer, func()) {
	var closeOnce sync.Once
	cleanup := func() {
		closeOnce.Do(client.Close)
	}
	return &producer{client: client, topic: topic}, cleanup
}

type producer struct {
	// client 独占的 Kafka 生产客户端，由构造返回的 cleanup 关闭。
	client producerClient
	topic  string
}

var _ Producer = (*producer)(nil)

// Publish 同步将一条消息写入 Producer 配置的 Kafka Topic。
func (p *producer) Publish(ctx context.Context, message *Message) error {
	if message == nil {
		return errors.New("kafka queue message is nil")
	}
	if err := p.client.ProduceSync(ctx, encodeRecord(p.topic, message)).FirstErr(); err != nil {
		return fmt.Errorf("produce Kafka record to %q: %w", p.topic, err)
	}
	return nil
}

// PublishBatch 同步写入多条消息，并以 BatchError 报告逐条失败。
func (p *producer) PublishBatch(ctx context.Context, messages []*Message) error {
	if len(messages) == 0 {
		return nil
	}
	for index, message := range messages {
		if message == nil {
			return fmt.Errorf("kafka queue message %d is nil", index)
		}
	}
	records := make([]*kgo.Record, len(messages))
	for index, message := range messages {
		records[index] = encodeRecord(p.topic, message)
	}
	results := p.client.ProduceSync(ctx, records...)
	failures := collectBatchFailures(messages, records, results)
	if len(failures) > 0 {
		return &BatchError{Failures: failures}
	}
	return nil
}

// collectBatchFailures 按 Record 指针将 franz-go 的完成顺序重新对齐到输入顺序。
func collectBatchFailures(
	messages []*Message,
	records []*kgo.Record,
	results kgo.ProduceResults,
) []BatchFailure {
	// ProduceSync 等待每条记录完成，结果顺序可能与输入顺序不同。
	resultErrors := make(map[*kgo.Record]error)
	for _, result := range results {
		if result.Err != nil {
			resultErrors[result.Record] = result.Err
		}
	}
	var failures []BatchFailure
	for index, record := range records {
		if resultErr := resultErrors[record]; resultErr != nil {
			failures = append(failures, BatchFailure{
				Index:     index,
				MessageID: messages[index].ID,
				Err:       resultErr,
			})
		}
	}
	return failures
}
