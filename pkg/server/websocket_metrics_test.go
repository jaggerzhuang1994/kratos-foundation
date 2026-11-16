package server

import (
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/appinfo"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/metrics"
	dto "github.com/prometheus/client_model/go"
)

// metricsWebSocket 启动带指标的 WebSocket 端点 /ws，返回客户端连接、hub 与指标 Provider。
func metricsWebSocket(t *testing.T, handler any, config WebSocketConfig) (*websocket.Conn, *websocketHub, metrics.Provider) {
	t.Helper()
	provider, closeProvider, err := metrics.NewProvider(appinfo.New("websocket-metrics-test"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeProvider)
	spec := NewSpec()
	spec.HTTP().WebSocketWithConfig("/ws", handler, config)
	if err := spec.Validate(); err != nil {
		t.Fatal(err)
	}
	hub := newWebSocketHub()
	if hub.metrics, err = newWebsocketMetrics(provider.Meter("websocket-metrics-test")); err != nil {
		t.Fatal(err)
	}
	server, err := newHTTPServer(nil, nil, spec, newRuntimeTestLogger(t), hub)
	if err != nil {
		t.Fatal(err)
	}
	host := httptest.NewServer(server)
	t.Cleanup(host.Close)
	peer, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(host.URL, "http")+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = peer.Close() })
	return peer, hub, provider
}

// websocketSample 返回指标中标签包含 labels 的样本值：计数器与仪表为数值，直方图为样本数；没有时为 0。
func websocketSample(t *testing.T, provider metrics.Provider, name string, labels map[string]string) float64 {
	t.Helper()
	families, err := provider.PrometheusGatherer().Gather()
	if err != nil {
		t.Fatal(err)
	}
	total := float64(0)
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		for _, sample := range family.Metric {
			if !hasLabels(sample, labels) {
				continue
			}
			switch {
			case sample.Counter != nil:
				total += sample.GetCounter().GetValue()
			case sample.Gauge != nil:
				total += sample.GetGauge().GetValue()
			case sample.Histogram != nil:
				total += float64(sample.GetHistogram().GetSampleCount())
			}
		}
	}
	return total
}

func hasLabels(sample *dto.Metric, labels map[string]string) bool {
	got := map[string]string{}
	for _, label := range sample.Label {
		got[label.GetName()] = label.GetValue()
	}
	for name, value := range labels {
		if got[name] != value {
			return false
		}
	}
	return true
}

// waitWebsocketSample 有界等待指标达到期望值：连接结束在读循环协程里异步登记。
func waitWebsocketSample(t *testing.T, provider metrics.Provider, name string, labels map[string]string, want float64) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		got := websocketSample(t, provider, name, labels)
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s%v = %v, want %v", name, labels, got, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// echoMetricsHandler 原样回发消息；收到 "panic" 时在 OnMessage 中 panic。
type echoMetricsHandler struct{}

func (echoMetricsHandler) OnMessage(c WebSocketConn, data []byte, messageType MessageType) {
	if string(data) == "panic" {
		panic("boom")
	}
	_ = c.Send(messageType, data)
}

// 收发消息、处理耗时与在线连接按端点登记；客户端正常关闭时连接时长记为 client_closed。
func TestWebSocketMetricsMessagesAndClientClose(t *testing.T) {
	peer, _, provider := metricsWebSocket(t, echoMetricsHandler{}, WebSocketConfig{})
	op := map[string]string{"operation": "/ws"}
	waitWebsocketSample(t, provider, "server_websocket_connections", op, 1)
	for _, frame := range []struct {
		kind int
		data string
	}{{websocket.TextMessage, "hello"}, {websocket.BinaryMessage, "abc"}} {
		if err := peer.WriteMessage(frame.kind, []byte(frame.data)); err != nil {
			t.Fatal(err)
		}
		if _, echo, err := peer.ReadMessage(); err != nil || string(echo) != frame.data {
			t.Fatalf("echo %q: %v", echo, err)
		}
	}
	if err := peer.WriteMessage(websocket.TextMessage, []byte("panic")); err != nil {
		t.Fatal(err)
	}
	waitWebsocketSample(t, provider, "server_websocket_message_handle_duration_seconds", map[string]string{"operation": "/ws", "result": "panic"}, 1)
	for name, want := range map[string]float64{
		"server_websocket_messages_received_total": 3,
		"server_websocket_received_bytes_total":    13,
		"server_websocket_sent_bytes_total":        8,
	} {
		if got := websocketSample(t, provider, name, op); got != want {
			t.Fatalf("%s = %v, want %v", name, got, want)
		}
	}
	for labels, want := range map[[2]string]float64{{"type", "text"}: 2, {"type", "binary"}: 1} {
		if got := websocketSample(t, provider, "server_websocket_messages_received_total", map[string]string{labels[0]: labels[1]}); got != want {
			t.Fatalf("received %v = %v, want %v", labels, got, want)
		}
	}
	if got := websocketSample(t, provider, "server_websocket_messages_sent_total", map[string]string{"result": "ok"}); got != 2 {
		t.Fatalf("sent ok = %v, want 2", got)
	}
	if got := websocketSample(t, provider, "server_websocket_message_handle_duration_seconds", map[string]string{"result": "ok"}); got != 2 {
		t.Fatalf("handled ok = %v, want 2", got)
	}

	if err := peer.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	waitWebsocketSample(t, provider, "server_websocket_connections", op, 0)
	waitWebsocketSample(t, provider, "server_websocket_connection_duration_seconds", map[string]string{"operation": "/ws", "close_reason": websocketCloseClient}, 1)
}

// closeOnConnect 在连接建立后由业务主动关闭；panicOnConnect 在 OnConnect 中 panic。
type closeOnConnect struct{}

func (closeOnConnect) OnConnect(c WebSocketConn) { _ = c.Close() }

type panicOnConnect struct{}

func (panicOnConnect) OnConnect(WebSocketConn) { panic("boom") }

// writeFailHandler 关闭底层连接后再发送：写入失败由框架关闭连接。默认在途上限为 1，处理期间读循环在等待槽位，
// 不会先读到错误，关闭原因确定为 write_failed，同时登记一次背压等待。
type writeFailHandler struct{}

func (writeFailHandler) OnMessage(c WebSocketConn, _ []byte, _ MessageType) {
	_ = c.(*websocketClient).conn.UnderlyingConn().Close()
	_ = c.SendText("late")
}

// 各种结束方式按固定原因登记连接时长，在线连接都归零。
func TestWebSocketMetricsCloseReasons(t *testing.T) {
	cases := []struct {
		name    string
		handler any
		config  WebSocketConfig
		act     func(t *testing.T, peer *websocket.Conn, hub *websocketHub)
		reason  string
	}{
		{"server close", closeOnConnect{}, WebSocketConfig{}, func(*testing.T, *websocket.Conn, *websocketHub) {}, websocketCloseServer},
		{"connect panic", panicOnConnect{}, WebSocketConfig{}, func(*testing.T, *websocket.Conn, *websocketHub) {}, websocketClosePanic},
		{"client drops", echoMetricsHandler{}, WebSocketConfig{}, func(t *testing.T, peer *websocket.Conn, _ *websocketHub) {
			_ = peer.UnderlyingConn().Close()
		}, websocketCloseClientError},
		{"message too large", echoMetricsHandler{}, WebSocketConfig{MaxMessageBytes: 4}, func(t *testing.T, peer *websocket.Conn, _ *websocketHub) {
			if err := peer.WriteMessage(websocket.TextMessage, []byte("too large")); err != nil {
				t.Fatal(err)
			}
		}, websocketCloseTooLarge},
		{"shutdown", echoMetricsHandler{}, WebSocketConfig{}, func(t *testing.T, _ *websocket.Conn, hub *websocketHub) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if err := hub.stop(ctx); err != nil {
				t.Fatal(err)
			}
		}, websocketCloseShutdown},
		{"write failed", writeFailHandler{}, WebSocketConfig{}, func(t *testing.T, peer *websocket.Conn, _ *websocketHub) {
			for _, data := range []string{"first", "second"} {
				if err := peer.WriteMessage(websocket.TextMessage, []byte(data)); err != nil {
					t.Fatal(err)
				}
			}
		}, websocketCloseWriteFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			peer, hub, provider := metricsWebSocket(t, tc.handler, tc.config)
			tc.act(t, peer, hub)
			waitWebsocketSample(t, provider, "server_websocket_connection_duration_seconds", map[string]string{"close_reason": tc.reason}, 1)
			waitWebsocketSample(t, provider, "server_websocket_connections", map[string]string{"operation": "/ws"}, 0)
			if tc.reason == websocketCloseWriteFailed {
				if got := websocketSample(t, provider, "server_websocket_messages_sent_total", map[string]string{"result": "error"}); got != 1 {
					t.Fatalf("failed sends = %v, want 1", got)
				}
				if got := websocketSample(t, provider, "server_websocket_backpressure_waits_total", nil); got < 1 {
					t.Fatalf("backpressure waits = %v, want >= 1", got)
				}
			}
		})
	}
}

// 读取错误归类为固定原因；关闭原因只记录第一次，主动关闭后的读取错误不覆盖；未注入指标时各方法为空操作。
func TestWebSocketCloseReasonClassification(t *testing.T) {
	for err, want := range map[error]string{
		&websocket.CloseError{Code: websocket.CloseNormalClosure}:    websocketCloseClient,
		&websocket.CloseError{Code: websocket.CloseGoingAway}:        websocketCloseClient,
		&websocket.CloseError{Code: websocket.CloseNoStatusReceived}: websocketCloseClient,
		&websocket.CloseError{Code: websocket.CloseProtocolError}:    websocketCloseClientError,
		io.ErrUnexpectedEOF:                      websocketCloseClientError,
		errors.Join(websocket.ErrReadLimit, nil): websocketCloseTooLarge,
	} {
		if got := readCloseReason(err); got != want {
			t.Fatalf("readCloseReason(%v) = %q, want %q", err, got, want)
		}
	}
	client := &websocketClient{}
	client.setCloseReason(websocketCloseServer)
	client.setCloseReason(websocketCloseClientError)
	if got := *client.closeReason.Load(); got != websocketCloseServer {
		t.Fatalf("close reason = %q, want first reason", got)
	}
	client.recordClosed()
	var m *websocketMetrics
	ctx := context.Background()
	m.connectionOpened(ctx, "op")
	m.connectionClosed(ctx, "op", websocketCloseServer, time.Second)
	m.messageReceived(ctx, "op", TextMessage, 1)
	m.messageSent(ctx, "op", BinaryMessage, 1, nil)
	m.messageHandled(ctx, "op", "ok", time.Second)
	m.backpressureWaited(ctx, "op")
}
