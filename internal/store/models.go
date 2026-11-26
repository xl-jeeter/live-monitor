package store

import "time"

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

// Settings 全局设置（单行表）
type Settings struct {
	PollInterval int `json:"poll_interval"` // 秒，30~600

	QQAppID         string     `json:"qq_app_id"`
	QQAppSecret     string     `json:"qq_app_secret"` // 内部使用，接口不返回明文
	QQSandbox       bool       `json:"qq_sandbox"`
	QQTargets       []QQTarget `json:"qq_targets"`
	WebhookURL      string     `json:"webhook_url"`
	WebhookSecret   string     `json:"webhook_secret"` // 内部使用，接口不返回明文
	NotifyOnOffline bool       `json:"notify_on_offline"`

	UpdatedAt string `json:"updated_at"`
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
