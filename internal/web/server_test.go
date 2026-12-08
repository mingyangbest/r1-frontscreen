package web

// 鉴权路径的测试。2026-10-28 加固的三件事都在这里回归：
//   1. 令牌只认 X-Token 头（?token= 会被访问日志抄走）
//   2. 常量时间比较 + SHA-256 抹平长度差异
//   3. 连续失败 8 次锁 IP 5 分钟

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"r1-toolbox/internal/config"
	"r1-toolbox/internal/hardware"
	"r1-toolbox/internal/monitor"
	"r1-toolbox/internal/screen"
)

func TestTokenEqual(t *testing.T) {
	if !tokenEqual("secret-token", "secret-token") {
		t.Fatal("相同令牌应相等")
	}
	if tokenEqual("secret-token", "wrong-token") {
		t.Fatal("不同令牌不应相等")
	}
	// 长度差异被 SHA-256 抹平：不会 panic、不会相等
	if tokenEqual("secret-token", "x") {
		t.Fatal("长度不同不应相等")
	}
	if tokenEqual("", "secret-token") || tokenEqual("secret-token", "") {
		t.Fatal("空令牌一律拒绝（fail-closed）")
	}
}

func TestAuthGuardLockout(t *testing.T) {
	g := newAuthGuard()

	for i := 0; i < authMaxFails-1; i++ {
		g.fail("10.0.0.1")
	}
	if !g.allow("10.0.0.1") {
		t.Fatal("未达阈值不应锁定")
	}
	g.fail("10.0.0.1") // 第 8 次
	if g.allow("10.0.0.1") {
		t.Fatal("连续失败 8 次后应锁定")
	}
	if !g.allow("10.0.0.2") {
		t.Fatal("其他 IP 不应被牵连")
	}
	g.reset("10.0.0.1")
	if !g.allow("10.0.0.1") {
		t.Fatal("reset 后应放行")
	}
}

// newTestServer 搭一个完整 Server（临时背光文件 + 临时配置 + 零值监控）
func newTestServer(t *testing.T, token string) (*Server, *config.Store) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	bright := hardware.NewBrightnessController(t.TempDir()+"/brightness", 0, 36000)
	store, err := config.NewStore(t.TempDir() + "/config.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Update(func(c *config.Config) {
		// token 非空视为"显式启用鉴权"，与真实配置里 auth/token 的搭配一致
		c.Web.Auth = token != ""
		c.Web.Token = token
	}); err != nil {
		t.Fatal(err)
	}
	mon := monitor.NewSystemMonitor()
	fan := hardware.NewFanController()
	scr := screen.New(bright, 36000, 0, nil, nil, nil)
	return NewServer(mon, fan, hardware.NewRGBController(), bright, store, scr), store
}

func TestAPIRequiresTokenHeader(t *testing.T) {
	s, _ := newTestServer(t, "GOODTOKEN")

	do := func(chooseToken string) int {
		req := httptest.NewRequest("GET", "/api/status", nil)
		if chooseToken != "" {
			req.Header.Set("X-Token", chooseToken)
		}
		w := httptest.NewRecorder()
		s.router.ServeHTTP(w, req)
		return w.Code
	}

	if code := do(""); code != http.StatusUnauthorized {
		t.Fatalf("无令牌应 401，got %d", code)
	}
	if code := do("BADTOKEN"); code != http.StatusUnauthorized {
		t.Fatalf("错令牌应 401，got %d", code)
	}
	if code := do("GOODTOKEN"); code != http.StatusOK {
		t.Fatalf("对令牌应 200，got %d", code)
	}
}

// TestQueryTokenRejected 旧版允许 ?token=，那是把令牌抄进访问日志。
// 现在必须拒绝 —— 回归测试。
func TestQueryTokenRejected(t *testing.T) {
	s, _ := newTestServer(t, "GOODTOKEN")

	req := httptest.NewRequest("GET", "/api/status?token=GOODTOKEN", nil)
	w := httptest.NewRecorder()
	s.router.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("?token= 传递必须被拒绝（日志泄漏），got %d", w.Code)
	}
}

// TestOpenWhenAuthOff 未启用鉴权时按「免登录」放行。
// 这是 2026-12-05 洋哥定的默认流程：装好、打开后台、直接看信息，
// 不再要求用户先去配置文件里找令牌。
func TestOpenWhenAuthOff(t *testing.T) {
	s, _ := newTestServer(t, "")

	req := httptest.NewRequest("GET", "/api/status", nil)
	w := httptest.NewRecorder()
	s.router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("未启用鉴权时应免登录放行，got %d", w.Code)
	}
}

// TestAuthOffIgnoresStaleToken 旧版本会往配置里自动塞 token。
// 升级后 auth=false，这些残留值必须被忽略 —— 否则老用户仍会被
// 「请输入令牌」挡住，正是本次要解决的问题。
func TestAuthOffIgnoresStaleToken(t *testing.T) {
	s, store := newTestServer(t, "")
	if err := store.Update(func(c *config.Config) {
		c.Web.Auth = false
		c.Web.Token = "LEGACY8X" // 旧版自动生成留下的值
	}); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest("GET", "/api/status", nil)
	w := httptest.NewRecorder()
	s.router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("auth=false 时残留令牌应被忽略，got %d", w.Code)
	}
}

// TestAuthOnWithoutTokenRejects 开了鉴权却没设令牌 = 配置错误，
// 必须 fail-closed，不能变成"以为有保护、其实谁都能进"。
func TestAuthOnWithoutTokenRejects(t *testing.T) {
	s, store := newTestServer(t, "")
	if err := store.Update(func(c *config.Config) {
		c.Web.Auth = true
		c.Web.Token = ""
	}); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest("GET", "/api/status", nil)
	w := httptest.NewRecorder()
	s.router.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("auth=true 且 token 为空应拒绝，got %d", w.Code)
	}
}

// TestIndexTokenBootstrapConditional 令牌引导脚本只该在真的启用令牌时出现：
// 免登录部署里连这段 JS 都不下发，前端就没有机会弹「首次使用」。
func TestIndexTokenBootstrapConditional(t *testing.T) {
	get := func(s *Server) string {
		req := httptest.NewRequest("GET", "/", nil)
		w := httptest.NewRecorder()
		s.router.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("首页应 200，got %d", w.Code)
		}
		return w.Body.String()
	}

	open, _ := newTestServer(t, "")
	if body := get(open); strings.Contains(body, "r1tb_token") ||
		strings.Contains(body, "面板已启用令牌保护") {
		t.Fatal("免登录模式不应注入令牌拦截脚本")
	}

	locked, _ := newTestServer(t, "GOODTOKEN")
	if body := get(locked); !strings.Contains(body, "r1tb_token") {
		t.Fatal("启用令牌时必须注入引导脚本")
	}
}

// TestAuthGuardLocksRequests 锁定期内连对令牌也拒绝。
func TestAuthGuardLocksRequests(t *testing.T) {
	s, _ := newTestServer(t, "GOODTOKEN")

	// 错 8 次 → IP 被锁
	for i := 0; i < authMaxFails; i++ {
		req := httptest.NewRequest("GET", "/api/status", nil)
		req.Header.Set("X-Token", "WRONG")
		w := httptest.NewRecorder()
		s.router.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("错令牌应 401，got %d", w.Code)
		}
	}
	// 换对令牌也进不来（IP 锁定中）
	req := httptest.NewRequest("GET", "/api/status", nil)
	req.Header.Set("X-Token", "GOODTOKEN")
	w := httptest.NewRecorder()
	s.router.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("锁定期内对令牌也应 401，got %d", w.Code)
	}
}

// TestForwardedForCannotBypassLockout 伪造 X-Forwarded-For 不能绕过 IP 锁定。
//
// gin 默认 ForwardedByClientIP=true 且信任所有代理，c.ClientIP() 会采信这个头。
// 不关掉的话，每次请求换一个假 IP 就能无限试令牌，"8 次锁 5 分钟"形同虚设。
// 这里让每次请求带不同的假 XFF，但 RemoteAddr 固定，锁定必须按 RemoteAddr 生效。
func TestForwardedForCannotBypassLockout(t *testing.T) {
	s, _ := newTestServer(t, "GOODTOKEN")

	send := func(token, fakeIP string) int {
		req := httptest.NewRequest("GET", "/api/status", nil)
		req.RemoteAddr = "192.0.2.9:4321"
		req.Header.Set("X-Token", token)
		req.Header.Set("X-Forwarded-For", fakeIP)
		w := httptest.NewRecorder()
		s.router.ServeHTTP(w, req)
		return w.Code
	}

	for i := 0; i < authMaxFails; i++ {
		if code := send("WRONG", fmt.Sprintf("198.51.100.%d", i)); code != http.StatusUnauthorized {
			t.Fatalf("错令牌应 401，got %d", code)
		}
	}
	// 换一个假 XFF + 正确令牌：按旧行为会以新 IP 重试成功，现在必须仍被锁
	if code := send("GOODTOKEN", "203.0.113.77"); code != http.StatusUnauthorized {
		t.Fatalf("伪造 X-Forwarded-For 绕过了锁定，got %d", code)
	}
}

// TestBodyLimitRejectsOversize 请求体超过上限要拒绝，而不是读进内存再说。
func TestBodyLimitRejectsOversize(t *testing.T) {
	s, _ := newTestServer(t, "GOODTOKEN")

	big := bytes.Repeat([]byte("a"), 2<<20) // 2 MB
	req := httptest.NewRequest("POST", "/api/display", bytes.NewReader(big))
	req.RemoteAddr = "192.0.2.9:4321"
	req.Header.Set("X-Token", "GOODTOKEN")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.router.ServeHTTP(w, req)

	// MaxBytesReader 让 BindJSON 读到错误 → handler 返回 400；
	// 有的版本会先命中 413，两种都算拒绝。
	if w.Code != http.StatusBadRequest && w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("2MB 请求体应被拒，got %d", w.Code)
	}
}

// TestScreenOffThroughControl Web 关屏走统一状态机：IsOff 必须翻转，
// 而不是只写背光（旧实现的状态分裂回归测试）。
func TestScreenOffThroughControl(t *testing.T) {
	s, _ := newTestServer(t, "GOODTOKEN")

	doPost := func(path string) int {
		req := httptest.NewRequest("POST", path, nil)
		req.Header.Set("X-Token", "GOODTOKEN")
		w := httptest.NewRecorder()
		s.router.ServeHTTP(w, req)
		return w.Code
	}

	if code := doPost("/api/screen/off"); code != http.StatusOK {
		t.Fatalf("关屏应 200，got %d", code)
	}
	if !s.screen.IsOff() {
		t.Fatal("Web 关屏后状态机仍是「开」—— 状态分裂复现")
	}
}

// TestAlertsDisableClearsConfig 关闭告警必须一并清空 Bark 与阈值：
// 「说好关了」之后磁盘上不该还留着推送地址和旧阈值。
func TestAlertsDisableClearsConfig(t *testing.T) {
	s, store := newTestServer(t, "")
	if err := store.Update(func(c *config.Config) {
		c.Alerts.Enabled = true
		c.Alerts.BarkURL = "https://api.day.app/KEY"
		c.Alerts.TempWarn, c.Alerts.TempCrit = 90, 100
	}); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest("POST", "/api/alerts/config", strings.NewReader(`{"enabled":false}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("关闭请求应 200，got %d", w.Code)
	}

	got := store.Get().Alerts
	if got.Enabled {
		t.Fatal("应已关闭")
	}
	if got.BarkURL != "" {
		t.Fatalf("Bark 地址应被清空，got %q", got.BarkURL)
	}
	if got.TempWarn != 70 || got.TempCrit != 80 {
		t.Fatalf("阈值应回默认 70/80，got %d/%d", got.TempWarn, got.TempCrit)
	}
}

// TestAlertsTestRejectedWhenDisabled 关闭后不允许再手动发测试推送。
func TestAlertsTestRejectedWhenDisabled(t *testing.T) {
	s, store := newTestServer(t, "")
	if err := store.Update(func(c *config.Config) { c.Alerts.Enabled = false }); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest("POST", "/api/alerts/test", nil)
	w := httptest.NewRecorder()
	s.router.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("告警关闭时测试推送应 400，got %d", w.Code)
	}
}

// TestScreenTimeoutValidation 自动关屏只接受 0（永不）或 60–7200 秒。
func TestScreenTimeoutValidation(t *testing.T) {
	s, _ := newTestServer(t, "")

	post := func(v int) int {
		body := fmt.Sprintf(`{"timeout":%d}`, v)
		req := httptest.NewRequest("POST", "/api/screen/timeout", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.router.ServeHTTP(w, req)
		return w.Code
	}

	for _, bad := range []int{-1, 30, 8000} {
		if code := post(bad); code != http.StatusBadRequest {
			t.Fatalf("timeout=%d 应 400，got %d", bad, code)
		}
	}
	for _, ok := range []int{0, 60, 1800, 7200} {
		if code := post(ok); code != http.StatusOK {
			t.Fatalf("timeout=%d 应 200，got %d", ok, code)
		}
	}
}

// TestScreenTimeoutReadBack 设为「永不关闭」后，读配置必须还是 0。
// 2026-12-08 的现场问题：面板选了永不关闭、刷新又跳回 5 分钟；
// 根因是前端只在点「应用」时才保存，且状态接口不返回该字段。
func TestScreenTimeoutReadBack(t *testing.T) {
	s, _ := newTestServer(t, "")

	req := httptest.NewRequest("POST", "/api/screen/timeout", strings.NewReader(`{"timeout":0}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.router.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("设置 0 应 200，got %d", w.Code)
	}

	req2 := httptest.NewRequest("GET", "/api/config", nil)
	w2 := httptest.NewRecorder()
	s.router.ServeHTTP(w2, req2)
	if w2.Code != http.StatusOK {
		t.Fatalf("读配置应 200，got %d", w2.Code)
	}

	var body struct {
		Screen struct {
			Timeout int `json:"timeout"`
		} `json:"screen"`
	}
	if err := json.Unmarshal(w2.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析配置响应: %v", err)
	}
	if body.Screen.Timeout != 0 {
		t.Fatalf("读回的 timeout 应为 0（永不关闭），got %d", body.Screen.Timeout)
	}
}
