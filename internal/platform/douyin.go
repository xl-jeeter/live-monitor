package platform

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// DouyinParser 抖音解析器
//
// 抖音 webcast 接口需要 ttwid Cookie，流程：
//  1. GET https://live.douyin.com/{webRid} 从 Set-Cookie 里拿 ttwid
//  2. 带 ttwid 调 webcast/room/web/enter 接口
//
// ttwid 缓存 30 分钟。接口返回空 data / 403 时，强制刷新 ttwid 后重试一次。
// data.data 为空数组时按「未开播」处理，但完整原始 JSON 会保留在 Raw 里便于排查。
type DouyinParser struct {
	HTTP *HTTPClient

	// ttwid 缓存，所有房间共享（ttwid 是设备级 Cookie，与房间无关）
	mu          sync.Mutex
	ttwid       string
	ttwidExpiry time.Time

	// cacheTTL ttwid 缓存时长，测试里可调小
	cacheTTL time.Duration
}

// NewDouyinParser 创建抖音解析器。传入的 client 会被用于所有请求；
// 抖音需要 Cookie 会话，调用方应传入 NewSessionClient() 创建的客户端。
func NewDouyinParser(client *HTTPClient) *DouyinParser {
	return &DouyinParser{
		HTTP:     client,
		cacheTTL: 30 * time.Minute,
	}
}

func (p *DouyinParser) Platform() Platform { return Douyin }

// douyinEnterResp webcast enter 响应（只声明用到的字段）
type douyinEnterResp struct {
	StatusCode int `json:"status_code"`
	Data       struct {
		Data []struct {
			IDStr         string `json:"id_str"`
			Status        int    `json:"status"` // 2=直播中, 4=已结束
			Title         string `json:"title"`
			UserCountStr  string `json:"user_count_str"`
			RoomViewStats struct {
				UserCountStr string `json:"user_count_str"`
			} `json:"room_view_stats"`
		} `json:"data"`
		User struct {
			Nickname string `json:"nickname"`
		} `json:"user"`
	} `json:"data"`
	// 部分风控响应会把错误信息放在 data.prompts
	Extra struct {
		Now int64 `json:"now"`
	} `json:"extra"`
}

func (p *DouyinParser) Fetch(ctx context.Context, roomID string) (Status, error) {
	// 第一次尝试：使用缓存（或新获取）的 ttwid
	st, err := p.fetchOnce(ctx, roomID)
	if err == nil {
		return st, nil
	}

	// 判断是否需要刷新 ttwid 重试：只有 ttwid 相关失败才重试，
	// 网络类错误已经在 HTTP 层重试过了。
	if !isDouyinTTWIDError(err) {
		return Status{}, err
	}

	p.invalidateTTWID()
	st, err2 := p.fetchOnce(ctx, roomID)
	if err2 != nil {
		return Status{}, fmt.Errorf("抖音刷新 ttwid 后仍失败: %w", err2)
	}
	return st, nil
}

// douyinErr 标记需要刷新 ttwid 的错误
type douyinErr struct {
	msg       string
	needTTWID bool
}

func (e *douyinErr) Error() string { return e.msg }

func isDouyinTTWIDError(err error) bool {
	var de *douyinErr
	if ok := asDouyinErr(err, &de); ok {
		return de.needTTWID
	}
	return false
}

func asDouyinErr(err error, target **douyinErr) bool {
	for err != nil {
		if de, ok := err.(*douyinErr); ok {
			*target = de
			return true
		}
		type unwrapper interface{ Unwrap() error }
		u, ok := err.(unwrapper)
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

func (p *DouyinParser) fetchOnce(ctx context.Context, roomID string) (Status, error) {
	ttwid, err := p.getTTWID(ctx, roomID)
	if err != nil {
		return Status{}, err
	}

	apiURL := fmt.Sprintf(
		"https://live.douyin.com/webcast/room/web/enter/?aid=6383&app_name=douyin_web&live_id=1"+
			"&device_platform=web&language=zh-CN&enter_from=web_live&cookie_enabled=true"+
			"&screen_width=1920&screen_height=1080&browser_language=zh-CN&browser_platform=Win32"+
			"&browser_name=Chrome&browser_version=120.0.0.0&web_rid=%s", url.QueryEscape(roomID))

	body, statusCode, _, err := p.HTTP.Do(ctx, Request{
		URL: apiURL,
		Header: map[string]string{
			"Cookie":  "ttwid=" + ttwid,
			"Referer": "https://live.douyin.com/",
		},
	})
	if err != nil {
		// 403 通常意味着 ttwid 失效
		if statusCode == http.StatusForbidden {
			return Status{}, &douyinErr{msg: "webcast 接口返回 403（ttwid 可能失效）", needTTWID: true}
		}
		return Status{}, fmt.Errorf("抖音 webcast 请求失败: %w", err)
	}

	var resp douyinEnterResp
	if err := json.Unmarshal(body, &resp); err != nil {
		logParseError(Douyin, roomID, "webcast_enter", body, err)
		return Status{}, fmt.Errorf("抖音 webcast 响应解析失败: %w", err)
	}

	// 业务风控码：
	//   4001038 = 该内容暂时无法查看。实测这是「房间级」限制（私密直播间、仅粉丝可见、
	//             内容审核中等），换个 ttwid 也没用，页面 HTML 里同样是这句提示。
	//             这类房间监控拿不到状态，直接标记为「受限」，不算检测失败。
	//   其它非 0 码仍按 ttwid 失效处理（刷新一次再试）。
	if resp.StatusCode == 4001038 {
		return Status{
			IsLive:    false,
			LiveLabel: LabelRestricted,
			Anchor:    resp.Data.User.Nickname,
			Raw:       json.RawMessage(body),
		}, nil
	}
	if resp.StatusCode != 0 {
		logParseError(Douyin, roomID, "webcast_enter", body,
			fmt.Errorf("status_code=%d", resp.StatusCode))
		return Status{}, &douyinErr{
			msg:       fmt.Sprintf("抖音返回 status_code=%d", resp.StatusCode),
			needTTWID: true,
		}
	}

	st := Status{
		Anchor: resp.Data.User.Nickname,
		Raw:    json.RawMessage(body),
	}

	if len(resp.Data.Data) == 0 {
		// 房间未开播/已下播，Raw 里保留完整 JSON 便于排查
		st.IsLive = false
		st.LiveLabel = LabelOffline
		return st, nil
	}

	room := resp.Data.Data[0]
	st.Title = room.Title
	st.Online = humanCountStr(firstNonEmpty(room.RoomViewStats.UserCountStr, room.UserCountStr))

	switch room.Status {
	case 2:
		st.IsLive = true
		st.LiveLabel = LabelLive
	default:
		// status=4 已结束；其他未知状态一律按未开播处理，避免误报开播
		st.IsLive = false
		st.LiveLabel = LabelOffline
	}

	return st, nil
}

// getTTWID 返回当前可用的 ttwid，必要时（过期/为空）重新获取
func (p *DouyinParser) getTTWID(ctx context.Context, roomID string) (string, error) {
	p.mu.Lock()
	if p.ttwid != "" && time.Now().Before(p.ttwidExpiry) {
		v := p.ttwid
		p.mu.Unlock()
		return v, nil
	}
	p.mu.Unlock()

	// 获取锁外做网络请求，避免阻塞其他房间；允许并发请求重复获取，代价可接受
	ttwid, expiry, err := p.fetchTTWID(ctx, roomID)
	if err != nil {
		return "", err
	}

	p.mu.Lock()
	p.ttwid = ttwid
	p.ttwidExpiry = expiry
	p.mu.Unlock()
	return ttwid, nil
}

func (p *DouyinParser) invalidateTTWID() {
	p.mu.Lock()
	p.ttwid = ""
	p.ttwidExpiry = time.Time{}
	p.mu.Unlock()
}

// fetchTTWID 访问直播间落地页，从 Set-Cookie 中提取 ttwid
func (p *DouyinParser) fetchTTWID(ctx context.Context, roomID string) (string, time.Time, error) {
	landing := fmt.Sprintf("https://live.douyin.com/%s", url.PathEscape(roomID))
	// 抖音的 ttwid 下发位置因 CDN 节点而异：
	//   - 多数节点在「直播间落地页」的 Set-Cookie 里下发
	//   - 部分节点（尤其走 IPv6 的）只在站点根路径下发
	// 所以两个都试，拿到就返回。
	candidates := []string{
		landing,
		"https://live.douyin.com/",
	}
	var lastErr error
	for _, u := range candidates {
		_, _, header, err := p.HTTP.Do(ctx, Request{
			URL:    u,
			Header: map[string]string{"Accept": "text/html,application/xhtml+xml"},
		})
		if err != nil {
			lastErr = err
			continue
		}

		// 优先从 Set-Cookie 里找 ttwid；HttpOnly 的 ttwid 不一定每次下发，
		// 也兜底从 CookieJar 里读。
		if v := extractTTWID(header, p.HTTP.Client, u); v != "" {
			return v, time.Now().Add(p.cacheTTL), nil
		}
	}

	// 最后兜底：ttwid 注册接口（不依赖落地页，任何节点都可用）
	if v, err := p.registerTTWID(ctx); err == nil && v != "" {
		return v, time.Now().Add(p.cacheTTL), nil
	} else if err != nil && lastErr == nil {
		lastErr = err
	}

	if lastErr != nil {
		return "", time.Time{}, fmt.Errorf("抖音获取 ttwid 失败（落地页/首页/注册接口均未取到）: %w", lastErr)
	}
	return "", time.Time{}, fmt.Errorf("抖音获取 ttwid 失败（落地页/首页/注册接口均未返回 ttwid Cookie）")
}

// extractTTWID 先看响应头 Set-Cookie，再看 CookieJar
func extractTTWID(h http.Header, client *http.Client, rawURL string) string {
	if v := extractTTWIDFromHeader(h); v != "" {
		return v
	}
	if client != nil && client.Jar != nil {
		if u, err := url.Parse(rawURL); err == nil {
			for _, c := range client.Jar.Cookies(u) {
				if c.Name == "ttwid" {
					return c.Value
				}
			}
		}
	}
	return ""
}

// registerTTWID 通过字节的 ttwid 注册接口拿一个设备级 ttwid。
// 落地页偶尔被风控降级（只给验证页、不下发 Cookie）时用这条兜底。
func (p *DouyinParser) registerTTWID(ctx context.Context) (string, error) {
	body := []byte(`{"region":"cn","aid":1768,"needFid":false,"service":"www.ixigua.com","migrate_info":{"ticket":"","source":"node"},"cbUrlProtocol":"https","union":true}`)
	_, _, header, err := p.HTTP.Do(ctx, Request{
		Method: "POST",
		URL:    "https://ttwid.bytedance.com/ttwid/union/register/",
		Header: map[string]string{
			"Content-Type": "application/json",
			"Accept":       "application/json",
		},
		Body: body,
	})
	if err != nil {
		return "", fmt.Errorf("ttwid 注册接口请求失败: %w", err)
	}
	if v := extractTTWIDFromHeader(header); v != "" {
		return v, nil
	}
	return "", fmt.Errorf("ttwid 注册接口未返回 ttwid")
}

// extractTTWIDFromHeader 从响应头里提取 ttwid
func extractTTWIDFromHeader(h http.Header) string {
	if h == nil {
		return ""
	}
	for _, line := range h.Values("Set-Cookie") {
		parts := strings.Split(line, ";")
		if len(parts) == 0 {
			continue
		}
		kv := strings.SplitN(strings.TrimSpace(parts[0]), "=", 2)
		if len(kv) == 2 && kv[0] == "ttwid" {
			return kv[1]
		}
	}
	return ""
}
