package server

import (
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/go-kratos/kratos/v2/middleware"
	"github.com/go-kratos/kratos/v2/transport/grpc"
	"github.com/go-kratos/kratos/v2/transport/http"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/plugin"
	"google.golang.org/protobuf/reflect/protoregistry"
)

// HTTPEndpoint 在 HTTPServer 上注册一组应用路由。
// Protocol Buffers 生成的注册函数与 HandleRoute / HandleHTTP / HandleHTTPWriter 经过服务端中间件链；
// 回调里直接用 Kratos 原生 API（srv.Route(...)、srv.HandleFunc 等）注册的路由不经过，见 HTTPServer。
type HTTPEndpoint func(HTTPServer) error

// GRPCService 在 GRPCServer 上注册一个应用服务。
type GRPCService func(GRPCServer) error

// HTTPBuilder 在启动配置阶段记录业务 HTTP 运行选项；所有方法修改同一个 Spec，不能并发调用。
type HTTPBuilder interface {
	// Middleware 以默认业务优先级追加中间件。
	Middleware(...middleware.Middleware) HTTPBuilder
	// MiddlewareSpec 追加带名称或显式优先级的中间件。
	MiddlewareSpec(...MiddlewareSpec) HTTPBuilder
	// Option 追加原生协议选项；Address/Network/Listener 由 Foundation 最终覆盖。
	Option(...http.ServerOption) HTTPBuilder
	// Listener 声明由启用的 HTTP 运行时接管的监听器；nil 使用配置地址惰性绑定。
	Listener(net.Listener) HTTPBuilder
	// Register 追加应用路由注册回调。
	Register(...HTTPEndpoint) HTTPBuilder
	// WebSocket 注册一条 WebSocket 路径及事件处理器，默认消息上限 1 MiB。
	WebSocket(path string, handler any, optionalUpgrader ...Upgrader) HTTPBuilder
	// WebSocketWithConfig 注册带消息上限和握手设置的 WebSocket 端点。
	WebSocketWithConfig(path string, handler any, config WebSocketConfig) HTTPBuilder
	// WebSocketMethod 把 WebSocket 端点挂到 proto 流式方法声明的 GET 路由上，fullMethod 传 gRPC 生成的
	// *_FullMethodName；方法不存在、不是流式或不是唯一一条 GET 规则时 Validate 返回错误。
	WebSocketMethod(fullMethod string, handler any, optionalUpgrader ...Upgrader) HTTPBuilder
	// WebSocketMethodWithConfig 是带消息上限和握手设置的 WebSocketMethod。
	WebSocketMethodWithConfig(fullMethod string, handler any, config WebSocketConfig) HTTPBuilder
}

// GRPCBuilder 在启动配置阶段记录 gRPC 运行选项；所有方法修改同一个 Spec，不能并发调用。
type GRPCBuilder interface {
	// Middleware 以默认业务优先级追加中间件。
	Middleware(...middleware.Middleware) GRPCBuilder
	// MiddlewareSpec 追加带名称或显式优先级的中间件。
	MiddlewareSpec(...MiddlewareSpec) GRPCBuilder
	// Option 追加原生 Kratos gRPC ServerOption。
	Option(...grpc.ServerOption) GRPCBuilder
	// Register 追加应用服务注册回调。
	Register(...GRPCService) GRPCBuilder
}

// Spec 保存业务 HTTP、gRPC 和独立健康检查声明，仅在组装前串行修改。
type Spec struct {
	// http 构造期收集的 HTTP 注册信息。
	http httpSpec
	// grpc 构造期收集的 gRPC 注册信息。
	grpc grpcSpec
	// management 只挂载到独立管理监听的应用路由。
	management ManagementBuilder
	// plugins 由 NewRuntime 在业务端点组装完成后按声明顺序安装。
	plugins []plugin.Installer
	// health 构造期收集的就绪检查。
	health HealthBuilder
}

type httpSpec struct {
	// middlewares 业务声明的 HTTP 中间件及优先级。
	middlewares []MiddlewareSpec
	// options 传给 HTTP 服务构造函数的选项。
	options []http.ServerOption
	// listener 由调用方显式声明，启用 HTTP 并开始构造服务器后转交运行时释放。
	listener net.Listener
	// registrations 按声明顺序保存 HTTP 与 WebSocket 路由。
	registrations []httpRegistration
}

type grpcSpec struct {
	// middlewares 业务声明的 gRPC 中间件及优先级。
	middlewares []MiddlewareSpec
	// options 传给 gRPC 服务构造函数的选项。
	options []grpc.ServerOption
	// services gRPC 服务注册回调。
	services []GRPCService
}

// WebSocketConfig 控制单个端点的握手、接收限制与消息调度，构造时读取，不热更新。
type WebSocketConfig struct {
	// Upgrader 配置协议握手，零值使用 Gorilla 默认行为。
	Upgrader Upgrader
	// MaxMessageBytes 同时限制接收消息的传输载荷与解压后字节；0 使用默认 1 MiB，-1 显式取消上限。
	MaxMessageBytes int64
	// MaxInFlightMessages 限制单连接并发处理的消息数；0 使用默认值 1，负数无效。
	MaxInFlightMessages int
	// WriteTimeout 限制单次 Send 写入一帧的时间；0 使用默认 1s，负数无效。大消息或慢速客户端可适当调大。
	WriteTimeout time.Duration
}

type websocketEndpoint struct {
	// maxMessageBytes 单条消息字节上限；0 使用 1 MiB，-1 不限制，覆盖传输及解压后载荷。
	maxMessageBytes int64
	// maxInFlightMessages 单连接同时执行的 OnMessage 数量；0 使用默认值 1。
	maxInFlightMessages int
	// writeTimeout 单次 Send 的写入截止时长；0 使用默认 1s。
	writeTimeout time.Duration
	// path WebSocket 握手路由路径，须以 / 开头且不可重复。
	path string
	// handler 非 nil 业务对象，须至少实现一种受支持的 WebSocket 回调接口。
	handler any
	// upgrader 可选握手升级器，最多一个；省略时采用默认升级器。
	upgrader []Upgrader
	// method 由 WebSocketMethod 声明时解析出的 proto 方法；path 取自其 GET 规则，operation 为方法全名。
	method protoHTTPMethod
	// methodErr 是 WebSocketMethod 解析失败的原因，由 Validate 返回。
	methodErr error
}

// operation 返回访问日志、指标与限流使用的接口名：按 proto 挂载时为方法全名，否则为路径。
func (e *websocketEndpoint) operation() string {
	if e.method.operation != "" {
		return e.method.operation
	}
	return e.path
}

type httpRegistration struct {
	// endpoint 为普通 HTTP 路由注册回调；与 websocket 仅有一个非 nil。
	endpoint HTTPEndpoint
	// websocket 为 WebSocket 路由配置；指针便于 WebSocketWithConfig 补充同一声明。
	websocket *websocketEndpoint
}

// NewSpec 返回一个空服务定义；零值 Spec 也可以安全使用。
func NewSpec() *Spec {
	return &Spec{}
}

// HTTP 返回业务 HTTP 构建器；默认开启，配置 disable=true 可关闭业务监听。
func (s *Spec) HTTP() HTTPBuilder {
	return &s.http
}

// GRPC 返回业务 gRPC 构建器；有效服务注册默认开启，显式配置优先。
func (s *Spec) GRPC() GRPCBuilder {
	return &s.grpc
}

// Validate 拒绝无效或重复的 WebSocket 端点。
func (s *Spec) Validate() error {
	paths := make(map[string]struct{}, len(s.http.registrations))
	for _, registration := range s.http.registrations {
		if registration.websocket == nil {
			continue
		}
		endpoint := registration.websocket
		if endpoint.methodErr != nil {
			return endpoint.methodErr
		}
		if !strings.HasPrefix(endpoint.path, "/") {
			return fmt.Errorf("websocket path %q must start with /", endpoint.path)
		}
		if endpoint.handler == nil {
			return fmt.Errorf("websocket handler for %q is nil", endpoint.path)
		}
		if !isWebSocketHandler(endpoint.handler) {
			return fmt.Errorf(
				"websocket handler for %q implements no supported handler interface",
				endpoint.path,
			)
		}
		if endpoint.maxMessageBytes < -1 {
			return fmt.Errorf("websocket path %q max message bytes must be -1 or non-negative", endpoint.path)
		}
		if endpoint.maxInFlightMessages < 0 {
			return fmt.Errorf("websocket path %q max in-flight messages must be non-negative", endpoint.path)
		}
		if endpoint.writeTimeout < 0 {
			return fmt.Errorf("websocket path %q write timeout must be non-negative", endpoint.path)
		}
		if len(endpoint.upgrader) > 1 {
			return fmt.Errorf(
				"websocket path %q has %d upgraders; want at most one",
				endpoint.path,
				len(endpoint.upgrader),
			)
		}
		if _, ok := paths[endpoint.path]; ok {
			return fmt.Errorf("websocket path %q is already registered", endpoint.path)
		}
		paths[endpoint.path] = struct{}{}
	}
	return nil
}

// isWebSocketHandler 判断对象是否实现至少一种受支持的 WebSocket 事件接口。
func isWebSocketHandler(handler any) bool {
	if _, ok := handler.(OnHandshakeHandler); ok {
		return true
	}
	if _, ok := handler.(OnConnectHandler); ok {
		return true
	}
	if _, ok := handler.(OnErrorHandler); ok {
		return true
	}
	if _, ok := handler.(OnMessageHandler); ok {
		return true
	}
	_, ok := handler.(OnCloseHandler)
	return ok
}

// Middleware 追加非 nil 的默认优先级业务中间件。
func (s *httpSpec) Middleware(middlewares ...middleware.Middleware) HTTPBuilder {
	for _, middleware := range middlewares {
		if middleware != nil {
			s.middlewares = append(s.middlewares, MiddlewareSpec{
				Priority:   MiddlewarePriorityCustom,
				Middleware: middleware,
			})
		}
	}
	return s
}

// MiddlewareSpec 追加具名或自定义优先级的 HTTP 中间件描述。
func (s *httpSpec) MiddlewareSpec(specs ...MiddlewareSpec) HTTPBuilder {
	s.middlewares = append(s.middlewares, specs...)
	return s
}

// Option 追加非 nil 的原生 HTTP 服务选项。
func (s *httpSpec) Option(options ...http.ServerOption) HTTPBuilder {
	for _, option := range options {
		if option != nil {
			s.options = append(s.options, option)
		}
	}
	return s
}

// Listener 替换自定义监听声明；被替换的对象仍由调用方持有，构造后不得再次修改 Spec。
func (s *httpSpec) Listener(listener net.Listener) HTTPBuilder {
	s.listener = listener
	return s
}

// Register 追加非 nil 的 HTTP 路由注册回调，并与 WebSocket 端点共享声明顺序。
func (s *httpSpec) Register(endpoints ...HTTPEndpoint) HTTPBuilder {
	for _, endpoint := range endpoints {
		if endpoint != nil {
			s.registrations = append(s.registrations, httpRegistration{endpoint: endpoint})
		}
	}
	return s
}

// WebSocket 保存端点定义的独立副本，并与普通 HTTP 路由共享声明顺序，默认消息上限 1 MiB。
// upgrader 切片独立复制；自定义上限使用 WebSocketWithConfig。
func (s *httpSpec) WebSocket(path string, handler any, optionalUpgrader ...Upgrader) HTTPBuilder {
	s.registrations = append(s.registrations, httpRegistration{websocket: &websocketEndpoint{
		path:     path,
		handler:  handler,
		upgrader: append([]Upgrader(nil), optionalUpgrader...),
	}})
	return s
}

// WebSocketWithConfig 复用端点登记校验，保持调用顺序并保存本端点的接收上限。
func (s *httpSpec) WebSocketWithConfig(path string, handler any, config WebSocketConfig) HTTPBuilder {
	s.WebSocket(path, handler, config.Upgrader)
	endpoint := s.registrations[len(s.registrations)-1].websocket
	endpoint.maxMessageBytes = config.MaxMessageBytes
	endpoint.maxInFlightMessages = config.MaxInFlightMessages
	endpoint.writeTimeout = config.WriteTimeout
	return s
}

// WebSocketMethod 在声明时按 proto 解析握手路径；生成代码的描述符在包初始化时已登记，解析失败的原因留给 Validate 返回。
func (s *httpSpec) WebSocketMethod(fullMethod string, handler any, optionalUpgrader ...Upgrader) HTTPBuilder {
	method, err := resolveWebSocketMethod(protoregistry.GlobalFiles, fullMethod)
	path := ""
	if err == nil {
		path = method.routes[0].path
	}
	s.WebSocket(path, handler, optionalUpgrader...)
	endpoint := s.registrations[len(s.registrations)-1].websocket
	endpoint.method, endpoint.methodErr = method, err
	return s
}

// WebSocketMethodWithConfig 复用 WebSocketMethod 的解析，并保存本端点的接收上限。
func (s *httpSpec) WebSocketMethodWithConfig(fullMethod string, handler any, config WebSocketConfig) HTTPBuilder {
	s.WebSocketMethod(fullMethod, handler, config.Upgrader)
	endpoint := s.registrations[len(s.registrations)-1].websocket
	endpoint.maxMessageBytes = config.MaxMessageBytes
	endpoint.maxInFlightMessages = config.MaxInFlightMessages
	endpoint.writeTimeout = config.WriteTimeout
	return s
}

// Middleware 追加非 nil 的默认优先级业务中间件。
func (s *grpcSpec) Middleware(middlewares ...middleware.Middleware) GRPCBuilder {
	for _, middleware := range middlewares {
		if middleware != nil {
			s.middlewares = append(s.middlewares, MiddlewareSpec{
				Priority:   MiddlewarePriorityCustom,
				Middleware: middleware,
			})
		}
	}
	return s
}

// MiddlewareSpec 追加具名或自定义优先级的 gRPC 中间件描述。
func (s *grpcSpec) MiddlewareSpec(specs ...MiddlewareSpec) GRPCBuilder {
	s.middlewares = append(s.middlewares, specs...)
	return s
}

// Option 追加非 nil 的原生 gRPC 服务选项。
func (s *grpcSpec) Option(options ...grpc.ServerOption) GRPCBuilder {
	for _, option := range options {
		if option != nil {
			s.options = append(s.options, option)
		}
	}
	return s
}

// Register 追加非 nil 的 gRPC 服务注册回调。
func (s *grpcSpec) Register(services ...GRPCService) GRPCBuilder {
	for _, service := range services {
		if service != nil {
			s.services = append(s.services, service)
		}
	}
	return s
}

// Health 返回独立的健康检查声明；监听地址、路径与开关由配置决定。
func (s *Spec) Health() *HealthBuilder { return &s.health }

// HealthBuilder 在组装阶段串行声明关键依赖检查，不配置业务 HTTP。
type HealthBuilder struct {
	// checks 按注册顺序执行的关键依赖就绪检查。
	checks []ReadinessCheck
}

// Checks 追加关键依赖检查并复制切片；检查函数必须支持 Context 且可被探针并发调用。
func (s *HealthBuilder) Checks(checks ...ReadinessCheck) *HealthBuilder {
	s.checks = append(s.checks, checks...)
	return s
}
