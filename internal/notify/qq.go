package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// QQ 官方 OpenAPI v2 接口地址。
//
// 说明：api.bot.qq.com 与 bots.qq.com 两个域名实测等价（都返回同样的
// {"code":10004,"message":"机器人不存在"}），默认使用需求指定的 api.bot.qq.com，
// 可通过环境变量 QQ_API_BASE 覆盖（例如海外部署）。
const (
	qqDefaultAPIBase = "https://api.bot.qq.com"
	// qqTokenPath 取 access_token 的路径
	qqTokenPath = "/app/getAppAccessToken"
)

// QQTarget 接收目标
type QQTarget struct {
	Type   string // user / group
	OpenID string
	Note   string
}

// QQConfig QQ Bot 配置
type QQConfig struct {
	AppID     string
	AppSecret string
	Targets   []QQTarget
	// APIBase 允许覆盖，测试里指向 mock server
	APIBase string
	Sandbox bool
}

// QQNotifier QQ Bot 通知渠道
type QQNotifier struct {
	// cfgMu 保护 cfg 的并发读写：设置页保存会热更新 Targets，
	// 同时调度器可能正在发送通知。
	cfgMu  sync.RWMutex
	cfg    QQConfig
	client *http.Client
	retry  *RetrySender

	// token 缓存
	mu       sync.Mutex
	token    string
	expireAt time.Time

	// msg_seq 必须每条消息递增，否则平台会按重复消息丢弃
	seq atomic.Int64
}

// NewQQNotifier 创建 QQ 通知器
func NewQQNotifier(cfg QQConfig, client *http.Client) *QQNotifier {
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	if cfg.APIBase == "" {
		cfg.APIBase = qqDefaultAPIBase
	}
	return &QQNotifier{cfg: cfg, client: client, retry: NewRetrySender()}
}

func (n *QQNotifier) Name() string { return "qq" }

// GetConfig 返回配置快照（并发安全）
func (n *QQNotifier) GetConfig() QQConfig {
	n.cfgMu.RLock()
	defer n.cfgMu.RUnlock()
	return n.cfg
}

// UpdateConfig 热更新接收目标等可变字段（并发安全）。
// AppID/AppSecret 变化时调用方应新建实例（否则 token 缓存会错配）。
func (n *QQNotifier) UpdateConfig(cfg QQConfig) {
	n.cfgMu.Lock()
	defer n.cfgMu.Unlock()
	n.cfg = cfg
}

// Enabled 是否配置了 AppID/Secret 和至少一个目标
func (n *QQNotifier) Enabled() bool {
	c := n.GetConfig()
	return c.AppID != "" && c.AppSecret != "" && len(c.Targets) > 0
}

// tokenResp 取 token 的响应
type tokenResp struct {
	AccessToken string      `json:"access_token"`
	ExpiresIn   json.Number `json:"expires_in"` // 平台给的是字符串 "7200"
	Code        int         `json:"code"`
	Message     string      `json:"message"`
}

// AccessToken 返回可用的 access_token，过期前 60 秒自动刷新。
func (n *QQNotifier) AccessToken(ctx context.Context) (string, error) {
	n.mu.Lock()
	if n.token != "" && time.Now().Before(n.expireAt) {
		t := n.token
		n.mu.Unlock()
		return t, nil
	}
	n.mu.Unlock()
	return n.refreshToken(ctx)
}

// invalidateToken 平台返回 token 无效时强制刷新
func (n *QQNotifier) invalidateToken() {
	n.mu.Lock()
	n.token = ""
	n.expireAt = time.Time{}
	n.mu.Unlock()
}

func (n *QQNotifier) refreshToken(ctx context.Context) (string, error) {
	cfg := n.GetConfig()
	payload, _ := json.Marshal(map[string]string{
		"appId":        cfg.AppID,
		"clientSecret": cfg.AppSecret,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		cfg.APIBase+qqTokenPath, bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := n.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("请求 access_token 失败: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	var tr tokenResp
	if err := json.Unmarshal(body, &tr); err != nil {
		return "", fmt.Errorf("access_token 响应解析失败: %w; body=%s", err, truncate(string(body), 300))
	}
	// 业务错误：HTTP 200 但带 code
	if tr.Code != 0 && tr.AccessToken == "" {
		// 凭据错误重试无意义
		return "", Permanent(fmt.Errorf("获取 access_token 失败 code=%d message=%s", tr.Code, tr.Message))
	}
	if tr.AccessToken == "" {
		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("获取 access_token 失败 HTTP %d: %s", resp.StatusCode, truncate(string(body), 300))
		}
		return "", fmt.Errorf("access_token 为空: %s", truncate(string(body), 300))
	}

	expires := int64(7200)
	if s := tr.ExpiresIn.String(); s != "" {
		if v, err := strconv.ParseInt(s, 10, 64); err == nil && v > 0 {
			expires = v
		}
	}

	n.mu.Lock()
	n.token = tr.AccessToken
	// 提前 60 秒刷新
	n.expireAt = time.Now().Add(time.Duration(expires)*time.Second - 60*time.Second)
	n.mu.Unlock()

	log.Printf("[notify:qq] access_token 已刷新，有效期 %d 秒", expires)
	return tr.AccessToken, nil
}

// sendResp 发送消息的响应。平台业务错误也返回 HTTP 200，必须判 code/err_code。
type sendResp struct {
	ID        string      `json:"id"`
	Timestamp json.Number `json:"timestamp"`
	Code      int         `json:"code"`
	ErrCode   int         `json:"err_code"`
	Message   string      `json:"message"`
	TraceID   string      `json:"trace_id"`
}

// Send 向所有配置目标发送消息
func (n *QQNotifier) Send(ctx context.Context, msg Message) []Result {
	content := BuildMarkdown(msg)
	// 取配置快照，避免发送过程中设置被热更新导致数据竞争
	targets := n.GetConfig().Targets
	results := make([]Result, 0, len(targets))
	for _, target := range targets {
		r := n.sendToTarget(ctx, target, content)
		logResult(n.Name(), r)
		results = append(results, r)
	}
	return results
}

func (n *QQNotifier) sendToTarget(ctx context.Context, target QQTarget, content string) Result {
	res := Result{
		Target:  maskTarget(target.OpenID),
		Channel: n.Name(),
	}

	apiPath := "/v2/users/" + target.OpenID + "/messages"
	if target.Type == "group" {
		apiPath = "/v2/groups/" + target.OpenID + "/messages"
	}

	// msg_seq 每次调用都递增（同一 openid 内需要唯一）
	seq := n.seq.Add(1)
	payload, _ := json.Marshal(map[string]any{
		"msg_type": 2, // 2 = markdown
		"markdown": map[string]string{"content": content},
		"msg_seq":  seq,
		// 不带 msg_id 表示主动消息
	})

	var tokenRetried bool
	ok, err, attempts, lastResp := n.retry.Do(ctx, func() (string, error) {
		token, err := n.AccessToken(ctx)
		if err != nil {
			return "", err
		}
		body, status, err := n.post(ctx, apiPath, token, payload)
		if err != nil {
			return string(body), err
		}
		var sr sendResp
		if err := json.Unmarshal(body, &sr); err != nil {
			return string(body), fmt.Errorf("发送响应解析失败: %w body=%s", err, truncate(string(body), 300))
		}
		// token 无效：刷新后本次重试，最多刷新一次
		if isTokenInvalid(status, sr) {
			if !tokenRetried {
				tokenRetried = true
				n.invalidateToken()
				return string(body), fmt.Errorf("access_token 无效（code=%d），已刷新将重试", sr.Code)
			}
			return string(body), Permanent(fmt.Errorf("access_token 无效 code=%d message=%s", sr.Code, sr.Message))
		}
		if sr.Code != 0 || sr.ErrCode != 0 {
			msgText := sr.Message
			if msgText == "" {
				msgText = "未知业务错误"
			}
			return string(body), Permanent(fmt.Errorf(
				"QQ 业务错误 code=%d err_code=%d trace=%s: %s", sr.Code, sr.ErrCode, sr.TraceID, msgText))
		}
		if sr.ID == "" {
			return string(body), Permanent(fmt.Errorf("QQ 未返回消息 id: %s", truncate(string(body), 300)))
		}
		return string(body), nil
	})

	res.Success = ok
	res.Attempts = attempts
	res.Response = truncate(lastResp, 2000)
	if err != nil {
		res.Error = err.Error()
	}
	return res
}

// post 发一次消息请求
func (n *QQNotifier) post(ctx context.Context, path, token string, payload []byte) ([]byte, int, error) {
	cfg := n.GetConfig()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		cfg.APIBase+path, bytes.NewReader(payload))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "QQBot "+token)
	req.Header.Set("X-Union-Appid", cfg.AppID)

	resp, err := n.client.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("QQ 发送请求失败: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	// 5xx / 429 可重试
	if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
		return nil, resp.StatusCode, fmt.Errorf("QQ 服务端 HTTP %d: %s", resp.StatusCode, truncate(string(body), 200))
	}
	// 4xx 里 401 交给上层判断 token；其余直接判定失败
	if resp.StatusCode >= 400 && resp.StatusCode != http.StatusUnauthorized {
		return body, resp.StatusCode, fmt.Errorf("QQ 请求失败 HTTP %d: %s", resp.StatusCode, truncate(string(body), 200))
	}
	return body, resp.StatusCode, nil
}

// isTokenInvalid 判断响应是否表示 access_token 失效
func isTokenInvalid(status int, sr sendResp) bool {
	if status == http.StatusUnauthorized {
		return true
	}
	// 11244 = AccessToken无效或过期（实测）
	return sr.Code == 11244 || sr.ErrCode == 40011027
}

// TestConnection 发一条测试消息（供设置页「发送测试通知」使用）
func (n *QQNotifier) TestConnection(ctx context.Context) ([]Result, error) {
	cfg := n.GetConfig()
	if cfg.AppID == "" || cfg.AppSecret == "" {
		return nil, fmt.Errorf("未配置 AppID 或 AppSecret")
	}
	// 先验证 token，方便设置页直接显示凭据是否有效
	if _, err := n.AccessToken(ctx); err != nil {
		return nil, err
	}
	if len(cfg.Targets) == 0 {
		return nil, fmt.Errorf("未配置接收目标")
	}
	return n.Send(ctx, Message{
		Title:   "🔔 测试通知",
		Content: "这条消息来自直播监控的「发送测试通知」按钮。\n\n如果你收到了它，说明 QQ Bot 配置正确。",
		Type:    "test",
	}), nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "...(truncated)"
}
