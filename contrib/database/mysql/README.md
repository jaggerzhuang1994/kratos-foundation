# MySQL 驱动

导入 `contrib/database/mysql` 后，驱动以 `mysql` 名称注册到 `pkg/database`。连接继续使用原有 DSN、`*sql.DB` 连接池和 GORM 方言，资源由 database Manager 的 cleanup 释放。

`driver.go` 在建立物理连接遇到暂时性网络错误时渐进重试：每次建连最多尝试 5 次，总预算 30 秒。首次失败后等待 80–100ms，随后间隔翻倍；调用方取消或期限到达会结束当前拨号和等待。每次新的建连都重新计算尝试次数。

调用方更短的 Context 期限优先。DSN 的 `timeout` 仍限制每一次拨号，`readTimeout`、`writeTimeout` 保持原有 SDK 语义；多次尝试的总耗时包含退避，可以超过单次拨号的 `timeout`。认证、配置和其他非暂时性错误直接返回。

运行期旧连接失效后，由 `database/sql` 剔除并通过同一个池建立新连接。新增重试仅发生在物理建连阶段，不重放 SQL 或事务；当前操作的执行错误仍交给调用方处理。cleanup 关闭连接池后不会重新打开。

## 识别约束错误

将驱动作为普通包导入即可调用下列函数，原有的驱动注册仍会执行。判断只读取错误链，无需数据库连接，也无需更改 `database.gorm.translate_error`。

```go
import "github.com/jaggerzhuang1994/kratos-foundation/v2/contrib/database/mysql"
```

| 函数 | 适用情况 | GORM 错误 | MySQL 错误码 |
| --- | --- | --- | --- |
| `mysql.IsDuplicateKey(err)` | 主键或唯一索引值重复 | `gorm.ErrDuplicatedKey` | 1062、1022、1169、1586 |
| `mysql.IsDuplicateIndexName(err)` | 创建索引时名称重复 | 无对应翻译 | 1061 |
| `mysql.IsForeignKeyViolation(err)` | 父行缺失或仍被引用 | `gorm.ErrForeignKeyViolated` | 1451、1452、1216、1217 |
| `mysql.IsCheckConstraintViolation(err)` | 违反 CHECK 约束 | `gorm.ErrCheckConstraintViolated` | 3819 |

函数同时识别 GORM 错误和 MySQL 驱动的[结构化编号](https://dev.mysql.com/doc/mysql-errors/8.4/en/server-error-reference.html)，支持 `%w` 包装与 `errors.Join`。聚合错误中任一分支命中就返回 `true`，调用方仍须处理其他故障。空错误或只有报错文本时返回 `false`。

主键和多个唯一索引可能共用错误码，翻译后也可能只剩 GORM 错误。若要将某个业务键重复视为幂等成功，应按该键回查并核对业务数据。以上函数不解析错误文本，也不推断具体索引名。

## 建连重试流程

```mermaid
flowchart LR
    A[连接池需要物理连接] --> B[Connector.Connect]
    B --> C{建连结果}
    C -- 成功 --> D[交给原连接池执行 SQL]
    C -- 暂时网络失败 --> E{次数和总预算尚余?}
    E -- 是 --> F[可取消指数退避]
    F --> B
    E -- 否 --> G[返回建连错误]
    C -- 永久错误 --> G
    D --> H[SQL 结果直接返回 不重放]
```
