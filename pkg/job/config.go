package job

import (
	"encoding/json"
	"fmt"

	"github.com/jaggerzhuang1994/kratos-foundation/v2/proto/kratos_foundation_pb/config_pb"
	"google.golang.org/protobuf/encoding/protojson"
)

// jobConfig 保留共享配置中的原始条目，按本进程注册的 Cron 名称解码。
type jobConfig struct {
	Cron map[string]json.RawMessage `json:"cron,omitempty"`
}

// UnmarshalJSON 保留 Job 的字段匹配规则：顶层必须是对象，只有小写 cron 是协议字段。
func (c *jobConfig) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	if fields == nil {
		return fmt.Errorf("job config must be an object")
	}
	c.Cron = nil
	if raw := fields["cron"]; raw != nil {
		return json.Unmarshal(raw, &c.Cron)
	}
	return nil
}

func (c *jobConfig) resolve(name string, base cronConfig) (cronConfig, error) {
	if c == nil || c.Cron[name] == nil {
		return resolveCronConfig(base, nil)
	}
	var override config_pb.CronJob
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(c.Cron[name], &override); err != nil {
		return cronConfig{}, err
	}
	return resolveCronConfig(base, &override)
}

// cronConfig 是已合并的执行规则；没有指针，不与外部配置快照共享可变字段。
type cronConfig struct {
	// disabled 是否禁止新触发；不取消已经运行或排队的调用。
	disabled bool
	// schedule 周期调度表达式。
	schedule string
	// policy 同一 Manager 内的并发执行策略。
	policy ConcurrentPolicy
	// immediate 首次启动且启用时是否立即执行。
	immediate bool
	// pending Delay 等待容量，默认 1；0 不等待，-1 无界，不得小于 -1 或等于最大 int。
	pending int
}

// taskCronConfig 只在构造期读取 Task 默认值，避免热更新回调执行业务方法。
func taskCronConfig(def definition) cronConfig {
	result := cronConfig{policy: AllowOverlap, pending: 1}
	if task, ok := def.job.(ScheduleProvider); ok {
		result.schedule = task.Schedule()
	}
	if task, ok := def.job.(ConcurrentPolicyProvider); ok {
		result.policy = task.ConcurrentPolicy()
	}
	if task, ok := def.job.(RunImmediatelyProvider); ok {
		result.immediate = task.RunImmediately()
	}
	if task, ok := def.job.(MaxPendingRunsProvider); ok {
		result.pending = task.MaxPendingRuns()
	}
	if def.schedule != "" {
		result.schedule = def.schedule
	}
	if def.cron.concurrentPolicySet {
		result.policy = def.cron.concurrentPolicy
	}
	if def.cron.runImmediatelySet {
		result.immediate = def.cron.runImmediately
	}
	if def.cron.maxPendingRunsSet {
		result.pending = def.cron.maxPendingRuns
	}
	return result
}

// resolveCronConfig 每次都从注册快照重新合并；删除覆盖字段恢复下层值。
func resolveCronConfig(base cronConfig, override *config_pb.CronJob) (cronConfig, error) {
	if override != nil {
		if override.Disabled != nil {
			base.disabled = *override.Disabled
		}
		if override.Schedule != nil {
			base.schedule = *override.Schedule
		}
		if override.ConcurrentPolicy != nil {
			// 先校验完整枚举值，不能先转 uint8 导致未知值溢出成为有效策略。
			policy := *override.ConcurrentPolicy
			if policy < config_pb.JobConcurrentPolicy_ALLOW_OVERLAP || policy > config_pb.JobConcurrentPolicy_SKIP_IF_RUNNING {
				return cronConfig{}, fmt.Errorf("invalid concurrent policy %d", policy)
			}
			base.policy = ConcurrentPolicy(policy)
		}
		if override.RunImmediately != nil {
			base.immediate = *override.RunImmediately
		}
		if override.MaxPendingRuns != nil {
			base.pending = int(*override.MaxPendingRuns)
		}
	}
	if !base.policy.valid() {
		return cronConfig{}, fmt.Errorf("invalid concurrent policy %d", base.policy)
	}
	if base.pending < -1 || base.pending == int(^uint(0)>>1) {
		return cronConfig{}, fmt.Errorf("max pending runs must be -1 or a non-negative value below max int")
	}
	if base.schedule == "" {
		return cronConfig{}, fmt.Errorf("cron schedule is required")
	}
	return base, nil
}
