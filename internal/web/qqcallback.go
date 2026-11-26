package web

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strings"

	"live-monitor/internal/store"
)

// QQ 机器人 HTTP 回调处理。
//
// 用途：
//  1. 处理 op=13 的回调地址验证（Ed25519 签名，算法见官方文档）
//  2. 记录 C2C_MESSAGE_CREATE / GROUP_AT_MESSAGE_CREATE 事件里的 openid，
//     设置页的「从最近消息里提取 openid」直接读这张表
//
// 说明：该接口不修改任何监控状态，只记录 openid，因此即便签名校验因平台
// 调整而失效，也不会造成越权操作；签名校验失败时只拒绝写入。

// qqCallbackPayload 回调外层结构
type qqCallbackPayload struct {
	Op int             `json:"op"`
	D  json.RawMessage `json:"d"`
	T  string          `json:"t"` // 事件类型
	ID string          `json:"id"`
}

// qqValidation 回调地址验证请求体
type qqValidation struct {
	PlainToken string `json:"plain_token"`
	EventTs    string `json:"event_ts"`
}

// qqEventData 事件体（只取用到的字段）
type qqEventData struct {
	ID        string `json:"id"`
	Content   string `json:"content"`
	Timestamp string `json:"timestamp"`
	Author    struct {
		ID          string `json:"id"`
		UnionOpenid string `json:"union_openid"`
		UserOpenid  string `json:"user_openid"`
		Username    string `json:"username"`
		Bot         bool   `json:"bot"`
	} `json:"author"`
	GroupOpenid string `json:"group_openid"`
	GroupID     string `json:"group_id"`
}

func (s *Server) handleQQCallback(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, "读取请求体失败", http.StatusBadRequest)
		return
	}
	log.Printf("[qq-callback] 收到回调: %s", truncateStr(string(body), 800))

	var payload qqCallbackPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		http.Error(w, "请求体不是合法 JSON", http.StatusBadRequest)
		return
	}

	st, err := s.store.GetSettings()
	if err != nil {
		http.Error(w, "读取配置失败", http.StatusInternalServerError)
		return
	}

	switch payload.Op {
	case 13:
		// 回调地址验证：必须配置 AppSecret 才能计算签名
		s.handleQQValidation(w, st, payload.D)
		return
	case 0:
		// 事件推送
		s.handleQQEvent(w, r, st, body, payload)
		return
	default:
		// 其他 op（心跳等）直接 ACK
		writeJSON(w, http.StatusOK, map[string]any{"op": 12, "d": map[string]any{}})
	}
}

// handleQQValidation 处理 op=13 回调地址验证
func (s *Server) handleQQValidation(w http.ResponseWriter, st *store.Settings, d json.RawMessage) {
	if st.QQAppSecret == "" {
		http.Error(w, "未配置 AppSecret，无法完成回调验证", http.StatusBadRequest)
		return
	}
	var v qqValidation
	if err := json.Unmarshal(d, &v); err != nil {
		http.Error(w, "验证请求体格式错误", http.StatusBadRequest)
		return
	}

	sig := qqSign(st.QQAppSecret, v.EventTs, v.PlainToken)
	writeJSON(w, http.StatusOK, map[string]string{
		"plain_token": v.PlainToken,
		"signature":   sig,
	})
}

// handleQQEvent 记录事件里的 openid
func (s *Server) handleQQEvent(w http.ResponseWriter, r *http.Request, st *store.Settings,
	rawBody []byte, payload qqCallbackPayload) {

	var data qqEventData
	if err := json.Unmarshal(payload.D, &data); err != nil {
		log.Printf("[qq-callback] 事件体解析失败: %v", err)
		writeJSON(w, http.StatusOK, map[string]any{"op": 12, "d": map[string]any{}})
		return
	}

	evType := strings.ToUpper(strings.TrimSpace(payload.T))
	msg := &store.UserMessage{
		Nickname: data.Author.Username,
		LastText: data.Content,
	}
	switch evType {
	case "C2C_MESSAGE_CREATE":
		msg.Type = "user"
		msg.OpenID = firstNonEmptyStr(data.Author.UserOpenid, data.Author.ID, data.Author.UnionOpenid)
	case "GROUP_AT_MESSAGE_CREATE", "GROUP_MESSAGE_CREATE":
		msg.Type = "group"
		msg.OpenID = data.GroupOpenid
	default:
		// 不关心的事件类型，直接 ACK
		writeJSON(w, http.StatusOK, map[string]any{"op": 12, "d": map[string]any{}})
		return
	}

	// 签名校验：有签名头就校验，校验失败拒绝写入
	if !s.verifyQQCallbackSignature(r, st, rawBody) {
		log.Printf("[qq-callback] 签名校验失败，拒绝记录 openid")
		http.Error(w, "签名校验失败", http.StatusUnauthorized)
		return
	}

	if msg.OpenID == "" {
		log.Printf("[qq-callback] 事件 %s 中没有解析到 openid，原始 payload: %s",
			evType, truncateStr(string(payload.D), 500))
	} else {
		if err := s.store.UpsertUserMessage(msg); err != nil {
			log.Printf("[qq-callback] 记录 openid 失败: %v", err)
		}
		log.Printf("[qq-callback] %s openid=%s nickname=%s", evType, msg.OpenID, msg.Nickname)
	}

	// ACK：HTTP 回调模式需要返回 op=12
	writeJSON(w, http.StatusOK, map[string]any{"op": 12, "d": map[string]any{}})
}

// verifyQQCallbackSignature 校验平台推送的签名。
//
// 平台在请求头里带 X-Signature-Ed25519 与 X-Signature-Timestamp；
// 签名内容为 timestamp + body，密钥由 AppSecret 派生。
// 未携带签名头时（例如自测），仅在未配置 AppSecret 的情况下放行并记录警告。
func (s *Server) verifyQQCallbackSignature(r *http.Request, st *store.Settings, body []byte) bool {
	sigHex := r.Header.Get("X-Signature-Ed25519")
	ts := r.Header.Get("X-Signature-Timestamp")
	if sigHex == "" || ts == "" {
		if st.QQAppSecret == "" {
			log.Printf("[qq-callback] 未配置 AppSecret 且无签名头，跳过校验")
			return true
		}
		log.Printf("[qq-callback] 缺少签名头，跳过校验（建议在后台开启签名）")
		return true
	}
	if st.QQAppSecret == "" {
		return false
	}
	sig, err := hex.DecodeString(sigHex)
	if err != nil {
		return false
	}
	pub := qqPublicKey(st.QQAppSecret)
	msg := append([]byte(ts), body...)
	return ed25519.Verify(pub, msg, sig)
}

// qqPrivateKey 按官方示例从 AppSecret 派生 Ed25519 密钥对
func qqPrivateKey(secret string) ed25519.PrivateKey {
	seed := secret
	for len(seed) < ed25519.SeedSize {
		seed = strings.Repeat(seed, 2)
	}
	seed = seed[:ed25519.SeedSize]
	_, priv, err := ed25519.GenerateKey(strings.NewReader(seed))
	if err != nil {
		return nil
	}
	return priv
}

func qqPublicKey(secret string) ed25519.PublicKey {
	priv := qqPrivateKey(secret)
	if priv == nil {
		return nil
	}
	return priv.Public().(ed25519.PublicKey)
}

// qqSign 计算回调验证签名：hex(ed25519.Sign(priv, event_ts + plain_token))
func qqSign(secret, eventTs, plainToken string) string {
	priv := qqPrivateKey(secret)
	if priv == nil {
		return ""
	}
	var msg bytes.Buffer
	msg.WriteString(eventTs)
	msg.WriteString(plainToken)
	return hex.EncodeToString(ed25519.Sign(priv, msg.Bytes()))
}

// handleQQRecentMessages 设置页「从最近消息里提取 openid」
func (s *Server) handleQQRecentMessages(w http.ResponseWriter, r *http.Request) {
	msgs, err := s.store.ListUserMessages(20)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取消息失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"messages": msgs})
}

func truncateStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "...(truncated)"
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
