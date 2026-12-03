# 通过空导入发布路由清单

本例演示业务 app 如何启用第三方 Foundation 插件。测试用的业务 proto 声明了 `Catalog.List` 的访问范围 `catalog.read`，以及服务的受众 `shop`。插件在业务注册结束后读取这些 option，通过管理监听提供 `GET /management/routes`。

## 业务接入

在业务 app 的入口添加一行导入，HTTP 和 gRPC 服务继续按已有方式注册。

```go
import _ "github.com/jaggerzhuang1994/kratos-foundation/v2/examples/routeplugin/autoinstall"
```

业务 proto 导入 `gatewaypb/options.proto`，在 service 或 rpc 上声明 option，然后用业务项目原有的生成命令更新 Go 代码。示例的 proto include 目录是 `examples/routeplugin`。[完整业务 proto](testdata/routefixture/contract.proto)

```proto
service Catalog {
  option (example.gateway.audience) = "shop";
  rpc List(google.protobuf.Empty) returns (google.protobuf.Empty) {
    option (google.api.http) = { get: "/catalog" };
    option (example.gateway.required_scope) = "catalog.read";
  }
}
```

只在指定的 app 实例启用时，直接导入 `routeplugin` 并调用 `spec.Use(routeplugin.Install)`。示例中带有 `required_scope` 的已挂载端点进入 `routes`，`audiences` 收集已注册的 gRPC 服务及这些端点所属服务的受众。实际 HTTP 路径包含业务配置的前缀。

## 验证

从仓库根目录运行以下命令。测试用生成的 `RegisterCatalogServer` 注册 gRPC 服务，在本机随机管理端口发送 HTTP 请求，校验 gRPC 方法、HTTP 主绑定及附加绑定。随后组装的第二个实例只链接 proto，返回空清单。

```sh
go test -v ./examples/routeplugin/autoinstall -run TestBlankImportPublishesInstanceRoutes
```

在使用默认管理地址的服务中可以执行 `curl http://127.0.0.1:8001/management/routes`。测试中 `Catalog.List` 的第一条记录如下。

```json
{"transport":"http","method":"GET","path":"/api/catalog","rpc":"routefixture.Catalog.List","scope":"catalog.read"}
```

## 插件作者入口

- [options.proto](gatewaypb/options.proto) 定义服务和方法的扩展字段，协议包可被服务端和客户端共同引用。
- [register.go](autoinstall/register.go) 在 `init` 中登记具名安装函数。业务显式空导入这个包才会自动安装。
- [routes.go](routes.go) 从当前实例的 `GRPCServices()`、`Endpoints()` 和方法描述符构建清单，在组装阶段编码响应。每次组装都会产生独立的 handler 和响应。
- [Foundation 插件契约](../../pkg/plugin/README.md)说明服务枚举范围、HTTP 绑定匹配条件和失败处理。
