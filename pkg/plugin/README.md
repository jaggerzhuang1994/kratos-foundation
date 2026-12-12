# Foundation 服务器插件

业务 app 可以空导入第三方库提供的 `autoinstall` 包来启用插件。只想在指定应用启用，或需要由 Wire 提供依赖时，可以在该应用的 Boot 中调用 `spec.Use(gatewayroutes.Install)`。`*bootstrap.Spec` 和 `*server.Spec` 都提供这个入口。插件实现 `func(plugin.Host) error`，其运行时代码可仅依赖 `pkg/plugin`、标准库及它自己使用的 protobuf 包。

## 空导入启用

由第三方库将 `plugin.Register("唯一名称", Install)` 放入独立包的 `init` 中，并检查返回的错误。业务入口导入这个包后，进程内的每个 Foundation 服务器都会安装该插件。只使用插件的 protobuf 协议包时，客户端也可以读取扩展字段。完整的[业务接入示例](../../examples/routeplugin/README.md)包含可以直接运行的测试。

`init` 只登记无状态安装函数。首次调用 `plugin.Registered()` 时冻结声明，每次服务器组装先按名称顺序安装自动插件，再按调用顺序安装 `Use` 声明的插件。无效名称、重复名称、nil 安装函数或冻结后登记都会返回错误。插件安装期间只持有本次实例的端点和路由，注册表的锁在执行安装函数之前释放。

同一个插件选择一种启用方式。显式 `Use` 接收函数，重复传入会重复执行。多个安装函数声明同一管理路由时，组装失败。

## 在业务 proto 中声明 option

插件协议包定义扩展字段，业务 proto 导入该协议。在同一个 RPC 上声明 HTTP 绑定和插件的 method option，在 service 上声明 service option。以下以插件自定义的字符串字段 `required_scope` 和 `audience` 为例。

```proto
service Catalog {
  option (example.gateway.audience) = "shop";
  rpc List(ListRequest) returns (ListReply) {
    option (google.api.http) = { get: "/catalog" };
    option (example.gateway.required_scope) = "catalog.read";
  }
}
```

这两个字段分别扩展 `google.protobuf.MethodOptions` 和 `google.protobuf.ServiceOptions`，使用运行时保留的 options。插件导入定义扩展的 Go 生成包，就可以用其 `E_RequiredScope` 和 `E_Audience` 读取有类型的值。可编译的[业务 proto](../../examples/routeplugin/testdata/routefixture/contract.proto) 和[实际管理监听测试](../../examples/routeplugin/autoinstall/register_test.go)演示了这条链路。

## 在插件中读取声明

```go
func Install(host plugin.Host) error {
    type route struct{ Method, Path, Scope string }
    routes := make([]route, 0)
    for _, ep := range host.Endpoints() {
        md := ep.HTTPBinding
        if md == nil || !proto.HasExtension(md.Options(), gatewaypb.E_RequiredScope) {
            continue
        }
        scope := proto.GetExtension(md.Options(), gatewaypb.E_RequiredScope).(string)
        routes = append(routes, route{ep.Method, ep.Path, scope})
    }
    body, err := json.Marshal(routes)
    if err != nil {
        return err
    }
    host.HandleManagement(http.MethodGet, "/management/routes", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
        w.Header().Set("Content-Type", "application/json")
        _, _ = w.Write(body)
    }))
    return nil
}
```

| 插件输入 | 含义 |
| --- | --- |
| `host.GRPCServices()` | 当前启用的 gRPC server 实际注册且具有描述符的业务服务，含无方法的服务。列表按 proto 全名排序。用 `svc.Options()` 读 service option，用 `svc.Methods()` 遍历协议声明的方法，用 `svc.ParentFile()` 读取文件描述符。 |
| `ep.GRPCMethod` | 对应实际注册的 gRPC 方法，可从 `Options()` 读 method option。框架的 Health、Reflection 等服务和只作为客户端链接的 proto 不会产生业务 gRPC 端点。手写 gRPC 服务缺少描述符时仍可读端点的 `Path` 和 `Method`。 |
| `ep.HTTPBinding` | 在实际枚举的 HTTP 动词和路径上，匹配唯一一个 proto 方法。包括 `additional_bindings`、生成器默认 POST 路由和 WebSocket 的 GET 握手。可从 `md.Parent().Options()` 读取 HTTP-only 服务的 service option。 |

`ep.Path` 保留已注册的完整路径。匹配 HTTP 声明时会去掉 `server.http.path_prefix`。Kratos 枚举时只提供动词和路径。原生 `HandleFunc` 等没有动词的路由无法枚举，额外的原生前缀也可能使绑定无法匹配。缺少匹配或多个 RPC 声明了同一动词和路径时，`HTTPBinding` 为 nil。手写 handler 恰好使用另一个已链接 proto 的动词和路径时也可能得到该绑定，发布方需要自行确定允许公开的服务和 option。

## 安装时机与所有权

- `Use` 只在当前应用声明插件。每次 `NewRuntime` 完成业务 HTTP 和 gRPC 注册后、开始服务之前，同步安装一次。插件声明的先后决定执行顺序。单独启用插件不会开启业务 gRPC。
- 端点按 HTTP、gRPC，再按路径和方法排序。每次读取均返回独立切片，描述符遵循 protobuf 的只读契约。管理端点属于独立的监听配置，插件不会把自己的清单端点再次收进清单。
- `Host` 只在安装函数内使用。在安装时生成响应数据，请求处理器持有该数据。需要配置、日志或业务组件时可由 Wire 构造安装函数，依赖及其 cleanup 归原 provider 持有。
- 安装函数返回错误会中止组装并保留错误链，后续插件停止执行。所有插件的管理路由与 app 直接登记的管理路由统一校验，冲突时启动失败。重新组装会从原始声明开始。监听地址、启停和服务发现行为见[管理 HTTP 路由](../server/README.md#自定义管理-http-路由)。
