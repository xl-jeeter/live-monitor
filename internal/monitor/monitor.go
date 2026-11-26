// Package monitor 实现房间轮询调度、状态机（防抖）与通知触发。
//
// 核心规则：
//   - 每个房间一个独立 timer，间隔 = 设置值 × (1 ± 10% 随机抖动)
//   - 只有「确认」的状态跳变才通知，同一状态不重复通知
//   - 状态需要连续 ConfirmThreshold(默认 2) 次探测一致才确认，避免平台抖动导致反复推送
//   - 解析失败不算状态跳变：只记录 last_error，UI 显示「检测异常」，避免误报下播
package monitor

import (
	"context"
	"fmt"
	"log"
	"math/rand"
	"strings"
	"sync"
	"time"

	"live-monitor/internal/notify"
	"live-monitor/internal/platform"
	"live-monitor/internal/store"
)

// ConfirmThreshold 连续多少次探测到同一新状态才确认变更
const ConfirmThreshold = 2

// MinInterval / MaxInterval 轮询间隔允许范围（秒）
const (
	MinInterval = 30
	MaxInterval = 600
)

// DefaultInterval 默认轮询间隔（秒）
const DefaultInterval = 60

// ParserFactory 按平台创建解析器
type ParserFactory func(p platform.Platform) (platform.Parser, error)

// Sender 通知发送抽象，便于测试注入假实现
type Sender interface {
	Send(ctx context.Context, msg notify.Message) []notify.Result
}

// Broadcaster SSE 广播接口（由 web 层实现）
type Broadcaster interface {
	Broadcast(event string, data any)
}

// Monitor 调度器
type Monitor struct {
	store   *store.Store
	factory ParserFactory
	sender  Sender

	// 可注入，便于测试
	Now  func() time.Time
	Rand *rand.Rand // 受 mu 保护
	// NotifyTimeout 单次通知发送的总超时
	NotifyTimeout time.Duration

	mu       sync.Mutex
	interval int
	workers  map[int64]context.CancelFunc
	// roomLocks 保证同一房间的定时探测与手动检测不会并发执行
	roomLocks map[int64]*sync.Mutex
	bcast     Broadcaster
	rndMu     sync.Mutex
	rootCtx   context.Context
	rootStop  context.CancelFunc
	running   bool
}

// New 创建调度器
func New(st *store.Store, factory ParserFactory, sender Sender) *Monitor {
	return &Monitor{
		store:         st,
		factory:       factory,
		sender:        sender,
		Now:           time.Now,
		Rand:          rand.New(rand.NewSource(time.Now().UnixNano())),
		NotifyTimeout: 60 * time.Second,
		interval:      DefaultInterval,
		workers:       map[int64]context.CancelFunc{},
		roomLocks:     map[int64]*sync.Mutex{},
	}
}

// SetBroadcaster 设置 SSE 广播器
func (m *Monitor) SetBroadcaster(b Broadcaster) {
	m.mu.Lock()
	m.bcast = b
	m.mu.Unlock()
}

// Interval 当前轮询间隔（秒）
func (m *Monitor) Interval() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.interval
}

// SetInterval 修改轮询间隔并重启所有 worker（下一轮生效）
func (m *Monitor) SetInterval(sec int) {
	if sec < MinInterval {
		sec = MinInterval
	}
	if sec > MaxInterval {
		sec = MaxInterval
	}
	m.mu.Lock()
	m.interval = sec
	running := m.running
	m.mu.Unlock()
	if running {
		m.Restart()
	}
}

// Start 启动调度：为每个启用的房间启动一个独立 worker
func (m *Monitor) Start(ctx context.Context) error {
	m.mu.Lock()
	if m.running {
		m.mu.Unlock()
		return nil
	}
	m.rootCtx, m.rootStop = context.WithCancel(ctx)
	m.running = true
	m.mu.Unlock()

	// 从设置里读取轮询间隔
	if st, err := m.store.GetSettings(); err == nil {
		sec := st.PollInterval
		if sec < MinInterval {
			sec = MinInterval
		}
		if sec > MaxInterval {
			sec = MaxInterval
		}
		m.mu.Lock()
		m.interval = sec
		m.mu.Unlock()
	}

	return m.Restart()
}

// Stop 停止所有 worker
func (m *Monitor) Stop() {
	m.mu.Lock()
	if m.rootStop != nil {
		m.rootStop()
	}
	m.rootStop = nil
	m.running = false
	cancels := m.workers
	m.workers = map[int64]context.CancelFunc{}
	m.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

// Restart 按数据库当前房间重建所有 worker
func (m *Monitor) Restart() error {
	rooms, err := m.store.ListRooms()
	if err != nil {
		return err
	}

	m.mu.Lock()
	ctx := m.rootCtx
	if ctx == nil {
		m.mu.Unlock()
		return nil
	}
	old := m.workers
	m.workers = map[int64]context.CancelFunc{}
	m.mu.Unlock()

	for _, cancel := range old {
		cancel()
	}

	for _, r := range rooms {
		if r.Enabled {
			m.startWorker(ctx, r.ID)
		}
	}
	return nil
}

// SyncRoom 房间新增/修改/删除后调用：只影响该房间的 worker
func (m *Monitor) SyncRoom(roomID int64) {
	m.mu.Lock()
	ctx := m.rootCtx
	running := m.running
	if cancel, ok := m.workers[roomID]; ok {
		cancel()
		delete(m.workers, roomID)
	}
	m.mu.Unlock()

	if !running || ctx == nil {
		return
	}
	room, err := m.store.GetRoom(roomID)
	if err != nil || !room.Enabled {
		return
	}
	m.startWorker(ctx, roomID)
}

func (m *Monitor) startWorker(parent context.Context, roomID int64) {
	ctx, cancel := context.WithCancel(parent)

	m.mu.Lock()
	m.workers[roomID] = cancel
	m.mu.Unlock()

	go m.runWorker(ctx, roomID)
}

// runWorker 房间独立调度循环
func (m *Monitor) runWorker(ctx context.Context, roomID int64) {
	// 启动时随机延迟 0~3 秒，避免服务重启瞬间所有房间同时打平台
	initial := time.Duration(m.randFloat() * 3000 * float64(time.Millisecond))
	select {
	case <-ctx.Done():
		return
	case <-time.After(initial):
	}

	for {
		room, err := m.store.GetRoom(roomID)
		if err != nil {
			return // 房间已删除
		}
		if !room.Enabled {
			return // 被禁用，等待 SyncRoom 重启
		}

		m.probeAndApply(ctx, room)

		select {
		case <-ctx.Done():
			return
		case <-time.After(m.nextDelay()):
		}
	}
}

// nextDelay 计算下次轮询间隔：基础间隔 ±10% 抖动
func (m *Monitor) nextDelay() time.Duration {
	base := float64(m.Interval())
	jitter := 1 + (m.randFloat()*0.2 - 0.1) // 0.9 ~ 1.1
	return time.Duration(base * jitter * float64(time.Second))
}

func (m *Monitor) randFloat() float64 {
	m.rndMu.Lock()
	defer m.rndMu.Unlock()
	return m.Rand.Float64()
}

// roomLock 获取房间级别的互斥锁
func (m *Monitor) roomLock(id int64) *sync.Mutex {
	m.mu.Lock()
	l, ok := m.roomLocks[id]
	if !ok {
		l = &sync.Mutex{}
		m.roomLocks[id] = l
	}
	m.mu.Unlock()
	return l
}

// ProbeResult 一次手动检测的返回
type ProbeResult struct {
	Status platform.Status `json:"status"`
	Room   *store.Room     `json:"room"`
	// Notified 本次是否触发了通知
	Notified bool `json:"notified"`
}

// CheckNow 立即检测一次（API 用）。会走完整的状态机与通知逻辑。
func (m *Monitor) CheckNow(ctx context.Context, roomID int64) (*ProbeResult, error) {
	return m.checkNow(ctx, roomID, false)
}

// CheckNowImmediate 立即检测并跳过防抖直接确认状态。
//
// 仅用于「用户刚添加房间 / 在设置页主动点检测」这类明确期望看到结果的场景：
// 否则新房间要等两轮探测才会离开 unknown，体验很差。
// 仍然遵守「状态未变不通知」规则。
func (m *Monitor) CheckNowImmediate(ctx context.Context, roomID int64) (*ProbeResult, error) {
	return m.checkNow(ctx, roomID, true)
}

func (m *Monitor) checkNow(ctx context.Context, roomID int64, skipDebounce bool) (*ProbeResult, error) {
	room, err := m.store.GetRoom(roomID)
	if err != nil {
		return nil, err
	}

	l := m.roomLock(roomID)
	l.Lock()
	defer l.Unlock()

	// 拿锁后重新读取，避免用调用方拿到的旧快照覆盖掉定时探测刚写入的状态
	if latest, err := m.store.GetRoom(roomID); err == nil {
		room = latest
	}

	st, err := m.fetch(ctx, room)
	if err != nil {
		// 解析失败：记录错误，但状态保持不变（避免误报下播）
		room.LastError = err.Error()
		room.LastChecked = m.nowStr()
		_ = m.store.UpdateRoom(room)
		m.broadcastRoom(room)
		return nil, err
	}

	notified := m.apply(room, st, skipDebounce)
	return &ProbeResult{Status: st, Room: room, Notified: notified}, nil
}

// probeAndApply 定时探测（内部使用）
func (m *Monitor) probeAndApply(ctx context.Context, room *store.Room) {
	if ctx.Err() != nil {
		return
	}
	l := m.roomLock(room.ID)
	l.Lock()
	defer l.Unlock()

	// 拿锁后再读一次，避免用过期数据覆盖手动检测的结果
	latest, err := m.store.GetRoom(room.ID)
	if err != nil {
		return
	}
	room = latest

	fetchCtx, cancel := context.WithTimeout(ctx, 40*time.Second)
	st, err := m.fetch(fetchCtx, room)
	cancel()

	if err != nil {
		room.LastError = err.Error()
		room.LastChecked = m.nowStr()
		_ = m.store.UpdateRoom(room)
		log.Printf("[monitor] 房间 #%d(%s/%s) 检测失败: %v", room.ID, room.Platform, room.RoomID, err)
		m.broadcastRoom(room)
		return
	}

	m.applyLocked(room, st)
}

// fetch 调用平台解析器
func (m *Monitor) fetch(ctx context.Context, room *store.Room) (platform.Status, error) {
	p, err := platform.ParsePlatform(room.Platform)
	if err != nil {
		return platform.Status{}, err
	}
	parser, err := m.factory(p)
	if err != nil {
		return platform.Status{}, err
	}
	return parser.Fetch(ctx, room.RoomID)
}

// applyLocked 应用一次探测结果到状态机。调用方必须持有房间锁。
// 返回是否触发了通知。
func (m *Monitor) applyLocked(room *store.Room, st platform.Status) bool {
	return m.apply(room, st, false)
}

func (m *Monitor) apply(room *store.Room, st platform.Status, skipDebounce bool) bool {
	now := m.Now()
	room.LastChecked = now.Format(time.RFC3339)
	room.LastError = ""
	room.LiveLabel = st.LiveLabel

	// 标题/主播为空时保留上一次的值（平台偶尔返回空字段）
	if st.Title != "" {
		room.Title = st.Title
	}
	if st.Anchor != "" {
		room.Anchor = st.Anchor
	}
	room.Online = st.Online

	newState := store.StateOffline
	if st.IsLive {
		newState = store.StateLive
	}
	prevState := room.State
	if prevState == "" {
		prevState = store.StateUnknown
	}

	var notifyType string // live / offline / ""
	// offlineSince 下播通知需要本场开播时间计算时长；
	// 下面会清空 room.LiveSince，所以先保存下来。
	var offlineSince string

	if newState == prevState {
		// 状态未变：清空待确认状态
		room.PendingState = ""
		room.PendingCount = 0
	} else if skipDebounce {
		// 跳过防抖：直接确认
		notifyType, offlineSince = m.confirm(room, st, newState, prevState, now)
	} else {
		// 与待确认状态不同 -> 重新计数；相同 -> 累加
		if room.PendingState != newState {
			room.PendingState = newState
			room.PendingCount = 1
		} else {
			room.PendingCount++
		}

		if room.PendingCount >= ConfirmThreshold {
			// 确认状态跳变
			notifyType, offlineSince = m.confirm(room, st, newState, prevState, now)
		}
	}

	// 在播时持续刷新开播时间（部分平台开播时间可能稍后才有）
	if room.State == store.StateLive && st.LiveTime != "" {
		if t := parseLiveTime(st.LiveTime); t != nil {
			room.LiveTime = st.LiveTime
			room.LiveSince = t.Format(time.RFC3339)
		}
	}

	if err := m.store.UpdateRoom(room); err != nil {
		log.Printf("[monitor] 保存房间 #%d 状态失败: %v", room.ID, err)
	}

	notified := false
	if notifyType != "" {
		notified = m.sendNotification(room, notifyType, offlineSince)
	}

	m.broadcastRoom(room)
	if notifyType != "" {
		m.broadcast("event", map[string]any{
			"room_id":  room.ID,
			"type":     notifyType,
			"notified": notified,
		})
	}
	return notified
}

// confirm 把房间状态确认为 newState，并返回需要发送的通知类型。
//
// 防抖确认与「跳过防抖」两条路径共用，保证语义一致：
//   - live：始终通知（含 unknown → live 的首次发现）
//   - offline：只有 live → offline 才通知；unknown → offline 静默
//
// 返回值：通知类型（live/offline/空）、本场开播时间（下播通知计算时长用）
func (m *Monitor) confirm(room *store.Room, st platform.Status,
	newState, prevState string, now time.Time) (notifyType string, offlineSince string) {

	room.State = newState
	room.PendingState = ""
	room.PendingCount = 0
	room.ChangedAt = now.Format(time.RFC3339)

	switch newState {
	case store.StateLive:
		// 优先用平台给的开播时间，拿不到就用当前时间
		if t := parseLiveTime(st.LiveTime); t != nil {
			room.LiveSince = t.Format(time.RFC3339)
		} else {
			room.LiveSince = now.Format(time.RFC3339)
		}
		room.LiveTime = st.LiveTime
		notifyType = "live"
	case store.StateOffline:
		if prevState == store.StateLive {
			// 先保存本场开播时间，下面会被清空
			offlineSince = room.LiveSince
			notifyType = "offline"
		}
		room.LiveSince = ""
	}
	return notifyType, offlineSince
}

// sendNotification 构造并发送通知，每个目标的结果写一条事件记录
func (m *Monitor) sendNotification(room *store.Room, notifyType string, liveSince string) bool {
	msg := m.buildMessage(room, notifyType, liveSince)

	if m.sender == nil {
		return false
	}

	ctx, cancel := context.WithTimeout(context.Background(), m.NotifyTimeout)
	defer cancel()

	results := m.sender.Send(ctx, msg)
	if len(results) == 0 {
		return false
	}
	anySuccess := false
	for _, r := range results {
		if r.Success {
			anySuccess = true
		}
		ev := &store.Event{
			RoomID:   room.ID,
			RoomName: room.DisplayName(),
			Platform: room.Platform,
			Type:     notifyType,
			Channel:  r.Channel,
			Target:   r.Target,
			Success:  r.Success,
			Error:    r.Error,
			Content:  notify.BuildMarkdown(msg),
			Response: r.Response,
			Attempts: r.Attempts,
		}
		if err := m.store.AddEvent(ev); err != nil {
			log.Printf("[monitor] 写通知记录失败: %v", err)
		}
	}
	return anySuccess
}

// buildMessage 构造通知内容
func (m *Monitor) buildMessage(room *store.Room, notifyType string, liveSinceOverride string) notify.Message {
	p, _ := platform.ParsePlatform(room.Platform)
	platformCN := p.DisplayName()
	link := p.RoomURL(room.RoomID)
	name := room.DisplayName()

	if notifyType == "live" {
		liveAt := m.Now()
		if t := parseLiveTime(room.LiveTime); t != nil {
			liveAt = *t
		} else if t, err := time.Parse(time.RFC3339, room.LiveSince); err == nil {
			liveAt = t
		}
		liveTime := liveAt.Format("2006-01-02 15:04:05")

		var b strings.Builder
		b.WriteString("**直播间**：" + name + "\n\n")
		if room.Title != "" {
			b.WriteString("**标题**：" + room.Title + "\n\n")
		}
		if room.Anchor != "" {
			b.WriteString("**主播**：" + room.Anchor + "\n\n")
		}
		b.WriteString("**开播时间**：" + liveTime)
		return notify.Message{
			Title:    "🔴 " + platformCN + " 开播提醒",
			Content:  b.String(),
			Type:     "live",
			RoomID:   room.ID,
			RoomName: name,
			Platform: room.Platform,
			Link:     link,
			// 微信纯文本模板用的结构化字段
			PlatformCN: platformCN,
			Anchor:     room.Anchor,
			RoomTitle:  room.Title,
			TimeText:   liveAt.Format("01-02 15:04"),
		}
	}

	// 下播：优先使用调用方传入的本场开播时间（此时 room.LiveSince 已被清空）
	var b strings.Builder
	duration := "未知"
	since := liveSinceOverride
	if since == "" {
		since = room.LiveSince
	}
	if since != "" {
		if t, err := time.Parse(time.RFC3339, since); err == nil {
			end := m.Now()
			// 结束时间优先用状态变更时间，避免因探测延迟算多
			if room.ChangedAt != "" {
				if ct, err := time.Parse(time.RFC3339, room.ChangedAt); err == nil {
					end = ct
				}
			}
			duration = humanDuration(end.Sub(t))
		}
	}
	b.WriteString("**直播间**：" + name + "\n\n")
	if room.Anchor != "" {
		b.WriteString("**主播**：" + room.Anchor + "\n\n")
	}
	b.WriteString("**直播时长**：" + duration)
	return notify.Message{
		Title:    "⚫ " + platformCN + " 已下播",
		Content:  b.String(),
		Type:     "offline",
		RoomID:   room.ID,
		RoomName: name,
		Platform: room.Platform,
		Link:     link,
		// 微信纯文本模板用的结构化字段
		PlatformCN:   platformCN,
		Anchor:       room.Anchor,
		RoomTitle:    room.Title,
		DurationText: duration,
	}
}

// TestMessage 供设置页「发送测试通知」使用
func TestMessage() notify.Message {
	return notify.Message{
		Title:   "🔔 测试通知",
		Content: "这条消息来自直播监控的「发送测试通知」按钮。\n\n如果你收到了它，说明通知渠道配置正确。",
		Type:    "test",
	}
}

func (m *Monitor) broadcastRoom(room *store.Room) {
	m.broadcast("room", room)
}

func (m *Monitor) broadcast(event string, data any) {
	m.mu.Lock()
	b := m.bcast
	m.mu.Unlock()
	if b != nil {
		b.Broadcast(event, data)
	}
}

func (m *Monitor) nowStr() string {
	return m.Now().Format(time.RFC3339)
}

// parseLiveTime 解析平台给的开播时间字符串。
// 支持 "2006-01-02 15:04:05"（按北京时间解释）与 RFC3339。
func parseLiveTime(s string) *time.Time {
	if s == "" {
		return nil
	}
	// RFC3339
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return &t
	}
	// 平台本地时间按北京时间解释，避免容器 UTC 时区造成 8 小时偏差
	loc := time.FixedZone("CST", 8*3600)
	if t, err := time.ParseInLocation("2006-01-02 15:04:05", s, loc); err == nil {
		if t.Year() < 2000 {
			return nil
		}
		return &t
	}
	return nil
}

// humanDuration 把时长格式化成「1小时23分钟」「45分钟」「12秒」
func humanDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	d = d.Round(time.Second)
	h := int(d.Hours())
	m := int(d.Minutes()) % 60
	s := int(d.Seconds()) % 60
	switch {
	case h > 0:
		return fmt.Sprintf("%d小时%d分钟", h, m)
	case m > 0:
		return fmt.Sprintf("%d分钟", m)
	default:
		return fmt.Sprintf("%d秒", s)
	}
}
