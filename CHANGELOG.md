# Changelog

本文件记录面向调用方的版本变化。版本是否已经发布以 Git tag 和对应提交为准；“计划中”内容不能作为已发布能力依赖。

## 计划中

<!-- changelog:auto:start -->
### 提交记录

> 由 `make changelog` 按 Git tag 生成，请勿手改本块。

- 无新增提交
<!-- changelog:auto:end -->

## v2.22.0（2026-12-23）

本版提供统一的[指标目录](pkg/metrics/catalog.md)，供应用和 agent 按需配置面板与告警。框架的 Go 公共 API、运行时指标、追踪和 `/metrics` 接口保持不变。

### 升级风险

- 仓库移除了预设的 Grafana 面板、Prometheus 告警与记录规则以及配套部署文件。引用这些文件的项目请在升级前从 `v2.21.0` 保存所需配置，并更新部署脚本中的文件路径。
- 移除了 `make observability-*` 和 `make test-observability`。若旧版本地监控示例仍在运行，请先在旧版本执行 `make observability-down`。新版 [kind 示例](test/demo/README.md) 不再安装监控套件，可通过管理端口查看各应用的指标。

### 指标目录与校验

- 目录按 15 个类别列出 123 个指标族的名称、类型、单位、标签和采集条件，说明进程指标的平台差异及 OpenTelemetry 标签组合超限后的聚合行为。
- 使用 `make test-metrics` 校验默认 Provider，或用 `make test-metrics METRICS_FILE=sample.prom` 对照应用的实际抓取结果。校验会提示溢出样本，仍检查指标类型和普通样本的必需标签。
- [组件示例](test/components/README.md) 可独立运行。用 `make components-up` 启动，运行 `make components-exercise` 验证指标增量，完成后用 `make components-down` 停止。

<!-- changelog:auto:start -->
### 提交记录

> 由 `make changelog` 按 Git tag 生成，请勿手改本块。

**修复**

- **metrics**：识别目录校验中的 OTel 溢出样本并说明进程指标平台差异（`1d779bd`）

**重构**

- **metrics**：用分类指标目录和实际采集校验替代预设监控面板（`1e92205`）

**文档**

- **changelog**：整理 v2.22.0 指标目录与监控配置迁移说明（`7417621`）
- **changelog**：刷新 v2.21.0 标签对应的提交记录（`45c8147`）
<!-- changelog:auto:end -->

## v2.21.0（2026-12-22）

本版为 HTTP、gRPC 和后台任务补充本地错误上下文。业务代码可在首次捕获内部故障时保存调用栈。无需新增配置，响应协议、队列领取与重试策略、归档、`LastError` 和失败回调契约保持不变。

### 升级风险

- **4xx 日志量。** 本地 4xx 带有效诊断字段时，即使没有 cause，默认错误边界也会记录 WARN。需要查看这些字段的服务请保留 WARN 日志，并检查日志量和告警阈值。
- **任务日志与追踪。** `job.failed` 的 `error` 和任务 span 中的错误信息改用受控分类。依赖错误原文的查询请改用分类和结构化字段。Once 默认日志从一条 `job=once` 改为每个失败任务一条，`job` 使用注册名。自定义回调仍接收一次聚合错误，`Start` 返回行为不变。
- **停机指标。** Job 执行次数和耗时的 `status`、Queue 尝试次数和耗时的 `queue_result` 新增 `stopped`。失败告警请分别匹配 `status="failure"` 和 `queue_result="error"`，避免把协作停机算作故障。

### 新增

- [本地错误诊断](pkg/errors/README.md#记录本地原因)新增 `(*errors.Error).WithLogFields` 和 `LogFields`，用于声明和读取仅写入当前服务故障日志的字段。框架会忽略常见凭据键及其复数、含独立 `auth` 词段的键。调用方仍需确认字段值可以写入日志。
- [HTTP 和 gRPC 一元请求](pkg/server/README.md#请求错误边界与安全日志)的 protobuf 校验日志可显示错误总数及首条错误中可识别的字段和规则。内部故障可用 `errors.WithStack` 保存现场，再用 `%w` 或 `WithCause` 保留原因链。5xx 日志优先定位首次捕获的有效本地栈。
- [Cron、Once 和 Daemon](pkg/job/README.md#失败定位与停机) 启用任务追踪后，默认失败日志关联本次执行的 trace ID 和 span ID。Job 与 [Queue Worker](pkg/queue/README.md#处理器失败与停机) 的失败日志支持本地诊断字段、故障栈和 panic 恢复栈。

### 修复

- 停机或丢锁时保留同时发生的真实故障和 panic。Queue Worker 区分停机前的执行超时与取消后返回的下游超时。Daemon 在未取消时返回 nil，默认失败日志标记 `error=unexpected_exit`，执行指标仍计为成功。
- [components 示例](examples/components/README.md)为只投递的 `components-backlog` 队列显式注册积压统计，并在清理时注销。Worker 默认行为不变。

### 文档

- [Consul](contrib/registry/consul/README.md) 补充 readiness 与服务发现的关系。最后一个健康实例被移除后，已有客户端仍可能向旧地址发送请求。

<!-- changelog:auto:start -->
### 提交记录

> 由 `make changelog` 按 Git tag 生成，请勿手改本块。

**新增**

- **errors**：显式记录本地诊断字段并保留首次故障栈（`a8f643c`）

**修复**

- **job**：统一 Once 与 Daemon 的安全失败诊断（`5b76b5d`）
- **queue**：区分停机前的执行超时和取消后的下游超时（`a13c0fd`）
- **job,queue**：保留丢锁时的 panic 和停机前的超时分类（`76afc09`）
- **job,queue**：关联 Cron 失败追踪并区分后台任务故障与协作停机（`19af3a1`）
- **examples**：注册仅投递队列的积压统计并验证清理和指标增量（`fb06fa4`）
- **errors**：过滤本地诊断字段中的常见凭据复数和 auth 词段（`7c754d3`）
- **errors**：保留 gRPC 和含空指针聚合错误的外层采集栈（`f63980a`）
- **errors**：读取未归一化的故障栈并保护空错误的诊断访问（`dde4c24`）

**重构**

- 统一本地栈查找与日志字段读取，分离队列诊断和写回（`e7be669`）

**文档**

- **changelog**：整理 v2.21.0 错误诊断与任务观测升级说明（`5c1a3ee`）
- **consul**：clarify readiness and existing client routing when no endpoints remain（`3a6d0f2`）
- **changelog**：刷新 v2.20.0 标签对应的提交记录（`155847d`）

**测试**

- **job**：验证 Daemon 失败诊断和意外退出时的指标与追踪（`8b6e8d3`）
<!-- changelog:auto:end -->

## v2.20.0（2026-12-21）

本版补充服务端错误定位和队列投递链路信息，修复 GORM `Scan` 的参数化日志。无需新增配置。下方提交记录包含开发期间尝试过的 SQL 指纹和调试元数据明细，两项均未纳入本版。

### 升级风险

- **队列日志与追踪。** 重试、最终失败和 panic 日志移除 `error.detail`，执行追踪的异常事件只记录受控分类。依赖原文的告警或查询请改用 `error`、`reason` 和 `task.id`。错误持久化与 `OnFailed` 回调行为不变。Redis Store 不保存错误原文，若需在最终归档成功后查看原文，请在回调中读取 `LastError`。
- **访问日志中的键名。** HTTP 和 gRPC 一元请求的 `server.request.completed` 可能包含公开元数据键名。升级前请检查键名中是否有敏感信息或用户输入。可将 `error.metadata*` 加入 `filter_keys`，同时隐藏键名和截断标记。

### 新增

- [服务端访问摘要](pkg/server/README.md#请求错误边界与安全日志)按归一化结果记录显式业务码 `reason_code`、首帧文件名与行号 `error.source`、公开元数据键名 `error.metadata_keys`。单个键最多 64 字节，符合条件的键超过 16 个时保留排序后的前 16 个，并标记 `error.metadata_truncated=true`。开启调试也不会展开这些键的值。
- [错误读取接口](pkg/errors/README.md#读取错误)新增 `errors.ResolveServerStatus`，一次归一化即可读取服务端状态和对应的结构化错误。`(*errors.Error).SourceLocation()` 可提取本地首帧位置，跳过框架识别的远端栈和格式不符的首帧。
- [队列任务](pkg/queue/README.md)携带有效 `traceparent` 时，执行、处理器上下文、重试、终态和写回故障日志均附带 `dispatch.trace.id`，方便回查投递方。任务保留独立的 `trace.id`。

### 修复

- 任务缺少有效投递上下文时，Worker 不再把启动时的 Span 当作投递来源。执行追踪区分停机中止 `stopped`、续租丢失导致的取消 `canceled` 和任务超时 `timeout`。
- [GORM 日志](pkg/database/README.md)按连接的参数化配置处理 `Raw(...).Scan(...)` 和 `Where(...).Scan(...)`。开启参数化时保留占位符，显式设置 `parameterized_queries: false` 时仍可输出绑定值。

<!-- changelog:auto:start -->
### 提交记录

> 由 `make changelog` 按 Git tag 生成，请勿手改本块。

**新增**

- **database**：为慢查询和失败 SQL 增加参数化模板指纹（`1e1e5cd`）
- **queue**：贯通投递、执行、重试和写回日志的关联 ID（`5dee5bf`）
- **logging**：仅在 Debug 或请求调试时记录脱敏错误元数据（`484e699`）
- **logging**：在服务端访问日志中标明错误位置、业务码和公开元数据键名（`457636c`）

**修复**

- **database**：让 GORM Scan 日志和指纹遵守连接的参数化配置（`3e5d6a4`）
- **observability**：校准错误来源与队列追踪，隔离 GORM 日志测试策略（`7b3b335`）
- **queue**：执行日志与追踪仅记录受控错误分类（`ca8f212`）
- **logging**：限制校验明细大小并隐藏未知输入（`cf19386`）

**重构**

- **observability**：复用归一化错误并精简访问摘要，拆出 SQL 指纹（`7f8b717`）

**文档**

- **changelog**：整理 v2.20.0 可观测性改动与升级说明（`f5a8ea7`）
- **changelog**：刷新 v2.19.1 标签对应的提交记录（`a2560a6`）

**测试**

- **observability**：补齐 gRPC 超时、队列查询指纹和失败回调验证（`aa2b749`）
- **database**：对比全量、过滤和定向 SQL 的日志成本（`3fdf8c1`）
- **logging**：验证并发请求调试标记与明细隔离（`2b0ffab`）
<!-- changelog:auto:end -->

## v2.19.1（2026-12-14）

本版减少了两类高频 DEBUG 日志，无需调整配置。下方提交记录中的游标改动已撤回，`gormscope` 与 v2.19.0 一致。

### 升级风险

- **gRPC 健康检查访问日志。** 服务端 `Health/Check` 正常返回 `SERVING` 时不再输出 DEBUG 访问日志。需要统计探测请求时请使用 `server_framework_requests_code_total`。其他健康状态改为 INFO 并附带 `health.status`，RPC 错误仍按 INFO 记录。
- **数据库队列空轮询。** 使用 Foundation GORM 日志时，领取任务的查询正常返回零行时不再输出 DEBUG SQL。命中候选任务、慢查询与数据库错误仍按原策略记录。

<!-- changelog:auto:start -->
### 提交记录

> 由 `make changelog` 按 Git tag 生成，请勿手改本块。

**新增**

- **gormscope**：支持按旧接口约定返回游标段数错误（`6e78382`）

**修复**

- **queue**：静默数据库队列的正常空轮询 SQL（`ac75067`）
- **logging**：跳过返回 SERVING 的 gRPC 健康检查访问日志（`5a6b795`）

**文档**

- **changelog**：整理 v2.19.1 日志变更与升级说明（`103726b`）
- **changelog**：刷新 v2.19.0 标签对应的提交记录（`c834395`）

**其他**

- **gormscope**：复用现有 ErrInvalidCursor 并撤回 NewCursorScope（`21add09`）
<!-- changelog:auto:end -->

## v2.19.0（2026-12-14）

### 升级风险

- **单键空字符串游标。** `SortKeys.GetSortKey` 对单个字符串排序键的空值返回 `ErrInvalidCursor`，防止下一页重复读取首页。空游标输入仍表示首页。字段可能为空时请追加唯一主键，详见[游标约束](pkg/gormscope/README.md#分隔符和错误处理)。切换为复合键会改变游标格式，已有接口需同步更新读写两端。
- **Cron 集群锁。** 续租间隔和单次续租超时均为 `ttl/3`。超时未确认即按丢锁取消任务，任务退出不等待在途 I/O。每个注册任务最多一个在途续租，等待上次请求也计入预算。请按后端延迟核对 TTL，保留有限的读写超时。详见[集群单例](pkg/job/README.md#集群单例)。
- **HTTP 正文。** 升级前的 HTTP 请求体同样受路径和全局上限约束，超限按既有规则返回 413。升级后的 WebSocket 消息仍由 `MaxMessageBytes` 控制。

### 修复

- 修复手动组装 Kafka 受管生产者或消费运行时时省略 `Observability.Logger` 导致的 panic。标准 Wire 组装会提供 Logger。Tracing 和 Metrics 仍需提供。
- 客户端工厂在强制清理时保留已授予租约的客户端引用，避免成功返回两个空指针。停机预算耗尽后连接仍会关闭，晚到的 `release` 不会重复关闭。
- `NewLogBootstrap` 在配置订阅成功后才发布初始日志策略，异步回放在初始化完成后生效。失败时保留原策略并撤销已建立的订阅。
- `SortKeys.GetSortKey` 收到带类型的空模型指针时返回 `ErrInvalidCursor`，避免反射 panic。

### 配置与维护

- 废弃 `database.metrics.refresh_interval`，可从配置中移除。旧配置仍校验正时长。连接池指标由 Prometheus 抓取，采集周期由抓取端控制。
- Kafka 与 Queue 复用退避计算、可取消等待和指标注册。重试策略、指标名称、单位、标签和追踪语义保持不变。GORM 保留八种公开排序键类型。
- Kafka、Queue、Redis、OSS、Client、Job 和 WebSocket 精简内部重复校验。保留公开入口的输入校验、可选依赖处理和运行时错误处理。
- 统一[停机说明](pkg/app/README.md#停机排空与取消边界)，区分 Queue、Cron 的排空与其他任务的立即取消。
- 构建命令直接发现根模块和 `cmd/*` 下的模块，源码归档无需 Git 元数据。缺少根 `go.mod` 时构建失败。HTTP 和 gRPC 诊断测试显式选择运行环境。

<!-- changelog:auto:start -->
### 提交记录

> 由 `make changelog` 按 Git tag 生成，请勿手改本块。

**修复**

- **job**：独立判定续租超时，避免在途请求阻塞 Cron 收尾（`3a23f47`）
- **bootstrap**：订阅成功后再发布初始日志策略并按顺序回放（`08db56a`）
- **gormscope**：拒绝空模型指针和与首页歧义的空游标（`87a0a24`）
- **server**：对升级前的 HTTP 正文统一执行大小限制（`d2b69fb`）
- **job**：任务退出时先取消在途续租并限制单次续租时间（`1a01aa0`）
- **client**：强制清理只移交关闭权并保留已授予的客户端引用（`b6f1cba`）
- **kafka**：允许受管生产者和消费运行时省略日志器（`cd3f593`）
- **build**：直接发现根模块和命令模块，避免源码归档跳过验证（`6d70299`）

**重构**

- **job**：只在 Spec 注册时过滤空中间件（`32b57ac`）
- **oss**：在解析配置时绑定驱动并移除内部重复判空（`3e3067b`）
- **client**：仅在连接池接管前校验构造结果（`947d5ad`）
- 精简 Kafka 和 Queue 私有永久错误的防御分支与重复测试（`b12d34b`）
- **server**：构造时注入 WebSocket 指标并用真实连接验证关闭路径（`d7f6e6f`）
- **server**：信任握手构造的 WebSocket 连接并用真实连接验证停机（`5aa0442`）
- **queue**：仅在入口校验队列定义与处理器并通过 PostWith 验证非法选项（`70421aa`）
- **lock**：在创建 Redis 锁时校验选项并信任已获取的租约实例（`4009be7`）
- **redis**：直接初始化默认连接并移除私有管理器的无效状态检查（`1030e7b`）
- **kafka**：保留消费入口校验并移除内部重复保护（`541cb2b`）
- **kafka**：生产者只在入口校验配置并按 SDK 契约对齐批量失败（`7475126`）
- **observability**：共享消息指标注册，保留 Kafka 和 Queue 的记录语义（`45772a7`）
- **database**：废弃无实际作用的指标刷新间隔并保留旧配置兼容（`6bb357b`）
- 复用 Kafka 和 Queue 的可取消等待及饱和退避计算（`d1a0515`）
- **gormscope**：将八个排序键类型的重复转发收敛为单一内部方法（`b942081`）

**文档**

- **changelog**：收录 Cron 续租修复并刷新 v2.19.0 草案（`b8b6257`）
- **changelog**：说明手动组装的日志契约并刷新 v2.19.0 草案（`a02b7d6`）
- **changelog**：起草 v2.19.0 升级说明及提交记录（`27e8277`）
- **server**：同步协议和配置 Schema 中的 HTTP 正文限制说明（`c5d25e6`）
- 区分 Queue 与 Cron 排空及其他任务的取消边界（`bce625a`）
- **changelog**：refresh commit records after v2.18.0（`64eb338`）

**测试**

- **server**：重复运行服务名测试时只注册一次全局协议（`3e4c6ca`）
- **server**：隔离默认路由注册以支持同进程重复测试（`ee820f9`）
- 固定 HTTP 脱敏和 gRPC 诊断用例的运行环境（`5c74eec`）
<!-- changelog:auto:end -->

## v2.18.0（2026-12-12）

### 升级风险

- **时间游标格式不兼容。** `gormscope.TimeAscSortKey` 和 `TimeDescSortKey` 的单位从 Unix 纳秒改为秒，框架不会自动识别旧游标。已有纳秒游标的接口升级时，请将读写两端分别换成同方向的 `TimeNanoAscSortKey` 或 `TimeNanoDescSortKey`，保留原分隔符。滚动升级和回滚期间，所有实例都应使用相同的对外格式。排序列含小数秒时也应使用纳秒键，否则翻页可能漏行或重复。见[时间精度与升级](pkg/gormscope/README.md#时间精度与升级)。
- **空排序键不再报错。** `gormscope.ScopeFromSortKey` 收到空排序键列表时会忽略游标，保留原查询。依赖 `ErrInvalidCursor` 检测排序键缺失的调用方应显式检查列表长度。`GetSortKey` 仍要求至少一个排序键。
- **管理端口需单独限制访问。** 仅升级依赖不会新增自定义路由。应用或插件声明管理路由后，即使关闭业务 HTTP 和 metrics，框架也会监听 `server.http.metrics.addr`（默认 `0.0.0.0:8001`）。此端口不继承业务鉴权、TLS 或中间件。地址为空或与启用的业务 HTTP 监听相同时，组装失败。

### 新增

- `spec.Management().Handle(method, path, handler)` 支持在独立管理端口声明 [HTTP 路由](pkg/server/README.md#自定义管理-http-路由)。传入 nil 接口、空指针或空函数作为 handler 时，`NewRuntime` 返回错误。
- `spec.Use(...)` 支持按应用安装第三方服务器插件。插件可读取已注册的 gRPC service、业务端点及 protobuf options，在同一次组装中声明管理路由。见[插件契约](pkg/plugin/README.md)。
- 第三方库可在独立的 `autoinstall` 包中调用 `plugin.Register`。业务入口空导入后，每个服务器实例都会用自己的端点快照安装插件。见[路由清单接入示例](examples/routeplugin/README.md)。
- `pkg/gormscope` 新增 `TimeNanoAscSortKey` 和 `TimeNanoDescSortKey`，保留 Unix 纳秒游标格式，适用于含小数秒的排序列。
- `pkg/gormscope` 新增 `TimeBetweenUnixSeconds`，接受可选的 `*int64` Unix 秒边界。起止时间均包含在内，结束时间不会扩展到该秒末尾。原有 `TimeBetween` 仍接受 `*time.Time`。
- `pkg/database` 新增 [`IsError` 和常用错误判断函数](pkg/database/README.md#识别数据库错误)，支持未找到记录、主键或唯一键冲突、索引重名、外键、CHECK、非空约束、死锁和锁等待超时。使用错误类型和编号，兼容 `translate_error` 开关。
- MySQL 和 SQLite 随驱动注册各自的错误分类器。索引重名、死锁和锁等待超时的原始错误映射目前仅由 MySQL 提供。第三方驱动可通过 `RegisterDriverWithClassifier` 或 `MustRegisterDriverWithClassifier` 注册自定义分类。原有驱动注册入口保持可用。
- `contrib/database/mysql` 提供仅使用 MySQL 分类器和原始错误链的 `IsDuplicateKey`、`IsDuplicateIndexName`、`IsForeignKeyViolation` 和 `IsCheckConstraintViolation`。

> 提交记录中的 WebSocket 升级已在 v2.16.1 生效。与 v2.17.1 相比，本版未改变 WebSocket 依赖版本或握手行为。Consul 前缀删除的变更仅涉及测试和文档。

<!-- changelog:auto:start -->
### 提交记录

> 由 `make changelog` 按 Git tag 生成，请勿手改本块。

**新增**

- **gormscope**：支持 Unix 秒时间区间并跳过空排序键查询（`b8354c3`）
- **database**：随驱动注册错误分类器并统一识别 GORM、MySQL 和 SQLite 错误（`40ac3e8`）
- ⚠️ 不兼容：**gorm**：时间游标区分秒与纳秒并统一识别 MySQL 约束错误（`9f50200`）
- **plugin**：支持通过空导入自动安装服务器插件（`ee401a2`）
- **plugin**：支持按应用安装插件并读取业务端点的 proto 声明（`68f69cf`）
- **server**：支持在独立管理监听注册 HTTP 路由（`147dbfa`）

**修复**

- **server**：在组装管理路由时拒绝带类型的空指针处理器（`d86a76c`）
- **server**：升级 WebSocket 依赖并记录握手兼容性变化（`8fbc236`）

**文档**

- **changelog**：prepare v2.18.0 release notes（`4307a8b`）
- **changelog**：refresh commit records after v2.17.1（`a9a2148`）

**测试**

- **config**：校验删除 Consul 前缀后的低优先级回退与缓存保留（`e6f9d23`）
<!-- changelog:auto:end -->

## v2.17.1（2026-12-12）

### 修复

- 归一化错误时跳过带类型的空指针，覆盖直接传入、包装、聚合和旧版 Kratos 错误链。传输边界仍将非空错误接口中的空指针视为异常，返回安全的 500。
- gRPC 状态为空的包装器不再遮挡内层状态。聚合错误中的本地结构化状态优先，日志和指标从同一分支读取 HTTP 状态、gRPC 码与原因。
- HTTP 错误编码保留网关已写入的单值响应头。错误正文解码失败时，内部原因附带媒体类型和实际字节数，不附加正文预览。

### 升级风险

- 本地服务错误包装的超时可能由 503 / `Unavailable` 改记为 504 / `DeadlineExceeded`。混合错误的 gRPC 指标也可能改为本地业务码对应的状态。依赖旧分类的告警和重试统计需核对。
- 网关已设置 `Retry-After`、`Location`、`Content-Location`、`Content-Disposition`、`Content-Range` 或 `Expires` 时，上游同名值不再追加，也不再写入兼容 JSON。多值业务头及本地 Cookie 仍按原规则处理。
- 读取顶层带类型空指针时，`FromError` 返回 nil，`Code` 返回 200。业务代码应先检查原始 error，服务端沿用 `Normalize` 处理异常。未删除公开 API，未改动日志事件名。

<!-- changelog:auto:start -->
### 提交记录

> 由 `make changelog` 按 Git tag 生成，请勿手改本块。

**修复**

- **errors,http**：防护带类型空指针，统一聚合错误归因并保留网关单值响应头（`ed43364`）

**文档**

- **changelog**：prepare v2.17.1 release notes（`ace21ac`）
- **changelog**：refresh commit records after v2.17.0（`f67af75`）
<!-- changelog:auto:end -->

## v2.17.0（2026-12-12）

### 修复

- 构建工具链和测试镜像更新至 Go 1.26.12，根模块升级 `golang.org/x/net` 至 v0.64.0，修复标准库及 HTTP/2 依赖的已知漏洞。
- 请求访问日志从同一个错误状态读取 `code` 和 `reason`。客户端逐次记录 `attempt`，最后一次同时记录 `attempts` 与整次调用的 `result`。
- Queue 写回失败日志补充任务 ID、写回操作和对应任务的 trace，便于关联退避与任务执行结果。
- HTTP 转发重编码错误体时保留业务响应头。客户端兼容仅在 metadata 中携带业务码、数据或响应头的旧响应。
- gRPC 经包装后仍使用原始公开错误消息。客户端访问日志优先读取实际收到的 HTTP 或 gRPC 状态。
- 服务端记录带 cause 的本地结构化 4xx 拒绝。生产环境只附加原因类型，允许诊断的环境保留错误详情和已采集的多跳堆栈。
- 客户端日志、指标和重试共用错误状态。deadline 保留传输层已交付的错误，重试时最后一次无响应不会沿用上一轮状态。
- HTTP 重定向后的失败按最终一跳记录。成功响应读体失败时，客户端日志记录失败状态，并另存实际收到的 HTTP 状态。
- HTTP 完整错误响应保留上游状态，读取错误正文时的本地取消或超时按调用失败归因。旧错误正文仅可补齐缺失的 `Retry-After`。
- 生产 gRPC 转发错误经包装后仍使用过滤后的消息。Queue 排空写回失败记录存储错误和任务 trace。

### 新增

- 网关可显式使用 `NormalizeGateway` 按入口取消、出站预算和已收到的响应归因。确认收到 gRPC 响应后，已交付的非取消状态优先于后续取消或超时，包括通过 `errors.Join` 合并的错误。可信 gRPC 路由可用 `ForwardGRPCStatus` 按详情类型放行原生状态。两项能力均需路由显式启用。

### 升级风险

- 下游服务需将构建镜像和 CI 工具链升级至 Go 1.26.12 或更高修复版本，依赖库的 `toolchain` 指令不会强制下游同步升级。核对最终模块版本，升级 `x/net` 也会提高 `x/crypto`、`x/sync`、`x/sys` 和 `x/text` 的最低选用版本。
- HTTP 错误正文缺少顶层 `code` 时，客户端优先读取 `metadata.reason_code`，缺失或无效时回退到 HTTP 状态码。原先依赖缺省值 0 的调用方需调整判断。显式 `code=0` 不变。缺少 `data` 时读取 `metadata.http_data`，显式 `null` 不回填。
- 在大小限制内完整读完的 HTTP 错误响应，包括空正文和非 JSON 响应，转发时会保留过滤后的实际业务头。错误正文只能补齐缺失的 `Retry-After`。重编码时清除原正文的摘要和缓存校验头。
- HTTP 错误转发不再自动下发上游 `Set-Cookie` 和 `Access-Control-*`，兼容 JSON 也不会携带它们。依赖上游登录态写入或清除的路由需在当前服务显式设置允许的 Cookie，跨域策略由当前服务配置。客户端可从 `HTTPHeaders()` 读取上游实际返回的 Cookie。
- 包装后的 gRPC 错误使用原始状态消息。依赖包装前缀或完整错误文本的逻辑应改用状态码和 reason。客户端收到完整错误响应后，后续取消或超时可能不再覆盖该状态。读取错误正文时发生的本地取消或超时按本地错误返回。
- `server.request.failed` 新增带 cause 的本地 4xx WARN。仅统计服务端故障时按 ERROR 或 5xx 过滤。禁止诊断时，4xx 日志只有 `cause_type`，没有 `error` 和 `error.detail`。客户端重试逐次记录，按最后一条的 `result` 统计整次调用。按 `code`、`reason` 聚合的告警需核对原生 gRPC 状态和 HTTP 读体失败的归类。
- 队列停机排空时写回失败会记录 WARN 级别的 `queue.storage.failed`，任务等待租约到期后重新领取。只监控 Worker 异常退出的告警需同时限定 ERROR 级别。
- 从 v2.16.0 直接升级还需检查下方 v2.16.1 的 WebSocket 握手、子协议优先级和 Cron 名称匹配变化。

<!-- changelog:auto:start -->
### 提交记录

> 由 `make changelog` 按 Git tag 生成，请勿手改本块。

**修复**

- 升级发布工具链与依赖，修复 gRPC 测试时序、组合错误归因和 HTTP 错误头过滤（`9e9595a`）
- **errors**：隐去生产 4xx 原因原文并保留已交付的 gRPC 状态和 HTTP 业务头（`f735a8b`）
- **errors**：补齐网关拒绝和读体取消归因（`eef51bb`）
- **observability**：修复错误转发和排空诊断边界（`e341ad4`）
- **errors**：区分完整错误响应并保留转发白名单（`59249cc`）
- **errors**：收紧网关归因与 gRPC 诊断出口（`a03df0c`）
- **errors**：统一客户端状态与网关错误翻译（`eff63cf`）
- **observability**：忽略诊断日志中的空错误指针（`ef244c9`）
- **observability**：收紧错误转发和诊断边界（`b66a201`）
- **observability**：保留 HTTP 与 gRPC 多跳错误信息（`0b10b53`）
- **observability**：关联请求重试结果与队列写回失败（`8b5eacc`）

**文档**

- **changelog**：prepare v2.17.0 release notes（`739065c`）

**测试**

- **http**：检查截断响应测试的资源关闭（`3f5f492`）
<!-- changelog:auto:end -->

## v2.16.1（2026-12-03）

### 修复

- 升级 Gorilla WebSocket 至上游修复提交 `d67f41855da4`，客户端发送帧时使用 `crypto/rand` 生成掩码，修复 [GO-2026-6278](https://pkg.go.dev/vuln/GO-2026-6278)。

### 升级风险

- 当握手请求包含 `Connection: Upgrade`，但 `Upgrade` 缺少 `websocket` 时，默认响应由 HTTP 400 改为 426，并返回 `Upgrade: websocket`。按状态码统计握手失败的监控需要覆盖 426。
- 显式配置 `server.Upgrader.Subprotocols` 且双方支持多个共同子协议时，协商从服务端优先改为客户端优先。若两端的偏好顺序不同，升级后可能选中不同的子协议。
- API 与 worker 可共用 `job.cron`。启动和热更新只解析当前进程注册的 Cron，未匹配的名称（包括拼写错误）会被忽略。已注册任务的无效配置仍会阻止启动或使本次热更新整批回退。

<!-- changelog:auto:start -->
### 提交记录

> 由 `make changelog` 按 Git tag 生成，请勿手改本块。

**修复**

- **server**：升级 WebSocket 依赖并记录握手兼容性变化（`46f3db4`）
- **job**：按当前进程注册的 Cron 应用共享配置（`5f59e49`）

**文档**

- **changelog**：prepare v2.16.1 release notes（`6492cda`）
- **changelog**：refresh commit records after v2.16.0（`ebcaa48`）
<!-- changelog:auto:end -->

## v2.16.0（2026-11-16）

### 升级风险

- **Worker 默认自动注册队列积压统计**：`queue.Worker` 在 `Start` 时为 `Definition.Queue` 注册 `RegisterStats`（Store 支持统计时），`Start` 返回时注销。升级后每个消费进程在每次指标采集时多一次只读统计查询（数据库聚合或 Redis 只读 Lua，单次上限 `WorkerConfig.StatsTimeout`，默认 2s）；队列表很大、采集频率很高或不希望消费进程读统计时，设置 `WorkerConfig.DisableStats=true`。已经显式调用 `RegisterStats` 的业务无需修改，同一 Provider/队列名共享一个回调，不会重复查询或重复输出。

### 新增

- **`WorkerConfig.DisableStats` / `StatsTimeout`**：控制 Worker 自动注册积压统计与单次采集上限；`DisableProcessing` 时仍注册，暂停消费期间也能看到积压。
- **服务端 WebSocket 指标**：Foundation WebSocket 端点自动记录在线连接（`server_websocket_connections`）、连接存活时长与关闭原因（`server_websocket_connection_duration_seconds`，`close_reason`）、收发消息数与载荷字节、单条 `OnMessage` 耗时及在途消息已满时的背压等待次数，标签 `operation` 为端点操作名；握手结果仍由 HTTP 请求指标记录（成功为 101）。自带的应用组件面板新增「08 · WebSocket」分区。只新增指标，没有新增告警。
- **`queue.StatsCapability`**：Store 只转发统计时用 `CanReportStats()` 说明能否真正提供统计；数据库 Store 按 Repo 是否实现 `StatsProvider` 判断，不支持时 Worker 不注册，避免持续报采集失败。

### 变更

- **`RegisterStats` 重复注册改为共享回调**：此前同一 Provider/队列名只能注册一次，重复注册会重复查询并输出重复序列；现在共享第一次注册的回调（source 与 timeout 以第一次为准），最后一个 cleanup 调用时注销，cleanup 可重复调用；nil source 或 Provider 返回错误。

<!-- changelog:auto:start -->
### 提交记录

> 由 `make changelog` 按 Git tag 生成，请勿手改本块。

**新增**

- **server**：服务端 WebSocket 连接与消息指标（`c6ca93b`）
- **queue**：Worker 启动时自动注册积压统计（`8164646`）

**修复**

- **server**：停机开始即登记 WebSocket 关闭原因（`a50f3b0`）

**文档**

- **changelog**：prepare v2.16.0 release notes（`8a4ce45`）
- **changelog**：refresh commit records after v2.15.1（`687e0fb`）
<!-- changelog:auto:end -->

## v2.15.1（2026-11-15）

### 修复

- **业务通过 `http.Filter` 注册 filter 时不再覆盖框架 filter**：Kratos 的 `http.Filter` 是覆盖式选项，此前业务在 `spec.HTTP().Option(http.Filter(...))` 注册 CORS 等 filter 会顶掉框架的请求体上限 filter（自 v2.15.0 起还包括状态码记录 filter），请求体上限失效、HTTP 请求指标退回按错误推导。现在框架 filter 包在 Server Handler 的最外层（状态码记录 → 请求体上限 → 业务 filter → 路由），与业务 filter 互不影响。业务 filter 因此改为在请求体上限之内执行。

<!-- changelog:auto:start -->
### 提交记录

> 由 `make changelog` 按 Git tag 生成，请勿手改本块。

**修复**

- **server**：业务 http.Filter 不再覆盖框架的请求体上限与状态码记录 filter（`88c394f`）

**文档**

- **changelog**：prepare v2.15.1 release notes（`f6b8f05`）
- **changelog**：refresh commit records after v2.15.0（`3862ca9`）
<!-- changelog:auto:end -->

## v2.15.0（2026-11-15）

### 升级风险

- **请求指标的 `code` 标签改为原始状态码与 gRPC 状态名**：`server_requests_code_total`、`server_framework_requests_code_total`、`client_requests_code_total`、`client_calls_code_total` 中，gRPC 由换算后的 HTTP 状态码（NotFound→404、Unavailable→503）改为状态名（`OK`、`NotFound`、`Unavailable` 等）；HTTP 服务端改为实际写出的状态码（业务路由 `ctx.Result(201, …)` 此前记为 200），HTTP 客户端改为收到的原始状态码（201、204、3xx 此前记为 200 或归一化为 500）。按 `code=~"5.."` / `"4.."` 统计错误率的自定义查询与告警不再计入 gRPC 错误，需改为同时匹配状态名，例如 `code=~"5..|Unknown|DeadlineExceeded|Unimplemented|Internal|Unavailable|DataLoss"`；Foundation 自带面板与告警规则已同步。`code` 标签的属性类型由整数改为字符串，Prometheus 中的标签文本不变。
- **HTTP Server 新增最外层 filter 记录实际写出的状态码**：包装 ResponseWriter 并转发 Flusher、Hijacker 与 Unwrap（http.ResponseController）。`http.Filter` 是覆盖式选项，业务再传 `http.Filter` 会同时覆盖请求体上限与状态记录 filter（此前已会覆盖请求体上限），此时 HTTP 状态码退回按错误推导。

### 新增

- **`client.InstrumentHTTP` / `client.InstrumentGRPC`：不经过 Factory 的调用也计入 `client_requests_*`**：包装业务自建的 `http.RoundTripper`（含 go-ethereum `rpc.WithHTTPClient`）与原生 gRPC 连接的 Unary 拦截器，写入与 Factory 客户端同名同标签的指标，`operation` 为 `/<下游名>/<操作>`（HTTP 默认取逐段脱敏后的 URL 路径，ID、订单号、日期记为 `{id}`，密钥、地址与非法 UTF-8 记为 `{token}`；拿到响应时 code 一律为原始 HTTP 状态码，网络错误按框架错误归一化），现有面板与下游告警直接覆盖。只记录指标，不改变请求、响应与错误；不影响既有客户端。用法见 [client 包说明](pkg/client/README.md#不经过-factory-的调用计入指标)。

<!-- changelog:auto:start -->
### 提交记录

> 由 `make changelog` 按 Git tag 生成，请勿手改本块。

**新增**

- ⚠️ 不兼容：**metrics**：请求指标按原始 HTTP 状态码与 gRPC 状态名登记（`9dbaf7c`）
- **client**：InstrumentHTTP 一律按原始 HTTP 状态码登记（`788069a`）
- **client**：InstrumentHTTP 默认 operation 改为脱敏后的 URL 路径（`375f3c1`）
- **client**：不经过 Factory 的 HTTP / gRPC 调用也能计入 client_requests_*（`6894378`）

**修复**

- **client**：修正 InstrumentHTTP 的 3xx 误报、非法 UTF-8 拖垮采集等问题（`19f0ee2`）

**文档**

- **changelog**：prepare v2.15.0 release notes（`b33bf5e`）
- **changelog**：refresh commit records after v2.14.0（`ceda8d9`）

**构建与依赖**

- **make**：覆盖率与竞态检测合成一轮，TestXxx 检查改为每模块一次 -list（`758d7c7`）
<!-- changelog:auto:end -->

## v2.14.0（2026-11-11）

### 升级风险

- **队列任务不再沿用投递方的 trace，改为一个任务一条 trace**：`queue.execute` 的 `trace.id` 由任务 ID 确定（UUID 形式的任务 ID 去掉连字符即 `trace.id`），首次执行与重试共用，以 Link 关联投递方 span（此前是投递方 trace 的子 span）。一次请求或定时任务批量投递时，这批任务及其下游调用此前共用一个 `trace.id`，无法按任务区分。按「投递方 trace.id」检索消费日志的排障方式需改为按任务 ID 或 `queue.task.execution.started` 的 `dispatch.trace.id`；追踪系统里投递与执行不再是同一条 trace，通过 Link 跳转。采样沿用投递方的决定，任务没有投递方 trace 时按采样处理。
- **panic 恢复日志开始输出 panic 值与堆栈，5xx 故障日志开始输出完整错误链**：`server.request.panic.recovered`、`server.websocket.panic.recovered`、`app.runtime.panicked` 新增字段 `panic`（panic 值），`stack` 不再限于 Debug；`server.request.failed` 的 `error.detail` 不再限于 Debug。此前默认级别只有 `panic_type`，线上无法定位。panic 值与错误原文来自业务代码，不应包含密钥等不能进日志的数据；返回给调用方的错误不变（不带 panic 值，`err_stack` 仍按环境剥离）。
- **服务端中间件链新增 `recovery.traced`（优先级 620，访问日志之内）**：业务、自定义中间件、校验与限流的 panic 在服务端 span 内恢复，恢复日志带 `trace.id`；最外层 `recovery` 保留。按名称替换 `recovery` 的业务需同时处理 `recovery.traced`。

### 变更

- 队列执行 Context 带日志字段 `queue`、`task.id`，重试的执行另带 `task.retry`（第几次重试）：Handler 内通过 Context 输出的业务日志自动带任务定位字段。
- **队列任务开始 / 结束日志由 DEBUG 升为 INFO**：`queue.task.execution.started`、`queue.task.execution.finished` 默认级别即可看到每个任务的边界、结果与耗时；任务量大的队列日志量随之增加，需要关闭时把 `queue` 模块级别调到 warn。
- **panic 的请求计入访问日志与请求指标**：`recovery.traced` 位于访问日志之内（优先级 620），恢复出的 500 经过 `server.request.completed` 与请求指标；此前 panic 的请求既没有访问日志也不计入指标。同一次 panic 只记录 `server.request.panic.recovered`，不再追加 `server.request.failed`。
- **后台周期性调用的成功访问日志降为 Debug**：新增 `request.WithBackground(ctx)` / `request.IsBackground(ctx)`。被标记的调用成功时客户端 `client.request.completed` 降为 Debug，标记经保留键 `x-foundation-background` 传给下游，下游 `server.request.completed` 同样降级；失败照常记录。用于定时刷新缓存、轮询上游等固定频率调用，需业务在调用处标记。
- **调用方取消的 SQL 日志由 ERROR 降为 INFO**：Context 已取消且查询错误为 `context canceled` 时，`database.gorm.query` 记录为 INFO；超时与其他错误仍为 ERROR。按 ERROR 统计数据库故障的告警不再被客户端断开触发。
- **全局关闭 tracing 时 Job 每次执行仍有 `trace.id`**：此前 `tracing.disable=true` 时任务日志没有 `trace.id`，现与 Server、Queue 一致，只生成关联 ID、不采样不导出。`job.error_handler.panicked` 补充 `panic` 与 `stack`。
- **panic 日志不受日志级别限制**：ERROR 及以上、事件名以 `.panicked` 或 `.panic.recovered` 结尾的日志绕过根级别、实例级别、模块级别与各输出（std / file）的级别阈值，只有整体禁用日志或禁用该模块能关闭。
- 构建与测试工具链升至 go1.26.11，修复 `net/http` 的 GO-2026-6859（HTTP/1 服务在 MaxBytesReader 与请求头并发时可能崩溃）。`toolchain` 指令只约束本仓库自身的构建，不强制使用方升级；业务镜像应使用 go1.26.11 及以上构建。
- 队列 Handler panic 新增 `ERROR event=queue.task.panic.recovered`（`error.detail` 为 panic 值与调用栈），计入 `log_events_total` 与 `FoundationPanicRecovered` 告警；此前只体现在重试 / 失败日志的 `error=panic`，不触发 panic 告警。

<!-- changelog:auto:start -->
### 提交记录

> 由 `make changelog` 按 Git tag 生成，请勿手改本块。

**新增**

- **request,log,job,database**：quieter background calls, job trace ids and caller-cancel SQL logs（`09bd9f3`）
- ⚠️ 不兼容：**log,server,queue**：always-on panic diagnostics, per-task traces and task lifecycle at info（`8e06a3b`）

**文档**

- **changelog**：prepare v2.14.0 release notes（`d6c86f2`）
- **changelog**：refresh commit records after v2.13.0（`30a8f8a`）

**构建与依赖**

- bump toolchain to go1.26.11 for GO-2026-6859（`679c419`）
<!-- changelog:auto:end -->

## v2.13.0（2026-11-10）

### 升级风险

- **GORM 队列表新增 `message_version`、`created_at`、`updated_at`、`started_at` 四列和三个索引，升级前必须先迁移**：新版本投递的 INSERT 写入全部 Model 列，表里没有这些列时投递会报列不存在。四列均可空、旧版本不读写，可以先迁移再滚动升级；MySQL 的 `ALTER TABLE ... ADD COLUMN ..., ADD INDEX ..., ALGORITHM=INPLACE, LOCK=NONE` 语句与回填方式见 [GORM 队列文档](contrib/queue/database/gorm/README.md#v213-新增跟踪列)，简单模式也可调用 `SimpleRepo.Migrate`。全部实例升级后用 `Repo.Backfill` 或文档里的 SQL 回填旧行，否则旧行在按这些列筛选、排序、分组时不会被正确归类（领取与展示不受影响）。
- **消息版本超过 255 字节时 GORM Repo 拒绝入队**：`message_version` 列为 `VARCHAR(255)`，此前不限制长度。
- **业务扩展模型不能再使用 `message_version`、`created_at`、`updated_at`、`started_at` 列或 `MessageVersion`、`CreatedAt`、`UpdatedAt`、`StartedAt` 字段**：与队列管理列冲突，`NewRepo` 构造时返回 `queue model overrides managed field`。
- **`queue.TaskQuery` 从 `operations.go` 移到 `operations_query.go` 并新增 `Filter`、`Sort` 字段**：字段名与旧字段不变；Redis Store 收到非状态筛选或排序时返回 `queue.ErrUnsupported`（此前没有这两个字段）。

### 新增

- **队列运维扩展**：`queue.TaskQuery` 新增 `Filter`（`TaskFilter`：状态、任务 ID、消息版本、失败分类、各时间列范围、最少尝试次数、错误原文子串）和 `Sort`（创建、更新、可执行、开始执行、失败、完成、最近错误时间，升 / 降序，键集游标）；`TaskSummary` 新增 `UpdatedAt`、`StartedAt`。新增可选接口 `queue.ExtendedOperations`：`Count`、`CountByStatus`、`Group`、`Reschedule`，以及按 ID（`RetryTasks`、`CancelTasks`、`DeleteTasks`、`RescheduleTasks`）和按条件（`RetryMatching`、`CancelMatching`、`DeleteMatching`）的批量操作，配套 `BulkResult`、`TaskGroup`、`ErrUnsupported`、`MaxBulkTasks`。数据库 Store 通过新的可选 `database.ExtendedOperationsRepo` 暴露，框架 GORM Repo 已实现；默认排序与旧游标保持兼容。
- **GORM Repo 记录创建、更新、开始执行时间并提供回填**：新增列见升级风险；`Repo.Backfill(ctx, limit)` 按批为旧行补齐消息版本、创建时间和更新时间。

<!-- changelog:auto:start -->
### 提交记录

> 由 `make changelog` 按 Git tag 生成，请勿手改本块。

**新增**

- ⚠️ 不兼容：**queue**：tracking columns, filtered/sorted listing and bulk operations（`6719bde`）

**文档**

- **changelog**：prepare v2.13.0 release notes（`da20e61`）
- **changelog**：refresh commit records after v2.12.0（`91093c7`）
<!-- changelog:auto:end -->

## v2.12.0（2026-11-09）

### 升级风险

- **GORM 队列表新增 `last_error_message`、`last_error_at` 两列，升级前必须先迁移**：`contrib/queue/database/gorm.Model` 新增可空列 `last_error_message`（`TEXT`）与 `last_error_at`（`timestamp`）。新版本的投递 INSERT 会写入全部 Model 列，释放和失败归档会更新这两列，表里没有它们时投递、重试排期和失败归档都会报列不存在。升级前对每张嵌入 `Model` 的队列表执行 `ALTER TABLE <表> ADD COLUMN last_error_message TEXT NULL, ADD COLUMN last_error_at TIMESTAMP NULL;`（简单模式也可调用 `SimpleRepo.Migrate`）；旧版本不读写这两列，可以先迁移再滚动升级。业务模型自己的字段不能再使用这两个列名。
- **Worker 日志开始输出 Handler 错误原文**：`queue.task.retry_scheduled`、`queue.task.failed` 新增字段 `error.detail`，内容是本次执行的错误原文（超时时为 `context deadline exceeded: <Handler 返回的错误>`，panic 时为 panic 值与调用栈），按字符边界截断到 4096 字节；此前只记录受控分类 `error`（cause）。Handler panic 时 `queue.execute` span 的异常事件也由固定文本改为带 panic 值与调用栈。Handler 返回给框架的错误不应包含密钥等不能进日志的数据。

### 新增

- **队列记录每次执行失败的错误原因**：新增 `queue.ErrorRecorder` 可选接口与 `queue.ExecutionError`、`queue.MaxErrorMessageBytes`；Store 实现时 Worker 在重试排期和失败归档的同一次状态写入中保存错误原文与时间，下一次失败覆盖，确认成功与人工 Retry 不清除。`TaskSummary`（运维 List/Get）、`FailedTask`（`Store.Failed`、`OnFailed` 事件）新增 `LastError`、`LastErrorAt`。数据库 Store 通过新的可选 `database.ErrorRepo` 支持，框架 gorm Repo 已实现；`database.TaskRecord` 新增 `LastError`、`LastErrorAt`。Redis Store 与未实现 `ErrorRepo` 的自定义 Repo 行为不变，错误只出现在日志中。

<!-- changelog:auto:start -->
### 提交记录

> 由 `make changelog` 按 Git tag 生成，请勿手改本块。

**新增**

- ⚠️ 不兼容：**queue**：record the error message of each failed execution（`57c742b`）

**文档**

- **changelog**：prepare v2.12.0 release notes（`d1d2f0e`）
<!-- changelog:auto:end -->

## v2.11.1（2026-11-08）

### 升级风险

- **配置热更新改为按来源顺序整体重放**：此前每个来源各自把更新合并到当前配置之上，排在前面的来源（例如基础 yaml 被 `touch`、IDE 保存或 ConfigMap 挂载触发文件事件）重载后会覆盖后面 `-conf` 文件和 Consul 的值，直到下一次变化。现在任一来源更新时，按原顺序把全部来源的最近快照重新合并，后面的来源始终优先；内容与上次完全相同的更新（只改 mtime 的文件事件、内容未变的 Consul 快照）不再触发合并和 `config changed`。高优先级来源删除某个键后，若低优先级来源仍有该键，会恢复为低优先级的值（此前保留旧值）。某个来源的新内容无法解码时整次合并被拒绝、保持上一份配置，该来源修复前其他来源的更新也会暂缓，修复后一并生效（此前只拒绝出错的来源）。来源 watcher 的非取消错误改记 `config.watch.failed` 后 1s 重试。

<!-- changelog:auto:start -->
### 提交记录

> 由 `make changelog` 按 Git tag 生成，请勿手改本块。

**修复**

- **config**：re-merge all sources in order on any source reload（`df4faee`）

**文档**

- **changelog**：prepare v2.11.1 release notes（`c048ba3`）
<!-- changelog:auto:end -->

## v2.11.0（2026-11-08）

### 升级风险

- **数据库指标去掉服务身份常量标签**：`go_sql_*`（连接池）与 `database_sql_*`（GORM 操作）不再带 `service_name`、`service_instance_id`、`service_version`，只保留 `db_name`、`operation`、`result` 与 `database.metrics.labels`。`service_instance_id` 每个进程不同，原先每次重启或发布都会换一整套序列、曲线在发布前后断开。按这三个标签筛选或分组的查询、面板和告警需改用采集侧的 `app` / `pod`；`database.metrics.labels` 现在允许使用这三个名字。
- **`pod:app:info` 改以 `kube_pod_labels` 为准**：Pod 到应用的映射取 kube-state-metrics 的 `label_app_kubernetes_io_name`，持续 CrashLoopBackOff、从未上报 `app_ready` 的 Pod 也能关联到应用，`app_container:*` 重启 / OOM 规则不再漏掉它们；该 Pod 没有这个标签时退回原来的近 1h `app_ready`。需要在 kube-state-metrics 的 `metricLabelsAllowlist` 增加 `pods=[app.kubernetes.io/name]`（示例 values 已更新），未放开时行为与原来相同。放开后覆盖所有带该标签的 Pod，不再只限 Foundation 应用；Pod 标签与应用指标 `app` 不一致时以 Pod 标签为准。
- **Job 任务名标签改为 `job_name`，不再上报 `job`**：原标签 `job` 与 Prometheus 采集任务标签冲突，抓取后被改名为 `exported_job`。`job_runs_total`、`job_duration_seconds`、`job_running`、`job_triggers_skipped_total`、`job_pending`、`job_wait_duration_seconds` 现在只带 `job_name`，查询 `exported_job` 的面板、告警与 Alertmanager 路由 / 静默需改为 `job_name`。Foundation 面板与规则已改用 `job_name`；`FoundationJobFailure` 告警标签由 `exported_job` 变为 `job_name`，规则用 `label_replace` 从旧版本应用的 `exported_job` 补齐；v2.10.1 及以前的应用在 Foundation 面板上任务名显示为空。Pushgateway 推送仍会把业务指标自带的 `job` 标签改为 `exported_job`。
- **低频计数器启动时初始化为 0**：Queue Worker 启动时写入 `queue_consumer_runtime_failures_total`、`queue_consumer_retries_total`、`queue_consumer_failed_tasks_total`，Kafka ConsumerRuntime 启动时写入 `kafka_consumer_runtime_failures_total`、`kafka_consumer_retries_total`（配置死信时还有 `kafka_consumer_dead_letters_total`），Job Manager 为每个任务写入 `job_runs_total{status="success|failure"}` 与 `job_running` 的 0 值。从未发生时由“无数据”变为 0，`increase(...) > 0` 类告警不再漏掉第一次；按“序列是否存在”判断是否发生过的查询需改为判断取值。

<!-- changelog:auto:start -->
### 提交记录

> 由 `make changelog` 按 Git tag 生成，请勿手改本块。

**新增**

- ⚠️ 不兼容：**metrics**：fix database identity labels, job label conflict, pod app mapping and zero counters（`4ea2179`）

**文档**

- **changelog**：prepare v2.11.0 release notes（`fe70340`）
<!-- changelog:auto:end -->

## v2.10.1（2026-11-03）

### 升级风险

- **框架端点成功请求的访问日志降为 DEBUG**：`grpc.health.v1.Health`、gRPC 反射、channelz 与 `kratos.api.Metadata` 的服务端 `server.request.completed` 在成功时改为 DEBUG，Consul gRPC 健康检查不再按秒刷 INFO 日志；失败仍按 INFO 输出。依赖 INFO 级健康检查访问日志的排查或告警需改用 DEBUG 级别或 `server_framework_requests_*` 指标。

### Added

- **servicename**：`IsFrameworkOperation`，按 gRPC operation（`/pkg.Service/Method`）判断是否为框架服务。

<!-- changelog:auto:start -->
### 提交记录

> 由 `make changelog` 按 Git tag 生成，请勿手改本块。

**修复**

- **logging**：log successful framework endpoint requests at debug（`3fed58d`）

**文档**

- **changelog**：prepare v2.10.1 release notes（`566fdd8`）
- **changelog**：refresh commit records after v2.10.0（`4aeac9d`）
<!-- changelog:auto:end -->

## v2.10.0（2026-10-29）

### 升级风险

- **队列 Worker 停机改为排空式**：`Worker.Stop` 不再立即取消在途 Handler，而是停止领取并等待其完成和确认；Stop 的 ctx 截止前一个 `StorageTimeout` 仍未完成时才取消 Handler，并立即释放任务供重新领取（原为等待租约到期）。应用停机耗时可能变长，最长到 `app.stop_timeout`；依赖“停机立即取消 Handler”的业务需确认 `app.stop_timeout` 与部署终止宽限期足够覆盖最长任务。新增日志 `WARN queue.worker.drain_aborted`。
- **Cron 停机改为排空式**：`job.Manager.Stop` 不再立即取消正在执行的 Cron 调用，而是停止触发、放弃 Delay 等待中的调用，并等待已准入的调用完成；Stop 的 ctx 截止前 `min(1s, 剩余预算/2)` 仍未完成时才取消。应用停机耗时可能变长，最长到 `app.stop_timeout`；Once 和 Daemon 仍立即取消。新增日志 `WARN job.cron.drain_aborted` 与跳过原因 `job_triggers_skipped_total{reason="stopping"}`。
- **WebSocket 停机先取消连接 Context**：停机时连接 Context 在发送 1001 之前取消（原为与关闭同时），在途 `OnMessage` 会更早观察到取消。

### Added

- **server**：`OnShutdownHandler`，停机关闭连接前回调，连接 Context 已取消但仍可发送最后的消息，返回后再发送 1001 Going Away。
- **server**：`WebSocketConfig.WriteTimeout`，单次 `Send` 写入超时，0 保持默认 1s。

<!-- changelog:auto:start -->
### 提交记录

> 由 `make changelog` 按 Git tag 生成，请勿手改本块。

**新增**

- **server**：configurable WebSocket write timeout（`351081d`）
- ⚠️ 不兼容：**job**：drain running cron calls on shutdown（`1b38c48`）
- ⚠️ 不兼容：**queue,server**：drain workers and notify WebSocket clients on shutdown（`9da96cc`）

**修复**

- **server**：skip OnShutdown for connections already closing（`ab62010`）

**文档**

- **changelog**：refresh v2.10.0 release notes（`9fdc4f9`）
- **changelog**：prepare v2.10.0 release notes（`9d5ebec`）
- **changelog**：refresh commit records after v2.9.0（`7d35a48`）
<!-- changelog:auto:end -->

## v2.9.0（2026-10-29）

### 升级风险

- **框架端点不再计入 `server_requests_*`**：`grpc.health.v1.Health`、gRPC 反射、channelz 与 `kratos.api.Metadata` 的请求改记到 `server_framework_requests_code_total` / `server_framework_requests_seconds`，标签相同。Consul gRPC 健康检查等探测流量不再抬高业务 QPS、拉低延迟分位数和稀释错误率；依赖这些请求的自定义面板或告警需改查新指标，升级后业务 QPS 会下降、错误率与 P95 可能上升，属于口径修正。
- **规则不再识别 `pod_name`**：`FoundationAppNotReady` 与 `app:readiness:ready` 直接按 `pod` 标签区分实例，不再把 `pod_name` 补成 `pod`。只附加 `pod_name` 的采集配置（如 ACK 托管 Prometheus 默认）须增加 `pod` 标签，否则同一应用的实例会被并成一组。

### Added

- **observability**：`foundation-container` 规则组，把 cAdvisor 与 kube-state-metrics 的容器 CPU、限流、内存、request/limit、重启与 OOM 按 `app` 预聚合，见 [告警规则](https://github.com/jaggerzhuang1994/kratos-foundation/blob/v2.21.0/observability/alerts.md#容器资源)。

<!-- changelog:auto:start -->
### 提交记录

> 由 `make changelog` 按 Git tag 生成，请勿手改本块。

**新增**

- ⚠️ 不兼容：**observability**：split framework endpoint metrics and add container resource rules（`0671276`）

**文档**

- **changelog**：prepare v2.9.0 release notes（`d5cc05a`）
- **changelog**：refresh commit records after v2.8.0（`9603aca`）
<!-- changelog:auto:end -->

## v2.8.0（2026-10-27）

### 升级风险

- **Consul 注册的 gRPC 端点改用 gRPC 健康检查**：原 TCP 检查改为由 Consul 调用实例的 `grpc.health.v1.Health/Check`，结果与 `/readyz` 一致。应用未就绪、停机中或 readiness 依赖检查失败时，实例在 Consul 中为 critical，服务发现不再返回它；readiness 检查中只应保留“缺少它整个服务都不可用”的依赖。启用心跳时该检查不参与自动注销，依赖恢复后实例立即重新可见。需要旧行为时设置 `registry.instances.<name>.options.registry.disable_grpc_health_check: true`。业务自行注册 gRPC 健康服务（`server.grpc.custom_health`）时，Consul 结果取决于业务实现。
- **Consul 健康检查与心跳默认间隔由 10s 改为 5s**：TTL 随之由 20s 改为 10s，Consul agent 收到的心跳与检查请求加倍；端点检查默认连续失败 2 次才判定 critical（`failures_before_critical`，原为 1 次）。显式配置 `healthcheck_internal` 的应用不受影响。

### Added

- **registry/consul**：`options.registry.disable_grpc_health_check` 与 `options.registry.failures_before_critical`。
- **database**：`database.PrimaryCheck(manager, connection)`，在主库执行 `SELECT 1` 的就绪检查函数，由业务在 bootstrap 中通过 `spec.Health().Checks` 按需注册。

<!-- changelog:auto:start -->
### 提交记录

> 由 `make changelog` 按 Git tag 生成，请勿手改本块。

**新增**

- **database**：add PrimaryCheck readiness check for the primary database（`c2c0741`）
- ⚠️ 不兼容：**registry/consul**：follow readiness with a gRPC health check（`1151528`）

**文档**

- **changelog**：prepare v2.8.0 release notes（`ef73678`）
- **changelog**：note versioned plugin releases for v2.7.0（`68e2f90`）

**其他**

- ⚠️ 不兼容：**plugins**：add /v2 module suffix for versioned plugin releases（`ded9774`）
- **client-v2**：depend on kratos-foundation v2.7.0（`d70d8b0`）
<!-- changelog:auto:end -->

## v2.7.0（2026-10-27）

### 升级风险

- **服务改为按服务名注册**：注册中心的服务名由 Server 实际承载的 proto 服务推导（proto 所在目录名），不再使用 `APP_NAME` / 可执行文件名；每个服务名只挂载承载它的端点，未在 proto 声明的手写路由等入口归入应用名并告警。Queue、Cron 等不承载业务服务的进程不再注册。客户端按同一规则解析，按目录名约定（`api/<service_name>/*.proto` 与二进制同名）的项目名字不变。
- **删除 `app.endpoints` 与 `app.Spec.AddEndpoints` / `bootstrap.Spec.AddEndpoints`**：注册端点只来自 Server 的 Endpointer，对外地址与监听地址不同时改用 `server.http.endpoint` / `server.grpc.endpoint`。`app.metadata`、`app.registry` 的字段编号随之调整，配置按字段名解析不受影响；残留的 `app.endpoints` 被忽略。
- **删除服务选项 `kratos_foundation_client.client_name` 及 `kratos_foundation_client/client.proto`**：服务名只由 proto 所在目录推导（顶层文件取文件名），客户端插件与服务注册共用同一规则；import 该文件的 proto 需删除 import 与选项后重新生成，连接名不同时用 `NewXxxWithConnName` 指定。
- **proto 位于 `v1`、`v2beta1` 这类版本目录时客户端生成与服务注册失败**：版本目录名无法区分服务，需改为 `api/<service_name>/*.proto` 布局。
- **管理端口运行时实现 `Endpointer`**：`server.Runtime.ManagementServers()` 的运行时改为公布端点并声明 `app.RegistrationExempt`，App 不注册它们；自行组装、直接按 `Endpointer` 收集注册地址的代码需同时判断 `RegistrationExempt`。
- **生成器子模块改为 `/v2` 模块路径并按版本发布**：`protoc-gen-jsonschema`、`protoc-gen-kratos-foundation-errors-v2`、`protoc-gen-kratos-foundation-client-v2` 的模块路径追加 `/v2`，以子模块 tag `cmd/<plugin>/v2.7.0` 发布（提交 `ded9774`，晚于根模块 tag，提交记录列在后续版本），安装改为 `go install github.com/jaggerzhuang1994/kratos-foundation/cmd/<plugin>/v2@v2.7.0`，二进制名不变。按提交号安装不可用；引用旧路径 `cmd/protoc-gen-jsonschema/...` 的项目保持原伪版本，不会被自动升级。

### Added

- `pkg/servicename`：proto service 到服务名的唯一推导规则（目录名 → 文件名 → Go 包名，版本名报错），客户端插件、服务注册与网关共用；`IsFramework` 识别健康检查、反射、channelz 与 `kratos.api.Metadata`。
- 按服务名注册多个实例：一个进程承载多个服务名时分别注册，实例元数据带 `app_name` / `process_id`；任一实例注册失败时整体回滚。见 [注册名与端点](pkg/app/README.md#注册名与端点)。
- `server.HandleMethod(fullMethod, handler)` 与 `HTTPBuilder.WebSocketMethod` / `WebSocketMethodWithConfig`：按 proto 方法全名挂载手写 HTTP 处理器与 WebSocket 端点，method、path 取自 `google.api.http`，operation 为方法全名，路由随 proto 声明保持一致并归入对应服务名。WebSocket 方法须为只声明一条 GET 规则的流式 rpc；其 service 同时注册到 gRPC 时输出 WARN `server.websocket.grpc_conflict`。见 [按 proto 声明挂载](pkg/server/README.md#按-proto-声明挂载)。
- `app.ServiceNamer` / `app.RegistrationExempt`：Runtime 汇报承载的服务名、声明不参与服务注册的可选接口；`server.Runtime` 的业务 HTTP/gRPC Server 按路由与已注册服务收集服务名，见 [服务名收集](pkg/server/README.md#服务名收集)。

<!-- changelog:auto:start -->
### 提交记录

> 由 `make changelog` 按 Git tag 生成，请勿手改本块。

**新增**

- **server**：mount handwritten HTTP and WebSocket endpoints by proto method（`f0b2197`）
- ⚠️ 不兼容：**app**：register services by name instead of application name（`10bc684`）
- **server**：report service names served by HTTP and gRPC servers（`b9fbc47`）
- ⚠️ 不兼容：**servicename**：derive service names only from the proto directory（`0f6f795`）

**文档**

- **changelog**：prepare v2.7.0 release notes（`b8d5987`）
- explain service-name registration in the demo and minimal example（`7668705`）
<!-- changelog:auto:end -->

## v2.6.0（2026-10-27）

### 升级风险

- **`/metrics` 与健康检查默认改到独立管理端口 `0.0.0.0:8001`**：`server.http.metrics.addr` / `health.addr` 省略时不再挂在业务 HTTP 上（此前默认复用业务端口，`/metrics` 会随业务端口对外暴露），与业务部署模板的 management 端口一致；业务 HTTP 关闭的 Worker 也默认有健康检查与指标端点。仍需挂在业务端口的应用把两项显式设为 `""`；K8s 探针与 ServiceMonitor 指向 8001。
- **业务 HTTP 默认限制请求体 32 MiB**：超过返回 413 `REQUEST_BODY_TOO_LARGE`。文件上传等大请求在 `server.http.request_body.routes` 中按路径放大或设为 0（不限制）。
- **SQL 日志默认隐去参数值（prod / 未开调试的 pre）**：`database.gorm.logger.parameterized_queries` 未配置时按环境取默认值，与错误堆栈的诊断出口约束一致；local/dev/test 仍记录完整 SQL。需要生产完整参数的排查显式设为 `false`。
- **事务内不能再切换数据库连接**：同一 Manager 的事务 Context 中用 `database.UseConnection` 选择另一个已存在连接（含在其上嵌套 `Transaction`）返回 `database.ErrConnectionInTransaction`；此前会静默沿用事务所在连接，把数据写进错误的库。选择事务所在连接仍复用事务。依赖旧行为的代码需改为在事务外访问其他连接。
- **gRPC 服务端默认放宽 keepalive 检测**：允许客户端最短 10s 一次 ping，且允许无活动 RPC 时 ping（gRPC 原生为 5min 且需活动流），可用 `server.grpc.keepalive_min_time` / `keepalive_permit_without_stream` 调整。业务自行传入 Kratos `grpc.Options` 会整体替换该设置。
- **Queue Worker 遇到存储故障不再退出**：领取、确认、释放、失败持久化时的数据库或 Redis 故障（断连、`storage_timeout` 超时、主从切换、损坏记录）改为在循环内按 500ms 起倍增、上限 30s 退避重试，记录 `WARN queue.storage.retrying`，恢复后记录 `INFO queue.storage.recovered`；此前会记录 `ERROR queue.storage.failed` 并让整个应用停机重启。`queue_consumer_runtime_failures_total` 仍按每次故障累加，FoundationQueueRuntimeFailure 告警口径不变；依赖“存储故障即重启 Pod”的部署需改为按该告警处理。Store 返回不满足契约的领取结果仍会退出。

### Added

- 业务 HTTP Server 默认 `server.http.read_header_timeout` 10s 与 `idle_timeout` 120s（Kratos 原生不设连接级超时，存在慢速请求头占用连接的风险），可配置。
- 业务 HTTP 请求体上限 `server.http.request_body`：默认 32 MiB，`routes` 按精确 path 或最长 prefix 覆盖（文件上传接口放大，0 表示不限制）；声明长度超限直接 413，分块传输在读取时截断，Bind 与业务读取超限都返回 413 `REQUEST_BODY_TOO_LARGE`。WebSocket 升级请求与 gRPC 不受影响。
- `pkg/observability.Observability`：`queue.Observability` 与 `kafka.Observability` 改为它的类型别名，同一个值可直接传给 Queue、Kafka 与 Outbox，已有字面量与 `queue.NewObservability` 写法不变。
- `kafka.NewProducerWithObservability(factory, config, obs)`：一步创建带指标、链路与日志的 Producer，等价于 `NewProducer` + `NewManagedProducer`。
- `server.HandleRoute(method, path, operation, handler)`：注册经过 Foundation 服务端中间件链（恢复、截止时间、限流、日志、指标、链路、错误归一化）的手写 HTTP 路由，处理器通过 `*server.HTTPRequest` 取路径参数、查询参数与绑定请求体，返回值按服务器编码器输出。原生 `Route(...).GET/POST`、`HandleFunc`、`Handle`、`HandlePrefix` 保留，文档标注其不经过中间件。
- 开启重试的客户端额外上报逻辑调用指标 `client_calls_code_total` / `client_calls_seconds`（重试结束后记一次最终结果与总耗时），新增预聚合 `app_downstream:client_calls:rate5m`、`app_downstream:client_call_errors:rate5m`、`app_downstream:client_calls_seconds_bucket:rate5m`（未上报时退回尝试级）；平台总览与网关详情的按下游表格并列“尝试 5xx”与“调用 5xx（重试后）”。
- `totp.Authenticator.Verify` / `VerifyAt`：验证成功时返回匹配的时间步，供认证服务持久化最后一次成功的时间步以防重放；`Authenticate` / `AuthenticateAt` 不变。
- `database.AutoMigrate(ctx, manager, models...)`：固定在主库迁移，配置 `read_replicas` 时不会因 Migrator 的存在性检查落到副本而重复建表。
- `bootstrap.Spec.HTTP()` / `GRPC()`，与 `server.Spec` 命名一致；原 `Http()` / `Grpc()` 保留为兼容别名。
- `client.AcquireHTTP` / `client.AcquireGRPC`：按协议租用客户端，只返回一个客户端，协议与配置不符时返回 `client.ErrProtocolMismatch`；`Factory.AcquireClient` 不变。
- `job.WithClusterLock(locker, key, ttl)`：Cron 在共享同一 `lock.Locker` 的多个副本间每次触发只执行一次；未取得租约的实例跳过本轮（`job_triggers_skipped_total{reason="cluster_locked"}`），执行期间每 ttl/3 续租，续租失败取消本次执行，执行结束后租约保留到 TTL 过期以吸收时钟偏差。见 [集群单例](pkg/job/README.md#集群单例)。
- 客户端失败重试 `client.clients.<name>.retry`（默认关闭）：只重试 503 / gRPC Unavailable，HTTP 只重放 GET/HEAD/OPTIONS，gRPC 只重试 `operations` 列出的方法，倍增退避带抖动并受截止时间约束。见 [失败重试](pkg/client/README.md#失败重试)。
- gRPC 客户端 keepalive `client.clients.<name>.grpc.keepalive_time` / `keepalive_timeout` / `keepalive_permit_without_stream`，按需开启。
- Queue 执行期间续租 `WorkerConfig.RenewLease` 与可选接口 `queue.LeaseRenewer`（Redis Store、数据库 Store 均支持，自定义数据库 Repo 实现 `database.LeaseRepo`）：长任务可用短租约，崩溃后一个租约内即被重新领取；租约已被他人取得时取消 Handler。
- 管理端口 pprof `server.http.pprof`（默认关闭），只能挂在独立管理监听上，落到业务监听时启动失败。
- 延迟 SLO 消耗率告警 `FoundationLatencySLOBurnRateCritical` / `Warning`：默认 99% 请求在 1s 内（预算 `foundation:slo_latency_budget:ratio`），慢请求比例 `app:server_slow_ratio:rate5m…3d`，窗口与倍数同可用性 SLO；平台总览健康表新增 1h 可用性与延迟消耗率列。
- 单个下游告警 `FoundationDownstreamHighErrorRate`（5xx >5%）与 `FoundationDownstreamHighLatency`（P99 >1s），复用 `app_downstream:*` 预聚合。
- `log_events_total{event}`（`bootstrap.NewMetricsBootstrap` 注册，`log.SetEventCounter` 提供钩子）：WARN 及以上、事件名以 `.rejected` / `.panicked` / `.panic.recovered` 结尾的日志在级别过滤前计数；新增告警 `FoundationPanicRecovered`、`FoundationConfigRejected`（首次出现的计数器也会告警）。
- Alertmanager 分组、路由与抑制示例 [alertmanager.example.yaml](https://github.com/jaggerzhuang1994/kratos-foundation/blob/v2.21.0/observability/alertmanager/alertmanager.example.yaml)，`make test-observability` 用 amtool 校验配置与路由。
- 可用性 SLO 多窗口多消耗率告警 `FoundationSLOBurnRateCritical`（1h/5m 14.4 倍、6h/30m 6 倍）与 `FoundationSLOBurnRateWarning`（1d/2h 3 倍、3d/6h 1 倍），默认 SLO 99.9%，由 `foundation:slo_error_budget:ratio` 调整；新增 `app:server_error_ratio:rate5m…3d` 预聚合及规则测试。见 [可用性 SLO 消耗率告警](https://github.com/jaggerzhuang1994/kratos-foundation/blob/v2.21.0/observability/alerts.md#可用性-slo-消耗率告警)。
- 数据库只读副本 `database.connections.<name>.read_replicas`：事务外查询随机分发到副本，写入、事务、锁定读与 `database.UsePrimary(ctx)` 走主库；副本沿用连接的驱动、GORM、AES 与池参数（池参数一起热更新），连接池指标以 `<连接名>/replica-<序号>` 单独上报。数据库 Queue 仓储固定读写主库。见 [只读副本](pkg/database/README.md#只读副本)。
- `pkg/kafka/outbox`：Kafka 事务外盒，`Write` 在业务数据库事务内写待发消息，`Relay`（queue.Worker）提交后经 ManagedProducer 发布，至少一次、消息 ID 等于外盒 ID；复用数据库 Queue 的租约、重试、失败归档与 SKIP LOCKED 领取。见 [pkg/kafka/outbox](pkg/kafka/outbox/README.md)。
- `pkg/cache`：基于 Redis 的旁路缓存，进程内同 key 回源合并（singleflight）、TTL 抖动、可选空值缓存，经 `Config.Metrics` 复用 `metrics.CacheMetrics`。见 [pkg/cache](pkg/cache/README.md)。
- `queue.FailureCorruptPayload`：数据库 Queue 的失败列表把正文损坏的行按该分类返回（只含 ID 与时间），不再让整个列表报错。

### Changed

- `FoundationDownstreamHighErrorRate` / `FoundationDownstreamHighLatency` 改按逻辑调用（重试后）统计：重试兜住的失败不再告警，延迟包含重试与退避；未开启重试的客户端口径不变。
- 业务 HTTP 端口不再暴露 `/debug/pprof`：Kratos 把未匹配路由交给 `http.DefaultServeMux`，任何依赖导入 `net/http/pprof` 都会在业务端口上暴露剖析端点；现保留 DefaultServeMux 回退但对 `/debug/pprof` 返回 404，剖析改用 `server.http.pprof` 挂在管理端口。依赖业务端口 pprof 的部署需改用管理端口。
- Queue `WorkerConfig` 时长约束校验失败时，错误说明违反的具体约束与实际值（此前只有 `invalid queue worker concurrency or timing configuration`）。
- 数据库 Queue（`contrib/queue/database/gorm`）在 MySQL 8.0.1+ / MariaDB 10.6+ 上改用短事务内按主键 `FOR UPDATE SKIP LOCKED` 领取：并发 Worker 各自锁定不同候选，不再争抢最早的同一行。MySQL 8.4 上 8 并发领取 200 个积压任务的空领取从 1335 次降到个位数。SQLite 与不支持 SKIP LOCKED 的版本保持原条件更新方式；首次领取时读取一次 `SELECT VERSION()`。

### Fixed

- **gRPC 流式接口的 panic 会终止进程**：Kratos 的流拦截器不把中间件链套在流处理器外，grpc-go 也不恢复处理器 panic。现登记最外层恢复拦截器，把 panic 恢复为 500 `UNKNOWN` 并记录 `server.request.panic.recovered`；同时修正多个流拦截器逐个登记时互相替换的问题（Kratos `grpc.StreamInterceptor` 每次调用整体替换）。业务再传入 `grpc.StreamInterceptor` 仍会整体替换框架的流拦截器。
- 后台协程中的业务代码 panic 不再终止进程：`utils.Parallel*` 任务 panic 转为包装 `utils.ErrTaskPanicked` 的错误；配置轮询中自定义配置源 panic 时保留上一份快照（`config.poll.panicked`）；Job `ErrorHandler` panic 只记录 `job.error_handler.panicked`；直接调用 `kafka.Consumer.Consume` 时 DeliveryHandler panic 转为 Consume 错误，未提交记录下次重放；客户端后台构建 panic 转为构建失败；Server 停机附加动作 panic 转为停止错误。
- `cache.Cache.Get` 的回源函数 panic 时不再让进程崩溃（singleflight 会在独立协程中重新 panic），改为在每个等待的调用方协程中以原值重新 panic，由请求、任务或队列的恢复中间件处理。
- 数据库 Queue 的 SKIP LOCKED 探测把上报 MySQL 8 版本号的 TiDB 视为不支持，沿用条件更新领取。
- 告警 FoundationAppNotReady 与预聚合 `app:readiness:ready` 在按实例分组前把 `pod_name`（ACK 默认采集标签）补成 `pod`；此前只有 `pod_name` 时所有实例被并成一组，单个实例未就绪会被其他实例掩盖。

<!-- changelog:auto:start -->
### 提交记录

> 由 `make changelog` 按 Git tag 生成，请勿手改本块。

**新增**

- **server,client**：add HandleRoute and call-level downstream metrics（`9d00186`）
- ⚠️ 不兼容：**server**：管理端点默认独立端口 8001；业务 HTTP 默认请求体上限 32 MiB（`aff0f81`）
- **database**：SQL 日志按环境默认隐去参数；database.AutoMigrate 固定走主库（`34ed93e`）
- **observability**：延迟 SLO、单下游、panic 与配置拒绝告警及 Alertmanager 示例（`0237038`）
- **log**：log_events_total 统计 panic 恢复与配置拒绝事件（`8677f5a`）
- **database**：只读副本 read_replicas 与 UsePrimary（`35792a5`）
- **kafka**：事务外盒 pkg/kafka/outbox（`7c9fb3a`）
- **observability**：可用性 SLO 多窗口多消耗率告警（`a9b316d`）
- **cache**：基于 Redis 的旁路缓存，进程内回源合并、TTL 抖动与空值缓存（`530a46a`）
- **server**：管理端口 pprof；CHANGELOG 记录计划中的改动（`e7b2f13`）
- **queue**：执行期间续租（WorkerConfig.RenewLease）（`42190e5`）
- **client**：失败重试与 gRPC keepalive；服务端默认放宽 keepalive 检测（`206cbac`）
- **job**：WithClusterLock 让 Cron 在多副本间每次触发只执行一次（`945fb18`）

**修复**

- recover panics in gRPC streams and background goroutines（`7ad0728`）
- harden cache load panics, TiDB claim probe; add totp.VerifyAt（`01f80de`）
- **observability**：延迟 SLO 匹配 Prometheus 3 规范后的 le；告警说明映射覆盖全部告警（`66ac1e6`）
- **server**：业务端口屏蔽 DefaultServeMux 上的 pprof；默认连接级超时（`274a048`）
- 拒绝事务内切换数据库连接；失败任务列表不再被损坏行中断（`bd42260`）
- **queue**：retry transient storage errors, SKIP LOCKED claims on MySQL, pod_name-aware rules（`a8896e8`）

**重构**

- 统一 Observability 类型；kafka.NewProducerWithObservability 一步创建受管 Producer（`64ac458`）
- **bootstrap**：Spec.HTTP()/GRPC() 与 server.Spec 命名一致，Http()/Grpc() 保留为兼容别名（`f5baf65`）
- 易用性修正——Worker 配置报错说明约束、cache 指标改为 Config 字段、按协议租用客户端（`1aadeac`）

**文档**

- **changelog**：refresh v2.6.0 commit list（`0b32d2a`）
- **changelog**：prepare v2.6.0 release notes（`bc2f1ec`）
- **outbox**：stress that Write must run inside the business transaction（`ae35c53`）
- CHANGELOG 记录管理端口、请求体上限、SQL 参数等默认值变化；演示改用新接口（`eb35724`）

**测试**

- **demo**：演示缓存、事务外盒、只读副本、Cron 集群锁、续租、重试、pprof、SLO 与配置拒绝（`9dca4a8`）
- **database**：检查副本外部测试的连接关闭错误（`890bdf6`）
<!-- changelog:auto:end -->

## v2.5.0（2026-10-26）

本版本包含不兼容变更，升级前逐项确认“升级风险”；接入步骤见 [MIGRATION.md](MIGRATION.md)。

### 升级风险

- **最低 Go 版本升至 1.26**：根模块改为 `go 1.26.0`（Go 1.25 已停止安全更新，且修复 HTTP/2 服务端漏洞的 `golang.org/x/net` v0.60+ 要求 Go 1.26），依赖本框架的服务需使用 Go 1.26+ 构建。标准库漏洞只能由工具链修复，构建镜像与 CI 应使用 go1.26.10+ 或 go1.27.3+；仓库自身通过 `toolchain go1.26.10` 固定开发工具链。
- **应用类型由 `*kratos.App` 改为 `*app.App`**：App 自行实现 Run/Stop 生命周期，不再包装 `kratos.App`。`bootstrap.NewKratosApp` 更名为 `bootstrap.NewApp`；业务 injector 的返回类型改为 `*app.App` 后重新执行 `wire`，`main` 中的 `app.Run()` 不变。`bootstrap.NewMetricsBootstrap` 签名改为 `(spec, meter, pusher *metrics.Pusher, logger log.Logger) (MetricsBootstrap, error)`：使用 `BaseProviderSet` 只需重新生成；显式列出 provider 的 injector 需加入 `metrics.NewPusher`。`*app.App` 实现 `kratos.AppInfo`，`kratos.FromContext` 仍可读取身份。
- **生产环境不再返回错误堆栈**：HTTP 响应 metadata 与 gRPC `ErrorInfo` 中的 `err_stack` 仅在 `env.ExposeDiagnostics()` 为 true 时携带（local/dev/test 始终、pre 需 `APP_DEBUG=true`、prod 一律不带）。依赖跨服务远端堆栈排障的 prod 场景需改用服务端日志。见 [诊断出口环境约束](pkg/errors/README.md#诊断出口环境约束)。
- **gRPC 健康检查改为跟随应用就绪**：默认注册的 `grpc.health.v1.Health` 不再在 Server 启动后立即报 `SERVING`。空服务名与已注册业务服务名在应用就绪、未停机且 readiness 依赖检查通过时才返回 `SERVING`（`Watch` 只看就绪与停机，不跑依赖检查）；服务名 `liveness` 恒为 `SERVING`。影响与迁移：
  - Kratos gRPC 客户端默认开启客户端健康检查（`Watch` 空服务名），启动钩子完成前不再把流量发往新实例，进入停机后 1s 内摘流，随后 `stop_delay` 内完成切换；无需改动。需要旧行为的调用方可用 `kratosgrpc.WithHealthCheck(false)`。
  - 使用 K8s 原生 gRPC 探针时，liveness 须改为 `grpc: {port: <grpc>, service: liveness}`；仍用空服务名会在依赖检查失败时判定存活失败并反复重启 Pod。readiness 使用空服务名，`timeoutSeconds` 应大于 `server.http.health.timeout`。框架此前提供的部署示例使用 HTTP 探针，不受影响。
  - 已通过 `custom_health: true` 或自行注册健康服务的业务保持原实现。
- **日志事件、文案与字段统一**：全框架日志按 [日志格式约定](AGENTS.md#4-日志与可观测性) 收敛，msg 改为小写“主语+结果”短语（如 `servers assembled`、`client config rejected; keeping previous`），由 `TestFrameworkLogConventions` 持续校验。依赖下列旧名的告警、看板或检索需同步调整：

  | 旧 | 新 |
  | --- | --- |
  | `kafka.consume.retry` / `kafka.consume.failed` / `kafka.consume.dead_lettered` | `kafka.message.retry_scheduled` / `kafka.message.failed` / `kafka.message.dead_lettered` |
  | `queue.retry.scheduled` | `queue.task.retry_scheduled` |
  | `queue.consumer.disabled` | `queue.worker.disabled` |
  | `server.middleware.update.rejected` | `server.middleware.rejected` |
  | `registry.consul.discovery.retry` / `registry.consul.heartbeat.retry` | `registry.consul.discovery.retrying` / `registry.consul.heartbeat.retrying` |
  | Kafka 日志字段 `kafka.destination` / `kafka.consumer` / `kafka.dead_letter_destination` / `kafka.error` | `destination` / `consumer` / `dead_letter_destination` / `reason` |
  | Queue 日志字段 `cause` | `error` |
  | 访问日志 `kind` / `latency`（字符串） | `transport` / `duration`（Duration） |
  | 移除恒定或冗余字段 | `server.middleware.*` 的 `config_key`、`server.readiness.changed` 的 `transport`、错误边界日志的 `endpoint`、`server.listener.cleanup.failed` 的 `transport`/`management_listeners` |

  `consul.client.probing` 由 INFO 降为 DEBUG；Kafka 指标标签不变。
- **配置热更新日志事件更名**：`config.watch` / `config.change`（每个订阅一条 INFO）改为每轮一条 INFO `config.snapshot.changed`（字段 `changed`，点分路径）及逐订阅 DEBUG `config.subscription.replayed` / `config.subscription.notified`；`config.loaded` 去掉冗余的 `source_count`。依赖旧事件名或 `changed_paths` 的告警与看板需同步调整。

### Added

- `app_ready` 指标（`bootstrap.NewMetricsBootstrap` 注册，签名改为返回 error）与 `/readyz`、gRPC 健康检查共用就绪状态，覆盖没有 HTTP 探针的 Worker、gRPC 服务、常驻进程；新增告警 `FoundationAppNotReady`、`FoundationAppUnavailable`。
- 监控模板新增 `foundation-records` recording rules（按 env/cluster/namespace/app 预聚合请求、错误、延迟桶、就绪、消费失败、Job 失败与最老就绪任务）、舰队总览面板 `foundation-fleet-overview`，服务总览首行新增 Foundation 应用就绪率；面板检查加载同一份规则文件做合成样本校验。
- gRPC 默认注册与应用就绪联动的 `grpc.health.v1.Health`（`custom_health` 或业务自行注册时让出），替代 Kratos 启动即报 SERVING 的内置实现；迁移见“升级风险”。
- App 恢复 Runtime `Start/Stop/AbortStartup` 中的 panic，记录 `app.runtime.panicked` 并统一停机（执行停止钩子与服务注销），不再直接崩溃。
- `env.ExposeDiagnostics()` 统一判断是否允许向调用方返回内部诊断，非法环境值按拒绝处理且不 panic。
- `server.middleware.updated` 增加 `changed` 字段，列出实际替换的中间件。
- `server_readiness_status` 指标：最近一次 readiness 判定（`/readyz` 或 gRPC `Check`，含依赖检查），1 就绪、0 未就绪，首次探测前不上报；监控模板新增 `app:readiness:ready` 预聚合，平台总览的“不可用 / 未全部就绪”与应用健康表据此计入依赖检查失败（`app_ready=1` 但已被 K8s 摘流量）的实例，告警口径不变。
- `appinfo.New` 支持环境变量 `APP_NAME` 覆盖应用名（默认仍为可执行文件名），用于同一二进制以多个角色部署时让日志、注册中心与指标的 `app` 区分角色。
- `test/demo/`：kind 本地集群 + kube-prometheus-stack 的多角色演示（HTTP 服务、网关、Cron、常驻进程、Queue/Kafka 消费、锁、缓存、一次性 Job），用框架真实组件产生指标，验证面板与告警。
- 可选 `metrics.push`（默认关闭）：一次性进程在应用结束（成功或失败）后的停止后钩子中，把与 `/metrics` 相同的实例 Registry 推送到 Pushgateway 一次；分组键只有 `job`（默认应用名），指标自身的 `job` 标签改为 `exported_job`，失败只记 WARN `metrics.push.failed` 且不改变退出码。新增 `metrics.NewPusher`（已加入 `BaseProviderSet`），`bootstrap.NewMetricsBootstrap` 签名增加 `pusher`、`logger`；显式列出 provider 的 injector 需加入 `metrics.NewPusher` 并重新执行 `wire`。见 [Metrics 推送](pkg/metrics/README.md#一次性进程推送到-pushgateway)。
- 监控模板新增 `foundation-kubernetes-jobs` 告警组（基于 kube-state-metrics）：`FoundationJobFailed`、`FoundationCronJobMissedSchedule`、`FoundationCronJobNoRecentSuccess`、`FoundationJobRunningTooLong`，及规则测试；`app` 标签需 kube-state-metrics `metricLabelsAllowlist` 放开 `app.kubernetes.io/name`，示例见 `observability/kubernetes/kube-prometheus-values.yaml`。

### Changed

- 系统信号与父 Context 取消从 `Run` 开始即转为统一停止，启动阶段收到 SIGTERM 也会执行停止钩子与启动前回滚。Runtime 的真实故障全部按发生顺序汇总返回（根因在前）。
- `app.StopPolicy` 在订阅通知时即时校验并记录 `app.stop_policy.updated`（新增 `previous`）/ `app.stop_policy.rejected`，解码失败也记为后者；不再输出 `version`。
- `config.NewHotReloadValue` 改为先加载初值再登记订阅，依赖 Manager 下一轮回放覆盖期间的更新。
- `database.WithSQLTxOptions(nil)` 表示驱动默认选项，嵌套事务可接受；`Transaction` 不再为 nil 回调或 nil 选项返回错误（编程错误直接 panic）。
- 日志热路径：caller 按调用地址缓存帧解析结果，字段过滤、module 归一化、格式化、去空与去重合并为一遍处理，输出内容不变；启用级别下单条日志开销约降低 6 倍。
- Client：已构建版本的 `AcquireClient` / release 走无锁分片计数快速路径，16 并发下约 6 倍吞吐，租约与退役语义不变。
- HTTP 监听、Queue Worker、Kafka ConsumerRuntime 与错误树判断改为共享的精简实现，外部行为不变。
- 生成器模块（`cmd/protoc-gen-*`）升级依赖：errors-v2 的 grpc 1.61→1.84、x/sys，jsonschema 的 x/text 0.22→0.43 等修复已知漏洞；client-v2 由已拆分前的 `google.golang.org/genproto` 改用 `genproto/googleapis/api`，依赖图从数十个模块降至 10 个。生成产物不变。errors-v2 仅导入 Kratos 的错误扩展定义，GO-2026-5471（`transport/http`）不可达。
- 仓库结构调整（不影响 Go API）：`deploy/` 拆分为 `observability/`（Grafana 面板、Prometheus 规则与接入说明）与 `test/`（本地可运行的外部服务测试、面板校验与演示环境）；`examples/` 只保留用法代码；`MIGRATION_V2.md` 精简为 [MIGRATION.md](MIGRATION.md)，删除 `PROJECT_VISION.md`、`PACKAGE_REVIEW.md`；开发工具通过 `make init` 安装到 `tools/` 并锁定版本，新增 `make help`、`make vulncheck`、`make changelog`。
- 依赖安全升级：grpc 1.84、OpenTelemetry 1.47（Prometheus exporter 0.69，导出的指标名与标签经比对不变）、golang.org/x/net 0.61、x/crypto 0.58、x/text、x/sys、pgx 5.11、ch-go 等升级到不受已知漏洞影响的版本，`govulncheck` 在 go1.26.10 下无可达漏洞。go-redis（9.23 在建连时新增 DNS 解析）、franz-go（1.22 改变主题重建与缓冲默认值）、fsnotify（1.10 在 macOS 下热重载偶发 bad file descriptor）均无已知漏洞，为避免行为变化暂保持原版本。剩余未修复公告：Kratos GO-2026-5471（`transport/http`，无上游修复，代码未调用受影响符号）与 x/crypto `openpgp` 包弃用公告（未导入）。
- Kafka `ManagedProducer` 发布失败的 WARN 日志增加 `error` 字段（如 `UNKNOWN_TOPIC_OR_PARTITION`、认证失败），franz-go 错误不含消息正文或 Header。
- Grafana 面板（演示环境实测后修正）：平台总览数据库 / Redis 实例表先按实例聚合，修复同一实例被拆成多行；当前告警表排除 Watchdog、InfoInhibitor 与 none/info 级别，显示说明与已持续时间；健康表按未就绪实例数降序；表格空单元格统一显示“—”，环境与集群列移到末尾；网关页变量由 `gateway` 改名为 `app` 并改为单选，服务详情跳转可直接带入应用，入口指标不再默认汇总所有有下游调用的应用；容器页 Running / Ready Pod 与容器总数不再计入已结束的 Job Pod；应用视图（Pod / 容器 / 实例）在已按命名空间分组的图例中不再重复命名空间；服务详情抓取状态时间线不再绘制重叠的值文本；面板检查新增“多查询合并表格不得使用保留 `__name__` 的裸选择器”。
- WebSocket 停机关闭与 HTTP `Shutdown` 并行执行、共享同一预算，卡住的 WebSocket 回调不再推迟 HTTP 停止接收新连接或挤占在途请求的优雅完成时间；停机关闭帧由 1000 改为 1001 Going Away（业务主动 `Close()` 仍为 1000），依赖关闭码判断是否重连的客户端需同步调整。

<!-- changelog:auto:start -->
### 提交记录

> 由 `make changelog` 按 Git tag 生成，请勿手改本块。

**新增**

- readiness 状态指标、APP_NAME 应用名覆盖与 Kafka 发布错误日志（`f3f00f6`）
- **observability**：platform overview with templated detail dashboards（`23b1f92`）
- **observability**：add Kubernetes Job alerts and optional Pushgateway push（`aee73b3`）
- **observability**：add fleet recording rules and overview dashboard（`68bf5a2`）
- harden runtimes, gRPC health and readiness observability（`83df748`）
- **errors**：return err_stack only outside production（`0403f8c`）

**修复**

- **observability**：按演示环境实测修正平台总览与各详情面板（`dd93cb4`）
- **server**：stop WebSockets alongside HTTP shutdown and send 1001（`caccaca`）
- **validation**：reject CGNAT, multicast and reserved ranges in IsSafeIP（`0d28b4a`）

**性能**

- **log**：cache caller frames and fuse the field pipeline（`396c008`）
- **client**：lock-free lease fast path for built clients（`ed69c81`）

**重构**

- ⚠️ 不兼容：**log**：unify log events, messages and fields（`c841cb0`）
- remove redundant defensive code（`9763fc2`）
- ⚠️ 不兼容：**config**：simplify hot reload and consolidate change logs（`9bcd9b5`）
- ⚠️ 不兼容：**app**：own the application lifecycle and expose *app.App（`f3dcdd2`）
- **server**：simplify managed listener and build wrappers once（`cc9a915`）
- **lifecycle**：share single-run start/stop coordination（`ce7b01e`）
- **errtree**：unify cancellation-only error tree checks（`10cacf2`）

**文档**

- **changelog**：refresh v2.5.0 commit list（`85bc84f`）
- **changelog**：prepare v2.5.0 release notes（`e1cac12`）
- ⚠️ 不兼容：restructure documentation, layout and development tooling（`e94add4`）
- **changelog**：record WebSocket shutdown changes（`20947b6`）
- **changelog**：record planned foundation review changes（`08450ee`）

**测试**

- **demo**：kind 本地多角色演示环境与 changelog（`56b8d17`）
- align Consul and MySQL external tests with documented semantics（`250c849`）
- **server**：verify Kratos client health checking across the lifecycle（`4c381b7`）
- cover composed lifecycle, hot reload and startup signals（`95d8169`）
- merge scenario-suffixed test files into their implementation tests（`7ff4302`）

**构建与依赖**

- **cmd**：upgrade generator module dependencies（`73635fa`）
- **cmd**：align generator modules with Go 1.26 and the root toolchain（`e45d79d`）
- ⚠️ 不兼容：**deps**：require Go 1.26 and upgrade vulnerable dependencies（`7e1b3ae`）
<!-- changelog:auto:end -->

## v2.4.2（2026-10-06）

<!-- changelog:auto:start -->
### 提交记录

> 由 `make changelog` 按 Git tag 生成，请勿手改本块。

**重构**

- **queue, job**：add debug query sessions and improve job lifecycle logs（`693a6a6`）
<!-- changelog:auto:end -->

## v2.4.1（2026-10-02）

### Added

- Registry 新增内置 `driver: "null"`，返回 `Resource{Disabled: true}`，不提供注册或发现能力；`app.registry` 可选择该具名实例关闭本应用注册。无需额外空导入，其他实例及配置源仍按原有规则工作。配置与流程见 [Registry 配置关闭注册](pkg/registry/README.md#通过配置关闭服务注册)。

### Changed

- `server.tracing.disable`、`database.tracing.disable`、`redis.tracing.disable` 和 `client.clients.*.tracing.disable` 省略或局部追踪段为空消息时，继承组件启动时全局 `tracing.disable` 的有效值；局部显式 `true` / `false` 优先。全局字段省略时，local 环境默认 `true`，其他受支持环境默认 `false`。
- Server 与 Client 的局部追踪开关支持热更新，有效配置快照移除局部覆盖时恢复启动默认值；全局开关以及 Database、Redis 的局部开关仍需重启。注入的 `tracing.Provider.Disabled()` 仍是硬门槛，局部显式 `false` 不能恢复已禁用 Provider 的记录、采样或导出能力。具体边界与流程见 [Tracing 默认值](pkg/tracing/README.md#局部追踪默认值)。
- 观测配置仅调整 tracing 默认值继承，metrics 的配置默认值、开关和端点行为保持不变。

### Migration

- **local 环境的追踪缺省行为改变**：全局与局部开关均省略时，Database 不再安装 tracing 插件，Redis 不再安装 tracing hook。需要保留追踪记录与导出时，显式设置全局 `tracing.disable: false`，并确认组件未显式禁用。组件边界见 [Database](pkg/database/README.md#tracing-默认值) 与 [Redis](pkg/redis/README.md)。
- 默认配置源合并会保留省略字段，仅删除源文件中的局部覆盖不保证从有效快照中移除该值；热更新回退规则见 [Server](pkg/server/README.md) 与 [Client](pkg/client/README.md)。
- 使用禁用注册实例时，YAML 的驱动名必须写为 `"null"`；需要服务发现的客户端应选择提供 Discovery 的其他实例。

<!-- changelog:auto:start -->
### 提交记录

> 由 `make changelog` 按 Git tag 生成，请勿手改本块。

**新增**

- add null registry driver and inherit tracing defaults（`e8f3368`）
<!-- changelog:auto:end -->

## v2.4.0（2026-09-30）

本版本包含不兼容变更，升级前逐项确认下面的“升级风险”。

### 升级风险

- **HTTP 监听地址可能静默改变**：HTTP 监听改由 Foundation 持有，`HTTP().Option(http.Address/Network/Listener(...))` 会被最终设置覆盖。只通过原生 option 指定地址、未配置 `server.http.addr` 的应用，升级后监听默认的 `0.0.0.0:8000`，不会报错。升级前把地址迁到 `server.http.addr` / `server.http.network` 配置，自定义监听改用 `HTTP().Listener(listener)`。
- **Redis 队列可能启动失败**：`contrib/queue/redis.NewStore` 在构造期要求连接启用 `context_timeout_enabled`，未启用时返回错误并中止启动（此前仅 `Stats` 调用失败）。升级前在对应 Redis 连接配置中设置 `context_timeout_enabled: true`。
- **编译期不兼容**：`bootstrap.NewServerBootstrap`、`bootstrap.NewJobBootstrap` 末尾增加业务 `Bootstrap` 标记参数，Wire 组装重新生成即可，手工调用需传入业务 Boot 返回的标记；`server.HTTPBuilder` 接口新增 `Listener` 方法，自行实现该接口的代码需要补齐。
- **日志契约变化**：事件名统一加领域前缀，按旧事件名编写的日志查询和告警需按下方迁移表替换；`server.endpoint.registered` 与 `job.execution.started/finished` 由 INFO 降为 DEBUG。

### Added

- Runtime 可选实现 `AbortStartup(context.Context) error`；Endpoint 或 BeforeStart 失败时，应用按登记逆序回收尚未启动的资源（如已准备的 HTTP 监听）。
- `server.HTTPBuilder.Listener` 声明由 Foundation 接管并释放的自定义监听。
- AES 字段支持 `*AESDecryptString` / `*AESDecryptBytes`，nil 指针写为 SQL `NULL`。

### Changed

- 日志事件名统一为 `<领域>.<对象>.<动作>`，可按 `event=queue.*`、`event=server.*` 前缀归类；App 生命周期事件补充固定 msg，`app.assembled` 增加 `pid`。
- `server.assembled` 以 `http`、`grpc`、`management` 配置地址和 `stop_delay` 替代 `http_enabled`、`grpc_enabled`、`management_listeners`；`config.loaded` 的 `sources` 由 Go 类型名改为来源包名（如 `[env file]`）。
- Queue 投递失败不再记录 `enqueue.failed`，错误同步返回给投递方，由 span 状态与投递指标表达；`queue.failure.callback_failed` 增加 `reason=error|panic|timeout`。
- 访问摘要删除 `component` 字段，事件名直接区分 `server.request.completed` 与 `client.request.completed`。
- `NewServerBootstrap` 与 `NewJobBootstrap` 分别依赖业务 Boot 完成标记，二者不再相互依赖；应用在 Ready 前请求停止时，等待 Ready 的 Job 立即退出。

### Migration

API 与配置迁移细节见 [迁移指南](MIGRATION.md)。按事件名检索或告警的日志查询需要替换为新名称：

| 旧事件 | 新事件 |
| --- | --- |
| `request.completed`（component=server/client） | `server.request.completed` / `client.request.completed` |
| `request.failed`、`request.panic.recovered` | `server.request.failed`、`server.request.panic.recovered` |
| `readiness.changed`、`endpoint.registered` | `server.readiness.changed`、`server.endpoint.registered` |
| `websocket.*` | `server.websocket.*` |
| `worker.started`、`worker.stopped`、`consumer.disabled` | `queue.worker.started`、`queue.worker.stopped`、`queue.consumer.disabled` |
| `task.execution.started`、`task.execution.finished`、`task.failed` | `queue.task.execution.started`、`queue.task.execution.finished`、`queue.task.failed` |
| `retry.scheduled`、`lease.lost`、`storage.failed`、`failure.callback_failed` | `queue.retry.scheduled`、`queue.lease.lost`、`queue.storage.failed`、`queue.failure.callback_failed` |
| `enqueue.failed` | 已删除，改为处理 `Dispatch`/`Post` 返回的错误 |
| `gorm.query` | `database.gorm.query` |
| `consul.heartbeat.*`、`consul.discovery.*`、`consul.registration.restored`、`consul.cleanup.failed` | 分别加 `registry.` 前缀 |

<!-- changelog:auto:start -->
### 提交记录

> 由 `make changelog` 按 Git tag 生成，请勿手改本块。

**重构**

- unify log events and harden startup lifecycle（`26d6bc1`）

**文档**

- prepare v2.4.0 changelog with upgrade risks（`6babe73`）
<!-- changelog:auto:end -->

## v2.3.3（2026-09-23）

<!-- changelog:auto:start -->
### 提交记录

> 由 `make changelog` 按 Git tag 生成，请勿手改本块。

**修复**

- improve RPC and configuration diagnostics（`6da3c70`）
<!-- changelog:auto:end -->

## v2.3.2（2026-09-23）

<!-- changelog:auto:start -->
### 提交记录

> 由 `make changelog` 按 Git tag 生成，请勿手改本块。

**重构**

- **log**：normalize messages and remove redundant function fields（`90c3d70`）
<!-- changelog:auto:end -->

## v2.3.1（2026-09-23）

<!-- changelog:auto:start -->
### 提交记录

> 由 `make changelog` 按 Git tag 生成，请勿手改本块。

**重构**

- **consulconfig**：require business config prefixes and paths（`1b3d143`）
<!-- changelog:auto:end -->

## v2.3.0（2026-09-23）

<!-- changelog:auto:start -->
### 提交记录

> 由 `make changelog` 按 Git tag 生成，请勿手改本块。

**新增**

- **consulconfig**：provide default remote config directories（`49acf50`）
- **bootstrap**：support templated configuration paths（`f3bc19c`）
- **observability**：redesign ACK container and node dashboards（`a8741aa`）
<!-- changelog:auto:end -->

## v2.2.1（2026-09-21）

<!-- changelog:auto:start -->
### 提交记录

> 由 `make changelog` 按 Git tag 生成，请勿手改本块。

**新增**

- **app**：增加独立的服务注册禁用开关（`c238112`）
<!-- changelog:auto:end -->

## v2.2.0（2026-09-21）

<!-- changelog:auto:start -->
### 提交记录

> 由 `make changelog` 按 Git tag 生成，请勿手改本块。

**新增**

- add utility helpers and configurable input validation（`e8d847a`）

**重构**

- **config**：优化配置变更路径前缀构建（`933b284`）
- **config**：精简订阅日志并记录订阅调用点（`d504bd2`）
<!-- changelog:auto:end -->

## v2.1.5（2026-09-18）

<!-- changelog:auto:start -->
### 提交记录

> 由 `make changelog` 按 Git tag 生成，请勿手改本块。

**重构**

- 统一路由注册与 SQL 日志上下文（`acc7ccf`）
<!-- changelog:auto:end -->

## v2.1.4（2026-09-18）

<!-- changelog:auto:start -->
### 提交记录

> 由 `make changelog` 按 Git tag 生成，请勿手改本块。

**重构**

- **server**：统一自定义 HTTP 响应编码（`421b27f`）
<!-- changelog:auto:end -->

## v2.1.3（2026-09-18）

<!-- changelog:auto:start -->
### 提交记录

> 由 `make changelog` 按 Git tag 生成，请勿手改本块。

**新增**

- **server**：支持自定义 HTTP 端点与 WebSocket 并发（`3f060d6`）
<!-- changelog:auto:end -->

## v2.1.2（2026-09-18）

<!-- changelog:auto:start -->
### 提交记录

> 由 `make changelog` 按 Git tag 生成，请勿手改本块。

**修复**

- **http**：恢复 v1 JSON 序列化契约（`b2ad372`）

**重构**

- flatten middleware configuration（`e93f38f`）

**文档**

- design flattened middleware config（`dc3abdb`）
<!-- changelog:auto:end -->

## v2.1.1（2026-09-18）

<!-- changelog:auto:start -->
### 提交记录

> 由 `make changelog` 按 Git tag 生成，请勿手改本块。

**修复**

- preserve v1 v2 transport compatibility（`4b10a8c`）
<!-- changelog:auto:end -->

## v2.1.0（2026-09-17）

### Added

- Queue 新增可选 `Operations` 契约，提供元数据分页、详情、条件删除/取消/重试及有界保留期清理；不内置统一管理 API 或 UI。
- Job 新增触发跳过、当前等待数和等待耗时指标。
- Log 新增 `AtLevel` / `DebugOnly` 条件字段；`DebugOnly` 同时响应请求级 debug，可让同一条 Info 访问日志按请求展开诊断字段。
- Server 在启动前逐条记录最终业务 HTTP、gRPC 和 metrics/health 注册端点；Job 和 Queue 增加统一的执行开始/结束事件与耗时字段。
- 建立变更记录，并明确平台终止 TLS/mTLS、Foundation 内部应用链路使用明文的信任边界。

### Changed

- JSON Schema 外部合并保留根级约束；同名 definition 仅在 JSON 语义相同时接受，冲突时停止生成。
- MySQL 服务端状态指标改由独立 `mysqld-exporter` 等基础设施采集器负责；Database Manager 只保留应用连接池和 SQL 操作指标。
- Bootstrap 登记的 Job Runtime 改为等待应用 Ready 后启动，并在启动任务前记录名称、最终调度规则和注册调用点。
- GORM Queue 以 `Task.ID` 作为唯一公开主键，MySQL/SQLite 分别用 VARBINARY/BLOB 保留逐字节身份，内部 `generation` 仅用于防止 ABA；任务正文不再重复保存 ID/AvailableAt，三个任务时间字段改为 SQL 时间列并校验 MySQL TIMESTAMP 范围。
- 请求日志按摘要与诊断字段分层：deadline 细节、完整错误链和 panic 堆栈仅在 Debug 事件或请求级 debug 中展开，常规故障日志仍保留稳定分类与紧凑错误摘要。

### Removed

- 删除应用进程内基于 `SHOW STATUS` 的 MySQL 状态轮询及其 `database.metrics.mysql` 配置。

### Migration

- 删除部署配置中的 `database.metrics.mysql`；如需 MySQL 全局状态与 InnoDB 指标，在平台监控层部署并授权 `mysqld-exporter`。
- Queue 运维入口必须由业务自行实现鉴权、审计、脱敏和限流；`List` 不返回正文，正文仅由 `Get` 获取。
- 应用业务端口与管理端口均不可直接暴露到不可信网络；TLS/mTLS 在平台层完成。
- v2.1 的 GORM Queue 表不兼容旧主键、`identity` 和整数时间列；升级时停止旧 Worker，清空并按当前模型重建任务表，不提供旧任务原地迁移。

<!-- changelog:auto:start -->
### 提交记录

> 由 `make changelog` 按 Git tag 生成，请勿手改本块。

**新增**

- prepare v2.1 operations and observability（`939c363`）
- **config**：在热更新日志中标明变更路径和订阅身份（`7dad5e8`）
- **job**：支持通过 disabled 动态禁用 Cron 任务（`41afec3`）
- **queue**：支持保留任务执行记录并优化数据库查询（`a88f5c9`）
- **log**：新增根级别配置并作为输出端默认级别（`588ae9d`）
- **config**：支持自定义远程配置名称并记录加载路径（`551165e`）
- **config**：为订阅热更新添加 Info 日志（`d82e813`）
- **queue**：提供类型化接入与数据库简单模式（`13d1ca7`）
- **consulconfig**：支持自定义远程配置名称 provider（`aaf95dc`）
- **client**：支持根级超时与服务发现默认配置（`6b4a9f9`）
- **bootstrap**：提供 Consul 默认配置路径组装集合（`fbd9a52`）

**修复**

- **log**：标准输出默认保留 service 字段（`bc49ef7`）
- 补充驱动注册日志并抑制连接池重复配置日志（`b49caa6`）
- **log**：将 module 展示在时间戳和 caller 之间（`e655985`）

**重构**

- **queue**：infer message versions and clarify struct contracts（`db57487`）
- **job**：移除跨进程协调并支持调度配置热更新（`9578514`）
- **bootstrap**：统一配置来源组装与路径优先级（`bcf563c`）
- **queue**：统一类型化队列 API 并整理文件职责（`2471936`）
- **bootstrap**：简化 Spec 蓝图组装与协议启用规则（`9c45d00`）
- **consulconfig**：将远程配置路径函数归入 spec（`3358f5a`）
- **bootstrap**：重命名 consulconfig 并导出远程配置路径函数（`e56ae53`）
- 简化配置组装并完善运行日志（`2f08e00`）
- ⚠️ 不兼容：统一配置源组装、Registry 驱动与动态日志策略（`6a954b4`）
- ⚠️ 不兼容：拆分配置组装并统一路径与日志语义（`39fc005`）
<!-- changelog:auto:end -->

## v2.0.0（2026-09-14）

<!-- changelog:auto:start -->
### 提交记录

> 由 `make changelog` 按 Git tag 生成，请勿手改本块。

**新增**

- ⚠️ 不兼容：重构持久化任务队列并完善组件监控与示例（`3286f77`）

**修复**

- **database**：skip AES decryption for empty values（`b99a367`）
- **errors**：兼容旧协议错误并保留服务间诊断链（`ab84415`）
- **log**：单元测试默认禁用文件日志（`144fc32`）
- ⚠️ 不兼容：**log**：resolve caller through adapters and simplify depth API（`78dcfdd`）

**性能**

- 优化基础组件热点并完善资源边界与外部验证（`c66ef5e`）

**重构**

- 通过 Wire 构造注入注册中心和任务协调器（`7de373d`）
- ⚠️ 不兼容：统一 bootstrap 组装与日志资源所有权（`e28a1d9`）
- ⚠️ 不兼容：重构 v2 组装边界与资源生命周期（`cac93a9`）

**文档**

- 修正文档契约与接入示例并补充防漂移规范（`888ed74`）

**其他**

- 忽略应用与测试产生的 app.log（`4560ac2`）
- Refactor `Makefile` and update serviceName logic in `protoc-gen-kratos-foundation-client`.（`4fd91b2`）
<!-- changelog:auto:end -->
