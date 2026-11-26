// Command server 启动直播监控服务。
package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"live-monitor/internal/clawbot"
	"live-monitor/internal/config"
	"live-monitor/internal/monitor"
	"live-monitor/internal/notify"
	"live-monitor/internal/platform"
	"live-monitor/internal/store"
	"live-monitor/internal/web"
)

// version 版本号（构建时可通过 -ldflags 覆盖）
var version = config.Version

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("")

	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("配置错误: %v", err)
	}

	if cfg.DefaultPassword {
		log.Printf("⚠️  你正在使用默认管理员密码 admin123，请通过环境变量 ADMIN_PASSWORD 修改！")
	}

	// ---- 数据库 ----
	st, err := store.Open(cfg.DBPath)
	if err != nil {
		log.Fatalf("初始化数据库失败: %v", err)
	}
	defer st.Close()
	log.Printf("数据库: %s", cfg.DBPath)

	// ---- 通知 ----
	settings, err := st.GetSettings()
	if err != nil {
		log.Fatalf("读取设置失败: %v", err)
	}
	sender := notify.NewMultiSender(notify.ConfigFromSettings(settings, cfg.QQAPIBase))
	// 微信渠道需要 store（账号 / 联系人 / context_token），在这里注入
	sender.SetClawbotNotifier(notify.NewClawbotNotifier(st, nil))
	log.Printf("通知渠道: %s", sender.Describe())

	// ---- 监控调度 ----
	parserFactory := func(p platform.Platform) (platform.Parser, error) {
		// 抖音需要 Cookie 会话（ttwid），其余平台共享普通客户端即可
		if p == platform.Douyin {
			return platform.New(p, platform.NewSessionClient())
		}
		return platform.New(p, platform.NewHTTPClient())
	}

	mon := monitor.New(st, parserFactory, sender)

	// ---- Web ----
	hub := web.NewSSEHub()
	mon.SetBroadcaster(hub)

	secret, err := st.GetOrCreateSecret()
	if err != nil {
		log.Fatalf("初始化会话密钥失败: %v", err)
	}
	session := web.NewSessionManager(secret)

	srv := web.NewServer(st, mon, hub, session, web.Config{
		AdminPassword:   cfg.AdminPassword,
		DefaultPassword: cfg.DefaultPassword,
		Version:         version,
	})
	if cfg.QQAPIBase != "" {
		srv.SetQQAPIBase(cfg.QQAPIBase)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// ---- 微信 ClawBot（扫码登录 + 联系人长轮询）----
	// 放在 ctx 创建之后：长轮询会跟随 ctx 一起退出
	clawMgr := clawbot.NewManager(st, cfg.DBPath)
	clawMgr.Start(ctx)
	srv.SetClawbotManager(clawMgr)

	if err := mon.Start(ctx); err != nil {
		log.Fatalf("启动监控调度失败: %v", err)
	}
	log.Printf("监控已启动，轮询间隔 %d 秒", mon.Interval())

	// 设置页保存后立即热重载通知器与轮询间隔
	srv.SetSender(sender)
	reload := func(why string) error {
		s2, err := st.GetSettings()
		if err != nil {
			log.Printf("重新读取设置失败: %v", err)
			return err
		}
		sender.Update(notify.ConfigFromSettings(s2, cfg.QQAPIBase))
		mon.SetInterval(s2.PollInterval)
		log.Printf("设置已重载（%s）: %s，轮询 %d 秒", why, sender.Describe(), mon.Interval())
		return nil
	}
	srv.SetOnSettingsSaved(func() { _ = reload("设置页保存") })
	// 微信登录状态 / 推送目标变化不走设置页，单独触发一次重载
	srv.SetNotifierReload(func() error { return reload("微信 ClawBot 变更") })

	go watchSettings(ctx, st, sender, mon, cfg.QQAPIBase)

	httpSrv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      0, // SSE 长连接不能设 WriteTimeout
		IdleTimeout:       120 * time.Second,
	}

	go func() {
		log.Printf("HTTP 服务已启动: http://%s", cfg.Addr)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("HTTP 服务启动失败: %v", err)
		}
	}()

	// ---- 优雅退出 ----
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	sig := <-sigCh
	log.Printf("收到信号 %s，正在退出…", sig)

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()
	_ = httpSrv.Shutdown(shutdownCtx)

	clawMgr.StopMonitor()
	mon.Stop()
	cancel()
	log.Printf("已退出")
}

// watchSettings 每 3 秒检查一次设置是否变化（updated_at 变了就重载）。
// 这样 web 层不必知道通知器的存在，减少耦合。
func watchSettings(ctx context.Context, st *store.Store, sender *notify.MultiSender,
	mon *monitor.Monitor, qqBase string) {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()

	var lastUpdated string
	if s, err := st.GetSettings(); err == nil {
		lastUpdated = s.UpdatedAt
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s, err := st.GetSettings()
			if err != nil {
				continue
			}
			if s.UpdatedAt == lastUpdated {
				continue
			}
			lastUpdated = s.UpdatedAt
			sender.Update(notify.ConfigFromSettings(s, qqBase))
			mon.SetInterval(s.PollInterval)
			log.Printf("设置已重载: %s，轮询 %d 秒", sender.Describe(), mon.Interval())
		}
	}
}
