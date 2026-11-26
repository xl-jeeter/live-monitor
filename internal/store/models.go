package store

import (
	"strings"
	"time"
)

// Room 被监控的房间。
//
// 状态机：unknown → live → offline。confirmedState 是防抖后「已确认」的状态，
// pendingState 是「嫌疑状态」，需要连续 N 次探测一致才确认。
type Room struct {
	ID       int64  `json:"id"`
	Platform string `json:"platform"`
	// PlatformCN 中文平台名，不落库，读取时由平台标识派生
	PlatformCN  string `json:"platform_cn" db:"-"`
	RoomID      string `json:"room_id"`
	Alias       string `json:"alias"`  // 用户自定义别名，展示优先
	Anchor      string `json:"anchor"` // 最近一次解析到的主播名
	Title       string `json:"title"`  // 最近一次解析到的标题
	Enabled     bool   `json:"enabled"`
	State       string `json:"state"`      // unknown / live / offline / error
	LiveLabel   string `json:"live_label"` // 直播中 / 轮播 / 未开播
	LiveTime    string `json:"live_time"`  // 本场开播时间
	Online      string `json:"online"`     // 人气
	LiveSince   string `json:"live_since"` // 本场直播开始的 RFC3339 时间（前端算时长）
	LastError   string `json:"last_error"`
	LastChecked string `json:"last_checked"` // RFC3339
	ChangedAt   string `json:"changed_at"`   // 最近一次状态变更 RFC3339

	// 以下字段内部使用，同时对前端暴露便于调试
	PendingState string `json:"pending_state"`
	PendingCount int    `json:"pending_count"`
	CreatedAt    string `json:"created_at"`
}

// DisplayName 别名优先，其次主播名，最后房间号
func (r *Room) DisplayName() string {
	if r.Alias != "" {
		return r.Alias
	}
	if r.Anchor != "" {
		return r.Anchor
	}
	return r.RoomID
}

// 通知渠道标识。notify_channel 里存逗号分隔的渠道名，默认只开微信。
const (
	ChannelWechat  = "wechat"  // 微信 ClawBot（iLink Bot，默认渠道）
	ChannelQQ      = "qq"      // QQ 官方机器人 OpenAPI v2
	ChannelWebhook = "webhook" // 通用 Webhook

	// DefaultNotifyChannel 新装用户的默认通知渠道
	DefaultNotifyChannel = ChannelWechat
)

// Settings 全局设置（单行表）
type Settings struct {
	PollInterval int `json:"poll_interval"` // 秒，30~600

	// NotifyChannel 启用的通知渠道，逗号分隔（wechat / qq / webhook），默认 wechat。
	// 多选可用 "wechat,qq" 这样的形式。
	NotifyChannel   string     `json:"notify_channel"`
	QQAppID         string     `json:"qq_app_id"`
	QQAppSecret     string     `json:"qq_app_secret"` // 内部使用，接口不返回明文
	QQSandbox       bool       `json:"qq_sandbox"`
	QQTargets       []QQTarget `json:"qq_targets"`
	WebhookURL      string     `json:"webhook_url"`
	WebhookSecret   string     `json:"webhook_secret"` // 内部使用，接口不返回明文
	NotifyOnOffline bool       `json:"notify_on_offline"`

	UpdatedAt string `json:"updated_at"`
}

// Channels 返回规范化后的启用渠道列表（去重、固定顺序、过滤非法值）
func (s *Settings) Channels() []string {
	return ParseNotifyChannels(s.NotifyChannel)
}

// ChannelEnabled 判断某个渠道是否在启用列表里
func (s *Settings) ChannelEnabled(name string) bool {
	for _, c := range s.Channels() {
		if c == name {
			return true
		}
	}
	return false
}

// ParseNotifyChannels 解析 notify_channel 字段。
//
// 规则：
//   - 逗号分隔，大小写/空格无关
//   - 固定按 wechat → qq → webhook 的顺序输出去重结果，保证 UI 与日志稳定
//   - 空值或全是非法值时回退到默认渠道（微信），避免「一个渠道都没选」导致静默不推送
func ParseNotifyChannels(raw string) []string {
	has := map[string]bool{}
	for _, part := range strings.Split(raw, ",") {
		switch strings.ToLower(strings.TrimSpace(part)) {
		case ChannelWechat:
			has[ChannelWechat] = true
		case ChannelQQ:
			has[ChannelQQ] = true
		case ChannelWebhook:
			has[ChannelWebhook] = true
		}
	}
	if len(has) == 0 {
		return []string{DefaultNotifyChannel}
	}
	out := make([]string, 0, len(has))
	for _, name := range []string{ChannelWechat, ChannelQQ, ChannelWebhook} {
		if has[name] {
			out = append(out, name)
		}
	}
	return out
}

// FormatNotifyChannels 把渠道列表拼回数据库里存的字符串
func FormatNotifyChannels(list []string) string {
	return strings.Join(ParseNotifyChannels(strings.Join(list, ",")), ",")
}

// NotifyChannelNames 渠道的中文名，用于日志与 UI
func NotifyChannelNames() map[string]string {
	return map[string]string{
		ChannelWechat:  "微信 ClawBot",
		ChannelQQ:      "QQ 机器人",
		ChannelWebhook: "通用 Webhook",
	}
}

// ClawbotAccount 微信 ClawBot 登录账号。
//
// 每个微信号只能创建 1 个 Bot，且与创建者 1:1 绑定，所以这张表只存一行（id=1）。
type ClawbotAccount struct {
	AccountID string `json:"account_id"`
	// BotToken 机器人凭证，内部使用：绝不落到日志、接口响应或前端
	BotToken string `json:"-"`
	BaseURL  string `json:"base_url"`
	// UserID 创建者（微信号）的 iLink 用户 id
	UserID    string `json:"user_id"`
	CreatedAt string `json:"created_at"`
}

// ClawbotContact 从长轮询里抓到的最近联系人（给对方发消息需要 ContextToken）。
type ClawbotContact struct {
	UserID   string `json:"user_id"`
	Nickname string `json:"nickname"`
	LastText string `json:"last_text"`
	// ContextToken 回复会话的凭证，来自对方发给 Bot 的消息。
	// 它等价于「会话密钥」，绝不能返回给前端。
	ContextToken string `json:"-"`
	LastAt       string `json:"last_at"`
}

// ClawbotTarget 微信推送目标（从联系人里挑选）
type ClawbotTarget struct {
	ID        int64  `json:"id"`
	UserID    string `json:"user_id"`
	Enabled   bool   `json:"enabled"`
	CreatedAt string `json:"created_at"`

	// 以下字段由 contacts 联表带出，仅供 UI 展示，不落库
	Nickname string `json:"nickname,omitempty"`
	LastText string `json:"last_text,omitempty"`
	LastAt   string `json:"last_at,omitempty"`
}

// QQTarget QQ 消息接收目标
type QQTarget struct {
	Type   string `json:"type"`   // user / group
	OpenID string `json:"openid"` // user_openid 或 group_openid
	Note   string `json:"note"`   // 备注
}

// Event 通知历史
type Event struct {
	ID        int64  `json:"id"`
	RoomID    int64  `json:"room_id"`
	RoomName  string `json:"room_name"` // 快照，房间删除后仍可读
	Platform  string `json:"platform"`
	Type      string `json:"type"`    // live / offline / test
	Channel   string `json:"channel"` // qq / webhook
	Target    string `json:"target"`  // openid / group_openid / webhook url
	Success   bool   `json:"success"`
	Error     string `json:"error"`
	Content   string `json:"content"`  // 实际发送的 markdown
	Response  string `json:"response"` // 平台原始响应
	Attempts  int    `json:"attempts"`
	CreatedAt string `json:"created_at"` // RFC3339
}

// Stats 概览统计
type Stats struct {
	TotalRooms   int `json:"total_rooms"`
	LiveRooms    int `json:"live_rooms"`
	OfflineRooms int `json:"offline_rooms"`
	ErrorRooms   int `json:"error_rooms"`
	TodayNotices int `json:"today_notices"`
}

// UserMessage 用于「从最近消息里提取 openid」：
// 记录 QQ 回调收到的事件（C2C_MESSAGE_CREATE / GROUP_AT_MESSAGE_CREATE）
type UserMessage struct {
	ID         int64  `json:"id"`
	OpenID     string `json:"openid"`
	Type       string `json:"type"` // user / group
	Nickname   string `json:"nickname"`
	LastText   string `json:"last_text"`
	ReceivedAt string `json:"received_at"`
}

// 状态常量
const (
	StateUnknown = "unknown"
	StateLive    = "live"
	StateOffline = "offline"
	StateError   = "error" // 连续解析失败，不是业务状态
)

// NowRFC3339 当前时间（本地时区，带偏移）
func NowRFC3339() string {
	return time.Now().Format(time.RFC3339)
}
