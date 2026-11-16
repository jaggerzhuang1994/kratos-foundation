package server

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/gorilla/websocket"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// WebSocket 连接关闭原因，作为 server_websocket_connection_duration_seconds 的 close_reason 标签。
// 取值固定，避免把错误文本写进标签。
const (
	// websocketCloseClient 客户端发送正常关闭帧（1000/1001/无状态码）。
	websocketCloseClient = "client_closed"
	// websocketCloseClientError 客户端异常断开：非正常关闭码、未发关闭帧直接断开或读取出错。
	websocketCloseClientError = "client_error"
	// websocketCloseTooLarge 客户端消息超过 MaxMessageBytes。
	websocketCloseTooLarge = "message_too_large"
	// websocketCloseServer 业务调用 Close 主动关闭。
	websocketCloseServer = "server_closed"
	// websocketCloseWriteFailed 写入失败（含写超时）后由框架关闭。
	websocketCloseWriteFailed = "write_failed"
	// websocketCloseShutdown 服务停机关闭（1001 Going Away 或停机预算耗尽强制关闭）。
	websocketCloseShutdown = "shutdown"
	// websocketClosePanic OnConnect 等连接级回调 panic 后关闭。
	websocketClosePanic = "panic"
)

// websocketConnectionBuckets 覆盖 1 秒到 24 小时：长连接的存活时间远超请求耗时的默认分桶。
// Foundation metrics.Provider 的秒单位 View 会统一换成 100µs–24h 的桶（同样覆盖这些边界），这里的建议桶供其他 Provider 使用。
var websocketConnectionBuckets = []float64{1, 5, 30, 60, 300, 900, 1800, 3600, 7200, 21600, 43200, 86400}

// websocketHandleBuckets 覆盖 5ms 到 30s 的单条消息处理耗时。
var websocketHandleBuckets = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30}

// websocketMetrics 记录服务端 WebSocket 连接与消息指标；握手结果由 HTTP 请求指标记录（成功为 101）。
// 所有方法对 nil 接收者为空操作，未注入指标 Provider 时不记录。
type websocketMetrics struct {
	// connections 当前在线连接数，标签 operation。
	connections metric.Int64UpDownCounter
	// lifetime 已关闭连接的存活时长，标签 operation、close_reason。
	lifetime metric.Float64Histogram
	// received 收到的完整消息数，标签 operation、type。
	received metric.Int64Counter
	// receivedBytes 收到的消息载荷字节数，标签 operation。
	receivedBytes metric.Int64Counter
	// sent 发送尝试数，标签 operation、type、result。
	sent metric.Int64Counter
	// sentBytes 成功发送的消息载荷字节数，标签 operation。
	sentBytes metric.Int64Counter
	// handled 单条消息的 OnMessage 耗时，标签 operation、result。
	handled metric.Float64Histogram
	// backpressure 读循环因在途消息已满而等待的次数，标签 operation。
	backpressure metric.Int64Counter
}

// newWebsocketMetrics 在启动期创建固定指标，命名冲突尽早暴露。
func newWebsocketMetrics(meter metric.Meter) (*websocketMetrics, error) {
	m := &websocketMetrics{}
	var errs []error
	add := func(err error) { errs = append(errs, err) }
	var err error
	m.connections, err = meter.Int64UpDownCounter("server_websocket_connections", metric.WithDescription("Open server WebSocket connections."))
	add(err)
	m.lifetime, err = meter.Float64Histogram("server_websocket_connection_duration_seconds", metric.WithUnit("s"),
		metric.WithDescription("Lifetime of closed server WebSocket connections."), metric.WithExplicitBucketBoundaries(websocketConnectionBuckets...))
	add(err)
	m.received, err = meter.Int64Counter("server_websocket_messages_received_total", metric.WithDescription("Complete WebSocket messages received."))
	add(err)
	m.receivedBytes, err = meter.Int64Counter("server_websocket_received_bytes_total", metric.WithUnit("By"), metric.WithDescription("WebSocket message payload bytes received."))
	add(err)
	m.sent, err = meter.Int64Counter("server_websocket_messages_sent_total", metric.WithDescription("WebSocket message send attempts."))
	add(err)
	m.sentBytes, err = meter.Int64Counter("server_websocket_sent_bytes_total", metric.WithUnit("By"), metric.WithDescription("WebSocket message payload bytes sent."))
	add(err)
	m.handled, err = meter.Float64Histogram("server_websocket_message_handle_duration_seconds", metric.WithUnit("s"),
		metric.WithDescription("Time spent in OnMessage per WebSocket message."), metric.WithExplicitBucketBoundaries(websocketHandleBuckets...))
	add(err)
	m.backpressure, err = meter.Int64Counter("server_websocket_backpressure_waits_total",
		metric.WithDescription("Times the read loop waited because in-flight messages reached MaxInFlightMessages."))
	add(err)
	if err := errors.Join(errs...); err != nil {
		return nil, fmt.Errorf("create websocket metrics: %w", err)
	}
	return m, nil
}

func (m *websocketMetrics) connectionOpened(ctx context.Context, operation string) {
	if m == nil {
		return
	}
	m.connections.Add(ctx, 1, metric.WithAttributes(attribute.String("operation", operation)))
}

func (m *websocketMetrics) connectionClosed(ctx context.Context, operation, reason string, lifetime time.Duration) {
	if m == nil {
		return
	}
	m.connections.Add(ctx, -1, metric.WithAttributes(attribute.String("operation", operation)))
	m.lifetime.Record(ctx, lifetime.Seconds(), metric.WithAttributes(attribute.String("operation", operation), attribute.String("close_reason", reason)))
}

func (m *websocketMetrics) messageReceived(ctx context.Context, operation string, messageType MessageType, size int) {
	if m == nil {
		return
	}
	m.received.Add(ctx, 1, metric.WithAttributes(attribute.String("operation", operation), attribute.String("type", messageType.label())))
	m.receivedBytes.Add(ctx, int64(size), metric.WithAttributes(attribute.String("operation", operation)))
}

func (m *websocketMetrics) messageSent(ctx context.Context, operation string, messageType MessageType, size int, err error) {
	if m == nil {
		return
	}
	result := "ok"
	if err != nil {
		result = "error"
	}
	m.sent.Add(ctx, 1, metric.WithAttributes(attribute.String("operation", operation), attribute.String("type", messageType.label()), attribute.String("result", result)))
	if err == nil {
		m.sentBytes.Add(ctx, int64(size), metric.WithAttributes(attribute.String("operation", operation)))
	}
}

func (m *websocketMetrics) messageHandled(ctx context.Context, operation, result string, duration time.Duration) {
	if m == nil {
		return
	}
	m.handled.Record(ctx, duration.Seconds(), metric.WithAttributes(attribute.String("operation", operation), attribute.String("result", result)))
}

func (m *websocketMetrics) backpressureWaited(ctx context.Context, operation string) {
	if m == nil {
		return
	}
	m.backpressure.Add(ctx, 1, metric.WithAttributes(attribute.String("operation", operation)))
}

// label 返回消息类型的固定标签值。
func (t MessageType) label() string {
	if t == BinaryMessage {
		return "binary"
	}
	return "text"
}

// readCloseReason 把读循环结束的错误归类为关闭原因。
func readCloseReason(err error) string {
	if errors.Is(err, websocket.ErrReadLimit) {
		return websocketCloseTooLarge
	}
	if websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway, websocket.CloseNoStatusReceived) {
		return websocketCloseClient
	}
	return websocketCloseClientError
}
