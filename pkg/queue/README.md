# Queue

业务入口见[类型化接入](typed.md)：`NewQueue(definition, store, observability)` 返回投递入口 `Queue[T]`；`q.Worker(handle, config)` 返回独立消费运行时 `Worker[T]`。纯发布进程只创建 Queue。业务定义消息和处理逻辑，驱动、Wire 与运行时登记位于应用组装层。

`NewObservability` 复用应用已有 Logger、Tracing、Metrics，直接注入 Queue；默认 Bootstrap provider set 包含此入口。Queue 和 Worker 派生 `module=queue` 的日志。

本包实现持久化任务、延迟、租约与重试。业务选择 [Redis Store](../../contrib/queue/redis/README.md) 或 [Database Repo](../../contrib/queue/database/README.md)。Kafka 位于独立的 [pkg/kafka](../kafka/README.md)，不作为任务 Store；`pkg/job` 的调度也不替代持久化队列。

## 文件组织

实现按职责归并为以下八个文件；每个实现最多对应一个同名测试文件，不按单个类型拆文件。

| 文件 | 职责 |
| --- | --- |
| [queue.go](queue.go) | Definition、Codec、Queue 构造与 Post；私有投递实现、输入快照和追踪传播 |
| [worker.go](worker.go) | WorkerConfig 默认值及校验、Worker 构造、Start/Stop、领取循环 |
| [worker_handler.go](worker_handler.go) | Execution、处理器与中间件契约、Queue.Worker 适配及错误分类钩子 |
| [worker_execution.go](worker_execution.go) | 单次任务执行、超时与 panic、Ack/Release/Fail、归档成功后的失败通知 |
| [retry.go](retry.go) | 重试策略、退避计算和等待、Permanent 错误标记 |
| [task.go](task.go) | Task、Reservation、FailedTask、Store、Stats 与存储错误契约 |
| [operations.go](operations.go) | 可选运维查询、状态变更、有界清理，以及计数、分组、改排期和批量操作的扩展契约 |
| [operations_query.go](operations_query.go) | 运维列表的分页、筛选条件与排序 |
| [observability.go](observability.go) | 应用观测依赖及积压统计指标注册 |

`internal/telemetry` 保留独立的指标与追踪实现，`testdata/wireassembly` 保留真实 Wire 生成验证。运行流程见下方“执行、延迟与失败”；文件归属不改变调用顺序或资源所有权。

## 底层契约与所有权

- Task 只存消息契约版本标识、可序列化 Payload、Header、ID 与时间；业务依赖通过 Handler 闭包或方法注入，不序列化服务对象。MessageVersion 必须非空，须匹配 Definition 解析后的消息类型与版本（从 T 去未命名指针后的名称推导，无名称回退 Queue；Version 默认 1）。
- Queue 编码消息并复制 Header，补齐 ID、CreatedAt、AvailableAt 并传播 W3C trace context/baggage；不修改调用者对象。消息处理器收到独立解码结果，修改它不会更改待重试记录。返回的 Reservation/FailedTask 也为独立快照；Reservation 的 Task ID、Token、Attempts 应只读。
- Redis Store 用业务提供的 `KeyPrefix` 隔离，前缀原样保留且不得为空或全为空白；Database Store 由业务绑定单个队列的 Repo 隔离，可为每个队列使用不同表。任务 ID 为 1–128 字节且不能全为空白。相同 ID 的待执行、已领取、失败记录不能重复入队，返回 `ErrDuplicate`；完成删除后允许复用 ID；GORM 开启 RetainCompleted 时，完成记录也占用 ID。这不是永久业务去重。
- Post 返回实际 ID；存储提交后响应丢失时可能同时返回 ID 和错误。需要跨重试识别同一任务时，业务应在投递前设置稳定 ID。调用成功表示后端已接受，耐久性仍依赖 Redis AOF/RDB/复制或数据库刷盘配置。
- Store 借用 Redis Manager 或业务 Repo，无独立 cleanup。先停止 Worker 并等待 Handler 退出，再由原拥有者释放连接。Queue、Worker 均不关闭 Store 连接；没有全局 Registry、隐式启动或顶层 queue 配置。

## 构造与投递

完整可编译的组装示例见[类型化接入](typed.md#应用入口一次接入)，两种驱动都显式注入 Store。`PostWith` 支持稳定 ID 和延迟时间，消息类型与编码格式由 Definition 统一确定。

仅 Worker 登记为 Runtime；先停止运行时，再清理借用连接和观测依赖。Task 仅用于驱动适配，dispatcher 为包内实现。

## 执行、延迟与失败

`AvailableAt` 为零表示立即可领取，非零表示最早可领取时间；Redis 的调度索引和租约截止按毫秒向上取整，领取时当前时间向下取整，避免提前执行。Database Repo 接收 time.Time，并自行按存储精度向上取整截止时间，不能提前执行或回收。运行节点必须保持时钟同步。到期不保证准点：轮询、队列积压、存储延迟和 Handler 并发容量都会增加等待；不提供严格 FIFO、任务优先级或精确计时器保证。

Worker 每次从 Store 原子领取一个任务并持久增加 Attempts，再在存储原子操作之外执行 Handler。失败后把下次可执行时间写回 Store 并释放当前 Worker，不在 Handler 循环内等待退避。不同实例重启后继续使用持久化次数；Worker 配置应在同一队列各实例保持一致。

| 配置 | 零值/省略默认 | 约束 |
| --- | --- | --- |
| Name | Definition.Queue | 观测名称，不用于选择 Redis KeyPrefix、Repo 或数据库表 |
| Concurrency | 1 | 1–1024；Handler 可能被并发调用 |
| PollInterval | 200ms | 必须为正；空队列等待可取消 |
| Timeout | 30s | 从领取请求开始计算，包含领取耗时，采用协作取消 |
| StorageTimeout | 5s | 每次 Reserve/Ack/Release/Fail 操作的最长等待 |
| Lease | max(60s, Timeout + StorageTimeout + 1s) | 至少 1ms，且严格大于 Timeout + StorageTimeout |
| MaxAttempts | 3 | 次数包含首次领取及执行前崩溃的领取；非零时不能同时指定 Retry |
| Retry=nil | 500ms 初始退避，30s 最大退避 | 次数使用 MaxAttempts |
| Retry 非 nil | 使用显式字段 | MaxAttempts 为 1–1000；退避不可负；两个 Backoff 均为零表示不等待 |

Retry 的第一次等待使用 MinBackoff，后续按两倍增长并受 MaxBackoff 限制；沿用已有 RetryPolicy 的显式零语义：MinBackoff 为零始终不等待，MinBackoff 非零而 MaxBackoff 为零时仅第一次使用 MinBackoff，后续不等待。重试配置在构造时固化，不热更新。

成功后按当前 Token 确认完成；默认后端删除任务，GORM 可通过 [RetainCompleted](../../contrib/queue/database/gorm/README.md#保留执行记录) 保留成功记录与状态。普通错误、panic 和执行超时进入重试；`queue.Permanent(err)` 或未匹配的消息版本进入永久失败，次数耗尽进入 `retry_exhausted`。失败持久化成功后 Worker 继续处理其他任务。`Store.Failed(ctx, limit)` 查询最多 1–1000 条独立失败快照；`Store.Retry(ctx, id, at)` 保留兼容的人工重投入口。支持运维扩展的 Store 还可通过下述 `Operations` 分页和清理；框架不提供统一管理界面或 HTTP API。

## 可选运维契约

`q.Operations()` 仅在底层 Store 支持时返回 `queue.Operations`。业务可据此开发自己的运维 API、CLI 或面板，但必须自行实现身份认证、权限、审计、限流和正文脱敏；不要把 `Payload`、`Headers`、失败原文或任务 ID 放入指标标签。`List` 只返回元数据，`Get` 才返回包含正文的独立快照；Cursor 由后端生成且不透明，调用方不得解析或跨 Store 复用。

| 操作 | 允许状态 | 结果边界 |
| --- | --- | --- |
| `List` | pending、scheduled、running、failed、completed | `limit` 为 1–1000；状态筛选可选；`Filter`、`Sort` 需后端支持；正文不返回 |
| `Get` | 任意仍存在状态 | 返回完整独立快照；不存在为 `ErrNotFound` |
| `Delete` | failed、completed | 其他状态为 `ErrStateConflict` |
| `Cancel` | pending、scheduled | running 或终态为 `ErrStateConflict` |
| `Retry` | failed | 清零尝试次数并重新排期；其他状态为 `ErrStateConflict` |
| `Cleanup` | 截止时间之前的 failed、completed | 每次最多 1000 条；返回实际删除数 |

`TaskSummary` 除状态、次数和各时间点外，还有 `UpdatedAt`（最近一次状态变化：入队、领取、释放、失败、完成、人工重试、改排期，续租不算）和 `StartedAt`（最近一次领取即开始执行的时间）；后端未记录时为零值。

### 筛选、排序与扩展运维

`TaskQuery.Filter`（`TaskFilter`）按状态、任务 ID、消息版本、失败分类、各时间列范围（左闭右开 `TimeRange`）、最少尝试次数和错误原文子串筛选，字段之间为“且”，同一字段多个值为“或”；`TaskQuery.Sort` 按创建、更新、可执行、开始执行、失败、完成或最近错误时间升序 / 降序，同值按任务 ID 同方向排列，排序列为空的任务升序在前、降序在后。零值 `Sort` 保持按存储主键升序，旧游标继续可用；其他排序的 Cursor 绑定生成它的排序方式，换排序后复用返回错误。旧字段 `TaskQuery.Statuses` 保留，与 `Filter.Statuses` 二选一。不支持某个条件或排序的后端返回 `ErrUnsupported`，不会静默忽略：Redis Store 只支持按状态筛选、默认顺序。

后端还实现 `ExtendedOperations` 时，`q.Operations()` 的返回值可断言为它：

```go
ops, ok := q.Operations()
if !ok {
    return errNoOperations
}
ext, ok := ops.(queue.ExtendedOperations)
if !ok {
    return errNoOperations // 例如 Redis Store
}
counts, err := ext.CountByStatus(ctx, queue.TaskFilter{MessageVersions: []string{"email.v1"}})
```

| 操作 | 作用 | 边界 |
| --- | --- | --- |
| `Count` / `CountByStatus` | 匹配数量；一次返回各状态数量（未出现的状态为 0） | `CountByStatus` 的筛选不能含状态 |
| `Group` | 按消息版本或失败分类分组计数，数量降序 | 至多 1–1000 组 |
| `Reschedule` / `RescheduleTasks` | 修改没有有效租约的 pending/scheduled 任务的执行时间（立即执行或延后），不改尝试次数 | 其他状态 `ErrStateConflict` |
| `RetryTasks` / `CancelTasks` / `DeleteTasks` | 按 ID 批量执行单条操作的同一规则 | 1–`MaxBulkTasks` 个 ID；`BulkResult.Items` 按请求顺序给出每个 ID 的 nil / `ErrNotFound` / `ErrStateConflict` |
| `RetryMatching` / `CancelMatching` / `DeleteMatching` | 按筛选条件批量重试 failed、取消等待中、删除终态任务 | 每次至多 `limit`（1–`MaxBulkTasks`）条，循环到 `Affected` 为 0 处理完；只返回实际变更数 |

批量操作逐条或按条件在存储层原子校验状态，不包外层事务、不长时间持有行锁；中途数据库出错时返回错误和已完成部分的结果。Database GORM Repo 实现全部扩展能力。

Redis 成功确认后立即删除，因而不会列出或清理 completed；Database GORM 只有开启 `RetainCompleted` 才存在 completed。所有变更必须由存储层原子检查状态和有效租约，进程内不另加锁；并发 Worker 已取得有效租约时不能被取消或删除。清理是调用方显式触发的有界操作，不启动后台 goroutine，也不自动按保留期运行。

```mermaid
flowchart TD
    A([业务运维入口]) --> B[认证 授权 审计与限流]
    B -- 拒绝 --> X([返回业务权限错误])
    B -- 通过 --> C{Queue 暴露 Operations?}
    C -- 否 --> Y([能力不可用])
    C -- 是 --> D{查询还是变更?}
    D -- List --> E[Store 返回元数据页和不透明 Cursor]
    D -- Get --> F[Store 返回完整独立快照]
    D -- Delete Cancel Retry Cleanup --> G[存储原子检查状态和租约]
    G -- 不允许 --> H([ErrStateConflict 或 ErrNotFound])
    G -- 允许 --> I[提交单条变更或有界清理]
    E & F & I --> J[业务层脱敏后返回正文]
    J --> K([结束])
```

多 Worker 通过 Redis Lua 或业务 Repo 的原子操作竞争领取；Token 防止旧 Worker 确认、释放或失败归档已被重新分配的任务，冲突返回 `ErrLeaseLost`，Worker 记录 WARN 并继续。Token 到期但尚未重新分配时仍可确认。Handler 执行不在 Redis Lua、领取事务或 Go 互斥锁内；Repo 的具体同步机制由业务实现；竞争可能有饥饿，不保证领取公平。

采用**允许重投、有限重试**的执行模型。存储可靠且领取正常完成时，未确认任务可重投；领取后、执行前反复崩溃也可能耗尽次数进入失败状态，不保证 Handler 至少实际执行一次或最终成功。业务成功后、确认前崩溃仍会重投，必须依靠业务幂等。超时 Context 无法强杀忽略取消的 Go Handler；它可能超过租约并与重投任务同时执行。Worker 不启动额外 Handler goroutine；默认不续租，较长任务应配置相应执行窗口与租约，或开启 `RenewLease`。

**租约续期**：`WorkerConfig.RenewLease=true` 时，Handler 执行期间每 `Lease/3` 调用一次 `LeaseRenewer.RenewLease` 把租约延长到当前时间加 `Lease`，`Timeout` 不再受 `Lease` 限制，`Lease` 须大于 3×`StorageTimeout`，零值默认 max(30s, 3×StorageTimeout+1s)。这样长任务可以用短租约，进程崩溃后任务在一个租约内即被重新领取，而不必把租约设得比最长任务还长。续租遇到存储错误记录 `WARN queue.lease.renew_failed` 并在下一周期重试；返回 `ErrLeaseLost`（租约已过期并被他人领取）时记录 `WARN queue.lease.lost` 并取消 Handler Context，随后的确认同样以租约丢失处理。要求 Store 实现 `LeaseRenewer` 且 `CanRenewLease()` 为 true，否则构造失败：Redis Store 与数据库 Store（框架 gorm Repo）均支持，自定义数据库 Repo 需实现 `database.LeaseRepo`。续租不能阻止不响应取消的 Handler 在租约丢失后继续运行，业务仍需幂等。

Start 阻塞运行且实例只能启动一次。进入消费阶段记录一次 `INFO event=queue.worker.started`，包含 queue、worker、concurrency 和 processing_enabled；运行退出时记录一次 `INFO event=queue.worker.stopped`。空队列轮询不写 Info，逐次成功由指标统计。Start 时为本 Worker 的 `queue_consumer_runtime_failures_total{queue_result="error"}`、`queue_consumer_retries_total{queue_result="scheduled"}`、`queue_consumer_failed_tasks_total{queue_result="success|error"}` 写入 0，从未发生时面板显示 0 而不是无数据，`increase(...) > 0` 告警也能看到第一次。

### Worker 停机排空

`Stop` 立即停止领取新任务，在途 Handler 的 Context 不取消、继续执行到完成并正常确认、重试或归档，确认等存储操作脱离执行 Context 的取消、各自受 `StorageTimeout` 约束。

- 有截止时间时，预留一个 `StorageTimeout` 写回任务。进入预留期仍未完成时，记录 `WARN queue.worker.drain_aborted` 并取消在途 Handler。即使它随后返回成功，也尝试立即释放任务，不退避且不退还领取次数。
- 所有循环在截止前退出时返回 nil，否则返回 Context 错误。释放失败或进程被强制终止时，未确认任务依靠租约到期恢复。
- [App 停机预算](../app/README.md#停机排空与取消边界)建议至少为 `Timeout + StorageTimeout`。默认任务超时 30s、存储超时 5s，对应至少 35s。部署终止宽限期应更长。

### 存储故障与写回

领取或确认时的存储故障（断连、存储操作超时、主从切换、损坏记录）不退出 Worker：该循环记录 `WARN queue.storage.retrying`（字段 failures、retry_after、error）并累加 `queue_consumer_runtime_failures_total`，按 500ms 起倍增、上限 30s 退避后重试，恢复后记录一次 `INFO queue.storage.recovered`；未确认的任务由租约到期重新领取，不把存储失败当作成功确认。只有 Store 返回不满足契约的领取结果（实现缺陷）时，Worker 记录 `ERROR queue.storage.failed` 并退出，交由应用统一停机。持续的存储故障由 FoundationQueueRuntimeFailure 告警暴露。损坏记录的隔离与修复方式见对应 Store 文档。

任务头包含有效 `traceparent` 时，任务开始、处理器上下文、重试、失败、结束和写回故障日志均带 `dispatch.trace.id`。用它回查生产者，用 `task.id` 和 `trace.id` 关联各次消费。任务头缺失或无效时，Worker 启动上下文的 Span 不参与投递关联和采样。

任务写回失败时，`queue.storage.retrying`（或仅丢失租约时的 `queue.lease.lost`）带 `task.id`、任务的 `trace.id` 和 `operation=ack|release|fail`。写回失败对应的 `queue.task.execution.finished` 记录 `result=storage_error` 和 `operation`。排空期间写回失败时，`WARN queue.storage.failed` 还会记录任务 ID、操作、trace 和存储错误，任务由租约到期恢复。领取失败仍使用 Worker 上下文。

```mermaid
flowchart TD
    A([Post]) --> B[复制校验并注入trace]
    B -- 无效 --> C([返回校验错误])
    B -- 有效 --> D[外部Store写入任务 / Database可参与业务事务]
    D -- 失败 --> E[标记 span 与投递指标 不记日志]
    E --> C
    D -- 成功 --> F([返回任务ID / 外层事务仍需提交])
    G([多个Worker并发入口]) --> GS[INFO queue.worker.started]
    GS --> H[外部Store原子领取或恢复过期租约]
    H -- 空队列 --> I{Context取消?}
    I -- 否 --> J[可取消轮询等待]
    J --> H
    I -- 是 --> Z[等待同实例的在途任务和领取循环退出]
    Z --> ZL[INFO queue.worker.stopped]
    ZE([正常停止])
    H -- 成功 --> K[原子边界结束 新token与attempts已保存]
    K --> KS[INFO queue.task.execution.started]
    KS --> L{消息版本匹配且未超次数?}
    L -- 是 --> M[原子边界外执行Handler 带超时Context]
    L -- 否 --> R[按token持久化失败]
    M -- 成功 --> N[按token确认完成 由后端删除或保留]
    M -- 可重试错误或超时 --> O[按token释放 写下次可执行时间]
    M -- 永久失败或次数耗尽 --> R
    M -- 排空超时中止 --> PR[按token立即释放 不退避]
    PR --> PS[INFO queue.task.execution.finished result=stopped duration]
    PS --> Z
    N -- 成功 --> P[INFO queue.task.execution.finished result=success duration]
    O -- 成功 --> Q[WARN Worker queue.task.retry_scheduled]
    R -- 成功 --> S[ERROR Worker queue.task.failed]
    Q --> Q1[INFO queue.task.execution.finished result=retry duration]
    S --> S1[INFO queue.task.execution.finished result=failed duration]
    P --> H
    Q1 & S1 --> H
    N & O & R -- 纯租约冲突 --> TL[INFO queue.task.execution.finished result=storage_error duration]
    TL --> T[WARN Worker queue.lease.lost]
    T --> H
    N & O & R -- 存储故障 --> U1[INFO queue.task.execution.finished result=storage_error duration]
    U1 --> U[WARN queue.storage.retrying 倍增退避 500ms-30s]
    H -- 领取故障 --> U
    U --> H
    H -- 故障后首次成功 --> UR[INFO queue.storage.recovered]
    H -- Store 返回非法领取 --> UF[ERROR Worker queue.storage.failed]
    UF --> Z
    ZL --> ZR{是否 Store 契约错误?}
    ZR -- 是 --> V([返回错误])
    ZR -- 否 --> ZE
```

### 处理器失败与停机

普通失败在重试写回成功后记录 `queue.task.retry_scheduled`，最终归档成功后记录 `queue.task.failed`。本地日志可附带 [显式诊断字段和代码栈](../errors/README.md)。结构化错误使用稳定的 `error_reason`，归档分类仍使用 `reason`。panic 的栈只在 `queue.task.panic.recovered` 出现一次。诊断字段不写入 span、指标或 `LastError`。

停机中断处理时仍立即释放任务，已领取次数不回退。纯取消在尝试次数和耗时指标中单列 `queue_result="stopped"`，不计入 `error`。若停机时处理器同时返回业务错误或发生 panic，尝试仍计为错误，日志保留 `queue.task.handler_failed` 或 panic 事件。未写入重试或归档状态时不会宣称已安排重试或归档。

执行上下文先超时再收到停机信号时，诊断记录 `timeout`。若停机取消在先，处理器另行返回的下游超时归为 `handler_error`。两种情况都按停机流程立即释放。丢失租约后处理器只返回取消时，不额外上报处理器故障。

诊断分类不参与重试和归档决策。执行超时且需要写回时，失败回调的 `Cause` 仍为 `timeout`。若处理器返回 `fmt.Errorf("publish: %w", ctx.Err())`，存储和回调中的 `LastError` 均为 `publish: context deadline exceeded`，不会重复添加超时前缀。

每个有效领取在 Handler 调度前记录 `INFO event=queue.task.execution.started`，结束时无论成功、重试、最终失败、应用停止或存储失败都记录 `INFO event=queue.task.execution.finished`，包含 `result=success|retry|failed|stopped|handler_error|timeout|panic|storage_error` 和覆盖 Handler、状态持久化及失败回调的 `duration`。日志还记录队列、Worker、任务 ID、消息版本（task.message_version）、次数、重试等待时间或受控失败分类；`reason` 保留最终处理分类，`error` 区分 `handler_missing`、`timeout`、`panic`、`attempts_exhausted`、`decode_error`、`validation_error` 和 `handler_error`。执行失败和重试日志不带 `error.detail`。Handler 错误原文和 panic 值不写入框架执行日志或异常事件。一个任务一条 trace：`trace.id` 由任务 ID 确定（UUID 形式的任务 ID 去掉连字符即 `trace.id`，其他 ID 取队列名与 ID 的摘要），首次执行与每次重试共用，以 Link 关联投递方 span，baggage 照常传播，采样沿用投递方的决定。同一请求或定时任务批量投递的任务不再共用一个 `trace.id`；一个任务的框架日志、Handler 通过 Context 输出的业务日志和下游调用都带该任务的 `trace.id`。执行 Context 另带日志字段 `queue`、`task.id`，重试的执行再带 `task.retry`（第几次重试，首次执行不带）；存在有效投递上下文时，任务执行日志和 Handler 上下文另记投递方的 `dispatch.trace.id`；开始与结束日志为 Info 级别，结束日志相当于任务的访问日志，任务量大到需要关闭时把 `queue` 模块级别调到 warn。Handler panic 另记一条 `ERROR event=queue.task.panic.recovered`（含恢复点的代码栈），不受日志级别限制并计入 `log_events_total`。指标标签使用逻辑队列和 Worker 名称，勿用任务 ID 构造这些名称。追踪异常事件使用相同的受控分类。协作停机时没有异常事件，执行上下文因续租丢失被取消时为 `canceled`。任务自身超时仍为 `timeout`，重试和归档策略不变。

**执行错误持久化**

Store 实现可选的 `ErrorRecorder` 时，Worker 使用 `ReleaseWithError` / `FailWithError`，在写入重试或归档状态时一并保存错误原文和时间（`ExecutionError`）。原文包含 Handler 包装链或 panic 值与调用栈，最多 4096 字节。下一次失败会覆盖上一次，确认成功与人工 Retry 都不会清除记录。可通过运维接口的 `TaskSummary.LastError` 或 `Store.Failed` 返回的 `FailedTask.LastError` 查看。

数据库 Store 使用框架 GORM Repo 时支持持久化，需先给表加 `last_error_message`、`last_error_at` 列。Redis Store 与未实现 `database.ErrorRepo` 的自定义 Repo 退回普通释放和归档，不保存错误原文。执行日志保留受控分类和本地诊断信息，无法还原原文。

无论 Store 是否支持错误持久化，最终失败归档成功后，已配置的 `OnFailed` 回调都能读取本次执行的 `LastError` 和 `LastErrorAt`。停机中止只释放任务，不记录执行错误，也不触发回调。

Database Store 支持与业务数据同事务投递：业务 Repo.Insert 必须复用调用方事务，Post 成功不代表事务已提交；消费只领取已提交任务。组装及 Outbox 边界见 [Database 事务投递](../../contrib/queue/database/README.md#与业务事务一起投递)。

## 验证与迁移

在仓库根目录执行 `make verify`（所有模块的 test/vet/race）与 `make lint`。Redis Lua 需要真实服务测试，隔离入口是 `make test-external`；数据库队列完整 Repo 的真实服务测试由业务提供，框架在 `pkg/database` 的 SQLite 测试中验证同事务投递的提交、回滚和可见性；队列包普通测试使用确定性存储/Repo 替身，不会自行启动服务。详细范围见 [外部服务验证](../../test/external/README.md)。旧 Redis Streams 无自动数据转换。

共享 Grafana 组件面板、指标名称与采集边界见 [组件指标说明](../../observability/components.md)。

## 持久化积压统计

`StatsProvider` 是可选只读接口，`Store` 的必需方法不变。`Stats(ctx, now)` 返回单个队列的独立快照：
ready 包括已到期任务和过期租约，scheduled 为尚未到期的未领取任务，running 为有效租约，failed 为等待人工 Retry 的任务。
四种状态互斥；ready + scheduled 是待执行积压。running 表示持有有效租约，不保证 Handler 此刻仍存活。
最老 ready 年龄按 `now - min(AvailableAt)` 计算，不是创建年龄；Release/Retry 会重置排期时间，过期租约保留原排期时间。

**Worker 自动注册**：`Worker.Start` 时为 `Definition.Queue` 调用 `RegisterStats`（使用注入的 Metrics Provider，单次采集上限 `WorkerConfig.StatsTimeout`，零值 2s），`Start` 返回时注销，业务不需要再写注册代码。
只有 Store 实现 `StatsProvider`、且实现 `StatsCapability` 时 `CanReportStats()` 为 true 才注册；数据库 Store 仅在 Repo 实现 `StatsProvider` 时为 true（框架 gorm Repo 实现了），Redis Store 总是支持。
`DisableProcessing` 时仍注册，暂停消费期间也能看到积压；`WorkerConfig.DisableStats=true` 关闭自动注册。注册失败只记录 `WARN queue.stats.register_failed`，不让 Worker 启动失败。

**显式注册**：没有 Worker 的进程（只投递）或需要独立超时时，应用完成 Store 与 Metrics Provider 构造后调用
`queue.RegisterStats("email", statsProvider, metricsProvider, time.Second)`，处理返回错误，并由组装层在关闭借用连接和 Provider 前调用返回的 `func() error` cleanup，处理注销错误。
自定义 Store/Repo 只有实现 `StatsProvider` 才能提供真实统计；数据库 Store 对不支持统计的 Repo 返回错误。

同一 Provider 与业务队列名重复注册（多个 Worker 消费同一队列、显式注册与自动注册并存）共享第一次注册的回调，每次采集只查询一次，最后一个 cleanup 调用时注销；cleanup 可重复调用。
因此同一 Provider 下同名队列必须指向同一个 Store；队列名必须固定，不能使用任务 ID。Provider 的动态类型不可比较时无法识别重复，每次注册独立的回调。

采样发生在 Metrics 采集回调中，不启动后台 goroutine；每次使用传入的正数 timeout 和采集 Context 中较早的截止时间，后端必须遵守 Context 取消。
低层返回错误，由 OTel 错误处理边界处理；本功能不额外写日志。

| 指标 | 标签 | 含义 |
| --- | --- | --- |
| `queue_tasks` | `queue_destination`, `state` | 四种状态的真实数量 |
| `queue_oldest_ready_age_seconds` | `queue_destination` | 最老 ready 当前排期等待秒数；已知为空时为 0 |
| `queue_stats_collection_success` | `queue_destination` | 本次采集成功为 1，失败为 0 |
| `queue_stats_oldest_ready_known` | `queue_destination` | 年龄可精确提供为 1，否则为 0 |

失败时省略任务数量及年龄，不输出伪零，也不沿用上次成功值。Redis ready 候选超过 1000 时仍返回精确数量，但年龄不可用，known 为 0 并省略 age；该限制不是队列年龄为零。多个应用实例采集同一持久队列会产生重复快照，监控应按队列使用 `max` 去重，不能将实例数量直接相加。

```mermaid
flowchart TD
 A([开始采集]) --> B[创建有超时的 Context]
 B --> C[只读查询数据库聚合或 Redis Lua 快照]
 C --> D{错误或超时?}
 D -- 是 --> E[success=0 known=0; 错误返回 OTel; 省略数量及年龄]
 D -- 否 --> F[success=1; 输出四种状态数量]
 F --> G{年龄已知?}
 G -- 否 --> H[known=0; 省略年龄]
 G -- 是 --> I[known=1; 输出年龄或空队列零值]
 E --> J([结束])
 H --> J
 I --> J
```

## 集成测试与边界用法

参见[核心组件集成用例](../../test/README.md#扩展模块与常见边界)。根目录 `make test-components` 运行自包含组合；`make test-components-external` 创建隔离 Docker 服务，验证真实 Kafka、Redis 和锁等功能。具体场景、所有权及适用边界见用例说明。
