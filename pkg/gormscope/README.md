# gormscope

`cursor.go` 负责游标提取及分页查询，`sort_key.go` 负责不同排序键的编码和解码，`scopes.go` 提供常用 GORM 查询作用域。
`gormscope` 提供可复用、方言感知的 GORM 查询 scope，包括 LIKE 匹配、时间范围、页码分页和复合游标分页。
本包不会重新导出 GORM API；应用仍应直接使用 `gorm.io/gorm`。

```go
import "github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/gormscope"
```

## 常用过滤和页码分页

所有列名都通过当前 GORM 方言安全引用，查询值使用占位参数传递。

```go
var users []User

begin := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
end := time.Date(2026, 1, 31, 23, 59, 59, 0, time.UTC)

err := db.Scopes(
    gormscope.Contains("name", keyword),
    gormscope.TimeBetween("created_at", &begin, &end),
    gormscope.Paginate(page, pageSize, 100),
).Find(&users).Error
if err != nil {
    return err
}
```

### LIKE scope

`Contains`、`Prefix` 和 `Suffix` 把输入作为字面值处理，会自动转义 `%`、`_` 和转义字符 `!`。

```go
db.Scopes(gormscope.Contains("name", "100%"))
db.Scopes(gormscope.Prefix("email", "alice_"))
db.Scopes(gormscope.Suffix("filename", ".json"))
```

`Like` 接受显式 LIKE 模式。模式中的字面内容应先调用 `EscapeLike`：

```go
pattern := "%" + gormscope.EscapeLike(userInput) + "%"
db.Scopes(gormscope.Like("name", pattern))
```

### 时间范围

`TimeBetween` 接受两个 `*time.Time`，`TimeBetweenUnixSeconds` 接受两个表示 Unix 秒的 `*int64`。两者都用 `>=` 和 `<=` 过滤时间列，包含端点。任一边界可以为 `nil`，两者都为 `nil` 时不添加条件。

`TimeBetweenUnixSeconds` 在执行查询时把非空边界转成 UTC 时间。显式传入的 `0` 代表 Unix 纪元。结束时间精确到给定的整秒，例如结束时间为 12:00:00 时，12:00:00.001 的记录不在范围内。游标精度不会改变过滤边界。

`TimeBetween` 保留传入时间的时区。SQLite 按文本比较时间时，同一时刻的不同偏移表示可能有不同的排序结果。若同时使用时间游标，写入和过滤都应统一使用 UTC，例如 `time.Unix(seconds, 0).UTC()`，与游标解码的时区一致。

```go
db.Scopes(gormscope.TimeBetween("created_at", &begin, nil))
db.Scopes(gormscope.TimeBetween("created_at", nil, &end))
beginSec, endSec := begin.Unix(), end.Unix()
db.Scopes(gormscope.TimeBetweenUnixSeconds("created_at", &beginSec, &endSec))
```

### 页码分页

`Paginate` 的页码从 1 开始。`maximumPageSize` 为正数时会限制实际 page size；为 0 或负数时不设置上限。

```go
db.Scopes(gormscope.Paginate(2, 50, 100)) // OFFSET 50, LIMIT 50
db.Scopes(gormscope.Paginate(1, 500, 100)) // LIMIT 100
```

`page < 1` 或 `pageSize < 1` 会向 GORM 句柄添加错误，最终通过 `db.Error` 或查询的 `.Error` 返回。

## 游标分页

游标分页按照声明顺序构造字典序条件，同时应用完全相同的排序。最后一个排序键必须唯一，通常使用主键；否则相同排序值的记录可能重复或遗漏。

```go
type User struct {
    ID        uint64
    Score     int64
    CreatedAt time.Time
}

keys := gormscope.SortKeys{
    gormscope.TimeDescSortKey("users.created_at"), // 该列只存整秒
    gormscope.NumberDescSortKey("users.score"),
    gormscope.NumberAscSortKey("users.id"), // 唯一尾键
}

// cursor 是客户端上一页返回的值；第一页传 nil。
var cursor *string
var users []User
err := db.Table("users").
    Scopes(gormscope.ScopeFromSortKey(cursor, keys, ":")).
    Limit(20).
    Find(&users).Error
if err != nil {
    return err
}

var nextCursor *string
if len(keys) > 0 && len(users) > 0 {
    value, err := keys.GetSortKey(users[len(users)-1], ":")
    if err != nil {
        return err
    }
    nextCursor = &value
}
```

按主键查询等无需分页的场景可以传入 `nil` 或空的 `SortKeys`。`ScopeFromSortKey` 会保留原查询，忽略游标和分隔符。此时应跳过游标生成，直接调用 `GetSortKey` 仍会返回 `ErrInvalidCursor`。

有排序键时分隔符必须非空，且每个键都必须有效。`ScopeFromSortKey` 在执行 scope 时读取游标。游标为 `nil` 或空字符串时只添加排序。非空游标必须具有与 `SortKeys` 相同数量的值。

### 时间精度与升级

同一个接口生成和解析游标时必须使用相同的单位。时间键接受 `time.Time` 或非空 `*time.Time`，按选定的单位编码成十进制整数，解码后以 UTC 绑定查询参数。框架不会按位数猜测单位。

| 排序列 | 升序 / 降序 | 以时间降序、ID 升序为例 |
| --- | --- | --- |
| 只存整秒 | `TimeAscSortKey` / `TimeDescSortKey` | `1700000000:42` |
| 有小数秒，如 MySQL `DATETIME(3)`、`DATETIME(6)` | `TimeNanoAscSortKey` / `TimeNanoDescSortKey` | `1700000000123456000:42` |

秒级键用 `Unix()` 舍去小数秒。若列保留了小数秒，截断后的边界与上一页末行的时间不同，即使追加唯一 ID，降序也可能漏行，升序可能重复。纳秒键使用 `UnixNano()`，时间须在 `int64` 纳秒可表示的范围内。

**从 v2.17.1 及更早的纳秒实现升级**时，已有纳秒游标的接口应将原有时间键换成对应的 `TimeNano*` 键，保留排序方向和分隔符。原本在应用层将秒与纳秒相互转换的接口可使用秒级键并同时去掉单位转换。滚动部署期间，每个实例都应按同一外部格式收发游标。

### 排序键类型

| 类型 | 值类型 | 排序方向 |
| --- | --- | --- |
| `TimeAscSortKey` / `TimeNanoAscSortKey` | `time.Time` 或非空 `*time.Time` | 升序 |
| `TimeDescSortKey` / `TimeNanoDescSortKey` | `time.Time` 或非空 `*time.Time` | 降序 |
| `NumberAscSortKey` | Go 整数、无符号整数、浮点数、数值字符串或数值 `fmt.Stringer` | 升序 |
| `NumberDescSortKey` | Go 整数、无符号整数、浮点数、数值字符串或数值 `fmt.Stringer` | 降序 |
| `StringAscSortKey` | `string` | 升序 |
| `StringDescSortKey` | `string` | 降序 |

排序键名称可以是 `column` 或 `table.column`。生成 cursor 时，字段可以通过 Go 字段名、默认数据库列名或显式 GORM column tag 匹配：

```go
type User struct {
    Identifier uint64 `gorm:"column:custom_id"`
}

keys := gormscope.SortKeys{
    gormscope.NumberAscSortKey("users.custom_id"),
}
```

### 分隔符和错误处理

`GetSortKey` 遇到空模型指针或单个字符串键的值为空时返回 `ErrInvalidCursor`。空游标保留给首页。如果字段可能为空，请在排序键末尾加入唯一主键，例如 `SortKeys{StringAscSortKey("name"), NumberAscSortKey("id")}`。复合键允许字符串分量为空。

分隔符不能为空，且字符串排序值不能包含该分隔符。应选择不会出现在业务值中的固定分隔符；如果字符串值无法满足这一约束，应在应用层先使用无歧义编码。

无效排序键、值数量、时间或数值会返回或记录 `ErrInvalidCursor`：

```go
err := db.Scopes(gormscope.ScopeFromSortKey(cursor, keys, ":")).Find(&users).Error
if errors.Is(err, gormscope.ErrInvalidCursor) {
    return errBadCursor
}
```

### 兼容旧接口的游标段数错误

如果旧接口需要单独识别游标缺段或多段，可固定分隔符并提供错误工厂。正常翻页、排序和解码仍由同一套逻辑执行。

```go
var errCursorParts = errors.New("invalid cursor value count")
var page = gormscope.NewCursorScope("|", func() error { return errCursorParts })

// 查询时使用 db.Scopes(page(cursor, keys))，生成游标仍使用 keys.GetSortKey(model, "|")。
```

非空游标的值数量与排序键数量不符时才调用工厂，将它返回的错误原样交给 GORM。该错误不会自动包装 `ErrInvalidCursor`。工厂为 nil 或返回 nil 时使用原有错误。校验排序键和解码值失败仍返回 `ErrInvalidCursor`。空排序键忽略游标，空游标只排序。跨请求复用时，工厂应可并发调用。

## 标识符规则

`QuoteIdentifier` 接受 `column` 或 `table.column`，并使用当前 GORM 方言进行引用。空名称、空组成部分、NUL 字符和超过两段的标识符会被拒绝。

```go
quoted, err := gormscope.QuoteIdentifier(db, "users.name")
```

安全引用只防止标识符改变 SQL 结构，不负责业务授权。如果列名来自请求参数，应用仍必须使用允许列表限制可查询或可排序的字段。

## 正确性与安全边界

- 过滤值和 cursor 值通过 SQL 参数绑定，不直接拼接进 SQL。
- cursor 本身不是加密或签名令牌。客户端可以修改分页边界；需要防篡改时应在应用层签名或封装 cursor。
- 复合游标必须包含唯一尾键，并且查询期间的排序字段应保持稳定。
- cursor 使用的字段类型必须与对应 `SortKey` 类型一致；可空排序字段应先定义明确的 NULL 排序和编码策略。
- `Scope` 可以复用；`Paginate` 不会在执行时修改捕获的分页参数。
- 页码分页的 `maximumPageSize <= 0` 表示不限制，面向外部请求时应始终传入合理的正上限。
- 应用大小上限后，如果 `(page - 1) * pageSize` 超出平台 `int` 范围，scope 会通过 `db.AddError` 拒绝查询，不会回绕到首页。

```mermaid
flowchart TD
    A([分页开始]) --> B[应用 pageSize 上限]
    B --> C{页码和大小有效且 offset 不溢出?}
    C -- 否 --> D[db.AddError 记录输入错误]
    C -- 是 --> E[设置 Offset 和 Limit]
    D --> F([返回 GORM 句柄])
    E --> F
```

## 测试与性能基准

```bash
go test ./pkg/gormscope
go test -race ./pkg/gormscope
go test -bench . ./pkg/gormscope
```
