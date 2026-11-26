package platform

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"
)

// BilibiliParser B 站解析器
//
// 两步：
//  1. room_init 把短号/靓号转成真实房间号（room_id），顺带拿到 live_status
//  2. get_info 拿房间详情
//
// 注意：live_status=2 表示轮播/录播，业务上视为「未开播」，但 LiveLabel 显示「轮播」。
type BilibiliParser struct {
	HTTP *HTTPClient

	// 主播昵称几乎不变，缓存 10 分钟，避免每次轮询都多打一次接口。
	// room_init 的短号→真实房间号映射同样缓存。
	mu        sync.Mutex
	anchorTTL map[int64]cachedAnchor // key: uid
	roomTTL   map[string]cachedRoom  // key: 用户输入的 roomID

	anchorCacheTTL time.Duration
}

func (p *BilibiliParser) Platform() Platform { return Bilibili }

// cachedAnchor 主播昵称缓存项
type cachedAnchor struct {
	name    string
	expires time.Time
}

// cachedRoom 真实房间号缓存项
type cachedRoom struct {
	realID  int64
	expires time.Time
}

// defaultAnchorCacheTTL 昵称/房间号缓存时长
const defaultAnchorCacheTTL = 10 * time.Minute

// biliRoomInitResp room_init 响应
type biliRoomInitResp struct {
	Code int `json:"code"`
	Data struct {
		RoomID     int64 `json:"room_id"`
		ShortID    int64 `json:"short_id"`
		LiveStatus int   `json:"live_status"`
	} `json:"data"`
}

// biliGetInfoResp get_info 响应（只声明用到的字段）
type biliGetInfoResp struct {
	Code int    `json:"code"`
	Msg  string `json:"msg"`
	Data struct {
		RoomID     int64  `json:"room_id"`
		LiveStatus int    `json:"live_status"`
		Title      string `json:"title"`
		Online     int64  `json:"online"`
		LiveTime   string `json:"live_time"` // "2026-11-26 13:50:24"
		UID        int64  `json:"uid"`
	} `json:"data"`
}

func (p *BilibiliParser) Fetch(ctx context.Context, roomID string) (Status, error) {
	p.mu.Lock()
	if p.anchorTTL == nil {
		p.anchorTTL = map[int64]cachedAnchor{}
		p.roomTTL = map[string]cachedRoom{}
	}
	if p.anchorCacheTTL == 0 {
		p.anchorCacheTTL = defaultAnchorCacheTTL
	}
	p.mu.Unlock()

	headers := map[string]string{
		"Referer": "https://live.bilibili.com/",
		"Origin":  "https://live.bilibili.com",
	}

	// ---- 第一步：短号转真实房间号（带缓存）----
	realRoomID, err := p.resolveRoomID(ctx, roomID, headers)
	if err != nil {
		return Status{}, err
	}

	// ---- 第二步：取房间详情 ----
	infoURL := fmt.Sprintf("https://api.live.bilibili.com/room/v1/Room/get_info?room_id=%d", realRoomID)
	body, _, _, err := p.HTTP.Do(ctx, Request{URL: infoURL, Header: headers})
	if err != nil {
		return Status{}, fmt.Errorf("bilibili get_info 请求失败: %w", err)
	}

	var info biliGetInfoResp
	if err := json.Unmarshal(body, &info); err != nil {
		logParseError(Bilibili, roomID, "get_info", body, err)
		return Status{}, fmt.Errorf("bilibili get_info 响应解析失败: %w", err)
	}
	if info.Code != 0 {
		logParseError(Bilibili, roomID, "get_info", body, fmt.Errorf("业务码 %d msg=%s", info.Code, info.Msg))
		return Status{}, fmt.Errorf("bilibili get_info 返回错误码 %d: %s", info.Code, info.Msg)
	}

	st := Status{
		Title:  info.Data.Title,
		Online: humanCount(info.Data.Online),
		Raw:    json.RawMessage(body),
	}

	// live_time 是本地时间字符串（北京时间），直接用
	st.LiveTime = normalizeLiveTime(info.Data.LiveTime)

	switch info.Data.LiveStatus {
	case 1:
		st.IsLive = true
		st.LiveLabel = LabelLive
	case 2:
		st.IsLive = false
		st.LiveLabel = LabelReplay
	default: // 0 以及未知值
		st.IsLive = false
		st.LiveLabel = LabelOffline
	}

	// 主播昵称：get_info 里没有 anchor_info（实测），单独查一次并缓存 10 分钟
	if name, err := p.anchorName(ctx, info.Data.UID); err == nil && name != "" {
		st.Anchor = name
	} else if err != nil {
		// 只记录日志，不影响主状态
		logParseError(Bilibili, roomID, "anchor_info", nil, err)
	}

	return st, nil
}

// resolveRoomID 短号/靓号 → 真实房间号，带 10 分钟缓存。
// 真实房间号基本不变，缓存可以显著减少每个房间每轮的请求数。
func (p *BilibiliParser) resolveRoomID(ctx context.Context, roomID string, headers map[string]string) (int64, error) {
	p.mu.Lock()
	if c, ok := p.roomTTL[roomID]; ok && time.Now().Before(c.expires) {
		p.mu.Unlock()
		return c.realID, nil
	}
	p.mu.Unlock()

	initURL := fmt.Sprintf("https://api.live.bilibili.com/room/v1/Room/room_init?id=%s", roomID)
	body, _, _, err := p.HTTP.Do(ctx, Request{URL: initURL, Header: headers})
	if err != nil {
		return 0, fmt.Errorf("bilibili room_init 请求失败: %w", err)
	}

	var initResp biliRoomInitResp
	if err := json.Unmarshal(body, &initResp); err != nil {
		logParseError(Bilibili, roomID, "room_init", body, err)
		return 0, fmt.Errorf("bilibili room_init 响应解析失败: %w", err)
	}
	if initResp.Code != 0 {
		logParseError(Bilibili, roomID, "room_init", body, fmt.Errorf("业务码 %d", initResp.Code))
		return 0, fmt.Errorf("bilibili room_init 返回错误码 %d", initResp.Code)
	}

	realID := initResp.Data.RoomID
	if realID == 0 {
		// 极少数情况下 room_init 不返回 room_id，退化用原始输入
		realID = parseInt64Safe(roomID)
	}
	if realID > 0 {
		p.mu.Lock()
		p.roomTTL[roomID] = cachedRoom{realID: realID, expires: time.Now().Add(p.anchorCacheTTL)}
		p.mu.Unlock()
	}
	return realID, nil
}

// anchorName 带缓存地获取主播昵称
func (p *BilibiliParser) anchorName(ctx context.Context, uid int64) (string, error) {
	if uid == 0 {
		return "", nil
	}
	p.mu.Lock()
	if c, ok := p.anchorTTL[uid]; ok && time.Now().Before(c.expires) && c.name != "" {
		p.mu.Unlock()
		return c.name, nil
	}
	p.mu.Unlock()

	name, err := p.fetchAnchorName(ctx, uid)
	if err != nil {
		return "", err
	}
	if name != "" {
		p.mu.Lock()
		p.anchorTTL[uid] = cachedAnchor{name: name, expires: time.Now().Add(p.anchorCacheTTL)}
		p.mu.Unlock()
	}
	return name, nil
}

// fetchAnchorName 通过主播 uid 查昵称。
// 官方 get_info 的 anchor_info 不稳定，使用 master/info 接口更可靠。
func (p *BilibiliParser) fetchAnchorName(ctx context.Context, uid int64) (string, error) {
	if uid == 0 {
		return "", nil
	}
	url := fmt.Sprintf("https://api.live.bilibili.com/live_user/v1/Master/info?uid=%d", uid)
	body, _, _, err := p.HTTP.Do(ctx, Request{
		URL:    url,
		Header: map[string]string{"Referer": "https://live.bilibili.com/"},
	})
	if err != nil {
		return "", err
	}
	var resp struct {
		Code int `json:"code"`
		Data struct {
			Info struct {
				Uname string `json:"uname"`
			} `json:"info"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return "", fmt.Errorf("Master/info 解析失败: %w", err)
	}
	if resp.Code != 0 {
		return "", fmt.Errorf("Master/info 返回错误码 %d", resp.Code)
	}
	return resp.Data.Info.Uname, nil
}

// normalizeLiveTime 把 "2026-11-26 13:50:24" 原样返回；平台给空串或零值时返回空
func normalizeLiveTime(s string) string {
	if s == "" || s == "0000-00-00 00:00:00" {
		return ""
	}
	return s
}
