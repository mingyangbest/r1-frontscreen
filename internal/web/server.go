package web

import (
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"r1-toolbox/internal/alerts"
	"r1-toolbox/internal/config"
	"r1-toolbox/internal/diskusage"
	"r1-toolbox/internal/dockerinfo"
	"r1-toolbox/internal/hardware"
	"r1-toolbox/internal/history"
	"r1-toolbox/internal/logx"
	"r1-toolbox/internal/monitor"
	"r1-toolbox/internal/screen"
	"r1-toolbox/internal/selfmon"
)

type Server struct {
	router     *gin.Engine
	monitor    *monitor.SystemMonitor
	fanCtrl    *hardware.FanController
	rgbCtrl    *hardware.RGBController
	brightness *hardware.BrightnessController
	config     *config.Store
	screen     *screen.Control
	guard      *authGuard

	// OnDisplay 显示设置变更后的回调（主程序注入：把改动立刻推到屏幕上）。
	// 为 nil 时只落盘，重启后生效 —— 面板不该因为屏幕没接上就拒绝保存。
	OnDisplay func(config.DisplayConfig)

	// Alerts 告警引擎（nil = 告警功能不可用，接口返回 501）
	Alerts *alerts.Engine
	// Bark 推送器（测试按钮用；正式推送走引擎内部）
	Bark *alerts.Bark

	// History 24 小时指标历史（nil = 未启用，接口返回 501）
	History *history.Store

	// Preview 实时预览：按页名离屏重绘一帧 PNG（主程序注入渲染器闭包）。
	// 为 nil 时 /api/preview 返回 501 —— 预览依赖屏幕在跑，纯 headless
	// 场景（Docker 容器运行）给不了。
	Preview func(page string) ([]byte, error)

	// scanMu 保证磁盘扫描同时只跑一份。du/find 是几十秒到三分钟的同步
	// 长任务，没有互斥时连点几次就有几个进程在扫同一块盘，机械盘会被拖死。
	scanMu sync.Mutex
}

// bodyLimit 限制请求体大小。超限时 MaxBytesReader 会让后续读取返回错误，
// BindJSON 自然收到 400，不需要额外的判断分支。
func bodyLimit(max int64) gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Body != nil {
			c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, max)
		}
		c.Next()
	}
}

// NewServer 组装 Web 面板。
//
// 与旧版的差别（2026-10-28 加固）：
//   - config 由 *config.Config 换成 *config.Store（并发读写收口）
//   - 关屏/开屏/调亮度统一走 *screen.Control（不再直接写背光）
//   - 删掉 /api/background 与 /api/textcolor：新 UI 用内置渐变背景，
//     LoadBackground 是空实现，上传接口等于一个能往 /etc 写文件的洞
func NewServer(mon *monitor.SystemMonitor, fan *hardware.FanController, rgb *hardware.RGBController,
	bright *hardware.BrightnessController, store *config.Store, scr *screen.Control) *Server {

	gin.SetMode(gin.ReleaseMode)
	// 不用 gin.Default()：它的访问日志会把完整 URL（含 query）写进 journal，
	// 而面板令牌过去允许 ?token= 传递 —— 等于把令牌抄进日志。改用自建中间件。
	router := gin.New()

	// 不信任任何反向代理。gin 默认 ForwardedByClientIP=true 且信任 0.0.0.0/0，
	// 也就是 c.ClientIP() 会原样采信请求里的 X-Forwarded-For —— 伪造这个头
	// 就能绕开按 IP 的失败计数（8 次锁 5 分钟形同虚设）。
	// 传 nil 后 ClientIP() 退回 RemoteAddr；将来真要放到反代后面，
	// 应该在配置里列可信代理网段，而不是把这里改回默认值。
	if err := router.SetTrustedProxies(nil); err != nil {
		logx.Printf("【面板】关闭代理信任失败: %v", err)
	}
	router.Use(gin.Recovery())
	// 请求体上限：面板所有接口都是小 JSON，1 MB 足够。没有上限时
	// 一个超大 body 就能让 BindJSON 把内存吃满。
	router.Use(bodyLimit(1 << 20))

	s := &Server{
		router:     router,
		monitor:    mon,
		fanCtrl:    fan,
		rgbCtrl:    rgb,
		brightness: bright,
		config:     store,
		screen:     scr,
		guard:      newAuthGuard(),
	}

	s.setupRoutes()
	return s
}

func (s *Server) setupRoutes() {
	router := s.router

	router.Use(func(c *gin.Context) {
		c.Writer.Header().Set("Cache-Control", "no-cache")
		c.Writer.Header().Set("X-Content-Type-Options", "nosniff")

		// /api/* 全部要求令牌（只认 X-Token 头）。
		// 页面外壳（/ 与 /assets）保持开放 —— 它不含任何数据，
		// 浏览器首次访问时由内嵌脚本引导输入令牌。
		if strings.HasPrefix(c.Request.URL.Path, "/api/") && !s.authorized(c) {
			c.AbortWithStatusJSON(401, gin.H{"error": "unauthorized"})
			return
		}

		start := time.Now()
		c.Next()
		// 只记 method / path / status / 耗时；**不记 query**（防令牌泄漏进日志）
		logx.Debugf("[web] %s %s %d %v", c.Request.Method, c.Request.URL.Path,
			c.Writer.Status(), time.Since(start).Round(time.Millisecond))
	})

	distFS := getDistFS()
	router.GET("/assets/*filepath", func(c *gin.Context) {
		c.FileFromFS(c.Request.URL.Path, distFS)
	})

	router.GET("/", s.handleIndex)
	router.GET("/api/status", s.handleStatus)
	router.GET("/api/config", s.handleConfig)
	router.GET("/api/display", s.handleDisplayGet)
	router.GET("/api/preview", s.handlePreview)
	router.GET("/api/alerts", s.handleAlertsGet)
	router.GET("/api/selfmon", s.handleSelfmon)
	router.GET("/api/history", s.handleHistory)
	router.GET("/api/docker/containers", s.handleDockerList)
	router.GET("/api/docker/logs", s.handleDockerLogs)
	router.GET("/api/disk/volumes", s.handleDiskVolumes)
	router.POST("/api/disk/scan", s.handleDiskScan)
	router.POST("/api/alerts/config", s.handleAlertsConfig)
	router.POST("/api/alerts/test", s.handleAlertsTest)
	router.POST("/api/display", s.handleDisplaySet)
	router.GET("/api/hwmon/scan", s.handleHwmonScan)
	router.POST("/api/brightness", s.handleBrightness)
	router.POST("/api/screen/timeout", s.handleScreenTimeout)
	router.POST("/api/screen/off", s.handleScreenOff)
	router.POST("/api/screen/on", s.handleScreenOn)
	router.POST("/api/rgb", s.handleRGB)
	router.POST("/api/fan", s.handleFan)
	router.POST("/api/fan/curve", s.handleFanCurve)
	router.POST("/api/fan/mapping", s.handleFanMapping)
}

func (s *Server) Run(addr string) error {
	// 以前直接用 router.Run，等于 http.ListenAndServe：读超时、写超时、
	// 空闲超时全是 0（不限），慢连接可以一直占着 goroutine。
	//
	// WriteTimeout 给到 250 秒是因为 /api/disk/scan 同步跑 du(90s)+find(120s)，
	// 最坏 210 秒。其他接口都是毫秒级，用不到这个上限。
	srv := &http.Server{
		Addr:              addr,
		Handler:           s.router,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      250 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	return srv.ListenAndServe()
}

// ------------------------------------------------------------
//  鉴权
// ------------------------------------------------------------

// authorized 校验面板令牌。
//
// 安全细节：
//   - 只接受 X-Token 头。旧版还接受 ?token=，而 query 会被访问日志原样
//     抄进 journal —— 令牌写在 URL 里迟早漏。
//   - 用 SHA-256 后做常量时间比较：直接 == 比较会在第一个不同字节处返回，
//     理论上可被计时攻击逐位试探；先哈希还能顺带抹平长度差异。
//   - 连续失败 8 次锁该 IP 5 分钟，防止局域网里有人挂着字典慢慢试。
func (s *Server) authorized(c *gin.Context) bool {
	cfg := s.config.Get().Web
	if !cfg.Auth {
		// 2026-12-05 洋哥定的默认：装好即用，不要求用户在后台配置令牌。
		// web.auth=false（默认）时忽略 token —— 旧版本自动塞进配置里的
		// 残留令牌也一并失效，升级后不会再把老用户挡在弹窗外。
		return true
	}
	want := cfg.Token
	if want == "" {
		// 开了鉴权却没设令牌：配置错误。这里 fail-closed，避免
		// "以为开了保护、其实谁都能进"——比面板暂时不可用更危险。
		return false
	}
	ip := c.ClientIP()
	if !s.guard.allow(ip) {
		return false
	}
	if tokenEqual(c.GetHeader("X-Token"), want) {
		s.guard.reset(ip)
		return true
	}
	s.guard.fail(ip)
	return false
}

func tokenEqual(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	ha := sha256.Sum256([]byte(a))
	hb := sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(ha[:], hb[:]) == 1
}

// authGuard 按 IP 记失败次数
type authGuard struct {
	mu    sync.Mutex
	fails map[string]*failState
}

type failState struct {
	count int
	until time.Time
}

const (
	authMaxFails = 8
	authLockFor  = 5 * time.Minute
)

func newAuthGuard() *authGuard {
	return &authGuard{fails: map[string]*failState{}}
}

func (g *authGuard) allow(ip string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	st, ok := g.fails[ip]
	if !ok {
		return true
	}
	if time.Now().Before(st.until) {
		return false
	}
	// 锁定期已过，清掉记录重新计数
	if !st.until.IsZero() {
		delete(g.fails, ip)
	}
	return true
}

func (g *authGuard) fail(ip string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	st, ok := g.fails[ip]
	if !ok {
		st = &failState{}
		g.fails[ip] = st
	}
	st.count++
	if st.count >= authMaxFails {
		st.until = time.Now().Add(authLockFor)
		st.count = 0
		logx.Printf("【安全】%s 连续 %d 次令牌错误，已锁定 %v", ip, authMaxFails, authLockFor)
	}
}

func (g *authGuard) reset(ip string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.fails, ip)
}

// tokenBootstrap 注入到 index.html 的 fetch 拦截器：
// 所有请求自动带上 localStorage 里的令牌；收到 401 时弹出输入框
// （令牌见设备屏幕「系统」页），输入成功即重试。
//
// 只在服务端真的配置了 web.token 时才注入 —— 免登录模式下不拦截任何请求，
// 前端自然也不会弹「首次使用」的框。这是 2026-12-05 洋哥要的默认流程：
// 装好、打开、看信息，不需要先去找令牌。
func tokenBootstrap(required bool) string {
	if !required {
		return ""
	}
	return `<script>
(function(){
  var KEY='r1tb_token';
  var orig=window.fetch.bind(window);
  window.fetch=function(input,init){
    init=init||{};
    var h=new Headers(init.headers||{});
    h.set('X-Token',localStorage.getItem(KEY)||'');
    return orig(input,Object.assign({},init,{headers:h})).then(function(r){
      if(r.status!==401) return r;
      var t=prompt('面板已启用令牌保护，请输入令牌。\n在 NAS 上执行 sudo grep token /etc/r1-toolbox/config.yaml 可查看。');
      if(!t) return r;
      localStorage.setItem(KEY,t.trim());
      return window.fetch(input,init);
    });
  };
})();
</script>`
}

func withTokenBootstrap(html string, required bool) string {
	js := tokenBootstrap(required)
	if js == "" {
		return html
	}
	if i := strings.Index(html, "</head>"); i >= 0 {
		return html[:i] + js + html[i:]
	}
	return html + js
}

func (s *Server) handleIndex(c *gin.Context) {
	c.Header("Content-Type", "text/html; charset=utf-8")
	// 按当前配置决定要不要把令牌引导脚本发给浏览器：
	// 未启用鉴权的部署（含旧配置残留了 token 但 auth=false 的），
	// 连这段 JS 都不会出现在页面里。
	wc := s.config.Get().Web
	needToken := wc.Auth && wc.Token != ""
	htmlContent, _ := distFS.ReadFile("dist/index.html")
	if len(htmlContent) > 0 {
		c.Data(200, "text/html; charset=utf-8", []byte(withTokenBootstrap(string(htmlContent), needToken)))
	} else {
		c.String(200, withTokenBootstrap(htmlTemplate, needToken))
	}
}

func (s *Server) handleStatus(c *gin.Context) {
	snap := s.monitor.Snapshot()
	cfg := s.config.Get()

	// 温度读不到就是 null，让前端自己决定怎么显示 —— 不编一个 30
	cpuTemp, cpuOK := s.fanCtrl.GetTemp(cfg.Fan.CPU.TempSensor)
	hddTemp, hddOK := s.fanCtrl.GetTemp(cfg.Fan.HDD.TempSensor)

	resp := gin.H{
		"cpu":        snap.CPUPercent,
		"memory":     snap.MemPercent,
		"brightness": s.screen.Bright(),
		"screen_off": s.screen.IsOff(),
		"updated_at": snap.UpdatedAt,
	}
	if cpuOK {
		resp["cpu_temp"] = cpuTemp
	}
	if hddOK {
		resp["hdd_temp"] = hddTemp
	}
	c.JSON(200, resp)
}

// handleConfig 返回面板初始化所需的**真实配置**。
//
// 2026-11-01：旧面板打开时把「PWM 3 / 启动 35°C / 全速 75°C」硬编码在前端，
// 设备上实际的曲线是别的值 —— 面板一打开就在说谎，用户照着调反而把好的改成坏的。
// 这里只回显可调项，**绝不返回 web.token**（令牌只走屏幕/配置文件）。
func (s *Server) handleConfig(c *gin.Context) {
	cfg := s.config.Get()

	fan := func(f config.FanCurve) gin.H {
		return gin.H{
			"mode":        f.Mode,
			"pwm_index":   f.PWMIndex,
			"temp_sensor": f.TempSensor,
			"min_temp":    f.MinTemp,
			"max_temp":    f.MaxTemp,
		}
	}

	c.JSON(200, gin.H{
		"screen": gin.H{
			"brightness":       cfg.Screen.Brightness,
			"brightness_max":   s.brightness.Max(),
			"night_brightness": cfg.Screen.NightBrightness,
			"timeout":          cfg.Screen.Timeout,
		},
		"fan": gin.H{"cpu": fan(cfg.Fan.CPU), "hdd": fan(cfg.Fan.HDD)},
		"rgb": gin.H{"mode": cfg.RGB.Mode, "color": cfg.RGB.Color},
		"web": gin.H{"port": cfg.Web.Port, "token_set": cfg.Web.Token != ""},
	})
}

func (s *Server) handleDisplayGet(c *gin.Context) {
	c.JSON(200, s.config.Get().Display)
}

// handleDisplaySet 保存显示设置并立刻应用。
//
// 校验放在 config.DisplayConfig.Normalize 里而不是复制一份规则：
// 面板能写什么，启动时就能读什么，两边永远同一套约束。
func (s *Server) handleDisplaySet(c *gin.Context) {
	var req config.DisplayConfig
	if err := c.BindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	req.Normalize()

	if err := s.config.Update(func(cfg *config.Config) { cfg.Display = req }); err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	if s.OnDisplay != nil {
		s.OnDisplay(req)
	}
	c.JSON(200, gin.H{"success": true, "display": req})
}

// handleDiskVolumes 卷列表（含用量）。面板「存储」卡的卷切换与用量条用。
func (s *Server) handleDiskVolumes(c *gin.Context) {
	vols := s.monitor.Disk.GetVolumes()
	out := make([]gin.H, 0, len(vols))
	for _, v := range vols {
		out = append(out, gin.H{
			"mount": v.Mount, "name": v.VolName, "device": v.Device,
			"used_pct": v.UsedPercent, "used_gb": v.UsedGB, "total_gb": v.TotalGB,
			"device_type": v.DeviceType,
		})
	}
	c.JSON(200, gin.H{"volumes": out})
}

// handleDiskScan 磁盘占用分析（P6）。
//
// **mount 必须精确匹配已挂载的卷**：这个值会作为 du/find 的参数，
// 接受任意路径等于把命令注入的入口开到面板上。
func (s *Server) handleDiskScan(c *gin.Context) {
	var req struct {
		Mount string `json:"mount"`
	}
	if err := c.BindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	ok := false
	for _, v := range s.monitor.Disk.GetVolumes() {
		if v.Mount == req.Mount {
			ok = true
			break
		}
	}
	if !ok {
		c.JSON(400, gin.H{"error": "未知挂载点（只允许已挂载的卷）"})
		return
	}

	// 同一时间只允许一次扫描。连着点几下不该变成几个 du 在抢同一块盘。
	if !s.scanMu.TryLock() {
		c.JSON(409, gin.H{"error": "已有扫描在进行中，等它结束再试"})
		return
	}
	defer s.scanMu.Unlock()

	c.JSON(200, diskusage.Scan(req.Mount))
}

// handleDockerList 容器列表（P5，只读）。读不到 socket 时 502 ——
// 面板显示「未接入」，不给一组看起来正常的空数组。
func (s *Server) handleDockerList(c *gin.Context) {
	cs, err := dockerinfo.List()
	if err != nil {
		c.JSON(502, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"containers": cs})
}

// handleDockerLogs 容器最近 N 行日志（只读，最多 2000 行）。
func (s *Server) handleDockerLogs(c *gin.Context) {
	id := c.Query("id")
	if id == "" {
		c.JSON(400, gin.H{"error": "缺少 id"})
		return
	}
	tail, _ := strconv.Atoi(c.Query("tail"))
	logs, err := dockerinfo.Logs(id, tail)
	if err != nil {
		c.JSON(502, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"logs": logs})
}

// handleHistory 24 小时指标历史（P4）。降采样到 ~240 点：
// 面板一个折线图看不出 1440 个点的差别，少传点也快。
func (s *Server) handleHistory(c *gin.Context) {
	if s.History == nil {
		c.JSON(501, gin.H{"error": "历史未启用"})
		return
	}
	hours := 24
	if v := c.Query("hours"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 24 {
			hours = n
		}
	}
	pts, err := s.History.Query(hours, 240)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"hours": hours, "points": pts})
}

// handleSelfmon 自身可观测性（P3）：进程 CPU/内存、帧统计、采样活性、
// 看门狗。纯进程内自省，无子进程调用 —— 这个接口本身必须很便宜。
func (s *Server) handleSelfmon(c *gin.Context) {
	c.JSON(200, selfmon.M.Snapshot())
}

// handlePreview 返回指定页的实时预览 PNG。
//
// 页名不合法或未启用都返回 400（面板只渲染启用的页，出现 400 说明
// 两边状态不同步 —— 比如用户在另一台设备上刚把页关了）。
func (s *Server) handlePreview(c *gin.Context) {
	if s.Preview == nil {
		c.JSON(501, gin.H{"error": "预览不可用（屏幕未在运行）"})
		return
	}
	page := c.Query("page")
	png, err := s.Preview(page)
	if err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	c.Data(200, "image/png", png)
}

// handleAlertsGet 当前告警 + 最近记录 + 阈值视图。
// bark_url 永不回显（同面板令牌口径），只给 bark_set。
func (s *Server) handleAlertsGet(c *gin.Context) {
	if s.Alerts == nil {
		c.JSON(501, gin.H{"error": "告警功能不可用"})
		return
	}
	cfg := s.config.Get().Alerts
	c.JSON(200, gin.H{
		"active":      s.Alerts.Snapshot(),
		"events":      alerts.ReadEvents(alerts.LogPath, 20),
		"enabled":     cfg.Enabled,
		"temp_warn":   cfg.TempWarn,
		"temp_crit":   cfg.TempCrit,
		"debounce":    cfg.Debounce,
		"silence_min": cfg.SilenceMin,
		"bark_set":    cfg.BarkURL != "",
	})
}

// handleAlertsConfig 保存阈值 / Bark。bark_url 用指针三态：
// nil=不改、""=清除、非空=设置（Normalize 里强校验 https）。
func (s *Server) handleAlertsConfig(c *gin.Context) {
	var req struct {
		Enabled    *bool   `json:"enabled"`
		TempWarn   int     `json:"temp_warn"`
		TempCrit   int     `json:"temp_crit"`
		Debounce   int     `json:"debounce"`
		SilenceMin int     `json:"silence_min"`
		BarkURL    *string `json:"bark_url"`
	}
	if err := c.BindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	err := s.config.Update(func(cfg *config.Config) {
		a := &cfg.Alerts
		if req.Enabled != nil {
			a.Enabled = *req.Enabled
		}
		// 关闭 = 不保留任何告警配置：清空 Bark 地址，阈值/防抖回默认值。
		// 避免「说好关了，敏感地址和旧阈值还留在磁盘上」。
		if !a.Enabled {
			a.BarkURL = ""
			a.TempWarn, a.TempCrit = 0, 0
			a.Debounce, a.SilenceMin = 0, 0
			a.Normalize() // 0 会被回填成默认 70/80/3/30，Bark 保持空
			return
		}
		a.TempWarn, a.TempCrit = req.TempWarn, req.TempCrit
		a.Debounce, a.SilenceMin = req.Debounce, req.SilenceMin
		if req.BarkURL != nil {
			a.BarkURL = *req.BarkURL
		}
		a.Normalize()
	})
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	// 阈值变了让引擎立刻复查一轮 —— 不然最长要等 10s 才反映到横幅
	if s.Alerts != nil {
		s.Alerts.Kick()
	}
	c.JSON(200, gin.H{"success": true})
}

// handleAlertsTest 发一条实测通知。洋哥的验收标准：面板写入后，
// 手机必须真的收到一条 —— 能不能收到以 Bark 的 HTTP 200 为准。
func (s *Server) handleAlertsTest(c *gin.Context) {
	// 总开关关掉后不允许再手动发测试推送 —— 否则「已关闭」还能收到通知。
	if !s.config.Get().Alerts.Enabled {
		c.JSON(400, gin.H{"error": "告警已关闭"})
		return
	}
	if s.Bark == nil {
		c.JSON(501, gin.H{"error": "Bark 未配置"})
		return
	}
	if s.config.Get().Alerts.BarkURL == "" {
		c.JSON(400, gin.H{"error": "尚未设置 Bark 地址"})
		return
	}
	if err := s.Bark.Push("R1 测试", "这是一条测试通知，收到即通道正常"); err != nil {
		c.JSON(502, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"ok": true})
}

func (s *Server) handleHwmonScan(c *gin.Context) {
	cfg := s.config.Get()
	scanner := hardware.NewHwmonScanner(cfg.Hardware.HwmonPath)
	c.JSON(200, gin.H{
		"fans":  scanner.ScanFans(),
		"temps": scanner.ScanTemps(),
	})
}

func (s *Server) handleScreenOff(c *gin.Context) {
	s.screen.Off("Web 面板")
	c.JSON(200, gin.H{"success": true})
}

func (s *Server) handleScreenOn(c *gin.Context) {
	// 不再硬编码 36000：Control 会按当前时段（日间/夜间）取正确亮度
	s.screen.Wake()
	c.JSON(200, gin.H{"success": true, "brightness": s.screen.Bright()})
}

func (s *Server) handleBrightness(c *gin.Context) {
	var req struct {
		Value int `json:"value"`
	}
	if err := c.BindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	// 入参校验（2026-09-27 修复）：越界值曾被原样写入配置持久化 ——
	// 实测 {"value":-500} 会把屏幕熄灭且重启后仍为 0 亮度（自残状态）。
	if req.Value < 0 || req.Value > s.brightness.Max() {
		c.JSON(400, gin.H{"error": "value out of range"})
		return
	}
	if err := s.screen.Apply(req.Value); err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"success": true})
}

func (s *Server) handleScreenTimeout(c *gin.Context) {
	var req struct {
		Timeout int `json:"timeout"`
	}
	if err := c.BindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	// 0 = 永不关闭；其余按分钟粒度硬约束（1–120 分钟），
	// 避免面板填出 3 秒这种"刚亮就灭"的值。
	if req.Timeout != 0 && (req.Timeout < 60 || req.Timeout > 7200) {
		c.JSON(400, gin.H{"error": "自动关屏必须是 0（永不关闭）或 60–7200 秒（1–120 分钟）"})
		return
	}
	if err := s.config.Update(func(cfg *config.Config) { cfg.Screen.Timeout = req.Timeout }); err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"success": true})
}

func (s *Server) handleRGB(c *gin.Context) {
	var req struct {
		Mode  string `json:"mode"`
		Color string `json:"color"`
	}
	if err := c.BindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	if err := s.rgbCtrl.SetMode(req.Mode, req.Color); err != nil {
		// RGB 是装饰性功能，硬件不在也不该让整个请求失败
		logx.Debugf("[web] RGB 写入失败: %v", err)
	}
	if err := s.config.Update(func(cfg *config.Config) {
		cfg.RGB.Mode = req.Mode
		cfg.RGB.Color = req.Color
	}); err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"success": true})
}

func (s *Server) handleFan(c *gin.Context) {
	var req struct {
		Type string `json:"type"`
		Mode string `json:"mode"`
	}
	if err := c.BindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	if err := s.config.Update(func(cfg *config.Config) {
		if req.Type == "cpu" {
			cfg.Fan.CPU.Mode = req.Mode
		} else {
			cfg.Fan.HDD.Mode = req.Mode
		}
	}); err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	// 先落盘再动硬件：落盘失败时不要让屏幕显示「已切到手动」而硬盘没切
	if req.Type == "cpu" {
		s.fanCtrl.SetCPUMode(req.Mode)
	} else {
		s.fanCtrl.SetHDDMode(req.Mode)
	}
	c.JSON(200, gin.H{"success": true})
}

func (s *Server) handleFanCurve(c *gin.Context) {
	var req struct {
		Type    string `json:"type"`
		MinTemp int    `json:"min_temp"`
		MaxTemp int    `json:"max_temp"`
	}
	if err := c.BindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	// 曲线自洽性：min 必须小于 max，且都落在物理合理域 [0,120]°C。
	// 修复前 {"min_temp":90,"max_temp":30} 会被照单全收，调速行为未定义。
	if req.MinTemp < 0 || req.MinTemp > 120 || req.MaxTemp < 0 || req.MaxTemp > 120 || req.MinTemp >= req.MaxTemp {
		c.JSON(400, gin.H{"error": "invalid curve: require 0 <= min_temp < max_temp <= 120"})
		return
	}
	if err := s.config.Update(func(cfg *config.Config) {
		if req.Type == "cpu" {
			cfg.Fan.CPU.MinTemp, cfg.Fan.CPU.MaxTemp = req.MinTemp, req.MaxTemp
		} else {
			cfg.Fan.HDD.MinTemp, cfg.Fan.HDD.MaxTemp = req.MinTemp, req.MaxTemp
		}
	}); err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	if req.Type == "cpu" {
		s.fanCtrl.SetCPUTempRange(req.MinTemp, req.MaxTemp)
	} else {
		s.fanCtrl.SetHDDTempRange(req.MinTemp, req.MaxTemp)
	}
	c.JSON(200, gin.H{"success": true})
}

func (s *Server) handleFanMapping(c *gin.Context) {
	var req struct {
		Type       string `json:"type"`
		PWMIndex   int    `json:"pwm_index"`
		TempSensor string `json:"temp_sensor"`
	}
	if err := c.BindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	if req.PWMIndex < 1 || req.PWMIndex > 5 {
		c.JSON(400, gin.H{"error": "pwm_index must be 1..5"})
		return
	}
	if err := s.config.Update(func(cfg *config.Config) {
		if req.Type == "cpu" {
			cfg.Fan.CPU.PWMIndex = req.PWMIndex
			cfg.Fan.CPU.TempSensor = req.TempSensor
		} else {
			cfg.Fan.HDD.PWMIndex = req.PWMIndex
			cfg.Fan.HDD.TempSensor = req.TempSensor
		}
	}); err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	// P6：映射热重载 —— 写配置之后同步到运行中的 FanController，
	// 不再需要重启服务（2026-11-02 洋哥：把"改了不生效"的尾巴剪掉）。
	if s.fanCtrl != nil {
		s.fanCtrl.SetPWMIndex(req.Type, req.PWMIndex)
		s.fanCtrl.SetTempSensor(req.Type, req.TempSensor)
	}
	c.JSON(200, gin.H{"success": true})
}
