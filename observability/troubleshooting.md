# 应用与监控排障

先记录数据源、namespace、app、node、pod、container、视图和发生时间；共享资源另记 env/cluster、逻辑队列或 Kafka 集群/消费组/Topic。按同一时间窗口比较 Dashboard 与日志。告警规则是 [alerts.yaml](prometheus/alerts.yaml)，指标边界见 [面板说明](dashboards.md)。

## 本地启动失败

仓库根目录执行：

```sh
docker compose -f test/observability/compose.yaml ps
docker compose -f test/observability/compose.yaml logs --tail=100 app prometheus grafana
```

应用启动日志检查配置路径、端口占用和具体构造错误；本例没有外部数据库或追踪依赖。构建失败先确认网络和 Go 依赖下载，不修改 go.sum 绕过失败。Grafana 的 datasource/provisioning 错误检查只读挂载路径与 JSON；Prometheus 规则错误先运行 `make test-observability`。

## 面板没有数据或变量为空

1. 在 Prometheus Targets 检查目标是否存在、健康和最后错误，确认数据源指向正确环境。
2. 查询 kube_pod_info、container_cpu_usage_seconds_total、node_uname_info，检查标准 namespace/pod/container 和节点名；应用指标另需真实 app 与 pod_name（使用 pod 时在“应用 Pod 标签”选择 pod）。面板不使用 target_info 发现对象。Job 任务名依赖默认 honor_labels=false 下的 exported_job。
3. 清除旧的级联筛选。切换 env/app 后旧 pod/instance 可能已不属于当前集合；切回 All 或重新选择。
4. 请求 `/hello` 后等待两次抓取；没有请求时，方法计数器可能尚未产生序列，不能据此判断采集失败。
5. 检查实际 `/metrics` 的名称；查询必须是 server_requests_seconds_bucket，不能写成重复的 bucket_bucket。原生 HandleFunc 不自动进入方法中间件。
6. 若是 Kubernetes，检查 ServiceMonitor/Prometheus 两层 namespace 与 label selector；应用就绪并不证明 ServiceMonitor 已被选中。

本地验证命令：

```sh
curl --fail http://127.0.0.1:19001/metrics
curl --fail --get http://127.0.0.1:19090/api/v1/query \
  --data-urlencode 'query=up'
```

不要通过 `or vector(0)` 全面填零掩盖缺失数据。服务总览的“抓取目标缺少 Pod 关联”表保留无法关联的目标，不受节点筛选；可用于区分标签/元数据缺失与真正无流量。容器与节点页包含 ACK 资源；健康探测使用 [健康探测](grafana/dashboards/foundation-shared.json)，Queue 库存与 Kafka Lag 使用 [队列与 Kafka 详情](grafana/dashboards/foundation-messaging.json)；数据库与 Redis 服务端指标未接入时，中间件详情与平台总览对应区块显示“未接入”。节点图为空时检查 node_uname_info 的 node/nodename 是否匹配 kube_node_info.node；多集群同名对象须隔离数据源。

## FoundationTargetDown

该告警只说明已发现目标的 `/metrics` 连续 2m 抓取失败。先看 Targets 最后错误：连接拒绝检查进程和端口；超时检查网络与目标负载；HTTP 错误检查路径、代理和认证。随后独立检查 `/readyz` 和业务请求。

K8s 使用 `kubectl -n <namespace> get pods -o wide`、`describe pod <pod>` 和 `logs <pod> -c api --since=10m`。命令中的 namespace/pod 替换为告警真实值；对重启实例增加 `--previous`。不要把 HTTP 健康端点访问成功视为全部业务依赖健康。

若整个目标消失，up 序列会消失而非始终保持 0。转查 Deployment 期望/可用副本、采集选择器、发布过程，以及已有平台缺失目标告警。

## FoundationAppNotReady

`app_ready` 与 HTTP `/readyz`、gRPC 健康检查读取同一应用就绪状态，因此对没有 HTTP 探针的队列消费者、gRPC 服务和自定义常驻进程同样有效。值为 0 说明实例尚未完成启动后钩子、已经进入停机，或启动失败后仍在退出。先按 pod 查看 `app.ready`、`app.stopping`、`app.stopped` 日志：长时间没有 `app.ready` 时检查启动钩子与依赖连接；有 `app.stopping` 但没有 `app.stopped` 时检查哪个 Runtime 不响应 Stop。`/readyz` 返回 503 而 `app_ready=1` 时（`server_readiness_status=0`，平台总览计为未就绪），是 readiness 依赖检查失败，查看 `server.readiness.changed` 的 check 与 reason。FoundationAppUnavailable 表示全部实例未就绪，可在 Alertmanager 中用它抑制同 app 的 FoundationAppNotReady。

## FoundationHighServerErrorRate

先确认流量和 5xx 是否集中在某个 operation/Pod。按 App 和实例对照最近发布、配置和外部依赖错误。通过相同时间窗口、应用日志中的 trace ID 查询已接入的链路后端。模板禁用 trace 导出，因此本地演示没有可查询的链路存储。

检查 4xx/5xx 分类是否符合业务错误映射。请求级重试可能重复副作用；涉及订单、支付或消息消费时先确认幂等和事务边界，不直接批量重放或扩大重试次数。回滚或扩容由业务发布流程执行。

## FoundationSLOBurnRate

FoundationSLOBurnRateCritical / FoundationSLOBurnRateWarning 表示 5xx 正在消耗可用性错误预算，口径见 [可用性 SLO 消耗率告警](alerts.md#可用性-slo-消耗率告警)。先用 `app:server_error_ratio:rate5m` 与 `rate1h` 判断是突发还是持续：短窗口高、长窗口低是刚开始的故障，按 FoundationHighServerErrorRate 的步骤定位 operation、Pod 与依赖；长窗口持续偏高而短窗口不高，多为少量接口长期报错，按 operation 排查错误分布。处理后确认短窗口比例回落，告警会在数分钟内解除。预算耗尽前评估是否暂停发布；只有确认 SLO 目标不合理时才调整 `foundation:slo_error_budget:ratio`，不要用改阈值代替修复。

## FoundationLatencySLOBurnRate

慢请求（默认 >1s）正在消耗延迟错误预算，口径见 [可用性 SLO 消耗率告警](alerts.md#可用性-slo-消耗率告警) 中的延迟 SLO。先用 `app:server_slow_ratio:rate5m` 与 `rate1h` 区分突发与持续，再按 FoundationHighLatency 的步骤按 operation、Pod 与依赖定位。阈值不合适时调整规则中的 `le`（必须是已有桶边界），不要用调大阈值代替排查。

## FoundationDownstreamHighErrorRate

FoundationDownstreamHighErrorRate / FoundationDownstreamHighLatency 指向某个调用方对某个下游（`downstream` 由 client operation 推导，gRPC 取服务名）的 5xx 或 P99 异常。到[网关详情](dashboards.md)按下游查看错误与非 2xx 原因，确认是下游自身故障（下游的 HighServerErrorRate、AppNotReady 同时触发）还是调用方连接池、熔断或重试配置导致；告警按逻辑调用（重试后）统计，重试兜住的瞬时失败不会触发；面板上“尝试 5xx”明显高于“调用 5xx（重试后）”说明下游在抖动但重试仍能兜住。客户端重试只对幂等调用开启，见 [pkg/client 失败重试](../pkg/client/README.md#失败重试)。

## FoundationPanicRecovered

按 event 与告警时间窗口查 ERROR 日志。`queue.task.panic.recovered` 记录 `error=panic`、`error.source` 和单行代码栈 `stack`。日志不包含 panic 值，追踪只记录受控分类。用 `task.id` 查询任务。如果 Store 支持错误持久化并且写回成功，`LastError` 保留最近一次失败原文，最多 4096 字节，后续失败可能覆盖。未持久化时无法从执行日志还原原文。最终失败成功归档后，已配置的 `OnFailed` 回调也能读取本次原文。

其他常见 `event` 为 `server.request.panic.recovered`（HTTP/gRPC 请求）、`server.websocket.panic.recovered`、`app.runtime.panicked`（Runtime，应用随之统一停机）或 `config.observer.panicked`（配置订阅回调）。按各事件提供的字段排查，请求 panic 的 ERROR 日志包含 `panic_type` 和 `stack`。请求级 panic 已被转为错误返回，但说明代码存在空指针、越界等缺陷，应修复而非忽略。告警在事件后 5m 自动解除。

## FoundationConfigRejected

配置或策略热更新被拒绝，应用继续使用旧配置：`event` 指出被拒绝的组件（如 `client.config.rejected`、`database.config.rejected`、`server.middleware.rejected`、`job.config.rejected`、`log.policy.rejected`、`config.snapshot.rejected`）。查同名 WARN 日志中的 `error`，修正配置中心的值后重新下发；数据库只有连接池参数支持热更新，其他字段需要重启。告警在 15m 内无新拒绝后解除。

## FoundationHighLatency

先按 operation、Pod 拆分观察，并同时查看请求速率、进程 CPU/RSS、Goroutine 及所在机器。若同 Node 多个 App 同时变慢，检查机器资源竞争；若只有特定接口变慢，检查外部调用耗时、连接池等待和业务热点。

P95/P99 来自有限直方图桶的插值；当前秒单位统一 View 的有限边界从0.0001s到86400s，最大桶内也不能还原每个请求耗时。结合日志与链路诊断，稀疏样本的分位数可能不稳定；必要时按业务 SLO 调整上报桶，而非只修改图表阈值。

## 配置热更新排查

配置源与格式错误由官方 Config 日志报告；组件解码和应用失败查看对应组件日志。结合配置发布记录与实际行为确认更新是否生效，不能通过已退役的配置状态指标判断。支持范围见 [配置说明](../pkg/config/README.md)。

## 机器资源告警

FoundationNodeCPUHigh / FoundationNodeMemoryHigh / FoundationNodeDiskLow 都是整机告警。

- CPU：检查是否所有核心繁忙、其他进程争抢、容器节流或节点调度倾斜。进程 CPU 核数与整机百分比不是同一量纲。
- 内存：比较机器 MemAvailable 和应用 RSS，结合 OOM/重启事件。不要将 Go heap 与 RSS 的差值直接判为泄漏。
- 磁盘：模板只覆盖根分区，检查真实挂载点、日志与存储保留策略。不得未经确认删除业务数据、清空卷或关闭保留保护。

node-exporter 不可达另由已有平台 exporter 告警负责；本规则不能用缺失机器数据证明资源正常。

## 告警触发但没有通知

先在 Prometheus Alerts 查看 pending/firing；pending 尚未满足 for。Firing 后检查是否配置 Alertmanager、目标是否可达、路由匹配、静默与抑制状态、通知渠道失败日志。本地 Compose 没有 Alertmanager，所以不会发消息。通过已授权的测试通知验证渠道，不能将规则测试通过称为通知投递成功。

```mermaid
flowchart TD
    A([收到告警或发现面板异常]) --> B[固定时间窗与应用实例机器标签]
    B --> C{Prometheus 有目标和样本?}
    C -- 否 --> D[检查配置发现网络和采集错误]
    D --> E([修正采集后复查 不把无数据当正常])
    C -- 是 --> F{应用问题还是机器问题?}
    F -- 应用 --> G[按 operation Pod 拆分 检查请求与资源]
    G --> H[对照应用日志 配置发布 外部调用及已启用链路]
    F -- 机器 --> I[检查 node-exporter 资源与同节点其他进程]
    H --> J{原因已定位?}
    I --> J
    J -- 否 --> K[补充必要证据 不盲目重试或删除数据]
    K --> B
    J -- 是 --> L[按业务发布流程修复或回滚]
    L --> M[核对指标 日志就绪和实际业务结果]
    M --> N{恢复且无重复副作用?}
    N -- 否 --> B
    N -- 是 --> O([关闭事件并记录根因])
```

## 关联客户端调用与队列任务

- 客户端重试时，先按 `trace.id` 和 `operation` 查找 `client.request.completed`，再用客户端 `span.id` 区分同一 trace 内的多次调用。用 `attempt` 查看各次尝试，用带 `attempts` 和 `result` 的最后一条查看整次调用。例如先出现 `code=503`，最后出现 `result=success`，表示客户端重试后成功。
- 生产排查下游错误时，从 `client.request.completed` 复制 `trace.id`，在源服务找同一 trace 的 `server.request.failed`。本地 4xx 拒绝带原因时查看 WARN 的 `reason` 和 `cause_type`。5xx 故障查看 ERROR 的 `error.detail`。仅统计服务端故障的告警应限定级别或状态码。
- Queue 存储告警出现时，找到 `queue.storage.retrying`。写回失败携带 `operation`、`task.id` 和任务 trace。按任务 ID 或 trace 关联 `queue.task.execution.finished`，再确认是确认任务（`ack`）、释放任务（`release`）还是归档失败任务（`fail`）出错。

## 组件告警

先按 env/cluster/namespace/app 确认目标，再切到 instance 或 pod；组件变量只筛选相应分区。若整个分区 No data，检查组件是否确实被构造、观测开关、是否注入 HTTP 暴露使用的同一 Provider，以及是否已有实际操作和至少两次抓取。最小 HTTP 示例未构造这些组件，不会自动产生它们的指标。

| 现象 / 告警 | 排查与处置 |
| --- | --- |
| FoundationKafkaRuntimeFailure | 查看运行时错误与 Topic/消费者配置、Broker 网络及认证；区分 handler 错误、重试和死信投递失败；需要 lag 时检查独立采集器 |
| FoundationQueueRuntimeFailure | Worker 遇到存储故障会退避重试而不退出，持续触发说明存储一直不可用：按 `queue.storage.retrying` 日志的 error 查看 Worker 与底层 Store 错误、网络及权限，恢复后有 `queue.storage.recovered`；按队列/Worker 查看最终结果和失败任务归档；业务重放前先核对幂等约束 |
| FoundationJobFailure | 任务名为 job_name（v2.10.1 及以前的应用由规则从 exported_job 补齐）；结合任务日志和 Trace 检查最终错误。没有 job_running 不代表调度一定健康，同时查看 job_triggers_skipped_total、job_pending 和 job_wait_duration_seconds |
| FoundationLockRenewalFailure | 该规则只观察业务显式调用 `Lease.Refresh` 的结果，Foundation 没有自动续租协调器。not_held 说明已经失去租约；确认业务已停止受保护操作。error/timeout 时检查 Redis、上下文期限、任务耗时与 TTL；不应假设锁仍有效后继续写入 |
| FoundationRedisPoolTimeout | 同时看使用中连接、池等待、命令耗时、连接数和并发量；先检查慢命令/阻塞调用与资源释放，再评估连接池参数；不要将池 misses 当缓存未命中 |
| FoundationDatabasePoolSaturated | 按 instance/db_name 看使用中连接、等待次数与等待时间，核对未关闭 rows、长事务、慢 SQL；无限上限没有利用率告警，不代表容量无风险 |
| Redis 非成功比例高 | status=error 包含 key 不存在，先区分业务 miss、取消、超时和真实错误；该图不能直接作为可用性 SLO |
| Lock 持有时间无数据 | 必须使用 WithMetrics 且成功 Unlock 才有样本；过期或进程退出不会补发，不用该图证明没有锁泄漏 |

```mermaid
flowchart TD
    A([组件告警或无数据]) --> B{Targets 抓取成功?}
    B -- 否 --> C([按采集失败流程检查网络与管理端口])
    B -- 是 --> D{组件启用 同一 Provider 且有样本?}
    D -- 否 --> E([检查组装 开关和实际调用])
    D -- 是 --> F[按实例和组件身份关联错误日志与 Trace]
    F --> G{续租失去所有权?}
    G -- 是 --> H[确认业务停止受保护操作 避免并发写入]
    G -- 否 --> I[区分依赖故障 池等待 业务失败和普通竞争]
    H --> J[处理已确认原因]
    I --> J
    J --> K{新操作及指标恢复正常?}
    K -- 否 --> F
    K -- 是 --> L([记录原因与恢复验证 不以窗口到期代替验证])
```

## FoundationJobFailed

告警来自 kube-state-metrics 的 K8s Job 状态，是一次性脚本与 CronJob 成功/失败的权威来源。`owner_name` 为所属 CronJob（独立 Job 为 `<none>`），`app` 来自 Job 的 `app.kubernetes.io/name` 标签，为空时说明 kube-state-metrics 未放开该标签或 Job 未打标签，见 [告警说明](alerts.md#一次性脚本与-cronjob-告警)。

```sh
kubectl -n <namespace> describe job <job_name>
kubectl -n <namespace> logs job/<job_name> --all-containers --since=24h
kubectl -n <namespace> get pods -l job-name=<job_name> -o wide
```

先看 Job 条件：`BackoffLimitExceeded` 表示容器多次非零退出，查日志中的 `app.stopped result=failed` 与其 `error`；`DeadlineExceeded` 表示超过 `activeDeadlineSeconds`，按 FoundationJobRunningTooLong 排查；Pod 处于 `OOMKilled`、`Evicted` 或镜像拉取失败时与业务代码无关。重跑前确认脚本幂等：`kubectl -n <namespace> create job --from=cronjob/<owner_name> <新名称>` 只为 CronJob 补跑一次。CronJob 之后成功运行会自动恢复告警；独立 Job 处理完成后删除失败 Job 才会恢复，删除前保留所需日志。

## FoundationCronJobMissedSchedule

预定调度时间已过去 10 分钟仍未刷新，说明控制器没有按时创建 Job。依次检查：`kubectl -n <namespace> describe cronjob <cronjob>` 的事件（`startingDeadlineSeconds` 过小会错过调度，错过超过 100 次后控制器停止补跑）；`concurrencyPolicy: Forbid` 时上一轮仍在运行会跳过本轮，同时应看到 FoundationJobRunningTooLong；时区（`spec.timeZone`）与 schedule 是否符合预期；namespace 的 ResourceQuota 或准入策略是否拒绝创建 Job。暂停（`suspend: true`）的 CronJob 不参与该告警。

## FoundationCronJobNoRecentSuccess

最近一次成功距今超过 26h（每日任务基线）。先确认阈值是否匹配实际调度周期，非每日任务按 [告警说明](alerts.md#一次性脚本与-cronjob-告警) 调整；再看期间是否有 FoundationJobFailed 或 MissedSchedule：失败按 Job 失败处理，没有新 Job 按错过调度处理。长期停用的 CronJob 应设置 `suspend: true`，而不是静默该告警。

## FoundationJobRunningTooLong

Job 仍有 active Pod 且已运行超过 1h。查看 Pod 日志最近的 `job.*` 事件确认进度，`app.stopping` 后迟迟没有 `app.stopped` 说明有 Runtime 不响应停止；检查外部依赖超时、锁等待与数据量变化。确认卡死后删除 Pod 由 Job 按 `backoffLimit` 重试，或删除 Job 终止本次运行；涉及写入的脚本先确认可安全中断。长期任务应设置 `activeDeadlineSeconds`，并按真实耗时调整告警阈值。

```mermaid
flowchart TD
    A([Job/CronJob 告警]) --> B{告警类型}
    B -- JobFailed --> C[describe job 查看失败条件]
    C --> D{BackoffLimitExceeded?}
    D -- 是 --> E[日志 app.stopped result=failed 的 error]
    D -- 否 --> F{DeadlineExceeded?}
    F -- 是 --> G[按运行过久排查]
    F -- 否 --> H[OOMKilled 驱逐 镜像拉取等平台原因]
    B -- RunningTooLong --> G
    G --> I{日志仍有 job 进度?}
    I -- 是 --> J[调整阈值或 activeDeadlineSeconds]
    I -- 否 --> K[确认可安全中断后删除 Pod 或 Job]
    B -- MissedSchedule --> L[describe cronjob 事件 startingDeadlineSeconds 并发策略 配额]
    B -- NoRecentSuccess --> M{期间有失败或错过调度?}
    M -- 失败 --> C
    M -- 错过调度 --> L
    M -- 都没有 --> N[核对阈值与调度周期]
    E & H & J & K & L & N --> O([修复后确认下一次运行成功 告警自动恢复])
```

## 健康探测与配置状态

健康探测页展示真实 HTTP 探测，需另行接入 blackbox 并对齐标签；未接入时显示缺失。`probe_success=0` 时按probe标签检查readyz或healthz，查看probe_http_status_code、probe_duration_seconds及blackbox日志；readyz依赖检查失败可能只影响就绪，不影响healthz。`up{foundation_probe="true"}=0` 表示无法取得探测结果，先检查blackbox、模块配置与网络，不把它解释成服务返回503。消失的目标可能不再有up序列，还需部署平台的副本与目标存在性告警。

当前没有可用的 Config watcher、版本或最近成功指标；配置状态按应用配置日志、发布记录及组件实际行为排查，不通过不存在的指标推断多 Pod 配置一致性。

## 积压与传输指标

Queue统计失败先查看统计错误、数据库查询超时或Redis的context_timeout_enabled。Redis年龄known=0且数量>1000是有界采样限制，不能解释为0等待；按任务规模使用数据库聚合或后续设计独立有索引的统计采集。不能通过缩短Prometheus抓取间隔解决重查询，统计源应单独限流、调整抓取频率或由一个采集实例负责。

Kafka Lag先确认kafka_cluster、consumergroup、topic、partition，比较Kafka已提交位点；不要只看业务pod吞吐。HA exporter重复序列不相加，未知负值不当作零；认证、广播地址、过滤或没有提交位点都可能导致无数据。共享集群不会随App/Pod筛选变化，属于明确的图表边界。

OSS请求成功只代表请求阶段；Get完整流应查看streams结果，closed_early说明未读取到EOF便关闭，read_error/close_error分别排查读流与释放错误。未Close没有完成样本；Reader字节包括预读与重放，不能当网络计费。缓存命中率不包含读取错误，请同时看error与回源结果，避免高命中率掩盖访问失败。
