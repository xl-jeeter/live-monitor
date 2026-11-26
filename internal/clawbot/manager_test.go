package clawbot

import (
	"bytes"
	"encoding/base64"
	"image/png"
	"strings"
	"testing"
	"time"

	"live-monitor/internal/store"
)

// TestQRCodePNGBase64 二维码必须是真实可解码的 PNG，且有足够尺寸便于扫码
func TestQRCodePNGBase64(t *testing.T) {
	// 内容用 iLink 真实返回的格式（weixin:// 链接）
	const content = "https://weixin.qq.com/x/abc123DEFghi?bot_type=3"

	b64, err := QRCodePNGBase64(content, 8)
	if err != nil {
		t.Fatalf("生成二维码失败: %v", err)
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		t.Fatalf("base64 解码失败: %v", err)
	}
	// PNG 文件头：89 50 4E 47 0D 0A 1A 0A
	want := []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A}
	if !bytes.HasPrefix(raw, want) {
		t.Fatalf("不是合法 PNG（文件头错误）: %x", raw[:8])
	}

	img, err := png.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("PNG 解码失败: %v", err)
	}
	b := img.Bounds()
	if b.Dx() != b.Dy() {
		t.Errorf("二维码应为正方形，实际 %dx%d", b.Dx(), b.Dy())
	}
	// 太小的二维码手机上扫不出来
	if b.Dx() < 200 {
		t.Errorf("二维码尺寸偏小（%dpx），可能扫不出来", b.Dx())
	}

	// 同一个内容重复生成，结果应稳定
	b64again, err := QRCodePNGBase64(content, 8)
	if err != nil {
		t.Fatalf("二次生成失败: %v", err)
	}
	if b64 != b64again {
		t.Error("相同内容应生成相同图片")
	}
}

// TestQRCodePNGBase64Empty 空内容应报错而不是生成一张空二维码
func TestQRCodePNGBase64Empty(t *testing.T) {
	if _, err := QRCodePNGBase64("", 8); err == nil {
		t.Error("空内容应返回错误")
	}
	if _, err := QRCodePNGBase64("   ", 8); err == nil {
		t.Error("空白内容应返回错误")
	}
}

// TestQRCodePNGScale scale 非法时回退默认值，不应 panic
func TestQRCodePNGScale(t *testing.T) {
	for _, scale := range []int{0, -1, 1} {
		b64, err := QRCodePNGBase64("hello", scale)
		if err != nil {
			t.Fatalf("scale=%d 生成失败: %v", scale, err)
		}
		raw, _ := base64.StdEncoding.DecodeString(b64)
		if _, err := png.Decode(bytes.NewReader(raw)); err != nil {
			t.Fatalf("scale=%d 生成的 PNG 无法解码: %v", scale, err)
		}
	}
}

// TestFirstLine 错误信息只取首行并截断，避免污染日志
func TestFirstLine(t *testing.T) {
	if got := firstLine("第一行\n第二行"); got != "第一行" {
		t.Errorf("应只取首行，实际 %q", got)
	}
	long := strings.Repeat("x", 400)
	got := firstLine(long)
	if len([]rune(got)) > 301 {
		t.Errorf("超长信息应被截断，实际长度 %d", len(got))
	}
}

// TestIsTimeout 超时判定
func TestIsTimeout(t *testing.T) {
	cases := map[string]bool{
		"context deadline exceeded": true,
		"login timeout after 8s":    true,
		"i/o timeout":               true,
		"connection refused":        false,
	}
	for msg, want := range cases {
		err := &testErr{msg}
		if got := isTimeout(err); got != want {
			t.Errorf("isTimeout(%q) = %v，期望 %v", msg, got, want)
		}
	}
	if isTimeout(nil) {
		t.Error("nil 不应判定为超时")
	}
}

type testErr struct{ s string }

func (e *testErr) Error() string { return e.s }

// TestSessionExpiry 登录会话过期判定
func TestSessionExpiry(t *testing.T) {
	now := time.Now()
	ls := &LoginSession{StartedAt: now, ExpiresAt: now.Add(sessionTTL)}
	if ls.Expired() {
		t.Error("刚创建的会话不应过期")
	}
	ls.ExpiresAt = now.Add(-time.Second)
	if !ls.Expired() {
		t.Error("过期时间已过时应判定为过期")
	}
}

// TestSessionStatusTransitions 状态只能按 waiting → scanned → confirmed 推进
func TestSessionStatusTransitions(t *testing.T) {
	ls := &LoginSession{status: StatusWaiting}

	if s, _, _ := ls.Snapshot(); s != StatusWaiting {
		t.Fatalf("初始状态应为 waiting，实际 %q", s)
	}

	ls.markScanned()
	if s, _, _ := ls.Snapshot(); s != StatusScanned {
		t.Errorf("扫码后应为 scanned，实际 %q", s)
	}

	// 已确认后不应被扫码信号拖回 scanned
	ls.setStatus(StatusConfirmed, nil, "")
	ls.markScanned()
	if s, _, _ := ls.Snapshot(); s != StatusConfirmed {
		t.Errorf("已确认状态不应倒退，实际 %q", s)
	}
}

// TestSessionSnapshotHidesToken 快照只暴露 account_id，绝不带 bot_token
func TestSessionSnapshotHidesToken(t *testing.T) {
	ls := &LoginSession{status: StatusConfirmed}
	ls.setStatus(StatusConfirmed, &store.ClawbotAccount{
		AccountID: "bot@im.bot", BotToken: "super-secret-token",
	}, "")
	_, accountID, _ := ls.Snapshot()
	if accountID != "bot@im.bot" {
		t.Errorf("应返回 account_id，实际 %q", accountID)
	}
	// Snapshot 的返回值里根本没有 token 字段，这里额外确认字符串里不含 token
	if strings.Contains(accountID, "super-secret") {
		t.Error("快照不应包含 token")
	}
}

// TestFriendlyMonitorError SDK 的英文错误要转成可操作的中文提示
func TestFriendlyMonitorError(t *testing.T) {
	cases := []struct {
		in   string
		want string // 期望错误信息里包含的关键词
	}{
		{"getUpdates failed: ret=0 errcode=-14 errmsg=session timeout", "重新扫码"},
		{"dial tcp: no such host", "网络异常"},
		{"context deadline exceeded", "网络异常"},
		{"something weird", "something weird"}, // 未知错误原样返回
	}
	for _, c := range cases {
		got := friendlyMonitorError(&testErr{c.in})
		if !strings.Contains(got, c.want) {
			t.Errorf("friendlyMonitorError(%q) = %q，期望包含 %q", c.in, got, c.want)
		}
	}
	if friendlyMonitorError(nil) != "" {
		t.Error("nil 应返回空串")
	}
}
