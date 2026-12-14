// Package backoff 提供 Kafka 和持久化队列共用的可取消等待与有上限的退避计算。
package backoff

import (
	"context"
	"time"
)

// Wait 等待可取消的重试间隔，避免关停被 sleep 阻塞。
func Wait(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Next 计算不溢出且不超过上限的倍增退避时间。
func Next(current, maximum time.Duration) time.Duration {
	if current <= 0 || maximum <= 0 {
		return 0
	}
	if current > maximum/2 {
		return maximum
	}
	return min(current*2, maximum)
}
