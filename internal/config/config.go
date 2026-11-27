// Package config 从环境变量加载运行配置。
//
// 所有环境变量见仓库根目录的 .env.example。
package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// DefaultAdminPassword 默认管理员密码（首次运行提示修改）
const DefaultAdminPassword = "admin123"

// Version 当前版本号。
//
// 1.1.0：新增微信 ClawBot（iLink Bot）通知渠道，QQ 降级为可选渠道。
// 构建时可用 -ldflags "-X main.version=..." 覆盖。
const Version = "1.1.2"

// Config 运行配置
type Config struct {
	// Addr HTTP 监听地址，默认 :8080
	Addr string
	// DBPath SQLite 文件路径，默认 /data/monitor.db
	DBPath string
	// AdminPassword 管理员密码
	AdminPassword string
	// DefaultPassword 是否仍使用默认密码
	DefaultPassword bool
	// QQAPIBase 可选，覆盖 QQ OpenAPI 域名
	QQAPIBase string
}

// Load 读取环境变量
func Load() (*Config, error) {
	c := &Config{
		Addr:          envOr("LISTEN_ADDR", ":8080"),
		DBPath:        envOr("DB_PATH", "/data/monitor.db"),
		AdminPassword: os.Getenv("ADMIN_PASSWORD"),
		QQAPIBase:     strings.TrimSpace(os.Getenv("QQ_API_BASE")),
	}

	if c.AdminPassword == "" {
		c.AdminPassword = DefaultAdminPassword
	}
	// 无论是默认值还是显式设成 admin123，都要在 UI 上提示修改
	c.DefaultPassword = c.AdminPassword == DefaultAdminPassword

	// 允许用 PORT 覆盖端口（部分 PaaS 平台注入该变量）
	if port := os.Getenv("PORT"); port != "" {
		if _, err := strconv.Atoi(port); err != nil {
			return nil, fmt.Errorf("PORT 必须是数字: %q", port)
		}
		host := ""
		if i := strings.LastIndex(c.Addr, ":"); i >= 0 {
			host = c.Addr[:i]
		}
		c.Addr = host + ":" + port
	}

	return c, nil
}

func envOr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}
