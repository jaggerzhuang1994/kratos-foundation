# sqlite

在业务组装层空导入本包，向 `pkg/database` 注册 `sqlite3` 驱动；数据库配置的 driver 应为 `sqlite3`，DSN 使用 SQLite 文件路径或 URI。构造入口是 `database.NewManager`，不直接调用本包内部工厂。

本包使用 `gorm.io/driver/sqlite`，构建环境需满足其 CGO 要求。内存库生命周期与物理连接相关，多连接场景需使用合适的共享内存 URI 或限制连接数。

```mermaid
flowchart TD
    A([业务空导入]) --> B[init 注册无状态工厂和错误分类器]
    B --> C[database Manager 按配置调用 factory]
    C --> D[sql.Open 创建 SQLite 连接池]
    D --> E{创建成功?}
    E -- 否 --> F([返回错误])
    E -- 是 --> G[Manager 管理连接与 GORM Dialector]
    G --> H[Wire cleanup 关闭 Manager 持有的资源]
    H --> I([结束])
```

init 不读取配置或创建连接；调用方借用连接，不重复关闭。错误返回 Manager 处理，本适配器不重复记录日志。

本包同名 `driver_test.go` 除登记及连接构造外，还通过公共 Database Manager 验证真实 SQLite 的 CRUD 和 cleanup；Manager 自身的组装、具名隔离、插件及事务核心契约继续在 `pkg/database/manager_test.go` 验证。

## 识别数据库错误

导入本包后，可使用 [`pkg/database` 的统一入口](../../../pkg/database/README.md#识别数据库错误)。分类器检查 `go-sqlite3` 返回的 `sqlite3.Error.ExtendedCode`，根据 [SQLite 扩展错误码](https://www.sqlite.org/rescode.html) 判断约束类型。

| 函数 | 适用情况 | SQLite 扩展码 |
| --- | --- | --- |
| `database.IsDuplicateKey(err)` | 主键、唯一索引或 ROWID 重复 | 1555、2067、2579 |
| `database.IsForeignKeyViolation(err)` | 违反外键约束 | 787 |
| `database.IsCheckConstraintViolation(err)` | 违反 CHECK 约束 | 275 |
| `database.IsNotNullViolation(err)` | 向非空列写入 NULL | 1299 |

开启 `translate_error` 时，[GORM SQLite v1.6.0](https://github.com/go-gorm/sqlite/blob/v1.6.0/error_translator.go) 将 1555、2067 翻译为 `gorm.ErrDuplicatedKey`，将 787 翻译为 `gorm.ErrForeignKeyViolated`。统一入口同时识别这些哨兵错误。关闭 CGO 后，驱动占位实现不提供原始 SQLite 错误类型。
