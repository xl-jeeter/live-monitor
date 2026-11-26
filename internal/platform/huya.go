package platform

import (
	"context"
	"encoding/json"
	"fmt"
)

// HuyaParser 虎牙解析器
//
// 单步请求 mp.huya.com 的 profileRoom 接口：
//
//	data.liveStatus: "ON" 直播中 / "OFF" 未开播 / "REPLAY" 回放
//	data.liveData.introduction 标题, data.liveData.totalCount 人气
//	data.profileInfo.nick 主播昵称
type HuyaParser struct {
	HTTP *HTTPClient
}

func (p *HuyaParser) Platform() Platform { return Huya }

type huyaResp struct {
	Status  int    `json:"status"`
	Message string `json:"message"`
	Data    struct {
		LiveStatus  string `json:"liveStatus"`
		ProfileInfo struct {
			Nick      string `json:"nick"`
			Avatar180 string `json:"avatar180"`
			// 部分房间昵称在 profileInfo.nick 缺失时，liveData.nick 兜底
		} `json:"profileInfo"`
		LiveData struct {
			Introduction string `json:"introduction"`
			TotalCount   int64  `json:"totalCount"`
			Nick         string `json:"nick"`
			RoomName     string `json:"roomName"`
		} `json:"liveData"`
	} `json:"data"`
}

func (p *HuyaParser) Fetch(ctx context.Context, roomID string) (Status, error) {
	url := fmt.Sprintf(
		"https://mp.huya.com/cache.php?m=Live&do=profileRoom&roomid=%s&showSecret=1", roomID)
	body, _, _, err := p.HTTP.Do(ctx, Request{
		URL:    url,
		Header: map[string]string{"Referer": "https://www.huya.com/"},
	})
	if err != nil {
		return Status{}, fmt.Errorf("huya profileRoom 请求失败: %w", err)
	}

	var resp huyaResp
	if err := json.Unmarshal(body, &resp); err != nil {
		logParseError(Huya, roomID, "profileRoom", body, err)
		return Status{}, fmt.Errorf("huya profileRoom 响应解析失败: %w", err)
	}
	// 虎牙业务错误：status != 200 或 liveStatus 为空
	if resp.Status != 200 {
		logParseError(Huya, roomID, "profileRoom", body,
			fmt.Errorf("业务状态 %d message=%s", resp.Status, resp.Message))
		return Status{}, fmt.Errorf("huya 返回业务状态 %d: %s", resp.Status, resp.Message)
	}

	st := Status{
		Title:  resp.Data.LiveData.Introduction,
		Anchor: firstNonEmpty(resp.Data.ProfileInfo.Nick, resp.Data.LiveData.Nick),
		Online: humanCount(resp.Data.LiveData.TotalCount),
		Raw:    json.RawMessage(body),
	}
	if st.Title == "" {
		st.Title = resp.Data.LiveData.RoomName
	}

	switch resp.Data.LiveStatus {
	case "ON":
		st.IsLive = true
		st.LiveLabel = LabelLive
	case "REPLAY":
		// 回放等价于不在直播
		st.IsLive = false
		st.LiveLabel = LabelReplay
	case "OFF":
		st.IsLive = false
		st.LiveLabel = LabelOffline
	default:
		// 未知状态（例如房间不存在 / 被隐藏）当未开播，但保留标签便于排查
		st.IsLive = false
		st.LiveLabel = LabelOffline
	}

	return st, nil
}
