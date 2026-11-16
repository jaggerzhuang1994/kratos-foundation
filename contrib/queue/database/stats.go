package database

import (
	"context"
	"errors"
	"time"

	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/queue"
)

// CanReportStats 在 Repo 实现 queue.StatsProvider 时为 true；Worker 据此决定是否自动注册积压统计。
func (s *Store) CanReportStats() bool {
	_, ok := s.repo.(queue.StatsProvider)
	return ok
}

// Stats 转发可选 Repo 统计能力；不支持时返回错误，不伪装成空队列。
func (s *Store) Stats(ctx context.Context, now time.Time) (queue.Stats, error) {
	provider, ok := s.repo.(queue.StatsProvider)
	if !ok {
		return queue.Stats{}, errors.New("database queue repo does not support stats")
	}
	return provider.Stats(ctx, now)
}
