package web

import (
	"log"
	"net/http"
)

// pageLogin 登录页。已登录用户直接跳回监控页。
func (s *Server) pageLogin(w http.ResponseWriter, r *http.Request) {
	if s.isLoggedIn(r) {
		http.Redirect(w, r, "/", http.StatusFound)
		return
	}
	s.serveStatic(w, "login.html")
}

// pageApp 监控页 / 设置页（前端路由）。
// 未登录时返回登录页而不是重定向，这样 URL 保持不变，登录后前端可以回跳。
func (s *Server) pageApp(w http.ResponseWriter, r *http.Request) {
	// 只允许三个页面路径
	switch r.URL.Path {
	case "/", "/settings", "/login":
	default:
		http.NotFound(w, r)
		return
	}
	if !s.isLoggedIn(r) {
		s.serveStatic(w, "login.html")
		return
	}
	s.serveStatic(w, "app.html")
}

// serveStatic 返回内嵌的静态文件
func (s *Server) serveStatic(w http.ResponseWriter, name string) {
	b, err := staticFS.ReadFile("static/" + name)
	if err != nil {
		log.Printf("[web] 读取内嵌文件 %s 失败: %v", name, err)
		http.Error(w, "页面不存在", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// HTML 不缓存，保证升级后立即生效；静态 CSS/JS 走 /static/ 有独立缓存策略
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(b)
}
