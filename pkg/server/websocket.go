package server

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	log2 "github.com/go-kratos/kratos/v2/log"
	"github.com/go-kratos/kratos/v2/transport"
	"github.com/go-kratos/kratos/v2/transport/http"
	"github.com/gorilla/websocket"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/log"
)

// Upgrader 配置 Gorilla WebSocket 协议升级行为。
type Upgrader = websocket.Upgrader

// MessageType 标识 WebSocket 文本帧或二进制帧。
type MessageType int

const (
	// TextMessage 表示 UTF-8 文本帧。
	TextMessage MessageType = iota + 1
	// BinaryMessage 表示二进制帧。
	BinaryMessage
)

type websocketServer struct {
	// log WebSocket 服务日志入口。
	log log.Logger
	// router 注册握手端点的 HTTP 路由器。
	router *http.Router
	// hub 所属运行时共享的连接集合。
	hub *websocketHub
}

// newWebSocketServer 把 WebSocket 路由注册与连接生命周期集中到一个服务对象。
func newWebSocketServer(
	log log.Logger,
	httpServer HTTPServer,
	hub *websocketHub,
) *websocketServer {
	srv := &websocketServer{
		hub: hub,
		log: log.WithModule("server/websocket").With(
			"transport", "websocket",
			"client", log2.Valuer(func(ctx context.Context) any {
				request, ok := http.RequestFromServerContext(ctx)
				if ok {
					return request.RemoteAddr
				}
				return ""
			}),
		),
	}
	if httpServer != nil {
		srv.router = httpServer.Route("/")
	}
	return srv
}

// Handle 在 HTTP 路由上注册一条 WebSocket 端点。
func (s *websocketServer) Handle(
	path string,
	operation string,
	handler any,
	maxMessageBytes int64,
	maxInFlightMessages int,
	writeTimeout time.Duration,
	optionalUpgrader ...Upgrader,
) {
	if s.router == nil {
		s.log.With("event", "server.websocket.endpoint.skipped", "path", path, "reason", "http_disabled").Warn("websocket endpoint skipped")
		return
	}

	var upgrader = Upgrader{}
	if len(optionalUpgrader) != 0 {
		upgrader = optionalUpgrader[0]
	}

	rlog := s.log.With("path", path)
	s.router.Handle("GET", path, func(ctx http.Context) error {
		w := ctx.Response()
		r := ctx.Request()

		http.SetOperation(ctx, operation)
		h := ctx.Middleware(func(ctx context.Context, req any) (any, error) {
			clog := rlog.WithContext(ctx)
			if info, ok := transport.FromServerContext(ctx); ok {
				clog = clog.With("endpoint", info.Endpoint())
			}
			request, ok := req.(*http.Request)
			if !ok || request == nil {
				return nil, fmt.Errorf("websocket middleware request has type %T, want *http.Request", req)
			}
			// 握手需要保留中间件派生的身份、metadata 和请求截止时间。
			client, err := upgrade(
				upgrader,
				clog,
				request.WithContext(ctx),
				w,
				handler,
				maxMessageBytes,
				maxInFlightMessages,
				writeTimeout,
			)
			if err != nil {
				// 错误继续交给请求边界归类；此处只保留升级阶段诊断，避免重复告警。
				clog.With("event", "server.websocket.upgrade.failed", "error", err).Debug("websocket upgrade failed")
				return nil, err
			}
			client.metrics, client.operation = s.hub.metrics, operation
			if !s.hub.serve(client) {
				if closeErr := client.Close(); closeErr != nil {
					clog.With("event", "server.websocket.close.failed", "error", closeErr).Error("websocket connection close failed")
				}
				clog.With("event", "server.websocket.connection.rejected", "reason", "server_stopping").Debug("websocket connection rejected")
			}
			return nil, nil
		})
		_, err := h(ctx, r)
		if err != nil {
			return err
		}
		return nil
	})
}

type websocketHub struct {
	// mu 保护连接集合与停机状态。
	mu sync.Mutex
	// clients 尚未退出的 WebSocket 连接。
	clients map[*websocketClient]struct{}
	// stopping 是否已开始停机，阻止登记新连接。
	stopping bool
	// done 停机后连接全部退出的完成信号。
	done chan struct{}
	// doneOnce 确保完成信号只关闭一次。
	doneOnce sync.Once
	// metrics 记录连接与消息指标。
	metrics *websocketMetrics
}

// newWebSocketHub 创建独立连接集合，确保不同 Runtime 之间没有全局状态。
func newWebSocketHub(metrics *websocketMetrics) *websocketHub {
	return &websocketHub{
		metrics: metrics,
		clients: make(map[*websocketClient]struct{}),
		done:    make(chan struct{}),
	}
}

// serve 在停止开始前登记连接，并由单独协程负责读取及最终移除。
func (h *websocketHub) serve(client *websocketClient) bool {
	h.mu.Lock()
	if h.stopping {
		h.mu.Unlock()
		return false
	}
	h.clients[client] = struct{}{}
	h.mu.Unlock()
	client.connectedAt = time.Now()
	client.metrics.connectionOpened(client.request.Context(), client.operation)
	go func() {
		defer func() {
			client.recordClosed()
			h.mu.Lock()
			delete(h.clients, client)
			done := h.stopping && len(h.clients) == 0
			h.mu.Unlock()
			if done {
				h.doneOnce.Do(func() {
					close(h.done)
				})
			}
		}()
		client.resolve()
	}()
	return true
}

// stop 拒绝新连接，并发地对现有连接取消 Context、执行 OnShutdown、发送 1001 Going Away 并关闭，
// 等待所有读循环与 OnClose 退出。
func (h *websocketHub) stop(ctx context.Context) error {
	h.mu.Lock()
	h.stopping = true
	clients := make([]*websocketClient, 0, len(h.clients))
	for client := range h.clients {
		clients = append(clients, client)
	}
	done := len(clients) == 0
	h.mu.Unlock()
	if done {
		h.doneOnce.Do(func() {
			close(h.done)
		})
	}
	closeResults := make(chan error, len(clients))
	for _, client := range clients {
		go func() {
			closeResults <- client.shutdown(ctx)
		}()
	}

	var closeErrors []error
	remaining := len(clients)
	doneChannel := h.done
	for remaining > 0 || doneChannel != nil {
		select {
		case err := <-closeResults:
			closeErrors = append(closeErrors, err)
			remaining--
		case <-doneChannel:
			doneChannel = nil
		case <-ctx.Done():
			// 正常关闭可能正在等待某个写操作；预算耗尽后直接关闭 socket，打断
			// Gorilla 读写并让既有读循环继续执行 closeOnce、OnClose 和 hub 移除。
			for _, client := range clients {
				closeErrors = append(closeErrors, client.abort())
			}
			return errors.Join(
				errors.Join(closeErrors...),
				ctx.Err(),
				errors.New("websocket connections did not stop"),
			)
		}
	}
	return errors.Join(closeErrors...)
}

// OnHandshakeHandler 可在 HTTP 连接升级前拒绝请求。
type OnHandshakeHandler interface {
	OnHandshake(request *http.Request) error
}

// OnConnectHandler 在 WebSocket 连接接受后调用。
type OnConnectHandler interface {
	OnConnect(client WebSocketConn)
}

// OnErrorHandler 接收导致读循环结束的连接错误。
type OnErrorHandler interface {
	OnError(client WebSocketConn, err error)
}

// OnMessageHandler 接收每一帧完整的文本或二进制消息；并行端点的实现必须保证并发安全。
type OnMessageHandler interface {
	OnMessage(client WebSocketConn, message []byte, messageType MessageType)
}

// OnCloseHandler 在连接读循环退出后调用一次。
type OnCloseHandler interface {
	OnClose(client WebSocketConn)
}

// OnShutdownHandler 在服务停机关闭连接前调用一次：连接 Context 已取消，但仍可 Send 最后的业务消息，
// 返回后框架发送 1001 关闭帧，读循环退出后再调用 OnClose。ctx 为停机预算，预算耗尽时底层连接被强制关闭；
// 业务主动 Close、读写失败等非停机关闭不会调用。并发对所有连接调用，实现须并发安全并及时返回。
type OnShutdownHandler interface {
	OnShutdown(ctx context.Context, client WebSocketConn)
}
