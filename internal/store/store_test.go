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
