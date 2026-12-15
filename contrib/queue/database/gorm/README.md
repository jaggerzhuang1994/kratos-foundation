# GORM 任务仓储

本包是可选的 `database.Repo` 实现，支持 SQLite 与 MySQL；不导入数据库驱动，不注册连接、不自动迁移表、不拥有连接生命周期。其他方言在构造期拒绝。业务使用 `pkg/database.Manager` 或实现 `ConnectionProvider`，按 Context 返回 GORM 会话。

## SQL 日志

使用 Foundation GORM logger 时，`Claim` 查询候选任务正常返回零行，即使开启 DEBUG 也不输出 SQL。此规则同时覆盖 `Take` 查无记录和 `SKIP LOCKED` 路径下的空候选查询。空轮询超过慢查询阈值仍记 WARN，数据库错误照常记录。

命中候选任务以及投递、更新、统计、运维和简单模式迁移的普通 SQL 在独立会话中从 INFO 降为 DEBUG。共享连接的业务日志不受影响。自定义 logger 可分别通过 `WithDebugQueries() gormlogger.Interface` 和 `WithQueuePoll() gormlogger.Interface` 提供队列与领取查询的日志策略，未实现时沿用原有策略。

普通 SQL 仍须由 GORM `gorm.logger.level: info` 生成，Foundation 模块策略和对应输出端也须允许 DEBUG 才能看到；`warn` 或 `silent` 不会因队列派生会话而开启普通 SQL。参数过滤、日志字段与对应流程图见 [Database SQL 日志](../../../../pkg/database/README.md#sql-日志来源)。

## 简单模式

仅保存队列任务时，应用入口调用 `NewSimpleRepo(ctx, provider, SimpleConfig{Table: "email_tasks"})`，再调用 `databasequeue.NewStore(repo)`。业务无需定义 Model、Factory 或 Repo；`provider` 与扩展模式相同，已初始化且支持 Context 中的事务。构造只校验表名和方言，不建表，不启动后台任务。

部署迁移命令在空表环境显式调用 `repo.Migrate(ctx)` 并检查错误。它使用框架模型创建或核对当前表和索引，重复执行可复用；不应在业务启动或消费时调用，也不负责把 v2.1 之前的旧表转换为新结构。生产 DDL 的审批、锁等待、超时、权限与版本管理由部署流程负责。该工具支持当前 SQLite/MySQL 方言；没有自动回滚迁移或自动修复历史损坏数据。

每个实例固定绑定独立物理表，表名仍须为简单标识符；多个简单队列可使用同一 Go 模型而不会混用表。任务字段、ID 编码、事务、并发、统计及失败管理完全复用下述 Repo 契约。需要按业务身份建立索引或查询状态时使用扩展模式，不往简单表手工添加业务映射。

```mermaid
flowchart TD
    A([部署构造 SimpleRepo]) --> B{表名及方言有效?}
    B -- 否 --> E([返回错误])
    B -- 是 --> C[部署显式调用 Migrate 外部数据库 DDL]
    C -- 错误或超时 --> E
    C -- 成功 --> D([表和索引就绪])
    F([应用入口构造 SimpleRepo]) --> G[NewStore 注入类型化 Queue]
    G --> H([登记 Runtime 由应用启停])
```

迁移工具返回错误供部署命令处理，本包不虚构额外日志节点。示例调用必须分别检查 NewSimpleRepo 与 Migrate 的错误；构造成功不代表表已存在。简单模式借用连接，不增加 cleanup。

## 保留执行记录

任务在两种模式下都会入库；`RetainCompleted` 只控制成功确认后的处理。简单模式使用 `SimpleConfig{Table: "email_tasks", RetainCompleted: true}`，扩展模式使用下方 `Config{RetainCompleted: true}`。默认 `false` 时成功即删除；`true` 时保留完整正文、自定义列、尝试次数及完成时间。失败任务两种模式均保留。

配置在 Repo 构造时复制，不支持热更新。同一物理表的所有消费者必须使用一致配置，否则是否保留取决于完成确认的消费者。业务可以用 `config.Manager.Load` 将自有配置节点解码成 `SimpleConfig`（字段为 `table`、`retain_completed`），然后显式构造 Repo；Foundation 根协议没有新增全局 queue 配置节点。

| status | 含义及变化 |
| --- | --- |
| `pending` | 新入队、Release 等待重试或人工 Retry；具体可执行时间见 available_at |
| `running` | Claim 已提交租约；不代表进程仍存活，过期后可重新领取 |
| `completed` | 成功 Ack 且开启保留；写入 completed_at，清空 token/reserved_until |
| `failed` | 最终失败或损坏数据隔离；保留 failure_reason/failed_at，清空租约；last_error_message 为最后一次执行错误 |

`status`、`completed_at` 是 GORM `Model` 的存储列。原 `failed` 列与 TaskRecord.Failed 保留兼容，正常状态变更在同一数据库语句中同步 status 与失败/租约字段；业务不得独立改写这些列。领取只检索 pending/running，再按失败标记、available_at 和租约截止判断可执行性；未知状态不参与领取。completed 不计入积压统计。

`available_at`、`failed_at`、`completed_at` 使用 SQL `timestamp` 时间列并以 UTC `time.Time` 读写；MySQL 与 SQLite 都保留 `timestamp` 声明类型。框架按当前方言共同可依赖的默认精度处理边界：SQLite 为毫秒，MySQL 为秒；写入向上取整、查询时钟向下取整，避免提前执行或回收。MySQL 写入值还必须落在 UTC `1970-01-01 00:00:01` 至 `2038-01-19 03:14:07`，构造出的仓储会在写库前拒绝零值和越界时间。未失败或未完成时对应字段为 NULL。`completed_at` 记录 Store 发起成功确认的时间，不是业务事务提交时间。Attempts 是本轮累计领取次数（包括租约恢复），人工 Retry 仍会清零。每个任务只保留一行最新状态，不保存每次尝试的独立历史或返回值；`last_error_message`（`TEXT`，最多 4096 字节）与 `last_error_at` 保存最近一次执行失败（重试排期或失败归档）的错误原文和时间，下一次失败覆盖，成功确认与人工 Retry 不清除，从未失败为 NULL。错误原文来自业务 Handler 的 `error`，可能包含业务数据，读取权限按业务敏感数据管理。完成记录不会自动清理，保留期间 ID 不能复用，Retry 只允许失败任务。重启后关闭保留仅影响后续确认，不会清理已有完成记录。

业务可直接只读查询所绑定任务表，例如以下 SQL；`id` 就是公开的 `Task.ID`，按二进制语义存储，`data` 只保存消息版本、载荷、Headers 和创建时间。GORM Repo 同时实现可选 `OperationsRepo`，可通过 `Queue.Operations()` 构建业务自己的分页运维入口；框架不提供管理界面。

```sql
SELECT id, status, attempts, completed_at, failure_reason, failed_at, last_error_message, last_error_at
FROM email_tasks
ORDER BY completed_at DESC, id ASC
LIMIT 100;
```

运维 List 默认按存储主键稳定升序分页，也支持[筛选与排序](#运维查询与批量操作)；Cursor 为后端不透明值；状态按查询时的 `available_at`、有效租约、失败及完成字段计算，返回结果不包含正文。Get 才返回完整任务快照。Delete 仅接受 failed/completed，Cancel 仅接受没有有效租约的 pending/scheduled，Retry 仅接受 failed；不存在返回 `queue.ErrNotFound`，存在但状态不允许返回 `queue.ErrStateConflict`。Cleanup 在事务内按 ID 选取并再次带终态和截止条件删除至多 `limit` 条 failed/completed，和 Worker 并发时不会删除已转为其他状态的记录。

```mermaid
flowchart TD
    A([业务调用 GORM 运维变更]) --> B[数据库条件更新或清理事务]
    B --> C{ID 存在且状态/租约满足?}
    C -- 否且不存在 --> D([ErrNotFound])
    C -- 否但存在 --> E([ErrStateConflict])
    C -- 是 --> F[原子提交变更]
    F --> G([返回实际结果])
    B -- 数据库错误或取消 --> H([保留错误链返回])
```

### v2.13 新增跟踪列

`Model` 新增四个可空列，升级前必须先加列和索引，否则新版本的投递（INSERT 带全部 Model 列）会报列不存在：

| 列 | 写入时机 | 用途 |
| --- | --- | --- |
| `message_version` `VARCHAR(255)` | 入队时冗余正文里的消息版本 | 按消息版本筛选、分组 |
| `created_at` `TIMESTAMP` | 入队，取 `Task.CreatedAt` 向下取整 | 按创建时间排序、筛选 |
| `updated_at` `TIMESTAMP` | 入队、领取、释放、失败、完成、人工重试、改排期；续租不写 | 按最近状态变化排序、筛选 |
| `started_at` `TIMESTAMP` | 每次领取（开始执行） | 按最近开始执行时间排序、筛选 |

消息版本最长 255 字节，超过时 Insert 返回错误（此前不限制）。业务扩展模型不能再有同名列或同名 Go 字段（`MessageVersion`、`CreatedAt`、`UpdatedAt`、`StartedAt`），构造时会报 `queue model overrides managed field`。正文里的 `created_at` 仍保留，`TaskSummary.CreatedAt` 以正文的完整精度为准，列只是排序和筛选用的副本。

MySQL 迁移（把 `email_tasks` 换成实际表名，索引名按 `idx_<表名>_...` 与 AutoMigrate 生成的一致）：

```sql
ALTER TABLE email_tasks
  ADD COLUMN message_version VARCHAR(255) NULL,
  ADD COLUMN created_at TIMESTAMP NULL,
  ADD COLUMN updated_at TIMESTAMP NULL,
  ADD COLUMN started_at TIMESTAMP NULL,
  ADD INDEX idx_email_tasks_queue_created (status, created_at),
  ADD INDEX idx_email_tasks_queue_updated (status, updated_at),
  ADD INDEX idx_email_tasks_message_version (message_version),
  ALGORITHM=INPLACE, LOCK=NONE;
```

加列与建索引都是在线 DDL，不阻塞读写；旧版本不读写这些列，可以先迁移、再滚动升级。简单模式也可由部署命令调用 `Migrate(ctx)` 补齐。

**回填旧行**：迁移前已有的行（以及滚动升级期间旧版本写入的行）四列为 NULL。它们照常被领取、展示（创建时间与消息版本从正文读取），但按这几列筛选、排序、分组时不会被正确归类。全部实例升级后回填：

- 推荐用 `Repo.Backfill(ctx, limit)`（简单模式 `SimpleRepo` 同样可用），循环到返回 0。它从正文取消息版本和完整的创建时间，`updated_at` 取创建、失败、完成、最近错误时间中最晚的一个，`started_at` 无从得知、保持 NULL；每列以 `COALESCE` 写入，不覆盖并发写入的新值，可以在业务运行时执行。
- 只能执行 SQL 时，下面的语句按批更新、重复执行到影响 0 行。SQL 里无法可靠还原应用连接的时区换算，`created_at` 近似取 `available_at`（没有延迟和重试的任务两者相同）；需要精确值时用 `Backfill`。

```sql
UPDATE email_tasks SET
  message_version = COALESCE(message_version, IF(JSON_VALID(CAST(data AS CHAR CHARACTER SET utf8mb4)),
    LEFT(JSON_UNQUOTE(JSON_EXTRACT(CAST(data AS CHAR CHARACTER SET utf8mb4), '$.message_version')), 255), '')),
  created_at = COALESCE(created_at, available_at),
  updated_at = COALESCE(updated_at, GREATEST(created_at, COALESCE(failed_at, created_at),
    COALESCE(completed_at, created_at), COALESCE(last_error_at, created_at)))
WHERE message_version IS NULL OR created_at IS NULL OR updated_at IS NULL
LIMIT 5000;
```

两种方式都要求 MySQL 5.7.8+（JSON 函数）。正文损坏的行消息版本记为空字符串。

### v2.12 新增错误列

`Model` 新增可空列 `last_error_message`（`TEXT`）与 `last_error_at`（`timestamp`）。升级前必须先给每张队列表加列，否则新版本的投递（INSERT 带全部 Model 列）、释放与失败归档都会因列不存在而失败。两列可空、无默认值，旧版本应用不读写它们，因此可以先迁移、再滚动升级：

```sql
ALTER TABLE email_tasks
  ADD COLUMN last_error_message TEXT NULL,
  ADD COLUMN last_error_at TIMESTAMP NULL;
```

MySQL 8.0 对末尾追加可空列默认走 INSTANT（只改元数据）；5.7 会以 INPLACE 重建表，大表在低峰执行。简单模式也可以由部署命令调用 `Migrate(ctx)` 补齐列。存量行两列为 NULL，读取时视为未记录。

### v2.1 表重建

v2.1 改变主键编码、删除 `identity`、新增 `generation`，并把 `available_at`、`failed_at`、`completed_at` 从整数改为 SQL 时间列；不提供旧任务数据的原地转换或双写兼容。升级前停止旧版投递和消费，按业务备份要求处理历史数据后删除并重建任务表，再统一切换新版本。不要让新旧 Worker 共用同一物理表。

简单模式由部署命令在空表环境调用 `Migrate(ctx)` 创建当前表和索引；该方法只执行当前模型的 AutoMigrate，不回填或解释旧 schema。扩展模式由业务迁移创建与 `Model` 一致的字段和索引。迁移失败时保持停机，修复后重跑；迁移只返回错误，不新增运行期后台任务。

```mermaid
flowchart TD
    A([升级开始]) --> B[停止旧版投递和消费]
    B --> C[按业务策略备份后删除旧任务表]
    C --> D[部署创建当前 schema 与索引]
    C & D -- 错误或超时 --> E([保持停机 返回错误 修复后重跑])
    D --> F[切换全部新版本及一致的 RetainCompleted 配置]
    F --> G([恢复消费])
```

## 扩展模式：模型与构造

下面是完整的组装示例；`manager` 已初始化，迁移由业务在启动 Worker 前完成，连接最终由原拥有者 cleanup。

```go
package assembly

import (
    "context"

    databasequeue "github.com/jaggerzhuang1994/kratos-foundation/v2/contrib/queue/database"
    queuegorm "github.com/jaggerzhuang1994/kratos-foundation/v2/contrib/queue/database/gorm"
)

type EmailTask struct {
    queuegorm.Model
    TenantID string `gorm:"index"`
    OrderID string `gorm:"index"`
}

func (*EmailTask) TableName() string { return "email_tasks" }

func NewEmailStore(ctx context.Context, manager queuegorm.ConnectionProvider) (*databasequeue.Store, error) {
    repo, err := queuegorm.NewRepo(ctx, manager, func(ctx context.Context, record *databasequeue.TaskRecord) (*EmailTask, error) {
        // 从已校验的业务数据填充自定义列；任务正文仍由框架保存。
        return &EmailTask{OrderID: record.Task.ID}, nil
    }, queuegorm.Config{RetainCompleted: true})
    if err != nil {
        return nil, err
    }
    return databasequeue.NewStore(repo), nil
}
```

业务模型必须是按值匿名嵌入本包 Model 的结构体，其指针满足 Entity。不能添加第二主键、覆盖基础字段/列、修改基础字段标签、使用 embeddedPrefix 或软删除。TableName 必须返回固定的简单标识符（字母或下划线开头，其后字母、数字、下划线），不支持运行时动态表名或 schema 前缀。不同队列使用不同具体模型/表；一个 Repo 只对应一个队列，不在表内区分 queue。

工厂只在 Insert 调用，返回新的非 nil 模型并填充自定义字段；不得保留模型引用或执行外部副作用。框架覆盖 Model 字段，业务工厂对传入任务的修改不会改变已编码正文。工厂错误保留错误链。消费只返回 TaskRecord，不返回扩展模型；Handler 所需数据应放入 Payload，自定义列适合业务查询、索引或审计。

基础 `id` 直接保存 `Task.ID`，是唯一公开任务标识；MySQL 使用 `varbinary(128)`、SQLite 使用 `BLOB` 保持逐字节比较，不能改成受数字亲和性、大小写、音调或尾随空格规则影响的文本列。`generation` 是每次插入重新生成的内部行世代令牌，只用于避免任务删除后同 ID 重建导致旧领取快照误更新，不是第二个任务 ID，也不会通过 Task 或运维接口返回。`data` 不再重复保存 ID 和 AvailableAt，只保存消息版本、Payload、Headers 与 CreatedAt。AvailableAt 从独立时间列恢复；Payload 在 JSON 中保留二进制信息。业务迁移必须保留这些字段和唯一主键，不能通过手工修改表或任务正文绕开契约。

Repo 跳过 GORM 模型钩子和关联对象的自动创建，状态更新只写队列管理列（status、completed_at、last_error_message、last_error_at、updated_at、started_at 与原有租约/失败字段），不对业务模型执行整体 Save。业务字段在领取、释放、失败和重试期间保留。不能配置会自动修改队列列的数据库触发器，不能用自定义 Scope 或 GORM 插件偷偷过滤/修改任务。

## 事务与并发

Insert 通过 `Connection(ctx)` 取得会话，允许复用同一 Manager 的业务事务；成功仅代表插入该事务，最终以业务提交结果为准。工厂和业务 Repo 均应传播该 Context。普通插入不做 upsert，重复 ID 返回 `queue.ErrDuplicate`；错误转换在独立会话 Config 上启用，不改变共享连接配置。

Claim、CompleteReserved、ReleaseReserved、FailReserved、RetryFailed 必须在没有外层事务的 Context 中调用，连接提供者必须保证这一点；Repo 会拒绝 GORM 能识别的已打开事务，不要把业务事务 Context 传给 Worker。Repo 不使用长期事务或进程锁，按方言选择领取方式：

- **MySQL 8.0.1+ / MariaDB 10.6+**：首次领取时读取一次 `SELECT VERSION()`。先无锁读取最早的至多 16 个到期候选，再在短事务内按顺序以主键 `SELECT ... FOR UPDATE SKIP LOCKED` 锁定，已被其他 Worker 锁定或状态已变化的行直接跳过，锁定后按 ID 与 Generation 写入租约并提交。主键点查只锁定返回的那一行，并发 Worker 各自拿到不同任务，积压时不会因争抢同一行而空等轮询间隔。
- **SQLite、MySQL 5.7 等**：读取候选后，以 ID、Generation、Token、Attempts、租约和可执行时间作为条件执行单次更新，只有更新一行才取得租约；冲突返回空领取，热点任务可能反复竞争，不保证公平性。

数据库错误返回调用方，由 Worker 退避重试。两种方式都在返回前提交，不跨 Handler 持锁。

Ack/Release/Fail 以 ID、Token、非失败及非空租约为条件更新，旧 owner 返回 `ErrLeaseLost`。成功按 `RetainCompleted` 删除或保留在原行；失败始终保留在原行，Retry 清零次数并重新排期。Claim 解码发现损坏时，按同一快照条件标记失败、保留原始正文并返回错误。失败查询不因损坏行中断：该行以 `queue.FailureCorruptPayload` 返回，只含任务 ID、可执行时间、次数与失败时间，消息版本与正文为空，其他失败任务照常列出；主键或失败时间缺失的行仍返回错误。至少需一个正常 Worker 或外部 supervisor 恢复消费；有限尝试次数、网络结果不确定及业务幂等边界见 [核心文档](../../../../pkg/queue/README.md)。`RenewReserved` 以同样的 ID/Token 条件只更新 `reserved_until`，供 Worker 的 `RenewLease` 在执行期间续租。本包不提供 exactly-once、永久去重或故障数据库的数据恢复。

```mermaid
flowchart TD
    A([并发 Worker]) --> B[读取已提交 pending/running 的到期候选]
    B --> C{有候选?}
    C -- 否 --> E([返回空])
    C -- 是 MySQL 8 --> SL[短事务内按主键 FOR UPDATE SKIP LOCKED 逐个锁定候选 / 跳过已锁定]
    SL --> D
    C -- 是 其他方言 --> D{正文有效?}
    D -- 否 --> F[按快照条件标记失败 / 保留正文]
    D -- 是 --> G[条件 UPDATE running 并竞争单行租约 / 数据库短锁]
    G --> H{更新一行?}
    H -- 否 --> E
    H -- 是 --> I[提交并释放锁 / 返回新 token 和次数]
    I --> IS[Worker INFO queue.task.execution.started]
    IS --> J[Handler 在领取操作外执行]
    J --> K{Handler 结果}
    K -- 成功 --> KA{RetainCompleted?}
    KA -- true --> KB[按 token 条件 UPDATE completed 和完成时间 清空租约]
    KA -- false --> KC[按 token 条件 DELETE]
    K -- 可重试 --> KD[按 token UPDATE pending 重新排期]
    K -- 最终失败 --> KE[按 token UPDATE failed 保存失败原因]
    K -- 进程崩溃 --> KR[租约到期后可重新 Claim]
    KR --> B
    KB & KC & KD & KE --> KU[数据库单行短锁 语句提交后释放]
    KU -- 确认成功 --> KL[Worker INFO queue.task.execution.finished result=success duration]
    KU -- 重试排期成功 --> KM[Worker WARN queue.task.retry_scheduled]
    KU -- 失败保存成功 --> KN[Worker ERROR queue.task.failed]
    KM --> KMF[Worker INFO queue.task.execution.finished result=retry duration]
    KN --> KNF[Worker INFO queue.task.execution.finished result=failed duration]
    KL & KMF & KNF --> L([完成或等待重试])
    KB & KC & KD & KE -- 旧 token --> M[Worker WARN queue.lease.lost]
    M --> L
    B & F & G -- 错误或超时 --> N0[Worker ERROR queue.storage.failed]
    N0 --> O
    KB & KC & KD & KE -- 错误或超时 --> N[Worker ERROR queue.storage.failed]
    N --> NF[Worker INFO queue.task.execution.finished result=storage_error duration]
    NF --> O([返回错误 / 未确认任务待租约恢复])
    F -- 隔离成功 --> N0
```

## 验证

根 `make verify` 和 `make lint` 覆盖本包，SQLite 测试用临时文件，验证生命周期、自定义字段、并发领取、旧 token 拒绝、同事务提交/回滚及提交前不可见。设置 `FOUNDATION_TEST_QUEUE_MYSQL_DSN` 后运行 `go test -race -count=1 ./contrib/queue/database/gorm`，同一套测试切换到真实 MySQL；必须使用隔离数据库，测试拒绝已有的 queue_test_tasks 表，结束后只删除自己创建的表。根 `make test-external` 也执行该测试。SQLite 验证不能代替 MySQL 生产配置测试。数据库表、权限、刷盘、主从复制和业务事务实现仍由应用负责；核心 database 包保持无 ORM 依赖。

## 只读统计

`Repo.Stats(ctx, now)` 使用单条 `SUM(CASE...)`/`MIN(CASE...)` 聚合查询返回单表快照，不读取任务载荷、不加锁、不迁移表。
排期截止与 Claim 使用相同的数据库时间精度边界：过期租约计入 ready，有效租约计入 running，失败任务独立计数，completed 行不计入任何积压或最老等待年龄。
最老 ready 取当前 `available_at`，不是创建时间；空集合精确返回零数量。统计拒绝外层事务，避免读取业务未提交状态。
统计覆盖索引 `(status, failed, available_at, reserved_until)` 避免为聚合读取任务正文所在的数据行，但仍扫描非 completed 记录，不是常数时间。应结合活跃/失败任务量控制采集频率和 timeout；本实现不在采集时自动新增索引或缓存结果。
消费该队列的 Worker 在 Start 时自动注册 `queue.RegisterStats`、Start 返回时注销（只投递的进程需显式注册并在释放借用连接前注销），具体指标与流程见 [Queue 统计文档](../../../../pkg/queue/README.md#持久化积压统计)。

## 运维查询与批量操作

Repo 实现 `databasequeue.ExtendedOperationsRepo`，`Queue.Operations()` 返回的能力可断言为 `queue.ExtendedOperations`：`TaskQuery.Filter` / `Sort` 筛选排序、`Count` / `CountByStatus`、按消息版本或失败分类 `Group`、`Reschedule` 改排期，以及按 ID 或按条件的批量重试 / 取消 / 删除 / 改排期。语义与边界见 [Queue 运维契约](../../../../pkg/queue/README.md#筛选排序与扩展运维)，这里只说明数据库层面的取舍：

- 排序使用键集分页（排序列 + `id`），翻页不随偏移变慢；MySQL 与 SQLite 对 NULL 的默认顺序一致（升序在前、降序在后），游标按同样顺序衔接。
- 时间范围两端按存储精度（MySQL 秒、SQLite 毫秒）向上取整后比较。
- `message_version` 与 `failure_reason` 按列的排序规则比较：MySQL 默认 `utf8mb4_0900_ai_ci` 不区分大小写。
- `ErrorContains` 用 `LIKE`（`!` 转义，`%`、`_` 按字面匹配）扫描 `last_error_message`，不使用索引，应与状态、时间等条件组合缩小范围。
- 按状态筛选时，`status` 为 failed / completed 可直接用 `(status, created_at)`、`(status, updated_at)` 排序；pending / scheduled / running 由租约和排期计算，排序需要对匹配行做文件排序。按 `started_at`、`completed_at`、`last_error_at` 排序没有专门索引，结果集大时同样走文件排序。
- 按 ID 批量操作对每个 ID 单独执行一条条件语句；按条件批量操作先取至多 `limit` 个 ID，再带同样的状态条件变更，两步之间状态已变化的任务不会被误改，`Affected` 以实际变更行数为准。两者都不包外层事务，不会长时间持有行锁阻塞 Worker 确认。
- `CountByStatus` 用一条 `SUM(CASE ...)` 聚合，`Count`、`Group` 按筛选条件扫描匹配行；都不是常数时间，大表上应带时间范围等条件。

## 查询索引与容量边界

Model 在保留原有单列索引的基础上增加以下非唯一联合索引；默认命名为 `idx_<表名>_queue_failed` 和 `idx_<表名>_queue_stats`，自定义 GORM NamingStrategy 时以实际生成名称为准。

| 索引列顺序 | 用途 |
| --- | --- |
| failed, failed_at, id | 失败列表按失败时间、ID 排序，支持 LIMIT 提前停止 |
| status, failed, available_at, reserved_until | 覆盖统计查询的过滤与聚合列，减少回表 |
| status, created_at | 运维列表按状态筛选、按创建时间排序（`idx_<表名>_queue_created`） |
| status, updated_at | 运维列表按状态筛选、按最近状态变化排序（`idx_<表名>_queue_updated`） |
| message_version | 按消息版本筛选与分组（单列索引 `idx_<表名>_message_version`） |

简单模式通过部署命令执行 `Migrate(ctx)` 创建索引；扩展模式由业务迁移添加同列顺序的索引。创建索引需要额外空间，并增加插入和状态更新的维护成本；大表部署须评估 DDL 时间和锁等待，消费路径不执行 DDL。迁移流程及失败处理见上方“v2.1 表重建”流程图。

在本地 MySQL 8.4.6、256MiB buffer pool、临时内存数据目录、512 字节正文、9 万完成 + 1 万失败 + 1 条待执行的隔离数据上，预热后 7 次串行查询的中位耗时如下；不包含 Handler 和并发锁竞争，不是生产 SLA：

| 查询 | 优化前 | 优化后 | 优化后执行计划 |
| --- | --- | --- | --- |
| 领取候选 | 275.34ms | 0.25ms | 状态索引扫描 1 行 |
| 精确统计 | 31.99ms | 2.65ms | 覆盖索引扫描 10001 行 |
| 失败列表前 100 条 | 35.10ms | 0.64ms | 联合索引读取 100 行，无额外排序 |

领取查询显式选择 pending/running，避免历史失败记录进入候选范围；大量 pending/running、未来排期或未到期租约仍可能扩大扫描范围。记录总量不能单独保证查询延迟，应在生产状态分布和并发负载下核对执行计划与慢查询。自定义历史查询（例如按 completed_at 排序）不由上述索引保证，业务需按自己的访问模式设计索引。
