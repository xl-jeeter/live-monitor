package monitor_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"live-monitor/internal/monitor"
	"live-monitor/internal/notify"
	"live-monitor/internal/platform"
	"live-monitor/internal/store"
)

// fakeParser 按预设序列返回状态，用于驱动状态机
type fakeParser struct {
	mu       sync.Mutex
	statuses []platform.Status
	errors   []error
	calls    int
}

func (f *fakeParser) Platform() platform.Platform { return platform.Bilibili }

func (f *fakeParser) Fetch(ctx context.Context, roomID string) (platform.Status, error) {
	f.mu.Lock()
	i := f.calls
	f.calls++
	f.mu.Unlock()
	// 下标必须在自增前取，否则会返回序列的下一项
	if i < len(f.errors) && f.errors[i] != nil {
		return platform.Status{}, f.errors[i]
	}
	if len(f.statuses) > 0 {
		if i < len(f.statuses) {
			return f.statuses[i], nil
		}
		// 序列用完后返回最后一项
		return f.statuses[len(f.statuses)-1], nil
	}
	return platform.Status{}, nil
}

func (f *fakeParser) Calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// fakeSender 记录所有发送的消息
type fakeSender struct {
	mu   sync.Mutex
	msgs []notify.Message
}

func (f *fakeSender) Send(ctx context.Context, msg notify.Message) []notify.Result {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.msgs = append(f.msgs, msg)
	return []notify.Result{{
		Target:   "fake",
		Channel:  "fake",
		Success:  true,
		Attempts: 1,
		Response: `{"ok":true}`,
	}}
}

func (f *fakeSender) Messages() []notify.Message {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]notify.Message, len(f.msgs))
	copy(out, f.msgs)
	return out
}

func (f *fakeSender) Count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.msgs)
}

// newTestMonitor 创建带临时数据库的 monitor
func newTestMonitor(t *testing.T, parser platform.Parser, sender monitor.Sender) (*monitor.Monitor, *store.Store) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "test.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("打开测试数据库失败: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	factory := func(p platform.Platform) (platform.Parser, error) { return parser, nil }
	m := monitor.New(st, factory, sender)
	m.NotifyTimeout = 5 * time.Second
	return m, st
}

func addRoom(t *testing.T, st *store.Store, roomID string) *store.Room {
	t.Helper()
	r := &store.Room{
		Platform: "bilibili",
		RoomID:   roomID,
		Alias:    "测试房间",
		Enabled:  true,
		State:    store.StateUnknown,
	}
	if err := st.CreateRoom(r); err != nil {
		t.Fatalf("创建房间失败: %v", err)
	}
	return r
}

func liveStatus(title string) platform.Status {
	return platform.Status{
		IsLive:    true,
		LiveLabel: platform.LabelLive,
		Title:     title,
		Anchor:    "测试主播",
		LiveTime:  "2026-11-26 10:00:00",
	}
}

func offlineStatus() platform.Status {
	return platform.Status{IsLive: false, LiveLabel: platform.LabelOffline, Title: "已下播"}
}

// TestNotifyOnlyOnTransition 核心验收点：
// 状态从 unknown → live 后，持续探测到 live 不再重复通知；
// 只有 live → offline 跳变才再通知一次。
func TestNotifyOnlyOnTransition(t *testing.T) {
	parser := &fakeParser{statuses: []platform.Status{
		liveStatus("第一场"), liveStatus("第一场"), liveStatus("第一场"),
	}}
	sender := &fakeSender{}
	m, st := newTestMonitor(t, parser, sender)
	room := addRoom(t, st, "111")

	ctx := context.Background()

	// 第 1 次：unknown → pending(live)，不通知（防抖）
	res, err := m.CheckNow(ctx, room.ID)
	if err != nil {
		t.Fatalf("第 1 次检测失败: %v", err)
	}
	if res.Notified {
		t.Errorf("第 1 次探测不应通知（防抖未满足）")
	}
	if got := sender.Count(); got != 0 {
		t.Errorf("第 1 次探测后通知数应为 0，实际 %d", got)
	}

	// 第 2 次：确认 live，通知一次
	res, err = m.CheckNow(ctx, room.ID)
	if err != nil {
		t.Fatalf("第 2 次检测失败: %v", err)
	}
	if !res.Notified {
		t.Errorf("第 2 次探测应确认为在播并通知")
	}
	if got := sender.Count(); got != 1 {
		t.Errorf("第 2 次探测后通知数应为 1，实际 %d", got)
	}
	msgs := sender.Messages()
	if len(msgs) > 0 && msgs[0].Type != "live" {
		t.Errorf("通知类型应为 live，实际 %s", msgs[0].Type)
	}

	// 第 3~6 次：持续在播，不应再通知
	for i := 3; i <= 6; i++ {
		res, err = m.CheckNow(ctx, room.ID)
		if err != nil {
			t.Fatalf("第 %d 次检测失败: %v", i, err)
		}
		if res.Notified {
			t.Errorf("第 %d 次探测（状态未变）不应通知", i)
		}
	}
	if got := sender.Count(); got != 1 {
		t.Errorf("持续在播时通知总数应保持 1，实际 %d", got)
	}

	// 确认数据库里的状态
	saved, _ := st.GetRoom(room.ID)
	if saved.State != store.StateLive {
		t.Errorf("房间状态应为 live，实际 %s", saved.State)
	}
	if saved.LiveSince == "" {
		t.Errorf("在播时 live_since 应被设置")
	}
}

// TestDebounceIgnoresSingleBlip 平台抖动（只探测到一次新状态）不应触发变更与通知
func TestDebounceIgnoresSingleBlip(t *testing.T) {
	parser := &fakeParser{statuses: []platform.Status{
		liveStatus("开播"), liveStatus("开播"), // 确认在播
		offlineStatus(),  // 抖动：一次未开播
		liveStatus("开播"), // 恢复
		liveStatus("开播"), // 恢复
		liveStatus("开播"),
	}}
	sender := &fakeSender{}
	m, st := newTestMonitor(t, parser, sender)
	room := addRoom(t, st, "222")
	ctx := context.Background()

	// 前两次确认在播
	mustCheck(t, m, room.ID)
	res, _ := m.CheckNow(ctx, room.ID)
	if !res.Notified {
		t.Fatal("第二次应确认在播并通知")
	}
	if sender.Count() != 1 {
		t.Fatalf("应通知 1 次，实际 %d", sender.Count())
	}

	// 抖动一次（offline），不应改变状态
	res, _ = m.CheckNow(ctx, room.ID)
	if res.Notified {
		t.Errorf("单次抖动不应触发通知")
	}
	saved, _ := st.GetRoom(room.ID)
	if saved.State != store.StateLive {
		t.Errorf("单次抖动后状态应仍为 live，实际 %s", saved.State)
	}
	if saved.PendingState != store.StateOffline || saved.PendingCount != 1 {
		t.Errorf("待确认状态应为 offline/1，实际 %s/%d", saved.PendingState, saved.PendingCount)
	}

	// 恢复 live：待确认状态被清空
	mustCheck(t, m, room.ID)
	saved, _ = st.GetRoom(room.ID)
	if saved.State != store.StateLive || saved.PendingState != "" {
		t.Errorf("恢复后状态应为 live 且无待确认，实际 %s/%q", saved.State, saved.PendingState)
	}
	if sender.Count() != 1 {
		t.Errorf("抖动不应产生通知，通知数应仍为 1，实际 %d", sender.Count())
	}
}

// TestOfflineNotifiesOnce 完整生命周期：开播通知一次 → 下播通知一次
func TestOfflineNotifiesOnce(t *testing.T) {
	// 前两次 live 确认开播，之后全部 offline（fakeParser 序列用完后重复最后一项）
	parser := &fakeParser{statuses: []platform.Status{
		liveStatus("开播"), liveStatus("开播"), offlineStatus(),
	}}
	sender := &fakeSender{}
	m, st := newTestMonitor(t, parser, sender)
	room := addRoom(t, st, "333")
	ctx := context.Background()

	// 确认开播
	mustCheck(t, m, room.ID)
	res, _ := m.CheckNow(ctx, room.ID)
	if !res.Notified {
		t.Fatal("应确认开播并通知")
	}

	// 第一次 offline：待确认，不通知
	res, _ = m.CheckNow(ctx, room.ID)
	if res.Notified {
		t.Errorf("首次 offline 不应通知（防抖）")
	}
	// 第二次 offline：确认下播，通知一次
	res, _ = m.CheckNow(ctx, room.ID)
	if !res.Notified {
		t.Errorf("第二次 offline 应确认下播并通知")
	}
	// 后续再检测：不重复通知
	res, _ = m.CheckNow(ctx, room.ID)
	if res.Notified {
		t.Errorf("持续离线不应重复通知")
	}

	msgs := sender.Messages()
	if len(msgs) != 2 {
		t.Fatalf("整个生命周期应只有 2 条通知（开播+下播），实际 %d", len(msgs))
	}
	if msgs[0].Type != "live" {
		t.Errorf("第一条应为开播通知，实际 %s", msgs[0].Type)
	}
	if msgs[1].Type != "offline" {
		t.Errorf("第二条应为下播通知，实际 %s", msgs[1].Type)
	}
	// 下播通知内容应包含直播时长
	if !strings.Contains(msgs[1].Content, "直播时长") {
		t.Errorf("下播通知应包含直播时长字段，实际: %s", msgs[1].Content)
	}
}

// TestUnknownToOfflineSilent 首次探测就是未开播：不通知（避免服务刚启动就轰炸）
func TestUnknownToOfflineSilent(t *testing.T) {
	parser := &fakeParser{statuses: []platform.Status{offlineStatus(), offlineStatus(), offlineStatus()}}
	sender := &fakeSender{}
	m, st := newTestMonitor(t, parser, sender)
	room := addRoom(t, st, "444")
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		res, _ := m.CheckNow(ctx, room.ID)
		if res.Notified {
			t.Errorf("unknown → offline 不应通知")
		}
	}
	if sender.Count() != 0 {
		t.Errorf("unknown → offline 通知数应为 0，实际 %d", sender.Count())
	}
	saved, _ := st.GetRoom(room.ID)
	if saved.State != store.StateOffline {
		t.Errorf("状态应为 offline，实际 %s", saved.State)
	}
}

// TestErrorKeepsState 解析失败不应改变已确认状态（避免误报下播）
func TestErrorKeepsState(t *testing.T) {
	fetchErr := &testError{"模拟网络错误"}
	parser := &fakeParser{
		statuses: []platform.Status{liveStatus("开播"), liveStatus("开播"), liveStatus("开播")},
		errors:   []error{nil, nil, fetchErr, nil},
	}
	sender := &fakeSender{}
	m, st := newTestMonitor(t, parser, sender)
	room := addRoom(t, st, "555")
	ctx := context.Background()

	mustCheck(t, m, room.ID)
	mustCheck(t, m, room.ID) // 确认在播

	// 第 3 次探测报错
	_, err := m.CheckNow(ctx, room.ID)
	if err == nil {
		t.Fatal("应返回错误")
	}
	saved, _ := st.GetRoom(room.ID)
	if saved.State != store.StateLive {
		t.Errorf("探测失败后状态应仍为 live，实际 %s", saved.State)
	}
	if saved.LastError == "" {
		t.Errorf("last_error 应被记录")
	}
	if sender.Count() != 1 {
		t.Errorf("探测失败不应产生通知，通知数应仍为 1，实际 %d", sender.Count())
	}
}

// TestEventLogWritten 通知结果应写入事件表
func TestEventLogWritten(t *testing.T) {
	parser := &fakeParser{statuses: []platform.Status{liveStatus("开播")}}
	sender := &fakeSender{}
	m, st := newTestMonitor(t, parser, sender)
	room := addRoom(t, st, "666")
	_ = context.Background()

	mustCheck(t, m, room.ID)
	mustCheck(t, m, room.ID) // 第二次确认并通知

	events, err := st.ListEvents(10)
	if err != nil {
		t.Fatalf("读取事件失败: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("应有 1 条事件记录，实际 %d", len(events))
	}
	e := events[0]
	if e.Type != "live" || !e.Success {
		t.Errorf("事件应为成功的 live 通知，实际 type=%s success=%v", e.Type, e.Success)
	}
	if e.RoomName != "测试房间" {
		t.Errorf("事件房间名应为别名「测试房间」，实际 %q", e.RoomName)
	}
	if e.Content == "" {
		t.Errorf("事件应保存通知内容")
	}
}

// TestNotifyFailureRecorded 通知发送失败也要落库
func TestNotifyFailureRecorded(t *testing.T) {
	parser := &fakeParser{statuses: []platform.Status{liveStatus("开播")}}
	m, st := newTestMonitor(t, parser, &failingSender{})
	room := addRoom(t, st, "777")
	_ = context.Background()

	mustCheck(t, m, room.ID)
	mustCheck(t, m, room.ID)

	events, _ := st.ListEvents(10)
	if len(events) != 1 {
		t.Fatalf("应有 1 条失败事件，实际 %d", len(events))
	}
	if events[0].Success {
		t.Errorf("事件应标记为失败")
	}
	if events[0].Error == "" {
		t.Errorf("失败事件应记录错误信息")
	}
}

// TestHumanDuration 时长格式化
func TestHumanDuration(t *testing.T) {
	// 通过公开行为间接验证：下播通知里的时长文案
	// 这里单独测 parseLiveTime 的时区处理（北京时间）
	s := liveStatus("x")
	s.LiveTime = "2026-11-26 10:00:00"
	parser := &fakeParser{statuses: []platform.Status{s, s, offlineStatus(), offlineStatus()}}
	sender := &fakeSender{}
	m, st := newTestMonitor(t, parser, sender)
	room := addRoom(t, st, "888")
	_ = context.Background()

	// 固定「现在」为北京时间 12:30，期望时长 2 小时 30 分钟
	m.Now = func() time.Time {
		return time.Date(2026, 11, 26, 12, 30, 0, 0, platformLocation())
	}
	mustCheck(t, m, room.ID)
	mustCheck(t, m, room.ID)
	mustCheck(t, m, room.ID)
	mustCheck(t, m, room.ID)

	msgs := sender.Messages()
	if len(msgs) != 2 {
		t.Fatalf("应有 2 条通知，实际 %d", len(msgs))
	}
	if !strings.Contains(msgs[1].Content, "2小时30分钟") {
		t.Errorf("直播时长应为 2小时30分钟，实际内容: %s", msgs[1].Content)
	}
}

// ---------------- 辅助 ----------------

type testError struct{ msg string }

func (e *testError) Error() string { return e.msg }

type failingSender struct{}

func (f *failingSender) Send(ctx context.Context, msg notify.Message) []notify.Result {
	return []notify.Result{{
		Target: "fake", Channel: "fake", Success: false,
		Error: "模拟发送失败", Attempts: 4, Response: `{"code":1}`,
	}}
}

func mustCheck(t *testing.T, m *monitor.Monitor, id int64) {
	t.Helper()
	if _, err := m.CheckNow(context.Background(), id); err != nil {
		t.Fatalf("CheckNow 失败: %v", err)
	}
}

func platformLocation() *time.Location {
	return time.FixedZone("CST", 8*3600)
}

// TestStatusJSONRoundTrip 确保 Status 的 Raw 字段能正常序列化（前端会展示）
func TestStatusJSONRoundTrip(t *testing.T) {
	st := platform.Status{IsLive: true, LiveLabel: "直播中", Raw: json.RawMessage(`{"a":1}`)}
	b, err := json.Marshal(st)
	if err != nil {
		t.Fatalf("序列化失败: %v", err)
	}
	if !strings.Contains(string(b), `"a":1`) {
		t.Errorf("Raw 未被序列化: %s", b)
	}
}
