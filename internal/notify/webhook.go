package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// WebhookConfig 通用 Webhook 配置
type WebhookConfig struct {
	URL string
	// Secret 可选，会作为 X-Webhook-Secret 头发送，方便接收端校验
	Secret string
}

// WebhookNotifier 通用 Webhook 通知渠道：POST 一段 JSON 到任意 URL。
//
// 请求体：
//
//	{
//	  "type": "live",              // live / offline / test
//	  "title": "🔴 B站 开播提醒",
//	  "content": "...",            // markdown 正文
//	  "markdown": "...",           // 完整 markdown（含标题与直链）
//	  "platform": "bilibili",
//	  "room_id": 1,
//	  "room_name": "xxx",
//	  "link": "https://live.bilibili.com/123",
//	  "timestamp": "2026-11-26T17:00:00+08:00"
//	}
type WebhookNotifier struct {
	cfg    WebhookConfig
	client *http.Client
	retry  *RetrySender
}

// NewWebhookNotifier 创建 Webhook 通知器
func NewWebhookNotifier(cfg WebhookConfig, client *http.Client) *WebhookNotifier {
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	return &WebhookNotifier{cfg: cfg, client: client, retry: NewRetrySender()}
}

func (n *WebhookNotifier) Name() string  { return "webhook" }
func (n *WebhookNotifier) Enabled() bool { return n.cfg.URL != "" }

// Payload Webhook 请求体
type Payload struct {
	Type      string `json:"type"`
	Title     string `json:"title"`
	Content   string `json:"content"`
	Markdown  string `json:"markdown"`
	Platform  string `json:"platform,omitempty"`
	RoomID    int64  `json:"room_id,omitempty"`
	RoomName  string `json:"room_name,omitempty"`
	Link      string `json:"link,omitempty"`
	Timestamp string `json:"timestamp"`
}

// BuildPayload 构造 Webhook 请求体
func BuildPayload(m Message) Payload {
	return Payload{
		Type:      m.Type,
		Title:     m.Title,
		Content:   m.Content,
		Markdown:  BuildMarkdown(m),
		Platform:  m.Platform,
		RoomID:    m.RoomID,
		RoomName:  m.RoomName,
		Link:      m.Link,
		Timestamp: time.Now().Format(time.RFC3339),
	}
}

// Send 发送到 Webhook
func (n *WebhookNotifier) Send(ctx context.Context, msg Message) []Result {
	body, _ := json.Marshal(BuildPayload(msg))

	var status int
	ok, err, attempts, lastResp := n.retry.Do(ctx, func() (string, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.cfg.URL, bytes.NewReader(body))
		if err != nil {
			return "", Permanent(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", "live-monitor/1.0")
		if n.cfg.Secret != "" {
			req.Header.Set("X-Webhook-Secret", n.cfg.Secret)
		}
		resp, err := n.client.Do(req)
		if err != nil {
			return "", fmt.Errorf("webhook 请求失败: %w", err)
		}
		defer resp.Body.Close()
		rb, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		status = resp.StatusCode
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			e := fmt.Errorf("webhook 返回 HTTP %d: %s", resp.StatusCode, truncate(string(rb), 200))
			// 4xx 重试无意义
			if resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests {
				return string(rb), Permanent(e)
			}
			return string(rb), e
		}
		return string(rb), nil
	})

	res := Result{
		Target:   maskWebhookURL(n.cfg.URL),
		Channel:  n.Name(),
		Success:  ok,
		Attempts: attempts,
		Response: truncate(lastResp, 2000),
	}
	if err != nil {
		res.Error = err.Error()
	}
	_ = status
	logResult(n.Name(), res)
	return []Result{res}
}

// maskWebhookURL 只显示 scheme + host，避免把带 token 的 URL 写进日志/UI
func maskWebhookURL(raw string) string {
	for i := 0; i < len(raw); i++ {
		if raw[i] == '?' {
			return raw[:i] + "?…"
		}
	}
	if len(raw) > 60 {
		return raw[:60] + "…"
	}
	return raw
}
