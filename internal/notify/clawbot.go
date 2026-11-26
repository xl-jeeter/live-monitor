package notify

import (
	"context"
	"errors"
	"strings"
	"time"

	weixin "github.com/daemon365/weixin-clawbot"

	"live-monitor/internal/store"
)

// ErrWeixinSessionExpired 微信会话 token 失效。
//
// iLink 平台在会话过期时返回 errcode -14（session timeout）。
// 这个错误会原样出现在 UI 上，所以必须是用户能看懂的中文。
//
// 注意：-14 既可能是「context_token 过期」（用户重新发条消息即可激活），
// 也可能是「bot 会话整体失效」（需要重新扫码）。提示里把两步都写上，
// 避免用户按第一步做完仍然失败时不知所措。
var ErrWeixinSessionExpired = errors.New(
	"会话过期，请在微信里给 Bot 发一条消息后重试；若仍失败，请到设置页重新扫码绑定")

// ClawbotStore 微信通知器依赖的存储能力（接口化便于单测注入）
type ClawbotStore interface {
	// GetClawbotAccount 读登录账号；未登录返回 store.ErrNotFound
	GetClawbotAccount() (*store.ClawbotAccount, error)
	// ListClawbotTargets 推送目标（含启用状态）
	ListClawbotTargets() ([]*store.ClawbotTarget, error)
	// GetClawbotContact 按 user_id 拿 context_token
	GetClawbotContact(userID string) (*store.ClawbotContact, error)
}

// WeixinSender 发送一条微信文本消息的能力，抽象出来方便单测替换
type WeixinSender interface {
	SendText(ctx context.Context, toUserID, contextToken, text string) (string, error)
}

// sdkWeixinSender 基于官方 SDK 的真实实现
type sdkWeixinSender struct {
	baseURL string
	token   string
	timeout time.Duration
}

func (s *sdkWeixinSender) SendText(ctx context.Context, toUserID, contextToken, text string) (string, error) {
	sender := weixin.NewSender(weixin.SenderOptions{
		BaseURL: s.baseURL,
		Token:   s.token,
		Timeout: s.timeout,
	})
	conv := sender.Conversation(weixin.Target{
		ToUserID:     toUserID,
		ContextToken: contextToken,
	})
	return conv.SendText(ctx, text)
}

// ClawbotNotifier 微信 ClawBot（iLink Bot）通知渠道。
//
// 与 QQ 渠道的区别：
//   - 微信不渲染 markdown，发送前必须转纯文本（用 SDK 的 MarkdownToPlainText）
//   - 回复会话必须带 context_token，它来自对方发给 Bot 的历史消息，会过期
type ClawbotNotifier struct {
	st     ClawbotStore
	retry  *RetrySender
	sender WeixinSender
	// NewSender 每次发送前按最新账号构造发送器（重新扫码后 token 会变）
	NewSender func(acc *store.ClawbotAccount) WeixinSender
}

// NewClawbotNotifier 创建微信通知器。
// sender 传 nil 表示使用真实 SDK；测试可注入假的 WeixinSender。
func NewClawbotNotifier(st ClawbotStore, sender WeixinSender) *ClawbotNotifier {
	n := &ClawbotNotifier{st: st, retry: NewRetrySender(), sender: sender}
	n.NewSender = func(acc *store.ClawbotAccount) WeixinSender {
		return &sdkWeixinSender{
			baseURL: acc.BaseURL,
			token:   acc.BotToken,
			timeout: 15 * time.Second,
		}
	}
	return n
}

func (n *ClawbotNotifier) Name() string { return store.ChannelWechat }

// Enabled 已登录且有至少一个启用的推送目标
func (n *ClawbotNotifier) Enabled() bool {
	if _, err := n.st.GetClawbotAccount(); err != nil {
		return false
	}
	targets, err := n.st.ListClawbotTargets()
	if err != nil {
		return false
	}
	for _, t := range targets {
		if t.Enabled {
			return true
		}
	}
	return false
}

// Send 给每个启用的目标发一条纯文本消息
func (n *ClawbotNotifier) Send(ctx context.Context, msg Message) []Result {
	acc, err := n.st.GetClawbotAccount()
	if err != nil {
		// 未登录：返回一条明确的中文说明，而不是空结果让上层猜
		return []Result{{
			Target:  "-",
			Channel: n.Name(),
			Success: false,
			Error:   "微信 ClawBot 尚未登录，请到设置页扫码绑定",
		}}
	}
	targets, err := n.st.ListClawbotTargets()
	if err != nil {
		return []Result{{
			Target: "-", Channel: n.Name(), Success: false,
			Error: "读取微信推送目标失败: " + err.Error(),
		}}
	}

	sender := n.sender
	if sender == nil {
		sender = n.NewSender(acc)
	}
	text := BuildPlainText(msg)

	var out []Result
	for _, t := range targets {
		if !t.Enabled {
			continue
		}
		r := n.sendOne(ctx, sender, t.UserID, text)
		logResult(n.Name(), r)
		out = append(out, r)
	}
	if len(out) == 0 {
		return []Result{{
			Target: "-", Channel: n.Name(), Success: false,
			Error: "没有启用的微信推送目标，请先在设置页把联系人加为推送目标",
		}}
	}
	return out
}

func (n *ClawbotNotifier) sendOne(ctx context.Context, sender WeixinSender, userID, text string) Result {
	res := Result{Target: displayUser(userID), Channel: n.Name()}

	// context_token 来自联系人表，可能已经过期
	contact, err := n.st.GetClawbotContact(userID)
	if err != nil || contact.ContextToken == "" {
		res.Error = ErrWeixinSessionExpired.Error()
		res.Attempts = 0
		return res
	}

	ctxToken := contact.ContextToken
	ok, err, attempts, lastResp := n.retry.Do(ctx, func() (string, error) {
		clientID, err := sender.SendText(ctx, userID, ctxToken, text)
		if err != nil {
			if isContextTokenInvalid(err) {
				// 会话过期重试也没用，直接终止并给出中文原因
				return "", Permanent(ErrWeixinSessionExpired)
			}
			return "", err
		}
		return clientID, nil
	})

	res.Success = ok
	res.Attempts = attempts
	res.Response = truncate(lastResp, 500)
	if err != nil {
		if errors.Is(err, ErrWeixinSessionExpired) {
			res.Error = ErrWeixinSessionExpired.Error()
		} else {
			res.Error = err.Error()
		}
	}
	return res
}

// isContextTokenInvalid 判定错误是否为会话 token 失效。
// iLink 用 errcode -14 / "session timeout" 表示。
func isContextTokenInvalid(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "session timeout") ||
		strings.Contains(s, "-14") ||
		strings.Contains(s, "context token") ||
		strings.Contains(s, "contexttoken")
}

// displayUser 用户 id 脱敏：只保留前 4 位与 @ 之后的域名部分
func displayUser(userID string) string {
	if userID == "" {
		return "-"
	}
	at := strings.LastIndex(userID, "@")
	head := userID
	suffix := ""
	if at > 0 {
		head = userID[:at]
		suffix = userID[at:]
	}
	if len(head) > 4 {
		head = head[:4] + "***"
	}
	return head + suffix
}

// BuildPlainText 把 Message 渲染成微信里的纯文本通知。
//
// 微信不渲染 markdown，所以这里用固定模板：只用 emoji、全角冒号和 \n，
// 不出现 **粗体**、[文字](链接) 这类语法。
//
// 开播形如：
//
//	🔴 【开播】B站 · CS-advent
//	主播：CS-advent
//	标题：LVG vs PV
//	时间：11-26 13:50
//	https://live.bilibili.com/1883358196
//
// 下播形如：
//
//	⚫ 【下播】B站 · CS-advent
//	主播：CS-advent
//	本场时长：1小时23分钟
//	https://live.bilibili.com/1883358196
//
// 取不到结构化字段（例如旧调用方只填了 Title/Content）时，
// 退回去解析 markdown 正文，保证任何 Message 都能发出可读文本。
func BuildPlainText(m Message) string {
	// 测试通知走单独模板，避免套上「开播/下播」的壳
	if m.Type == "test" {
		return TestWeixinMessage()
	}

	kind := "通知"
	emoji := "🔔"
	switch m.Type {
	case "live":
		kind, emoji = "开播", "🔴"
	case "offline":
		kind, emoji = "下播", "⚫"
	}

	// —— 标题行：🔴 【开播】B站 · 主播名 / 直播间名 ——
	head := emoji + " 【" + kind + "】"
	platformCN := strings.TrimSpace(m.PlatformCN)
	name := strings.TrimSpace(m.RoomName)
	if platformCN != "" && name != "" {
		head += platformCN + " · " + name
	} else if platformCN != "" {
		head += platformCN
	} else if name != "" {
		head += name
	} else {
		// 没有结构化字段，直接用调用方给的标题（去掉 markdown 符号）
		head = strings.TrimSpace(weixin.MarkdownToPlainText(m.Title))
		if head == "" {
			head = emoji + " 【" + kind + "】直播监控通知"
		}
	}

	lines := []string{head}

	if m.Type == "live" || m.Type == "offline" {
		// 结构化字段齐全时用模板；否则回退到解析 Content，避免丢信息
		if m.Anchor != "" && m.Anchor != name {
			lines = append(lines, "主播："+m.Anchor)
		}
		if m.Type == "live" {
			if m.RoomTitle != "" {
				lines = append(lines, "标题："+m.RoomTitle)
			}
			if m.TimeText != "" {
				lines = append(lines, "时间："+m.TimeText)
			}
		} else if m.DurationText != "" {
			lines = append(lines, "本场时长："+m.DurationText)
		}
		// 结构化字段缺失（Anchor/RoomTitle/TimeText 全空）时补上 Content
		if m.Anchor == "" && m.RoomTitle == "" && m.TimeText == "" && m.DurationText == "" {
			lines = appendContentLines(lines, m.Content)
		}
	} else {
		lines = appendContentLines(lines, m.Content)
	}

	if m.Link != "" {
		lines = append(lines, m.Link)
	}

	out := strings.Join(lines, "\n")
	// 兜底：Content 里若混进了 markdown 语法，统一抹掉
	return weixin.MarkdownToPlainText(out)
}

// appendContentLines 把 markdown 正文转纯文本后按行追加
func appendContentLines(lines []string, content string) []string {
	for _, raw := range strings.Split(stripMarkdown(content), "\n") {
		line := strings.TrimRight(raw, " \t")
		if line == "" {
			continue
		}
		lines = append(lines, line)
	}
	return lines
}

// stripMarkdown 去掉常见 markdown 语法，保留可读文本。
// 模板里的「时间：」「直播时长：」等字段本身是纯文本，这里主要处理
// 历史调用方传入的 **字段**：值 形式。
func stripMarkdown(s string) string {
	if s == "" {
		return ""
	}
	// 行内代码 → 原文
	s = strings.ReplaceAll(s, "```", "")
	s = strings.ReplaceAll(s, "**", "")
	s = strings.ReplaceAll(s, "__", "")
	// 标题前缀（## / ###）
	var out []string
	for _, line := range strings.Split(s, "\n") {
		trimmed := strings.TrimLeft(line, "#")
		if trimmed != line {
			line = strings.TrimLeft(trimmed, " ")
		}
		// 列表前缀
		if strings.HasPrefix(line, "- ") || strings.HasPrefix(line, "* ") {
			line = "· " + strings.TrimPrefix(strings.TrimPrefix(line, "- "), "* ")
		}
		// markdown 表格分隔行直接丢弃
		if isTableSeparator(line) {
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

func isTableSeparator(line string) bool {
	t := strings.TrimSpace(line)
	if len(t) < 3 || !strings.HasPrefix(t, "|") || !strings.HasSuffix(t, "|") {
		return false
	}
	for _, r := range t {
		switch r {
		case '|', '-', ':', ' ', '\t':
		default:
			return false
		}
	}
	return true
}

// BuildWeixinMessage 生成微信通知的完整文本。
//
// 与 QQ 的 markdown 不同，微信走这一份纯文本模板（字段顺序按阅读习惯排列）。
// 开播带标题与开播时间，下播带本场时长。
func BuildWeixinMessage(m Message) string {
	return BuildPlainText(m)
}

// TestWeixinMessage 设置页「发送测试通知」用的纯文本内容
func TestWeixinMessage() string {
	return "🔔 【测试】直播监控\n" +
		"这条消息来自「发送测试通知」按钮。\n" +
		"如果你收到了它，说明微信 ClawBot 配置正确。"
}
