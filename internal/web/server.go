// Package web 提供 HTTP API、SSE 与内嵌的前端页面。
package web

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"live-monitor/internal/clawbot"
	"live-monitor/internal/monitor"
	"live-monitor/internal/notify"
	"live-monitor/internal/platform"
	"live-monitor/internal/store"
)

//go:embed static
var staticFS embed.FS

// Config 服务配置
type Config struct {
	// AdminPassword 管理员密码，来自环境变量 ADMIN_PASSWORD
	AdminPassword string
	// DefaultPassword 是否仍在使用默认密码（UI 顶部提示修改）
	DefaultPassword bool
	// Version 版本号
	Version string
}

// NotifySet 当前生效的通知器集合
type NotifySet struct {
	Wechat  notify.Notifier
	QQ      notify.Notifier
	Webhook notify.Notifier
}

// Server HTTP 服务
type Server struct {
	store   *store.Store
	mon     *monitor.Monitor
	hub     *SSEHub
	session *SessionManager
	cfg     Config
	// qqClient / webhookClient 可注入以便测试
	qqBase string

	// clawbot 微信 ClawBot 管理器（扫码登录 + 后台长轮询），main 里注入
	clawbot *clawbot.Manager

	// notifierFactory 允许测试注入假通知器
	notifierFactory func(*store.Settings) NotifySet
	// sender 生产环境的动态多渠道发送器（复用它以保留 QQ token 缓存）
	sender notify.Sender
	// onSettingsSaved 设置保存后的回调（main 里注册，用于热重载通知器）
	onSettingsSaved func()
	// notifierReload 通知器热重载回调。
	// 微信侧「登录/退出/增删推送目标」不经过设置页保存，需要单独触发一次重载，
	// 否则 Enabled() 判断会停留在旧状态。
	notifierReload func() error
	now            func() time.Time
}

// NewServer 创建 HTTP 服务
func NewServer(st *store.Store, mon *monitor.Monitor, hub *SSEHub,
	session *SessionManager, cfg Config) *Server {
	s := &Server{
		store:   st,
		mon:     mon,
		hub:     hub,
		session: session,
		cfg:     cfg,
		now:     time.Now,
	}
	s.notifierFactory = s.defaultNotifierFactory
	return s
}

// SetNotifierFactory 供测试注入
func (s *Server) SetNotifierFactory(f func(*store.Settings) NotifySet) {
	s.notifierFactory = f
}

// SetQQAPIBase 覆盖 QQ API 域名（测试用）
func (s *Server) SetQQAPIBase(base string) { s.qqBase = base }

// SetSender 注入生产环境的动态发送器
func (s *Server) SetSender(sender notify.Sender) { s.sender = sender }

// SetOnSettingsSaved 注册设置保存后的回调
func (s *Server) SetOnSettingsSaved(fn func()) { s.onSettingsSaved = fn }

// SetNotifierReload 注册通知器热重载回调（微信登录状态变化后调用）
func (s *Server) SetNotifierReload(fn func() error) { s.notifierReload = fn }

// reloadNotifier 触发热重载；未注册时静默返回
func (s *Server) reloadNotifier() error {
	if s.notifierReload == nil {
		return nil
	}
	return s.notifierReload()
}

// defaultNotifierFactory 按设置构造真实通知器
func (s *Server) defaultNotifierFactory(cfg *store.Settings) NotifySet {
	var set NotifySet

	targets := make([]notify.QQTarget, 0, len(cfg.QQTargets))
	for _, t := range cfg.QQTargets {
		targets = append(targets, notify.QQTarget{Type: t.Type, OpenID: t.OpenID, Note: t.Note})
	}
	set.QQ = notify.NewQQNotifier(notify.QQConfig{
		AppID:     cfg.QQAppID,
		AppSecret: cfg.QQAppSecret,
		Targets:   targets,
		APIBase:   s.qqBase,
		Sandbox:   cfg.QQSandbox,
	}, nil)

	set.Webhook = notify.NewWebhookNotifier(notify.WebhookConfig{
		URL:    cfg.WebhookURL,
		Secret: cfg.WebhookSecret,
	}, nil)

	// 微信渠道依赖 store 里的账号与联系人，直接复用同一个 Store
	set.Wechat = notify.NewClawbotNotifier(s.store, nil)
	return set
}

// Handler 返回路由
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	// 静态资源（CSS/JS）
	staticSub, err := fs.Sub(staticFS, "static")
	if err != nil {
		panic(err)
	}
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServer(http.FS(staticSub))))

	// 页面
	mux.HandleFunc("GET /login", s.pageLogin)
	mux.HandleFunc("GET /settings", s.pageApp) // 前端路由，登录校验在 JS/服务端
	mux.HandleFunc("GET /", s.pageApp)

	// 认证（不需要登录）
	mux.HandleFunc("GET /api/auth/config", s.handleAuthConfig)
	mux.HandleFunc("POST /api/auth/login", s.handleLogin)
	mux.HandleFunc("POST /api/auth/logout", s.handleLogout)
	mux.HandleFunc("GET /api/auth/me", s.handleMe)

	// 其余 /api/* 需要登录
	mux.HandleFunc("GET /api/rooms", s.auth(s.handleListRooms))
	mux.HandleFunc("POST /api/rooms", s.auth(s.handleCreateRoom))
	mux.HandleFunc("PUT /api/rooms/{id}", s.auth(s.handleUpdateRoom))
	mux.HandleFunc("DELETE /api/rooms/{id}", s.auth(s.handleDeleteRoom))
	mux.HandleFunc("POST /api/rooms/{id}/check", s.auth(s.handleCheckRoom))

	mux.HandleFunc("GET /api/settings", s.auth(s.handleGetSettings))
	mux.HandleFunc("PUT /api/settings", s.auth(s.handleSaveSettings))
	mux.HandleFunc("POST /api/settings/test-notify", s.auth(s.handleTestNotify))
	mux.HandleFunc("GET /api/settings/qq-recent-messages", s.auth(s.handleQQRecentMessages))

	mux.HandleFunc("GET /api/status", s.auth(s.handleStatus))
	mux.HandleFunc("GET /api/events", s.auth(s.handleEvents))

	// 微信 ClawBot（全部需要登录：这些接口能触发扫码登录与推送目标变更）
	mux.HandleFunc("POST /api/clawbot/login/start", s.auth(s.handleClawbotLoginStart))
	mux.HandleFunc("GET /api/clawbot/login/poll", s.auth(s.handleClawbotLoginPoll))
	mux.HandleFunc("POST /api/clawbot/logout", s.auth(s.handleClawbotLogout))
	mux.HandleFunc("GET /api/clawbot/status", s.auth(s.handleClawbotStatus))
	mux.HandleFunc("GET /api/clawbot/contacts", s.auth(s.handleClawbotContacts))
	mux.HandleFunc("POST /api/clawbot/targets", s.auth(s.handleClawbotAddTarget))
	mux.HandleFunc("PUT /api/clawbot/targets/{id}", s.auth(s.handleClawbotSetTargetEnabled))
	mux.HandleFunc("DELETE /api/clawbot/targets/{id}", s.auth(s.handleClawbotDeleteTarget))

	// SSE：EventSource 无法自定义 header，所以用 cookie 鉴权；token 也支持 query 参数兜底
	mux.HandleFunc("GET /api/stream", s.authSSE(s.handleStream))

	// QQ 机器人回调（不需要登录，由平台签名校验）
	mux.HandleFunc("POST /api/qq/callback", s.handleQQCallback)

	return s.withMiddleware(mux)
}

// withMiddleware 统一日志、恢复 panic、安全头
func (s *Server) withMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		defer func() {
			if rec := recover(); rec != nil {
				log.Printf("[web] panic: %v (%s %s)", rec, r.Method, r.URL.Path)
				writeError(w, http.StatusInternalServerError, "服务内部错误")
			}
		}()

		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "same-origin")

		sw := &statusWriter{ResponseWriter: w, status: 200}
		next.ServeHTTP(sw, r)

		// 静态资源不刷日志
		if strings.HasPrefix(r.URL.Path, "/api/") {
			log.Printf("[web] %s %s -> %d (%s)", r.Method, r.URL.Path, sw.status,
				time.Since(start).Round(time.Millisecond))
		}
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

// Flush 让包裹后仍然支持 SSE
func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// ---------------- 鉴权 ----------------

// auth 校验登录 Cookie
func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.isLoggedIn(r) {
			writeError(w, http.StatusUnauthorized, "未登录或登录已过期")
			return
		}
		next(w, r)
	}
}

// authSSE 与 auth 相同，但接受 query 参数 token（EventSource 不能带 header 的兜底）
func (s *Server) authSSE(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.isLoggedIn(r) || s.session.Verify(r.URL.Query().Get("token"), s.now()) {
			next(w, r)
			return
		}
		writeError(w, http.StatusUnauthorized, "未登录或登录已过期")
	}
}

func (s *Server) isLoggedIn(r *http.Request) bool {
	c, err := r.Cookie(CookieName)
	if err != nil {
		return false
	}
	return s.session.Verify(c.Value, s.now())
}

// handleAuthConfig 登录页需要的公开信息
func (s *Server) handleAuthConfig(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"defaultPassword": s.cfg.DefaultPassword, // true 时前端提示「请尽快修改密码」
		"version":         s.cfg.Version,
		/* 登录态信息放在 /api/auth/me，这里保持最小暴露面 */
	})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Password string `json:"password"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "请求体格式错误")
		return
	}
	if !CheckPassword(req.Password, s.cfg.AdminPassword) {
		// 登录失败稍微延迟，降低暴力破解速度
		time.Sleep(300 * time.Millisecond)
		writeError(w, http.StatusUnauthorized, "密码错误")
		return
	}

	token := s.session.Issue(s.now())
	http.SetCookie(w, &http.Cookie{
		Name:     CookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true, // 前端 JS 读不到，防 XSS 窃取
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(s.session.TTL.Seconds()),
		// Secure 由反代 HTTPS 时启用；本地 http 调试不能加，否则 Cookie 不生效
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":              true,
		"defaultPassword": s.cfg.DefaultPassword,
	})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     CookieName,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		MaxAge:   -1,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	authed := s.isLoggedIn(r)
	writeJSON(w, http.StatusOK, map[string]any{
		"authenticated":   authed,
		"defaultPassword": s.cfg.DefaultPassword,
		"version":         s.cfg.Version,
	})
}

// ---------------- 房间 ----------------

// roomView 房间列表返回给前端的结构（把内部字段也带上，方便调试）
type roomView struct {
	*store.Room
	Link string `json:"link"`
}

func (s *Server) handleListRooms(w http.ResponseWriter, r *http.Request) {
	rooms, err := s.store.ListRooms()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取房间失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"rooms": s.toViews(rooms)})
}

func (s *Server) toViews(rooms []*store.Room) []roomView {
	out := make([]roomView, 0, len(rooms))
	for _, rm := range rooms {
		p, _ := platform.ParsePlatform(rm.Platform)
		rm.PlatformCN = p.DisplayName()
		view := roomView{Room: rm, Link: p.RoomURL(rm.RoomID)}
		out = append(out, view)
	}
	return out
}

func (s *Server) handleCreateRoom(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Platform string `json:"platform"`
		RoomID   string `json:"room_id"`
		Alias    string `json:"alias"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "请求体格式错误")
		return
	}
	p, err := platform.ParsePlatform(req.Platform)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	req.RoomID = strings.TrimSpace(req.RoomID)
	// 允许直接粘贴直播间链接或带空格的输入
	req.RoomID = normalizeRoomID(p, req.RoomID)
	if req.RoomID == "" {
		writeError(w, http.StatusBadRequest, "房间号不能为空")
		return
	}

	room := &store.Room{
		Platform:   string(p),
		PlatformCN: p.DisplayName(),
		RoomID:     req.RoomID,
		Alias:      strings.TrimSpace(req.Alias),
		Enabled:    true,
		State:      store.StateUnknown,
	}
	if err := s.store.CreateRoom(room); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// 新增后立即探测一次，让 UI 马上有状态（同时拿到主播名/标题）。
	// 这是用户主动添加的房间，跳过防抖直接确认状态，避免卡片停留在「待检测」。
	ctx, cancel := contextWithTimeout(r, 45*time.Second)
	defer cancel()
	if res, err := s.mon.CheckNowImmediate(ctx, room.ID); err == nil && res != nil {
		room = res.Room
	} else if err != nil {
		log.Printf("[web] 新增房间 #%d 首次检测失败: %v", room.ID, err)
	}

	s.mon.SyncRoom(room.ID)
	s.broadcastRooms()
	room.PlatformCN = p.DisplayName()
	writeJSON(w, http.StatusOK, roomView{Room: room, Link: p.RoomURL(room.RoomID)})
}

func (s *Server) handleUpdateRoom(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "非法房间 id")
		return
	}
	room, err := s.store.GetRoom(id)
	if err != nil {
		writeError(w, http.StatusNotFound, "房间不存在")
		return
	}

	var req struct {
		Alias   *string `json:"alias"`
		Enabled *bool   `json:"enabled"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "请求体格式错误")
		return
	}
	if req.Alias != nil {
		room.Alias = strings.TrimSpace(*req.Alias)
	}
	if req.Enabled != nil {
		room.Enabled = *req.Enabled
	}
	if err := s.store.UpdateRoom(room); err != nil {
		writeError(w, http.StatusInternalServerError, "保存失败: "+err.Error())
		return
	}

	s.mon.SyncRoom(room.ID)
	s.broadcastRooms()
	p, _ := platform.ParsePlatform(room.Platform)
	writeJSON(w, http.StatusOK, roomView{Room: room, Link: p.RoomURL(room.RoomID)})
}

func (s *Server) handleDeleteRoom(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "非法房间 id")
		return
	}
	if err := s.store.DeleteRoom(id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "房间不存在")
			return
		}
		writeError(w, http.StatusInternalServerError, "删除失败: "+err.Error())
		return
	}
	s.mon.SyncRoom(id) // 会取消该房间的 worker
	s.broadcastRooms()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleCheckRoom(w http.ResponseWriter, r *http.Request) {
	id, err := pathID(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "非法房间 id")
		return
	}
	ctx, cancel := contextWithTimeout(r, 45*time.Second)
	defer cancel()

	res, err := s.mon.CheckNow(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "房间不存在")
			return
		}
		// 检测失败也返回 200 + 错误信息，方便前端展示解析结果
		room, _ := s.store.GetRoom(id)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":    false,
			"error": err.Error(),
			"room":  s.roomOrNil(room),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"status":   res.Status,
		"room":     s.roomOrNil(res.Room),
		"notified": res.Notified,
	})
}

func (s *Server) roomOrNil(room *store.Room) any {
	if room == nil {
		return nil
	}
	p, _ := platform.ParsePlatform(room.Platform)
	room.PlatformCN = p.DisplayName()
	return roomView{Room: room, Link: p.RoomURL(room.RoomID)}
}

// ---------------- 设置 ----------------

// settingsView 返回给前端的设置（secret 只返回 hasSecret）
type settingsView struct {
	PollInterval int `json:"poll_interval"`
	// NotifyChannel 原始字符串（逗号分隔），前端用来回填勾选框
	NotifyChannel string `json:"notify_channel"`
	// NotifyChannels 规范化后的数组，前端直接用（不必自己 split）
	NotifyChannels   []string         `json:"notify_channels"`
	QQAppID          string           `json:"qq_app_id"`
	QQAppSecret      string           `json:"qq_app_secret"` // 永远为空
	QQHasSecret      bool             `json:"qq_has_secret"`
	QQSandbox        bool             `json:"qq_sandbox"`
	QQTargets        []store.QQTarget `json:"qq_targets"`
	WebhookURL       string           `json:"webhook_url"`
	WebhookSecret    string           `json:"webhook_secret"` // 永远为空
	WebhookHasSecret bool             `json:"webhook_has_secret"`
	NotifyOnOffline  bool             `json:"notify_on_offline"`
	UpdatedAt        string           `json:"updated_at"`
}

func toSettingsView(st *store.Settings) settingsView {
	targets := st.QQTargets
	if targets == nil {
		targets = []store.QQTarget{}
	}
	channels := st.Channels()
	return settingsView{
		PollInterval:     st.PollInterval,
		NotifyChannel:    strings.Join(channels, ","),
		NotifyChannels:   channels,
		QQAppID:          st.QQAppID,
		QQHasSecret:      st.QQAppSecret != "",
		QQSandbox:        st.QQSandbox,
		QQTargets:        targets,
		WebhookURL:       st.WebhookURL,
		WebhookHasSecret: st.WebhookSecret != "",
		NotifyOnOffline:  st.NotifyOnOffline,
		UpdatedAt:        st.UpdatedAt,
	}
}

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	st, err := s.store.GetSettings()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取设置失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, toSettingsView(st))
}

func (s *Server) handleSaveSettings(w http.ResponseWriter, r *http.Request) {
	cur, err := s.store.GetSettings()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取设置失败: "+err.Error())
		return
	}

	// 用指针区分「字段未传」与「传了空字符串」
	var req struct {
		PollInterval *int `json:"poll_interval"`
		// NotifyChannel 支持两种写法：逗号分隔字符串，或 channels 数组；
		// 数组优先，方便前端直接提交勾选框状态。
		NotifyChannel   *string           `json:"notify_channel"`
		NotifyChannels  *[]string         `json:"notify_channels"`
		QQAppID         *string           `json:"qq_app_id"`
		QQAppSecret     *string           `json:"qq_app_secret"`
		QQSandbox       *bool             `json:"qq_sandbox"`
		QQTargets       *[]store.QQTarget `json:"qq_targets"`
		WebhookURL      *string           `json:"webhook_url"`
		WebhookSecret   *string           `json:"webhook_secret"`
		NotifyOnOffline *bool             `json:"notify_on_offline"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "请求体格式错误")
		return
	}

	if req.PollInterval != nil {
		v := *req.PollInterval
		if v < monitor.MinInterval || v > monitor.MaxInterval {
			writeError(w, http.StatusBadRequest,
				"轮询间隔必须在 30~600 秒之间")
			return
		}
		cur.PollInterval = v
	}
	if req.NotifyChannels != nil {
		// 前端把三个勾选框都取消时传空数组：这属于误操作（等于不推送），
		// 明确报错而不是静默回退，避免用户以为自己配好了。
		if len(*req.NotifyChannels) == 0 {
			writeError(w, http.StatusBadRequest,
				"至少要勾选一个通知渠道（推荐微信 ClawBot）")
			return
		}
		cur.NotifyChannel = store.FormatNotifyChannels(*req.NotifyChannels)
	} else if req.NotifyChannel != nil {
		if strings.TrimSpace(*req.NotifyChannel) == "" {
			writeError(w, http.StatusBadRequest,
				"至少要勾选一个通知渠道（推荐微信 ClawBot）")
			return
		}
		cur.NotifyChannel = store.FormatNotifyChannels([]string{*req.NotifyChannel})
	}
	if req.QQAppID != nil {
		cur.QQAppID = strings.TrimSpace(*req.QQAppID)
	}
	if req.QQSandbox != nil {
		cur.QQSandbox = *req.QQSandbox
	}
	// secret 字段：传空字符串表示不修改
	if req.QQAppSecret != nil && *req.QQAppSecret != "" {
		cur.QQAppSecret = strings.TrimSpace(*req.QQAppSecret)
	}
	if req.WebhookURL != nil {
		cur.WebhookURL = strings.TrimSpace(*req.WebhookURL)
	}
	if req.WebhookSecret != nil && *req.WebhookSecret != "" {
		cur.WebhookSecret = strings.TrimSpace(*req.WebhookSecret)
	}
	if req.NotifyOnOffline != nil {
		cur.NotifyOnOffline = *req.NotifyOnOffline
	}
	if req.QQTargets != nil {
		cleaned := make([]store.QQTarget, 0, len(*req.QQTargets))
		for _, t := range *req.QQTargets {
			t.OpenID = strings.TrimSpace(t.OpenID)
			t.Note = strings.TrimSpace(t.Note)
			if t.OpenID == "" {
				continue
			}
			if t.Type != "user" && t.Type != "group" {
				writeError(w, http.StatusBadRequest, "接收目标类型只能是 user 或 group")
				return
			}
			cleaned = append(cleaned, t)
		}
		cur.QQTargets = cleaned
	}

	if err := s.store.SaveSettings(cur); err != nil {
		writeError(w, http.StatusInternalServerError, "保存失败: "+err.Error())
		return
	}
	// 轮询间隔变化立即生效
	s.mon.SetInterval(cur.PollInterval)
	if s.onSettingsSaved != nil {
		s.onSettingsSaved()
	}

	writeJSON(w, http.StatusOK, toSettingsView(cur))
}

// handleTestNotify 发送测试通知，返回平台真实响应
func (s *Server) handleTestNotify(w http.ResponseWriter, r *http.Request) {
	var req struct {
		// Channel 取值：wechat / qq / webhook / all（默认 all）
		Channel string `json:"channel"`
	}
	_ = decodeJSON(r, &req)
	if req.Channel == "" {
		req.Channel = "all"
	}

	st, err := s.store.GetSettings()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取设置失败: "+err.Error())
		return
	}
	msg := monitor.TestMessage()

	ctx, cancel := contextWithTimeout(r, 90*time.Second)
	defer cancel()

	type channelResult struct {
		Channel string          `json:"channel"`
		Enabled bool            `json:"enabled"`
		Results []notify.Result `json:"results"`
		Error   string          `json:"error,omitempty"`
	}
	var out []channelResult

	// 渠道未配置时的中文提示，比「未配置」更有指导性
	notConfiguredHint := func(name string) string {
		if name == store.ChannelWechat {
			return "微信 ClawBot 尚未登录，或还没有启用的推送目标"
		}
		return "未配置"
	}

	send := func(name string, n notify.Notifier) {
		cr := channelResult{Channel: name}
		if n == nil || !n.Enabled() {
			cr.Enabled = false
			cr.Error = notConfiguredHint(name)
			out = append(out, cr)
			return
		}
		cr.Enabled = true
		cr.Results = n.Send(ctx, msg)
		out = append(out, cr)

		// 测试通知也写入事件表（type=test），历史里能看到
		for _, res := range cr.Results {
			ev := &store.Event{
				Type:     "test",
				Channel:  res.Channel,
				Target:   res.Target,
				Success:  res.Success,
				Error:    res.Error,
				Content:  notify.BuildMarkdown(msg),
				Response: res.Response,
				Attempts: res.Attempts,
			}
			_ = s.store.AddEvent(ev)
		}
	}

	if s.sender != nil {
		// 生产环境：走动态发送器，避免重建 QQ 客户端导致 token 反复刷新
		// 指定渠道时临时只发该渠道：动态发送器按设置里的勾选过滤，
		// 所以这里直接调到具体通知器，才能「只测某一个渠道」。
		if req.Channel != "all" {
			set := s.notifierFactory(st)
			switch req.Channel {
			case store.ChannelWechat:
				send(store.ChannelWechat, set.Wechat)
			case store.ChannelQQ:
				send(store.ChannelQQ, set.QQ)
			case store.ChannelWebhook:
				send(store.ChannelWebhook, set.Webhook)
			default:
				writeError(w, http.StatusBadRequest, "未知的通知渠道: "+req.Channel)
				return
			}
		} else {
			results := s.sender.Send(ctx, msg)
			cr := channelResult{Channel: req.Channel, Enabled: true, Results: results}
			if len(results) == 0 {
				cr.Enabled = false
				cr.Error = "没有可用的通知渠道（检查通知渠道勾选与微信/QQ/Webhook 配置）"
			}
			out = append(out, cr)
			for _, res := range results {
				_ = s.store.AddEvent(&store.Event{
					Type: "test", Channel: res.Channel, Target: res.Target,
					Success: res.Success, Error: res.Error,
					Content: notify.BuildMarkdown(msg), Response: res.Response, Attempts: res.Attempts,
				})
			}
		}
	} else {
		set := s.notifierFactory(st)
		if req.Channel == store.ChannelWechat || req.Channel == "all" {
			send(store.ChannelWechat, set.Wechat)
		}
		if req.Channel == store.ChannelQQ || req.Channel == "all" {
			send(store.ChannelQQ, set.QQ)
		}
		if req.Channel == store.ChannelWebhook || req.Channel == "all" {
			send(store.ChannelWebhook, set.Webhook)
		}
	}

	anyEnabled := false
	anySuccess := false
	for _, cr := range out {
		if cr.Enabled {
			anyEnabled = true
			for _, res := range cr.Results {
				if res.Success {
					anySuccess = true
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         anySuccess,
		"anyEnabled": anyEnabled,
		"channels":   out,
	})
}

// ---------------- 统计 / 事件 ----------------

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	rooms, err := s.store.ListRooms()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取房间失败: "+err.Error())
		return
	}
	stats := store.Stats{TotalRooms: len(rooms)}
	for _, rm := range rooms {
		switch rm.State {
		case store.StateLive:
			stats.LiveRooms++
		case store.StateOffline:
			stats.OfflineRooms++
		case store.StateError:
			stats.ErrorRooms++
		}
		if rm.LastError != "" {
			stats.ErrorRooms++
		}
	}
	if n, err := s.store.CountTodayNotices(); err == nil {
		stats.TodayNotices = n
	}
	writeJSON(w, http.StatusOK, stats)
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	limit := 100
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			limit = n
		}
	}
	events, err := s.store.ListEvents(limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "读取通知历史失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": events})
}

// ---------------- SSE ----------------

func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	s.hub.Serve(w, r)
}

// broadcastRooms 状态变化后广播一份最新房间列表，
// 前端可以整体替换（比增量合并简单可靠，房间数量一般不大）。
func (s *Server) broadcastRooms() {
	rooms, err := s.store.ListRooms()
	if err != nil {
		return
	}
	s.hub.Broadcast("rooms", map[string]any{"rooms": s.toViews(rooms)})
}

// ---------------- 工具 ----------------

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		log.Printf("[web] 写响应失败: %v", err)
	}
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}

// decodeJSON 解析 JSON 请求体，限制 1MB
func decodeJSON(r *http.Request, v any) error {
	if r.Body == nil {
		return nil
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	if err := dec.Decode(v); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

func pathID(r *http.Request) (int64, error) {
	return strconv.ParseInt(r.PathValue("id"), 10, 64)
}

// normalizeRoomID 规范化房间号输入：允许粘贴完整链接、带 query、带空格等
func normalizeRoomID(p platform.Platform, input string) string {
	s := strings.TrimSpace(input)
	// 去掉 query 与 fragment，否则 ?foo=1 里的数字会被误提取
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		s = s[:i]
	}
	// 从 URL 里提取最后一段
	if strings.Contains(s, "://") || strings.Contains(s, "/") {
		s = strings.TrimRight(s, "/")
		if i := strings.LastIndexAny(s, "/="); i >= 0 {
			s = s[i+1:]
		}
	}
	// 去掉非数字字符（抖音 web_rid、B站房间号都是纯数字）
	var b strings.Builder
	for _, c := range s {
		if c >= '0' && c <= '9' {
			b.WriteRune(c)
		}
	}
	return b.String()
}

// contextWithTimeout 从请求上下文派生带超时的 ctx
func contextWithTimeout(r *http.Request, d time.Duration) (ctx context.Context, cancel context.CancelFunc) {
	return context.WithTimeout(r.Context(), d)
}
