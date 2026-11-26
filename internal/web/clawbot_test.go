package web

import (
	"strings"
	"testing"

	"live-monitor/internal/store"
)

// TestClawbotStatusDoesNotLeakToken 验收点：/api/clawbot/status 不能出现任何 token
func TestClawbotStatusDoesNotLeakToken(t *testing.T) {
	env := newTestEnv(t)
	cookie := env.login(t)

	const botToken = "BOT-TOKEN-MUST-NOT-LEAK-1234567890"
	const ctxToken = "CONTEXT-TOKEN-MUST-NOT-LEAK-0987654321"

	if err := env.store.SaveClawbotAccount(&store.ClawbotAccount{
		AccountID: "bot@im.bot",
		BotToken:  botToken,
		BaseURL:   "https://ilinkai.weixin.qq.com",
		UserID:    "owner@im.wechat",
	}); err != nil {
		t.Fatalf("保存账号失败: %v", err)
	}
	if err := env.store.UpsertClawbotContact(&store.ClawbotContact{
		UserID: "u1@im.wechat", Nickname: "张三", LastText: "hi", ContextToken: ctxToken,
	}); err != nil {
		t.Fatalf("保存联系人失败: %v", err)
	}
	if _, err := env.store.AddClawbotTarget("u1@im.wechat"); err != nil {
		t.Fatalf("添加目标失败: %v", err)
	}

	resp, body := env.request(t, "GET", "/api/clawbot/status", nil, cookie)
	if resp.StatusCode != 200 {
		t.Fatalf("期望 200，实际 %d: %s", resp.StatusCode, body)
	}
	raw := string(body)
	for _, secret := range []string{botToken, ctxToken} {
		if strings.Contains(raw, secret) {
			t.Fatalf("状态接口泄漏了凭据 %q:\n%s", secret, raw)
		}
	}
	// 也不能出现 token 字段名
	for _, key := range []string{`"bot_token"`, `"context_token"`} {
		if strings.Contains(raw, key) {
			t.Errorf("状态接口不应包含字段 %s:\n%s", key, raw)
		}
	}

	var out struct {
		LoggedIn  bool   `json:"logged_in"`
		HasToken  bool   `json:"has_token"`
		AccountID string `json:"account_id"`
		Targets   []struct {
			UserID string `json:"user_id"`
		} `json:"targets"`
	}
	decode(t, body, &out)
	if !out.LoggedIn || !out.HasToken {
		t.Errorf("应显示已登录且 has_token=true: %+v", out)
	}
	if out.AccountID != "bot@im.bot" {
		t.Errorf("account_id 应正常返回: %q", out.AccountID)
	}
	if len(out.Targets) != 1 || out.Targets[0].UserID != "u1@im.wechat" {
		t.Errorf("应返回推送目标列表: %+v", out.Targets)
	}
}

// TestClawbotStatusLoggedOut 未登录时明确返回 logged_in=false
func TestClawbotStatusLoggedOut(t *testing.T) {
	env := newTestEnv(t)
	cookie := env.login(t)

	_, body := env.request(t, "GET", "/api/clawbot/status", nil, cookie)
	var out struct {
		LoggedIn bool `json:"logged_in"`
		HasToken bool `json:"has_token"`
	}
	decode(t, body, &out)
	if out.LoggedIn || out.HasToken {
		t.Errorf("未登录时应返回 false: %s", body)
	}
}

// TestClawbotContactsDoesNotLeakContextToken 联系人接口同样不能回传 context_token
func TestClawbotContactsDoesNotLeakContextToken(t *testing.T) {
	env := newTestEnv(t)
	cookie := env.login(t)

	const ctxToken = "CONTEXT-TOKEN-SECRET"
	env.store.UpsertClawbotContact(&store.ClawbotContact{
		UserID: "u1@im.wechat", Nickname: "张三", LastText: "在吗", ContextToken: ctxToken,
	})
	target, _ := env.store.AddClawbotTarget("u1@im.wechat")

	_, body := env.request(t, "GET", "/api/clawbot/contacts", nil, cookie)
	raw := string(body)
	if strings.Contains(raw, ctxToken) {
		t.Fatalf("联系人接口泄漏了 context_token:\n%s", raw)
	}

	var out struct {
		Contacts []struct {
			UserID     string `json:"user_id"`
			Nickname   string `json:"nickname"`
			HasContext bool   `json:"has_context"`
			IsTarget   bool   `json:"is_target"`
			TargetID   int64  `json:"target_id"`
		} `json:"contacts"`
	}
	decode(t, body, &out)
	if len(out.Contacts) != 1 {
		t.Fatalf("应有 1 个联系人，实际 %d", len(out.Contacts))
	}
	c := out.Contacts[0]
	if c.Nickname != "张三" || !c.HasContext || !c.IsTarget || c.TargetID != target.ID {
		t.Errorf("联系人视图不正确: %+v", c)
	}
}

// TestClawbotTargetEndpoints 目标增删走接口：先有联系人才能加，删除后列表为空
func TestClawbotTargetEndpoints(t *testing.T) {
	env := newTestEnv(t)
	cookie := env.login(t)

	// 找不到联系人时应给出可操作的中文提示
	resp, body := env.request(t, "POST", "/api/clawbot/targets",
		map[string]string{"user_id": "ghost@im.wechat"}, cookie)
	if resp.StatusCode != 400 {
		t.Fatalf("未知联系人应返回 400，实际 %d: %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "给 Bot 发一条消息") {
		t.Errorf("错误信息应指导用户先发消息: %s", body)
	}

	// 有联系人后可以添加
	env.store.UpsertClawbotContact(&store.ClawbotContact{
		UserID: "u1@im.wechat", Nickname: "张三", ContextToken: "ctx",
	})
	resp, body = env.request(t, "POST", "/api/clawbot/targets",
		map[string]string{"user_id": "u1@im.wechat"}, cookie)
	if resp.StatusCode != 200 {
		t.Fatalf("添加目标应成功，实际 %d: %s", resp.StatusCode, body)
	}
	var added struct {
		OK     bool `json:"ok"`
		Target struct {
			ID     int64  `json:"id"`
			UserID string `json:"user_id"`
		} `json:"target"`
	}
	decode(t, body, &added)
	if !added.OK || added.Target.ID == 0 || added.Target.UserID != "u1@im.wechat" {
		t.Fatalf("添加目标返回不正确: %s", body)
	}

	// 停用
	resp, body = env.request(t, "PUT", "/api/clawbot/targets/1",
		map[string]bool{"enabled": false}, cookie)
	if resp.StatusCode != 200 {
		t.Fatalf("停用应成功，实际 %d: %s", resp.StatusCode, body)
	}
	targets, _ := env.store.ListClawbotTargets()
	if len(targets) != 1 || targets[0].Enabled {
		t.Errorf("目标应已停用: %+v", targets)
	}

	// 删除
	resp, body = env.request(t, "DELETE", "/api/clawbot/targets/1", nil, cookie)
	if resp.StatusCode != 200 {
		t.Fatalf("删除应成功，实际 %d: %s", resp.StatusCode, body)
	}
	targets, _ = env.store.ListClawbotTargets()
	if len(targets) != 0 {
		t.Errorf("删除后不应有目标: %+v", targets)
	}

	// 重复删除返回 404
	resp, _ = env.request(t, "DELETE", "/api/clawbot/targets/1", nil, cookie)
	if resp.StatusCode != 404 {
		t.Errorf("重复删除应返回 404，实际 %d", resp.StatusCode)
	}
}

// TestClawbotLogoutClearsData 解绑后清空账号/联系人/目标
func TestClawbotLogoutClearsData(t *testing.T) {
	env := newTestEnv(t)
	cookie := env.login(t)

	env.store.SaveClawbotAccount(&store.ClawbotAccount{AccountID: "bot@im.bot", BotToken: "tok"})
	env.store.UpsertClawbotContact(&store.ClawbotContact{UserID: "u1@im.wechat", ContextToken: "c"})
	env.store.AddClawbotTarget("u1@im.wechat")

	resp, body := env.request(t, "POST", "/api/clawbot/logout", map[string]any{}, cookie)
	if resp.StatusCode != 200 {
		t.Fatalf("解绑应成功，实际 %d: %s", resp.StatusCode, body)
	}
	if _, err := env.store.GetClawbotAccount(); err != store.ErrNotFound {
		t.Error("解绑后账号应被清除")
	}
	contacts, _ := env.store.ListClawbotContacts(10)
	if len(contacts) != 0 {
		t.Errorf("解绑后联系人应被清除，实际 %d", len(contacts))
	}
}

// TestClawbotLoginPollUnknownSession 会话不存在时返回 expired 而不是报错
func TestClawbotLoginPollUnknownSession(t *testing.T) {
	env := newTestEnv(t)
	cookie := env.login(t)

	resp, body := env.request(t, "GET", "/api/clawbot/login/poll?session_id=nope", nil, cookie)
	if resp.StatusCode != 200 {
		t.Fatalf("未知会话应返回 200，实际 %d: %s", resp.StatusCode, body)
	}
	var out struct {
		Status string `json:"status"`
		Error  string `json:"error"`
	}
	decode(t, body, &out)
	if out.Status != "expired" {
		t.Errorf("应返回 expired，实际 %q", out.Status)
	}
	if out.Error == "" {
		t.Error("应给出中文说明")
	}
}

// TestTestNotifyWechatNotLoggedIn 未登录微信时发测试通知：结构化返回错误而不是 panic
func TestTestNotifyWechatNotLoggedIn(t *testing.T) {
	env := newTestEnv(t)
	cookie := env.login(t)

	// 不注入 sender 也不注入 notifierFactory 的假实现：走真实工厂，
	// 微信渠道此时未登录，应返回 enabled=false + 中文说明。
	resp, body := env.request(t, "POST", "/api/settings/test-notify",
		map[string]string{"channel": "wechat"}, cookie)
	if resp.StatusCode != 200 {
		t.Fatalf("期望 200，实际 %d: %s", resp.StatusCode, body)
	}

	var out struct {
		OK       bool `json:"ok"`
		Channels []struct {
			Channel string `json:"channel"`
			Enabled bool   `json:"enabled"`
			Error   string `json:"error"`
		} `json:"channels"`
	}
	decode(t, body, &out)
	if out.OK {
		t.Error("未登录时不应报成功")
	}
	if len(out.Channels) != 1 || out.Channels[0].Channel != "wechat" {
		t.Fatalf("应只返回 wechat 渠道: %s", body)
	}
	if out.Channels[0].Enabled {
		t.Error("未登录时微信渠道应为未启用")
	}
	if !strings.Contains(out.Channels[0].Error, "微信 ClawBot") {
		t.Errorf("错误信息应明确说明微信未登录: %q", out.Channels[0].Error)
	}
}

// TestSettingsNotifyChannels 渠道多选保存与读取
func TestSettingsNotifyChannels(t *testing.T) {
	env := newTestEnv(t)
	cookie := env.login(t)

	// 默认只有微信
	_, body := env.request(t, "GET", "/api/settings", nil, cookie)
	var got settingsView
	decode(t, body, &got)
	if len(got.NotifyChannels) != 1 || got.NotifyChannels[0] != "wechat" {
		t.Errorf("默认渠道应只有 wechat，实际 %v", got.NotifyChannels)
	}

	// 多选保存
	resp, body := env.request(t, "PUT", "/api/settings",
		map[string]any{"notify_channels": []string{"qq", "wechat"}}, cookie)
	if resp.StatusCode != 200 {
		t.Fatalf("保存失败 %d: %s", resp.StatusCode, body)
	}
	decode(t, body, &got)
	if got.NotifyChannel != "wechat,qq" {
		t.Errorf("应规范化成 wechat,qq，实际 %q", got.NotifyChannel)
	}

	// 一个都不勾：明确报错，避免静默不推送
	resp, body = env.request(t, "PUT", "/api/settings",
		map[string]any{"notify_channels": []string{}}, cookie)
	if resp.StatusCode != 400 {
		t.Fatalf("空渠道应返回 400，实际 %d: %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "至少要勾选一个") {
		t.Errorf("错误信息应说明至少选一个: %s", body)
	}

	// 设置接口也不能回传任何 token
	_, body = env.request(t, "GET", "/api/settings", nil, cookie)
	for _, key := range []string{"bot_token", "context_token"} {
		if strings.Contains(string(body), key) {
			t.Errorf("设置接口不应包含 %s: %s", key, body)
		}
	}
}
