package web

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"live-monitor/internal/clawbot"
	"live-monitor/internal/monitor"
	"live-monitor/internal/notify"
	"live-monitor/internal/platform"
	"live-monitor/internal/store"
)

// stubParser 固定返回直播中
type stubParser struct{ live bool }

func (s *stubParser) Platform() platform.Platform { return platform.Bilibili }
func (s *stubParser) Fetch(ctx context.Context, roomID string) (platform.Status, error) {
	return platform.Status{
		IsLive: s.live, LiveLabel: platform.LabelLive, Title: "测试标题", Anchor: "测试主播",
		Raw: json.RawMessage(`{"stub":true}`),
	}, nil
}

type stubSender struct{ n int }

func (s *stubSender) Send(ctx context.Context, msg notify.Message) []notify.Result {
	s.n++
	return []notify.Result{{Target: "stub", Channel: "stub", Success: true, Attempts: 1}}
}

type testEnv struct {
	srv    *Server
	store  *store.Store
	mon    *monitor.Monitor
	client *http.Client
	base   string
	sender *stubSender
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "web-test.db"))
	if err != nil {
		t.Fatalf("打开数据库失败: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	parser := &stubParser{live: true}
	factory := func(p platform.Platform) (platform.Parser, error) { return parser, nil }
	sender := &stubSender{}
	mon := monitor.New(st, factory, sender)
	mon.NotifyTimeout = 3 * time.Second

	secret, err := st.GetOrCreateSecret()
	if err != nil {
		t.Fatalf("生成密钥失败: %v", err)
	}
	session := NewSessionManager(secret)
	hub := NewSSEHub()
	mon.SetBroadcaster(hub)

	srv := NewServer(st, mon, hub, session, Config{
		AdminPassword:   "test-pass",
		DefaultPassword: false,
		Version:         "test",
	})
	// 微信 ClawBot 管理器：不调用 Start（测试里不需要后台长轮询），
	// 只提供扫码会话管理与数据库操作，接口行为与生产一致。
	srv.SetClawbotManager(clawbot.NewManager(st, filepath.Join(t.TempDir(), "web-test.db")))

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	return &testEnv{srv: srv, store: st, mon: mon, client: ts.Client(), base: ts.URL, sender: sender}
}

// request 发请求；cookie 不为空时带上登录态
func (e *testEnv) request(t *testing.T, method, path string, body any, cookie *http.Cookie) (*http.Response, []byte) {
	t.Helper()
	var rdr *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rdr = bytes.NewReader(b)
	} else {
		rdr = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, e.base+path, rdr)
	if err != nil {
		t.Fatalf("构造请求失败: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if cookie != nil {
		req.AddCookie(cookie)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatalf("请求失败: %v", err)
	}
	defer resp.Body.Close()
	var buf bytes.Buffer
	buf.ReadFrom(resp.Body)
	return resp, buf.Bytes()
}

func (e *testEnv) login(t *testing.T) *http.Cookie {
	t.Helper()
	resp, body := e.request(t, "POST", "/api/auth/login", map[string]string{"password": "test-pass"}, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("登录失败 HTTP %d: %s", resp.StatusCode, body)
	}
	for _, c := range resp.Cookies() {
		if c.Name == CookieName {
			return c
		}
	}
	t.Fatal("登录响应没有 Set-Cookie")
	return nil
}

func decode(t *testing.T, b []byte, v any) {
	t.Helper()
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatalf("解析响应失败: %v; body=%s", err, b)
	}
}

// TestAuthConfigPublic 验收点：/api/auth/config 不需要登录即可访问
func TestAuthConfigPublic(t *testing.T) {
	env := newTestEnv(t)
	resp, body := env.request(t, "GET", "/api/auth/config", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("期望 200，实际 %d: %s", resp.StatusCode, body)
	}
	var cfg map[string]any
	decode(t, body, &cfg)
	if _, ok := cfg["defaultPassword"]; !ok {
		t.Errorf("响应缺少 defaultPassword 字段: %s", body)
	}
}

// TestProtectedEndpointsRequireAuth 除 auth 外的 /api/* 都要登录
func TestProtectedEndpointsRequireAuth(t *testing.T) {
	env := newTestEnv(t)
	paths := []struct{ method, path string }{
		{"GET", "/api/rooms"},
		{"POST", "/api/rooms"},
		{"PUT", "/api/rooms/1"},
		{"DELETE", "/api/rooms/1"},
		{"POST", "/api/rooms/1/check"},
		{"GET", "/api/settings"},
		{"PUT", "/api/settings"},
		{"POST", "/api/settings/test-notify"},
		{"GET", "/api/status"},
		{"GET", "/api/events"},
		{"GET", "/api/stream"},
	}
	for _, p := range paths {
		resp, _ := env.request(t, p.method, p.path, nil, nil)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s %s 未登录期望 401，实际 %d", p.method, p.path, resp.StatusCode)
		}
	}
}

func TestLoginWrongPassword(t *testing.T) {
	env := newTestEnv(t)
	resp, _ := env.request(t, "POST", "/api/auth/login", map[string]string{"password": "wrong"}, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("错误密码期望 401，实际 %d", resp.StatusCode)
	}
}

// TestRoomCRUD 房间增删改查
func TestRoomCRUD(t *testing.T) {
	env := newTestEnv(t)
	cookie := env.login(t)

	// 新增
	resp, body := env.request(t, "POST", "/api/rooms",
		map[string]string{"platform": "bilibili", "room_id": "1883358196", "alias": "老王"}, cookie)
	if resp.StatusCode != 200 {
		t.Fatalf("新增房间失败 %d: %s", resp.StatusCode, body)
	}
	var created roomView
	decode(t, body, &created)
	if created.ID == 0 {
		t.Fatal("新增后 id 为 0")
	}
	if created.Link != "https://live.bilibili.com/1883358196" {
		t.Errorf("直链错误: %s", created.Link)
	}
	// 新增后立即检测一次，应该已是在播状态
	if created.State != store.StateLive {
		t.Errorf("新增后应检测到直播中（第一次为待确认，取决于实现），实际 %s", created.State)
	}

	// 列表
	_, body = env.request(t, "GET", "/api/rooms", nil, cookie)
	var list struct {
		Rooms []roomView `json:"rooms"`
	}
	decode(t, body, &list)
	if len(list.Rooms) != 1 {
		t.Fatalf("房间数应为 1，实际 %d", len(list.Rooms))
	}

	// 修改别名 + 禁用
	disabled := false
	_, body = env.request(t, "PUT", "/api/rooms/1",
		map[string]any{"alias": "新别名", "enabled": disabled}, cookie)
	var updated roomView
	decode(t, body, &updated)
	if updated.Alias != "新别名" {
		t.Errorf("别名未更新: %q", updated.Alias)
	}
	if updated.Enabled {
		t.Errorf("应已禁用")
	}

	// 重复添加应报错
	resp, _ = env.request(t, "POST", "/api/rooms",
		map[string]string{"platform": "bilibili", "room_id": "1883358196"}, cookie)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("重复房间期望 400，实际 %d", resp.StatusCode)
	}

	// 删除
	resp, _ = env.request(t, "DELETE", "/api/rooms/1", nil, cookie)
	if resp.StatusCode != 200 {
		t.Fatalf("删除失败 %d", resp.StatusCode)
	}
	rooms, _ := env.store.ListRooms()
	if len(rooms) != 0 {
		t.Errorf("删除后应为空，实际 %d", len(rooms))
	}
}

// TestNormalizeRoomIDFromURL 允许粘贴直播间链接
func TestNormalizeRoomIDFromURL(t *testing.T) {
	cases := []struct{ in, want string }{
		{"1883358196", "1883358196"},
		{"https://live.bilibili.com/1883358196", "1883358196"},
		{"https://www.huya.com/10188/", "10188"},
		{"https://live.douyin.com/768392702185?foo=1", "768392702185"},
		{" 9263298 ", "9263298"},
	}
	for _, tc := range cases {
		if got := normalizeRoomID(platform.Bilibili, tc.in); got != tc.want {
			t.Errorf("normalizeRoomID(%q) = %q，期望 %q", tc.in, got, tc.want)
		}
	}
}

// TestSettingsSecretNotLeaked 验收点：secret 只回 hasSecret，不回明文
func TestSettingsSecretNotLeaked(t *testing.T) {
	env := newTestEnv(t)
	cookie := env.login(t)

	// 保存 secret
	resp, body := env.request(t, "PUT", "/api/settings", map[string]any{
		"qq_app_id":     "102000000",
		"qq_app_secret": "super-secret-value",
		"qq_targets": []map[string]string{
			{"type": "user", "openid": "user-openid-1"},
		},
		"webhook_url":    "https://example.com/hook",
		"webhook_secret": "webhook-secret-value",
	}, cookie)
	if resp.StatusCode != 200 {
		t.Fatalf("保存设置失败 %d: %s", resp.StatusCode, body)
	}
	if strings.Contains(string(body), "super-secret-value") {
		t.Errorf("保存响应泄露了 QQ secret: %s", body)
	}

	// 读取设置
	_, body = env.request(t, "GET", "/api/settings", nil, cookie)
	if strings.Contains(string(body), "super-secret-value") {
		t.Errorf("读取设置泄露了 QQ secret: %s", body)
	}
	if strings.Contains(string(body), "webhook-secret-value") {
		t.Errorf("读取设置泄露了 webhook secret: %s", body)
	}

	var view settingsView
	decode(t, body, &view)
	if !view.QQHasSecret {
		t.Errorf("qq_has_secret 应为 true")
	}
	if !view.WebhookHasSecret {
		t.Errorf("webhook_has_secret 应为 true")
	}
	if view.QQAppSecret != "" || view.WebhookSecret != "" {
		t.Errorf("secret 字段应为空字符串")
	}

	// 数据库里确实保存了
	st, _ := env.store.GetSettings()
	if st.QQAppSecret != "super-secret-value" {
		t.Errorf("数据库中的 secret 不正确: %q", st.QQAppSecret)
	}

	// 传空字符串表示不修改
	env.request(t, "PUT", "/api/settings", map[string]any{
		"qq_app_secret":  "",
		"webhook_secret": "",
	}, cookie)
	st, _ = env.store.GetSettings()
	if st.QQAppSecret != "super-secret-value" {
		t.Errorf("空字符串不应覆盖已有 secret，实际 %q", st.QQAppSecret)
	}
	if st.WebhookSecret != "webhook-secret-value" {
		t.Errorf("空字符串不应覆盖已有 webhook secret，实际 %q", st.WebhookSecret)
	}
}

// TestPollIntervalValidation 轮询间隔范围校验
func TestPollIntervalValidation(t *testing.T) {
	env := newTestEnv(t)
	cookie := env.login(t)

	for _, v := range []int{29, 601, 0, -10} {
		resp, _ := env.request(t, "PUT", "/api/settings", map[string]any{"poll_interval": v}, cookie)
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("poll_interval=%d 期望 400，实际 %d", v, resp.StatusCode)
		}
	}
	resp, _ := env.request(t, "PUT", "/api/settings", map[string]any{"poll_interval": 30}, cookie)
	if resp.StatusCode != 200 {
		t.Errorf("poll_interval=30 期望 200，实际 %d", resp.StatusCode)
	}
	if got := env.mon.Interval(); got != 30 {
		t.Errorf("调度器间隔应更新为 30，实际 %d", got)
	}
}

// TestStatusAndEvents 概览统计与事件历史
func TestStatusAndEvents(t *testing.T) {
	env := newTestEnv(t)
	cookie := env.login(t)

	env.store.CreateRoom(&store.Room{Platform: "bilibili", RoomID: "1", Enabled: true, State: store.StateLive})
	env.store.CreateRoom(&store.Room{Platform: "douyu", RoomID: "2", Enabled: true, State: store.StateOffline})

	_, body := env.request(t, "GET", "/api/status", nil, cookie)
	var stats store.Stats
	decode(t, body, &stats)
	if stats.TotalRooms != 2 || stats.LiveRooms != 1 || stats.OfflineRooms != 1 {
		t.Errorf("统计不正确: %+v", stats)
	}

	env.store.AddEvent(&store.Event{Type: "live", Channel: "qq", Success: true, RoomName: "a"})
	env.store.AddEvent(&store.Event{Type: "offline", Channel: "qq", Success: false, RoomName: "b"})

	_, body = env.request(t, "GET", "/api/events?limit=10", nil, cookie)
	var evs struct {
		Events []*store.Event `json:"events"`
	}
	decode(t, body, &evs)
	if len(evs.Events) != 2 {
		t.Fatalf("事件数应为 2，实际 %d", len(evs.Events))
	}
	// 按时间倒序：最后插入的在前
	if evs.Events[0].Type != "offline" {
		t.Errorf("事件应按倒序返回，首条为 %s", evs.Events[0].Type)
	}
}

// TestPagesRequireLogin 未登录访问页面返回登录页
func TestPagesRequireLogin(t *testing.T) {
	env := newTestEnv(t)

	resp, body := env.request(t, "GET", "/", nil, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("期望 200，实际 %d", resp.StatusCode)
	}
	if !strings.Contains(string(body), "管理员密码") {
		t.Errorf("未登录访问 / 应返回登录页")
	}

	// 已登录返回应用页
	cookie := env.login(t)
	resp, body = env.request(t, "GET", "/settings", nil, cookie)
	if resp.StatusCode != 200 {
		t.Fatalf("期望 200，实际 %d", resp.StatusCode)
	}
	if !strings.Contains(string(body), "监控面板") {
		t.Errorf("已登录访问 /settings 应返回应用页")
	}
}

// TestSSEHeartbeat SSE 需要先发 hello，再发心跳
func TestSSEHeartbeat(t *testing.T) {
	env := newTestEnv(t)
	cookie := env.login(t)

	req, _ := http.NewRequest("GET", env.base+"/api/stream", nil)
	req.AddCookie(cookie)
	resp, err := env.client.Do(req)
	if err != nil {
		t.Fatalf("连接 SSE 失败: %v", err)
	}
	defer resp.Body.Close()

	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type 应为 text/event-stream，实际 %s", ct)
	}

	// 读取 hello 事件
	buf := make([]byte, 512)
	n, err := resp.Body.Read(buf)
	if err != nil {
		t.Fatalf("读取 SSE 数据失败: %v", err)
	}
	got := string(buf[:n])
	if !strings.Contains(got, "event: hello") {
		t.Errorf("SSE 首帧应为 hello，实际: %q", got)
	}
}

// TestQQCallbackValidation 回调地址验证签名
func TestQQCallbackValidation(t *testing.T) {
	env := newTestEnv(t)
	// 配置 AppSecret
	env.store.SaveSettings(&store.Settings{
		PollInterval: 60, QQAppID: "11111111", QQAppSecret: "DG5g3B4j9X2KOErG",
		QQTargets: []store.QQTarget{}, NotifyOnOffline: true,
	})

	// 官方文档里的示例数据
	payload := `{"d":{"plain_token":"Arq0D5A61EgUu4OxUvOp","event_ts":"1725442341"},"op":13}`
	resp, body := env.request(t, "POST", "/api/qq/callback", json.RawMessage(payload), nil)
	if resp.StatusCode != 200 {
		t.Fatalf("回调验证失败 %d: %s", resp.StatusCode, body)
	}
	var out map[string]string
	decode(t, body, &out)
	if out["plain_token"] != "Arq0D5A61EgUu4OxUvOp" {
		t.Errorf("plain_token 未回显: %v", out)
	}
	// 文档给出的期望签名
	const wantSig = "87befc99c42c651b3aac0278e71ada338433ae26fcb24307bdc5ad38c1adc2d01bcfcadc0842edac85e85205028a1132afe09280305f13aa6909ffc2d652c706"
	if out["signature"] != wantSig {
		t.Errorf("签名与官方文档示例不一致\n期望: %s\n实际: %s", wantSig, out["signature"])
	}
}

// TestQQCallbackExtractOpenID 从 C2C 消息事件里提取 openid
func TestQQCallbackExtractOpenID(t *testing.T) {
	env := newTestEnv(t)
	env.store.SaveSettings(&store.Settings{
		PollInterval: 60, QQAppID: "11111111", QQAppSecret: "secret",
		QQTargets: []store.QQTarget{}, NotifyOnOffline: true,
	})

	payload := `{"op":0,"t":"C2C_MESSAGE_CREATE","id":"evt1","d":{
		"id":"msg1","content":"绑定","author":{"user_openid":"USER_OPENID_123","username":"张三"}}}`
	resp, body := env.request(t, "POST", "/api/qq/callback", json.RawMessage(payload), nil)
	if resp.StatusCode != 200 {
		t.Fatalf("回调处理失败 %d: %s", resp.StatusCode, body)
	}

	// 设置页接口能读到
	cookie := env.login(t)
	_, body = env.request(t, "GET", "/api/settings/qq-recent-messages", nil, cookie)
	if !strings.Contains(string(body), "USER_OPENID_123") {
		t.Errorf("最近消息里应包含提取到的 openid: %s", body)
	}
}

// TestSessionForgery Cookie 被篡改后应失效
func TestSessionForgery(t *testing.T) {
	env := newTestEnv(t)
	cookie := env.login(t)

	// 篡改签名
	bad := *cookie
	bad.Value = cookie.Value[:len(cookie.Value)-4] + "AAAA"
	resp, _ := env.request(t, "GET", "/api/rooms", nil, &bad)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("篡改 Cookie 期望 401，实际 %d", resp.StatusCode)
	}
}

// TestSessionExpiry 过期 Cookie 应失效
func TestSessionExpiry(t *testing.T) {
	sm := NewSessionManager([]byte("test-secret"))
	issued := time.Now().Add(-31 * 24 * time.Hour)
	v := sm.Issue(issued)
	if sm.Verify(v, time.Now()) {
		t.Errorf("31 天前的 Cookie 应已过期")
	}
	// 有效期内的应通过
	if !sm.Verify(sm.Issue(time.Now()), time.Now()) {
		t.Errorf("新签发的 Cookie 应有效")
	}
}

// fakeNotifier 测试用的假通知器
type fakeNotifier struct {
	name    string
	enabled bool
	sent    int
	result  notify.Result
}

func (f *fakeNotifier) Name() string  { return f.name }
func (f *fakeNotifier) Enabled() bool { return f.enabled }
func (f *fakeNotifier) Send(ctx context.Context, msg notify.Message) []notify.Result {
	f.sent++
	return []notify.Result{f.result}
}

// TestTestNotifyEndpoint 设置页「发送测试通知」：返回平台真实响应并写入事件表
func TestTestNotifyEndpoint(t *testing.T) {
	env := newTestEnv(t)
	cookie := env.login(t)

	qq := &fakeNotifier{
		name: "qq", enabled: true,
		result: notify.Result{
			Target: "openid-x", Channel: "qq", Success: true, Attempts: 1,
			Response: `{"id":"MSGID123"}`,
		},
	}
	wh := &fakeNotifier{name: "webhook", enabled: true,
		result: notify.Result{Target: "https://hook", Channel: "webhook", Success: true, Attempts: 1}}
	env.srv.SetNotifierFactory(func(*store.Settings) NotifySet {
		return NotifySet{QQ: qq, Webhook: wh}
	})

	resp, body := env.request(t, "POST", "/api/settings/test-notify",
		map[string]string{"channel": "all"}, cookie)
	if resp.StatusCode != 200 {
		t.Fatalf("期望 200，实际 %d: %s", resp.StatusCode, body)
	}

	var out struct {
		OK       bool `json:"ok"`
		Channels []struct {
			Channel string          `json:"channel"`
			Enabled bool            `json:"enabled"`
			Results []notify.Result `json:"results"`
		} `json:"channels"`
	}
	decode(t, body, &out)
	if !out.OK {
		t.Errorf("测试通知应成功: %s", body)
	}
	if qq.sent != 1 || wh.sent != 1 {
		t.Errorf("两个渠道都应被调用，实际 qq=%d webhook=%d", qq.sent, wh.sent)
	}
	// 验收点：必须返回平台真实响应。
	// 1.1.0 起响应里多了微信渠道（未注入时 Enabled=false），按渠道名定位而不是下标。
	var qqResp string
	for _, ch := range out.Channels {
		if ch.Channel == "qq" && len(ch.Results) > 0 {
			qqResp = ch.Results[0].Response
		}
	}
	if qqResp != `{"id":"MSGID123"}` {
		t.Errorf("应返回平台原始响应: %+v", out.Channels)
	}

	// 事件表应记录测试通知
	events, _ := env.store.ListEvents(10)
	var testEvents int
	for _, e := range events {
		if e.Type == "test" {
			testEvents++
		}
	}
	if testEvents != 2 {
		t.Errorf("应记录 2 条 test 事件（两个渠道），实际 %d", testEvents)
	}
}

// TestTestNotifyEndpointDisabled 未配置渠道时明确返回未启用
func TestTestNotifyEndpointDisabled(t *testing.T) {
	env := newTestEnv(t)
	cookie := env.login(t)

	env.srv.SetNotifierFactory(func(*store.Settings) NotifySet {
		return NotifySet{
			QQ:      &fakeNotifier{name: "qq", enabled: false},
			Webhook: &fakeNotifier{name: "webhook", enabled: false},
		}
	})

	_, body := env.request(t, "POST", "/api/settings/test-notify", map[string]string{}, cookie)
	var out struct {
		OK       bool `json:"ok"`
		Channels []struct {
			Enabled bool   `json:"enabled"`
			Error   string `json:"error"`
		} `json:"channels"`
	}
	decode(t, body, &out)
	if out.OK {
		t.Errorf("未配置渠道时不应报成功")
	}
	for _, ch := range out.Channels {
		if ch.Enabled {
			t.Errorf("渠道应标记为未启用")
		}
	}
}

// TestCreateRoomSkipsDebounce 新增房间应跳过防抖、立即确认状态
func TestCreateRoomSkipsDebounce(t *testing.T) {
	env := newTestEnv(t)
	cookie := env.login(t)

	_, body := env.request(t, "POST", "/api/rooms",
		map[string]string{"platform": "bilibili", "room_id": "999"}, cookie)
	var created roomView
	decode(t, body, &created)
	if created.State != store.StateLive {
		t.Errorf("新增直播中的房间应直接确认 live，实际 %s", created.State)
	}
	if created.PendingCount != 0 {
		t.Errorf("跳过防抖后 pending_count 应为 0，实际 %d", created.PendingCount)
	}
}
