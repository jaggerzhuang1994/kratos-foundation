// Package plugin 定义应用在组装服务器时安装第三方插件所用的契约。
package plugin

import (
	"net/http"

	"google.golang.org/protobuf/reflect/protoreflect"
)

// Installer 在业务端点全部登记后、服务启动前同步执行。返回错误会中止本次组装。
// 每次调用应创建本实例所需的状态。额外的依赖由插件构造函数显式接收。
type Installer func(Host) error

// Host 只在当前 Installer 调用期间使用。自动插件按名称、当前应用的插件按声明顺序串行安装。
type Host interface {
	// Endpoints 返回当前实例业务 HTTP 和 gRPC 端点的独立切片。proto 描述符为只读。
	Endpoints() []Endpoint
	// GRPCServices 返回本实例实际注册、具有 proto 描述符的业务 gRPC 服务，包括没有方法的服务。
	// 切片按服务全名排序，可通过 Options 和 Methods 读取服务与方法声明。
	GRPCServices() []protoreflect.ServiceDescriptor
	// HandleManagement 在独立管理监听上登记标准 HTTP handler。
	HandleManagement(method, path string, handler http.Handler)
}

// Endpoint 描述实际登记的一个业务传输入口。管理路由和 gRPC 框架服务不进入此快照。
type Endpoint struct {
	// Transport 为 "http"（包含 WebSocket 握手）或 "grpc"。
	Transport string
	// Method 是 HTTP 动词或 gRPC 方法短名。
	Method string
	// Path 是包含路由前缀的 HTTP 路径模板，或 /package.Service/Method。
	Path string
	// ServiceName 是 Foundation 按 proto 推导出的业务发现名，无法确定时为空。
	ServiceName string
	// GRPCMethod 是已注册 gRPC 方法的描述符。没有链接对应描述符的手写服务仍保留 Method 和 Path。
	GRPCMethod protoreflect.MethodDescriptor
	// HTTPBinding 是与实际 HTTP 方法和路径匹配的唯一 proto 方法。手写 handler 也可能占用相同路径，
	// 因此该字段只表示声明匹配。没有匹配或匹配多个方法时为 nil。
	HTTPBinding protoreflect.MethodDescriptor
}
