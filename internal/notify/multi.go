package notify

import (
	"context"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"live-monitor/internal/store"
)

// Config 通知渠道的动态配置（由 store.Settings 转换而来）
type Config struct {
	// Channels 启用的渠道（wechat / qq / webhook）。
	// 空表示走默认渠道（微信），与 store.ParseNotifyChannels 的语义一致。
	Channels []string

	QQAppID     string
	QQAppSecret string
	QQTargets   []QQTarget
	QQAPIBase   string
	QQSandbox   bool

	WebhookURL    string
	WebhookSecret string

	NotifyOnOffline bool
}

// ConfigFromSettings 把数据库设置转换成通知配置
func ConfigFromSettings(st *store.Settings, qqAPIBase string) Config {
	targets := make([]QQTarget, 0, len(st.QQTargets))
	for _, t := range st.QQTargets {
		targets = append(targets, QQTarget{Type: t.Type, OpenID: t.OpenID, Note: t.Note})
	}
	return Config{
		Channels:        st.Channels(),
		QQAppID:         st.QQAppID,
		QQAppSecret:     st.QQAppSecret,
		QQTargets:       targets,
		QQAPIBase:       strings.TrimSpace(qqAPIBase),
		QQSandbox:       st.QQSandbox,
		WebhookURL:      st.WebhookURL,
		WebhookSecret:   st.WebhookSecret,
		NotifyOnOffline: st.NotifyOnOffline,
	}
}

// MultiSender 把一条消息同时发给所有已启用的渠道。
//
// 它会缓存 QQ access_token（复用同一个 QQNotifier 实例），
// 设置变化时通过 Update 热替换配置，无需重启服务。
type MultiSender struct {
	mu     sync.RWMutex
	cfg    Config
	qq     *QQNotifier
	wh     *WebhookNotifier
	wx     *ClawbotNotifier
	client *http.Client
}

// NewMultiSender 创建多渠道发送器
func NewMultiSender(cfg Config) *MultiSender {
	m := &MultiSender{
		client: &http.Client{Timeout: 20 * time.Second},
	}
	m.Update(cfg)
	return m
}

// SetClawbotNotifier 注入微信通知器。
//
// 微信渠道依赖 store（账号/目标/context_token），而 MultiSender 本身不持有 store，
// 所以由 main 构造后注入；未注入时微信渠道视为不可用。
func (m *MultiSender) SetClawbotNotifier(n *ClawbotNotifier) {
	m.mu.Lock()
	m.wx = n
	m.mu.Unlock()
}

// Update 热更新配置
func (m *MultiSender) Update(cfg Config) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cfg = cfg
	// 复用已有 QQNotifier：只要 AppID/Secret 没变就保留 token 缓存
	var old QQConfig
	if m.qq != nil {
		old = m.qq.GetConfig()
	}
	if m.qq != nil && old.AppID == cfg.QQAppID && old.AppSecret == cfg.QQAppSecret &&
		old.APIBase == cfg.QQAPIBase {
		m.qq.UpdateConfig(QQConfig{
			AppID:     cfg.QQAppID,
			AppSecret: cfg.QQAppSecret,
			Targets:   cfg.QQTargets,
			APIBase:   cfg.QQAPIBase,
			Sandbox:   cfg.QQSandbox,
		})
	} else {
		m.qq = NewQQNotifier(QQConfig{
			AppID:     cfg.QQAppID,
			AppSecret: cfg.QQAppSecret,
			Targets:   cfg.QQTargets,
			APIBase:   cfg.QQAPIBase,
			Sandbox:   cfg.QQSandbox,
		}, m.client)
	}
	m.wh = NewWebhookNotifier(WebhookConfig{URL: cfg.WebhookURL, Secret: cfg.WebhookSecret}, m.client)
}

// channelOn 判断渠道是否被用户勾选（空配置按默认渠道处理）
func (m *MultiSender) channelOn(name string) bool {
	channels := m.cfg.Channels
	if len(channels) == 0 {
		channels = []string{store.DefaultNotifyChannel}
	}
	for _, c := range channels {
		if c == name {
			return true
		}
	}
	return false
}

// Describe 描述当前已启用的渠道，用于启动日志
func (m *MultiSender) Describe() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var parts []string
	if m.wx != nil && m.wx.Enabled() {
		parts = append(parts, "微信 ClawBot(已登录)")
	} else {
		parts = append(parts, "微信 ClawBot(未登录)")
	}
	if m.qq.Enabled() {
		parts = append(parts, "QQ Bot("+itoa(len(m.qq.GetConfig().Targets))+" 个接收目标)")
	} else {
		parts = append(parts, "QQ Bot(未配置)")
	}
	if m.wh.Enabled() {
		parts = append(parts, "Webhook(已配置)")
	} else {
		parts = append(parts, "Webhook(未配置)")
	}
	on := m.cfg.Channels
	if len(on) == 0 {
		on = []string{store.DefaultNotifyChannel}
	}
	return "启用[" + strings.Join(on, ",") + "] " + strings.Join(parts, " + ")
}

// Send 向所有启用的渠道发送，返回全部目标的结果
func (m *MultiSender) Send(ctx context.Context, msg Message) []Result {
	// 下播通知可关闭
	if msg.Type == "offline" {
		m.mu.RLock()
		enabled := m.cfg.NotifyOnOffline
		m.mu.RUnlock()
		if !enabled {
			log.Printf("[notify] 已关闭下播通知，跳过")
			return nil
		}
	}

	m.mu.RLock()
	wx := m.wx
	qq := m.qq
	wh := m.wh
	wechatOn := m.channelOn(store.ChannelWechat)
	qqOn := m.channelOn(store.ChannelQQ)
	webhookOn := m.channelOn(store.ChannelWebhook)
	m.mu.RUnlock()

	var out []Result
	if wechatOn && wx != nil && wx.Enabled() {
		out = append(out, wx.Send(ctx, msg)...)
	}
	if qqOn && qq != nil && qq.Enabled() {
		out = append(out, qq.Send(ctx, msg)...)
	}
	if webhookOn && wh != nil && wh.Enabled() {
		out = append(out, wh.Send(ctx, msg)...)
	}
	if len(out) == 0 {
		log.Printf("[notify] 没有可用的通知渠道（检查通知渠道勾选与配置），消息未发送: %s", msg.Title)
	}
	return out
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}
