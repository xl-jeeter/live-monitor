// Package clawbot 封装微信 ClawBot（iLink Bot）的扫码登录、会话抓取与后台长轮询。
//
// 设计要点：
//   - 登录会话放在内存 map 里（带过期清理），二维码内容由 SDK 返回、
//     我们自己在服务端渲染成 PNG，不依赖任何外部二维码服务
//   - bot_token / context_token 属于敏感凭据：绝不出现在日志、接口响应和前端
//   - 长轮询（Monitor）在登录成功后常驻，负责把「谁给 Bot 发了消息」写进联系人表，
//     这是后续主动推送的前提（微信要求带 context_token 才能回复会话）
package clawbot

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"log"
	"strings"
	"sync"
	"time"

	weixin "github.com/daemon365/weixin-clawbot"
	rscqr "rsc.io/qr"

	"live-monitor/internal/store"
)

// 登录会话状态
const (
	StatusWaiting   = "waiting"   // 等待扫码
	StatusScanned   = "scanned"   // 已扫码，等待手机上确认
	StatusConfirmed = "confirmed" // 已确认，绑定完成
	StatusExpired   = "expired"   // 二维码/会话过期
)

// sessionTTL 单个登录会话在内存里保留多久（与 iLink 二维码有效期一致）
const sessionTTL = 5 * time.Minute

// LoginSession 一次扫码登录的进行中状态（仅存在内存里）
type LoginSession struct {
	ID string
	// QRContent 二维码里真正编码的内容（iLink 返回的 weixin:// 链接），
	// 前端展示的图片就是把它渲染成 PNG 得到的。
	QRContent string
	// QRPNGBase64 服务端渲染的 PNG（base64，不含 data: 前缀）
	QRPNGBase64 string

	StartedAt time.Time
	ExpiresAt time.Time

	// SDK 的登录会话，WaitLogin 不能并发调用，用 mu 串行化
	mu      sync.Mutex
	sess    *weixin.LoginSession
	status  string
	account *store.ClawbotAccount
	lastErr string
}

// Expired 会话是否已过期
func (s *LoginSession) Expired() bool { return time.Now().After(s.ExpiresAt) }

// Manager 管理登录会话与后台长轮询
type Manager struct {
	st  *store.Store
	dir string // 数据库同目录，用来存 sync buffer

	mu       sync.Mutex
	sessions map[string]*LoginSession

	// 长轮询状态
	monCancel    context.CancelFunc
	monDone      chan struct{}
	monAccountID string // 当前监听的 account_id，用于查 SDK 的会话暂停状态
	lastEvent    time.Time
	lastErr      string
	// ctx 由 main 传入，停服务时统一取消
	rootCtx context.Context

	// 可注入，测试里替换成假的
	NewClient func() *weixin.Client
	Now       func() time.Time
}

// NewManager 创建管理器。dbPath 用于把长轮询的 sync buffer 放到数据库同目录。
func NewManager(st *store.Store, dbPath string) *Manager {
	dir := "."
	if i := strings.LastIndexAny(dbPath, "/\\"); i >= 0 {
		dir = dbPath[:i]
		if dir == "" {
			dir = "/"
		}
	}
	m := &Manager{
		st:       st,
		dir:      dir,
		sessions: map[string]*LoginSession{},
		Now:      time.Now,
	}
	m.NewClient = func() *weixin.Client {
		return weixin.NewClient(weixin.Options{})
	}
	return m
}

// Start 启动后台任务：清理过期登录会话；如果数据库里已有账号，直接恢复长轮询。
func (m *Manager) Start(ctx context.Context) {
	m.mu.Lock()
	m.rootCtx = ctx
	m.mu.Unlock()

	go m.cleanupLoop(ctx)

	if acc, err := m.st.GetClawbotAccount(); err == nil {
		log.Printf("[clawbot] 检测到已绑定账号 %s，恢复消息监听", acc.AccountID)
		m.startMonitor(acc)
	}
}

// StartLogin 拉取一个新的登录二维码。
func (m *Manager) StartLogin(ctx context.Context) (*LoginSession, error) {
	client := m.NewClient()
	sess, err := client.StartLogin(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("获取微信登录二维码失败: %w", err)
	}
	pngBase64, err := QRCodePNGBase64(sess.QRContent, 8)
	if err != nil {
		return nil, fmt.Errorf("生成二维码图片失败: %w", err)
	}

	id := randomID()
	now := m.Now()
	ls := &LoginSession{
		ID:          id,
		QRContent:   sess.QRContent,
		QRPNGBase64: pngBase64,
		StartedAt:   now,
		ExpiresAt:   now.Add(sessionTTL),
		sess:        sess,
		status:      StatusWaiting,
	}

	m.mu.Lock()
	m.sessions[id] = ls
	m.mu.Unlock()

	// 后台推进登录状态，前端轮询只读状态，不阻塞 HTTP 请求
	go m.advance(ls)
	return ls, nil
}

// advance 在后台反复调 WaitLogin 直到成功/过期。
//
// WaitLogin 内部是长轮询（单次最多 35 秒），所以放在 goroutine 里跑，
// HTTP 轮询接口只读 status 字段，避免一个请求挂几十秒。
//
// 「已扫码」状态没法从返回值里拿到，但 SDK 在检测到 scaned 时会往
// WaitOptions.Output 写一行中文提示，这里用一个监听 writer 抓这个信号
// （比「等够几秒就当已扫码」可靠，不会在没人扫码时误报）。
func (m *Manager) advance(ls *LoginSession) {
	client := m.NewClient()
	watcher := &scanWatcher{ls: ls}

	for {
		if time.Now().After(ls.ExpiresAt) {
			ls.setStatus(StatusExpired, nil, "二维码已过期，请重新点击「微信扫码绑定」")
			return
		}
		// 单次最多等 8 秒，配合前端 2 秒一次的轮询，状态更新足够及时
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		acc, err := client.WaitLogin(ctx, ls.sess, weixin.WaitOptions{
			Timeout: 8 * time.Second,
			Output:  watcher,
		})
		cancel()

		// SDK 二维码过期时会自动刷新，这里把新二维码同步给前端
		m.syncQRCode(ls)

		if err == nil && acc != nil {
			stored := &store.ClawbotAccount{
				AccountID: acc.AccountID,
				BotToken:  acc.BotToken,
				BaseURL:   acc.BaseURL,
				UserID:    acc.UserID,
				CreatedAt: store.NowRFC3339(),
			}
			if err := m.st.SaveClawbotAccount(stored); err != nil {
				ls.setStatus(StatusExpired, nil, "登录成功但保存账号失败: "+err.Error())
				return
			}
			log.Printf("[clawbot] 微信扫码登录成功 account_id=%s（token 不打印）", acc.AccountID)
			ls.setStatus(StatusConfirmed, stored, "")
			m.startMonitor(stored)
			return
		}

		// 我们自己切开的长轮询超时是正常现象，继续下一轮
		if err != nil && isTimeout(err) {
			continue
		}
		if errors.Is(err, context.Canceled) {
			return // 服务正在退出
		}
		if err != nil {
			ls.setErr(firstLine(err.Error()))
			if strings.Contains(strings.ToLower(err.Error()), "expired") {
				ls.setStatus(StatusExpired, nil, "二维码已过期，请重新点击「微信扫码绑定」")
				return
			}
			// 其它错误（网络抖动）稍等再试，避免打爆接口
			time.Sleep(time.Second)
		}
	}
}

// syncQRCode SDK 刷新二维码后，把新的内容和 PNG 同步到会话上
func (m *Manager) syncQRCode(ls *LoginSession) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	if ls.sess == nil || ls.sess.QRContent == ls.QRContent || ls.sess.QRContent == "" {
		return
	}
	png, err := QRCodePNGBase64(ls.sess.QRContent, 8)
	if err != nil {
		return
	}
	ls.QRContent = ls.sess.QRContent
	ls.QRPNGBase64 = png
	// 换了新二维码，重新回到「等待扫码」
	ls.status = StatusWaiting
	log.Printf("[clawbot] 二维码已刷新")
}

// scanWatcher 抓 SDK 输出里的扫码信号。
//
// SDK 在状态为 scaned 时写「已扫码，请在微信里确认登录。」，
// 这里只关心这一行，其余输出丢弃（不打日志，避免噪音）。
type scanWatcher struct {
	ls  *LoginSession
	buf []byte
}

func (w *scanWatcher) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	// 只保留尾部一小段，防止无限增长
	if len(w.buf) > 512 {
		w.buf = w.buf[len(w.buf)-512:]
	}
	if bytes.Contains(w.buf, []byte("已扫码")) {
		w.ls.markScanned()
	}
	return len(p), nil
}

// Poll 读取某个登录会话的当前状态
func (m *Manager) Poll(id string) (*LoginSession, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ls, ok := m.sessions[id]
	return ls, ok
}

func (ls *LoginSession) setStatus(status string, acc *store.ClawbotAccount, errMsg string) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	ls.status = status
	ls.lastErr = errMsg
	if acc != nil {
		ls.account = acc
	}
}

func (ls *LoginSession) setErr(msg string) {
	ls.mu.Lock()
	ls.lastErr = msg
	ls.mu.Unlock()
}

// markScanned 扫码后把状态推进到「已扫码待确认」（已绑定的不倒退）
func (ls *LoginSession) markScanned() {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	if ls.status == StatusWaiting {
		ls.status = StatusScanned
	}
}

// Snapshot 读取会话状态的快照（并发安全）
func (ls *LoginSession) Snapshot() (status string, accountID, errMsg string) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	status = ls.status
	errMsg = ls.lastErr
	if ls.account != nil {
		// 只暴露 account_id，bot_token 绝不出这里
		accountID = ls.account.AccountID
	}
	return
}

// QRCode 当前二维码（SDK 可能刷新过，这里读最新值）
func (ls *LoginSession) QRCode() (content, pngBase64 string) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	return ls.QRContent, ls.QRPNGBase64
}

// ExpiresAtRFC3339 供接口返回倒计时
func (ls *LoginSession) ExpiresAtRFC3339() string {
	return ls.ExpiresAt.Format(time.RFC3339)
}

// cleanupLoop 定期清理过期会话
func (m *Manager) cleanupLoop(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			now := m.Now()
			m.mu.Lock()
			for id, ls := range m.sessions {
				if now.After(ls.ExpiresAt) {
					delete(m.sessions, id)
				}
			}
			m.mu.Unlock()
		}
	}
}

// ---------------- 后台长轮询（抓联系人） ----------------

// startMonitor 启动（或重启）后台长轮询。已有在跑的会先停掉。
func (m *Manager) startMonitor(acc *store.ClawbotAccount) {
	m.mu.Lock()
	if m.monCancel != nil {
		m.monCancel()
		m.monCancel = nil
	}
	parent := m.rootCtx
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	m.monCancel = cancel
	m.monAccountID = acc.AccountID
	done := make(chan struct{})
	m.monDone = done
	m.lastErr = ""
	m.mu.Unlock()

	go m.runMonitor(ctx, done, acc)
}

func (m *Manager) runMonitor(ctx context.Context, done chan struct{}, acc *store.ClawbotAccount) {
	defer close(done)

	api := weixin.NewAPIClient(weixin.APIOptions{
		BaseURL:   acc.BaseURL,
		Token:     acc.BotToken,
		AccountID: acc.AccountID,
	})
	syncPath := weixin.SyncBufFilePath(m.dir, acc.AccountID)

	// OnMessages 里写库失败不返回错误（返回错误会让整个 Monitor 退出）
	onMessages := func(_ context.Context, msgs []weixin.WeixinMessage) error {
		for _, msg := range msgs {
			// 只处理「用户发给 Bot」的消息：Bot 自己发的 MessageTypeBot 忽略
			if msg.MessageType == weixin.MessageTypeBot {
				continue
			}
			// context_token 挂在整条消息上，是回复该会话的唯一凭证
			if msg.FromUserID == "" || msg.ContextToken == "" {
				continue
			}
			text := weixin.BodyFromItemList(msg.ItemList)
			if len(text) > 200 {
				text = text[:200] + "…"
			}
			c := &store.ClawbotContact{
				UserID:       msg.FromUserID,
				LastText:     text,
				ContextToken: msg.ContextToken,
				LastAt:       time.UnixMilli(msg.CreateTimeMS).Format(time.RFC3339),
			}
			if msg.CreateTimeMS == 0 {
				c.LastAt = store.NowRFC3339()
			}
			if err := m.st.UpsertClawbotContact(c); err != nil {
				log.Printf("[clawbot] 保存联系人失败: %v", err)
			}
			// 同时写进 SDK 的内存 token 表，方便其它调用方复用
			weixin.SetContextToken(acc.AccountID, msg.FromUserID, msg.ContextToken)
		}
		m.mu.Lock()
		m.lastEvent = time.Now()
		m.mu.Unlock()
		return nil
	}

	err := weixin.Monitor(ctx, weixin.MonitorOptions{
		API:         api,
		AccountID:   acc.AccountID,
		SyncBufPath: syncPath,
		OnMessages:  onMessages,
		OnError: func(err error) {
			// 只记录首行，避免把 token 之类的细节带进日志（SDK 错误里不含 token）
			m.mu.Lock()
			m.lastErr = friendlyMonitorError(err)
			m.mu.Unlock()
		},
		OnStatus: func(time.Time) {
			m.mu.Lock()
			m.lastEvent = time.Now()
			m.lastErr = ""
			m.mu.Unlock()
		},
	})

	if err != nil && !errors.Is(err, context.Canceled) {
		log.Printf("[clawbot] 消息监听已退出: %v", err)
		m.mu.Lock()
		m.lastErr = firstLine(err.Error())
		m.mu.Unlock()
	}
}

// StopMonitor 停止后台长轮询
func (m *Manager) StopMonitor() {
	m.mu.Lock()
	cancel := m.monCancel
	m.monCancel = nil
	done := m.monDone
	m.monDone = nil
	m.monAccountID = ""
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(3 * time.Second):
		}
	}
}

// Logout 退出登录：停监听、清数据库（账号 / 联系人 / 目标）
func (m *Manager) Logout() error {
	m.StopMonitor()
	if err := m.st.ClearClawbot(); err != nil {
		return err
	}
	m.mu.Lock()
	m.lastEvent = time.Time{}
	m.lastErr = ""
	m.mu.Unlock()
	log.Printf("[clawbot] 已退出微信登录并清空本地账号数据")
	return nil
}

// MonitorStatus 长轮询状态：最后事件时间与最近错误。
//
// SDK 对 errcode -14 的处理是「静默暂停 1 小时」，既不会回调 OnError，
// 也不会退出循环——如果只看 m.lastErr，UI 会一直显示「监听中」但收不到消息。
// 这里额外查一次 SDK 的会话暂停状态，把这种情况翻译成可操作的中文提示。
func (m *Manager) MonitorStatus() (lastEvent time.Time, lastErr string) {
	m.mu.Lock()
	accountID := m.monAccountID
	lastEvent, lastErr = m.lastEvent, m.lastErr
	m.mu.Unlock()

	if accountID != "" && weixin.IsSessionPaused(accountID) {
		remain := weixin.RemainingPause(accountID)
		mins := int(remain.Minutes() + 0.999)
		return lastEvent, fmt.Sprintf(
			"会话已失效（errcode -14），收不到新消息，已暂停监听约 %d 分钟。请到设置页重新扫码绑定微信 ClawBot", mins)
	}
	return lastEvent, lastErr
}

// MonitorRunning 长轮询是否在跑
func (m *Manager) MonitorRunning() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.monCancel != nil
}

// ---------------- 工具 ----------------

func randomID() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("sess-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}

// friendlyMonitorError 把 SDK 的英文错误转成用户能看懂的中文提示。
//
// 典型场景：bot 会话整体失效（errcode -14），此时 UI 上写「listening」
// 但永远收不到消息；必须显式告诉用户去重新扫码。
func friendlyMonitorError(err error) string {
	if err == nil {
		return ""
	}
	msg := firstLine(err.Error())
	low := strings.ToLower(msg)
	switch {
	case strings.Contains(low, "errcode=-14") || strings.Contains(low, "-14") ||
		strings.Contains(low, "session timeout"):
		return "会话已失效（errcode -14），收不到新消息。请到设置页重新扫码绑定微信 ClawBot"
	case strings.Contains(low, "network") || strings.Contains(low, "deadline") ||
		strings.Contains(low, "timeout") || strings.Contains(low, "no such host") ||
		strings.Contains(low, "connection"):
		return "网络异常，正在自动重试：" + msg
	case strings.Contains(low, "401") || strings.Contains(low, "unauthorized"):
		return "凭据被拒绝（401），请到设置页重新扫码绑定"
	}
	return msg
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}

func isTimeout(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "deadline exceeded") ||
		strings.Contains(s, "timeout") ||
		strings.Contains(s, "login timeout after")
}

// QRCodePNGBase64 把二维码内容渲染成 PNG 并 base64 编码（不含 data: 前缀）。
//
// 用 rsc.io/qr（SDK 已有的依赖）生成矩阵，自己放大并加白边，
// 不引入外部二维码服务，也不额外引新的库。
func QRCodePNGBase64(content string, scale int) (string, error) {
	if strings.TrimSpace(content) == "" {
		return "", errors.New("二维码内容为空")
	}
	if scale < 1 {
		scale = 8
	}
	code, err := rscqr.Encode(content, rscqr.M)
	if err != nil {
		return "", err
	}

	const quiet = 4 // 四周留白（模块数），扫码识别需要
	size := (code.Size + quiet*2) * scale

	img := image.NewPaletted(image.Rect(0, 0, size, size), color.Palette{
		color.White, // 0 = 白
		color.Black, // 1 = 黑
	})
	// 默认填充 0（白），只在黑块处写 1
	for y := 0; y < code.Size; y++ {
		for x := 0; x < code.Size; x++ {
			if !code.Black(x, y) {
				continue
			}
			x0 := (x + quiet) * scale
			y0 := (y + quiet) * scale
			for dy := 0; dy < scale; dy++ {
				for dx := 0; dx < scale; dx++ {
					img.SetColorIndex(x0+dx, y0+dy, 1)
				}
			}
		}
	}

	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(buf.Bytes()), nil
}
