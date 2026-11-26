package clawbot

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	weixin "github.com/daemon365/weixin-clawbot"

	"live-monitor/internal/store"
)

// mockILink 模拟 iLink 的二维码与登录状态接口
type mockILink struct {
	status    atomic.Value // 当前 get_qrcode_status 返回的 status
	qrFetches atomic.Int32
}

func newMockILink(initialStatus string) *mockILink {
	m := &mockILink{}
	m.status.Store(initialStatus)
	return m
}

func (m *mockILink) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ilink/bot/get_bot_qrcode":
			m.qrFetches.Add(1)
			json.NewEncoder(w).Encode(map[string]string{
				"qrcode":             "qr-key-1",
				"qrcode_img_content": "https://liteapp.weixin.qq.com/q/test?qrcode=abc&bot_type=3",
			})
		case "/ilink/bot/get_qrcode_status":
			status := m.status.Load().(string)
			resp := map[string]string{"status": status}
			if status == "confirmed" {
				resp["bot_token"] = "test-bot-token"
				resp["ilink_bot_id"] = "bot@im.bot"
				resp["ilink_user_id"] = "owner@im.wechat"
				resp["baseurl"] = "https://ilinkai.weixin.qq.com"
			}
			json.NewEncoder(w).Encode(resp)
		case "/ilink/bot/getupdates":
			// 长轮询：直接返回空，让 Monitor 循环空转（测试里会被 cancel）
			json.NewEncoder(w).Encode(map[string]any{
				"ret": 0, "msgs": []any{}, "get_updates_buf": "buf-1",
			})
		default:
			http.NotFound(w, r)
		}
	})
}

func newTestManager(t *testing.T, baseURL string) (*Manager, *store.Store) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "claw.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("打开数据库失败: %v", err)
	}
	t.Cleanup(func() { st.Close() })

	m := NewManager(st, dbPath)
	m.NewClient = func() *weixin.Client {
		return weixin.NewClient(weixin.Options{BaseURL: baseURL})
	}
	return m, st
}

// TestLoginFlowConfirmed 完整走一遍：start → 后台推进 → confirmed → 落库
func TestLoginFlowConfirmed(t *testing.T) {
	mock := newMockILink("confirmed")
	srv := httptest.NewServer(mock.handler())
	defer srv.Close()

	m, st := newTestManager(t, srv.URL)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx)
	defer m.StopMonitor()

	ls, err := m.StartLogin(context.Background())
	if err != nil {
		t.Fatalf("开始登录失败: %v", err)
	}
	if ls.QRPNGBase64 == "" {
		t.Fatal("应返回二维码 PNG")
	}
	if mock.qrFetches.Load() != 1 {
		t.Errorf("应拉取 1 次二维码，实际 %d", mock.qrFetches.Load())
	}

	// 等后台 advance 完成
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		status, accountID, _ := ls.Snapshot()
		if status == StatusConfirmed {
			if accountID != "bot@im.bot" {
				t.Errorf("account_id 不正确: %q", accountID)
			}
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if status, _, _ := ls.Snapshot(); status != StatusConfirmed {
		t.Fatalf("登录应完成，实际状态 %q", status)
	}

	// 账号应写进数据库
	acc, err := st.GetClawbotAccount()
	if err != nil {
		t.Fatalf("读取账号失败: %v", err)
	}
	if acc.AccountID != "bot@im.bot" || acc.BotToken != "test-bot-token" {
		t.Errorf("账号保存不正确: %+v", acc)
	}
	if acc.BaseURL != "https://ilinkai.weixin.qq.com" {
		t.Errorf("base_url 不正确: %q", acc.BaseURL)
	}
}

// TestLoginFlowWaitingThenConfirmed 先 waiting 再 confirmed，状态应逐步推进
func TestLoginFlowWaitingThenConfirmed(t *testing.T) {
	mock := newMockILink("wait")
	srv := httptest.NewServer(mock.handler())
	defer srv.Close()

	m, st := newTestManager(t, srv.URL)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx)
	defer m.StopMonitor()

	ls, err := m.StartLogin(context.Background())
	if err != nil {
		t.Fatalf("开始登录失败: %v", err)
	}

	// 一开始应是 waiting（没人扫码）
	time.Sleep(300 * time.Millisecond)
	if status, _, _ := ls.Snapshot(); status != StatusWaiting {
		t.Errorf("未扫码时应为 waiting，实际 %q", status)
	}

	// 模拟扫码完成
	mock.status.Store("confirmed")
	deadline := time.Now().Add(12 * time.Second)
	for time.Now().Before(deadline) {
		if status, _, _ := ls.Snapshot(); status == StatusConfirmed {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if status, _, _ := ls.Snapshot(); status != StatusConfirmed {
		t.Fatalf("最终应为 confirmed，实际 %q", status)
	}
	if _, err := st.GetClawbotAccount(); err != nil {
		t.Errorf("账号应已保存: %v", err)
	}
}

// TestPollUnknownSession 会话不存在时 Poll 返回 false
func TestPollUnknownSession(t *testing.T) {
	m, _ := newTestManager(t, "http://127.0.0.1:1")
	if _, ok := m.Poll("does-not-exist"); ok {
		t.Error("未知会话应返回 false")
	}
}
