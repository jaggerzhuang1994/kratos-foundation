# Database

`pkg/database` 提供业务与 Wire 组装层使用的数据库 Manager、事务方法、Context 连接选择、AES 字段类型和驱动注册入口；具体数据库实现放在 `contrib/database/<driver>`，核心包不直接依赖任何 GORM 数据库驱动。

公共契约与实现集中在 `pkg/database`，按连接池、GORM 插件、事务和指标职责组织文件。`NewManager` 取得一次冻结的驱动快照，非导出的 `manager` 统一持有连接与关闭状态；业务与 Wire 依赖 `Manager` 接口。AES 插件与字段类型分别位于 `aes_plugin.go` 和 `aes_types.go`。

## 注册默认驱动

应用在组装层按实际需要空导入驱动包：

```go
import (
	_ "github.com/jaggerzhuang1994/kratos-foundation/v2/contrib/database/mysql"
	_ "github.com/jaggerzhuang1994/kratos-foundation/v2/contrib/database/sqlite"
)
```

空导入触发的 `init()` 向 `pkg/database` 注册无状态工厂和错误分类器，不执行日志 I/O，不会打开连接或访问数据库。连接由 `database.NewManager` 根据配置创建和管理。

配置中的 canonical 驱动名是 `mysql` 和 `sqlite3`；省略 `driver` 时使用 `mysql`：

```yaml
database:
  default: primary
  connections:
    primary:
      driver: mysql
      dsn: user:password@tcp(127.0.0.1:3306)/app
    local:
      driver: sqlite3
      dsn: app.db
```

同一个 Manager 可以为不同具名连接选择不同的已注册驱动。未编译进应用的驱动会在打开任何连接前被配置校验拒绝。

## 识别数据库错误

业务包只需导入 `pkg/database`。组装层导入对应的 `contrib/database/<driver>` 后，原始驱动错误和 GORM 翻译后的错误可共用同一套判断。无需创建 Manager 或传入连接，也无需更改 `database.gorm.translate_error`。

| 函数 | 含义 | `database.IsError(err, target)` 的目标 |
| --- | --- | --- |
| `database.IsRecordNotFound(err)` | 例如 `First` 查无记录。空的 `Find` 结果通常没有错误 | `gorm.ErrRecordNotFound` |
| `database.IsDuplicateKey(err)` | 主键或唯一索引值重复 | `gorm.ErrDuplicatedKey` |
| `database.IsDuplicateIndexName(err)` | 创建索引时名称重复 | `database.ErrDuplicateIndexName` |
| `database.IsForeignKeyViolation(err)` | 违反外键约束 | `gorm.ErrForeignKeyViolated` |
| `database.IsCheckConstraintViolation(err)` | 违反 CHECK 约束 | `gorm.ErrCheckConstraintViolated` |
| `database.IsNotNullViolation(err)` | 向非空列写入 NULL | `database.ErrNotNullViolation` |
| `database.IsDeadlock(err)` | 数据库检测到死锁 | `database.ErrDeadlock` |
| `database.IsLockWaitTimeout(err)` | 等待数据库锁超时 | `database.ErrLockWaitTimeout` |

各驱动能识别的原始错误见 [MySQL 编号](../../contrib/database/mysql/README.md#识别数据库错误) 和 [SQLite 扩展码](../../contrib/database/sqlite/README.md#识别数据库错误)。当前只有 MySQL 提供索引重名、死锁和锁等待超时的映射。分类不会触发重试，也不会改变原始错误。主键和唯一索引可能返回相同的错误码，判断具体业务键仍需回查。

`database.IsError` 可直接匹配 [GORM v1.31.2 声明的 22 个哨兵错误](https://github.com/go-gorm/gorm/blob/v1.31.2/errors.go)，例如 `database.IsError(err, gorm.ErrMissingWhereClause)`。原始错误链上已有的目标无需驱动注册。仅凭翻译后的哨兵错误无法恢复原始错误码。

使用 `%w` 包装错误时可继续匹配。`errors.Join` 中任一分支命中就返回 `true`，一个聚合错误可能命中多种分类。调用方仍需处理其他分支。空错误、空目标均返回 `false`。将错误转成字符串再创建新错误会丢失类型和编号，无法据此判断。

## 独立连接与迁移

每个 `DBConnection` 对应一个独立的 SQL 连接池和 GORM 根实例，方言、SQL 构造器、回调、AES 与连接级 GORM 配置相互隔离。默认调用使用 `database.default`；跨库访问通过 `database.UseConnection(ctx, "local")` 选择连接。连接上的 `gorm` 配置只覆盖显式设置的字段，包括显式 `false`，其余字段继承全局配置。

v1 的 `replicas`、`datas`、`trace_resolver_mode` 配置、`GormDialector` 类型与 `UseRead` / `UseWrite` 已删除，迁移时应主动清理旧键；其他数据库声明为独立的 `connections` 条目并用 `UseConnection` 选择，`datas` 原来关联的表不会再自动切换连接。读写分离改由 `read_replicas` 提供，语义如下。

### 只读副本

```yaml
database:
  connections:
    primary:
      dsn: ${DB_PRIMARY_DSN}
      max_open_conns: 50
      read_replicas:
        - dsn: ${DB_REPLICA_1_DSN}
        - dsn: ${DB_REPLICA_2_DSN}
```

| 语句 | 落点 |
| --- | --- |
| 事务外的查询（`First`/`Find`/`Count`/`Pluck`/`Scan`，以 `SELECT` 开头的 `Raw`） | 随机一个副本 |
| 写入（`Create`/`Save`/`Update`/`Delete`、非 `SELECT` 的 `Raw`/`Exec`） | 主库（本连接 `dsn`） |
| `Transaction` 内的全部语句 | 主库 |
| 锁定读（`clause.Locking`、以 `FOR UPDATE` 结尾的 `Raw`） | 主库 |
| `database.UsePrimary(ctx)` 之后的查询 | 主库 |

- 副本沿用本连接的 driver、GORM 配置、AES key 与连接池参数；池参数热更新同时作用于主库和全部副本。副本列表、DSN 变化需要重启。
- 每个副本是独立连接池，指标 `go_sql_*{db_name="<连接名>/replica-<序号>"}` 单独上报；SQL 操作指标与链路仍按连接名统计，不区分落到主库还是副本。
- **复制延迟**：副本可能落后主库，写入后立即读取（read-your-writes）、余额校验、幂等检查等不能容忍旧数据的读，要么放进同一个 `Transaction`，要么先 `ctx = database.UsePrimary(ctx)`。
- **迁移与 DDL**：GORM Migrator 用 `SELECT` 判断表和列是否存在，会被分发到副本，副本尚未同步时会误判并重复建表失败。用 `database.AutoMigrate(ctx, manager, models...)` 迁移，它固定走主库，没有副本时与直接 `AutoMigrate` 相同；其他 DDL 或手写 Migrator 调用先 `ctx = database.UsePrimary(ctx)`。框架的数据库 Queue 仓储已固定读写主库。
- **故障**：不做副本健康检查或自动摘除；某个副本不可用时分发到它的查询失败。副本故障应在负载均衡层（如云数据库只读地址、ProxySQL）处理，或从配置移除后重启。
- `UseConnection` 与副本互不影响：选择另一个连接后，按该连接自己的 `read_replicas` 路由。

事务在进入 `Transaction` 时固定数据库连接、GORM 配置和 AES key。回调内使用传入 Context 调用 `Connection` 或嵌套 `Transaction`；同一 Manager 的事务 Context 再次选择事务所在连接时复用当前事务；选择另一个已存在连接（包括在其上嵌套 `Transaction`）返回 `ErrConnectionInTransaction`，错误中带事务所在连接名，避免数据被静默写进事务所在的库。需要跨库写入时在事务外分别执行，或使用 Queue 等最终一致方案。未知连接仍返回 `ErrConnectionUnknown`。事务 Context 仅在回调期间有效。

```mermaid
flowchart TD
    A([Connection 入口]) --> B[读取 Manager 关闭状态：获取 stateMu 读锁后释放]
    B --> C{已关闭?}
    C -- 是 --> D[返回 ErrManagerClosed]
    C -- 否 --> E{显式连接名称不存在?}
    E -- 是 --> F[返回 ErrConnectionUnknown]
    E -- 否 --> G{Context 含当前 Manager 的事务?}
    G -- 是 --> GC{显式选择了其他连接?}
    GC -- 是 --> GE([返回 ErrConnectionInTransaction])
    GC -- 否 --> H[复用固定事务与配置，只派生请求 Context]
    G -- 否 --> I[按显式名称或 default 选择独立 GORM 根实例]
    I --> J[派生绑定请求 Context 的会话]
    H --> K([返回会话])
    J --> K
    D --> L([返回错误会话])
    F --> L
```

`Transaction` 使用 GORM 事务：顶层回调成功时提交，返回错误或 panic 时回滚。默认情况下，嵌套事务使用 GORM savepoint，内层失败只回滚到该保存点。若所选连接的有效 `gorm.disable_nested_transaction` 为 `true`，内层直接复用外层事务，不建立保存点，也不独立回滚；外层若捕获内层错误后返回 `nil`，内层已执行的写入也会提交。需要整体回滚时，应把错误继续返回给顶层回调。显式 SQL 选项始终不能用于嵌套事务；`WithSQLTxOptions(nil)` 表示使用驱动默认选项，不视为显式设置。回调与选项须非 nil，属于调用方保证的编程约束。连接选择或事务失败由调用层处理，底层不重复记录错误。

```mermaid
flowchart TD
    A([Transaction]) --> B{回调与事务选项有效?}
    B -- 否 --> C([返回校验错误])
    B -- 是 --> D[Connection 取得固定事务或所选独立连接]
    D --> E{会话有错误?}
    E -- 是 --> F([返回原连接错误])
    E -- 否 --> G{是否嵌套调用?}
    G -- 否 --> H[外部数据库 Begin]
    G -- 是 --> O{disable_nested_transaction?}
    O -- 否 --> P[外部数据库 SavePoint]
    O -- 是 --> Q[直接复用外层事务，无独立回滚边界]
    H -- 失败 --> R([返回数据库错误])
    P -- 失败 --> R
    H -- 成功 --> I[将事务压入当前 Manager 的 Context frame]
    P -- 成功 --> I
    Q --> I
    I --> J[执行回调，SQL 受请求取消与事务超时约束]
    J -- 错误或 panic --> K{当前调用建立了哪种边界?}
    K -- 顶层 --> L[外部数据库 Rollback]
    K -- 保存点 --> M[外部数据库 RollbackTo]
    K -- 无 --> S([返回错误或重新抛出 panic，由外层决定是否回滚])
    L --> S
    M --> S
    J -- 成功 --> T{顶层事务?}
    T -- 否 --> U([返回 nil，等待外层决定最终结果])
    T -- 是 --> V[外部数据库 Commit]
    V -- 失败 --> R
    V -- 成功 --> W([完成])
```

## 就绪检查

`database.PrimaryCheck(manager, connection)` 返回 `func(context.Context) error`，可直接作为 `server.ReadinessCheck` 的检查函数，由业务在 bootstrap 中按需注册（框架不默认注册）：

```go
spec.Health().Checks(server.ReadinessCheck{Name: "database", Check: database.PrimaryCheck(manager, "")})
```

- `connection` 为空时检查默认连接，否则检查同名具名连接；名称不存在时返回包装 `ErrConnectionUnknown` 的错误，Manager 关闭后返回 `ErrManagerClosed`。
- 每次检查在主库执行 `SELECT 1`，配置了 `read_replicas` 时不访问副本；超时由就绪检查的 Context 决定（默认一轮 1 秒），检查本身不重试。
- 就绪失败会让实例停止接收流量（K8s 摘除、Consul 服务发现过滤），只在主库不可用时整个服务都无法工作时注册；所有实例共享同一主库，主库故障时所有实例同时不可见。

## AES 字段

Model 使用 `AESDecryptString` / `AESDecryptBytes` 声明加密字段。普通结构体写入由 serializer 加密；`Model(...).Create` 或 `Updates` 使用 map 时，插件按 Model 字段信息包装原生 serializer，在 SQL 绑定时加密，包括 `[]map[string]any` 及指针包装。插件复制 map 与批量切片，不向调用方原值写回密文或自增 ID。批量副本使用 GORM RETURNING 支持的切片指针形态，兼容自增主键及显式 Returning。Updates 保留 Model 的主键反射和明文回写，Returning 按 AES 字段类型解密。读取使用当前连接的 key 解密；缺少 key 的 AES 字段写入返回 `ErrAESConfigMissing`，不会把该批数据写入数据库。

Model 也可使用 `*AESDecryptString` / `*AESDecryptBytes`：非 nil 指针的结构体和 map 写入同样加密，nil 指针写为 SQL `NULL`。map 可提供对应 AES 值或指针，普通 `string` / `[]byte` 会按 Model 字段转换；未类型化的 nil 同样写为 `NULL`。这些 NULL 写入仍须配置 key，不能借 nil 绕过密钥检查。此支持保留 GORM 自动 serializer 的扫描行为：数据库 `NULL` 读入指针字段后得到**非 nil 零值指针**（字符串为 `""`、字节值为 nil），不会还原 nil 指针；因此不能据此区分 NULL 与空字段。非 NULL 密文正常解密为明文指针，需要严格保留读取 NULL 的业务应另行选择有明确 NULL 契约的存储映射。

读取时，数据库值为 `NULL`、空字符串或长度为 0 的字节切片（含 `[]byte(nil)`）会跳过密钥读取和解密，并将 `AESDecryptString` 清为 `""`、`AESDecryptBytes` 清为 `nil`。非空值仍须使用当前连接的 key 解密；空值写入仍走原有加密流程。

```mermaid
flowchart TD
    A([Scan 开始]) --> B{数据库值为 NULL?}
    B -- 是 --> C[清空接收字段 GORM 指针字段返回非 nil 零值指针]
    B -- 否 --> D{值为 string 或字节切片?}
    D -- 否 --> E([返回类型错误])
    D -- 是 --> F{长度为 0?}
    F -- 是 --> C
    C --> G([成功返回])
    F -- 否 --> H[读取当前连接的 AES 配置]
    H -- 缺失 --> I([返回配置错误])
    H -- 成功 --> J[解密]
    J -- 失败 --> K([返回解密错误])
    J -- 成功 --> L[以明文更新接收字段]
    L --> G
```

map 操作须提供含 AES 字段定义的 `Model`。`Table`、原始 SQL 和 SQL 表达式不能替代 Model 的字段加密契约；对 AES 字段使用表达式会被拒绝，原始 SQL 的参数由调用方负责加密。

```mermaid
flowchart TD
    A([GORM Create 或 Update]) --> B[注入当前根实例的固定 AES 状态]
    B --> C{目标是 map 或批量 map?}
    C -- 是 --> D[解除指针包装，复制每条 map]
    D --> E{Model 字段是 AES 类型或其指针?}
    E -- 否 --> H[保留普通字段]
    E -- 是 --> F{key 与字段值类型有效?}
    F -- 否 --> G[设置语句错误，禁止当前写入]
    F -- 是 --> I[以原生 serializer 包装复制后的字段]
    C -- 否 --> J[由 GORM 字段 serializer 校验 key 和值类型]
    J -- 失败 --> G
    J -- 成功 --> V{字段值为 nil 指针?}
    V -- 是 --> W[绑定 SQL NULL]
    V -- 否 --> X[AES 加密并绑定密文]
    X -- 加密失败 --> G
    X -- 成功 --> K[外部数据库执行 SQL]
    W --> K
    I --> S{Create 或 Update?}
    S -- Create --> T[只同步副本的结果接收目标，支持自增主键 Returning]
    S -- Update --> U[保留 Model 反射，用于主键条件与明文回写]
    T --> Y{复制后的字段为 nil 或 nil 指针?}
    U --> Y
    Y -- 是 --> W
    Y -- 否 --> X
    H --> K
    K -- 失败或超时 --> L([向调用层返回错误])
    G --> L
    K -- 成功 --> M([完成])
```

## 注册时序

首个 `database.NewManager` 会冻结全局驱动注册表并持有不可变快照。所有驱动包都必须在此之前由应用组装层导入。错误判断不会冻结注册表。驱动工厂和错误分类器执行时均不持有注册表锁。

新增驱动时，在独立的 `contrib/database/<driver>` 包中调用 `database.MustRegisterDriverWithClassifier(DriverName, newConnection, classifyError)`。无需分类时继续使用 `database.MustRegisterDriver(DriverName, newConnection)`。两个入口均在注册失败时 panic。对应的 `RegisterDriverWithClassifier` 和 `RegisterDriver` 返回错误。驱动名重复或注册表已冻结时，工厂和分类器都不会写入。

分类器 `func(node error) error` 只检查本驱动的单个错误节点，返回上表的目标或驱动自定义的哨兵错误。其他节点返回 `nil`。业务可通过 `database.IsError(err, target)` 匹配自定义目标。`database.ErrorClassifier(classifyError).Is(err, target)` 将分类限定在该驱动和原始错误链。分类器须无状态、可并发调用，直接读取结构化字段即可，避免在分类器内部递归调用 `database.IsError`。

驱动注册入口只校验并登记无状态工厂和可选分类器，不读取配置、创建资源或执行日志等 I/O。驱动启用信息在 Manager 构造成功后通过 `database.manager.ready` 的 `drivers` 字段记录。

```mermaid
flowchart TD
    A([RegisterDriver]) --> B[规范化名称并校验工厂]
    B -- 无效 --> E([返回错误])
    B -- 有效 --> C[获取注册表写锁]
    C --> D{注册表已冻结或名称重复?}
    D -- 是 --> F[释放锁并返回错误]
    F --> E
    D -- 否 --> G[登记工厂和可选分类器并释放锁]
    G --> I([注册成功 不执行 I/O])
```

## 连接池热更新

连接建立时已应用初始池参数；订阅在下一轮成功扫描异步回放当前值，未变化的回放或通知不记录更新日志。只有实际配置变化才应用并记录 `updated database connection pool settings`，恢复到初始值也属于实际更新。

Manager 订阅 `database` 配置，仅热更新 `max_idle_conns`、`max_open_conns`、`conn_max_lifetime` 和 `conn_max_idle_time`。DSN、驱动、连接集合和其他非池参数决定启动时创建的资源，变更后需要重启。订阅使用构造期读取的全局 tracing 默认值，不在运行期重读 `tracing.disable`；若订阅收到的有效配置不再包含局部 `database.tracing.disable`，按这份默认值合并。合并后的有效开关若与启动快照不同，整次更新仍会被跳过并要求重启。

每次更新都与启动配置比较，比较时忽略上述四个池参数。包含非池参数变化的整次更新会被跳过，并保持现有池参数；被跳过的配置不会成为后续比较基线。恢复启动时的连接身份与集合后，合法的池参数更新可以立即生效。

池参数每次完整应用。官方默认 merge 会保留更新中省略的字段，删除源中的字段不会恢复默认值。启动时未配置的默认值为：`max_open_conns` 为 0（不限总连接数），`max_idle_conns` 为 2，两个过期时间为 0（不因时间关闭连接）。显式设置 `max_idle_conns: 0` 表示不保留空闲连接。更新时先设置总连接上限，再设置空闲上限，避免扩容被旧上限截断；最终空闲上限仍受新总上限约束。

```mermaid
flowchart TD
    A([database 订阅收到新配置]) --> B{解码与配置校验通过?}
    B -- 否 --> C[WARN database.config.rejected 保留现有池参数]
    B -- 是 --> D{排除池参数后与启动配置相同?}
    D -- 否 --> E[WARN database.config.restart_required 保留现有池参数]
    D -- 是 --> D1{与最近已应用配置相同?}
    D1 -- 是 --> I
    D1 -- 否 --> F[查询原连接池：短暂持有 factory 锁后释放]
    F --> G[补齐默认值；先更新总上限，再更新空闲上限与过期时间]
    G --> G1[保存最近已应用快照 同一订阅回调串行执行]
    G1 --> H{有连接完成更新?}
    H -- 是 --> J[INFO database.pool.updated]
    C --> I([结束])
    E --> I
    H -- 否 --> I
    J --> I
```

同一订阅内的回调顺序执行；查询连接池沿用 factory 的现有互斥锁，setter 调用在锁外执行。Wire cleanup 仍负责取消订阅并释放资源。

## Tracing 默认值

`database.tracing.disable` 省略时继承全局 `tracing.disable`，整个 `database.tracing` 段省略或设为 `{}` 也会继承。全局开关省略时使用环境默认值：`local` 为 `true`，其他受支持环境为 `false`。局部显式 `true` 或 `false` 优先于全局默认值；其他 GORM tracing 字段保持原有默认值和局部配置行为。

继承仅决定是否安装组件 tracing 插件。注入的 `tracing.Provider.Disabled()` 仍是安装前提：Provider 已禁用时，局部 `disable: false` 不会恢复 Span 记录或导出。追踪插件的启用状态以 Manager 启动快照为准，开关变更需要重启；采样策略的热更新继续由 Tracing Provider 处理。初始配置读取、合并或校验失败会在打开连接前返回错误；后续池参数订阅构造失败会回收已创建的资源，再由启动边界处理错误。

## 指标与生命周期

`database.metrics.refresh_interval` 已废弃，可删除。旧配置仍接受正时长。连接池指标在 Prometheus 抓取时采集，采集间隔由抓取端配置。

GORM tracing 插件只记录 trace，不向全局 OpenTelemetry MeterProvider 注册指标。数据库指标统一使用构造函数注入的 `metrics.Provider`，由 `database.metrics.disable` 控制。旧配置 `database.tracing.exclude_metrics` 仅为兼容保留，不再改变行为。

启用数据库指标时（`database.metrics.disable` 省略或为 `false`），所有具名连接自动安装 GORM SQL 操作回调：

| 指标 | 类型 | 含义 |
| --- | --- | --- |
| `database_sql_operations_total` | Counter | GORM SQL 操作回调完成次数 |
| `database_sql_operation_duration_seconds` | Histogram | 回调链耗时（秒），提供 `_bucket`、`_sum`、`_count` |
| `database_sql_slow_operations_total` | Counter | 回调链耗时严格超过有效慢操作阈值的次数 |
| `database_sql_slow_threshold_seconds` | Gauge | 每个连接构造时采用的 GORM 慢操作阈值（秒）；0 表示关闭慢操作判断 |

操作次数、耗时和慢操作次数使用固定标签 `db_name`、`operation`（`create/update/delete/query/row/raw`）和 `result`（`success/error/not_found`）；阈值仅使用 `db_name`。全部指标只附加 `database.metrics.labels` 常量标签，不带 `service_name`、`service_instance_id`、`service_version` 等资源属性（实例 ID 每个进程不同，会让每次重启都换一整套序列），服务身份由采集侧的 `app`、`pod` 标签表达。自定义标签不得使用 `db_name`、`operation` 或 `result`；指标不包含 SQL、参数、表名或错误文本。计数与耗时仅在观察到相应事件后输出时间序列；从未发生慢操作时，慢计数序列尚不存在。

慢操作沿用 `database.gorm.logger.slow_threshold`，省略时默认为 **200ms**；`database.connections.<name>.gorm.logger.slow_threshold` 显式设置时完整替换全局阈值，包括 `0s`（关闭该连接的慢操作判断）。负值在构造期校验失败。只有有效阈值大于零、且回调耗时严格大于该阈值时才增加慢计数，等于阈值不计入。阈值在构造期读取，不热更新。慢计数仍按 `success/error/not_found` 分类，不受 GORM 日志级别影响，默认 `SILENT` 也会统计；它不是慢日志输出条数，GORM 日志的错误优先分支和计时边界可能与回调指标不同。

耗时从 GORM 回调链开始到结束，包含回调处理和默认事务开销，并非数据库服务端的纯 SQL 时间。`ErrRecordNotFound` 独立记为 `not_found`；其他回调返回错误（包括超时）记为 `error`。DryRun 和未构建 SQL 的前置失败不计数；已构建 SQL 后的校验失败可能计入 `error`，因此次数代表 GORM 操作尝试，并不保证每次都向数据库发出 SQL。批量、关联和预加载可能产生多个操作；不单独统计 `BEGIN/COMMIT/ROLLBACK`，不覆盖直接使用原生 `sql.DB` 的调用。`Row/Rows` 只测量返回游标之前的回调，调用方之后的扫描或遍历失败不计入结果。

回调在构造期完成安装，运行期不更换回调或新增同步策略；每个操作的计时值保存在自己的 GORM Statement，计数器和直方图使用 Prometheus 已有的并发安全更新。cleanup 注销全部四项指标后，尚持有旧会话的操作不会重新注册指标。注册失败只回滚本次成功注册的指标，保留其他组件的冲突指标。开关和标签只在构造期读取；高频 SQL 不额外逐条输出日志，业务错误继续由已有 GORM logger 配置及调用方处理。

```mermaid
flowchart TD
    A([并发请求进入独立 GORM Statement]) --> B{指标已启用且非 DryRun?}
    B -- 是 --> C[保存当前 Statement 起始时间]
    B -- 否 --> D[执行原有 GORM 回调及外部数据库调用]
    C --> D
    D --> E{有计时值且已构建 SQL?}
    E -- 否 --> Z([返回原有结果])
    E -- 是 --> F{回调返回错误?}
    F -- 无 --> G[result success]
    F -- RecordNotFound --> H[result not_found]
    F -- 其他或超时 --> I[result error]
    G --> J[Prometheus 内置并发安全更新共享 Counter 与 Histogram]
    H --> J
    I --> J
    J --> K{有效阈值大于零且耗时严格超过阈值?}
    K -- 是 --> L[Prometheus 内置并发安全增加慢操作 Counter]
    K -- 否 --> Z
    L --> Z
```

`NewManager` 返回的 Wire cleanup 先停止连接池配置订阅，再停止指标采集、注销指标，最后按构造的逆序关闭连接池；业务不单独关闭 Manager 返回的连接。

```mermaid
flowchart TD
    A([构造 Manager]) --> A1[读取全局 tracing.disable 缺失使用环境默认]
    A1 -- 读取失败 --> A3([返回配置错误])
    A1 --> A2[合并局部配置并校验]
    A2 -- 合并或校验失败 --> A3
    A2 -- 成功 --> B[按名称排序创建独立连接]
    B --> B1{组件 tracing 已启用且 Provider 未禁用?}
    B1 -- 是 --> B2[安装 tracing 插件]
    B1 -- 否 --> C{database.metrics.disable?}
    B2 -- 成功 --> C
    C -- 否 --> D[向注入的 Provider 注册指标并安装 SQL 回调]
    C -- 是 --> E[连接就绪]
    D --> E
    B -- 失败 --> F[回收已创建资源并返回错误]
    B2 -- 失败 --> F
    D -- 失败 --> F
    E --> E0[构造池参数订阅模板 固定全局 tracing 默认]
    E0 -- 读取或订阅失败 --> F
    E0 -- 成功 --> E1[INFO database.manager.ready 连接数量]
    E1 --> G[Wire cleanup 停配置订阅]
    G --> H[停采集并注销指标]
    H --> I[逆序关闭连接池]
    I -- 关闭失败 --> J[ERROR database.cleanup.failed]
    I -- 成功 --> I1[INFO database.manager.closed]
    I1 --> K([结束])
    J --> K
    F --> K
```

Database Manager 不执行 `SHOW STATUS` 或 `SHOW GLOBAL STATUS`。这类服务器状态属于 MySQL 实例而非某个应用连接，会涉及独立权限、抓取频率和高可用拓扑，应由平台部署的 `mysqld-exporter` 等采集器负责；应用侧只暴露 `go_sql_*` 连接池指标以及 Foundation GORM 操作指标。迁移时删除 `database.metrics.mysql` 配置，外部采集边界见[外部指标](../../observability/external-metrics.md#mysql-服务端指标)。

```mermaid
flowchart LR
    A([Foundation 应用]) --> B[连接池与 GORM 操作指标]
    C([独立 mysqld-exporter]) --> D[受限监控账号读取 MySQL 全局状态]
    B --> E[Prometheus]
    D -- 权限或抓取失败 --> F([Exporter 自身 up/错误反映失败])
    D -- 成功 --> E
    E --> G([应用与数据库实例指标分开聚合])
```

共享 Grafana 组件面板、指标名称与采集边界见 [组件指标说明](../../observability/components.md)。

## 可运行的组合用例

参见[核心组件集成用例](../../test/README.md)，从仓库根目录运行 `make test-components`，覆盖配置、SQLite 事务与 HTTP 客户端组合的成功、失败及资源释放场景。

## SQL 日志来源

`database/gorm` 使用 GORM 的结构化 slog 接口，不再把来源、耗时、影响行数和 SQL 拼接成一段 `msg`。查询日志固定包含 `event=database.gorm.query`、`duration` 和 `sql`；GORM 能确定影响行数时增加 `rows`，失败时增加 `err`，慢查询增加 `slow_threshold`。普通的 GORM Info/Warn/Error 事件仍使用 `msg`。

结构化 `caller` 使用 GORM 提供的查询来源，格式为 `目录/文件:行号`，不依赖固定跳栈层数；GORM 无法提供有效来源时沿用日志包默认 caller。请求 Context 会继续传给 Foundation logger：存在有效 SpanContext 时，SQL 日志自动附带 `trace.id` 和 `span.id`；没有活动 Span 时不会生成虚假的关联 ID，默认 `LOG_FILTER_EMPTY=true` 会省略对应空字段，显式关闭空值过滤时则可能保留空字段。HTTP、WebSocket、Job 和队列任务执行应把派生 Context 传入数据库操作；队列领取前的空轮询、启动与清理等后台生命周期操作通常没有活动 Span，因此不含有效关联 ID 属于预期行为。

调用方取消（Context 已取消且查询错误为 `context canceled`，例如客户端断开或上游放弃等待）导致的查询中止不是数据库故障，记录为 INFO；超时（`context deadline exceeded`）与其他错误仍为 ERROR。

GORM 上游的日志配置没有 Debug 档：`silent` 不生成 SQL 日志；当前 slog logger 在其他级别均优先记录未忽略的错误（ERROR），没有此类错误时，`slow_threshold` 非零且耗时严格超过阈值则记录慢 SQL（WARN）；只有 `info` 还会生成普通 SQL（INFO）。因此 `error` 级别也可能记录慢 SQL。开发环境或短时排障可使用 `info`；不要为了获得 trace ID 长期开启全量 SQL Info，常规请求关联优先依赖 Trace 与指标。忽略 RecordNotFound 和参数过滤仍由 `gorm.logger` 控制；`colorful` 仅为兼容保留，结构化日志不输出 ANSI 颜色。

[GORM 队列仓储](../../contrib/queue/database/gorm/README.md#sql-日志) 使用 Foundation logger 时，只有领取候选任务的查询会将查无记录视为正常空轮询并省略普通零行 SQL。空轮询慢查询仍记 WARN，数据库错误按原策略记录。其他普通队列 SQL 在独立会话中从 INFO 降为 DEBUG，共享连接上的业务 SQL 级别不变。查看普通队列 SQL 仍需 GORM `gorm.logger.level: info` 开启生成，且 Foundation 模块策略及对应输出端允许 DEBUG。

对开启参数化的慢查询和失败查询，`sql.fingerprint` 为 SQL 模板原文 SHA-256 的前 24 位十六进制字符。空格、占位符个数不同的语句分开统计。可结合 caller 和 trace.id 排查同一模板。绑定参数不会参与计算，直接拼入 SQL 的字面量仍会出现在日志中。

定向调试可将 GORM 设置为 INFO，`parameterized_queries` 设为 true，`slow_threshold` 设为 0.2s，并在 `log.modules` 中先于通配规则加入 `{module: database/gorm, level: warn}`。输出端允许 INFO 时，普通请求只显示慢查询和错误，request-debug 还显示普通查询。这会有生成 INFO 的开销，不能解除模块禁用或输出端限制。

`parameterized_queries: true` 让日志的 `sql` 字段保留占位符，包括 `Raw(...).Scan(...)` 和 `Where(...).Scan(...)`。各连接独立应用该配置。未配置时，`prod` 和未开 `APP_DEBUG` 的 `pre` 默认开启，`local`/`dev`/`test` 默认关闭。显式配置始终优先。设为 `false` 时，GORM 可能把实际参数写入 `sql` 字段，应确保其中不包含令牌、密码和个人信息。

```mermaid
flowchart TD
    A([GORM 执行查询或记录事件]) --> B{GORM 日志策略允许输出?}
    B -- 否 --> C([结束])
    B -- 是 --> D{查询记录?}
    D -- 否 --> J[格式化普通 msg]
    D -- 是 --> E{parameterized_queries 已开启?}
    E -- 是 --> F[保留 SQL 占位符]
    E -- 否 --> G[由 GORM 生成含参数的 SQL]
    F --> H[GORM 计算来源并生成 slog 记录]
    G --> H
    H --> I[展平 duration/rows/sql/err 并附加 event]
    I --> Q{队列派生 logger 且普通 INFO SQL?}
    Q -- 是 --> S{领取候选任务且返回零行?}
    S -- 是 --> C
    S -- 否 --> R[将输出级别转为 DEBUG]
    Q -- 否 --> K[规范化 caller 并绑定请求 Context]
    R --> K
    J --> K
    K --> N{Context 含有效 SpanContext?}
    N -- 是 --> O[附加 trace.id 与 span.id]
    N -- 否 --> P[不生成关联 ID 由 filter_empty 决定是否保留空字段]
    P --> L{Foundation 模块及输出端允许输出?}
    O --> L
    L -- 否 --> C
    L -- 是 --> M([输出结构化日志])
```

数据库管理日志使用 `database`，SQL 日志使用 `database/gorm`；通过 `log.modules` 集中配置级别、禁用和追加过滤，`database.log` 已移除。可用 `database*` 匹配两者。GORM 自身的 SQL 生成开关、慢查询阈值等仍由 gorm.logger 决定，Foundation 模块策略不能恢复 GORM 未生成的日志。详见 [log](../log/README.md#模块策略)。

Manager 生命周期事件使用 `database.manager.ready`、`database.manager.closed`（INFO），启动就绪含 `connections` 和实际使用的 `drivers` 名称集合；这里只表示 Manager 资源组装成功，是否执行启动 Ping 仍由 GORM 配置决定，不承诺外部数据库始终可用。无返回值 cleanup 的关闭错误聚合后只记录 `database.cleanup.failed`（ERROR、`error`）；构造失败同步回滚并返回错误，由启动边界处理。热更新校验拒绝记录 `database.config.rejected`（WARN、`error`），拓扑或插件变化记录 `database.config.restart_required`（WARN），二者保留现有资源。合法池参数变化记录 `database.pool.updated`（INFO、`connections`）。这些低频事件不包含 DSN、AES 密钥或配置全文；SQL 请求日志仍按上述 GORM 策略处理。
