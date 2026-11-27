package platform

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// testdata 目录里的 JSON 全部来自真实接口抓包（详见 README「平台接口备忘」）。
// 为了让解析器走本地 mock server，这里用 URL 重写：解析器里的域名被固定，
// 所以测试通过「改写请求的 Host」实现——见 newMockHTTPClient。

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("读取夹具 %s 失败: %v", name, err)
	}
	return b
}

// mockRouter 把「路径前缀」映射到夹具，用于让解析器请求打到本地 server
type mockRouter struct {
	t        *testing.T
	routes   map[string][]byte      // path(不含 query) -> body
	status   map[string]int         // path -> status code
	headers  map[string]http.Header // path -> 额外响应头
	redirect map[string]string      // path -> Location
	seen     []*http.Request        // 记录收到的请求，便于断言
}

func (m *mockRouter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.seen = append(m.seen, r)
	path := r.URL.Path
	for k, v := range m.headers[path] {
		for _, vv := range v {
			w.Header().Add(k, vv)
		}
	}
	if loc, ok := m.redirect[path]; ok {
		http.Redirect(w, r, loc, http.StatusFound)
		return
	}
	code := 200
	if c, ok := m.status[path]; ok {
		code = c
	}
	body, ok := m.routes[path]
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	w.Write(body)
}

// rewriteTransport 把所有出站请求的 Host 改写到本地 mock server，
// 同时保留原始 URL（路径 + query），这样解析器代码不需要为测试改动。
type rewriteTransport struct {
	target string // mock server 的 host:port
	base   http.RoundTripper
}

func (rt *rewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.URL.Scheme = "http"
	clone.URL.Host = rt.target
	// 清空 TLS/Host，交给 http.Transport 处理
	clone.Host = ""
	return rt.base.RoundTrip(clone)
}

// newMockHTTPClient 构造一个把所有请求重定向到 router 的 HTTPClient
func newMockHTTPClient(t *testing.T, router *mockRouter) (*HTTPClient, func()) {
	t.Helper()
	srv := httptest.NewServer(router)
	c := NewSessionClient()
	c.Client.Transport = &rewriteTransport{target: strings.TrimPrefix(srv.URL, "http://"), base: http.DefaultTransport}
	c.retryBackoff = time.Millisecond
	return c, srv.Close
}

// ---------------- B 站 ----------------

func TestBilibiliFetchLive(t *testing.T) {
	router := &mockRouter{
		routes: map[string][]byte{
			"/room/v1/Room/room_init": readFixture(t, "bilibili_room_init.json"),
			"/room/v1/Room/get_info":  readFixture(t, "bilibili_get_info.json"),
			"/live_user/v1/Master/info": []byte(
				`{"code":0,"data":{"info":{"uname":"测试主播"}}}`),
		},
	}
	client, closeFn := newMockHTTPClient(t, router)
	defer closeFn()
	p := &BilibiliParser{HTTP: client}

	st, err := p.Fetch(context.Background(), "1883358196")
	if err != nil {
		t.Fatalf("Fetch 失败: %v", err)
	}
	if !st.IsLive {
		t.Errorf("期望在播，实际 IsLive=false label=%s", st.LiveLabel)
	}
	if st.LiveLabel != LabelLive {
		t.Errorf("期望 label=%s, 实际 %s", LabelLive, st.LiveLabel)
	}
	if st.Title != "LVG vs PV" {
		t.Errorf("标题解析错误: %q", st.Title)
	}
	if st.Anchor != "测试主播" {
		t.Errorf("主播解析错误: %q", st.Anchor)
	}
	if st.LiveTime != "2026-11-26 13:50:24" {
		t.Errorf("开播时间解析错误: %q", st.LiveTime)
	}
	if st.Online == "" {
		t.Errorf("人气为空")
	}
	if len(st.Raw) == 0 {
		t.Errorf("Raw 为空")
	}
}

func TestBilibiliReplayTreatedAsOffline(t *testing.T) {
	// live_status=2 轮播：IsLive 必须为 false，但 label 是「轮播」
	router := &mockRouter{
		routes: map[string][]byte{
			"/room/v1/Room/room_init": readFixture(t, "bilibili_room_init.json"),
			"/room/v1/Room/get_info": []byte(
				`{"code":0,"data":{"room_id":1,"live_status":2,"title":"轮播中","online":10,"live_time":"2026-11-26 10:00:00"}}`),
			"/live_user/v1/Master/info": []byte(`{"code":0,"data":{"info":{"uname":"x"}}}`),
		},
	}
	client, closeFn := newMockHTTPClient(t, router)
	defer closeFn()
	st, err := (&BilibiliParser{HTTP: client}).Fetch(context.Background(), "1")
	if err != nil {
		t.Fatalf("Fetch 失败: %v", err)
	}
	if st.IsLive {
		t.Errorf("轮播状态不应算作在播")
	}
	if st.LiveLabel != LabelReplay {
		t.Errorf("期望 label=%s, 实际 %s", LabelReplay, st.LiveLabel)
	}
}

func TestBilibiliBusinessError(t *testing.T) {
	router := &mockRouter{
		routes: map[string][]byte{
			"/room/v1/Room/room_init": []byte(`{"code":60004,"msg":"房间不存在"}`),
		},
	}
	client, closeFn := newMockHTTPClient(t, router)
	defer closeFn()
	_, err := (&BilibiliParser{HTTP: client}).Fetch(context.Background(), "0")
	if err == nil {
		t.Fatal("期望返回错误，实际 nil")
	}
}

// ---------------- 虎牙 ----------------

func TestHuyaFetchLive(t *testing.T) {
	router := &mockRouter{
		routes: map[string][]byte{
			"/cache.php": readFixture(t, "huya_profile_room_live.json"),
		},
	}
	client, closeFn := newMockHTTPClient(t, router)
	defer closeFn()
	st, err := (&HuyaParser{HTTP: client}).Fetch(context.Background(), "10188")
	if err != nil {
		t.Fatalf("Fetch 失败: %v", err)
	}
	if !st.IsLive || st.LiveLabel != LabelLive {
		t.Errorf("期望直播中，实际 IsLive=%v label=%s", st.IsLive, st.LiveLabel)
	}
	if st.Title != "够爷们" {
		t.Errorf("标题解析错误: %q", st.Title)
	}
	if st.Anchor != "DANK1NG" {
		t.Errorf("主播解析错误: %q", st.Anchor)
	}
	if st.Online != "569.7万" {
		t.Errorf("人气解析错误: %q", st.Online)
	}
}

func TestHuyaOfflineAndReplay(t *testing.T) {
	cases := []struct {
		name      string
		liveState string
		wantLive  bool
		wantLabel string
	}{
		{"offline", "OFF", false, LabelOffline},
		{"replay", "REPLAY", false, LabelReplay},
		{"unknown", "", false, LabelOffline},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"status":200,"data":{"liveStatus":"` + tc.liveState +
				`","profileInfo":{"nick":"n"},"liveData":{"introduction":"t"}}}`
			router := &mockRouter{routes: map[string][]byte{"/cache.php": []byte(body)}}
			client, closeFn := newMockHTTPClient(t, router)
			defer closeFn()
			st, err := (&HuyaParser{HTTP: client}).Fetch(context.Background(), "10188")
			if err != nil {
				t.Fatalf("Fetch 失败: %v", err)
			}
			if st.IsLive != tc.wantLive || st.LiveLabel != tc.wantLabel {
				t.Errorf("期望 live=%v label=%s，实际 live=%v label=%s",
					tc.wantLive, tc.wantLabel, st.IsLive, st.LiveLabel)
			}
		})
	}
}

// ---------------- 斗鱼 ----------------

func TestDouyuFetchLive(t *testing.T) {
	router := &mockRouter{
		routes: map[string][]byte{"/betard/9263298": readFixture(t, "douyu_betard_live.json")},
	}
	client, closeFn := newMockHTTPClient(t, router)
	defer closeFn()
	st, err := (&DouyuParser{HTTP: client}).Fetch(context.Background(), "9263298")
	if err != nil {
		t.Fatalf("Fetch 失败: %v", err)
	}
	if !st.IsLive || st.LiveLabel != LabelLive {
		t.Errorf("期望直播中，实际 IsLive=%v label=%s", st.IsLive, st.LiveLabel)
	}
	if st.Title != "小丑雪国即将返厂！" {
		t.Errorf("标题解析错误: %q", st.Title)
	}
	if st.Anchor != "若若跑的贼快" {
		t.Errorf("主播解析错误: %q", st.Anchor)
	}
	if st.LiveTime != "2026-11-26 00:23:11" {
		t.Errorf("开播时间解析错误: %q", st.LiveTime)
	}
}

func TestDouyuOfflineAndErrors(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		wantErr bool
		want    string
	}{
		{"offline", `{"room":{"room_id":1,"show_status":2,"room_name":"t","nickname":"n"}}`, false, LabelOffline},
		{"biz-error", `{"error":"房间不存在"}`, true, ""},
		{"empty", `{}`, true, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			router := &mockRouter{routes: map[string][]byte{"/betard/1": []byte(tc.body)}}
			client, closeFn := newMockHTTPClient(t, router)
			defer closeFn()
			st, err := (&DouyuParser{HTTP: client}).Fetch(context.Background(), "1")
			if tc.wantErr {
				if err == nil {
					t.Fatal("期望错误，实际 nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("Fetch 失败: %v", err)
			}
			if st.LiveLabel != tc.want {
				t.Errorf("期望 label=%s，实际 %s", tc.want, st.LiveLabel)
			}
		})
	}
}

// ---------------- 抖音 ----------------

func newDouyinTestParser(t *testing.T, router *mockRouter) (*DouyinParser, func()) {
	client, closeFn := newMockHTTPClient(t, router)
	p := NewDouyinParser(client)
	p.cacheTTL = time.Minute
	return p, closeFn
}

// ttwidHeader 构造一个带 ttwid 的落地页响应头
func ttwidHeader(v string) http.Header {
	h := http.Header{}
	h.Add("Set-Cookie", "ttwid="+v+"; Path=/; Domain=.douyin.com; HttpOnly")
	return h
}

func TestDouyinFetchLive(t *testing.T) {
	router := &mockRouter{
		routes: map[string][]byte{
			"/170447729263":            readFixture(t, "douyin_enter_live.json"),
			"/webcast/room/web/enter/": readFixture(t, "douyin_enter_live.json"),
		},
		headers: map[string]http.Header{"/170447729263": ttwidHeader("fake-ttwid")},
	}
	p, closeFn := newDouyinTestParser(t, router)
	defer closeFn()

	st, err := p.Fetch(context.Background(), "170447729263")
	if err != nil {
		t.Fatalf("Fetch 失败: %v", err)
	}
	if !st.IsLive || st.LiveLabel != LabelLive {
		t.Errorf("期望直播中，实际 IsLive=%v label=%s", st.IsLive, st.LiveLabel)
	}
	if st.Title != "本质3300高手接不到单子沦落到一个墨镜上超影（3200以下禁止我）" {
		t.Errorf("标题解析错误: %q", st.Title)
	}
	if st.Anchor == "" {
		t.Errorf("主播昵称为空")
	}

	// 验证第二次调用复用了 ttwid 缓存（不再访问落地页）
	before := len(router.seen)
	if _, err := p.Fetch(context.Background(), "170447729263"); err != nil {
		t.Fatalf("第二次 Fetch 失败: %v", err)
	}
	landingCalls := 0
	for _, r := range router.seen[before:] {
		if r.URL.Path == "/170447729263" {
			landingCalls++
		}
	}
	if landingCalls != 0 {
		t.Errorf("ttwid 缓存未生效，第二次 Fetch 又访问了 %d 次落地页", landingCalls)
	}
}

func TestDouyinEndedRoom(t *testing.T) {
	router := &mockRouter{
		routes: map[string][]byte{
			"/768392702185":            []byte(`<html></html>`),
			"/webcast/room/web/enter/": readFixture(t, "douyin_enter_ended.json"),
		},
		headers: map[string]http.Header{"/768392702185": ttwidHeader("fake-ttwid")},
	}
	p, closeFn := newDouyinTestParser(t, router)
	defer closeFn()
	st, err := p.Fetch(context.Background(), "768392702185")
	if err != nil {
		t.Fatalf("Fetch 失败: %v", err)
	}
	if st.IsLive {
		t.Errorf("已结束（status=4）不应算在播")
	}
	if st.LiveLabel != LabelOffline {
		t.Errorf("期望 label=%s，实际 %s", LabelOffline, st.LiveLabel)
	}
	// Raw 必须保留原始 JSON 便于排查
	if !strings.Contains(string(st.Raw), "\"status\": 4") {
		t.Errorf("Raw 未保留原始响应: %s", string(st.Raw)[:min(200, len(st.Raw))])
	}
}

func TestDouyinTTWIDRefreshOnRiskControl(t *testing.T) {
	// 第一次返回「非 4001038」的风控码 -> 解析器应刷新 ttwid 后重试 -> 第二次成功
	// （4001038 是房间级限制，走「受限」分支不重试，见 TestDouyinRestrictedRoom）
	var apiCalls int
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/12345" {
			w.Header().Add("Set-Cookie", "ttwid=fake-ttwid; Path=/")
			w.Write([]byte("<html></html>"))
			return
		}
		if strings.HasPrefix(r.URL.Path, "/webcast/room/web/enter") {
			apiCalls++
			if apiCalls == 1 {
				// 其它风控码（例如 4006401）：仍按 ttwid 失效处理，刷新重试一次
				w.Write([]byte(`{"status_code":4006401,"data":{"data":[],"user":{"nickname":""},"prompts":"请求异常"}}`))
				return
			}
			w.Write(readFixture(t, "douyin_enter_live.json"))
			return
		}
		http.NotFound(w, r)
	})
	srv2 := httptest.NewServer(handler)
	defer srv2.Close()

	client := NewSessionClient()
	client.Client.Transport = &rewriteTransport{
		target: strings.TrimPrefix(srv2.URL, "http://"), base: http.DefaultTransport}
	client.retryBackoff = time.Millisecond
	p := NewDouyinParser(client)
	p.cacheTTL = time.Minute

	st, err := p.Fetch(context.Background(), "12345")
	if err != nil {
		t.Fatalf("Fetch 失败: %v", err)
	}
	if apiCalls != 2 {
		t.Errorf("期望 webcast 被调用 2 次（风控后刷新 ttwid 重试），实际 %d 次", apiCalls)
	}
	if !st.IsLive {
		t.Errorf("重试后应拿到直播中状态")
	}
}

func TestDouyinMissingTTWID(t *testing.T) {
	router := &mockRouter{
		routes: map[string][]byte{"/999": []byte(`<html></html>`)},
		// 不返回 Set-Cookie
	}
	p, closeFn := newDouyinTestParser(t, router)
	defer closeFn()
	_, err := p.Fetch(context.Background(), "999")
	if err == nil {
		t.Fatal("未拿到 ttwid 时应返回错误")
	}
}

// 部分 CDN 节点只在站点根路径下发 ttwid（实测容器走 IPv6 时就是这样）：
// 落地页没 cookie、首页有 cookie，此时必须能正常取到 ttwid 并继续查状态。
func TestDouyinTTWIDFromRootPage(t *testing.T) {
	router := &mockRouter{
		routes: map[string][]byte{
			"/170447729263":            []byte(`<html>room</html>`),
			"/":                        []byte(`<html>home</html>`),
			"/webcast/room/web/enter/": readFixture(t, "douyin_enter_live.json"),
		},
		headers: map[string]http.Header{
			"/170447729263": nil,                    // 落地页不下发 ttwid
			"/":             ttwidHeader("root-ttw"), // 首页下发
		},
	}
	p, closeFn := newDouyinTestParser(t, router)
	defer closeFn()

	st, err := p.Fetch(context.Background(), "170447729263")
	if err != nil {
		t.Fatalf("应从首页兜底拿到 ttwid，实际失败: %v", err)
	}
	if !st.IsLive {
		t.Errorf("应解析为在播，实际 IsLive=%v", st.IsLive)
	}
}

// 落地页和首页都不给 ttwid 时，走 ttwid 注册接口兜底
func TestDouyinTTWIDViaRegisterFallback(t *testing.T) {
	router := &mockRouter{
		routes: map[string][]byte{
			"/170447729263":            []byte(`<html>room</html>`),
			"/":                        []byte(`<html>home</html>`),
			"/ttwid/union/register/":   []byte(`{"message":"success"}`),
			"/webcast/room/web/enter/": readFixture(t, "douyin_enter_live.json"),
		},
		headers: map[string]http.Header{
			"/ttwid/union/register/": ttwidHeader("reg-ttw"), // 注册接口下发
		},
	}
	p, closeFn := newDouyinTestParser(t, router)
	defer closeFn()

	st, err := p.Fetch(context.Background(), "170447729263")
	if err != nil {
		t.Fatalf("应从注册接口兜底拿到 ttwid，实际失败: %v", err)
	}
	if !st.IsLive {
		t.Errorf("应解析为在播，实际 IsLive=%v", st.IsLive)
	}
}

// 4001038「该内容暂时无法查看」是房间级限制（私密/仅粉丝/审核中），
// 不是我们的故障：应标记为「受限」，不报错、不反复刷 ttwid。
func TestDouyinRestrictedRoom(t *testing.T) {
	router := &mockRouter{
		routes: map[string][]byte{
			"/868790218550": []byte(`<html></html>`),
			"/webcast/room/web/enter/": []byte(
				`{"status_code":4001038,"data":{"data":[],"user":{"nickname":"受限房间"},"prompts":"该内容暂时无法查看"}}`),
		},
		headers: map[string]http.Header{"/868790218550": ttwidHeader("t1")},
	}
	p, closeFn := newDouyinTestParser(t, router)
	defer closeFn()

	st, err := p.Fetch(context.Background(), "868790218550")
	if err != nil {
		t.Fatalf("受限房间不应返回错误: %v", err)
	}
	if st.IsLive {
		t.Error("受限房间不应算作在播")
	}
	if st.LiveLabel != LabelRestricted {
		t.Errorf("标签应为 %q，实际 %q", LabelRestricted, st.LiveLabel)
	}
	// 不应反复请求 webcast（受限不触发 ttwid 重试）
	n := 0
	for _, r := range router.seen {
		if r.URL.Path == "/webcast/room/web/enter/" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("受限房间应只请求 webcast 一次，实际 %d 次", n)
	}
}

func TestExtractTTWIDFromHeader(t *testing.T) {
	h := http.Header{}
	h.Add("Set-Cookie", "UIFID_TEMP=abc; path=/")
	h.Add("Set-Cookie", "ttwid=xyz%7C123; Domain=.douyin.com; Path=/; HttpOnly")
	if got := extractTTWIDFromHeader(h); got != "xyz%7C123" {
		t.Errorf("ttwid 提取错误: %q", got)
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// TestBilibiliCachesRoomAndAnchor 第二轮 Fetch 不应再请求 room_init / Master/info
func TestBilibiliCachesRoomAndAnchor(t *testing.T) {
	router := &mockRouter{
		routes: map[string][]byte{
			"/room/v1/Room/room_init":   readFixture(t, "bilibili_room_init.json"),
			"/room/v1/Room/get_info":    readFixture(t, "bilibili_get_info.json"),
			"/live_user/v1/Master/info": []byte(`{"code":0,"data":{"info":{"uname":"测试主播"}}}`),
		},
	}
	client, closeFn := newMockHTTPClient(t, router)
	defer closeFn()
	p := &BilibiliParser{HTTP: client}

	countPaths := func() map[string]int {
		m := map[string]int{}
		for _, r := range router.seen {
			m[r.URL.Path]++
		}
		return m
	}

	if _, err := p.Fetch(context.Background(), "1883358196"); err != nil {
		t.Fatalf("第一次 Fetch 失败: %v", err)
	}
	first := countPaths()
	if first["/room/v1/Room/room_init"] != 1 || first["/live_user/v1/Master/info"] != 1 {
		t.Fatalf("首轮应请求 room_init 与 Master/info 各 1 次，实际 %v", first)
	}

	if _, err := p.Fetch(context.Background(), "1883358196"); err != nil {
		t.Fatalf("第二次 Fetch 失败: %v", err)
	}
	second := countPaths()
	if second["/room/v1/Room/room_init"] != 1 {
		t.Errorf("room_init 应被缓存，第二轮不应再请求（累计 %d 次）", second["/room/v1/Room/room_init"])
	}
	if second["/live_user/v1/Master/info"] != 1 {
		t.Errorf("主播昵称应被缓存，第二轮不应再请求（累计 %d 次）", second["/live_user/v1/Master/info"])
	}
	// get_info 每轮都要请求（状态会变）
	if second["/room/v1/Room/get_info"] != 2 {
		t.Errorf("get_info 应每轮都请求（累计 2 次），实际 %d", second["/room/v1/Room/get_info"])
	}
}
