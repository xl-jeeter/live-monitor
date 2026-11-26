package platform

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// beijingZone 北京时间时区，避免容器 UTC 时区导致展示时间差 8 小时
var beijingZone = time.FixedZone("CST", 8*3600)

// DouyuParser 斗鱼解析器
//
// 单步请求 www.douyu.com/betard/{roomId}：
//
//	room.show_status: 1 直播中 / 2 未开播
//	room.room_name 标题, room.nickname 主播, room.owner_avatar 头像
//	room.show_time 开播时间（unix 秒）
//
// 注意：斗鱼对不存在的房间会返回 error 字段而不是 room。
type DouyuParser struct {
	HTTP *HTTPClient
}

func (p *DouyuParser) Platform() Platform { return Douyu }

type douyuResp struct {
	Error string `json:"error"`
	Room  struct {
		RoomID      int64  `json:"room_id"`
		RoomName    string `json:"room_name"`
		Nickname    string `json:"nickname"`
		ShowStatus  int    `json:"show_status"`
		ShowTime    int64  `json:"show_time"`
		OwnerAvatar string `json:"owner_avatar"`
	} `json:"room"`
}

func (p *DouyuParser) Fetch(ctx context.Context, roomID string) (Status, error) {
	url := fmt.Sprintf("https://www.douyu.com/betard/%s", roomID)
	body, _, _, err := p.HTTP.Do(ctx, Request{
		URL:    url,
		Header: map[string]string{"Referer": "https://www.douyu.com/" + roomID},
	})
	if err != nil {
		return Status{}, fmt.Errorf("douyu betard 请求失败: %w", err)
	}

	var resp douyuResp
	if err := json.Unmarshal(body, &resp); err != nil {
		logParseError(Douyu, roomID, "betard", body, err)
		return Status{}, fmt.Errorf("douyu betard 响应解析失败: %w", err)
	}
	if resp.Error != "" && resp.Room.RoomID == 0 {
		logParseError(Douyu, roomID, "betard", body, fmt.Errorf("业务错误 %s", resp.Error))
		return Status{}, fmt.Errorf("douyu 返回业务错误: %s", resp.Error)
	}
	if resp.Room.RoomID == 0 {
		// 极少见：既无 error 也无 room，视为解析失败，便于上层标记「检测异常」
		logParseError(Douyu, roomID, "betard", body, fmt.Errorf("响应中缺少 room 字段"))
		return Status{}, fmt.Errorf("douyu 响应缺少 room 字段")
	}

	st := Status{
		Title:  resp.Room.RoomName,
		Anchor: resp.Room.Nickname,
		Raw:    json.RawMessage(body),
	}

	switch resp.Room.ShowStatus {
	case 1:
		st.IsLive = true
		st.LiveLabel = LabelLive
		if resp.Room.ShowTime > 0 {
			// show_time 是 Unix 秒，统一按北京时间展示（容器默认 UTC 时区）
			st.LiveTime = time.Unix(resp.Room.ShowTime, 0).In(beijingZone).
				Format("2006-01-02 15:04:05")
		}
	case 2:
		st.IsLive = false
		st.LiveLabel = LabelOffline
	default:
		st.IsLive = false
		st.LiveLabel = LabelOffline
	}

	return st, nil
}
