package notify

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fastRetry 低延迟重试配置
func fastRetry() *RetrySender {
	return &RetrySender{
		Config: RetryConfig{MaxAttempts: 4, BaseDelay: time.Millisecond},
		Sleep:  func(ctx context.Context, d time.Duration) error { return nil },
	}
}

func TestRetrySucceedsAfterFailures(t *testing.T) {
	var calls int
	rs := fastRetry()
	ok, err, attempts, _ := rs.Do(context.Background(), func() (string, error) {
		calls++
		if calls < 3 {
			return "fail", errors.New("临时错误")
		}
		return "ok", nil
	})
	if !ok || err != nil {
		t.Fatalf("第 3 次应成功: ok=%v err=%v", ok, err)
	}
	if attempts != 3 {
		t.Errorf("尝试次数应为 3，实际 %d", attempts)
	}
}

// TestRetryMaxThreeRetries 失败后重试 3 次（总计 4 次尝试）
func TestRetryMaxThreeRetries(t *testing.T) {
	var calls int
	rs := fastRetry()
	ok, err, attempts, _ := rs.Do(context.Background(), func() (string, error) {
		calls++
		return "fail", errors.New("一直失败")
	})
	if ok {
		t.Fatal("应最终失败")
	}
	if err == nil {
		t.Fatal("应返回错误")
	}
	if calls != 4 || attempts != 4 {
		t.Errorf("应尝试 4 次（首次 + 重试 3 次），实际 calls=%d attempts=%d", calls, attempts)
	}
}

// TestRetryPermanentNotRetried 不可重试的错误应立即停止
func TestRetryPermanentNotRetried(t *testing.T) {
	var calls int
	rs := fastRetry()
	ok, err, attempts, _ := rs.Do(context.Background(), func() (string, error) {
		calls++
		return "", Permanent(errors.New("凭据错误"))
	})
	if ok || err == nil {
		t.Fatal("应失败")
	}
	if calls != 1 || attempts != 1 {
		t.Errorf("不可重试错误应只尝试 1 次，实际 %d", calls)
	}
}

// TestRetryStopsOnContextCancel ctx 取消后停止重试
func TestRetryStopsOnContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	rs := &RetrySender{
		Config: RetryConfig{MaxAttempts: 4, BaseDelay: time.Hour},
		Sleep: func(ctx context.Context, d time.Duration) error {
			cancel()
			return ctx.Err()
		},
	}
	var calls int
	ok, err, _, _ := rs.Do(ctx, func() (string, error) {
		calls++
		return "", errors.New("失败")
	})
	if ok || err == nil {
		t.Fatal("应失败")
	}
	if calls != 1 {
		t.Errorf("ctx 取消后不应继续重试，实际尝试 %d 次", calls)
	}
}

// ---------------- QQ Notifier ----------------

// mockQQServer 模拟 QQ OpenAPI
type mockQQServer struct {
	tokenCalls   atomic.Int32
	sendCalls    atomic.Int32
	failFirstN   int32 // 前 N 次发送返回 500
	tokenResp    string
	sendResps    []string // 依次返回，用完后重复最后一项
	receivedAuth []string
	receivedBody []map[string]any
}

func (m *mockQQServer) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/app/getAppAccessToken"):
			m.tokenCalls.Add(1)
			if m.tokenResp != "" {
				w.Write([]byte(m.tokenResp))
				return
			}
			json.NewEncoder(w).Encode(map[string]any{
				"access_token": "test-token",
				"expires_in":   "7200",
			})
		case strings.Contains(r.URL.Path, "/messages"):
			n := m.sendCalls.Add(1)
			m.receivedAuth = append(m.receivedAuth, r.Header.Get("Authorization"))
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			m.receivedBody = append(m.receivedBody, body)

			if m.failFirstN > 0 && n <= m.failFirstN {
				w.WriteHeader(http.StatusInternalServerError)
				w.Write([]byte(`{"message":"internal error"}`))
				return
			}
			idx := int(n) - 1 - int(m.failFirstN)
			resp := `{"id":"msg-1","timestamp":"1700000000"}`
			if len(m.sendResps) > 0 {
				if idx >= len(m.sendResps) {
					idx = len(m.sendResps) - 1
				}
				if idx >= 0 {
					resp = m.sendResps[idx]
				}
			}
			w.Write([]byte(resp))
		default:
			http.NotFound(w, r)
		}
	})
}

func TestQQNotifierSendSuccess(t *testing.T) {
	mock := &mockQQServer{}
	srv := httptest.NewServer(mock.handler())
	defer srv.Close()

	n := NewQQNotifier(QQConfig{
		AppID: "app", AppSecret: "secret", APIBase: srv.URL,
		Targets: []QQTarget{{Type: "user", OpenID: "user-1"}},
	}, srv.Client())
	n.retry = fastRetry()

	results := n.Send(context.Background(), Message{
		Title: "🔴 B站 开播提醒", Content: "**主播**：老王", Type: "live",
		Link: "https://live.bilibili.com/1",
	})
	if len(results) != 1 {
		t.Fatalf("应有 1 个结果，实际 %d", len(results))
	}
	if !results[0].Success {
		t.Fatalf("发送应成功: %s", results[0].Error)
	}
	if mock.tokenCalls.Load() != 1 {
		t.Errorf("应取 1 次 token，实际 %d", mock.tokenCalls.Load())
	}
	if len(mock.receivedAuth) == 0 || mock.receivedAuth[0] != "QQBot test-token" {
		t.Errorf("Authorization 头错误: %v", mock.receivedAuth)
	}

	body := mock.receivedBody[0]
	// msg_type = 2 表示 markdown
	if v, ok := body["msg_type"].(float64); !ok || v != 2 {
		t.Errorf("msg_type 应为 2，实际 %v", body["msg_type"])
	}
	md, _ := body["markdown"].(map[string]any)
	content, _ := md["content"].(string)
	if !strings.Contains(content, "开播提醒") || !strings.Contains(content, "老王") {
		t.Errorf("markdown 内容不正确: %s", content)
	}
	if !strings.Contains(content, "https://live.bilibili.com/1") {
		t.Errorf("markdown 应包含直播直链: %s", content)
	}
	// 主动消息不应带 msg_id
	if _, has := body["msg_id"]; has {
		t.Errorf("主动消息不应带 msg_id")
	}
	if _, has := body["msg_seq"]; !has {
		t.Errorf("应带 msg_seq")
	}
}

// TestQQNotifierCachesToken token 应缓存，多次发送只取一次
func TestQQNotifierCachesToken(t *testing.T) {
	mock := &mockQQServer{}
	srv := httptest.NewServer(mock.handler())
	defer srv.Close()

	n := NewQQNotifier(QQConfig{
		AppID: "app", AppSecret: "secret", APIBase: srv.URL,
		Targets: []QQTarget{{Type: "user", OpenID: "user-1"}},
	}, srv.Client())
	n.retry = fastRetry()

	for i := 0; i < 5; i++ {
		n.Send(context.Background(), Message{Title: "t", Content: "c"})
	}
	if got := mock.tokenCalls.Load(); got != 1 {
		t.Errorf("token 应只获取 1 次，实际 %d", got)
	}
	if got := mock.sendCalls.Load(); got != 5 {
		t.Errorf("应发送 5 次，实际 %d", got)
	}
}

// TestQQNotifierRetriesOn500 5xx 应重试
func TestQQNotifierRetriesOn500(t *testing.T) {
	mock := &mockQQServer{failFirstN: 2}
	srv := httptest.NewServer(mock.handler())
	defer srv.Close()

	n := NewQQNotifier(QQConfig{
		AppID: "app", AppSecret: "secret", APIBase: srv.URL,
		Targets: []QQTarget{{Type: "user", OpenID: "u"}},
	}, srv.Client())
	n.retry = fastRetry()

	results := n.Send(context.Background(), Message{Title: "t", Content: "c"})
	if !results[0].Success {
		t.Fatalf("第 3 次应成功: %s", results[0].Error)
	}
	if results[0].Attempts != 3 {
		t.Errorf("尝试次数应为 3，实际 %d", results[0].Attempts)
	}
}

// TestQQNotifierBusinessErrorHTTP200 验收点：HTTP 200 但 code!=0 必须判为失败
func TestQQNotifierBusinessErrorHTTP200(t *testing.T) {
	mock := &mockQQServer{
		sendResps: []string{`{"code":304003,"err_code":0,"message":"参数错误","trace_id":"t1"}`},
	}
	srv := httptest.NewServer(mock.handler())
	defer srv.Close()

	n := NewQQNotifier(QQConfig{
		AppID: "app", AppSecret: "secret", APIBase: srv.URL,
		Targets: []QQTarget{{Type: "user", OpenID: "u"}},
	}, srv.Client())
	n.retry = fastRetry()

	results := n.Send(context.Background(), Message{Title: "t", Content: "c"})
	if results[0].Success {
		t.Fatal("业务错误应判定为失败（HTTP 200 但 code!=0）")
	}
	if !strings.Contains(results[0].Error, "304003") {
		t.Errorf("错误信息应包含业务码: %s", results[0].Error)
	}
}

// TestQQNotifierTokenRefresh 401/token 无效时应刷新后重试
func TestQQNotifierTokenRefresh(t *testing.T) {
	var tokenCalls, sendCalls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/app/getAppAccessToken") {
			n := atomic.AddInt32(&tokenCalls, 1)
			json.NewEncoder(w).Encode(map[string]any{
				"access_token": "token-" + string(rune('0'+n)),
				"expires_in":   "7200",
			})
			return
		}
		n := atomic.AddInt32(&sendCalls, 1)
		if n == 1 {
			// 第一次：token 无效
			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte(`{"message":"AccessToken无效或过期","code":11244,"err_code":40011027}`))
			return
		}
		w.Write([]byte(`{"id":"msg-ok"}`))
	}))
	defer srv.Close()

	n := NewQQNotifier(QQConfig{
		AppID: "app", AppSecret: "secret", APIBase: srv.URL,
		Targets: []QQTarget{{Type: "user", OpenID: "u"}},
	}, srv.Client())
	n.retry = fastRetry()

	results := n.Send(context.Background(), Message{Title: "t", Content: "c"})
	if !results[0].Success {
		t.Fatalf("token 刷新后应发送成功: %s", results[0].Error)
	}
	if tokenCalls != 2 {
		t.Errorf("应获取 2 次 token（首次 + 失效后刷新），实际 %d", tokenCalls)
	}
}

// TestQQNotifierGroupPath 群消息走 /v2/groups/
func TestQQNotifierGroupPath(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/app/getAppAccessToken") {
			w.Write([]byte(`{"access_token":"tok","expires_in":"7200"}`))
			return
		}
		gotPath = r.URL.Path
		w.Write([]byte(`{"id":"x"}`))
	}))
	defer srv.Close()

	n := NewQQNotifier(QQConfig{
		AppID: "app", AppSecret: "secret", APIBase: srv.URL,
		Targets: []QQTarget{{Type: "group", OpenID: "group-1"}},
	}, srv.Client())
	n.retry = fastRetry()
	n.Send(context.Background(), Message{Title: "t", Content: "c"})
	if gotPath != "/v2/groups/group-1/messages" {
		t.Errorf("群消息路径错误: %s", gotPath)
	}
}

func TestQQNotifierNotEnabled(t *testing.T) {
	n := NewQQNotifier(QQConfig{}, nil)
	if n.Enabled() {
		t.Error("未配置 AppID/Secret 时不应启用")
	}
	n2 := NewQQNotifier(QQConfig{AppID: "a", AppSecret: "b"}, nil)
	if n2.Enabled() {
		t.Error("没有接收目标时不应启用")
	}
}

// ---------------- Webhook ----------------

func TestWebhookSend(t *testing.T) {
	var gotBody Payload
	var gotSecret string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSecret = r.Header.Get("X-Webhook-Secret")
		json.NewDecoder(r.Body).Decode(&gotBody)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	n := NewWebhookNotifier(WebhookConfig{URL: srv.URL, Secret: "s3cret"}, srv.Client())
	n.retry = fastRetry()

	results := n.Send(context.Background(), Message{
		Title: "🔴 测试", Content: "**主播**：x", Type: "live",
		Platform: "bilibili", RoomID: 5, RoomName: "房间", Link: "https://live.bilibili.com/5",
	})
	if !results[0].Success {
		t.Fatalf("应成功: %s", results[0].Error)
	}
	if gotSecret != "s3cret" {
		t.Errorf("X-Webhook-Secret 头错误: %q", gotSecret)
	}
	if gotBody.Type != "live" || gotBody.Platform != "bilibili" || gotBody.RoomID != 5 {
		t.Errorf("payload 不正确: %+v", gotBody)
	}
	if !strings.Contains(gotBody.Markdown, "https://live.bilibili.com/5") {
		t.Errorf("markdown 应包含直链: %s", gotBody.Markdown)
	}
}

func TestWebhookNoRetryOn4xx(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`bad`))
	}))
	defer srv.Close()

	n := NewWebhookNotifier(WebhookConfig{URL: srv.URL}, srv.Client())
	n.retry = fastRetry()
	results := n.Send(context.Background(), Message{Title: "t"})
	if results[0].Success {
		t.Fatal("4xx 应失败")
	}
	if calls != 1 {
		t.Errorf("4xx 不应重试，实际请求 %d 次", calls)
	}
}

func TestBuildMarkdown(t *testing.T) {
	md := BuildMarkdown(Message{
		Title: "🔴 B站 开播提醒", Content: "**主播**：老王", Link: "https://x",
	})
	if !strings.HasPrefix(md, "## 🔴 B站 开播提醒") {
		t.Errorf("markdown 应以标题开头: %s", md)
	}
	if !strings.Contains(md, "[点击进入直播间](https://x)") {
		t.Errorf("应包含链接: %s", md)
	}
}

// TestMultiSenderSkipsOfflineWhenDisabled 关闭下播通知时不发送
func TestMultiSenderSkipsOfflineWhenDisabled(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	// 1.1.0 起默认渠道是微信，这里显式只勾选 webhook 才符合本用例的意图
	m := NewMultiSender(Config{
		Channels:   []string{"webhook"},
		WebhookURL: srv.URL, NotifyOnOffline: false,
	})
	// 替换为快速重试
	m.wh.retry = fastRetry()

	res := m.Send(context.Background(), Message{Title: "下播", Type: "offline"})
	if len(res) != 0 {
		t.Errorf("关闭下播通知时不应发送，实际 %d 个结果", len(res))
	}
	if calls != 0 {
		t.Errorf("不应发起请求，实际 %d 次", calls)
	}

	res = m.Send(context.Background(), Message{Title: "开播", Type: "live"})
	if len(res) != 1 || !res[0].Success {
		t.Errorf("开播通知应发送成功: %+v", res)
	}
}

// TestMultiSenderRaceWithUpdate 设置热更新与发送并发时不应有数据竞争。
// 用 -race 运行才有意义：go test -race ./internal/notify/ -run TestMultiSenderRaceWithUpdate
func TestMultiSenderRaceWithUpdate(t *testing.T) {
	mock := &mockQQServer{}
	srv := httptest.NewServer(mock.handler())
	defer srv.Close()

	m := NewMultiSender(Config{
		Channels: []string{"qq"},
		QQAppID:  "app", QQAppSecret: "secret", QQAPIBase: srv.URL,
		QQTargets:       []QQTarget{{Type: "user", OpenID: "u1"}},
		NotifyOnOffline: true,
	})
	m.qq.retry = fastRetry()

	done := make(chan struct{})
	var wg sync.WaitGroup

	// 发送方
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-done:
				return
			default:
				m.Send(context.Background(), Message{Title: "t", Content: "c", Type: "live"})
			}
		}
	}()

	// 热更新方
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			m.Update(Config{
				Channels: []string{"qq"},
				QQAppID:  "app", QQAppSecret: "secret", QQAPIBase: srv.URL,
				QQTargets: []QQTarget{
					{Type: "user", OpenID: "u1"},
					{Type: "group", OpenID: "g1"},
				},
				NotifyOnOffline: true,
			})
			m.Describe()
		}
		close(done)
	}()

	wg.Wait()
}
