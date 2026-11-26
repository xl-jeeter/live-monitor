package web

import (
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"live-monitor/internal/clawbot"
	"live-monitor/internal/store"
)

// 本文件实现微信 ClawBot 的 HTTP 接口。
//
// 安全约束：所有响应里都不能出现 bot_token 与 context_token，
// 只返回 has_token / has_context 这类布尔标记，避免凭据从浏览器侧泄漏。

// SetClawbotManager 注入 ClawBot 管理器（main 里创建并传入）
func (s *Server) SetClawbotManager(m *clawbot.Manager) { s.clawbot = m }

// clawbotTargetView 推送目标的接口视图（不含 context_token）
type clawbotTargetView struct {
	ID        int64  `json:"id"`
	UserID    string `json:"user_id"`
	Enabled   bool   `json:"enabled"`
	CreatedAt string `json:"created_at"`
	Nickname  string `json:"nickname"`
	LastText  string `json:"last_text"`
	LastAt    string `json:"last_at"`
}

func toTargetViews(list []*store.ClawbotTarget) []clawbotTargetView {
	out := make([]clawbotTargetView, 0, len(list))
	for _, t := range list {
		out = append(out, clawbotTargetView{
			ID: t.ID, UserID: t.UserID, Enabled: t.Enabled, CreatedAt: t.CreatedAt,
			Nickname: t.Nickname, LastText: t.LastText, LastAt: t.LastAt,
		})
	}
	return out
}

// clawbotContactView 联系人的接口视图（不含 context_token）
type clawbotContactView struct {
	UserID     string `json:"user_id"`
	Nickname   string `json:"nickname"`
	LastText   string `json:"last_text"`
	LastAt     string `json:"last_at"`
	HasContext bool   `json:"has_context"` // 是否已抓到 context_token（决定能否推送）
	IsTarget   bool   `json:"is_target"`
	TargetID   int64  `json:"target_id,omitempty"`
}

// ---------------- 登录 ----------------

// handleClawbotLoginStart POST /api/clawbot/login/start
func (s *Server) handleClawbotLoginStart(w http.ResponseWriter, r *http.Request) {
	if s.clawbot == nil {
		writeError(w, http.StatusServiceUnavailable, "微信 ClawBot 模块未启用")
		return
	}
	ctx, cancel := contextWithTimeout(r, 30*time.Second)
	defer cancel()

	ls, err := s.clawbot.StartLogin(ctx)
	if err != nil {
		log.Printf("[web] 获取微信登录二维码失败: %v", err)
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	content, png := ls.QRCode()
	writeJSON(w, http.StatusOK, map[string]any{
		"session_id":    ls.ID,
		"qr_content":    content,
		"qr_png_base64": png,
		"expires_at":    ls.ExpiresAtRFC3339(),
	})
}

// handleClawbotLoginPoll GET /api/clawbot/login/poll?session_id=x
//
// 状态推进在服务端后台 goroutine 里进行，这里只读快照，所以永远秒回，
// 不会因为没人扫码而挂住（也不会有超时错误）。
func (s *Server) handleClawbotLoginPoll(w http.ResponseWriter, r *http.Request) {
	if s.clawbot == nil {
		writeError(w, http.StatusServiceUnavailable, "微信 ClawBot 模块未启用")
		return
	}
	id := strings.TrimSpace(r.URL.Query().Get("session_id"))
	if id == "" {
		writeError(w, http.StatusBadRequest, "缺少 session_id")
		return
	}
	ls, ok := s.clawbot.Poll(id)
	if !ok {
		// 会话已被清理（超过 5 分钟或服务重启），前端据此提示刷新二维码
		writeJSON(w, http.StatusOK, map[string]any{
			"status": clawbot.StatusExpired,
			"error":  "登录会话已过期，请重新点击「微信扫码绑定」",
		})
		return
	}

	status, accountID, errMsg := ls.Snapshot()
	content, png := ls.QRCode()
	resp := map[string]any{
		"status":     status,
		"expires_at": ls.ExpiresAtRFC3339(),
	}
	if accountID != "" {
		resp["account_id"] = accountID
	}
	if errMsg != "" {
		resp["error"] = errMsg
	}
	// 二维码可能被 SDK 刷新过，一并下发，前端就地更新图片
	if png != "" {
		resp["qr_png_base64"] = png
		resp["qr_content"] = content
	}

	// 绑定成功时推送一份最新的 targets，前端不用再单独拉一次
	if status == clawbot.StatusConfirmed {
		if targets, err := s.store.ListClawbotTargets(); err == nil {
			resp["targets"] = toTargetViews(targets)
		}
		if err := s.reloadNotifier(); err != nil {
			log.Printf("[web] 重新加载通知器失败: %v", err)
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleClawbotLogout POST /api/clawbot/logout
func (s *Server) handleClawbotLogout(w http.ResponseWriter, r *http.Request) {
	if s.clawbot == nil {
		writeError(w, http.StatusServiceUnavailable, "微信 ClawBot 模块未启用")
		return
	}
	if err := s.clawbot.Logout(); err != nil {
		writeError(w, http.StatusInternalServerError, "退出登录失败: "+err.Error())
		return
	}
	if err := s.reloadNotifier(); err != nil {
		log.Printf("[web] 退出后重新加载通知器失败: %v", err)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ---------------- 状态 ----------------

// handleClawbotStatus GET /api/clawbot/status
func (s *Server) handleClawbotStatus(w http.ResponseWriter, r *http.Request) {
	acc, err := s.store.GetClawbotAccount()
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusInternalServerError, "读取微信账号失败: "+err.Error())
		return
	}

	resp := map[string]any{
		"logged_in":             false,
		"has_token":             false,
		"base_url":              "",
		"account_id":            "",
		"user_id":               "",
		"monitor_running":       false,
		"monitor_last_event_at": "",
		"monitor_error":         "",
	}
	if acc != nil {
		resp["logged_in"] = true
		// 只标记「有没有 token」，绝不回传 token 本身
		resp["has_token"] = acc.BotToken != ""
		resp["account_id"] = acc.AccountID
		resp["base_url"] = acc.BaseURL
		resp["user_id"] = acc.UserID
		resp["created_at"] = acc.CreatedAt
	}
	if s.clawbot != nil {
		resp["monitor_running"] = s.clawbot.MonitorRunning()
		lastEvent, lastErr := s.clawbot.MonitorStatus()
		if !lastEvent.IsZero() {
			resp["monitor_last_event_at"] = lastEvent.Format(time.RFC3339)
		}
		resp["monitor_error"] = lastErr
	}

	targets, err := s.store.ListClawbotTargets()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取微信推送目标失败: "+err.Error())
		return
	}
	resp["targets"] = toTargetViews(targets)

	// 当前生效的通知渠道（前端监控页右上角标识用）
	if st, err := s.store.GetSettings(); err == nil {
		resp["notify_channels"] = st.Channels()
	}
	writeJSON(w, http.StatusOK, resp)
}

// ---------------- 联系人 ----------------

// handleClawbotContacts GET /api/clawbot/contacts?limit=20
func (s *Server) handleClawbotContacts(w http.ResponseWriter, r *http.Request) {
	limit := 20
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			limit = n
		}
	}
	contacts, err := s.store.ListClawbotContacts(limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取微信联系人失败: "+err.Error())
		return
	}
	targets, err := s.store.ListClawbotTargets()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取微信推送目标失败: "+err.Error())
		return
	}
	targetID := map[string]int64{}
	for _, t := range targets {
		targetID[t.UserID] = t.ID
	}

	out := make([]clawbotContactView, 0, len(contacts))
	for _, c := range contacts {
		v := clawbotContactView{
			UserID:     c.UserID,
			Nickname:   c.Nickname,
			LastText:   c.LastText,
			LastAt:     c.LastAt,
			HasContext: c.ContextToken != "", // 只暴露布尔值
		}
		if id, ok := targetID[c.UserID]; ok {
			v.IsTarget = true
			v.TargetID = id
		}
		out = append(out, v)
	}
	writeJSON(w, http.StatusOK, map[string]any{"contacts": out})
}

// ---------------- 推送目标 ----------------

// handleClawbotAddTarget POST /api/clawbot/targets {"user_id": "..."}
func (s *Server) handleClawbotAddTarget(w http.ResponseWriter, r *http.Request) {
	var req struct {
		UserID string `json:"user_id"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "请求体格式错误")
		return
	}
	req.UserID = strings.TrimSpace(req.UserID)
	if req.UserID == "" {
		writeError(w, http.StatusBadRequest, "user_id 不能为空")
		return
	}

	// 必须先是联系人（拿到 context_token）才能作为推送目标
	contact, err := s.store.GetClawbotContact(req.UserID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusBadRequest,
				"找不到这个联系人，请先在微信里给 Bot 发一条消息，再点刷新")
			return
		}
		writeError(w, http.StatusInternalServerError, "读取联系人失败: "+err.Error())
		return
	}
	// 允许添加，但要让前端知道 token 缺失，推送时会失败
	target, err := s.store.AddClawbotTarget(req.UserID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "添加推送目标失败: "+err.Error())
		return
	}
	if err := s.reloadNotifier(); err != nil {
		log.Printf("[web] 添加微信目标后重新加载通知器失败: %v", err)
	}

	resp := map[string]any{"ok": true, "target": clawbotTargetView{
		ID: target.ID, UserID: target.UserID, Enabled: target.Enabled,
		CreatedAt: target.CreatedAt, Nickname: contact.Nickname,
		LastText: contact.LastText, LastAt: contact.LastAt,
	}}
	if contact.ContextToken == "" {
		resp["warning"] = "该联系人还没有会话凭据，请让 TA 再给 Bot 发一条消息"
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleClawbotDeleteTarget DELETE /api/clawbot/targets/{id}
func (s *Server) handleClawbotDeleteTarget(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "非法目标 id")
		return
	}
	if err := s.store.DeleteClawbotTarget(id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "推送目标不存在")
			return
		}
		writeError(w, http.StatusInternalServerError, "删除失败: "+err.Error())
		return
	}
	if err := s.reloadNotifier(); err != nil {
		log.Printf("[web] 删除微信目标后重新加载通知器失败: %v", err)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleClawbotSetTargetEnabled PUT /api/clawbot/targets/{id} {"enabled": true}
func (s *Server) handleClawbotSetTargetEnabled(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "非法目标 id")
		return
	}
	var req struct {
		Enabled *bool `json:"enabled"`
	}
	if err := decodeJSON(r, &req); err != nil || req.Enabled == nil {
		writeError(w, http.StatusBadRequest, "请求体格式错误")
		return
	}
	if err := s.store.SetClawbotTargetEnabled(id, *req.Enabled); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "推送目标不存在")
			return
		}
		writeError(w, http.StatusInternalServerError, "保存失败: "+err.Error())
		return
	}
	if err := s.reloadNotifier(); err != nil {
		log.Printf("[web] 更新微信目标后重新加载通知器失败: %v", err)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
