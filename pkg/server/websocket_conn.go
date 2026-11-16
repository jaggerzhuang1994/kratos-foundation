package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jaggerzhuang1994/kratos-foundation/v2/pkg/log"
)

// WebSocketConn 表示服务端接受的一条 WebSocket 连接；Close 幂等，OnClose 后不得继续持有。
type WebSocketConn interface {
	// Request 返回升级请求及中间件上下文值；成功握手后 Context 由连接关闭取消。
	Request() *http.Request
	// Close 发起正常关闭并释放底层连接。
	Close() error
	// Send 写入一帧指定类型的消息。
	Send(MessageType, []byte) error
	// SendJSON 把数据序列化为 JSON 文本帧。
	SendJSON(any) error
	// SendText 写入一帧文本消息。
	SendText(string) error
	// SendBinary 写入一帧二进制消息。
	SendBinary([]byte) error
}

const writeWait = time.Second

// 默认限制整条接收消息；缓冲区大小不等于消息大小上限。
const defaultWebSocketMaxMessageBytes int64 = 1 << 20

const defaultWebSocketMaxInFlightMessages = 1

type websocketClient struct {
	// Logger 当前连接的日志入口。
	log.Logger

	// request 握手请求的派生副本，Context 脱离 HTTP 请求取消并随连接关闭取消。
	request *http.Request
	// conn 升级后的 WebSocket 连接，由本对象管理关闭。
	conn *websocket.Conn
	// maxMessageBytes 已归一化的消息字节上限，同时限制传输和解压后载荷；非正值不限制。
	maxMessageBytes int64
	// messageSlots 限制单连接并发消息数；容量固定，满载时读循环暂停形成背压。
	messageSlots chan struct{}
	// cancel 连接结束时取消其上下文。
	cancel context.CancelFunc

	// onConnectHandler 连接建立回调。
	onConnectHandler OnConnectHandler
	// onMessageHandler 接收业务消息的回调。
	onMessageHandler OnMessageHandler
	// onCloseHandler 读循环与在途消息处理全部退出后的关闭回调，主动 Close 不保证其已完成。
	onCloseHandler OnCloseHandler
	// onErrorHandler 连接异常回调。
	onErrorHandler OnErrorHandler
	// writeTimeout 单次 Send 的写入截止时长。
	writeTimeout time.Duration
	// onShutdownHandler 服务停机关闭连接前的回调。
	onShutdownHandler OnShutdownHandler

	// writeLock 串行化连接写入，满足底层单写者约束。
	writeLock sync.Mutex
	// closeOnce 确保连接关闭流程只执行一次。
	closeOnce sync.Once
	// closeErr 首次关闭连接的错误结果。
	closeErr error
	// closing 在连接开始关闭时关闭，通知读循环停止等待消息槽位；与连接 Context 分离，
	// 使停机时先取消 Context 也不会让读循环提前关闭连接、吞掉 OnShutdown 的发送与 1001 关闭帧。
	closing chan struct{}
	// closingOnce 确保 closing 只关闭一次。
	closingOnce sync.Once
	// messageHandlers 归属当前连接的在途消息处理任务，确保 OnClose 不与其并发。
	messageHandlers sync.WaitGroup

	// metrics 记录连接与消息指标，nil 时不记录。
	metrics *websocketMetrics
	// operation 为端点的操作名，作为指标标签。
	operation string
	// connectedAt 为 hub 接受连接的时间，用于连接存活时长。
	connectedAt time.Time
	// closeReason 为首个确定的关闭原因；读循环结束时未设置则按读取错误归类。
	closeReason atomic.Pointer[string]
}

// setCloseReason 记录关闭原因，只有第一次生效：主动关闭后读循环的读取错误不覆盖它。
func (c *websocketClient) setCloseReason(reason string) {
	c.closeReason.CompareAndSwap(nil, &reason)
}

// metricsContext 返回记录指标使用的 Context（携带链路信息供 exemplar）；没有握手请求时用 Background。
func (c *websocketClient) metricsContext() context.Context {
	if c.request == nil {
		return context.Background()
	}
	return c.request.Context()
}

// recordClosed 在读循环与 OnClose 全部退出后登记连接结束。
func (c *websocketClient) recordClosed() {
	reason := websocketClosePanic
	if p := c.closeReason.Load(); p != nil {
		reason = *p
	}
	c.metrics.connectionClosed(c.metricsContext(), c.operation, reason, time.Since(c.connectedAt))
}

// upgrade 依次执行应用握手校验和协议升级，再解析处理器支持的事件接口。
func upgrade(
	upgrader Upgrader,
	log log.Logger,
	request *http.Request,
	w http.ResponseWriter,
	handler any,
	maxMessageBytes int64,
	maxInFlightMessages int,
	writeTimeout time.Duration,
) (client *websocketClient, err error) {
	onHandshakeHandler, _ := handler.(OnHandshakeHandler)
	onConnectHandler, _ := handler.(OnConnectHandler)
	onMessageHandler, _ := handler.(OnMessageHandler)
	onCloseHandler, _ := handler.(OnCloseHandler)
	onErrorHandler, _ := handler.(OnErrorHandler)
	onShutdownHandler, _ := handler.(OnShutdownHandler)

	if onHandshakeHandler != nil {
		err = onHandshakeHandler.OnHandshake(request)
		if err != nil {
			return nil, fmt.Errorf("websocket handshake: %w", err)
		}
	}

	conn, err := upgrader.Upgrade(w, request, w.Header())
	if err != nil {
		return nil, fmt.Errorf("upgrade websocket connection: %w", err)
	}

	if maxMessageBytes == 0 {
		maxMessageBytes = defaultWebSocketMaxMessageBytes
	}
	if writeTimeout == 0 {
		writeTimeout = writeWait
	}
	if maxInFlightMessages == 0 {
		maxInFlightMessages = defaultWebSocketMaxInFlightMessages
	}
	// Gorilla 限制线上载荷；readMessage 另限制解压后字节，防止协商压缩绕过上限。
	conn.SetReadLimit(maxMessageBytes)
	// HTTP 请求及握手中间件返回时会取消原上下文。连接保留其值，并独立拥有
	// 取消生命周期；仅在升级成功后创建，失败路径没有待释放的连接上下文。
	ctx, cancel := context.WithCancel(context.WithoutCancel(request.Context()))
	client = &websocketClient{
		Logger:            log,
		request:           request.WithContext(ctx),
		conn:              conn,
		maxMessageBytes:   maxMessageBytes,
		messageSlots:      make(chan struct{}, maxInFlightMessages),
		writeTimeout:      writeTimeout,
		cancel:            cancel,
		closing:           make(chan struct{}),
		onConnectHandler:  onConnectHandler,
		onMessageHandler:  onMessageHandler,
		onCloseHandler:    onCloseHandler,
		onErrorHandler:    onErrorHandler,
		onShutdownHandler: onShutdownHandler,
	}

	return client, nil
}

// readMessage 对压缩后的传输载荷与解压结果分别限流，超限数据不进入业务回调。
func (c *websocketClient) readMessage() (int, []byte, error) {
	if c.maxMessageBytes <= 0 {
		return c.conn.ReadMessage()
	}
	messageType, reader, err := c.conn.NextReader()
	if err != nil {
		return messageType, nil, err
	}
	data, err := io.ReadAll(io.LimitReader(reader, c.maxMessageBytes))
	if err != nil {
		return messageType, nil, err
	}
	if int64(len(data)) < c.maxMessageBytes {
		return messageType, data, nil
	}
	// 额外探测一字节区分恰好到达上限与超限，不计算 max+1，避免整数溢出。
	var extra [1]byte
	n, err := io.ReadFull(reader, extra[:])
	if n > 0 {
		closeErr := c.conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseMessageTooBig, "message too large"), time.Now().Add(writeWait))
		return messageType, nil, errors.Join(websocket.ErrReadLimit, closeErr)
	}
	if err != io.EOF {
		return messageType, nil, err
	}
	return messageType, data, nil
}

// resolve 持续读取完整消息，并把连接事件隔离到对应处理器。
func (c *websocketClient) resolve() {
	defer func() {
		if r := recover(); r != nil {
			if c.Logger != nil {
				c.WithContext(c.request.Context()).With("event", "server.websocket.panic.recovered", "stage", "resolve", "panic_type", fmt.Sprintf("%T", r), "panic", fmt.Sprint(r), "stack", string(debug.Stack())).Error("websocket handler panic recovered")
			}
		}
	}()
	defer func() {
		if err := c.close(0); err != nil {
			if c.Logger != nil {
				c.WithContext(c.request.Context()).With("event", "server.websocket.close.failed", "error", err).Error("websocket connection close failed")
			}
		}
		// close 已取消连接上下文；等待业务处理自行响应取消，避免 OnClose 与其清理逻辑竞争。
		c.messageHandlers.Wait()
		if c.onCloseHandler != nil {
			c.onCloseHandler.OnClose(c)
		}
	}()
	if c.onConnectHandler != nil {
		c.onConnectHandler.OnConnect(c)
	}
	for {
		if c.onMessageHandler != nil {
			if !c.acquireMessageSlot() {
				return
			}
		}
		mt, m, err := c.readMessage()
		if err != nil {
			// 主动关闭（Close、写失败、停机）已先记录原因，这里只归类对端引起的结束。
			c.setCloseReason(readCloseReason(err))
			if c.onMessageHandler != nil {
				<-c.messageSlots
			}
			if errors.Is(err, websocket.ErrReadLimit) && c.Logger != nil {
				c.WithContext(c.request.Context()).With("event", "server.websocket.message.rejected", "reason", "size_limit", "error", err, "max_message_bytes", c.maxMessageBytes).Warn("websocket message rejected")
			}
			if c.onErrorHandler != nil {
				c.onErrorHandler.OnError(c, err)
			}
			break
		}
		c.metrics.messageReceived(c.metricsContext(), c.operation, MessageType(mt), len(m))
		if c.onMessageHandler != nil {
			c.messageHandlers.Add(1)
			go func() {
				defer c.messageHandlers.Done()
				defer func() { <-c.messageSlots }()
				start, result := time.Now(), websocketClosePanic
				defer func() { c.metrics.messageHandled(c.metricsContext(), c.operation, result, time.Since(start)) }()
				defer func() {
					if r := recover(); r != nil {
						if c.Logger != nil {
							c.WithContext(c.request.Context()).With("event", "server.websocket.panic.recovered", "stage", "on_message", "panic_type", fmt.Sprintf("%T", r), "panic", fmt.Sprint(r), "stack", string(debug.Stack())).Error("websocket handler panic recovered")
						}
					}
				}()
				c.onMessageHandler.OnMessage(c, m, MessageType(mt))
				result = "ok"
			}()
		}
	}
}

// acquireMessageSlot 取得一个在途消息槽位；槽位已满时登记一次背压并等待，连接开始关闭时返回 false。
func (c *websocketClient) acquireMessageSlot() bool {
	select {
	case c.messageSlots <- struct{}{}:
		return true
	default:
	}
	c.metrics.backpressureWaited(c.metricsContext(), c.operation)
	select {
	case c.messageSlots <- struct{}{}:
		return true
	case <-c.closing:
		return false
	}
}

// Request 返回建立当前连接时的升级请求。
func (c *websocketClient) Request() *http.Request {
	return c.request
}

// Close 幂等发送正常关闭帧并释放底层连接。
func (c *websocketClient) Close() error {
	c.setCloseReason(websocketCloseServer)
	return c.close(websocket.CloseNormalClosure)
}

// shutdown 在服务停机时先取消连接 Context 通知业务停止，再调用 OnShutdown（此时仍可发送消息），
// 最后发送 1001 关闭帧并关闭连接；OnShutdown 收到的 ctx 为停机预算。
func (c *websocketClient) shutdown(ctx context.Context) error {
	// 先登记原因：OnShutdown 期间客户端收到通知后主动断开，也应归为停机而不是客户端关闭。
	c.setCloseReason(websocketCloseShutdown)
	// 无效连接没有可取消的上下文，直接交给 close 报告错误。
	if c.conn != nil {
		closing := c.isClosing()
		c.cancel()
		// 业务 Close 或读写失败已开始关闭的连接不再回调，避免向已关闭连接发送。
		if c.onShutdownHandler != nil && !closing {
			c.invokeShutdown(ctx)
		}
	}
	return c.closeGoingAway()
}

// invokeShutdown 隔离 OnShutdown 的 panic，保证后续仍发送关闭帧并释放连接。
func (c *websocketClient) invokeShutdown(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil && c.Logger != nil {
			c.WithContext(c.request.Context()).With("event", "server.websocket.panic.recovered", "stage", "on_shutdown", "panic_type", fmt.Sprintf("%T", r), "panic", fmt.Sprint(r), "stack", string(debug.Stack())).Error("websocket handler panic recovered")
		}
	}()
	c.onShutdownHandler.OnShutdown(ctx, c)
}

// isClosing 报告连接是否已经开始关闭。
func (c *websocketClient) isClosing() bool {
	select {
	case <-c.closing:
		return true
	default:
		return false
	}
}

// markClosing 通知读循环连接已开始关闭。
func (c *websocketClient) markClosing() {
	c.closingOnce.Do(func() {
		if c.closing != nil {
			close(c.closing)
		}
	})
}

// closeGoingAway 在服务停机时发送 1001 关闭帧，提示客户端重连到其他实例。
func (c *websocketClient) closeGoingAway() error {
	c.setCloseReason(websocketCloseShutdown)
	return c.close(websocket.CloseGoingAway)
}

// close 让读循环退出与主动关闭共用一次资源释放；code 为 0 时不发送关闭帧（读循环自行退出）。
func (c *websocketClient) close(code int) error {
	c.closeOnce.Do(func() {
		if c.conn == nil {
			c.closeErr = errors.New("websocket connection is nil")
			return
		}
		// 有效连接在 upgrade 中持有取消函数；先通知业务退出，再等待已有写操作。
		c.markClosing()
		c.cancel()
		c.writeLock.Lock()
		defer c.writeLock.Unlock()
		var closeErrors []error
		if code != 0 {
			closeErrors = append(closeErrors, c.conn.WriteControl(
				websocket.CloseMessage,
				websocket.FormatCloseMessage(code, ""),
				time.Now().Add(writeWait),
			))
		}
		closeErrors = append(closeErrors, c.conn.Close())
		c.closeErr = errors.Join(closeErrors...)
	})
	return c.closeErr
}

// abort 直接关闭底层连接，用于停机预算耗尽时打断正在进行的读写。读循环仍负责
// 执行统一的 closeOnce 和 OnClose；net.Conn.Close 可与 Gorilla 的读写并发调用。
func (c *websocketClient) abort() error {
	c.setCloseReason(websocketCloseShutdown)
	c.markClosing()
	c.cancel()
	return c.conn.Close()
}

// Send 校验消息类型并在单写锁内设置截止时间和写入完整帧。
func (c *websocketClient) Send(messageType MessageType, data []byte) error {
	if messageType != TextMessage && messageType != BinaryMessage {
		return fmt.Errorf("unsupported websocket message type %d", messageType)
	}
	if c.conn == nil {
		return errors.New("websocket connection is nil")
	}
	err := func() error {
		c.writeLock.Lock()
		defer c.writeLock.Unlock()
		if err := c.conn.SetWriteDeadline(time.Now().Add(c.writeTimeout)); err != nil {
			return fmt.Errorf("set websocket write deadline: %w", err)
		}
		return c.conn.WriteMessage(int(messageType), data)
	}()
	c.metrics.messageSent(c.metricsContext(), c.operation, messageType, len(data), err)
	if err != nil {
		c.setCloseReason(websocketCloseWriteFailed)
		// Gorilla 写失败后的连接不可复用。先释放写锁再关底层连接，使阻塞的读
		// 循环退出并执行既有 OnClose/hub 清理；不向已损坏的流追加关闭帧。
		return errors.Join(err, c.close(0))
	}
	return nil
}

// SendText 写入一帧 UTF-8 文本消息。
func (c *websocketClient) SendText(data string) error {
	return c.Send(TextMessage, []byte(data))
}

// SendBinary 写入一帧二进制消息。
func (c *websocketClient) SendBinary(data []byte) error {
	return c.Send(BinaryMessage, data)
}

// SendJSON 先完成序列化再加写锁，避免 CPU 编码阻塞其他连接写操作。
func (c *websocketClient) SendJSON(data any) error {
	bytes, err := json.Marshal(data)
	if err != nil {
		return fmt.Errorf("marshal websocket JSON message: %w", err)
	}
	return c.SendText(string(bytes))
}
