package web

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"
)

// SSEHub 管理所有 SSE 客户端连接，并向它们广播事件。
//
// 事件格式（标准 SSE）：
//
//	event: room
//	data: {...}
//
// 每 2 秒发送一次心跳（注释行），防止反代/浏览器断开空闲连接。
type SSEHub struct {
	mu      sync.Mutex
	clients map[*sseClient]struct{}
	// Heartbeat 心跳间隔
	Heartbeat time.Duration
	// buffer 每个客户端的待发送队列长度
	buffer int
}

type sseClient struct {
	ch   chan sseMessage
	done chan struct{}
	once sync.Once
}

type sseMessage struct {
	Event string
	Data  []byte
}

// NewSSEHub 创建 hub
func NewSSEHub() *SSEHub {
	return &SSEHub{
		clients:   map[*sseClient]struct{}{},
		Heartbeat: 2 * time.Second,
		buffer:    32,
	}
}

// Broadcast 向所有客户端广播事件。队列满的客户端会被丢弃（慢客户端不阻塞调度器）。
func (h *SSEHub) Broadcast(event string, data any) {
	payload, err := json.Marshal(data)
	if err != nil {
		log.Printf("[sse] 序列化事件失败: %v", err)
		return
	}
	msg := sseMessage{Event: event, Data: payload}

	h.mu.Lock()
	defer h.mu.Unlock()
	for c := range h.clients {
		select {
		case c.ch <- msg:
		default:
			// 慢客户端：直接断开，让它重连重新拉全量数据
			h.removeLocked(c)
		}
	}
}

// ClientCount 当前连接数
func (h *SSEHub) ClientCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.clients)
}

func (h *SSEHub) add(c *sseClient) {
	h.mu.Lock()
	h.clients[c] = struct{}{}
	h.mu.Unlock()
}

func (h *SSEHub) removeLocked(c *sseClient) {
	if _, ok := h.clients[c]; ok {
		delete(h.clients, c)
		c.once.Do(func() { close(c.done) })
	}
}

func (h *SSEHub) remove(c *sseClient) {
	h.mu.Lock()
	h.removeLocked(c)
	h.mu.Unlock()
}

// Serve 处理一个 SSE 连接。会阻塞直到客户端断开或服务停止。
func (h *SSEHub) Serve(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "SSE 需要支持 Flusher 的 ResponseWriter", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	// 关闭 nginx 缓冲，保证事件实时到达
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	c := &sseClient{ch: make(chan sseMessage, h.buffer), done: make(chan struct{})}
	h.add(c)
	defer h.remove(c)

	// 连接建立后先发一条 hello，前端据此确认通道就绪
	fmt.Fprintf(w, "event: hello\ndata: {}\n\n")
	flusher.Flush()

	heartbeat := h.Heartbeat
	if heartbeat <= 0 {
		heartbeat = 2 * time.Second
	}
	ticker := time.NewTicker(heartbeat)
	defer ticker.Stop()

	ctx := r.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.done:
			return
		case msg := <-c.ch:
			// 事件数据里可能含换行，SSE 要求每行都以 data: 开头
			fmt.Fprintf(w, "event: %s\n", msg.Event)
			for _, line := range splitLines(string(msg.Data)) {
				fmt.Fprintf(w, "data: %s\n", line)
			}
			fmt.Fprint(w, "\n")
			flusher.Flush()
		case <-ticker.C:
			// 心跳：SSE 注释行
			fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		}
	}
}

func splitLines(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	out = append(out, s[start:])
	return out
}
