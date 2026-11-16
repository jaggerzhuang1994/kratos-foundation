package client

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"

	kratoserrors "github.com/go-kratos/kratos/v2/errors"
	"github.com/go-kratos/kratos/v2/middleware"
	"github.com/go-kratos/kratos/v2/transport"
	stdgrpc "google.golang.org/grpc"

	metricsmiddleware "github.com/jaggerzhuang1994/kratos-foundation/v2/internal/middleware/metrics"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/metrics"
)

// HTTPInstrumentation 描述一个不经过 Factory 的 HTTP 下游，用于 InstrumentHTTP。
type HTTPInstrumentation struct {
	// Name 是下游名称（如 merchant-callback、eth-node），作为指标 operation 的第一段，告警与面板按它归为一个下游。
	// 必填，不能含 "/" 或首尾空白；必须是固定的低基数值，不能放商户地址、ID 等。
	Name string
	// Operation 可选，返回 operation 第二段（如 JSON-RPC 方法名），原样使用、不再脱敏，必须是固定的低基数值。
	// 为 nil 或返回空串时使用脱敏后的 URL 路径（见 InstrumentHTTP）；路径为空或 "/" 时使用请求方法（GET、POST）。
	// 路径由外部决定的下游（商户回调等，每个商户一个路径）必须提供 Operation，否则序列数随商户数增长。
	Operation func(*http.Request) string
}

// InstrumentHTTP 包装 next，让每次 RoundTrip 写入与 Factory 客户端相同的 client_requests_code_total、
// client_requests_seconds（kind=http，operation=/<Name>/<操作>，code 为 HTTP 状态码）。
// 默认的操作是 URL 路径（不含查询串），逐段脱敏后使用：纯数字、UUID、0x 开头的十六进制段记为 {id}；
// 长度至少 16 且含数字、或长度至少 32 的段（API Key、链上地址等）记为 {token}。例如 /v2/<key> 记为 /eth-node/v2/{token}。
// next 为 nil 时使用 http.DefaultTransport。只记录指标：不改变请求、响应与错误，不重试、不加超时、不做链路追踪。
// 网络错误按框架错误归一化计入状态码（取消 499、超时 504、其他 500）；非 2xx 响应按实际状态码计入，调用方仍拿到原响应。
// 同一个 Provider 上多次调用共用同一组指标；返回的 RoundTripper 可并发使用。
func InstrumentHTTP(provider metrics.Provider, next http.RoundTripper, instrumentation HTTPInstrumentation) (http.RoundTripper, error) {
	if err := validateDownstreamName(instrumentation.Name); err != nil {
		return nil, err
	}
	observe, err := metricsmiddleware.Client(provider, nil)
	if err != nil {
		return nil, err
	}
	if next == nil {
		next = http.DefaultTransport
	}
	return &instrumentedRoundTripper{next: next, observe: observe, instrumentation: instrumentation}, nil
}

// InstrumentGRPC 返回自行管理的 gRPC 连接（grpc.NewClient 等）用的 Unary 拦截器，写入与 Factory 客户端相同的
// client_requests_* 指标（kind=grpc，operation=/<name><完整方法名>，如 /tron-node/protocol.Wallet/GetNowBlock；
// code 为 gRPC 状态经框架错误归一化后的 HTTP 状态码，与 Factory 客户端一致）。name 的要求同 HTTPInstrumentation.Name。只记录指标，不改变调用结果。
// 流式调用不经过 Unary 拦截器，不记录。
func InstrumentGRPC(provider metrics.Provider, name string) (stdgrpc.UnaryClientInterceptor, error) {
	if err := validateDownstreamName(name); err != nil {
		return nil, err
	}
	observe, err := metricsmiddleware.Client(provider, nil)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, method string, req, reply any, cc *stdgrpc.ClientConn, invoker stdgrpc.UnaryInvoker, opts ...stdgrpc.CallOption) error {
		if observe == nil {
			return invoker(ctx, method, req, reply, cc, opts...)
		}
		var callErr error
		// 实际调用用原始 ctx：带指标 Transporter 的 ctx 只给指标中间件
		handler := observe(func(context.Context, any) (any, error) {
			callErr = invoker(ctx, method, req, reply, cc, opts...)
			return nil, callErr
		})
		_, _ = handler(transport.NewClientContext(ctx, &instrumentTransporter{kind: transport.KindGRPC, operation: "/" + name + method}), req)
		return callErr
	}, nil
}

// validateDownstreamName 保证 operation 的第一段就是下游名：告警按 /<第一段>/ 归组。
func validateDownstreamName(name string) error {
	if name == "" || strings.TrimSpace(name) != name || strings.Contains(name, "/") {
		return errors.New("client instrumentation requires a downstream name without slashes or surrounding spaces")
	}
	return nil
}

type instrumentedRoundTripper struct {
	// next 是实际发送请求的 RoundTripper，由调用方所有。
	next http.RoundTripper
	// observe 是框架 client 指标中间件；指标被配置关闭时为 nil。
	observe middleware.Middleware
	// instrumentation 决定下游名与 operation。
	instrumentation HTTPInstrumentation
}

func (t *instrumentedRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.observe == nil {
		return t.next.RoundTrip(req)
	}
	var (
		resp *http.Response
		err  error
	)
	handler := t.observe(func(context.Context, any) (any, error) {
		resp, err = t.next.RoundTrip(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
			// 只给指标中间件看的状态错误：让 code 标签记录实际状态码，调用方拿到的仍是原响应和 nil 错误
			return nil, kratoserrors.New(resp.StatusCode, "", "")
		}
		return nil, nil
	})
	operation := ""
	if t.instrumentation.Operation != nil {
		operation = t.instrumentation.Operation(req)
	}
	if operation == "" {
		operation = sanitizePath(req.URL.Path)
	}
	if operation == "" {
		operation = req.Method
	}
	_, _ = handler(transport.NewClientContext(req.Context(), &instrumentTransporter{
		kind: transport.KindHTTP, operation: "/" + t.instrumentation.Name + "/" + operation,
	}), req)
	return resp, err
}

var (
	// idSegment 匹配记为 {id} 的路径段：纯数字、UUID、0x 开头的十六进制（交易哈希、EVM 地址）。
	idSegment = regexp.MustCompile(`^(?:[0-9]+|[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}|0[xX][0-9a-fA-F]+)$`)
	// hasDigit 用于区分 getBlockByNumber 这类全字母的方法名与含数字的密钥、地址。
	hasDigit = regexp.MustCompile(`[0-9]`)
)

// sanitizePath 把 URL 路径逐段脱敏，返回不带前导 "/" 的结果；路径为空或只有 "/" 时返回空串，由调用方回退为请求方法。
// 只做标签基数与密钥保护，不保证区分所有业务路径：同模式的不同路径会合并为一条序列。
func sanitizePath(path string) string {
	segments := strings.Split(strings.Trim(path, "/"), "/")
	for i, segment := range segments {
		switch {
		case idSegment.MatchString(segment):
			segments[i] = "{id}"
		case len(segment) >= 32 || (len(segment) >= 16 && hasDigit.MatchString(segment)):
			segments[i] = "{token}"
		}
	}
	return strings.Join(segments, "/")
}

// instrumentTransporter 只给指标中间件提供 kind 与 operation（Kratos 指标中间件只读这两个方法）。
// 嵌入的 Transporter 为 nil，其余方法不会被调用：带它的 Context 只交给指标中间件，不传给实际请求。
type instrumentTransporter struct {
	transport.Transporter
	// kind 是 http 或 grpc。
	kind transport.Kind
	// operation 是 /<下游名>/<操作>。
	operation string
}

func (t *instrumentTransporter) Kind() transport.Kind { return t.kind }
func (t *instrumentTransporter) Operation() string    { return t.operation }
