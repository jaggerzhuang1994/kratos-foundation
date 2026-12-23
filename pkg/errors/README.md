# errors

`errors.go` 定义错误值、通用操作与堆栈处理，`metadata.go` 管理错误附加信息，`grpc.go` 负责 gRPC 状态转换，`validation_error.go` 处理校验错误。
`errors` 在 Kratos 状态错误之上统一 HTTP 状态、gRPC 状态、业务原因码、公开元数据、参数校验信息和内部错误链。业务代码创建错误，传输边界负责选择如何对外编码。

## 后台任务中的诊断

[Cron、Once、Daemon](../job/README.md#失败定位与停机) 和 [Queue Worker](../queue/README.md#处理器失败与停机) 在本地失败日志中读取单条错误链最外层业务错误的显式字段。请使用稳定的原因标识，避免将输入写入 reason。内部故障使用 `WithStack` 保存实际调用帧。旧的 `WithErrStack` 与远端诊断共享元数据，任务日志只取通过校验的本地来源行，不复制整段元数据。多原因聚合错误不拼接不同分支的上下文。

## 记录本地原因

业务拒绝用稳定的 reason。需要说明哪个字段、哪条规则时，在最终返回的结构化错误上显式声明可记录的摘要。

```go
return errors.New(422, "INVALID_QUANTITY", "invalid quantity").
    WithCause(err).
    WithLogFields("field", "quantity", "rule", "positive_integer")
```

`WithLogFields` 返回副本。`LogFields()` 返回带 `error.` 前缀的键值副本，供本地错误日志使用。这些值不进入访问摘要、错误文本、公开 Metadata、HTTP 或 gRPC 响应。跨服务排查时，通过 trace ID 到产生错误的服务查看。重新构造业务错误时，内层的私有字段不会自动并入外层。

- 上限 8 个不同的键，重名覆盖。键以小写英文字母开头，只包含小写字母、数字、下划线，最长 48 字节。保留字段、常见凭据键、不完整的键值对及不支持的值会被忽略。
- 按下划线分隔的完整词段过滤常见敏感键及其复数，例如 `access_tokens`、`credentials`、`api_keys`。含独立 `auth` 词段的键（包括 `auth_stage`）也会被忽略。可用 `stage` 记录固定的校验阶段。被过滤的键不占配额，也不会单独触发 4xx WARN。
- 值只接受 Go 内置布尔、整数、有限浮点数和最长 128 字节的有效 UTF-8 字符串。字符串不能包含控制字符、换行分隔符或等号。
- 调用方负责确认每个值可写入内部日志。不要传入请求正文、个人信息、凭据、SQL、错误原文或任何自由文本。键名过滤不能判定值是否敏感。公开的字段仍由原有协议单独管理。

内部故障在最先拿到底层错误的位置调用 `WithStack`，外层用 `%w` 补充操作，或用业务错误的 `WithCause` 保留原因。

```go
if err != nil {
    return fmt.Errorf("load inventory: %w", errors.WithStack(err))
}
```

`WithStack(nil)` 返回 nil，已有可识别的本地栈时复用错误。它保留 `errors.Is/As` 链，普通格式不输出调用帧。使用 `ErrStack(err)` 或 `FromError(err).SourceLocation()` 可直接查看内部故障的栈或来源，无需先调用 `Normalize`。

栈去重和 5xx 来源定位只沿单条本地原因链查找，遇到远端状态或多分支聚合时停止。已有业务错误用普通 `%w` 包装后，`FromError` 仍返回原状态和它的直接原因。若在状态外使用了 `WithStack`，还会保留包含该栈的包装链。

已在故障现场构造并带栈的业务错误可直接返回。仅在请求出口捕获的栈无法还原已经返回的调用。无需给正常的未命中、输入拒绝或透传的远程错误补栈。

## 创建与包装

```go
err := errors.New(
http.StatusUnprocessableEntity,
"VALIDATION_FAILED",
"name is required",
).
WithReasonCode(42201).
WithMetadata(map[string]string{"request_id": requestID}).
WithCause(cause)
```

`New(code, reason, message)` 中：

- `code` 是 HTTP 状态码；
- `reason` 是稳定、适合程序判断的原因标识；
- `message` 是允许对外展示的消息。

所有 `With...` 方法都返回副本，不修改原错误，因此可以安全地从一个错误模板派生多个实例。

| API                   | 用途                                                |
|-----------------------|-----------------------------------------------------|
| `WithCause`           | 保存内部原因并支持标准 `errors.Is`/`errors.As` 遍历 |
| `WithErrStack`        | 保存调用栈；仅在 `%+v` 或 `ErrStack` 中展开         |
| `SourceLocation`      | 读取首帧文件名和行号，供服务端访问摘要定位错误 |
| `WithReasonCode`      | 设置独立于 HTTP 状态的业务数值码                    |
| `WithMetadata`        | 合并可公开的字符串元数据                            |
| `WithHTTPData`        | 设置 HTTP 响应中的结构化 `data`                     |
| `WithHTTPHeaders`     | 合并 HTTP 错误响应头并去重                          |
| `WithValidationError` | 附加 protobuf 参数校验失败列表                      |

`PublicMetadata`、`HTTPData`、`HTTPHeaders`、`ValidationError`、`ReasonCode` 和 `ErrStack` 分别读取对应状态。`GRPCStatus`
用于服务端 gRPC 编码；`Unwrap`、`Is`、`Error` 和 `Format` 由 Go 错误协议及格式化接口调用，业务代码通常无需直接调用。

## 读取错误

只需要服务端状态时使用 `ServerStatus(err, kind)`。同时读取结构化字段时可用 `state, se := ResolveServerStatus(err, kind)`，两者共用同一次归一化结果。没有本地结构化错误，或归一化改变了状态码或原因时，`se` 为 `nil`。即使状态码和原因相同，超时归一化也可能丢弃原有字段。`se` 可能与输入共享数据，只供读取，不能直接公开。

`SourceLocation()` 只识别 `err_stack` 首帧，返回 `文件名.go:行号`。文件名含扩展名最多 255 字节，行号为最多 10 位的正整数。缺失、格式不符、框架解码的 HTTP 响应或从 gRPC `ErrorInfo` 恢复的远端栈返回空串。旧版错误直接传入的 `err_stack` 无来源标记，仍按相同格式和长度限制解析。请勿把不可信内容写入该字段。

如果 error 接口持有带类型的空指针，`FromError` 和字段读取函数沿用 nil 的返回值，`WithCause` 忽略这个空指针。此时原始接口仍然非 nil，服务端 `Normalize` 会返回安全的 500。包装链和 `errors.Join` 中的空指针会被跳过，其他分支仍参与状态选择。

```go
statusCode := errors.Code(err)
reason := errors.Reason(err)
message := errors.Message(err)
reasonCode := errors.ReasonCode(err)
```

这些辅助函数支持包装错误。对 `nil` 错误，`Code` 和 `ReasonCode` 返回 200，`Message` 返回空字符串，HTTP data 为空，HTTP header
为空集合。

`FromError` 的处理顺序是：

1. 按由外到内的顺序查找明确状态，直接读取本包错误或实现 `GetCode/GetReason/GetMessage/GetMetadata` 的本地错误；
2. 从原始 gRPC status 恢复公开消息及 `ErrorInfo`。记录本地包装上下文时可保留原始 `err`，或使用 `Normalize` 保留包装错误链。
3. 其他错误转换为 500/UNKNOWN，并把原错误文本作为诊断消息。

服务端出口使用 `Normalize(err)`，再交给 HTTP/gRPC 编码器。它保留明确结构化错误的 HTTP 状态、reason 和业务码，
将无结构化信息的未知服务端故障转换为安全的 500/UNKNOWN，原始错误仅存于本地 cause。调用取消返回 499，截止时间超限返回 504；
已明确设置的外层业务状态不会被内部 cause 覆盖。`Normalize(nil)` 返回 nil。`FromError` 是诊断读取 API，不能单独用来保证未知错误的公开消息安全。

旧 `cyberkite_pb` 错误无需更换依赖即可在发送端适配：422 直接从本地状态读取，然后由 Foundation 序列化携带 `http_code=422`。
旧 `http_data` 使用原始 JSON 恢复以保留大整数精度，旧 `http_header` 映射到 HTTP 响应头；metadata 会复制，原错误不被修改。
旧堆栈和 cause 诊断通过服务间 gRPC details 的 `err_stack` 保留，接收端可继续包装和转发；HTTP Encoder 延续 v1 契约并保留 metadata，gRPC 不转发响应头。`err_stack` 是否离开进程受[诊断出口环境约束](#诊断出口环境约束)控制，prod 一律不返回。如果旧发送端已经将 422 丢失成 gRPC Unknown，
且没有携带 `http_code`，接收端无法恢复；不能用独立业务码 `reason_code` 猜测 HTTP 状态。

本包的状态错误使用 HTTP 状态码和 reason 参与 `errors.Is` 匹配。底层 cause 仍可通过 `errors.Is` 和 `errors.As` 访问。

## HTTP 与 gRPC 边界

`GRPCStatus` 把 HTTP 状态映射为 gRPC code，并通过 `google.rpc.ErrorInfo` 传递 reason、业务原因码和公开元数据。对于无法由标准
gRPC code 唯一表示的 HTTP 错误状态，会携带受校验的原始 HTTP 状态码以便往返恢复。

### 网关错误

客户端保留原始错误。使用 `FromError(err)` 读取业务字段，或用 `GRPCStatus(err)` 读取原生 gRPC 状态及详情。客户端访问日志、指标和重试共用 `ClientStatus` 的分类规则，各自保持原有的输出格式和重试约束。

遇到返回空 gRPC 状态的包装器时，框架继续查找内层状态。`GRPCStatus(err)` 按错误树顺序读取首个非空协议状态。归一化和观测时，外层有效状态优先于其 cause。多个聚合分支同时含本地结构化错误和原生 gRPC 状态时，使用第一个本地结构化错误归一化后的状态，不拼接其他分支的 gRPC 码。

网关路由可以在返回出站调用错误时显式调用 `NormalizeGateway(ctx, err, upstream)`。第一个 context 是入口请求。调用完成后，在释放出站 context 前，将已观察到的 `upstreamCtx.Err()` 放入 `UpstreamResult.ContextErr`。Foundation HTTP 解码器读完错误正文后会标记响应已交付，`HTTPResponseReceived(err)` 可以读取这一事实。完整的非 JSON 响应保留 HTTP 状态，正文读取中断时，原始响应头状态仍可用于观测。gRPC 路由须有独立的上游响应证据才设置 `ResponseReceived`，裸 `Canceled` 也可能是本地协议栈产生的。

- 已交付的业务错误保留公开状态和字段。确认收到 gRPC 响应后，即使没有 `ErrorInfo`，也按已收到的状态翻译。通过 `errors.Join` 合并的后续取消或超时不会覆盖已交付的非取消状态，原错误链仍可用 `errors.Is` 检查。两端都取消时优先按入口归因。上游响应前，入口取消映射为 499，入口或出站预算耗尽映射为 504。
- 入口仍然有效且确认上游取消时，网关返回 502 / `UPSTREAM_CANCELED`。网关主动取消出站调用且未收到响应时返回 502 / `OUTBOUND_CANCELED`。没有可靠来源时沿用默认映射。日志可通过 `cancellation.source` 查看 `caller`、`upstream`、`outbound` 或 `unknown`。
- 可信 gRPC→gRPC 路由可返回 `ForwardGRPCStatus(err, &errdetails.ErrorInfo{}, &errdetails.BadRequest{})`。gRPC 出口保留原生 code 和允许的详情类型。调用方须选择可公开的原始消息与详情。生产出口依据公开 `ErrorInfo.reason` 保留原始消息，裸状态沿用默认出口的公开消息规则。生产出口还剥离 `DebugInfo`、`err_stack` 和未知 wire 字段，并过滤包含诊断或不透明 `Any` 的复合详情。这种错误经 HTTP 转发时，使用过滤结果和原有 HTTP 错误结构。生产环境的错误文本也使用过滤后的消息，原始状态仍在内部 cause 链中。

以下内部字段不会出现在 `PublicMetadata` 中：错误栈、业务原因码、HTTP 状态恢复字段、HTTP data、HTTP header
和参数校验详情。不要把秘密、凭据或只供日志使用的内部信息放入普通 metadata。

`PublicMetadata` 只用于公开格式化和构造受限元数据视图；Foundation HTTP Encoder 不使用该视图，而是保留 metadata（`err_stack` 按运行环境剥离），
并从当前错误状态回填 v1 客户端读取的 `http_data`、`http_header`，兼容只解析 metadata 的旧 HTTP Decoder。回填只修改本次编码副本，不修改错误对象；单数 `http_header` 沿用旧 `map[string]string` JSON，只能保存每个响应头的首值，v2 的复数 `http_headers` 继续保存完整多值。公开网关必须在外部响应出口过滤 `err_stack`、HTTP 状态恢复字段、`http_data`、`http_header` 等内部字段；仍需服务 v1 客户端的内部路由须在过滤前完成兼容转换，并保留其识别业务错误所需的 `reason_code`。

HTTP 解码优先使用顶层 `code` 和 `data`。字段缺失时分别回退到 `metadata.reason_code` 和 `metadata.http_data`，显式 `0` 与 `null` 保留原义。业务码缺失或无效时，`ReasonCode()` 返回 HTTP 状态码。

错误正文在大小限制内完整读完时，空正文、非 JSON 和结构化错误都保留实际收到的业务响应头。只有实际头缺失时，才可从错误正文的 `http_headers` 或旧 `http_header` 补齐 `Retry-After`。连接头和旧错误体的编码由每跳传输单独处理。重编码会清除原长度、`ETag`、`Last-Modified`、`Content-MD5`、`Digest`、`Content-Digest` 和 `Repr-Digest`，以免它们与新正文不符。

如果网关已写入 `Retry-After`、`Location`、`Content-Location`、`Content-Disposition`、`Content-Range` 或 `Expires`，错误编码器保留网关的值，并从兼容 JSON 中移除同名上游值。其他多值业务头仍可追加。

客户端仍可用 `HTTPHeaders()` 查看上游返回的多值 `Set-Cookie`。直接返回这类 HTTP 错误时，编码器会从出站响应头和兼容 JSON 中移除上游 `Set-Cookie` 与 `Access-Control-*`。当前服务自行设置的 Cookie 和跨域策略仍然生效。需要写入或清除登录态的路由应先校验 Cookie，再显式写入当前响应。对外网关仍应按路由限制其余可转发的头。

`WithHTTPData` 面向可 JSON 编码的数据。读取 `HTTPData` 得到独立副本；调用方不应依赖自定义 Go 类型在 JSON 边界后仍保持原具体类型。
数字以 `json.Number` 保留，避免大整数或高精度小数在快照复制和 HTTP 往返中被 `float64` 舍入；需要计算时由调用方显式转换。

## 参数校验错误

`ParseValidationError` 识别 protoc-gen-validate 生成的单条或聚合校验错误，并转换为稳定的 `ValidationError`：

```go
validationErrors := errors.ParseValidationError(request.ValidateAll())
err := errors.New(400, "VALIDATION_FAILED", "invalid request").
WithValidationError(validationErrors)
```

无法识别的非空错误会保留为一条 `unknown` 记录；传入 `nil` 返回 `nil`。

`ValidationError` 实现 `error`、`json.Marshaler` 和 `json.Unmarshaler`，对应方法为 `Error`、`MarshalJSON` 和
`UnmarshalJSON`。它的公开字段 `Field`、`Reason`、`Cause`、`Key` 和 `ErrorName` 是稳定传输表示；调用方应优先通过
`ParseValidationError` 构造，而不是依赖具体生成器错误类型。

`SupportPackageIsVersion1` 只供生成代码做编译期兼容性断言，业务代码不应引用。

## 日志与公开信息

- `Error()`、`%s` 和 `%v` 只输出公开状态与公开 metadata。
- `%+v` 和 `ErrStack` 会包含调用栈及底层 cause，可用于受控内部日志；随响应离开进程时受诊断出口环境约束，prod 不返回。
- `message`、HTTP data、validation error 和普通 metadata 都可能离开进程，必须在创建错误时完成脱敏。
- 底层包应返回带 `%w` 的原因错误；决定 HTTP/gRPC 呈现的边界层再创建本包状态错误。

### HTTP data 跨 gRPC 恢复

可 JSON 编码的 `WithHTTPData` 快照通过 `ErrorInfo.Metadata` 的私有 `http_data` 字段传输，
`FromError` 恢复后可继续供 HTTP 网关编码或再次经 gRPC 转发。数字保留为 `json.Number`；
栈通过独立私有 `err_stack` 字段传输，HTTP headers 不随之传输。不可编码的数据或损坏的远端 JSON 会被省略，错误身份保持不变。

```mermaid
flowchart LR
 A[业务错误 WithHTTPData] --> B{JSON 可编码?}
 B -- 是 --> C[gRPC ErrorInfo 私有 http_data]
 B -- 否 --> D[只传错误身份和已有元数据]
 C --> E{FromError 收到有效 JSON?}
 E -- 是 --> F[恢复独立 data 快照并保留数字精度]
 E -- 否 --> D
 F --> G[HTTP 网关编码或 gRPC 再次转发]
 D --> H[返回无 data 的错误]
```

### 诊断出口环境约束

`err_stack` 只在 `env.ExposeDiagnostics()` 为 true 时随错误响应发送。HTTP 使用 `CapturedStack()` 保留错误链中已经采集或收到的栈，gRPC 使用 `ErrStack()` 保留栈和 cause 诊断。HTTP 转发从 gRPC 收到的诊断时也会保留其中已有的文本。本地 `ErrStack`、`%+v` 和源服务日志独立于响应出口判断。

| `APP_ENV` | `APP_DEBUG` | HTTP 响应 `metadata.err_stack` | gRPC `ErrorInfo.err_stack` |
| --- | --- | --- | --- |
| `local` / `dev` / `test`（含未设置） | 任意 | 返回 | 返回 |
| `pre` | `true` | 返回 | 返回 |
| `pre` | 未设置、`false` 或非法值 | 不返回 | 不返回 |
| `prod` | 任意 | 不返回 | 不返回 |
| 非法环境名 | 任意 | 不返回 | 不返回 |

每跳都按发送端环境执行诊断出口判断。`prod` 即使接收到了其他环境传来的 `err_stack`，HTTP 和 gRPC 出口也会剥离。生产排障通过 `trace.id` 关联客户端访问日志和源服务错误日志。

```mermaid
flowchart TD
 A([错误编码: HTTP Encoder 或 GRPCStatus]) --> B{APP_ENV}
 B -- local/dev/test --> E[保留 err_stack]
 B -- pre --> C{APP_DEBUG=true?}
 C -- 是 --> E
 C -- 否或非法 --> F[剥离 err_stack]
 B -- prod 或非法 --> F
 E --> G([写出响应])
 F --> G
```

### 服务间堆栈与网关出口

HTTP 解码器与 `FromError` 都保留收到的 `err_stack`。业务通过 `WithCause(err)` 或 `%w` 包装后，诊断会沿错误链收集已保存的栈并跳过重复片段。需要定位新增失败阶段时使用 `WithErrStack` 显式采集本地栈。Go 错误对象及 `errors.Is/As` 身份仅在本进程内有效。

v1/v2 gRPC 双向互调共享标准 gRPC status 与 `ErrorInfo`，标准映射状态、reason、`reason_code`、HTTP data 和普通 metadata 均可恢复。v2 额外使用 `http_code` 精确保留 422 等映射为 `Unknown` 的 HTTP 状态；旧 v1 发送端不携带、旧 v1 接收端也不读取该字段，因此只要任一端仍是 v1，非标准 HTTP 状态可能退化为 500，业务判断仍应使用 reason/`reason_code`。响应头不通过 gRPC ErrorInfo 传播。

网关先用 `errors.ErrStack(err)` 或 `%+v` 记录内部诊断；Foundation HTTP Encoder 会保留 metadata（`err_stack` 按运行环境剥离），并回填 v1 HTTP Decoder 使用的 `http_data`、`http_header`。内部 v1 调用方在过滤前消费兼容字段；公网出口必须过滤 `err_stack`、`http_data`、`http_header` 等内部字段，但按兼容范围保留 `reason_code`。如果网关对外提供 gRPC，也需要在该出口过滤 ErrorInfo 中的内部字段；不能把内部 gRPC status 原样返回公网客户端。本次只修改 Foundation，不代表外部网关已完成改造。

```mermaid
flowchart LR
 A[服务 A: 原始栈与 cause] --> B[gRPC details: err_stack]
 B --> C[服务 B: 恢复并包装错误]
 C --> D[gRPC details: 累积诊断]
 D --> E[网关: 记录完整诊断]
 E --> H[Foundation HTTP Encoder: 保留完整 metadata 并回填 v1 data/header]
 H --> I{内部 v1 客户端?}
 I -- 是 --> J[在过滤前消费 reason_code http_data http_header]
 I -- 否 --> F[网关公开出口: 过滤内部字段并按兼容范围保留 reason_code]
 J --> G
 F --> G[客户端: 公开状态与业务数据]
```
