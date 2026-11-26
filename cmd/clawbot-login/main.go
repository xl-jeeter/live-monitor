// Command clawbot-login 在没有浏览器的环境（服务器 SSH、容器内）用终端扫码绑定微信 ClawBot。
//
// 用法：
//
//	# 默认读 /data/monitor.db，与 server 共用同一份数据；
//	# 登录成功后 server 下次启动会自动恢复消息监听
//	go run ./cmd/clawbot-login
//
//	# 指定数据库路径
//	go run ./cmd/clawbot-login -db ./data/monitor.db
//
// 也可以直接用已发布的镜像：
//
//	docker exec -it live-monitor /app/live-monitor-clawbot-login
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	weixin "github.com/daemon365/weixin-clawbot"

	"live-monitor/internal/store"
)

func main() {
	dbPath := flag.String("db", envOr("DB_PATH", "/data/monitor.db"), "SQLite 数据库路径（与 server 共用）")
	timeout := flag.Duration("timeout", 8*time.Minute, "等待扫码的总时长")
	flag.Parse()

	log.SetFlags(0)

	// 终端里出二维码需要真实的终端宽度；非 TTY（如管道）时提示用网页版
	if stat, err := os.Stdout.Stat(); err == nil && (stat.Mode()&os.ModeCharDevice) == 0 {
		fmt.Println("提示：当前不是交互式终端，二维码可能显示异常。")
		fmt.Println("如果看不到二维码，请改用网页版：设置页 →「微信扫码绑定」。")
		fmt.Println()
	}

	st, err := store.Open(*dbPath)
	if err != nil {
		log.Fatalf("打开数据库失败: %v", err)
	}
	defer st.Close()
	fmt.Printf("数据库: %s\n", *dbPath)

	// 已有账号时提醒：扫码会覆盖（一个微信号只能绑定 1 个 Bot）
	if old, err := st.GetClawbotAccount(); err == nil {
		fmt.Printf("当前已绑定账号 %s，重新扫码会覆盖它。\n\n", old.AccountID)
	}

	client := weixin.NewClient(weixin.Options{})

	fmt.Println("正在向 iLink 申请登录二维码…")
	fmt.Println("（微信 8.0.70+：设置 → 插件 → ClawBot，用手机微信扫下面的码）")
	fmt.Println()
	fmt.Println("等待扫码…（Ctrl+C 取消）")

	// 直接用 SDK 的交互式登录：它在终端里画二维码（weixin.PrintQRCode），
	// 并在二维码过期时自动刷新重画。
	//
	// SaveDir 传空：账号统一写进下面的 SQLite（含 bot_token），
	// 不再额外落一份明文 JSON，避免凭据散落。
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	loginCtx, loginCancel := context.WithTimeout(ctx, *timeout)
	defer loginCancel()

	acc, err := client.LoginInteractive(loginCtx, weixin.InteractiveLoginOptions{
		Output:  os.Stdout,
		Timeout: *timeout,
	})
	if err != nil {
		if ctx.Err() != nil {
			fmt.Println("\n已取消")
			return
		}
		log.Fatalf("登录失败: %v", err)
	}
	if acc == nil || acc.AccountID == "" {
		log.Fatal("登录未返回有效账号")
	}

	account := &store.ClawbotAccount{
		AccountID: acc.AccountID,
		BotToken:  acc.BotToken,
		BaseURL:   acc.BaseURL,
		UserID:    acc.UserID,
		CreatedAt: store.NowRFC3339(),
	}
	if err := st.SaveClawbotAccount(account); err != nil {
		log.Fatalf("保存账号失败: %v", err)
	}

	fmt.Println()
	fmt.Println("✅ 微信 ClawBot 绑定成功")
	fmt.Printf("   account_id: %s\n", acc.AccountID)
	fmt.Println("   bot_token 已写入数据库（终端不回显）")
	fmt.Println()
	fmt.Println("下一步：")
	fmt.Println("  1. 重启 live-monitor 服务，后台会自动开始监听消息")
	fmt.Println("  2. 在微信里进入 设置 → 插件 → ClawBot，给这个 Bot 发一条消息")
	fmt.Println("  3. 回到网页「设置 → 微信 ClawBot」，把该会话加为推送目标")
}

// envOr 读环境变量，空则返回默认值
func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
