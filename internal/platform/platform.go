// Package platform 实现 B 站 / 抖音 / 虎牙 / 斗鱼 四个平台的直播状态查询。
//
// 每个平台都是一个独立的 Parser 实现，统一对外暴露 Fetch(ctx, roomID)。
// 解析器只负责「拿到原始数据 → 解析成 Status」，不做任何重试/调度逻辑，
// 重试在 HTTP 工具层完成，调度在 internal/monitor 里完成。
package platform

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
)

// Platform 平台标识
type Platform string

const (
	Bilibili Platform = "bilibili"
	Douyin   Platform = "douyin"
	Huya     Platform = "huya"
	Douyu    Platform = "douyu"
)

// AllPlatforms 全部受支持的平台，顺序用于 UI 展示
var AllPlatforms = []Platform{Bilibili, Douyin, Huya, Douyu}

// ParsePlatform 把字符串解析成 Platform，非法值返回错误
func ParsePlatform(s string) (Platform, error) {
	p := Platform(strings.ToLower(strings.TrimSpace(s)))
	for _, x := range AllPlatforms {
		if x == p {
			return p, nil
		}
	}
	return "", fmt.Errorf("不支持的平台: %q", s)
}

// DisplayName 平台中文名，用于通知与 UI
func (p Platform) DisplayName() string {
	switch p {
	case Bilibili:
		return "B站"
	case Douyin:
		return "抖音"
	case Huya:
		return "虎牙"
	case Douyu:
		return "斗鱼"
	}
	return string(p)
}

// RoomURL 直播间直链
func (p Platform) RoomURL(roomID string) string {
	switch p {
	case Bilibili:
		return "https://live.bilibili.com/" + roomID
	case Douyin:
		return "https://live.douyin.com/" + roomID
	case Huya:
		return "https://www.huya.com/" + roomID
	case Douyu:
		return "https://www.douyu.com/" + roomID
	}
	return ""
}

// LiveLabel 用于 UI 展示的状态文案：
//   - 直播中     真正在播（IsLive=true）
//   - 轮播       平台返回轮播/回放（IsLive 视为 false）
//   - 未开播     平台明确返回未开播
//
// 解析异常时由上层标记为「检测异常」，不在此处表达。
const (
	LabelLive    = "直播中"
	LabelReplay  = "轮播"
	LabelOffline = "未开播"
	// LabelRestricted 平台对该房间做了访问限制（需登录/仅粉丝可见/审核中等），
	// 监控拿不到任何状态，但这不是我们的故障，不要报成「检测异常」。
	LabelRestricted = "受限"
)

// Status 一次探测的解析结果
type Status struct {
	IsLive    bool            // 是否真正在直播（轮播/回放一律 false）
	LiveLabel string          // 直播中 / 轮播 / 未开播
	Title     string          // 直播间标题
	Anchor    string          // 主播昵称
	LiveTime  string          // 开播时间（尽量为 "2006-01-02 15:04:05" 格式，拿不到则为空）
	Online    string          // 人气/在线人数（拿不到则为空）
	Raw       json.RawMessage // 原始响应，便于排查；不保证一定完整（抖音为精简结构时可为空）
}

// Parser 平台解析器接口
type Parser interface {
	// Fetch 查询一次直播状态。roomID 为用户填写的房间号（各平台含义见各自实现）。
	Fetch(ctx context.Context, roomID string) (Status, error)
	// Platform 返回平台标识
	Platform() Platform
}

// New 按平台创建解析器。client 为 nil 时使用默认 HTTP 客户端。
func New(p Platform, client *HTTPClient) (Parser, error) {
	if client == nil {
		client = NewHTTPClient()
	}
	switch p {
	case Bilibili:
		return &BilibiliParser{HTTP: client}, nil
	case Douyin:
		return NewDouyinParser(client), nil
	case Huya:
		return &HuyaParser{HTTP: client}, nil
	case Douyu:
		return &DouyuParser{HTTP: client}, nil
	}
	return nil, fmt.Errorf("不支持的平台: %q", p)
}

// logParseError 统一记录解析失败，避免任何解析分支 panic 或静默失败。
func logParseError(p Platform, roomID string, stage string, body []byte, err error) {
	// 只截取前 512 字节，避免日志被超大响应刷屏
	snippet := string(body)
	if len(snippet) > 512 {
		snippet = snippet[:512] + "...(truncated)"
	}
	log.Printf("[platform:%s] 房间 %s 在 %s 阶段解析失败: %v; 响应片段: %s", p, roomID, stage, err, snippet)
}
