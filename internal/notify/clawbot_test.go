package notify

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"live-monitor/internal/store"
)

// ---------------- 测试替身 ----------------

// fakeClawStore 内存版 ClawbotStore
type fakeClawStore struct {
	mu       sync.Mutex
	account  *store.ClawbotAccount
	targets  []*store.ClawbotTarget
	contacts map[string]*store.ClawbotContact
}

func newFakeClawStore() *fakeClawStore {
	return &fakeClawStore{contacts: map[string]*store.ClawbotContact{}}
}

func (f *fakeClawStore) GetClawbotAccount() (*store.ClawbotAccount, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.account == nil {
		return nil, store.ErrNotFound
	}
	return f.account, nil
}

func (f *fakeClawStore) ListClawbotTargets() ([]*store.ClawbotTarget, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.targets, nil
}

func (f *fakeClawStore) GetClawbotContact(userID string) (*store.ClawbotContact, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c, ok := f.contacts[userID]
	if !ok {
		return nil, store.ErrNotFound
	}
	return c, nil
}

func (f *fakeClawStore) addTarget(userID string, enabled bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.targets = append(f.targets, &store.ClawbotTarget{ID: int64(len(f.targets) + 1), UserID: userID, Enabled: enabled})
}

func (f *fakeClawStore) setContact(userID, token string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.contacts[userID] = &store.ClawbotContact{UserID: userID, ContextToken: token}
}

// fakeWeixinSender 记录发送内容，可注入错误
type fakeWeixinSender struct {
	mu        sync.Mutex
	sent      []sentText
	err       error
	failTimes int // 前 N 次失败
}

type sentText struct {
	ToUserID     string
	ContextToken string
	Text         string
}

func (f *fakeWeixinSender) SendText(_ context.Context, toUserID, contextToken, text string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil || f.failTimes > 0 {
		if f.failTimes > 0 {
			f.failTimes--
		}
		return "", f.err
	}
	f.sent = append(f.sent, sentText{ToUserID: toUserID, ContextToken: contextToken, Text: text})
	return "client-id", nil
}

// ---------------- markdown → 纯文本模板 ----------------

// TestBuildPlainTextLive 开播模板：不带任何 markdown 语法，换行用 \n
func TestBuildPlainTextLive(t *testing.T) {
	msg := Message{
		Title:      "🔴 B站 开播提醒",
		Content:    "**直播间**：CS-advent\n\n**标题**：LVG vs PV\n\n**主播**：CS-advent\n\n**开播时间**：2026-11-26 13:50:00",
		Type:       "live",
		Link:       "https://live.bilibili.com/1883358196",
		PlatformCN: "B站",
		RoomName:   "CS-advent",
		Anchor:     "CS-advent",
		RoomTitle:  "LVG vs PV",
		TimeText:   "11-26 13:50",
	}
	got := BuildPlainText(msg)

	want := "🔴 【开播】B站 · CS-advent\n" +
		"标题：LVG vs PV\n" +
		"时间：11-26 13:50\n" +
		"https://live.bilibili.com/1883358196"
	if got != want {
		t.Errorf("开播模板不正确\n实际:\n%s\n期望:\n%s", got, want)
	}

	// 验收点：微信不支持 markdown，输出里不能出现这些语法
	for _, bad := range []string{"**", "##", "](", "```"} {
		if strings.Contains(got, bad) {
			t.Errorf("纯文本里不应包含 markdown 语法 %q:\n%s", bad, got)
		}
	}
	if strings.Contains(got, "\r") {
		t.Error("不应包含 \\r")
	}
}

// TestBuildPlainTextOffline 下播模板带本场时长
func TestBuildPlainTextOffline(t *testing.T) {
	got := BuildPlainText(Message{
		Type:         "offline",
		Content:      "**直播间**：老王\n\n**主播**：老王\n\n**直播时长**：1小时23分钟",
		Link:         "https://www.huya.com/123",
		PlatformCN:   "虎牙",
		RoomName:     "老王",
		Anchor:       "老王",
		DurationText: "1小时23分钟",
	})
	want := "⚫ 【下播】虎牙 · 老王\n本场时长：1小时23分钟\nhttps://www.huya.com/123"
	if got != want {
		t.Errorf("下播模板不正确\n实际:\n%s\n期望:\n%s", got, want)
	}
}

// TestBuildPlainTextFallsBackToContent 结构化字段缺失时回退解析 Content，信息不能丢
func TestBuildPlainTextFallsBackToContent(t *testing.T) {
	got := BuildPlainText(Message{
		Title:   "🔴 开播提醒",
		Content: "**直播间**：某房间\n\n**主播**：某人\n\n**开播时间**：2026-11-26 13:50:00",
		Type:    "live",
		Link:    "https://live.douyu.com/1",
	})
	// 没有结构化字段时标题行直接用调用方给的 Title（它已是给人看的文案）
	for _, want := range []string{"某房间", "某人", "开播时间", "https://live.douyu.com/1", "🔴 开播提醒"} {
		if !strings.Contains(got, want) {
			t.Errorf("回退模板应包含 %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "**") {
		t.Errorf("回退后也不应残留 markdown 粗体标记:\n%s", got)
	}
}

// TestBuildPlainTextTestMessage 测试通知用独立模板
func TestBuildPlainTextTestMessage(t *testing.T) {
	got := BuildPlainText(Message{Type: "test", Title: "🔔 测试通知", Content: "x"})
	if !strings.Contains(got, "测试") || !strings.Contains(got, "微信 ClawBot") {
		t.Errorf("测试通知模板不正确:\n%s", got)
	}
	if strings.Contains(got, "【开播】") || strings.Contains(got, "【下播】") {
		t.Errorf("测试通知不应套开播/下播壳:\n%s", got)
	}
}

// TestBuildPlainTextConvertsMarkdownLinks markdown 链接要转成纯文本，不能留下语法
func TestBuildPlainTextConvertsMarkdownLinks(t *testing.T) {
	got := BuildPlainText(Message{
		Type:    "live",
		Content: "看这里 [点击进入](https://example.com/a) 谢谢",
	})
	if strings.Contains(got, "](") || strings.Contains(got, "[") {
		t.Errorf("markdown 链接语法应被转换:\n%s", got)
	}
	if !strings.Contains(got, "点击进入") {
		t.Errorf("链接文字应保留:\n%s", got)
	}
}

// ---------------- Notifier ----------------

func newTestClawNotifier(st ClawbotStore, sender WeixinSender) *ClawbotNotifier {
	n := NewClawbotNotifier(st, sender)
	n.retry = fastRetry()
	return n
}

func TestClawbotNotifierName(t *testing.T) {
	n := NewClawbotNotifier(newFakeClawStore(), nil)
	if n.Name() != "wechat" {
		t.Errorf("渠道名应为 wechat，实际 %q", n.Name())
	}
}

// TestClawbotEnabled 需要同时满足「已登录」与「至少一个启用的目标」
func TestClawbotEnabled(t *testing.T) {
	st := newFakeClawStore()
	n := NewClawbotNotifier(st, nil)

	if n.Enabled() {
		t.Error("未登录时不应启用")
	}

	st.account = &store.ClawbotAccount{AccountID: "bot@im.bot", BotToken: "tok"}
	if n.Enabled() {
		t.Error("已登录但没有推送目标时不应启用")
	}

	st.addTarget("u1", false)
	if n.Enabled() {
		t.Error("目标都被停用时不应启用")
	}

	st.addTarget("u2", true)
	if !n.Enabled() {
		t.Error("已登录且有启用目标时应启用")
	}
}

// TestClawbotSendSuccess 每个启用的目标各发一条，且带各自的 context_token
func TestClawbotSendSuccess(t *testing.T) {
	st := newFakeClawStore()
	st.account = &store.ClawbotAccount{AccountID: "bot@im.bot", BotToken: "tok"}
	st.setContact("u1@im.wechat", "ctx-1")
	st.setContact("u2@im.wechat", "ctx-2")
	st.addTarget("u1@im.wechat", true)
	st.addTarget("u2@im.wechat", true)
	st.addTarget("u3@im.wechat", false) // 停用的不发

	sender := &fakeWeixinSender{}
	n := newTestClawNotifier(st, sender)

	results := n.Send(context.Background(), Message{
		Type: "live", PlatformCN: "B站", RoomName: "老王", Anchor: "老王",
		RoomTitle: "标题", TimeText: "11-26 13:50", Link: "https://live.bilibili.com/1",
	})

	if len(results) != 2 {
		t.Fatalf("应只有 2 个启用目标收到消息，实际 %d", len(results))
	}
	for _, r := range results {
		if !r.Success {
			t.Errorf("发送应成功: %+v", r)
		}
		if r.Channel != "wechat" {
			t.Errorf("结果渠道应为 wechat，实际 %s", r.Channel)
		}
	}
	if len(sender.sent) != 2 {
		t.Fatalf("实际发送次数应为 2，实际 %d", len(sender.sent))
	}
	// context_token 必须跟着目标走
	byUser := map[string]sentText{}
	for _, s := range sender.sent {
		byUser[s.ToUserID] = s
	}
	if byUser["u1@im.wechat"].ContextToken != "ctx-1" || byUser["u2@im.wechat"].ContextToken != "ctx-2" {
		t.Errorf("context_token 与目标不匹配: %+v", sender.sent)
	}
	// 发给微信的内容必须是纯文本
	if strings.Contains(sender.sent[0].Text, "**") {
		t.Errorf("发送内容不应含 markdown: %s", sender.sent[0].Text)
	}
}

// TestClawbotSendNotLoggedIn 未登录时给出明确中文错误，而不是空结果
func TestClawbotSendNotLoggedIn(t *testing.T) {
	n := newTestClawNotifier(newFakeClawStore(), &fakeWeixinSender{})
	results := n.Send(context.Background(), Message{Type: "live"})
	if len(results) != 1 || results[0].Success {
		t.Fatalf("未登录应返回一条失败结果: %+v", results)
	}
	if !strings.Contains(results[0].Error, "尚未登录") {
		t.Errorf("错误信息应说明未登录: %s", results[0].Error)
	}
}

// TestClawbotSendSessionExpired context_token 失效时要返回可读的中文原因
func TestClawbotSendSessionExpired(t *testing.T) {
	st := newFakeClawStore()
	st.account = &store.ClawbotAccount{AccountID: "bot@im.bot", BotToken: "tok"}
	st.setContact("u1@im.wechat", "ctx-old")
	st.addTarget("u1@im.wechat", true)

	// 平台在 token 过期时返回 errcode -14 / session timeout
	sender := &fakeWeixinSender{err: errors.New("ilink/bot/sendmessage 200: {\"errcode\":-14,\"errmsg\":\"session timeout\"}")}
	n := newTestClawNotifier(st, sender)

	results := n.Send(context.Background(), Message{Type: "live"})
	if len(results) != 1 {
		t.Fatalf("应有 1 个结果，实际 %d", len(results))
	}
	if results[0].Success {
		t.Fatal("会话过期应判定为失败")
	}
	if results[0].Error != ErrWeixinSessionExpired.Error() {
		t.Errorf("错误信息应为中文提示，实际: %q", results[0].Error)
	}
	if !strings.Contains(results[0].Error, "微信里给 Bot 发一条消息") {
		t.Errorf("应指导用户重新发消息激活会话: %s", results[0].Error)
	}
	// 会话过期不可重试：只应尝试 1 次
	if results[0].Attempts != 1 {
		t.Errorf("会话过期不应重试，实际尝试 %d 次", results[0].Attempts)
	}
}

// TestClawbotSendMissingContextToken 联系人没有 token 时直接给出会话过期提示
func TestClawbotSendMissingContextToken(t *testing.T) {
	st := newFakeClawStore()
	st.account = &store.ClawbotAccount{AccountID: "bot@im.bot", BotToken: "tok"}
	st.setContact("u1@im.wechat", "") // 尚未抓到 token
	st.addTarget("u1@im.wechat", true)

	sender := &fakeWeixinSender{}
	n := newTestClawNotifier(st, sender)

	results := n.Send(context.Background(), Message{Type: "live"})
	if results[0].Success {
		t.Fatal("缺少 context_token 时应失败")
	}
	if results[0].Error != ErrWeixinSessionExpired.Error() {
		t.Errorf("应返回中文会话过期提示，实际 %q", results[0].Error)
	}
	if len(sender.sent) != 0 {
		t.Error("没有 token 时不应发起请求")
	}
}

// TestClawbotSendNoEnabledTarget 有登录但没有启用目标时给出明确提示
func TestClawbotSendNoEnabledTarget(t *testing.T) {
	st := newFakeClawStore()
	st.account = &store.ClawbotAccount{AccountID: "bot@im.bot", BotToken: "tok"}
	st.addTarget("u1@im.wechat", false)

	n := newTestClawNotifier(st, &fakeWeixinSender{})
	results := n.Send(context.Background(), Message{Type: "live"})
	if len(results) != 1 || results[0].Success {
		t.Fatalf("无启用目标时应返回失败结果: %+v", results)
	}
	if !strings.Contains(results[0].Error, "推送目标") {
		t.Errorf("错误信息应提示配置推送目标: %s", results[0].Error)
	}
}

// TestClawbotSendRetriesTransientError 非会话类错误仍应重试
func TestClawbotSendRetriesTransientError(t *testing.T) {
	st := newFakeClawStore()
	st.account = &store.ClawbotAccount{AccountID: "bot@im.bot", BotToken: "tok"}
	st.setContact("u1@im.wechat", "ctx")
	st.addTarget("u1@im.wechat", true)

	n := newTestClawNotifier(st, &flakySender{failTimes: 2})

	results := n.Send(context.Background(), Message{Type: "live"})
	if !results[0].Success {
		t.Fatalf("瞬时错误重试后应成功: %+v", results[0])
	}
	if results[0].Attempts != 3 {
		t.Errorf("应尝试 3 次，实际 %d", results[0].Attempts)
	}
}

// flakySender 前 N 次返回临时错误
type flakySender struct {
	failTimes int
	calls     int
}

func (f *flakySender) SendText(_ context.Context, toUserID, contextToken, text string) (string, error) {
	f.calls++
	if f.calls <= f.failTimes {
		return "", errors.New("临时网络错误")
	}
	return "ok", nil
}

// TestIsContextTokenInvalid 会话失效判定
func TestIsContextTokenInvalid(t *testing.T) {
	cases := []struct {
		msg  string
		want bool
	}{
		{"ilink/bot/sendmessage 200: {\"errcode\":-14,\"errmsg\":\"session timeout\"}", true},
		{"session timeout", true},
		{"context token expired", true},
		{"network is unreachable", false},
		{"", false},
	}
	for _, c := range cases {
		var err error
		if c.msg != "" {
			err = errors.New(c.msg)
		}
		if got := isContextTokenInvalid(err); got != c.want {
			t.Errorf("isContextTokenInvalid(%q) = %v，期望 %v", c.msg, got, c.want)
		}
	}
}

// TestDisplayUserMasked 用户 id 脱敏，避免日志/UI 暴露完整 id
func TestDisplayUserMasked(t *testing.T) {
	got := displayUser("abcdefgh@im.wechat")
	if got != "abcd***@im.wechat" {
		t.Errorf("脱敏结果不正确: %q", got)
	}
	if displayUser("") != "-" {
		t.Errorf("空 id 应返回 -")
	}
}
