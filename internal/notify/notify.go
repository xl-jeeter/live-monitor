// Package notify 实现通知渠道抽象与重试。
//
// 两个实现：
//   - QQNotifier  QQ 官方 OpenAPI v2（markdown 消息）
//   - WebhookNotifier  通用 JSON POST，供 ClawBot 等渠道使用
//
// 发送失败统一走 RetrySender：指数退避重试 3 次（即最多尝试 4 次）。
package notify

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"
)

// Message 一条待发送的通知（与渠道无关）
type Message struct {
	Title   string // 标题，例如「🔴 B站 开播提醒」
	Content string // markdown 正文
	// Type 通知类型：live / offline / test，用于落库分类
	Type string
	// RoomID / RoomName / Platform 用于落库
	RoomID   int64
	RoomName string
	Platform string
	// Link 直播间直链，Webhook 会附带；QQ markdown 由 Content 自带
	Link string

	// ---- 以下为结构化字段，供微信这类「不渲染 markdown」的渠道拼纯文本模板 ----
	// 都是可选的：为空时微信渠道会退回去解析 Content。
	PlatformCN string // 平台中文名，如 B站
	Anchor     string // 主播名
	RoomTitle  string // 直播间标题
	// TimeText 已格式化的时间（开播/下播），如 11-26 13:50
	TimeText string
	// DurationText 本场直播时长，仅下播通知有，如 1小时23分钟
	DurationText string
}

// Result 单个接收目标的发送结果
type Result struct {
	Target   string // openid / group_openid / URL
	Channel  string // qq / webhook
	Success  bool
	Error    string
	Response string // 平台原始响应
	Attempts int
}

// Sender 可以发送消息的东西（单渠道或多渠道聚合）。
// 定义在这里，monitor / web 都依赖这个最小接口，便于测试注入。
type Sender interface {
	Send(ctx context.Context, msg Message) []Result
}

// Notifier 通知渠道抽象。Send 内部已包含重试，返回每个目标的结果。
type Notifier interface {
	// Name 渠道名，用于落库
	Name() string
	// Enabled 是否配置完整
	Enabled() bool
	// Send 发送一条消息，返回每个目标的发送结果
	Send(ctx context.Context, msg Message) []Result
}

// ---------------- 重试 ----------------

// RetryConfig 退避重试配置
type RetryConfig struct {
	MaxAttempts int           // 总尝试次数（含首次），默认 4（= 失败后重试 3 次）
	BaseDelay   time.Duration // 首次退避间隔，默认 1s，之后翻倍
}

// DefaultRetry 默认重试：失败后重试 3 次，间隔 1s / 2s / 4s
func DefaultRetry() RetryConfig {
	return RetryConfig{MaxAttempts: 4, BaseDelay: time.Second}
}

// errPermanent 标记不可重试的错误（例如 access_token 无效，重试也没用）
type errPermanent struct{ err error }

func (e errPermanent) Error() string { return e.err.Error() }
func (e errPermanent) Unwrap() error { return e.err }

// Permanent 包装一个不可重试的错误
func Permanent(err error) error { return errPermanent{err} }

func isPermanent(err error) bool {
	var p errPermanent
	return errors.As(err, &p)
}

// RetrySender 传入一个「发送一次」的函数，负责重试并返回最后一次结果。
type RetrySender struct {
	Config RetryConfig
	// Sleep 可注入，测试里替换为立即返回
	Sleep func(ctx context.Context, d time.Duration) error
}

// NewRetrySender 默认重试器
func NewRetrySender() *RetrySender {
	return &RetrySender{
		Config: DefaultRetry(),
		Sleep:  sleepCtx,
	}
}

// Do 执行 send 直到成功、不可重试或次数用尽。
// 返回：成功与否、最后一次错误、尝试次数、最后一次响应体
func (r *RetrySender) Do(ctx context.Context, send func() (string, error)) (bool, error, int, string) {
	attempts := 0
	var lastErr error
	var lastResp string
	maxAttempts := r.Config.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = 4
	}
	delay := r.Config.BaseDelay
	if delay <= 0 {
		delay = time.Second
	}

	for i := 0; i < maxAttempts; i++ {
		attempts++
		resp, err := send()
		lastResp = resp
		if err == nil {
			return true, nil, attempts, resp
		}
		lastErr = err
		if isPermanent(err) {
			return false, err, attempts, resp
		}
		if i == maxAttempts-1 {
			break
		}
		sleep := r.Sleep
		if sleep == nil {
			sleep = sleepCtx
		}
		if err := sleep(ctx, delay); err != nil {
			// ctx 取消，停止重试
			return false, fmt.Errorf("%w（重试被中断: %v）", lastErr, err), attempts, lastResp
		}
		delay *= 2
	}
	return false, lastErr, attempts, lastResp
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// logResult 统一记录发送结果
func logResult(channel string, r Result) {
	if r.Success {
		log.Printf("[notify:%s] 发送成功 target=%s attempts=%d", channel, r.Target, r.Attempts)
		return
	}
	log.Printf("[notify:%s] 发送失败 target=%s attempts=%d err=%s", channel, r.Target, r.Attempts, r.Error)
}

// maskTarget 日志/UI 里对 openid 做部分脱敏
func maskTarget(s string) string {
	if len(s) <= 10 {
		return s
	}
	return s[:6] + "..." + s[len(s)-4:]
}

// BuildMarkdown 把 Message 拼成 QQ markdown 消息体。
// QQ Bot 的 markdown 只支持有限语法（标题、正文、链接），这里只用最基础的格式。
func BuildMarkdown(m Message) string {
	var b strings.Builder
	b.WriteString("## " + m.Title + "\n\n")
	b.WriteString(m.Content)
	if m.Link != "" {
		b.WriteString("\n\n[点击进入直播间](" + m.Link + ")")
	}
	return b.String()
}
