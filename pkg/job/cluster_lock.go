package job

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/lock"
)

// minClusterLockTTL 是集群锁租约的下限；过短的租约来不及续租，也吸收不了副本间的时钟偏差。
const minClusterLockTTL = time.Second

// errClusterLockLost 表示执行期间续租失败，任务 Context 以此为原因取消。
var errClusterLockLost = errors.New("job cluster lock lost")

// clusterLock 保存 WithClusterLock 的参数。
type clusterLock struct {
	// locker 提供分布式租约，通常为 contrib/lock/redis。
	locker lock.Locker
	// key 逻辑锁键；空值使用 "job:" + 任务名。
	key string
	// ttl 每次触发持有的租约时长，执行期间按 ttl/3 续租。
	ttl time.Duration
	// refreshing 限制同一注册任务最多有一次在途续租，包括上轮取消后尚未返回的 I/O。
	refreshing chan struct{}
}

// WithClusterLock 让周期任务在共享同一 Locker 的所有实例中每次触发只执行一次：触发时先 TryLock，
// 拿到租约的实例执行，其余实例跳过本轮（job_triggers_skipped_total reason=cluster_locked）。
//
// 执行期间每 ttl/3 续租一次；单次续租预算为 ttl/3，失败或超时时无法确认租约仍然有效，任务 Context 立即取消，避免两个实例同时执行。
// 任务结束时取消续租，不等待底层 I/O。每个注册任务最多一个在途续租，等待上次请求也计入本次预算。
// 执行结束后不主动释放，租约保留到 TTL 自然过期，用来吸收副本间的时钟偏差，防止另一实例在同一触发点
// 稍晚再执行一次。因此 ttl 应大于副本间可能的时钟偏差、小于调度间隔，且不小于 1s。
// key 为空时使用 "job:" + 任务名；多个应用共享同一 Redis 时应带上应用名，避免同名任务互相阻塞。
// 取锁出错（如 Redis 不可用）时本轮不执行并返回错误，交给 WithErrorHandler。
func WithClusterLock(locker lock.Locker, key string, ttl time.Duration) CronOption {
	return func(options *cronOptions) {
		options.clusterLock = &clusterLock{
			locker: locker, key: strings.TrimSpace(key), ttl: ttl,
			refreshing: make(chan struct{}, 1),
		}
	}
}

func (c *clusterLock) validate(name string) error {
	if c.locker == nil {
		return errors.New("cluster lock requires a locker")
	}
	if c.ttl < minClusterLockTTL {
		return fmt.Errorf("cluster lock ttl must be at least %s", minClusterLockTTL)
	}
	if c.key == "" {
		c.key = "job:" + name
	}
	return nil
}

func (c *clusterLock) middleware(log moduleLog, name string, metrics jobAdmissionMetrics) Middleware {
	return func(next Handler) Handler {
		return func(ctx context.Context) (result error) {
			lease, err := c.locker.TryLock(ctx, c.key, c.ttl)
			if errors.Is(err, lock.ErrNotAcquired) {
				// 其他实例已执行本轮，属于正常分工，只记指标与 Debug。
				metrics.reportSkipped(ctx, name, "cluster_locked")
				log.WithContext(ctx).With("event", "job.trigger.skipped", "job", name, "reason", "cluster_locked").Debug("job trigger skipped")
				return nil
			}
			if err != nil {
				return fmt.Errorf("acquire job cluster lock: %w", err)
			}
			runCtx, cancel := context.WithCancelCause(ctx)
			defer cancel(nil)
			renewCtx, stopRenewal := context.WithCancel(runCtx)
			var wg sync.WaitGroup
			wg.Go(func() { c.keepAlive(renewCtx, cancel, lease, log, name) })
			defer func() {
				// 只等待续租调度退出，不让已发出的网络请求阻塞收尾。
				stopRenewal()
				wg.Wait()
				if cause := context.Cause(runCtx); errors.Is(cause, errClusterLockLost) && ctx.Err() == nil {
					result = errors.Join(result, cause)
				}
			}()
			return next(runCtx)
		}
	}
}

// keepAlive 在执行期间续租；续租失败时以 errClusterLockLost 取消任务 Context。
func (c *clusterLock) keepAlive(ctx context.Context, cancel context.CancelCauseFunc, lease lock.Lease, log moduleLog, name string) {
	ticker := time.NewTicker(c.ttl / 3)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := c.refresh(ctx, lease); err != nil {
				if ctx.Err() != nil {
					return
				}
				cancel(errClusterLockLost)
				log.WithContext(ctx).With("event", "job.cluster_lock.lost", "job", name, "error", err).Warn("job cluster lock lost; canceling run")
				return
			}
		}
	}
}

// refresh 的预算包含等待上一次 I/O 的时间。Redis 在途读写可能迟于 Context 返回，
// 因此由调度协程判定超时，底层调用返回后自行归还名额并投递结果。
func (c *clusterLock) refresh(ctx context.Context, lease lock.Lease) error {
	deadline := time.Now().Add(c.ttl / 3)
	ctx, stop := context.WithDeadline(ctx, deadline)
	defer stop()
	select {
	case c.refreshing <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}

	done := make(chan error, 1)
	go func() {
		err := ctx.Err()
		if err == nil {
			err = lease.Refresh(ctx, c.ttl)
		}
		<-c.refreshing
		done <- err
	}()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-done:
		// 结果与超时同时就绪时，不能把迟到的成功当作续租确认。
		if !time.Now().Before(deadline) {
			return context.DeadlineExceeded
		}
		return err
	}
}
