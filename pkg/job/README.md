# Job

`pkg/job` 声明 Cron、Once 和 Daemon 任务。`bootstrap.Spec.Job()` 使用 Wire 共享的 job.Spec；`bootstrap.NewJobBootstrap` 注入应用的 config.Manager，构造 Manager 并登记 Runtime。Job 默认只提供本进程内、同一 Manager 中同一注册名称的并发控制，不同 Manager 和进程互不协调；多副本部署需要每次触发只执行一次的 Cron 使用 [集群单例](#集群单例)。

## 声明与优先级

Cron 的定时、并发策略、启动立即执行和等待容量四项参数逐字段按 **配置 > 注册时显式指定 > Task 自身声明 > 框架默认值** 解析。Task 可分别实现以下可选接口，不必全部实现；方法只在 Manager 构造时调用一次，后续热更新复用这份基线。

| 参数 | 配置字段 | 注册声明 | Task 可选方法 | 框架默认值 |
| --- | --- | --- | --- | --- |
| 定时规则 | `schedule` | RegisterCron 的非空 schedule | `Schedule() string` | 无，合并后必须非空且合法 |
| 并发策略 | `concurrent_policy` | `WithConcurrentPolicy(...)` | `ConcurrentPolicy() job.ConcurrentPolicy` | `AllowOverlap` |
| 启动立即执行 | `run_immediately` | `RunImmediately(bool)` | `RunImmediately() bool` | false |
| Delay 容量 | `max_pending_runs` | `WithMaxPendingRuns(int)` | `MaxPendingRuns() int` | 1 |

`disabled` 仅由配置控制，省略或 null 时默认 false（启用），没有对应的注册选项或 Task 默认方法；它只适用于已注册 Cron。

下面是可放入业务组装包的完整声明示例。Task 的 Run 承担业务工作，Boot 只登记已注入的 Task。

```go
package assembly

import (
    "context"
    "github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/bootstrap"
    "github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/job"
)

type RefreshTask struct{}
func (*RefreshTask) Run(ctx context.Context) error { return ctx.Err() } // 替换为实际业务逻辑。
func (*RefreshTask) Schedule() string { return "@every 1m" }
func (*RefreshTask) ConcurrentPolicy() job.ConcurrentPolicy { return job.SkipIfRunning }
func (*RefreshTask) RunImmediately() bool { return true }
func (*RefreshTask) MaxPendingRuns() int { return 2 }

func Boot(_ bootstrap.InfrastructureBootstrap, spec *bootstrap.Spec, task *RefreshTask) bootstrap.Bootstrap {
    spec.Job().RegisterCron("refresh", "", task, job.RunImmediately(false))
    return bootstrap.Bootstrap{}
}
```

空注册表达式表示使用 Task 或配置。配置中的空字符串是显式覆盖，因表达式无效而报错。配置使用 optional 字段，false、0、ALLOW_OVERLAP 都是有效的显式覆盖。有效快照中删除某个覆盖字段或将其设为 null，会重新使用注册/Task 基线。来源如何合并和删除字段仍遵循 [Config 语义](../config/README.md#来源与合并)。修改已经传入的 Spec 或 Task 默认方法不产生热更新。

```yaml
job:
  cron:
    refresh:
      disabled: false
      schedule: "*/10 * * * * *"
      concurrent_policy: DELAY_IF_RUNNING
      run_immediately: false
      max_pending_runs: 1
```

表达式支持五字段、六字段（含秒）以及 `@hourly`、`@every 1m` 等描述符，时区由 `job.WithLocation` 指定。API 和 worker 可共用 `job.cron`。启动和热更新都只解析当前进程通过 `RegisterCron` 注册的同名条目，其他条目会被忽略。Once 和 Daemon 按各自的注册方式执行。三种并发枚举为 `ALLOW_OVERLAP`、`DELAY_IF_RUNNING`、`SKIP_IF_RUNNING`；旧分布式策略不再支持。

## 配置热更新与生命周期

`NewManager(logger, spec, tracing, metrics, configManager)` 在有 Cron 注册且传入 configManager 时读取配置，Start 重读最新快照并订阅 `job`，Stop 取消订阅。Bootstrap 会注入应用的 config.Manager。直接构造时可传 nil，仅使用静态声明。由 App 管理 Start/Stop，应用先停止任务，再清理 Config Manager、日志和遥测资源。

每次更新先校验本进程的全部 Cron。任何一个的配置无法解析、表达式无效或并发参数非法，都会拒绝整批更新，记录 `WARN job.config.rejected` 并保留上一份有效规则；初次构造或启动时无效则返回错误。合法变更记录 `INFO job.config.applied`。Config Manager 按轮询快照通知，短时间多次更新可能合并。

新表达式重新计算后续调度，旧周期不补跑。调度控制循环通过替换 robfig 条目应用更新，不等待正在执行的 Task。`run_immediately` 仅在 Manager 首次 Start 且任务启用时生效；构造后、Start 前的配置变化仍会影响本次启动。启动时禁用则跳过立即执行，运行中修改此字段、重新启用或修改定时规则都不会补触发。进程重启创建新的 Manager 后重新判断，不是跨进程生命周期只执行一次。

`disabled: true` 先在现有 gate 锁内关闭新调用准入，再由调度控制循环移除条目；与禁用同时发生的调用，以是否已经取得执行或等待名额为界。已经执行和已经排队的调用继续完成，不取消任务 Context。有效配置快照中将 disabled 设为 false、删除覆盖或设为 null 后从当前时间恢复后续周期（源文件省略字段是否能删除旧值仍遵循 Config 合并语义），不补跑停用期间的周期。禁用时仍校验表达式、并发策略和容量，不能借此隐藏非法配置。有效更新记录 `INFO event=job.config.applied`；无效更新保留旧规则，记录 `WARN event=job.config.rejected`。

并发规则与容量作用于后续触发；正在执行的任务继续，已经排队的调用仍等待串行执行。切换策略保留运行计数，AllowOverlap 改成 Skip/Delay 时不会丢失旧调用。缩容不丢弃已有等待，只限制新增等待；切到 AllowOverlap 后，新调用可能先于旧等待执行，不保证严格 FIFO 或公平性。容量只限制 Delay 的等待数，不限制 AllowOverlap 的并行数。

```mermaid
flowchart TD
 A([构造 Manager]) --> B[读取 Task 和注册基线 合并 job.cron]
 B --> C{整批校验通过?}
 C -- 否 --> X([返回错误])
 C -- 是 --> C1[按声明顺序 INFO job.registered]
 C1 --> D[含 Cron 时 Start 重读配置并建立订阅]
 D -- 失败 --> X
 D -- 成功 --> E[启动调度控制循环和任务]
 E --> E1{含 Cron?}
 E1 -- 是 --> E2[启动并向底层调度器提交首批规则 INFO job.cron.started]
 E1 -- 否 --> E3[继续执行和调度]
 E2 --> E3
 U([Config 异步回调]) --> V[锁外解析整批快照]
 V -- 无效 --> W[WARN job.config.rejected 保留旧规则]
 V -- 有效 --> L[获取 Manager 状态锁]
 L --> S{正在停机?}
 S -- 是 --> Z[释放锁 忽略更新]
 S -- 否 --> G[逐任务获取 gate 锁 更新启用状态和策略 释放 gate 锁]
 G --> H[发布新调度声明 释放 Manager 锁]
 H --> I[INFO job.config.applied]
 I --> J{控制循环锁外检查 disabled}
 J -- 是 --> J1[移除 robfig 条目 保留任务和上下文]
 J -- 否 --> J2[替换后续调度 不补触发 immediate]
 J1 --> E3
 J2 --> E3
 W --> E3
 E3 --> K([Stop 或父 Context 取消])
 K --> M[状态锁内标记停止 取出取消函数 释放锁]
 M --> N[锁外取消订阅 关闭 Cron 准入 放弃 Delay 等待 取消 Once/Daemon 通知调度控制循环退出]
 N --> O[调度器不再触发 等待已准入的 Cron 调用完成]
 O -- 截止前预留期仍未完成 --> O1[WARN job.cron.drain_aborted 取消 Cron 执行 Context]
 O1 -- 超过 Stop Context --> P([返回超时 收敛继续])
 O1 -- 完成 --> Q
 O -- 完成 --> Q([结束])
 Z --> Q
```

### 停机排空

调用 `Stop` 时，Once 和 Daemon 立即取消。Cron 拒绝新触发（`reason="stopping"`），放弃 Delay 队列中的等待（`job_wait_duration_seconds{result="canceled"}`），让已经开始的任务继续执行。直接取消运行时的父 Context 会立即取消所有任务。

没有截止时间时，`Stop` 一直等待。有截止时间时，Cron 预留 `min(1s, 剩余预算/2)` 用于收尾。进入预留期仍未结束时，记录 `WARN job.cron.drain_aborted` 并取消在途任务。使用集群锁时，任务退出会停止续租，锁按 TTL 自然过期。应用的[停机预算](../app/README.md#停机排空与取消边界)应覆盖最长执行时间和收尾时间。

## Delay 容量

`DelayIfRunning` 默认最多一轮执行、一轮等待。`max_pending_runs=0` 不保留等待，-1 表示无界等待；小于 -1 或最大 int 拒绝。满额触发跳过并记录 `WARN event=job.trigger.skipped reason=pending_full`，不调用 ErrorHandler；SkipIfRunning 使用同一事件并标记 `reason=already_running`。需要逐轮可靠处理的工作使用持久队列。

`WithDelayOverflowHandler(func(context.Context, job.DelayOverflow) error)` 可注入满额通知，事件含 Name、Policy、MaxPendingRuns。回调在锁外同步调用，不占执行名额；可能并发发生，业务负责并发安全、超时和去重。回调成功仍跳过本轮，错误或 panic 转换结果交给 Cron ErrorHandler；框架不重试。配置热更新不替换此回调。

启用 Job 指标时，准入 gate 额外暴露以下低基数指标：`job_triggers_skipped_total{job_name,reason}` 统计 `disabled`、`already_running`、`pending_full`、`stopping`（停机排空期间到达）等未准入触发；`job_pending{job_name}` 表示 Delay 策略当前等待数量；`job_wait_duration_seconds{job_name,result}` 在等待结束时按 `admitted` 或 `canceled` 记录耗时。它们不等同于任务执行失败，只有真正进入 Handler 的调用才计入 `job_runs_total`、`job_duration_seconds` 和 `job_running`。Manager 构造时为每个已注册任务写入 `job_runs_total{status="success|failure|stopped"}` 与 `job_running` 的 0 值，面板能区分“没接入”和“没发生”，`increase(...) > 0` 告警也不会漏掉第一次失败。

任务名标签为 `job_name`。v2.10.1 及以前用的是 `job`，与 Prometheus 采集任务标签冲突，抓取后被改名为 `exported_job`；现已不再上报，查询请改用 `job_name`。

```mermaid
flowchart TD
 A([Cron 并发触发]) --> B[获取本任务 gate 互斥锁]
 B --> C{Context 已取消?}
 C -- 是 --> R[释放锁 返回取消]
 C -- 否 --> C1{已禁用?}
 C1 -- 是 --> C2[释放锁 增加 skipped reason=disabled]
 C2 --> Z
 C1 -- 否 --> D{允许重叠 或没有运行和等待?}
 D -- 是 --> E[增加运行数 释放锁]
 D -- 否 --> F{Skip 策略?}
 F -- 是 --> S[释放锁 增加 skipped reason=already_running WARN job.trigger.skipped]
 F -- 否 --> G{Delay 等待已满?}
 G -- 是 --> H[释放锁 增加 skipped reason=pending_full WARN job.trigger.skipped]
 H --> I[锁外调用可选业务通知 含外部超时]
 I -- 错误或 panic --> J[交给 ErrorHandler]
 I -- 成功 --> Z([跳过结束])
 G -- 否 --> K[增加等待数与 job_pending]
 K --> K1[释放锁 等待运行完成或取消]
 K1 --> L[重新获取 gate 锁检查状态]
 L -- 取消 --> M[减少等待数与 job_pending 记录 wait canceled 释放锁 返回取消]
 L -- 仍有运行 --> K1
 L -- 可执行 --> N[减少等待数与 job_pending 记录 wait admitted 增加运行数 释放锁]
 E & N --> O[锁外执行 Task 和业务中间件]
 O --> P[defer 获取 gate 锁 减少运行数 唤醒等待 释放锁]
 P --> T([返回结果])
 R & M & J & S --> Z
```

通过 `bootstrap.NewJobBootstrap` 登记的 Job 等待 [App 就绪](../app/README.md#就绪状态与退出期限) 后才启动。等待期间收到停止请求或 Context 取消时，直接返回取消错误。直接使用 `Manager` 时由调用方决定启动时机。

`NewManager` 在全部任务和配置名称校验成功后，按声明顺序逐条记录 `INFO event=job.registered`，包含任务名、kind、schedule、`registration.caller` 与 enabled；Once/Daemon 的 schedule 分别为 `once`/`daemon`。这些字段是构造时解析的快照，禁用任务也会记录。`Spec.RegisterCron/RegisterOnce/RegisterDaemon` 只收集声明，不在调用当下打印；构造失败不输出成功登记日志，Start 不重复输出。构造后、Start 前的配置变化仍可能改变实际启动规则；Start 重读配置或建立订阅失败直接返回错误。有效规则变化记录 `job.config.applied`，运行期订阅回调收到无效更新时记录 `job.config.rejected` 并保留旧规则。

Cron 调度器启动并将首批规则提交到底层调度器后，记录 `INFO event=job.cron.started`（`cron scheduler started`），禁用任务不安装调度条目。该事件不保证所有首次触发时间已经计算完成，不表示任务已经执行或成功，也不覆盖 Once/Daemon 的业务初始化；不额外提供 `job.ready` 事件。停止阶段分别记录 `INFO event=job.cron.stopping` 和 `INFO event=job.cron.stopped`，调度计算使用 `DEBUG event=job.scheduled`。Cron 调度器内部的 `wake`、`run`、`schedule`、`start`、`stop` 事件不再重复输出。

### ExitWhenDone

一次性任务可在业务 Boot 中独立关闭服务注册；前置条件是已由 Wire 注入共享的 `*bootstrap.Spec`。
任务完成退出与注册开关互不隐含，注册中心 provider 仍会构造并校验配置，见 [App 开关说明](../app/README.md#独立关闭服务注册)。

```go
spec.DisableServiceRegistration()
spec.Job().RegisterOnce("finish", job.TaskFunc(func(ctx context.Context) error {
    return nil // 替换为任务逻辑，并返回实际错误。
})).ExitWhenDone()
```

`ExitWhenDone` 要求至少注册一个 Once，且 Spec 只能包含 Once；混入 Cron 或 Daemon 会在 `NewManager` 校验时返回错误。该模式在所有 Once 任务成功完成后返回 `job.ErrCompleted`；组装层 `bootstrap.NewJobBootstrap` 的适配器将该结果转换为 `app.ErrStopRequested`，请求正常停机。任务自身的失败原样保留。直接使用 Manager 时，由调用方处理 `job.ErrCompleted`。

`ExitWhenDone` 通过同步交接确定唯一错误出口。若 `Start` 接收到聚合结果，就直接返回，既不写 `job.failed`，也不调用自定义回调。若父 Context 先取消，`Start` 及时返回取消错误。尚未交接的真实失败仍由聚合协程按[默认日志或自定义回调](#失败定位与停机)处理。

Stop 等待任务和结果聚合协程，包括上述 ErrorHandler，等待受 Stop 的 Context 限制。Stop 成功只表示这些受管执行已结束，任务失败由选中的错误出口处理，不作为 Stop 返回值再次上报。ErrorHandler 收到已取消的运行 Context，业务应响应取消并为外部通知自行设限；超时返回不能强制终止未退出的 Task 或 ErrorHandler。

```mermaid
flowchart TD
    A([声明 ExitWhenDone]) --> B{至少一个任务且全部为 Once?}
    B -- 否 --> C([NewManager 返回校验错误])
    B -- 是 --> BB[NewManager 成功 按声明顺序 INFO job.registered]
    BB --> BA[Bootstrap Runtime 等待应用 Ready]
    BA -- App stopOnce 广播停止或调用方 Context 取消 --> BW([不启动 Manager 或任务；返回取消错误])
    BA -- Ready --> D[Manager Start 并发执行 Once]
    D -- 全部完成 --> Q{同步交接是否成功?}
    Q -- Start 接收 --> E{存在任务失败?}
    E -- 是 --> F([Start 返回聚合错误，应用按失败处理])
    E -- 否 --> G[Start 返回 ErrCompleted]
    G --> H[Bootstrap 转为 ErrStopRequested]
    H --> I([应用正常停机])
    D -- Stop 或父 Context 取消 --> J[取消任务并开始收敛]
    J --> JS[父 Context 取消时 Start 及时返回；Stop 等待任务与汇总协程]
    JS --> JA[等待在途 Once 结束并汇总非取消故障]
    JA --> Q
    Q -- 运行 Context 已取消 --> R{存在真实任务失败?}
    R -- 是 --> RH[锁外同步处理剩余失败]
    RH --> RL[默认按任务记录 job.failed 或调用一次自定义回调]
    R -- 否 --> K([全部执行结束；Stop 成功])
    RL --> K
    JS -- Stop 等待超时 --> KT([Stop 返回 Context 错误；未退出执行继续收敛])
```

停止期间只忽略正常返回和纯 Context 取消错误。若任务把取消与业务失败通过 `errors.Join` 合并，业务失败仍交给原有错误处理边界，不会当作正常停止而丢弃。

```mermaid
flowchart TD
    A([任务返回]) --> B{管理器 Context 已取消?}
    B -- 否 --> C[保留任务结果]
    B -- 是 --> D{结果为空或错误树全部叶子匹配取消原因?}
    D -- 是 --> E[视为正常停止]
    D -- 否 --> C
    C --> F[由 Start 返回值或取消后的 ErrorHandler 唯一处理]
    E --> G([结束])
    F --> G
```

`bootstrap.NewJobBootstrap(application, jobs, configManager, logger, metrics, tracing, boot)` 只构造和登记有任务的 Runtime，空 Spec 不登记。Job 不依赖 app/bootstrap，不管理全局容器，也没有 Coordinator、锁租约或 Redis 适配。`manager.go` 管构造，`manager_lifecycle.go` 管启停，`config.go` 管优先级，`config_reload.go` 管订阅与更新，`concurrent_policy.go` 管持续存在的本进程执行状态。

任务和中间件通过 `job.JobNameFromContext(ctx)` 读取注册名；非任务 Context 返回空字符串。
Cron 注册执行上下文时，还通过 `log.WithKv` 追加 `job=注册名`，保留父 Context 的日志字段与取消信号。Task、业务中间件及最终 ErrorHandler 使用 `logger.WithContext(ctx)` 时会自动携带该字段；父 Context 不会被修改，后续调度变更继续复用此任务上下文。

共享 Grafana 组件面板、指标名称与采集边界见 [组件指标说明](../../observability/components.md)。

## 集群单例

多副本部署时，同一 Cron 默认在每个副本上都会执行。`WithClusterLock(locker, key, ttl)` 让共享同一 `lock.Locker`（通常是 `contrib/lock/redis`）的所有实例每次触发只执行一次：

```go
locker, err := redislock.NewDefault(redisManager) // contrib/lock/redis
spec.Job().RegisterCron("settle", "@every 1m", task,
    job.WithConcurrentPolicy(job.SkipIfRunning),
    job.WithClusterLock(locker, "orders:job:settle", 20*time.Second))
```

- 触发时先过本地并发策略，再 `TryLock`；拿到租约的实例执行，其余实例跳过本轮，记 `job_triggers_skipped_total{reason="cluster_locked"}` 和 DEBUG `job.trigger.skipped`，不计一次执行。
- 执行期间每 `ttl/3` 续租，单次续租预算为 `ttl/3`。续租失败或到期仍未确认时，立即以 `job cluster lock lost` 取消任务 Context，记录 WARN `job.cluster_lock.lost`，本轮结果带该错误交给 `WithErrorHandler`。任务必须响应 Context 取消。
- 任务结束时取消续租，只等待续租调度退出。已发出的请求仍可能在后端生效，迟到的响应不会改变任务结果。每个注册任务最多一个在途续租，后续轮次等待上次请求完成的时间计入本次续租预算。
- [Redis 锁](../../contrib/lock/redis/README.md)请保留有限的读写超时。自定义 `Lease.Refresh` 需要响应取消或限制 I/O 时间，否则一个未返回的调用会一直占用该任务的续租名额。
- 执行结束后**不主动释放**：租约保留到 TTL 自然过期，吸收副本间的时钟偏差，防止另一实例在同一触发点稍晚再执行一次。因此 `ttl` 应大于副本间可能的时钟偏差、小于调度间隔，且不小于 1s；执行时长超过调度间隔时，下一轮会在租约续期期间被跳过。
- `key` 为空时使用 `job:<任务名>`；多个应用共享同一 Redis 时应带上应用名，避免同名任务互相阻塞。
- 取锁出错（如 Redis 不可用）时本轮不执行并返回错误，宁可漏跑一轮也不在无锁状态下多实例执行；需要“至少执行一次”的任务应自行设计补偿。
- 锁只保证互斥执行，不保证恰好一次：持有者在续租失败前已执行的外部副作用不会回滚，业务仍需幂等。

## 集成测试与边界用法

参见[核心组件集成用例](../../test/README.md#扩展模块与常见边界)。根目录 `make test-components` 运行自包含组合；`make test-components-external` 创建隔离 Docker 服务，验证真实 Kafka、Redis 和锁等功能。具体场景、所有权及适用边界见用例说明。

## 失败定位与停机

Cron、Once 和 Daemon 共用默认失败日志 `ERROR event=job.failed`，`job` 为注册名。启用任务追踪时，默认日志关联本次执行的 trace ID 和 span ID。此时执行 span 已结束。未进入追踪中间件或关闭任务追踪时不会额外生成执行 ID。Cron 的自定义回调也保留本次执行的 ID。

- Once 等所有任务结束后，为每个失败任务分别记录一条日志，每条只使用该任务的错误链和追踪信息。自定义回调仍只收到一次 `name="once"` 和包含各任务名的聚合错误。使用 [ExitWhenDone](#exitwhendone) 时，优先由 `Start` 返回聚合结果。
- Daemon 非正常退出时，先记录失败或调用自定义回调，再向 `Start` 报告错误并触发停机。若未取消就返回 nil，默认日志标记 `error=unexpected_exit`。此时任务本身已成功返回，执行日志、span 和指标仍按 `success` 统计。

除上述意外退出外，默认失败日志的 `error` 取值为 `execution_error`、`timeout`、`lock_lost` 或 `panic`。处理器应在首次取得内部错误时调用 [errors.WithStack](../errors/README.md)，上层用 `%w` 或 `WithCause` 保留错误链。需要业务上下文时，仅通过 `WithLogFields` 指定安全摘要。

```go
if err := repo.Save(ctx, item); err != nil {
    return errors.New(500, "SAVE_FAILED", "save failed").
        WithCause(errors.WithStack(err)).
        WithLogFields("stage", "persist")
}
```

这里的 `errors` 指 Foundation 的 `pkg/errors`。本地失败日志会记录 `code`、`error_reason`、`error.stage`、底层类型、`error.source` 和已捕获的 `stack`。普通错误没有业务栈时无法事后还原。panic 记录恢复时的代码帧。默认失败日志和 Job span 不展开业务错误原文、panic 值或请求数据。`Start` 返回值和自定义 ErrorHandler 仍保留实际错误，调用方需自行控制日志内容。

执行日志的 `result`、span 属性 `job.result`、次数与耗时的 `status` 使用一致分类。返回 nil 为 `success`。运行上下文被取消且返回的错误仅来自这次取消时为 `stopped`，没有失败回调或异常事件，span 状态为 Unset。任务自身超时、执行期间丢锁、取消同时返回业务失败以及 panic 均为 `failure`。告警请明确匹配 `status="failure"`。

高频成功默认通过指标统计，按需开启模块 Debug 查看逐次执行。任务中间件在每次实际执行前记录 `DEBUG event=job.execution.started`，并在退出时始终记录一次 `DEBUG event=job.execution.finished`，携带 `result=success|failure|stopped` 和 `duration`。由 `Start` 接收的 Once 失败以及自定义 `WithErrorHandler` 接收的失败，由业务负责记录。

```mermaid
flowchart TD
 A([执行任务]) --> B[DEBUG job.execution.started]
 B --> C{执行结果}
 C -- 成功 --> D[DEBUG job.execution.finished result=success duration]
 C -- 正常取消 --> E[DEBUG job.execution.finished result=stopped duration]
 C -- 错误或 panic --> I[DEBUG job.execution.finished result=failure duration]
 I --> F{Once 结果已交给 Start?}
 F -- 是 --> H([结束])
 F -- 否 --> G[默认按任务记录 job.failed 或调用自定义回调]
 D --> J{Daemon 未取消就退出?}
 J -- 是 --> G
 J -- 否 --> H
 E --> H
 G --> H
```

## 中间件执行顺序

全局关闭 tracing（`tracing.disable`）时任务仍为每次执行生成独立的 `trace.id`（不采样、不导出），任务日志与它发起的下游调用可按 `trace.id` 关联；任务自身关闭 tracing 时不生成。

Cron 的进入顺序为：recovery → 并发控制 → tracing → metrics → logging → 按注册顺序的业务中间件 → Task；返回及 defer 按相反顺序执行。Once、Daemon 使用同一顺序，但没有并发控制。关闭观测只移除对应观测层，recovery 始终位于整个执行链最外层，且只组装一次。

观测层进入时将结果初始化为 panic 失败标记，只有下层正常返回才用返回值覆盖。因此 panic 展开期间不会按 nil error 记录成功，运行指标会归还、span 会以失败状态结束。最外层 recovery 统一将 panic 转为携带原始内容与堆栈的错误，交给既有结果处理边界。业务 panic 的 trace 使用固定的 `panic` 分类。默认失败日志仅提取恢复栈等诊断信息，原始错误仍可由自定义回调或 `Start` 返回值取得。

观测实现自身 panic 时只能保证返回错误，不能保证该实现已中断的指标或 span 完整。构造中间件时、最终 ErrorHandler 内及 Task 自建 goroutine 中的 panic 不在这条执行链的保护范围内。

```mermaid
flowchart LR
 C([Cron 注册]) --> K[派生执行 Context 追加日志 KV job=注册名]
 K --> A([任务触发])
 A --> R[最外层 recovery]
 R --> G[并发控制 仅 Cron]
 G -- 跳过或取消 --> R
 G -- 获得执行名额 --> T[tracing 初始化失败标记]
 T --> M[metrics 初始化失败标记]
 M --> L[logging 初始化失败标记]
 L --> B[业务中间件 按注册顺序]
 B --> J[Task]
 J -- 正常返回覆盖标记 或 panic 保留标记 --> L
 L -- defer 始终记录 job.execution.finished 结果与耗时 --> M
 M -- defer 记录结果和耗时 归还运行指标 --> T
 T -- defer 设置 span 状态并结束 --> G
 G -- defer 归还执行名额 --> R
 R -- 正常结果或 panic 转为含堆栈错误 --> E[统一结果处理 错误交给最终 ErrorHandler]
 E --> Z([结束])
```
