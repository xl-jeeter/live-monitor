package store

import (
	"path/filepath"
	"testing"
	"time"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("打开数据库失败: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func TestRoomCRUD(t *testing.T) {
	st := openTestStore(t)

	r := &Room{
		Platform: "bilibili", RoomID: "123", Alias: "测试", Enabled: true,
		State: StateUnknown, CreatedAt: "",
	}
	if err := st.CreateRoom(r); err != nil {
		t.Fatalf("创建失败: %v", err)
	}
	if r.ID == 0 {
		t.Fatal("id 未回填")
	}

	got, err := st.GetRoom(r.ID)
	if err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if got.Platform != "bilibili" || got.RoomID != "123" || !got.Enabled {
		t.Errorf("查询结果不正确: %+v", got)
	}

	got.Alias = "改名"
	got.Enabled = false
	if err := st.UpdateRoom(got); err != nil {
		t.Fatalf("更新失败: %v", err)
	}
	got2, _ := st.GetRoom(r.ID)
	if got2.Alias != "改名" || got2.Enabled {
		t.Errorf("更新未生效: %+v", got2)
	}

	// 唯一约束
	dup := &Room{Platform: "bilibili", RoomID: "123", Enabled: true}
	if err := st.CreateRoom(dup); err == nil {
		t.Error("重复房间应报错")
	}

	if err := st.DeleteRoom(r.ID); err != nil {
		t.Fatalf("删除失败: %v", err)
	}
	if _, err := st.GetRoom(r.ID); err != ErrNotFound {
		t.Errorf("删除后应返回 ErrNotFound，实际 %v", err)
	}
	if err := st.DeleteRoom(r.ID); err != ErrNotFound {
		t.Errorf("重复删除应返回 ErrNotFound，实际 %v", err)
	}
}

func TestListRoomsOrder(t *testing.T) {
	st := openTestStore(t)
	for _, id := range []string{"3", "1", "2"} {
		st.CreateRoom(&Room{Platform: "huya", RoomID: id, Enabled: true})
	}
	rooms, _ := st.ListRooms()
	if len(rooms) != 3 {
		t.Fatalf("应有 3 个房间，实际 %d", len(rooms))
	}
	// 按 id 升序
	if rooms[0].RoomID != "3" || rooms[2].RoomID != "2" {
		t.Errorf("应按 id 升序，实际顺序 %s,%s,%s", rooms[0].RoomID, rooms[1].RoomID, rooms[2].RoomID)
	}
}

func TestSettingsDefaultAndSave(t *testing.T) {
	st := openTestStore(t)

	// 首次读取返回默认值
	s, err := st.GetSettings()
	if err != nil {
		t.Fatalf("读取默认设置失败: %v", err)
	}
	if s.PollInterval != 60 {
		t.Errorf("默认轮询间隔应为 60，实际 %d", s.PollInterval)
	}
	if !s.NotifyOnOffline {
		t.Errorf("默认应开启下播通知")
	}
	if s.QQTargets == nil {
		t.Errorf("QQTargets 不应为 nil（应序列化为 []）")
	}

	// 保存
	s.PollInterval = 120
	s.QQAppID = "102000000"
	s.QQAppSecret = "secret"
	s.QQTargets = []QQTarget{{Type: "user", OpenID: "o1", Note: "我"}}
	s.WebhookURL = "https://example.com/hook"
	if err := st.SaveSettings(s); err != nil {
		t.Fatalf("保存设置失败: %v", err)
	}

	got, _ := st.GetSettings()
	if got.PollInterval != 120 || got.QQAppID != "102000000" || len(got.QQTargets) != 1 {
		t.Errorf("设置读取不正确: %+v", got)
	}
	if got.UpdatedAt == "" {
		t.Errorf("UpdatedAt 应被设置")
	}
}

func TestEventsAndTodayCount(t *testing.T) {
	st := openTestStore(t)

	// 今天的 2 条成功通知 + 1 条测试 + 1 条失败
	st.AddEvent(&Event{Type: "live", Channel: "qq", Success: true, RoomName: "a"})
	st.AddEvent(&Event{Type: "offline", Channel: "qq", Success: true, RoomName: "a"})
	st.AddEvent(&Event{Type: "test", Channel: "qq", Success: true})
	st.AddEvent(&Event{Type: "live", Channel: "qq", Success: false, Error: "失败"})

	// 昨天的一条成功通知
	yesterday := time.Now().AddDate(0, 0, -1).Format(time.RFC3339)
	st.AddEvent(&Event{Type: "live", Channel: "qq", Success: true, CreatedAt: yesterday})

	// 今日通知只统计成功的 live/offline
	n, err := st.CountTodayNotices()
	if err != nil {
		t.Fatalf("统计失败: %v", err)
	}
	if n != 2 {
		t.Errorf("今日通知数应为 2（排除 test / 失败 / 昨天），实际 %d", n)
	}

	events, _ := st.ListEvents(100)
	if len(events) != 5 {
		t.Errorf("应有 5 条事件，实际 %d", len(events))
	}
	// 倒序，最新的在前
	if events[0].ID <= events[1].ID {
		t.Errorf("事件应按 id 倒序")
	}
}

func TestListEventsLimit(t *testing.T) {
	st := openTestStore(t)
	for i := 0; i < 20; i++ {
		st.AddEvent(&Event{Type: "live", Channel: "qq", Success: true})
	}
	events, _ := st.ListEvents(5)
	if len(events) != 5 {
		t.Errorf("limit=5 应返回 5 条，实际 %d", len(events))
	}
	// 非法 limit 回退到默认 100
	events, _ = st.ListEvents(-1)
	if len(events) != 20 {
		t.Errorf("非法 limit 应返回全部（最多 100），实际 %d", len(events))
	}
}

func TestUserMessagesUpsert(t *testing.T) {
	st := openTestStore(t)

	st.UpsertUserMessage(&UserMessage{OpenID: "o1", Type: "user", Nickname: "张三", LastText: "第一条"})
	st.UpsertUserMessage(&UserMessage{OpenID: "o1", Type: "user", Nickname: "张三", LastText: "第二条"})
	st.UpsertUserMessage(&UserMessage{OpenID: "g1", Type: "group", Nickname: "群", LastText: "hi"})

	msgs, _ := st.ListUserMessages(10)
	if len(msgs) != 2 {
		t.Fatalf("同一 openid 应只有一条记录，实际 %d 条", len(msgs))
	}
	// 找到 o1，验证内容被更新
	var found bool
	for _, m := range msgs {
		if m.OpenID == "o1" {
			found = true
			if m.LastText != "第二条" {
				t.Errorf("应更新为最新消息，实际 %q", m.LastText)
			}
		}
	}
	if !found {
		t.Error("未找到 o1 的记录")
	}
}

func TestSessionSecretPersisted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	st1, err := Open(path)
	if err != nil {
		t.Fatalf("打开失败: %v", err)
	}
	s1, err := st1.GetOrCreateSecret()
	if err != nil {
		t.Fatalf("生成密钥失败: %v", err)
	}
	if len(s1) != 64 {
		t.Errorf("密钥应为 64 位 hex，实际长度 %d", len(s1))
	}
	st1.Close()

	// 重新打开应拿到同一密钥
	st2, _ := Open(path)
	defer st2.Close()
	s2, _ := st2.GetOrCreateSecret()
	if string(s1) != string(s2) {
		t.Errorf("重启后密钥应保持不变")
	}
}

func TestPersistenceAcrossReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "persist.db")
	st1, _ := Open(path)
	r := &Room{Platform: "douyu", RoomID: "9263298", Alias: "持久化", Enabled: true, State: StateLive}
	st1.CreateRoom(r)
	st1.Close()

	st2, err := Open(path)
	if err != nil {
		t.Fatalf("重新打开失败: %v", err)
	}
	defer st2.Close()
	rooms, _ := st2.ListRooms()
	if len(rooms) != 1 || rooms[0].Alias != "持久化" || rooms[0].State != StateLive {
		t.Errorf("数据未持久化: %+v", rooms)
	}
}

// ---------------- 1.1.0：通知渠道解析 ----------------

func TestParseNotifyChannels(t *testing.T) {
	cases := []struct {
		raw  string
		want []string
	}{
		// 空值回退到默认渠道（微信）
		{"", []string{"wechat"}},
		{"   ", []string{"wechat"}},
		// 单个渠道
		{"wechat", []string{"wechat"}},
		{"qq", []string{"qq"}},
		{"webhook", []string{"webhook"}},
		// 多选：输出顺序固定为 wechat → qq → webhook
		{"webhook,qq,wechat", []string{"wechat", "qq", "webhook"}},
		{"qq,wechat", []string{"wechat", "qq"}},
		// 大小写与空格无关
		{"  WeChat , QQ ", []string{"wechat", "qq"}},
		// 重复去重
		{"wechat,wechat", []string{"wechat"}},
		// 非法值被丢弃
		{"wechat,telegram", []string{"wechat"}},
		// 全是非法值 → 回退默认
		{"telegram,sms", []string{"wechat"}},
	}
	for _, c := range cases {
		got := ParseNotifyChannels(c.raw)
		if len(got) != len(c.want) {
			t.Errorf("ParseNotifyChannels(%q) = %v，期望 %v", c.raw, got, c.want)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("ParseNotifyChannels(%q) = %v，期望 %v", c.raw, got, c.want)
				break
			}
		}
	}
}

func TestFormatNotifyChannels(t *testing.T) {
	cases := []struct {
		in   []string
		want string
	}{
		{[]string{"wechat"}, "wechat"},
		{[]string{"webhook", "wechat"}, "wechat,webhook"},
		{[]string{"qq", "wechat", "webhook"}, "wechat,qq,webhook"},
		// 空列表回退默认渠道，保证「不推送」不会被静默保存
		{[]string{}, "wechat"},
		{nil, "wechat"},
		{[]string{"bogus"}, "wechat"},
	}
	for _, c := range cases {
		if got := FormatNotifyChannels(c.in); got != c.want {
			t.Errorf("FormatNotifyChannels(%v) = %q，期望 %q", c.in, got, c.want)
		}
	}
}

// TestSettingsNotifyChannelDefault 新库默认渠道是微信（1.1.0 的默认行为）
func TestSettingsNotifyChannelDefault(t *testing.T) {
	st := openTestStore(t)
	s, err := st.GetSettings()
	if err != nil {
		t.Fatalf("读取默认设置失败: %v", err)
	}
	if s.NotifyChannel != "wechat" {
		t.Errorf("默认 notify_channel 应为 wechat，实际 %q", s.NotifyChannel)
	}
	if !s.ChannelEnabled("wechat") {
		t.Error("默认应启用微信渠道")
	}
	if s.ChannelEnabled("qq") || s.ChannelEnabled("webhook") {
		t.Error("默认不应启用 QQ / Webhook")
	}
}

// TestSettingsNotifyChannelMigration 1.0.x 的老库（settings JSON 里没有该字段）
// 读出来应补成默认渠道，而不是空串导致「一个渠道都不发」。
func TestSettingsNotifyChannelMigration(t *testing.T) {
	st := openTestStore(t)
	// 直接写一条 1.0.x 格式的 JSON（没有 notify_channel）
	_, err := st.db.Exec(`INSERT INTO settings (id, data, updated_at) VALUES (1, ?, ?)
		ON CONFLICT(id) DO UPDATE SET data=excluded.data, updated_at=excluded.updated_at`,
		`{"poll_interval":60,"qq_targets":[],"notify_on_offline":true}`, NowRFC3339())
	if err != nil {
		t.Fatalf("写入老格式设置失败: %v", err)
	}

	s, err := st.GetSettings()
	if err != nil {
		t.Fatalf("读取设置失败: %v", err)
	}
	if s.NotifyChannel != "wechat" {
		t.Errorf("老库应补齐默认渠道 wechat，实际 %q", s.NotifyChannel)
	}
	if s.PollInterval != 60 {
		t.Errorf("老库其它字段应保留，实际 poll_interval=%d", s.PollInterval)
	}
}

// TestSettingsNotifyChannelRoundTrip 多选渠道应能完整存取
func TestSettingsNotifyChannelRoundTrip(t *testing.T) {
	st := openTestStore(t)
	s, _ := st.GetSettings()
	s.NotifyChannel = "webhook,wechat"
	if err := st.SaveSettings(s); err != nil {
		t.Fatalf("保存失败: %v", err)
	}
	got, _ := st.GetSettings()
	if got.NotifyChannel != "webhook,wechat" {
		t.Errorf("原始字符串应原样保留，实际 %q", got.NotifyChannel)
	}
	ch := got.Channels()
	if len(ch) != 2 || ch[0] != "wechat" || ch[1] != "webhook" {
		t.Errorf("解析结果不正确（应固定顺序）: %v", ch)
	}
}

// ---------------- 1.1.0：微信 ClawBot 数据 ----------------

func TestClawbotAccountSaveAndClear(t *testing.T) {
	st := openTestStore(t)

	if _, err := st.GetClawbotAccount(); err != ErrNotFound {
		t.Fatalf("未登录时应返回 ErrNotFound，实际 %v", err)
	}

	a := &ClawbotAccount{
		AccountID: "bot@im.bot", BotToken: "secret-token",
		BaseURL: "https://ilinkai.weixin.qq.com", UserID: "user@im.wechat",
	}
	if err := st.SaveClawbotAccount(a); err != nil {
		t.Fatalf("保存账号失败: %v", err)
	}
	got, err := st.GetClawbotAccount()
	if err != nil {
		t.Fatalf("读取账号失败: %v", err)
	}
	if got.AccountID != "bot@im.bot" || got.BotToken != "secret-token" || got.UserID != "user@im.wechat" {
		t.Errorf("账号读取不正确: %+v", got)
	}
	if got.CreatedAt == "" {
		t.Error("CreatedAt 应被设置")
	}

	// 重新扫码应覆盖而不是新增（单行表）
	if err := st.SaveClawbotAccount(&ClawbotAccount{AccountID: "bot2@im.bot", BotToken: "t2"}); err != nil {
		t.Fatalf("覆盖保存失败: %v", err)
	}
	got2, _ := st.GetClawbotAccount()
	if got2.AccountID != "bot2@im.bot" {
		t.Errorf("应覆盖为最新账号，实际 %q", got2.AccountID)
	}

	// 退出登录清空账号 / 联系人 / 目标
	st.UpsertClawbotContact(&ClawbotContact{UserID: "u1", ContextToken: "c1"})
	st.AddClawbotTarget("u1")
	if err := st.ClearClawbot(); err != nil {
		t.Fatalf("清空失败: %v", err)
	}
	if _, err := st.GetClawbotAccount(); err != ErrNotFound {
		t.Error("清空后账号应不存在")
	}
	contacts, _ := st.ListClawbotContacts(10)
	if len(contacts) != 0 {
		t.Errorf("清空后不应有联系人，实际 %d", len(contacts))
	}
	targets, _ := st.ListClawbotTargets()
	if len(targets) != 0 {
		t.Errorf("清空后不应有推送目标，实际 %d", len(targets))
	}
}

// TestClawbotContactUpsert 同一联系人只保留一条，context_token 必须用最新的覆盖
func TestClawbotContactUpsert(t *testing.T) {
	st := openTestStore(t)

	st.UpsertClawbotContact(&ClawbotContact{
		UserID: "u1@im.wechat", Nickname: "张三", LastText: "第一条", ContextToken: "ctx-1",
	})
	st.UpsertClawbotContact(&ClawbotContact{
		UserID: "u1@im.wechat", Nickname: "张三", LastText: "第二条", ContextToken: "ctx-2",
	})
	st.UpsertClawbotContact(&ClawbotContact{
		UserID: "u2@im.wechat", Nickname: "李四", LastText: "hi", ContextToken: "ctx-b",
	})

	contacts, err := st.ListClawbotContacts(10)
	if err != nil {
		t.Fatalf("读取联系人失败: %v", err)
	}
	if len(contacts) != 2 {
		t.Fatalf("同一 user_id 应只有一条，实际 %d 条", len(contacts))
	}

	c, err := st.GetClawbotContact("u1@im.wechat")
	if err != nil {
		t.Fatalf("读取联系人失败: %v", err)
	}
	if c.LastText != "第二条" {
		t.Errorf("应更新为最新消息，实际 %q", c.LastText)
	}
	// 验收点：token 必须用最新的，否则推送会因过期失败
	if c.ContextToken != "ctx-2" {
		t.Errorf("context_token 应更新为最新值，实际 %q", c.ContextToken)
	}

	// 新消息没有昵称时不应把已有昵称清空
	st.UpsertClawbotContact(&ClawbotContact{UserID: "u1@im.wechat", LastText: "第三条", ContextToken: "ctx-3"})
	c2, _ := st.GetClawbotContact("u1@im.wechat")
	if c2.Nickname != "张三" {
		t.Errorf("昵称为空时不应覆盖旧值，实际 %q", c2.Nickname)
	}
	if c2.ContextToken != "ctx-3" {
		t.Errorf("token 应继续更新，实际 %q", c2.ContextToken)
	}
}

// TestClawbotContactsOrder 按最后消息时间倒序
func TestClawbotContactsOrder(t *testing.T) {
	st := openTestStore(t)
	st.UpsertClawbotContact(&ClawbotContact{UserID: "old", LastAt: "2026-11-01T10:00:00+08:00", ContextToken: "a"})
	st.UpsertClawbotContact(&ClawbotContact{UserID: "new", LastAt: "2026-11-26T10:00:00+08:00", ContextToken: "b"})

	contacts, _ := st.ListClawbotContacts(10)
	if len(contacts) != 2 || contacts[0].UserID != "new" {
		t.Errorf("应按最后消息时间倒序，实际 %+v", contacts)
	}
}

// TestClawbotTargetAddDelete 目标增删
func TestClawbotTargetAddDelete(t *testing.T) {
	st := openTestStore(t)
	st.UpsertClawbotContact(&ClawbotContact{UserID: "u1@im.wechat", Nickname: "张三", ContextToken: "c1"})

	target, err := st.AddClawbotTarget("u1@im.wechat")
	if err != nil {
		t.Fatalf("添加目标失败: %v", err)
	}
	if target.ID == 0 || !target.Enabled {
		t.Errorf("新目标应启用且有 id: %+v", target)
	}

	// 重复添加不应报错，也不应产生第二条
	target2, err := st.AddClawbotTarget("u1@im.wechat")
	if err != nil {
		t.Fatalf("重复添加应幂等: %v", err)
	}
	if target2.ID != target.ID {
		t.Errorf("重复添加应复用同一条记录，id %d vs %d", target.ID, target2.ID)
	}

	targets, _ := st.ListClawbotTargets()
	if len(targets) != 1 {
		t.Fatalf("应只有 1 个目标，实际 %d", len(targets))
	}
	// 联表带出昵称，方便 UI 直接展示
	if targets[0].Nickname != "张三" {
		t.Errorf("应联表带出昵称，实际 %q", targets[0].Nickname)
	}

	// 停用
	if err := st.SetClawbotTargetEnabled(target.ID, false); err != nil {
		t.Fatalf("停用失败: %v", err)
	}
	targets, _ = st.ListClawbotTargets()
	if targets[0].Enabled {
		t.Error("应已停用")
	}

	if err := st.DeleteClawbotTarget(target.ID); err != nil {
		t.Fatalf("删除失败: %v", err)
	}
	targets, _ = st.ListClawbotTargets()
	if len(targets) != 0 {
		t.Errorf("删除后不应有目标，实际 %d", len(targets))
	}
	if err := st.DeleteClawbotTarget(target.ID); err != ErrNotFound {
		t.Errorf("重复删除应返回 ErrNotFound，实际 %v", err)
	}
	if err := st.SetClawbotTargetEnabled(target.ID, true); err != ErrNotFound {
		t.Errorf("对不存在的目标操作应返回 ErrNotFound，实际 %v", err)
	}
}
