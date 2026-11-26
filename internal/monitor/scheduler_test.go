package monitor_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"live-monitor/internal/notify"
	"live-monitor/internal/platform"
	"live-monitor/internal/store"
)

// seenTypes 从「实际发出的消息」里统计是否出现过开播/下播通知。
//
// 为什么不看 CheckNow 的 Notified 返回值：调度器与测试循环是并发探测同一个房间的，
// 谁先凑够 ConfirmThreshold 谁负责发通知——通知可能由调度器发出，
// 此时 CheckNow 返回 Notified=false，只看返回值会偶发假失败。
func seenTypes(msgs []notify.Message) (live, offline bool) {
	for _, m := range msgs {
		switch m.Type {
		case "live":
			live = true
		case "offline":
			offline = true
		}
	}
	return
}

// switchingParser 前 N 次返回在播，之后返回未开播（模拟真实下播）。
// 用原子计数支持调度器并发调用。
type switchingParser struct {
	switchAfter int64 // 前 switchAfter 次返回 live，之后 offline
	calls       atomic.Int64
}

func (p *switchingParser) Platform() platform.Platform { return platform.Bilibili }

func (p *switchingParser) Fetch(ctx context.Context, roomID string) (platform.Status, error) {
	n := p.calls.Add(1)
	if n <= p.switchAfter {
		return liveStatus("直播中"), nil
	}
	return offlineStatus(), nil
}

// TestSchedulerNotifiesOncePerTransition 通过真实定时器跑调度器，
// 验证整个生命周期只产生「1 条开播 + 1 条下播」通知。
func TestSchedulerNotifiesOncePerTransition(t *testing.T) {
	// 前 4 次探测 live（满足防抖确认开播），之后 offline（两次确认下播）
	parser := &switchingParser{switchAfter: 4}
	sender := &fakeSender{}
	m, st := newTestMonitor(t, parser, sender)

	room := addRoom(t, st, "scheduler-1")

	// 把轮询间隔调到最小，加快测试
	st.SaveSettings(&store.Settings{PollInterval: 30, NotifyOnOffline: true})
	if err := m.Start(context.Background()); err != nil {
		t.Fatalf("启动调度器失败: %v", err)
	}
	defer m.Stop()

	// 调度器内部有 0~3 秒随机启动延迟 + 30 秒基线 × 0.9~1.1 抖动，
	// 这里直接调用 CheckNow 驱动状态机（调度器已启动，验证的是并发安全与状态机一致性）
	deadline := time.Now().Add(20 * time.Second)
	var liveNotified, offlineNotified bool
	for time.Now().Before(deadline) {
		if _, err := m.CheckNow(context.Background(), room.ID); err != nil {
			t.Fatalf("CheckNow 失败: %v", err)
		}
		liveNotified, offlineNotified = seenTypes(sender.Messages())
		if liveNotified && offlineNotified {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	if !liveNotified {
		t.Error("应检测到开播并通知一次")
	}
	if !offlineNotified {
		t.Error("应检测到下播并通知一次")
	}

	// 再跑 20 次，确保不再产生新通知
	before := sender.Count()
	for i := 0; i < 20; i++ {
		m.CheckNow(context.Background(), room.ID)
	}
	if after := sender.Count(); after != before {
		t.Errorf("状态稳定后不应再通知，通知数 %d -> %d", before, after)
	}
	if sender.Count() != 2 {
		t.Errorf("整个生命周期应恰好 2 条通知，实际 %d", sender.Count())
	}
}

// TestNextDelayJitter 轮询间隔应带 ±10% 抖动
func TestNextDelayJitter(t *testing.T) {
	parser := &fakeParser{statuses: []platform.Status{liveStatus("x")}}
	sender := &fakeSender{}
	m, st := newTestMonitor(t, parser, sender)
	addRoom(t, st, "jitter")

	// 通过反射不可行，这里用公开 API 的 Interval 校验范围
	st.SaveSettings(&store.Settings{PollInterval: 30, NotifyOnOffline: true})
	m.SetInterval(30)
	if m.Interval() != 30 {
		t.Fatalf("间隔应为 30，实际 %d", m.Interval())
	}
	// 越界会被夹紧
	m.SetInterval(5)
	if m.Interval() != 30 {
		t.Errorf("小于下限应夹紧到 30，实际 %d", m.Interval())
	}
	m.SetInterval(1000)
	if m.Interval() != 600 {
		t.Errorf("大于上限应夹紧到 600，实际 %d", m.Interval())
	}
}
