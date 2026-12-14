package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-kratos/kratos/v2/metadata"
	"github.com/go-kratos/kratos/v2/middleware"
	kratoshttp "github.com/go-kratos/kratos/v2/transport/http"
	"github.com/gorilla/websocket"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/request"
)

func TestWebSocketPreservesMiddlewareContextUntilConnectionCloses(t *testing.T) {
	for _, mode := range []string{"close", "shutdown", "peer close"} {
		t.Run(mode, func(t *testing.T) {
			handler := &contextWebSocketHandler{handshake: make(chan context.Context, 1), connected: make(chan WebSocketConn, 1), messages: make(chan context.Context, 1), failed: make(chan context.Context, 1), closed: make(chan context.Context, 1)}
			middlewareDone := make(chan struct{})
			propagate := func(next middleware.Handler) middleware.Handler {
				return func(ctx context.Context, req any) (any, error) {
					ctx, cancel := context.WithTimeout(metadata.NewServerContext(ctx, metadata.New(map[string][]string{"x-md-user": {"alice"}})), time.Hour)
					defer close(middlewareDone)
					defer cancel()
					return next(ctx, req)
				}
			}
			hub := newTestWebSocketHub(t)
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), runtimeTestTimeout)
				defer cancel()
				if err := hub.stop(ctx); err != nil {
					t.Errorf("stop websocket hub: %v", err)
				}
			})
			server := kratoshttp.NewServer(kratoshttp.Middleware(propagate))
			// 一条消息仍在处理时也能进入下一次读取。只有读取失败才会调用 OnError，
			// 等待消息槽位时主动关闭可以直接退出。
			newWebSocketServer(newRuntimeTestLogger(t), server, hub).Handle("/ws", "/ws", handler, 0, 2, 0)
			httpServer := httptest.NewServer(server)
			t.Cleanup(httpServer.Close)
			peer, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(httpServer.URL, "http")+"/ws", nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = peer.Close() })
			budget, cancel := context.WithTimeout(t.Context(), runtimeTestTimeout)
			defer cancel()
			select {
			case <-middlewareDone:
			case <-budget.Done():
				t.Fatal("handshake middleware did not return")
			}
			handshake := <-handler.handshake
			assertWebSocketIdentity(t, handshake)
			if _, ok := handshake.Deadline(); !ok {
				t.Error("handshake lost middleware deadline")
			}
			var connection WebSocketConn
			select {
			case connection = <-handler.connected:
			case <-budget.Done():
				t.Fatal("OnConnect not called")
			}
			connectionContext := connection.Request().Context()
			assertWebSocketIdentity(t, connectionContext)
			if err := connectionContext.Err(); err != nil {
				t.Fatalf("handshake return canceled connection: %v", err)
			}
			if _, ok := connectionContext.Deadline(); ok {
				t.Error("connection inherited handshake deadline")
			}
			if err := peer.WriteMessage(websocket.TextMessage, []byte("hello")); err != nil {
				t.Fatal(err)
			}
			select {
			case ctx := <-handler.messages:
				assertWebSocketIdentity(t, ctx)
				if err := ctx.Err(); err != nil {
					t.Errorf("message context canceled before close: %v", err)
				}
			case <-budget.Done():
				t.Fatal("OnMessage not called")
			}
			switch mode {
			case "close":
				err = connection.Close()
			case "shutdown":
				err = hub.stop(budget)
			case "peer close":
				err = peer.Close()
			}
			if err != nil {
				t.Fatal(err)
			}
			select {
			case ctx := <-handler.failed:
				assertWebSocketIdentity(t, ctx)
			case <-budget.Done():
				t.Fatal("OnError not called")
			}
			select {
			case ctx := <-handler.closed:
				assertWebSocketIdentity(t, ctx)
				if !errors.Is(ctx.Err(), context.Canceled) {
					t.Errorf("closed context error = %v, want canceled", ctx.Err())
				}
			case <-budget.Done():
				t.Fatal("OnClose not called")
			}
		})
	}
}

func TestWebSocketRejectedHandshakePreservesMiddlewareContext(t *testing.T) {
	logger, logPath := newBoundaryTestLogger(t)
	handler := &contextWebSocketHandler{handshake: make(chan context.Context, 1), handshakeError: errors.New("handshake rejected")}
	middlewareDone := make(chan struct{})
	propagate := func(next middleware.Handler) middleware.Handler {
		return func(ctx context.Context, req any) (any, error) {
			ctx, cancel := context.WithCancel(metadata.NewServerContext(ctx, metadata.New(map[string][]string{"x-md-user": {"alice"}})))
			defer close(middlewareDone)
			defer cancel()
			return next(ctx, req)
		}
	}
	hub := newTestWebSocketHub(t)
	server := kratoshttp.NewServer(kratoshttp.Middleware(propagate, normalizeErrors(logger)))
	newWebSocketServer(logger, server, hub).Handle("/ws", "/ws", handler, 0, 0, 0)
	server.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/ws", nil))
	<-middlewareDone
	ctx := <-handler.handshake
	assertWebSocketIdentity(t, ctx)
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Errorf("rejected handshake context error = %v, want canceled", ctx.Err())
	}
	if err := hub.stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	line := logDelta(t, logPath, 0)
	if strings.Count(line, "event=server.request.failed") != 1 || strings.Contains(line, "event=server.websocket.upgrade.failed") || strings.Contains(line, "WARN ") {
		t.Fatalf("handshake failure did not use a single error boundary: %s", line)
	}
}

// panicWebSocketHandler 通过实际回调分别覆盖读循环与异步消息恢复边界。
type panicWebSocketHandler struct {
	stage     string
	connected chan struct{}
	message   chan struct{}
}

func (h *panicWebSocketHandler) OnConnect(WebSocketConn) {
	close(h.connected)
	if h.stage == "resolve" {
		panic("private websocket panic payload")
	}
}

func (h *panicWebSocketHandler) OnMessage(WebSocketConn, []byte, MessageType) {
	close(h.message)
	panic("private websocket panic payload")
}

func TestWebSocketPanicDiagnosticsFollowConnectionDebug(t *testing.T) {
	for _, stage := range []string{"resolve", "on_message"} {
		for _, debug := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/debug=%v", stage, debug), func(t *testing.T) {
				logger, logPath := newBoundaryTestLogger(t)
				propagate := func(next middleware.Handler) middleware.Handler {
					return func(ctx context.Context, req any) (any, error) {
						if debug {
							ctx = request.WithDebug(ctx)
						}
						return next(ctx, req)
					}
				}
				hub := newTestWebSocketHub(t)
				handler := &panicWebSocketHandler{stage: stage, connected: make(chan struct{}), message: make(chan struct{})}
				server := kratoshttp.NewServer(kratoshttp.Middleware(propagate), kratoshttp.Endpoint(&url.URL{Scheme: "http", Host: "ws.example"}))
				newWebSocketServer(logger, server, hub).Handle("/ws", "/ws", handler, 0, 0, 0)
				host := httptest.NewServer(server)
				t.Cleanup(host.Close)
				peer, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(host.URL, "http")+"/ws", nil)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = peer.Close() })
				budget, cancel := context.WithTimeout(t.Context(), runtimeTestTimeout)
				defer cancel()
				select {
				case <-handler.connected:
				case <-budget.Done():
					t.Fatal("OnConnect not called")
				}
				if stage == "on_message" {
					if err := peer.WriteMessage(websocket.TextMessage, []byte("private websocket body")); err != nil {
						t.Fatal(err)
					}
					select {
					case <-handler.message:
					case <-budget.Done():
						t.Fatal("OnMessage not called")
					}
				}
				if err := hub.stop(budget); err != nil {
					t.Fatal(err)
				}
				line := logDelta(t, logPath, 0)
				for _, field := range []string{"event=server.websocket.panic.recovered", "stage=" + stage, "panic_type=string", "transport=websocket", "path=/ws", "endpoint=http://ws.example"} {
					if !strings.Contains(line, field) {
						t.Fatalf("panic diagnostic missing %s: %s", field, line)
					}
				}
				if strings.Count(line, "event=server.websocket.panic.recovered") != 1 || strings.Contains(line, "private websocket body") {
					t.Fatalf("panic diagnostics duplicated or disclosed a message body: %s", line)
				}
				// panic 值与堆栈在默认级别就输出，不依赖连接级 debug。
				if !strings.Contains(line, "stack=") || !strings.Contains(line, "panic=private websocket panic payload") {
					t.Fatalf("debug=%v panic value or stack missing: %s", debug, line)
				}
			})
		}
	}
}

func assertWebSocketIdentity(t *testing.T, ctx context.Context) {
	t.Helper()
	md, _ := metadata.FromServerContext(ctx)
	if got := md.Get("x-md-user"); got != "alice" {
		t.Errorf("middleware identity = %q, want alice", got)
	}
}

type contextWebSocketHandler struct {
	handshake      chan context.Context
	connected      chan WebSocketConn
	messages       chan context.Context
	failed         chan context.Context
	closed         chan context.Context
	handshakeError error
}

func (h *contextWebSocketHandler) OnHandshake(r *http.Request) error {
	h.handshake <- r.Context()
	return h.handshakeError
}

func (h *contextWebSocketHandler) OnConnect(c WebSocketConn) { h.connected <- c }

func (h *contextWebSocketHandler) OnMessage(c WebSocketConn, _ []byte, _ MessageType) {
	h.messages <- c.Request().Context()
}

func (h *contextWebSocketHandler) OnClose(c WebSocketConn) { h.closed <- c.Request().Context() }

func (h *contextWebSocketHandler) OnError(c WebSocketConn, _ error) {
	h.failed <- c.Request().Context()
}

type failedWriteListener struct {
	net.Listener
	fail *atomic.Bool
}

func (l *failedWriteListener) Accept() (net.Conn, error) {
	c, e := l.Listener.Accept()
	if e != nil {
		return nil, e
	}
	return &failedWriteConn{Conn: c, fail: l.fail}, nil
}

type failedWriteConn struct {
	net.Conn
	fail *atomic.Bool
}

func (c *failedWriteConn) Write(p []byte) (int, error) {
	if c.fail.Load() {
		return 0, io.ErrClosedPipe
	}
	return c.Conn.Write(p)
}

func TestWebSocketWriteFailureClosesConnectionAndReleasesReadLoop(t *testing.T) {
	hub := newTestWebSocketHub(t)
	handler := newRuntimeWebSocketHandler()
	server := kratoshttp.NewServer()
	newWebSocketServer(newRuntimeTestLogger(t), server, hub).Handle("/ws", "/ws", handler, 0, 0, 0, Upgrader{CheckOrigin: func(*http.Request) bool { return true }})
	var fail atomic.Bool
	host := httptest.NewUnstartedServer(server)
	host.Listener = &failedWriteListener{Listener: host.Listener, fail: &fail}
	host.Start()
	defer host.Close()
	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(host.URL, "http")+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := client.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			t.Errorf("close websocket client: %v", err)
		}
	}()
	connection := receiveRuntimeValue(t, handler.connected)
	fail.Store(true)
	if err := connection.SendText("response"); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("SendText=%v", err)
	}
	select {
	case <-handler.closed:
	case <-time.After(time.Second):
		t.Error("write failure did not close connection; read loop remains blocked")
		if err := client.Close(); err != nil {
			t.Errorf("close blocked websocket client: %v", err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := hub.stop(ctx); err != nil {
		t.Errorf("stop websocket hub: %v", err)
	}
	hub.mu.Lock()
	remaining := len(hub.clients)
	hub.mu.Unlock()
	if remaining != 0 {
		t.Errorf("failed connection remains in hub: %d", remaining)
	}
}

func TestWebSocketStopDeadlineInterruptsBlockedConnectionClose(t *testing.T) {
	hub := newTestWebSocketHub(t)
	handler := newRuntimeWebSocketHandler()
	server := kratoshttp.NewServer()
	newWebSocketServer(newRuntimeTestLogger(t), server, hub).Handle(
		"/ws",
		"/ws",
		handler,
		0,
		0,
		0,
		Upgrader{CheckOrigin: func(*http.Request) bool { return true }},
	)
	host := httptest.NewServer(server)
	defer host.Close()

	peer, _, err := websocket.DefaultDialer.Dial(
		"ws"+strings.TrimPrefix(host.URL, "http")+"/ws",
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := peer.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			t.Errorf("close websocket peer: %v", err)
		}
	}()

	connection := receiveRuntimeValue(t, handler.connected).(*websocketClient)
	connection.writeLock.Lock()
	locked := true
	defer func() {
		if locked {
			connection.writeLock.Unlock()
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	stopped := make(chan error, 1)
	go func() { stopped <- hub.stop(ctx) }()

	var stopErr error
	select {
	case stopErr = <-stopped:
	case <-time.After(100 * time.Millisecond):
		connection.writeLock.Unlock()
		locked = false
		select {
		case <-stopped:
		case <-time.After(time.Second):
			t.Fatal("websocket hub remained blocked after releasing write lock")
		}
		t.Fatal("websocket hub ignored its stop context while a connection close was blocked")
	}
	if !errors.Is(stopErr, context.DeadlineExceeded) {
		t.Fatalf("hub.stop error = %v, want context deadline exceeded", stopErr)
	}
	if err := peer.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	_, _, readErr := peer.ReadMessage()
	if readErr == nil {
		t.Fatal("stop deadline did not force-close the underlying connection")
	}
	var networkError net.Error
	if errors.As(readErr, &networkError) && networkError.Timeout() {
		t.Fatalf("peer only observed its read deadline, not a forced connection close: %v", readErr)
	}

	connection.writeLock.Unlock()
	locked = false
	select {
	case <-handler.closed:
	case <-time.After(time.Second):
		t.Fatal("forced connection close did not release the read loop")
	}
	if !errors.Is(connection.Request().Context().Err(), context.Canceled) {
		t.Fatal("forced connection close did not cancel its context")
	}
}

func TestWebSocketClientRejectsInvalidMessages(t *testing.T) {
	handler := newRuntimeWebSocketHandler()
	_, hub := startConfiguredWebSocket(t, handler, WebSocketConfig{})
	c := receiveRuntimeValue(t, handler.connected)
	if err := c.Send(MessageType(99), nil); err == nil {
		t.Fatal("unsupported message type accepted")
	}
	if err := c.SendJSON(func() {}); err == nil {
		t.Fatal("unmarshalable JSON value accepted")
	}
	for range 2 {
		if err := c.Close(); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), runtimeTestTimeout)
	defer cancel()
	if err := hub.stop(ctx); err != nil {
		t.Fatal(err)
	}
}

type sizeLimitedWebSocketHandler struct {
	messages chan int
	failures chan error
}

func (h *sizeLimitedWebSocketHandler) OnMessage(c WebSocketConn, data []byte, _ MessageType) {
	h.messages <- len(data)
	_ = c.SendText("accepted")
}
func (h *sizeLimitedWebSocketHandler) OnError(_ WebSocketConn, err error) { h.failures <- err }

type blockingWebSocketHandler struct {
	started  chan string
	release  chan struct{}
	finished chan string
	closed   chan struct{}
}

func newBlockingWebSocketHandler() *blockingWebSocketHandler {
	return &blockingWebSocketHandler{
		started:  make(chan string, 3),
		release:  make(chan struct{}),
		finished: make(chan string, 3),
		closed:   make(chan struct{}, 1),
	}
}

func (h *blockingWebSocketHandler) OnMessage(_ WebSocketConn, data []byte, _ MessageType) {
	h.started <- string(data)
	<-h.release
	h.finished <- string(data)
}

func (h *blockingWebSocketHandler) OnClose(WebSocketConn) { h.closed <- struct{}{} }

func TestWebSocketBoundsConcurrentMessageDispatch(t *testing.T) {
	for _, tc := range []struct {
		name        string
		maxInFlight int
		firstBatch  int
	}{
		{name: "default serial", firstBatch: 1},
		{name: "configured parallel", maxInFlight: 2, firstBatch: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler := newBlockingWebSocketHandler()
			peer, hub := startConfiguredWebSocket(t, handler, WebSocketConfig{MaxInFlightMessages: tc.maxInFlight})
			for _, message := range []string{"first", "second", "third"} {
				if err := peer.WriteMessage(websocket.TextMessage, []byte(message)); err != nil {
					t.Fatal(err)
				}
			}

			for range tc.firstBatch {
				receiveRuntimeValue(t, handler.started)
			}
			assertNoRuntimeValue(t, handler.started)

			handler.release <- struct{}{}
			receiveRuntimeValue(t, handler.finished)
			receiveRuntimeValue(t, handler.started)
			for range 2 {
				handler.release <- struct{}{}
				receiveRuntimeValue(t, handler.finished)
			}

			if err := peer.Close(); err != nil {
				t.Fatal(err)
			}
			receiveRuntimeValue(t, handler.closed)
			ctx, cancel := context.WithTimeout(t.Context(), runtimeTestTimeout)
			defer cancel()
			if err := hub.stop(ctx); err != nil {
				t.Fatal(err)
			}
		})
	}
}

type cancelAwareWebSocketHandler struct {
	started  chan struct{}
	canceled chan struct{}
	release  chan struct{}
	closed   chan struct{}
}

func (h *cancelAwareWebSocketHandler) OnMessage(client WebSocketConn, _ []byte, _ MessageType) {
	h.started <- struct{}{}
	<-client.Request().Context().Done()
	h.canceled <- struct{}{}
	<-h.release
}

func (h *cancelAwareWebSocketHandler) OnClose(WebSocketConn) { h.closed <- struct{}{} }

func TestWebSocketCloseWaitsForInFlightMessages(t *testing.T) {
	handler := &cancelAwareWebSocketHandler{
		started:  make(chan struct{}, 1),
		canceled: make(chan struct{}, 1),
		release:  make(chan struct{}),
		closed:   make(chan struct{}, 1),
	}
	peer, hub := startConfiguredWebSocket(t, handler, WebSocketConfig{MaxInFlightMessages: 2})
	if err := peer.WriteMessage(websocket.TextMessage, []byte("request")); err != nil {
		t.Fatal(err)
	}
	receiveRuntimeValue(t, handler.started)
	if err := peer.Close(); err != nil {
		t.Fatal(err)
	}
	receiveRuntimeValue(t, handler.canceled)
	assertNoRuntimeValue(t, handler.closed)
	close(handler.release)
	receiveRuntimeValue(t, handler.closed)

	ctx, cancel := context.WithTimeout(t.Context(), runtimeTestTimeout)
	defer cancel()
	if err := hub.stop(ctx); err != nil {
		t.Fatal(err)
	}
}

// shutdownWebSocketHandler 在 OnMessage 中阻塞到连接 Context 取消，并记录 OnShutdown 与 OnClose 的观察结果。
type shutdownWebSocketHandler struct {
	started  chan struct{}
	shutdown chan error
	closed   chan struct{}
	panics   bool
}

func (h *shutdownWebSocketHandler) OnMessage(client WebSocketConn, _ []byte, _ MessageType) {
	h.started <- struct{}{}
	<-client.Request().Context().Done()
}

func (h *shutdownWebSocketHandler) OnShutdown(ctx context.Context, client WebSocketConn) {
	if client.Request().Context().Err() == nil {
		h.shutdown <- errors.New("connection context not canceled before OnShutdown")
		return
	}
	if _, ok := ctx.Deadline(); !ok {
		h.shutdown <- errors.New("OnShutdown context has no stop budget")
		return
	}
	h.shutdown <- client.SendText("bye")
	if h.panics {
		panic("shutdown failed")
	}
}

func (h *shutdownWebSocketHandler) OnClose(WebSocketConn) { h.closed <- struct{}{} }

// 停机时先取消连接 Context，OnShutdown 仍能发送最后的消息，随后发送 1001 并在读循环退出后执行 OnClose；
// 默认单槽位下读循环正等待在途消息，Context 取消不能让它提前关闭连接。
func TestWebSocketShutdownNotifiesBeforeGoingAway(t *testing.T) {
	for _, panics := range []bool{false, true} {
		t.Run(fmt.Sprintf("panics=%v", panics), func(t *testing.T) {
			handler := &shutdownWebSocketHandler{started: make(chan struct{}, 1), shutdown: make(chan error, 1), closed: make(chan struct{}, 1), panics: panics}
			peer, hub := startConfiguredWebSocket(t, handler, WebSocketConfig{})
			if err := peer.WriteMessage(websocket.TextMessage, []byte("request")); err != nil {
				t.Fatal(err)
			}
			receiveRuntimeValue(t, handler.started)

			ctx, cancel := context.WithTimeout(t.Context(), runtimeTestTimeout)
			defer cancel()
			stopped := make(chan error, 1)
			go func() { stopped <- hub.stop(ctx) }()
			if err := receiveRuntimeValue(t, handler.shutdown); err != nil {
				t.Fatal(err)
			}
			if _, message, err := peer.ReadMessage(); err != nil || string(message) != "bye" {
				t.Fatalf("shutdown message %q %v", message, err)
			}
			if _, _, err := peer.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseGoingAway) {
				t.Fatalf("close frame %v", err)
			}
			receiveRuntimeValue(t, handler.closed)
			if err := receiveRuntimeValue(t, stopped); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestWebSocketShutdownSkipsClosingConnection(t *testing.T) {
	handler := &shutdownWebSocketHandler{started: make(chan struct{}, 1), shutdown: make(chan error, 1), closed: make(chan struct{}, 1)}
	peer, hub := startConfiguredWebSocket(t, handler, WebSocketConfig{})
	if err := peer.WriteMessage(websocket.TextMessage, []byte("request")); err != nil {
		t.Fatal(err)
	}
	receiveRuntimeValue(t, handler.started)
	hub.mu.Lock()
	for client := range hub.clients {
		// 模拟业务关闭已开始、尚未从 hub 移除的窗口。
		client.markClosing()
	}
	hub.mu.Unlock()

	ctx, cancel := context.WithTimeout(t.Context(), runtimeTestTimeout)
	defer cancel()
	if err := hub.stop(ctx); err != nil {
		t.Fatal(err)
	}
	assertNoRuntimeValue(t, handler.shutdown)
	// 读循环可能先观察到关闭并以非 1001 结束连接，这里只要求连接结束且未回调 OnShutdown。
	if _, _, err := peer.ReadMessage(); err == nil {
		t.Fatal("connection still open after hub stop")
	}
}

func TestWebSocketWriteTimeoutConfig(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  time.Duration
		want time.Duration
	}{
		{name: "default", want: writeWait},
		{name: "configured", set: 5 * time.Second, want: 5 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, hub := startConfiguredWebSocket(t, newRuntimeWebSocketHandler(), WebSocketConfig{WriteTimeout: tc.set})
			deadline := time.Now().Add(runtimeTestTimeout)
			for {
				hub.mu.Lock()
				count := len(hub.clients)
				hub.mu.Unlock()
				if count == 1 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("websocket client was not registered")
				}
				time.Sleep(time.Millisecond)
			}
			hub.mu.Lock()
			defer hub.mu.Unlock()
			for client := range hub.clients {
				if client.writeTimeout != tc.want {
					t.Fatalf("write timeout = %v, want %v", client.writeTimeout, tc.want)
				}
			}
		})
	}
}

func startConfiguredWebSocket(t *testing.T, handler any, config WebSocketConfig) (*websocket.Conn, *websocketHub) {
	t.Helper()
	spec := NewSpec()
	spec.HTTP().WebSocketWithConfig("/ws", handler, config)
	if err := spec.Validate(); err != nil {
		t.Fatal(err)
	}
	hub := newTestWebSocketHub(t)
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
	return peer, hub
}

func assertNoRuntimeValue[T any](t *testing.T, values <-chan T) {
	t.Helper()
	select {
	case value := <-values:
		t.Fatalf("unexpected runtime value: %v", value)
	case <-time.After(20 * time.Millisecond):
	}
}

func TestWebSocketMessageLimits(t *testing.T) {
	for _, tc := range []struct {
		name                           string
		limit                          int64
		size                           int
		compressed, fragmented, reject bool
	}{
		{name: "default exact", size: 1 << 20},
		{name: "default over", size: 1<<20 + 1, reject: true},
		{name: "configured exact", limit: 64, size: 64},
		{name: "configured over", limit: 64, size: 65, reject: true},
		{name: "compressed exact", limit: 64, size: 64, compressed: true},
		{name: "compressed over", limit: 64, size: 4096, compressed: true, reject: true},
		{name: "fragmented over", limit: 64, size: 65, fragmented: true, reject: true},
		{name: "explicit unlimited", limit: -1, size: 1<<20 + 1},
		{name: "empty", limit: 64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler := &sizeLimitedWebSocketHandler{messages: make(chan int, 1), failures: make(chan error, 1)}
			spec := NewSpec()
			if strings.HasPrefix(tc.name, "default") {
				spec.HTTP().WebSocket("/ws", handler)
			} else {
				spec.HTTP().WebSocketWithConfig("/ws", handler, WebSocketConfig{MaxMessageBytes: tc.limit, Upgrader: Upgrader{EnableCompression: tc.compressed}})
			}
			if err := spec.Validate(); err != nil {
				t.Fatal(err)
			}
			hub := newTestWebSocketHub(t)
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), runtimeTestTimeout)
				defer cancel()
				if err := hub.stop(ctx); err != nil {
					t.Error(err)
				}
			})
			server, err := newHTTPServer(nil, nil, spec, newRuntimeTestLogger(t), hub)
			if err != nil {
				t.Fatal(err)
			}
			host := httptest.NewServer(server)
			t.Cleanup(host.Close)
			dialer := websocket.Dialer{EnableCompression: tc.compressed, WriteBufferSize: 16, HandshakeTimeout: runtimeTestTimeout}
			peer, _, err := dialer.Dial("ws"+strings.TrimPrefix(host.URL, "http")+"/ws", nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = peer.Close() })
			if err := peer.SetWriteDeadline(time.Now().Add(runtimeTestTimeout)); err != nil {
				t.Fatal(err)
			}
			writer, err := peer.NextWriter(websocket.BinaryMessage)
			if err != nil {
				t.Fatal(err)
			}
			data := strings.Repeat("x", tc.size)
			if tc.fragmented {
				for _, part := range []string{data[:32], data[32:64], data[64:]} {
					if _, err = io.WriteString(writer, part); err != nil {
						break
					}
				}
			} else {
				_, err = io.WriteString(writer, data)
			}
			closeErr := writer.Close()
			if err == nil {
				err = closeErr
			}
			if err != nil && !tc.reject {
				t.Fatal(err)
			}
			if err := peer.SetReadDeadline(time.Now().Add(runtimeTestTimeout)); err != nil {
				t.Fatal(err)
			}
			_, reply, err := peer.ReadMessage()
			if tc.reject {
				if !websocket.IsCloseError(err, websocket.CloseMessageTooBig) {
					t.Fatalf("close=%v want 1009", err)
				}
				select {
				case failure := <-handler.failures:
					if !errors.Is(failure, websocket.ErrReadLimit) {
						t.Fatal(failure)
					}
				case <-time.After(runtimeTestTimeout):
					t.Fatal("missing limit error")
				}
				select {
				case <-handler.messages:
					t.Fatal("oversized message reached handler")
				default:
				}
			} else {
				if err != nil || string(reply) != "accepted" {
					t.Fatalf("reply=%q error=%v", reply, err)
				}
				if size := <-handler.messages; size != tc.size {
					t.Fatalf("size=%d", size)
				}
			}
		})
	}
}
