// Command probe 对四个平台的范例房间各查询一次，用于真机验证解析器。
//
// 它不依赖数据库 / 配置，直接调用 internal/platform。
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"live-monitor/internal/platform"
)

func main() {
	platformsFlag := flag.String("platforms", "bilibili,douyin,huya,douyu", "要探测的平台，逗号分隔")
	bili := flag.String("bilibili", "1883358196", "B站房间号")
	dy := flag.String("douyin", "768392702185", "抖音 web_rid")
	hy := flag.String("huya", "10188", "虎牙房间号")
	do := flag.String("douyu", "9263298", "斗鱼房间号")
	timeout := flag.Duration("timeout", 30*time.Second, "单个平台超时")
	flag.Parse()

	ids := map[platform.Platform]string{
		platform.Bilibili: *bili,
		platform.Douyin:   *dy,
		platform.Huya:     *hy,
		platform.Douyu:    *do,
	}

	var failed bool
	for _, name := range strings.Split(*platformsFlag, ",") {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		p, err := platform.ParsePlatform(name)
		if err != nil {
			fmt.Printf("[%s] 跳过：%v\n", name, err)
			failed = true
			continue
		}

		// 抖音需要 Cookie 会话
		var client *platform.HTTPClient
		if p == platform.Douyin {
			client = platform.NewSessionClient()
		} else {
			client = platform.NewHTTPClient()
		}
		parser, err := platform.New(p, client)
		if err != nil {
			fmt.Printf("[%s] 初始化失败：%v\n", p.DisplayName(), err)
			failed = true
			continue
		}

		ctx, cancel := context.WithTimeout(context.Background(), *timeout)
		start := time.Now()
		st, err := parser.Fetch(ctx, ids[p])
		cancel()
		cost := time.Since(start).Round(time.Millisecond)

		fmt.Printf("\n【%s】房间 %s（%s）\n", p.DisplayName(), ids[p], cost)
		if err != nil {
			fmt.Printf("  结果：❌ 探测失败：%v\n", err)
			failed = true
			continue
		}
		state := "⚫ 未开播"
		switch {
		case st.IsLive:
			state = "🔴 直播中"
		case st.LiveLabel == platform.LabelReplay:
			state = "🟡 轮播/回放"
		}
		fmt.Printf("  结果：%s\n", state)
		fmt.Printf("  标题：%s\n", orDash(st.Title))
		fmt.Printf("  主播：%s\n", orDash(st.Anchor))
		fmt.Printf("  开播：%s\n", orDash(st.LiveTime))
		fmt.Printf("  人气：%s\n", orDash(st.Online))
	}

	fmt.Println()
	if failed {
		os.Exit(1)
	}
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
