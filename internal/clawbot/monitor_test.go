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

	"live-monitor/internal/store"
)

// TestMonitorCapturesContextToken 长轮询收到用户消息后，联系人表应记录
// user_id / 昵称 / 文本摘要 / context_token。
func TestMonitorCapturesContextToken(t *testing.T) {
	var delivered atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ilink/bot/getupdates" {
			http.NotFound(w, r)
			return
		}
		// 只投递一次消息，之后返回空（避免刷屏）
		if delivered.CompareAndSwap(false, true) {
			json.NewEncoder(w).Encode(map[string]any{
				"ret": 0,
				"msgs": []map[string]any{{
					"message_id":     1001,
					"from_user_id":   "u1@im.wechat",
					"to_user_id":     "bot@im.bot",
					"message_type":   1, // 用户消息
					"create_time_ms": time.Now().UnixMilli(),
					"context_token":  "ctx-from-user",
					"item_list": []map[string]any{{
						"type":      1,
						"text_item": map[string]string{"text": "你好 Bot"},
					}},
				}},
				"get_updates_buf": "buf-1",
			})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"ret": 0, "msgs": []any{}, "get_updates_buf": "buf-1",
		})
	}))
	defer srv.Close()

	dbPath := filepath.Join(t.TempDir(), "mon.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("打开数据库失败: %v", err)
	}
	defer st.Close()

	m := NewManager(st, dbPath)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 直接启动监听（不经过扫码）
	m.rootCtx = ctx
	m.startMonitor(&store.ClawbotAccount{
		AccountID: "bot@im.bot",
		BotToken:  "tok",
		BaseURL:   srv.URL,
	})
	defer m.StopMonitor()

	// 等联系人被写入
	deadline := time.Now().Add(10 * time.Second)
	var contact *store.ClawbotContact
	for time.Now().Before(deadline) {
		c, err := st.GetClawbotContact("u1@im.wechat")
		if err == nil {
			contact = c
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if contact == nil {
		t.Fatal("长轮询收到消息后应写入联系人表")
	}
	if contact.ContextToken != "ctx-from-user" {
		t.Errorf("context_token 应被保存: %q", contact.ContextToken)
	}
	if contact.LastText != "你好 Bot" {
		t.Errorf("文本摘要不正确: %q", contact.LastText)
	}
	if contact.LastAt == "" {
		t.Error("last_at 应被设置")
	}
}

// TestMonitorIgnoresBotMessages Bot 自己发的消息不应被当成联系人
func TestMonitorIgnoresBotMessages(t *testing.T) {
	var delivered atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if delivered.CompareAndSwap(false, true) {
			json.NewEncoder(w).Encode(map[string]any{
				"ret": 0,
				"msgs": []map[string]any{{
					"from_user_id":  "bot@im.bot",
					"to_user_id":    "u1@im.wechat",
					"message_type":  2, // Bot 消息
					"context_token": "ctx-bot",
					"item_list":     []map[string]any{{"type": 1, "text_item": map[string]string{"text": "bot says"}}},
				}},
				"get_updates_buf": "buf-1",
			})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"ret": 0, "msgs": []any{}, "get_updates_buf": "buf-1"})
	}))
	defer srv.Close()

	dbPath := filepath.Join(t.TempDir(), "mon2.db")
	st, _ := store.Open(dbPath)
	defer st.Close()

	m := NewManager(st, dbPath)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.rootCtx = ctx
	m.startMonitor(&store.ClawbotAccount{AccountID: "bot@im.bot", BotToken: "tok", BaseURL: srv.URL})
	defer m.StopMonitor()

	time.Sleep(1500 * time.Millisecond)
	contacts, _ := st.ListClawbotContacts(10)
	if len(contacts) != 0 {
		t.Errorf("Bot 自己的消息不应记为联系人，实际 %+v", contacts)
	}
}
