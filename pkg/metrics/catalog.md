# Foundation 指标目录

按应用管理端点 `/metrics` 实际导出的 **Prometheus 指标族名** 查询。这里列出框架埋点及默认 Provider 接入的库指标。前提是组件启用了指标并使用同一个 [Provider](README.md)。未安装的组件、尚未执行的操作、未被探测的就绪状态和不支持的系统采集项都可能无样本。缺失不能直接当作零。

[应用与就绪](#应用与就绪) · [服务端](#服务端) · [客户端](#客户端) · [WebSocket](#websocket) · [任务](#任务) · [队列](#队列) · [Kafka](#kafka) · [数据库](#数据库) · [连接池](#连接池) · [Redis](#redis) · [缓存](#缓存) · [锁](#锁) · [对象存储](#对象存储) · [Go 运行时](#go-运行时) · [进程](#进程)

## 如何读取

- 每行一个指标族。标签列只列本族的维度。OpenTelemetry 导出还会带 `otel_scope_name`、`otel_scope_version`、`otel_scope_schema_url`。原生 Prometheus 采集器不自动附带这些标签。服务身份见 `target_info`。抓取端添加的 `job`、`instance`、`app`、`pod`、`cluster` 等需从实际样本确认。
- 当前 OpenTelemetry SDK 默认每个指标最多保留 2000 个标签组合，其中一个名额留给溢出序列。超限的新组合会合并到 `otel_metric_overflow="true"`，原有业务标签会丢失。按业务维度筛选时会漏掉这部分数据，排查时可单独查询溢出序列并检查标签取值是否过多。
- Counter 表示累计值，统计一段时间的变化时先对每条序列计算增量或速率，再聚合。Gauge 读取当前值，部分第三方库也用 Gauge 暴露累计统计。Histogram 导出 `_bucket`（附加 `le`）、`_sum`、`_count`，按桶计算分位数时保留 `le`。Summary 的 `quantile` 不能跨实例直接平均。分桶规则见[秒单位直方图](README.md#秒单位直方图)。
- 本目录不包含业务自行注册的指标、示例业务指标、采集端的 `up`、外部探针、Pushgateway 自身指标，以及 Redis/MySQL 服务端或 Kafka 消费组 lag 等外部 exporter 数据。推送模式的短任务要按最近一次运行解读，见 [Metrics](README.md)。
- 应用或 agent 可按二级标题读取分类，按表头读取指标名、类型、单位、标签和统计含义。构建查询前请对照实际服务的 `/metrics` 和抓取端标签。不要把连接池命中率当作业务缓存命中率，或把同一任务的尝试数和消息数相加。

### 从应用核对实际导出

抓取端点的路径和端口由 [Server 配置](../server/README.md#监控端点监听地址)决定。先触发所需请求、任务或消息。以下示例在仓库根目录运行，使用 [components 示例](../../test/components/README.md)的管理端口。

```sh
make test-metrics
sample=$(mktemp)
curl -fsS http://127.0.0.1:19011/metrics -o "$sample"
grep '^# TYPE ' "$sample"
make test-metrics METRICS_FILE="$sample"
rm "$sample"
```

不传文件时校验当前平台默认 Provider 导出的指标。传入 Prometheus 文本后，另外核对已知指标族的类型和必需标签，允许附加常量标签，跳过 `target_info` 的动态资源标签。目录外的名称会单独列出，可能来自业务注册或新增埋点。若样本完全不含已知指标则校验失败。一次采样无法证明所有条件分支都执行过。

`make test-metrics` 遇到同时带有非空 `otel_scope_name` 和 `otel_metric_overflow="true"` 的样本时，会提示指标名和溢出样本数。仅跳过这些样本的必需标签检查，仍校验指标类型和同一指标族的其他样本。

在 Go 进程内可直接调用 `provider.PrometheusGatherer().Gather()`，按返回的 `MetricFamily` 读取 `GetName()`、`GetType()` 和各样本的 `GetLabel()`。请用应用自己的 Provider。采集会执行回调，避免在每次业务请求中调用。维护时同步检查各组件的注册代码和实际导出名，尤其注意 OpenTelemetry 的点号替换、单位和计数器后缀。

## 应用与就绪

[Bootstrap](../bootstrap/infrastructure.go) 登记应用就绪与日志事件。依赖健康状态由 [Server](../server/health.go) 单独记录。两者对照可区分生命周期未就绪和依赖不可用。

| 指标族 | 类型 | 单位 | 标签 | 统计含义 |
| --- | --- | --- | --- | --- |
| `app_ready` | gauge | 布尔 | — | 应用可服务为 1，启动中、停止中或启动失败为 0 |
| `server_readiness_status` | gauge | 布尔 | — | 最近一次 HTTP 或 gRPC 就绪探测含依赖检查的结果，首次探测前缺失，停止探测后保留末值 |
| `log_events_total` | counter | 次 | event | WARN 及以上且事件名以 `.rejected`、`.panicked`、`.panic.recovered` 结尾的日志次数，按事件名统计 |
| `target_info` | gauge | 信息 | service_instance_id, service_name, service_version, telemetry_sdk_language, telemetry_sdk_name, telemetry_sdk_version | OpenTelemetry 资源信息，值为 1，列出常见标签，实际键受资源配置影响 |

## 服务端

[请求中间件](../../internal/middleware/metrics/metrics.go) 按 `kind` 区分 HTTP 和 gRPC 一元调用。HTTP 的 `code` 为状态码字符串，gRPC 为状态名（成功为 `OK`）。`reason` 表示错误原因。延迟直方图没有状态码和原因维度。

| 指标族 | 类型 | 单位 | 标签 | 统计含义 |
| --- | --- | --- | --- | --- |
| `server_requests_code_total` | counter | 次 | code, kind, operation, reason | 业务请求完成次数 |
| `server_requests_seconds` | histogram | 秒 | kind, operation | 业务请求处理耗时 |
| `server_framework_requests_code_total` | counter | 次 | code, kind, operation, reason | 由中间件识别的健康检查、反射、元数据等框架调用次数 |
| `server_framework_requests_seconds` | histogram | 秒 | kind, operation | 框架调用耗时，与业务请求分开 |

## 客户端

[Client](../client/README.md) 默认按实际请求尝试统计，Factory 启用重试后额外在重试外层记录逻辑调用。按最终结果计算业务失败率时用 calls，分析下游承压时用 requests。手工接入的 InstrumentHTTP 和 InstrumentGRPC 只记录 requests。

| 指标族 | 类型 | 单位 | 标签 | 统计含义 |
| --- | --- | --- | --- | --- |
| `client_requests_code_total` | counter | 次 | code, kind, operation, reason | 每次请求尝试的结果，含重试 |
| `client_requests_seconds` | histogram | 秒 | kind, operation | 每次请求尝试耗时 |
| `client_calls_code_total` | counter | 次 | code, kind, operation, reason | 逻辑调用完成次数，按最终结果计一次 |
| `client_calls_seconds` | histogram | 秒 | kind, operation | 逻辑调用总耗时，含重试和等待 |

## WebSocket

[服务端 WebSocket](../server/websocket_metrics.go) 按路由操作统计。`type` 为 text 或 binary。关闭原因包含客户端关闭、读写错误、消息过大、服务端关闭、停机和 panic。

| 指标族 | 类型 | 单位 | 标签 | 统计含义 |
| --- | --- | --- | --- | --- |
| `server_websocket_connections` | gauge | 条 | operation | 当前打开的连接 |
| `server_websocket_connection_duration_seconds` | histogram | 秒 | close_reason, operation | 已关闭连接的存活时间 |
| `server_websocket_messages_received_total` | counter | 条 | operation, type | 完整接收的消息 |
| `server_websocket_received_bytes_total` | counter | 字节 | operation | 接收的消息载荷大小累计值 |
| `server_websocket_messages_sent_total` | counter | 条 | operation, result, type | 发送尝试，结果为 ok 或 error |
| `server_websocket_sent_bytes_total` | counter | 字节 | operation | 成功发送的载荷大小累计值 |
| `server_websocket_message_handle_duration_seconds` | histogram | 秒 | operation, result | 每条消息的 OnMessage 回调耗时，按 ok 或 panic 区分 |
| `server_websocket_backpressure_waits_total` | counter | 次 | operation | 达到并发处理上限后读循环等待的次数 |

## 任务

[Job](../job/README.md#失败定位与停机) 按注册名统计。协作停机单列为 stopped，跳过的触发没有进入执行次数。

| 指标族 | 类型 | 单位 | 标签 | 统计含义 |
| --- | --- | --- | --- | --- |
| `job_runs_total` | counter | 次 | job_name, status | 已结束的执行，status 为 success、failure、stopped |
| `job_duration_seconds` | histogram | 秒 | job_name, status | 每次实际执行的耗时，按执行状态区分 |
| `job_running` | gauge | 个 | job_name | 当前正在执行的任务数 |
| `job_triggers_skipped_total` | counter | 次 | job_name, reason | 触发被跳过的次数，按禁用、重叠、等待队列满、停机等原因区分 |
| `job_pending` | gauge | 个 | job_name | Delay 策略下当前等待准入的触发数量 |
| `job_wait_duration_seconds` | histogram | 秒 | job_name, result | 等待结束时记录，result 为 admitted 或 canceled |

## 队列

[Queue](../queue/README.md#处理器失败与停机) 的投递、处理尝试、写回和终态分别计数。Worker 自动注册支持的积压统计，只投递的应用可显式调用 [RegisterStats](../queue/observability.go)。多个实例观察同一存储队列时直接相加会重复计算积压。

| 指标族 | 类型 | 单位 | 标签 | 统计含义 |
| --- | --- | --- | --- | --- |
| `queue_producer_messages_total` | counter | 条 | queue_destination, queue_operation, queue_result | dispatch 投递结果，按 success 或 error 统计 |
| `queue_producer_duration_seconds` | histogram | 秒 | queue_destination, queue_operation, queue_result | 单次投递耗时 |
| `queue_consumer_messages_total` | counter | 条 | queue_consumer, queue_destination, queue_result | 一次领取后的处理与写回结果，含 success、retry、failed、storage_error |
| `queue_consumer_message_duration_seconds` | histogram | 秒 | queue_consumer, queue_destination, queue_result | 单次处理与写回总耗时，包含成功归档后同步调用的失败回调 |
| `queue_consumer_attempts_total` | counter | 次 | queue_consumer, queue_destination, queue_result | 处理尝试，按 success、error、stopped 区分 |
| `queue_consumer_attempt_duration_seconds` | histogram | 秒 | queue_consumer, queue_destination, queue_result | 处理尝试耗时，不含后续存储写回 |
| `queue_consumer_retries_total` | counter | 次 | queue_consumer, queue_destination, queue_result | 成功安排的重试，结果为 scheduled |
| `queue_consumer_failed_tasks_total` | counter | 次 | queue_consumer, queue_destination, queue_result | 最终失败归档操作，按 success 或 error 区分写入结果 |
| `queue_consumer_runtime_failures_total` | counter | 次 | queue_consumer, queue_destination, queue_result | Worker 的存储或运行故障，区别于处理器报错 |
| `queue_tasks` | gauge | 条 | queue_destination, state | 采集成功时各状态的任务数，state 为 ready、scheduled、running、failed |
| `queue_oldest_ready_age_seconds` | gauge | 秒 | queue_destination | 最早就绪任务的等待年龄，可确定且无就绪任务时为 0，不可确定时缺失 |
| `queue_stats_collection_success` | gauge | 布尔 | queue_destination | 本次快照采集成功为 1，失败为 0，失败时不输出任务数和年龄 |
| `queue_stats_oldest_ready_known` | gauge | 布尔 | queue_destination | 能确定最老就绪任务时间为 1，未知或采集失败为 0 |

## Kafka

[托管生产者和消费者](../kafka/README.md) 记录应用侧行为。生产操作为 publish 或 publish_batch。消费消息可经历多次尝试，重试和死信发送结果各自统计。

| 指标族 | 类型 | 单位 | 标签 | 统计含义 |
| --- | --- | --- | --- | --- |
| `kafka_producer_messages_total` | counter | 条 | kafka_destination, kafka_operation, kafka_result | 生产消息数量，批量发送按消息数累计，参数拒绝单独记 rejected |
| `kafka_producer_duration_seconds` | histogram | 秒 | kafka_destination, kafka_operation, kafka_result | 生产操作耗时，批量调用只记录一次 |
| `kafka_consumer_messages_total` | counter | 条 | kafka_consumer, kafka_destination, kafka_result | 交付处理结果，含 success、dead_lettered、error、canceled |
| `kafka_consumer_message_duration_seconds` | histogram | 秒 | kafka_consumer, kafka_destination, kafka_result | 单条消息从开始处理至得到交付结果的总耗时 |
| `kafka_consumer_attempts_total` | counter | 次 | kafka_consumer, kafka_destination, kafka_result | 消费处理器执行尝试 |
| `kafka_consumer_attempt_duration_seconds` | histogram | 秒 | kafka_consumer, kafka_destination, kafka_result | 单次处理尝试耗时 |
| `kafka_consumer_retries_total` | counter | 次 | kafka_consumer, kafka_destination, kafka_result | 已安排的重试，结果为 scheduled |
| `kafka_consumer_dead_letters_total` | counter | 次 | kafka_consumer, kafka_destination, kafka_result | 死信发送次数，按发送结果区分 |
| `kafka_consumer_runtime_failures_total` | counter | 次 | kafka_consumer, kafka_destination, kafka_result | 消费运行时故障，区别于消息处理重试 |

## 数据库

[Database Manager](../database/README.md) 启用指标时，GORM 回调按具名连接和操作统计，区分 success、not_found、error。操作包括 create、update、delete、query、row、raw。数据库指标和连接池指标均可附加 `database.metrics.labels` 指定的常量标签。耗时来自客户端操作，不包含数据库服务端状态。

| 指标族 | 类型 | 单位 | 标签 | 统计含义 |
| --- | --- | --- | --- | --- |
| `database_sql_operations_total` | counter | 次 | db_name, operation, result | GORM 操作，按逻辑连接名统计，读副本与主库合并 |
| `database_sql_operation_duration_seconds` | histogram | 秒 | db_name, operation, result | GORM 操作耗时，采用 Prometheus 原生默认桶 |
| `database_sql_slow_operations_total` | counter | 次 | db_name, operation, result | 阈值大于零且操作耗时严格超过阈值的次数 |
| `database_sql_slow_threshold_seconds` | gauge | 秒 | db_name | 每个连接的慢操作阈值，零表示不计慢操作 |

## 连接池

[DBStats 采集器](../database/metrics.go) 从每个独立的 `database/sql` 池读取快照。读副本使用 `<连接名>/replica-<序号>` 区分。

| 指标族 | 类型 | 单位 | 标签 | 统计含义 |
| --- | --- | --- | --- | --- |
| `go_sql_max_open_connections` | gauge | 条 | db_name | 最大打开连接数，0 表示不限制 |
| `go_sql_open_connections` | gauge | 条 | db_name | 当前已打开连接，含空闲与使用中 |
| `go_sql_in_use_connections` | gauge | 条 | db_name | 当前使用中的连接 |
| `go_sql_idle_connections` | gauge | 条 | db_name | 当前空闲连接 |
| `go_sql_wait_count_total` | counter | 次 | db_name | 等待连接的累计次数 |
| `go_sql_wait_duration_seconds_total` | counter | 秒 | db_name | 获取连接时累计等待时长 |
| `go_sql_max_idle_closed_total` | counter | 条 | db_name | 因超过空闲连接数量上限而关闭的连接 |
| `go_sql_max_idle_time_closed_total` | counter | 条 | db_name | 因超过最大空闲时长而关闭的连接 |
| `go_sql_max_lifetime_closed_total` | counter | 条 | db_name | 因超过最大生存期而关闭的连接 |

## Redis

[Redis Manager](../redis/manager.go) 启用指标时通过 redisotel 注册。当前库将池统计全部导出为 gauge，其中等待、超时、命中、未命中是池生命周期累计读数，重建后可回落。`pool_name` 来自连接池地址，`redis_connection` 区分具名连接。耗时的 `status` 为 ok 或 error，`error_type` 为 none、context_canceled、context_timeout 或 other。SDK 将 `redis.Nil` 也计入 error。

| 指标族 | 类型 | 单位 | 标签 | 统计含义 |
| --- | --- | --- | --- | --- |
| `db_client_connections_idle_max` | gauge | 条 | db_system, pool_name, redis_connection | 配置的最大空闲连接数 |
| `db_client_connections_idle_min` | gauge | 条 | db_system, pool_name, redis_connection | 配置的最小空闲连接数 |
| `db_client_connections_max` | gauge | 条 | db_system, pool_name, redis_connection | 配置的 PoolSize |
| `db_client_connections_usage` | gauge | 条 | db_system, pool_name, redis_connection, state | 连接池使用情况，state 为 idle 或 used |
| `db_client_connections_waits` | gauge | 次 | db_system, pool_name, redis_connection | 池累计等待次数 |
| `db_client_connections_waits_duration_nanoseconds` | gauge | 纳秒 | db_system, pool_name, redis_connection | 池累计等待时长 |
| `db_client_connections_timeouts` | gauge | 次 | db_system, pool_name, redis_connection | 池累计获取连接超时次数 |
| `db_client_connections_hits` | gauge | 次 | db_system, pool_name, redis_connection | 从池中取到空闲连接的累计次数 |
| `db_client_connections_misses` | gauge | 次 | db_system, pool_name, redis_connection | 从池中未取到空闲连接的累计次数 |
| `db_client_connections_create_time_milliseconds` | histogram | 毫秒 | db_system, error_type, pool_name, redis_connection, status | 建立连接的耗时 |
| `db_client_connections_use_time_milliseconds` | histogram | 毫秒 | db_system, error_type, pool_name, redis_connection, status, type | 命令或流水线处理耗时，type 为 command 或 pipeline，流水线按批统计 |

## 缓存

[业务缓存](../cache/README.md) 或显式接入 `NewCacheMetrics` 后按缓存名记录。命中率分母使用 hit 和 miss 之和。合并并发回源时只记录实际执行的回源。

| 指标族 | 类型 | 单位 | 标签 | 统计含义 |
| --- | --- | --- | --- | --- |
| `business_cache_lookups_total` | counter | 次 | cache_name, result | 业务查找结果，result 为 hit、miss 或 error |
| `business_cache_loads_total` | counter | 次 | cache_name, result | 实际回源结果，result 为 success 或 error |
| `business_cache_load_duration_seconds` | histogram | 秒 | cache_name, result | 实际回源耗时 |

## 锁

通过 [lock.WithMetrics](../lock/metrics.go) 包装后，按稳定的锁类别名记录。竞争未取得锁为 contended，已不持有为 not_held。超时、取消、其他错误分别为 timeout、canceled、error。

| 指标族 | 类型 | 单位 | 标签 | 统计含义 |
| --- | --- | --- | --- | --- |
| `lock_operations_total` | counter | 次 | lock_name, operation, result | 获取、尝试获取、查询 TTL、续租和解锁操作结果 |
| `lock_operation_duration_seconds` | histogram | 秒 | lock_name, operation, result | 各锁操作的耗时 |
| `lock_released_hold_duration_seconds` | histogram | 秒 | lock_name | 成功解锁时记录的持有时长 |

## 对象存储

通过 [oss.WithMetrics](../oss/metrics.go) 包装后按桶名统计。Get 请求返回成功后仍有可能读流失败，需分别查看请求和流结果。

| 指标族 | 类型 | 单位 | 标签 | 统计含义 |
| --- | --- | --- | --- | --- |
| `oss_requests_total` | counter | 次 | bucket, operation, result | 对象存储操作结果，区分 success 和 error |
| `oss_request_duration_seconds` | histogram | 秒 | bucket, operation, result | 请求耗时，Get 到返回对象为止 |
| `oss_transferred_bytes_total` | counter | 字节 | bucket, operation | 上传或下载时经包装 reader 实际读取的字节 |
| `oss_streams_total` | counter | 条 | bucket, operation, result | 关闭下载流时的结果，含 success、closed_early、read_error、close_error |
| `oss_stream_duration_seconds` | histogram | 秒 | bucket, operation, result | 从发起 Get 到关闭下载流的耗时 |

## Go 运行时

[默认 Provider](metrics.go) 使用 Prometheus Go collector，并额外启用 GC CPU 与调度等待分布。运行时或采集库升级后需重新核对。下列运行时指标按 Go 1.26 和当前 go.mod 中的 client_golang 整理。

| 指标族 | 类型 | 单位 | 标签 | 统计含义 |
| --- | --- | --- | --- | --- |
| `go_info` | gauge | 信息 | version | 值为 1，version 为 Go 版本 |
| `go_goroutines` | gauge | 个 | — | 当前 goroutine 数 |
| `go_threads` | gauge | 个 | — | 已创建的操作系统线程数 |
| `go_sched_gomaxprocs_threads` | gauge | 个 | — | 当前 GOMAXPROCS |
| `go_sched_latencies_seconds` | histogram | 秒 | — | goroutine 可运行后等待实际调度的时长分布 |
| `go_cpu_classes_gc_total_cpu_seconds_total` | counter | 秒 | — | GC 任务累计 CPU 时间估计值，不宜与系统 CPU 时间直接对比 |
| `go_gc_duration_seconds` | summary | 秒 | — | GC 暂停时间摘要 |
| `go_gc_gogc_percent` | gauge | 百分比 | — | 当前 GOGC 目标 |
| `go_gc_gomemlimit_bytes` | gauge | 字节 | — | Go 运行时内存软上限 |
| `go_memstats_alloc_bytes` | gauge | 字节 | — | 当前已分配堆内存，与 heap_alloc_bytes 同口径 |
| `go_memstats_alloc_bytes_total` | counter | 字节 | — | 进程启动后累计分配的堆内存，含已释放部分 |
| `go_memstats_buck_hash_sys_bytes` | gauge | 字节 | — | 性能剖析哈希表使用的系统内存 |
| `go_memstats_frees_total` | counter | 个 | — | 累计释放的堆对象 |
| `go_memstats_gc_sys_bytes` | gauge | 字节 | — | GC 元数据占用的系统内存 |
| `go_memstats_heap_alloc_bytes` | gauge | 字节 | — | 当前已分配堆内存 |
| `go_memstats_heap_idle_bytes` | gauge | 字节 | — | 处于空闲状态的堆内存 |
| `go_memstats_heap_inuse_bytes` | gauge | 字节 | — | 已使用的堆 span 占用空间 |
| `go_memstats_heap_objects` | gauge | 个 | — | 当前已分配的堆对象 |
| `go_memstats_heap_released_bytes` | gauge | 字节 | — | 已归还操作系统的空闲堆内存 |
| `go_memstats_heap_sys_bytes` | gauge | 字节 | — | 从系统取得的堆内存 |
| `go_memstats_last_gc_time_seconds` | gauge | Unix秒 | — | 最近一次 GC 完成时间 |
| `go_memstats_mallocs_total` | counter | 个 | — | 累计分配的堆对象 |
| `go_memstats_mcache_inuse_bytes` | gauge | 字节 | — | 使用中的 mcache 内存 |
| `go_memstats_mcache_sys_bytes` | gauge | 字节 | — | 从系统取得的 mcache 内存 |
| `go_memstats_mspan_inuse_bytes` | gauge | 字节 | — | 使用中的 mspan 内存 |
| `go_memstats_mspan_sys_bytes` | gauge | 字节 | — | 从系统取得的 mspan 内存 |
| `go_memstats_next_gc_bytes` | gauge | 字节 | — | 下一次 GC 的目标堆大小 |
| `go_memstats_other_sys_bytes` | gauge | 字节 | — | 其他运行时结构使用的系统内存 |
| `go_memstats_stack_inuse_bytes` | gauge | 字节 | — | 使用中的栈 span 空间 |
| `go_memstats_stack_sys_bytes` | gauge | 字节 | — | 从系统取得的栈内存 |
| `go_memstats_sys_bytes` | gauge | 字节 | — | Go 运行时从系统取得的内存总量 |

## 进程

默认 Process collector 的可用指标取决于操作系统、权限及 procfs。Linux 上同一网络命名空间内的进程可能观察到同一份网络流量。以下差异适用于当前采集库版本。

- Linux 实测有 `process_network_receive_bytes_total` 和 `process_network_transmit_bytes_total`，macOS 实测缺少这两项。
- Windows 采集器不导出上述两项网络指标，也不导出 `process_virtual_memory_max_bytes`。

| 指标族 | 类型 | 单位 | 标签 | 统计含义 |
| --- | --- | --- | --- | --- |
| `process_cpu_seconds_total` | counter | 秒 | — | 用户态和内核态累计 CPU 时间 |
| `process_open_fds` | gauge | 个 | — | 当前打开的文件描述符 |
| `process_max_fds` | gauge | 个 | — | 文件描述符上限 |
| `process_resident_memory_bytes` | gauge | 字节 | — | 常驻内存大小 |
| `process_start_time_seconds` | gauge | Unix秒 | — | 进程启动时间 |
| `process_virtual_memory_bytes` | gauge | 字节 | — | 虚拟内存大小 |
| `process_virtual_memory_max_bytes` | gauge | 字节 | — | 虚拟内存上限 |
| `process_network_receive_bytes_total` | counter | 字节 | — | 网络累计接收量 |
| `process_network_transmit_bytes_total` | counter | 字节 | — | 网络累计发送量 |
