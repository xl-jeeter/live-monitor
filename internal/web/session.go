package web

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// SessionManager 无状态签名 Cookie 会话。
//
// 不存服务端 session，Cookie 内容 = base64(payload|hmac)。
// payload 为 "签发时间戳:随机 nonce"，有效期 30 天。
// 签名密钥由 store.GetOrCreateSecret() 生成并持久化，重启不掉登录。
type SessionManager struct {
	secret []byte
	// TTL Cookie 有效期，默认 30 天
	TTL time.Duration
}

// CookieName 登录 Cookie 名
const CookieName = "lm_session"

// NewSessionManager 创建会话管理器
func NewSessionManager(secret []byte) *SessionManager {
	return &SessionManager{secret: secret, TTL: 30 * 24 * time.Hour}
}

// sign 计算 HMAC
func (s *SessionManager) sign(payload string) string {
	h := hmac.New(sha256.New, s.secret)
	h.Write([]byte(payload))
	return hex.EncodeToString(h.Sum(nil))
}

// Issue 签发一个 Cookie 值
func (s *SessionManager) Issue(now time.Time) string {
	payload := fmt.Sprintf("%d:%s", now.Unix(), randomToken(16))
	return base64.RawURLEncoding.EncodeToString([]byte(payload + "|" + s.sign(payload)))
}

// Verify 校验 Cookie 值是否有效（签名正确且未过期）
func (s *SessionManager) Verify(value string, now time.Time) bool {
	if value == "" {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		return false
	}
	parts := strings.SplitN(string(raw), "|", 2)
	if len(parts) != 2 {
		return false
	}
	payload, sig := parts[0], parts[1]
	// 常量时间比较，避免时序侧信道
	if subtle.ConstantTimeCompare([]byte(sig), []byte(s.sign(payload))) != 1 {
		return false
	}
	// payload = 时间戳:nonce
	tsPart := strings.SplitN(payload, ":", 2)[0]
	ts, err := strconv.ParseInt(tsPart, 10, 64)
	if err != nil {
		return false
	}
	issued := time.Unix(ts, 0)
	if now.Before(issued.Add(-5 * time.Minute)) { // 容忍 5 分钟时钟漂移
		return false
	}
	if now.After(issued.Add(s.TTL)) {
		return false
	}
	return true
}

// CheckPassword 常量时间比较密码
func CheckPassword(input, expected string) bool {
	return subtle.ConstantTimeCompare([]byte(input), []byte(expected)) == 1
}

// randomToken 生成随机十六进制字符串，用于 Cookie payload 的 nonce。
func randomToken(nBytes int) string {
	buf := make([]byte, nBytes)
	if _, err := rand.Read(buf); err != nil {
		// 随机源不可用时退化为时间戳，仍然能签发（安全性略降但不可用时本就异常）
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}
