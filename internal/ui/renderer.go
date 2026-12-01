package ui

import (
	"bytes"
	"fmt"
	"image"
	"image/png"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/veandco/go-sdl2/sdl"
	"github.com/veandco/go-sdl2/ttf"

	"r1-toolbox/internal/selfmon"

	"r1-toolbox/internal/alerts"
	"r1-toolbox/internal/config"
	"r1-toolbox/internal/hardware"
	"r1-toolbox/internal/logx"
	"r1-toolbox/internal/monitor"
	"r1-toolbox/internal/screen"
)

// ============================================================
//  渲染器：Canvas 自绘 → 单次纹理上传
// ============================================================

type Renderer struct {
	window *sdl.Window
	ren    *sdl.Renderer
	tex    *sdl.Texture

	Canvas *Canvas
	Fonts  *FontSet
	Ctx    *DrawCtx

	theme *Theme
	// accents 与 pages 一一对应：页签色随页面显隐/顺序动态生成，
	// 不能再引用全局 pageAccents（那套下标是"三页全开"的固定布局）
	accents []RGBA
	// 页面的构造依赖（applyPages 重建页面列表时用）
	mon *monitor.SystemMonitor
	scr *screen.Control
	// pendingPages 面板请求的页面列表。web 协程只做指针交换，
	// 真正重建在渲染帧开头执行 —— pages/accents/cur 都只在渲染协程读写
	pendingPages atomic.Pointer[[]string]
	// pagesSnap / accentsSnap 当前启用页的只读快照（applyPages 时更新）。
	// 预览协程只读这两个指针，不碰 pages 本体。
	pagesSnap   atomic.Pointer[[]string]
	accentsSnap atomic.Pointer[[]RGBA]
	pages       []Page
	cur         int

	// 页面切换动画
	animFrom int
	animTo   int
	animDir  int
	animT    float64   // 0..1 的进度
	animAt   time.Time // 动画起点（绝对时间）
	animN    int       // 本次切换实际画了多少帧（用于排查滑动流畅度）

	// 换页用的位图快照。
	//
	// 滑动的 0.38 秒里，两页的内容**一个像素都不会变**（数据每秒才采样一次），
	// 逐帧重画它们纯粹是浪费：实测重画一页约 19ms、两页 38ms，帧率被钉死在 26fps，
	// 而 60fps 的预算是 16.6ms。所以滑动期间改成搬两张位图（约 1ms）。
	snapFrom *Sprite // 滑出的那一页（换页瞬间截下的当前画面）
	snapTo   *Sprite // 滑入的那一页（滑动的第一帧渲染一次后截下）

	// ---- 入场编排（滑动结束后的卡片错峰浮入）----
	//
	// 页面内容在滑动结束时已定格（数据 2 秒才采样一次），逐帧重画
	// 纯属浪费 —— 与滑动同样的思路：截一张整页快照，按页面声明的
	// CardRects 切成子图，逐块「淡入 + 上浮」错峰浮入。
	// 每帧成本 = 一次背景恢复 + 两三张卡 blit + 按矩形局部上传 ≈ 2~3ms，
	// 30fps 下只占 CPU 约 2%。
	pendingEnter bool      // 待触发的入场编排（仅冷启动置位，全屏帧消费）
	enterAt      time.Time // 编排起点；zero 表示未在进行
	enterRects   []Rect
	enterSnaps   []*Sprite

	// ---- 横幅自动隐藏 ----
	//
	// bannerMu 保护下面两个字段：SetBanner 在告警引擎协程写，触摸在主循环
	// 协程写，Render / PreviewPNG 在各自协程读 —— 不加锁会被 -race 抓。
	// 注意锁只包状态，不包绘制：画横幅耗时较长，没必要挡住告警协程。
	bannerMu        sync.Mutex
	bannerSt        bannerState
	bannerHiddenNow bool // 上一帧的隐藏态；翻转时强制全屏（横幅区不在 DataRects 里）

	// screenOff 熄屏状态。
	//
	// 用原子而不是普通 bool：写它的是 Web 面板/触摸唤醒所在的协程，
	// 读它的是渲染协程 —— -race 会把它算成 DATA RACE。
	screenOff atomic.Bool

	// ---- 局部重绘（见 damageRects）----
	//
	// needFull：画布内容不可信（刚启动 / 刚换页 / 刚切主题 / 刚唤醒），
	// 必须先整页重建一次。
	needFull     bool
	lastGen      uint64 // 上一帧的数据代数
	lastEasing   bool   // 上一帧是否有数值在缓动
	lastClockMin int    // 上一帧顶栏时钟的分钟数
	// lastWx 天气快照指纹。天气卡不在 DataRects 的重绘范围内，全靠这道
	// 校验兜底：快照一变（温度/描述/湿度……）立即退全屏重画天气卡。
	lastWx string

	// 局部重绘这一帧实际动过的矩形，用于"只上传这一块"。
	uploadRects []Rect

	// 渲染分段自检。这块屏常亮，帧时间直接换算成 CPU 与发热 ——
	// 优化前必须先知道"页面绘制 / 顶栏 / 纹理上传"各占多少，
	// 否则很容易去优化一个根本不是瓶颈的部分。
	//
	// 再按"局部帧 / 全屏帧"分开统计：两者的成本差一个数量级
	// （局部帧只重画 140×140 的天气图标区，全屏帧要画整页）。
	// 只看总数会得出"单帧只要 2ms"这种没有意义的平均值 ——
	// CPU 是 Σ(每帧耗时)，不是 帧率 × 平均耗时，
	// 而全屏帧的次数是由**数据更新（每秒一次）与它引发的缓动**决定的，
	// 跟帧率无关。所以这两条必须分开看才知道该优化哪一边。
	perfDraw, perfBar, perfUp    time.Duration
	perfLocalDraw, perfFullDraw  time.Duration
	perfLocalUp, perfFullUp      time.Duration
	perfN, perfLocalN, perfFullN int
	perfSkipN                    int // 跳帧数：内容没变、画布原样可信，整帧不画不上传
	perfFullReason               [5]int
	perfSince                    time.Time
}

const (
	// 页面切换时长。0.30s 太赶，在 376px 宽度上像"闪"了一下；
	// 0.38s 配缓入缓出，才读得出"推过去"这个动作。
	sliceDur = 0.38
	clipTop  = 68
	clipBot  = 896
)

// PageNames 规范页名（也是配置里 display.pages 的合法值）。
// 顺序即语义色的顺序，两表必须同下标。
var PageNames = []string{"env", "detail", "system"}

// pageAccents 每一页的语义色 —— 用于底部页签与顶栏色标。
//
// 精修稿锁定：环境=灰绿 SAGE、详情=沙金 SAND、系统=灰蓝 SLATE。
// 下标与 PageNames 一一对应；页面的实际顺序/显隐由 r.accents 承载。
var pageAccents = []RGBA{
	colSage,  // env
	colSand,  // detail
	colSlate, // system
}

// pageAccent 取第 i 页（按当前显隐/顺序）的语义色（越界返回零值，退化为中性）
func (r *Renderer) pageAccent(i int) RGBA {
	if i < 0 || i >= len(r.accents) {
		return RGBA{}
	}
	return r.accents[i]
}

// PageLabel 页名的中文名（面板/日志用）
func PageLabel(name string) string {
	switch name {
	case "detail":
		return "详情"
	case "system":
		return "系统"
	default:
		return "环境"
	}
}

// isValidPage 配置里出现的页名是否合法
func isValidPage(name string) bool {
	for _, n := range PageNames {
		if n == name {
			return true
		}
	}
	return false
}

func NewRenderer(mon *monitor.SystemMonitor, fan *hardware.FanController, scr *screen.Control) (*Renderer, error) {
	// 这台机器的 SDL 实际由 systemd 指定走 KMSDRM（SDL_VIDEODRIVER=kmsdrm），
	// 因此下面的 SDL_FBDEV 并不生效，保留只是为了兼容可能存在的 fbdev 回退。
	os.Setenv("SDL_FBDEV", "/dev/fb0")

	if err := sdl.Init(sdl.INIT_VIDEO); err != nil {
		return nil, fmt.Errorf("SDL 初始化失败: %v", err)
	}
	if err := ttf.Init(); err != nil {
		return nil, fmt.Errorf("TTF 初始化失败: %v", err)
	}

	logx.Println("尝试创建 SDL 窗口...")
	window, err := sdl.CreateWindow("R1 Toolbox", 0, 0,
		config.ScreenWidth, config.ScreenHeight, sdl.WINDOW_SHOWN)
	if err != nil {
		return nil, fmt.Errorf("创建窗口失败: %v", err)
	}

	logx.Println("创建渲染器...")
	ren, err := sdl.CreateRenderer(window, -1, sdl.RENDERER_SOFTWARE)
	if err != nil {
		return nil, fmt.Errorf("创建渲染器失败: %v", err)
	}
	ren.SetLogicalSize(config.ScreenWidth, config.ScreenHeight)

	tex, err := ren.CreateTexture(sdl.PIXELFORMAT_ABGR8888, sdl.TEXTUREACCESS_STREAMING,
		config.ScreenWidth, config.ScreenHeight)
	if err != nil {
		return nil, fmt.Errorf("创建纹理失败: %v", err)
	}
	tex.SetBlendMode(sdl.BLENDMODE_NONE)

	// 关掉 SDL 自带的鼠标指针。
	//
	// 这块屏是纯触摸的，但 SDL 的 KMSDRM 后端会创建一个 **硬件光标层** 并默认
	// 显示一个箭头；同时 evdev 把触摸屏也当成鼠标设备注册进 SDL 鼠标子系统，
	// 于是没人去挪它，箭头就一直钉在屏幕左上角（而且它画在 DRM cursor plane 上，
	// 不在主 framebuffer 里，所以直接 dd /dev/fb0 是看不到的）。
	if _, err := sdl.ShowCursor(sdl.DISABLE); err != nil {
		logx.Printf("隐藏鼠标指针失败: %v", err)
	} else {
		logx.Println("已隐藏鼠标指针")
	}

	fs := NewFontSet()
	if fs.Path() == "" {
		// 缺字体的后果是整屏文字静默消失、只剩色块 —— 比直接退出更难排查。
		// 这里返回 error，main 会 log.Fatal 并把探测过的路径打出来。
		return nil, fmt.Errorf("未找到可用的中文字体（已探测 %v）", cjkSearchPaths)
	}
	logx.Printf("字体: %s（拉丁 %s）", fs.Path(), fs.LatinPath())

	r := &Renderer{
		window: window,
		ren:    ren,
		tex:    tex,
		Canvas: NewCanvas(config.ScreenWidth, config.ScreenHeight),
		Fonts:  fs,
		theme:  themeInk,
		// 第一帧必须整页重建：画布里还没有任何可信内容
		needFull:     true,
		lastClockMin: -1,
	}
	r.Ctx = NewDrawCtx(fs)
	r.Ctx.Theme = r.theme
	r.Ctx.Mon = mon
	r.Ctx.Fan = fan
	r.Ctx.Screen = scr

	// 页面顺序（Material You 三页版，2026-10-28 洋哥拍板）：环境 → 详情 → 系统。
	// 旧五页（概览/CPU内存/硬盘/网络/系统）已被 pages_m3.go 的三页取代。
	r.mon, r.scr = mon, scr
	r.applyPages(PageNames) // 默认三页全开、按规范顺序

	r.rebuildBackground()
	logx.Println("SDL2 渲染器初始化成功")
	return r, nil
}

// rebuildBackground 重建静态背景底图
func (r *Renderer) rebuildBackground() {
	c := r.Canvas
	c.SetOffset(0, 0)
	c.ClearClip()
	c.SetGlobalAlpha(1)
	c.Clear(r.theme.BgBot)
	DrawBackground(c, r.theme)
	c.SetBase()
}

// ------------------------------------------------------------
//  页面管理
// ------------------------------------------------------------

func (r *Renderer) PageCount() int    { return len(r.pages) }
func (r *Renderer) CurrentIndex() int { return r.cur }
func (r *Renderer) CurrentPage() Page { return r.pages[r.cur] }
func (r *Renderer) PageAt(i int) Page {
	if i < 0 || i >= len(r.pages) {
		return nil
	}
	return r.pages[i]
}

// applyPages 按"启用的页名（已排好序）"重建页面列表与页签色。
//
// 只允许在渲染协程调用（NewRenderer 初始化、Render 帧边界各一处）：
// pages/accents/cur 都没有自己的锁，靠"只在渲染协程写"保证一致。
// cur 收敛到新列表范围内；动画中的请求会被推迟到下一帧自然消费。
func (r *Renderer) applyPages(names []string) {
	if len(names) == 0 {
		return // 至少留一页，空列表直接忽略（normalize 已保证不会发生）
	}
	// 内容没变就不动：启动时 NewRenderer 已建好默认三页，随后 ApplyPages
	// 又会带同一份配置进来，不拦的话每次启动都白重建一轮、日志刷两遍
	if cur := r.pagesSnap.Load(); cur != nil && strings.Join(*cur, ",") == strings.Join(names, ",") {
		return
	}
	pages := make([]Page, 0, len(names))
	accents := make([]RGBA, 0, len(names))
	for _, n := range names {
		switch n {
		case "env":
			pages = append(pages, NewEnvPage(r.mon))
			accents = append(accents, pageAccents[0])
		case "detail":
			pages = append(pages, NewDetailPage(r.mon))
			accents = append(accents, pageAccents[1])
		case "system":
			pages = append(pages, NewSysPage(r.mon, r.scr))
			accents = append(accents, pageAccents[2])
		}
	}
	if len(pages) == 0 {
		return
	}
	r.pages, r.accents = pages, accents
	if r.cur >= len(r.pages) {
		r.cur = 0
	}
	// 预览协程（Web 面板）要读"当前启用了哪些页"，走原子快照而不是直接
	// 读 r.pages —— 那会与这里的重建构成数据竞争（-race 实锤的那种）
	r.pagesSnap.Store(&names)
	r.accentsSnap.Store(&accents)
	r.needFull = true
	logx.Printf("【页面】启用 %v", names)
}

// ApplyPages 启动时同步应用页面配置（渲染循环尚未启动，直接改即可）
func (r *Renderer) ApplyPages(names []string) { r.applyPages(names) }

// bannerSignature 活跃告警集合的指纹。key / 级别 / 文案任一变化都算
// "来了一条新预警"，用来清掉触摸后的隐藏倒计时。
func bannerSignature(v *alerts.View) string {
	if v == nil || len(v.Alerts) == 0 {
		return ""
	}
	var b strings.Builder
	for _, a := range v.Alerts {
		b.WriteString(a.Key)
		b.WriteByte('/')
		b.WriteString(string(a.Sev))
		b.WriteByte('/')
		b.WriteString(a.Text)
		b.WriteByte('\n')
	}
	return b.String()
}

// SetBanner 推送异常横幅视图（告警引擎协程调，任意时刻可调）。
// 横幅在 0..36，出现/消失改变该区域内容，而 DataRects 不覆盖这里
// —— 必须整页重画一次，否则旧横幅会残留在屏上。
func (r *Renderer) SetBanner(v *alerts.View) {
	sig := bannerSignature(v)
	r.bannerMu.Lock()
	// 告警内容变了 → 清掉隐藏倒计时，新预警重新显示；
	// 内容没变（同一批告警每 10 秒回报一次）则保持隐藏，避免又冒出来。
	r.bannerSt.observe(sig)
	r.Ctx.Banner = v
	r.bannerMu.Unlock()
	r.needFull = true
}

// HoldBanner 触摸屏幕后调用：从现在起 hold 时间内继续显示横幅，到期隐藏。
// 没有活跃告警时什么都不做，避免留下一个无意义的截止时刻。
func (r *Renderer) HoldBanner(hold time.Duration) {
	r.bannerMu.Lock()
	has := r.Ctx.Banner != nil && len(r.Ctx.Banner.Alerts) > 0
	if has {
		r.bannerSt.hold(time.Now(), hold)
	}
	r.bannerMu.Unlock()
	if has {
		r.needFull = true
	}
}

// bannerHidden 本帧是否隐藏横幅。没有活跃告警时恒为 false。
func (r *Renderer) bannerHidden(now time.Time) bool {
	r.bannerMu.Lock()
	defer r.bannerMu.Unlock()
	if r.Ctx.Banner == nil || len(r.Ctx.Banner.Alerts) == 0 {
		return false
	}
	return r.bannerSt.hidden(now)
}

// bannerForPreview 预览用的横幅视图与隐藏态（一次加锁取全，避免嵌套加锁）。
func (r *Renderer) bannerForPreview(now time.Time) (*alerts.View, bool) {
	r.bannerMu.Lock()
	defer r.bannerMu.Unlock()
	v := r.Ctx.Banner
	if v == nil || len(v.Alerts) == 0 {
		return v, false
	}
	return v, r.bannerSt.hidden(now)
}

// PreviewPNG 面板的"实时预览"：按页名离屏重绘一帧，返回 PNG 字节。
//
// 与 cmd/preview 的本质区别：**同源**。这里的 monitor / 屏幕状态机 / 显示
// 设置 / 主题全部来自正在运行的渲染器，面板上看到的和屏上是同一份数据；
// 而 cmd/preview 是独立进程自己采样，两张图对不上号。
//
// 它是"离屏重绘"不是"截屏"：天气图标的动画相位、入场编排、夜间背光
// 都不会体现在预览里 —— UI 文案必须叫预览，不能叫截图。
//
// 并发说明：在 Web 协程执行，不碰 r.pages / Canvas / 主 DrawCtx；
// 字形缓存（gcache）自带锁，页面对象只持有 monitor 等只读引用。
func (r *Renderer) PreviewPNG(name string) ([]byte, error) {
	names := r.pagesSnap.Load()
	if names == nil {
		return nil, fmt.Errorf("页面尚未初始化")
	}
	idx := -1
	for i, n := range *names {
		if n == name {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil, fmt.Errorf("页面 %q 未启用", name)
	}

	c := NewCanvas(config.ScreenWidth, config.ScreenHeight)
	d := NewDrawCtx(r.Fonts)
	d.Theme = r.theme
	d.Clock24h = r.Ctx.Clock24h
	d.WeatherOn = r.Ctx.WeatherOn
	// 异常横幅也在预览里 —— 少了它预览就和屏上不一样。
	// 隐藏态一并取：面板看到的应该就是屏上此刻的样子。
	d.Banner, d.BannerHidden = r.bannerForPreview(time.Now())
	d.Mon = r.Ctx.Mon
	d.Fan = r.Ctx.Fan
	d.Screen = r.Ctx.Screen
	d.Net = r.Ctx.Net
	d.WebToken = r.Ctx.WebToken
	d.Now = time.Now() // 不抄 r.Ctx.Now：它是渲染协程每帧在写的，读了会撕裂

	th := d.Theme
	c.FillRectGrad(0, 0, c.W, c.H, th.BgTop, th.BgBot)

	var p Page
	switch name {
	case "detail":
		p = NewDetailPage(r.Ctx.Mon)
	case "system":
		p = NewSysPage(r.Ctx.Mon, r.Ctx.Screen)
	default:
		p = NewEnvPage(r.Ctx.Mon)
	}
	p.Draw(c, d)

	if !pageFullTop(p) {
		if n, ok := p.(Named); ok {
			DrawTopBarM3(c, r.Fonts, th, n.PageName(), hintOf(n.PageName()))
		}
	}
	DrawDots(c, *r.accentsSnap.Load(), idx, tabYOf(p))

	img := &image.RGBA{Pix: c.Pix, Stride: c.W * 4, Rect: image.Rect(0, 0, c.W, c.H)}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// RequestPages 面板请求改页面显隐/顺序（任意协程可调）。
// 真正的重建发生在下一个渲染帧开头 —— 与改主题不同，这会换掉整个
// pages 切片，必须避开正在绘制的帧。
func (r *Renderer) RequestPages(names []string) {
	r.pendingPages.Store(&names)
}

// SwitchPage dir>0 下一页（左滑），dir<0 上一页（右滑）
func (r *Renderer) SwitchPage(dir int) {
	if r.animT > 0 && r.animT < 1 {
		return // 动画进行中，忽略
	}
	n := len(r.pages)
	if n == 0 {
		return
	}
	r.animFrom = r.cur
	if dir > 0 {
		r.cur = (r.cur + 1) % n
	} else {
		r.cur = (r.cur - 1 + n) % n
	}
	r.animTo = r.cur
	r.animDir = dir
	r.animAt = time.Now()
	r.animT = 0.0001
	// 此刻画布上还是"旧页的完整一帧"（上一步渲染留下的），直接截下来复用。
	r.snapFrom = r.Canvas.Snapshot(0, clipTop, r.Canvas.W, clipBot-clipTop)
	r.snapTo = nil
	// 🚫 这里**不能**再置 pendingEnter。
	//
	// 曾试过"滑动结束后接一段卡片错峰浮入"，实机手感：每次翻页画面先空
	// 一下、再一块块浮上来 —— 手指刚把页面推到位，内容又重新出现一遍，
	// 读起来就是"每次滑动都抖一下"（2026-10-29 洋哥反馈）。
	// 翻页动画本身已经交代了空间关系，落地即定住才是正确的收尾；
	// 入场编排只保留给冷启动那一次「从无到有」（见 cmd/main 的 ArmEnter）。
	logx.Debugf("【页面切换】%d -> %d (dir=%d)", r.animFrom, r.animTo, dir)
}

// Animating 是否正在切换动画
func (r *Renderer) Animating() bool { return r.animT > 0 && r.animT < 1 }

// 入场编排参数：错峰 40ms、单卡 380ms、上浮 10px，总时长 ≈ 0.4 + 0.04×n
const (
	enterStaggerMs = 40
	enterDurMs     = 380
	enterRisePx    = 10
)

// ArmEnter 请求在下一个全屏帧之后播放入场编排（启动时调用一次）
func (r *Renderer) ArmEnter() { r.pendingEnter = true }

// EnterAnimating 入场编排是否在进行（主循环据此切 30fps）
func (r *Renderer) EnterAnimating() bool { return !r.enterAt.IsZero() }

// startEnter 在画布为完整终态的全屏帧之后调用：截整页快照、
// 按页面声明的 CardRects 切子图，开始错峰浮入。
func (r *Renderer) startEnter() {
	p, ok := r.pages[r.cur].(Staggered)
	if !ok {
		return
	}
	r.enterRects = p.CardRects()
	full := r.Canvas.Snapshot(0, 0, r.Canvas.W, r.Canvas.H)
	r.enterSnaps = make([]*Sprite, len(r.enterRects))
	for i, rc := range r.enterRects {
		r.enterSnaps[i] = subSprite(full, rc.X, rc.Y, rc.W, rc.H)
	}
	r.enterAt = time.Now()
	logx.Debugf("【入场编排】%d 块 · %.2fs", len(r.enterRects),
		float64(len(r.enterRects)*enterStaggerMs+enterDurMs)/1000)
}

// drawEnterFrame 入场编排的单帧：背景恢复 → 各块按进度 blit。
// 进行中的块记入 uploadRects（按矩形局部上传）；全部完成后置
// needFull 交回正常的跳帧/局部重绘机制。
func (r *Renderer) drawEnterFrame() {
	c := r.Canvas
	now := time.Now()
	c.Reset() // 页面内容全部由快照提供，画布只需背景

	allDone := true
	moving := movingRects[:0]
	for i, rc := range r.enterRects {
		el := now.Sub(r.enterAt) - time.Duration(i*enterStaggerMs)*time.Millisecond
		if el <= 0 {
			allDone = false
			continue
		}
		t := el.Seconds() / (float64(enterDurMs) / 1000)
		if t >= 1 {
			c.DrawSprite(r.enterSnaps[i], rc.X, rc.Y)
			continue
		}
		allDone = false
		e := easeOutCubic(t)
		dy := int((1 - e) * enterRisePx)
		c.SetGlobalAlpha(e)
		c.DrawSprite(r.enterSnaps[i], rc.X, rc.Y+dy)
		c.SetGlobalAlpha(1)
		// 上传矩形覆盖卡的全部可能位置（含上浮轨迹）
		moving = append(moving, Rect{rc.X, rc.Y - 2, rc.W, rc.H + enterRisePx + 4})
	}
	r.uploadRects = append(r.uploadRects[:0], moving...)

	if allDone {
		r.enterAt = time.Time{}
		r.enterRects = nil
		r.enterSnaps = nil
		// 终态确认：转回正常机制前整屏重建一次，保证逐像素一致
		r.needFull = true
	}
}

// movingRects drawEnterFrame 的复用缓冲（渲染单协程访问，无需加锁）
var movingRects []Rect

// subSprite 从 src 中裁出 (x,y,w,h) 子图（独立拷贝，行宽收窄）
func subSprite(src *Sprite, x, y, w, h int) *Sprite {
	sp := &Sprite{W: w, H: h, Pix: make([]byte, w*h*4)}
	for j := 0; j < h; j++ {
		sOff := ((y+j)*src.W + x) << 2
		copy(sp.Pix[j*w<<2:(j+1)*w<<2], src.Pix[sOff:sOff+w<<2])
	}
	return sp
}

// Tick 推进切换动画。
//
// 🔴 这里必须用**绝对时间**，不能拿"上一帧耗时"来累加。
// 静止时帧率是 8fps，也就是主循环末尾会 sleep 0.125 秒 —— 而换页是在这一帧
// 的事件处理里被触发的，那一帧的"上一帧耗时"整整 0.125s，等于把动画
// 一口气推进了 1/3。结果是 0.38 秒的滑动只来得及画 3 帧，无论缓动怎么调
// 都是"闪一下"。改成按 animAt 到现在的真实间隔计算进度后，
// 动画进度与帧率解耦：帧率不够就是掉帧，但时长一定是对的。
func (r *Renderer) Tick(now time.Time) {
	if r.animAt.IsZero() {
		return
	}
	t := now.Sub(r.animAt).Seconds() / sliceDur
	if t >= 1 {
		t = 1
		// 滑动刚结束：画布上现在是"两张页面各占一半"的拼接位图，
		// 既不是旧页也不是新页，必须整页重建一次才能继续走局部重绘。
		if r.animT < 1 {
			r.needFull = true
		}
	}
	r.animT = t
}

// ApplyDisplay 套用显示设置（时钟制式 / 天气开关）。
//
// 会被 Web 面板的另一个协程调用，与 SetScreenOff 同一套约定：只写
// DrawCtx 的两个 bool 再置 needFull。读侧最多看到一帧"半新半旧"，
// 下一帧就一致了 —— 比为一个开关引入整页互斥锁便宜得多。
func (r *Renderer) ApplyDisplay(dc config.DisplayConfig) {
	r.Ctx.Clock24h = dc.Clock24
	r.Ctx.WeatherOn = dc.Weather
	// 时钟字号/天气图标都是大块内容，局部重绘算不准影响范围，直接整页
	r.needFull = true
}

// SetTheme 切换主题并重建背景
func (r *Renderer) SetTheme(name string) {
	r.theme = ThemeByName(name)
	r.Ctx.Theme = r.theme
	r.rebuildBackground()
	// 背景底图换了，画布上现有的像素全部作废
	r.needFull = true
	logx.Printf("【主题】切换为 %s", r.theme.Name)
}

func (r *Renderer) Theme() *Theme { return r.theme }

// NextTheme 循环切换主题
func (r *Renderer) NextTheme() string {
	names := ThemeNames()
	cur := r.theme.Name
	for i, n := range names {
		if n == cur {
			next := names[(i+1)%len(names)]
			r.SetTheme(next)
			return next
		}
	}
	r.SetTheme(names[0])
	return names[0]
}

// SetScreenOff 设置熄屏状态（可由任意协程调用）
func (r *Renderer) SetScreenOff(off bool) {
	r.screenOff.Store(off)
	// 关屏时画布被整屏涂黑、唤醒后内容全不可信
	r.needFull = true
}

// ScreenOff 当前是否熄屏
func (r *Renderer) ScreenOff() bool { return r.screenOff.Load() }

// ------------------------------------------------------------
//  绘制
// ------------------------------------------------------------

// Rect 屏幕矩形（像素坐标）
type Rect struct{ X, Y, W, H int }

// Damaged 可选接口：页面声明"本帧只有这些矩形在动"。
//
// 首页的常驻动画只有天气图标那一小块（96×96），但旧实现每帧都要把整页
// 重画一遍 —— 卡片、标签、发丝线、所有数值，一秒二十次。有了这个接口，
// 不动的部分就可以原样留在画布上，只重画真正会变的区域。
//
// 约定：返回的矩形之外，页面必须与上一帧**逐像素完全相同**，否则会出现
// 残留。所以实现方要非常保守 —— 拿不准就返回 nil 走全屏。
type Damaged interface {
	DamagedRects(d *DrawCtx) []Rect
}

func (r *Renderer) Render(d *DrawCtx) {
	// 面板改的页面显隐/顺序在这里落地：帧边界上没有绘制在进行
	if p := r.pendingPages.Swap(nil); p != nil {
		r.applyPages(*p)
	}

	// 横幅自动隐藏：每帧判一次倒计时是否到期。隐藏态翻转时必须强制全屏
	// —— 横幅区 0..36 不在任何 DataRects 里，局部重绘擦不掉它。
	// 到期后 planFrame 会照常走跳帧分支（没有别的变化），所以这一帧的
	// needFull 只花一次，之后就定格在"没有横幅"的画面上。
	if hidden := r.bannerHidden(time.Now()); hidden != r.bannerHiddenNow {
		r.bannerHiddenNow = hidden
		r.needFull = true
	}
	d.BannerHidden = r.bannerHiddenNow

	c := r.Canvas
	tDraw := time.Now()
	// P3 自检：每帧耗时进 selfmon（含息屏早退的便宜帧 —— 它也是循环健康状况的一部分）。
	// 必须包闭包：defer 语句的参数在声明时立即求值，直接写 time.Since(tDraw)
	// 量到的是 0（2026-11-01 实测 frame_avg=0.0003ms 抓出来的）。
	defer func() { selfmon.M.RecordFrame(time.Since(tDraw)) }()

	if r.screenOff.Load() {
		c.Reset()
		c.SetOffset(0, 0)
		c.ClearClip()
		c.SetGlobalAlpha(1)
		c.Clear(RGBA{0, 0, 0, 255})
		r.upload()
		return
	}

	local := false
	if r.Animating() {
		r.animN++
		// 滑入的那一页只在**第一帧**渲染一次，之后全程搬位图。
		if r.snapTo == nil {
			c.RestoreRegion(0, clipTop, c.W, clipBot-clipTop)
			c.SetOffset(0, 0)
			c.SetClip(0, clipTop, c.W, clipBot-clipTop)
			r.pages[r.animTo].Draw(c, d)
			c.ClearClip()
			r.snapTo = c.Snapshot(0, clipTop, c.W, clipBot-clipTop)
		}

		e := easeInOutCubic(r.animT)
		w := c.W
		// 两页的可见列区间必须**严丝合缝地拼满整屏**：
		// 旧页滑出 k 像素，新页就从 w-k 处开始滑入，接口正好落在 w-k。
		var dxFrom, dxTo int
		if r.animDir > 0 {
			dxFrom = -int(float64(w) * e)    // 旧页向左滑出
			dxTo = int(float64(w) * (1 - e)) // 新页自右侧滑入
		} else {
			dxFrom = int(float64(w) * e)      // 旧页向右滑出
			dxTo = -int(float64(w) * (1 - e)) // 新页自左侧滑入
		}
		// 🔴 这里必须整屏恢复底图，不能只恢复页面区。
		//
		// 顶栏的页名是"旧名淡出 → 新名淡入"两段画的，中间 alpha 接近 0，
		// 如果底下没有先擦掉旧名，两个名字就会叠成"CPU / 概览"这种糊影
		// （实测抓换页中段时就是这个现象）。页签同理。
		// Reset 只是 1.44MB 的 memcpy，约 0.1ms，不必省。
		c.Reset()
		c.BlitOpaque(r.snapFrom, dxFrom, clipTop)
		c.BlitOpaque(r.snapTo, dxTo, clipTop)
	} else if r.EnterAnimating() {
		// ---- 入场编排：卡片错峰浮入（快照 blit，不走页面 Draw）----
		r.drawEnterFrame()
		local = true
	} else if rects, mode := r.planFrame(d); mode == frameLocal {
		// ---- 局部重绘 ----
		p := r.pages[r.cur]
		r.uploadRects = r.uploadRects[:0]
		for _, rc := range rects {
			c.RestoreRegion(rc.X, rc.Y, rc.W, rc.H)
			c.SetGlobalAlpha(1)
			c.SetOffset(0, 0)
			c.SetClip(rc.X, rc.Y, rc.W, rc.H)
			p.Draw(c, d)
			r.uploadRects = append(r.uploadRects, rc)
		}
		c.SetGlobalAlpha(1)
		c.SetOffset(0, 0)
		c.ClearClip()
		local = true
	} else if mode == frameSkip {
		// ---- 跳帧：画布内容与"本该画出来的样子"逐像素一致，什么都不用做 ----
		//
		// 条件由 planFrame 保证：无常驻动画的页 + 数据代数没变 + 上一帧
		// 没有缓动 + 顶栏分钟没跨。此时重绘是纯粹的浪费 —— 硬盘页、
		// 系统页这类静态页在 8fps 心跳下 8 帧里 7 帧落在这里，每帧只花
		// 一次函数调用的钱。点按/换页/主题切换都会先置 needFull 或改
		// 数据代数，不会被困在这个分支里（风扇转速这类实时读数最多
		// 滞后一个采样周期 2 秒）。
		r.perfSkipN++
		return
	} else {
		c.Reset()
		r.drawPageBody(r.pages[r.cur], d, 1, 0)
		if r.animN > 0 {
			// 一条可核对的滑动流畅度记录：0.38s / 帧数 ≈ 实际帧率
			logx.Debugf("【换页】%d→%d 共 %d 帧 (%.2fs ≈ %.0ffps)",
				r.animFrom, r.animTo, r.animN, sliceDur,
				float64(r.animN)/sliceDur)
			r.animN = 0
			r.snapFrom = nil
			r.snapTo = nil
		}
		r.needFull = false
		// 全屏重画过，天气卡已是最新 —— 刷新指纹，防止下一帧误判"天气变了"。
		r.lastWx = wxStampOf(d)
		// 画布此刻是完整终态：换页/启动预约的入场编排在这里起跑
		if r.pendingEnter {
			r.pendingEnter = false
			r.startEnter()
		}
	}

	// 顶栏与页签不参与滑动，但同样不能"啪"地跳到新页 —— 让它们随进度过渡。
	dDraw := time.Since(tDraw)
	r.perfDraw += dDraw
	if local {
		r.perfLocalDraw += dDraw
	} else {
		r.perfFullDraw += dDraw
	}
	tBar := time.Now()
	c.SetGlobalAlpha(1)
	c.SetOffset(0, 0)
	c.ClearClip()

	if r.Animating() {
		// 动画中任一端是全出血页（环境）时，顶栏区交给页面自身的大时钟
		// —— 环境页的时钟随页面平移进出，再叠加顶栏小时钟会出重影。
		e := easeInOutCubic(r.animT)
		if !pageFullTop(r.pages[r.animFrom]) && !pageFullTop(r.pages[r.animTo]) {
			// 页名：旧名先淡出、新名后淡入，且**不重叠** ——
			// 两个字在同一位置交叉淡化会叠出一团糊影，宁可中间空一下。
			if e < 0.5 {
				c.SetGlobalAlpha(1 - e*2)
				DrawTopBarM3(c, r.Fonts, r.theme, pageNameOf(r.pages[r.animFrom]),
					hintOf(pageNameOf(r.pages[r.animFrom])))
			} else {
				c.SetGlobalAlpha((e - 0.5) * 2)
				DrawTopBarM3(c, r.Fonts, r.theme, pageNameOf(r.pages[r.animTo]),
					hintOf(pageNameOf(r.pages[r.animTo])))
			}
			c.SetGlobalAlpha(1)
		}
		// 页签 y 按页取：环境/详情 908、系统 937。换页过程中插值，
		// 否则翻到系统页那一瞬页签会"跳"一下。
		ty0, ty1 := tabYOf(r.pages[r.animFrom]), tabYOf(r.pages[r.animTo])
		ty := ty0
		if ty0 != ty1 {
			ty = int(float64(ty0) + float64(ty1-ty0)*e + 0.5)
		}
		DrawDotsT(c, r.accents, r.animFrom, r.animTo, e, ty)
	} else if r.EnterAnimating() {
		// 入场编排期：普通页顶栏内容恒定，照常画上（已在起跑帧上传过，
		// 这里保持画布与屏幕语义一致即可）；环境页是全出血 ——
		// 顶栏区属于编排单元 0（时钟块），绝不能在这里重画成静态版。
		if !pageFullTop(r.pages[r.cur]) {
			DrawTopBarM3(c, r.Fonts, r.theme, pageNameOf(r.pages[r.cur]),
				hintOf(pageNameOf(r.pages[r.cur])))
		}
		acc := r.accents
		if len(acc) > len(r.pages) {
			acc = acc[:len(r.pages)]
		}
		DrawDots(c, acc, r.cur, tabYOf(r.pages[r.cur]))
	} else if pageFullTop(r.pages[r.cur]) {
		// 全出血页（环境）：顶栏区由页面自身绘制。
		// 局部重绘时顶栏只有"分钟"会变 —— 拿分钟做判据，
		// 跨分钟才裁出页面顶部时钟区重画（页内其余卡被 clip 裁掉）。
		minute := d.Now.Minute()
		if !local || minute != r.lastClockMin {
			if local {
				c.RestoreRegion(0, 0, c.W, envTopH)
				c.SetClip(0, 0, c.W, envTopH)
				r.drawPageBody(r.pages[r.cur], d, 1, 0)
				c.ClearClip()
				r.uploadRects = append(r.uploadRects, Rect{0, 0, c.W, envTopH})
			}
			r.lastClockMin = minute
		}
		if !local {
			acc := r.accents
			if len(acc) > len(r.pages) {
				acc = acc[:len(r.pages)]
			}
			DrawDots(c, acc, r.cur, tabYOf(r.pages[r.cur]))
		}
	} else {
		// 普通页顶栏：大页名 + 滑动提示（无小时钟，对照效果稿）。
		// 内容不随时间变化，跨分钟的重画检查保留但内容恒定。
		minute := d.Now.Minute()
		if !local || minute != r.lastClockMin {
			if local {
				c.RestoreRegion(0, 0, c.W, clipTop)
				c.SetClip(0, 0, c.W, clipTop)
				r.uploadRects = append(r.uploadRects, Rect{0, 0, c.W, clipTop})
			}
			DrawTopBarM3(c, r.Fonts, r.theme, pageNameOf(r.pages[r.cur]),
				hintOf(pageNameOf(r.pages[r.cur])))
			c.ClearClip()
			r.lastClockMin = minute
		}
		if !local {
			acc := r.accents
			if len(acc) > len(r.pages) {
				acc = acc[:len(r.pages)]
			}
			DrawDots(c, acc, r.cur, tabYOf(r.pages[r.cur]))
		}
	}

	r.perfBar += time.Since(tBar)
	tUp := time.Now()
	if local && len(r.uploadRects) > 0 {
		r.uploadPartial(r.uploadRects)
	} else {
		r.upload()
	}
	dUp := time.Since(tUp)
	r.perfUp += dUp
	if local {
		r.perfLocalUp += dUp
	} else {
		r.perfFullUp += dUp
	}

	// 记录本帧状态，供下一帧判断能否走局部重绘
	r.lastGen = d.DataGen()
	r.lastEasing = d.Easing()

	r.perfN++
	if local {
		r.perfLocalN++
	} else {
		r.perfFullN++
	}
	if r.perfSince.IsZero() {
		r.perfSince = time.Now()
	}
	if r.perfN > 0 && time.Since(r.perfSince) >= 5*time.Second {
		n := float64(r.perfN)
		el := time.Since(r.perfSince).Seconds()
		per := func(d time.Duration, cnt int) float64 {
			if cnt == 0 {
				return 0
			}
			return float64(d.Microseconds()) / 1000 / float64(cnt)
		}
		// 一条能直接换算成 CPU 的账：每秒各花多少毫秒。
		msLocal := float64(r.perfLocalDraw.Microseconds()) / 1000 / el
		msFull := float64(r.perfFullDraw.Microseconds()) / 1000 / el
		msUp := float64(r.perfUp.Microseconds()) / 1000 / el
		logx.Debugf("【渲染分解】%.0f 帧（局部 %d / 全屏 %d / 跳过 %d）= %.1f+%.1f fps | "+
			"局部帧 %.2fms/帧 共 %.1fms/s | 全屏帧 %.2fms/帧 共 %.1fms/s | 顶栏 %.1fms/s | 上传 %.1fms/s | 全屏出口 needFull %d 天气 %d 数据 %d 空矩形 %d 分钟 %d",
			n, r.perfLocalN, r.perfFullN, r.perfSkipN,
			float64(r.perfLocalN)/el, float64(r.perfFullN)/el,
			per(r.perfLocalDraw, r.perfLocalN), msLocal,
			per(r.perfFullDraw, r.perfFullN), msFull,
			float64(r.perfBar.Microseconds())/1000/el, msUp,
			r.perfFullReason[0], r.perfFullReason[1], r.perfFullReason[2], r.perfFullReason[3], r.perfFullReason[4])
		r.perfN, r.perfLocalN, r.perfFullN = 0, 0, 0
		r.perfFullReason = [5]int{}
		r.perfDraw, r.perfLocalDraw, r.perfFullDraw = 0, 0, 0
		r.perfBar, r.perfUp, r.perfLocalUp, r.perfFullUp = 0, 0, 0, 0
		r.perfSince = time.Now()
	}
}

// 帧决策结果：跳帧（画布已是对的）/ 局部 / 全屏。
const (
	frameSkip = iota
	frameLocal
	frameFull
)

// DataDamaged 可选接口：页面声明"数据采样帧只重画这几张卡"。
//
// 数据代数一变，页面上散落的数字全要刷新 —— 旧实现为此每秒退一次全屏，
// 实测全屏帧 14.5ms、含上传约每秒吃掉 58ms/s，占了整个 CPU 预算的一半。
// 概览页借此把数据帧的重绘面积压到三张数据卡（天气卡除外，见 planFrame）。
// 没实现本接口的页退回全屏 —— 它们有跳帧兜底，2 秒才画 2 帧，不构成瓶颈。
type DataDamaged interface {
	DataRects(d *DrawCtx) []Rect
}

// wxStampOf 天气快照指纹：天气卡上显示的每一个字段都参与。
// 任何一个变了都意味着"天气卡不再是上一帧的样子"，必须整卡重画。
// 末位附带昼夜位（isNight）：天气数据没变但跨过 18:00/06:00 时段边界时，
// 图标（太阳↔月亮）与卡面色相要换 —— 不入指纹的话静态页永远不会重画。
func wxStampOf(d *DrawCtx) string {
	w := d.WeatherNow()
	if !w.OK {
		return ""
	}
	s := fmt.Sprintf("%s|%s|%s|%.1f|%.1f|%.1f|%d",
		w.Kind, w.Desc, w.City, w.TempC, w.MinC, w.MaxC, w.Humidity)
	if isNight() {
		s += "|n"
	} else {
		s += "|d"
	}
	return s
}

// planFrame 静止帧的三选一决策：跳帧 / 局部 / 全屏。
//
// 判定顺序（从最便宜到最贵）：
//  1. needFull / 换页尾帧：画布不可信 → 全屏；
//  2. 天气快照变了：天气卡不在任何 DataRects 里 → 全屏（一次）；
//  3. 数据代数变了或上帧在缓动：页面实现了 DataDamaged 就局部重画数据卡，
//     否则全屏；
//  4. 有常驻动画的页（概览）：图标矩形局部重绘；
//  5. 其余静态页：内容没变 → 跳帧，一次绘制都不做。
//
// 🔴 局部重绘的约定不变：返回矩形之外，页面必须与上一帧逐像素相同。
// 拿不准就返回 nil 走全屏 —— 宁多画，不留残影。
func (r *Renderer) planFrame(d *DrawCtx) ([]Rect, int) {
	if r.needFull || r.animN > 0 {
		r.perfFullReason[0]++
		return nil, frameFull
	}
	if ws := wxStampOf(d); ws != r.lastWx {
		// 只刷新指纹不置 needFull：本帧全屏重画天气卡已经足够，
		// 下一帧起恢复正常节奏。
		r.lastWx = ws
		r.perfFullReason[1]++
		return nil, frameFull
	}
	if d.DataGen() != r.lastGen || r.lastEasing {
		if dd, ok := r.pages[r.cur].(DataDamaged); ok {
			if rc := dd.DataRects(d); len(rc) > 0 {
				return rc, frameLocal
			}
		}
		r.perfFullReason[2]++
		return nil, frameFull
	}
	if p, ok := r.pages[r.cur].(Damaged); ok {
		if rc := p.DamagedRects(d); len(rc) > 0 {
			return rc, frameLocal
		}
		r.perfFullReason[3]++
		return nil, frameFull
	}
	// 无常驻动画的页：数据没动、缓动已结束、分钟没跨 —— 画布就是对的。
	if d.Now.Minute() != r.lastClockMin {
		r.perfFullReason[4]++
		return nil, frameFull // 顶栏时钟要跨分钟，走一次全屏把顶栏带上
	}
	return nil, frameSkip
}

// Invalidate 强制下一帧全屏重绘。点按类交互（风扇调速、亮度）改变页面
// 状态但不经过数据采样，跳帧机制感知不到 —— 点完必须显式叫一声。
func (r *Renderer) Invalidate() { r.needFull = true }

// pageNameOf 取页名（未实现 Named 的页返回空串）
func pageNameOf(p Page) string {
	if p == nil {
		return ""
	}
	if n, ok := p.(Named); ok {
		return n.PageName()
	}
	return ""
}

func (r *Renderer) drawPageBody(p Page, d *DrawCtx, alpha float64, dx int) {
	if p == nil || alpha <= 0.01 {
		return
	}
	c := r.Canvas
	c.SetGlobalAlpha(alpha)
	c.SetOffset(dx, 0)
	// 全出血页（环境）的时钟从 y=6 画起，clip 顶必须放开到 0 ——
	// 否则 96px 大时钟只剩 clipTop(96) 以下的底部残迹（实锤于 2026-10-28 抓屏）。
	top := clipTop
	if pageFullTop(p) {
		top = 0
	}
	c.SetClip(0, top, c.W, clipBot-top)
	p.Draw(c, d)
	c.SetGlobalAlpha(1)
	c.SetOffset(0, 0)
	c.ClearClip()
}

func (r *Renderer) upload() {
	if err := r.tex.Update(nil, unsafe.Pointer(&r.Canvas.Pix[0]), r.Canvas.W*4); err != nil {
		logx.Printf("纹理上传失败: %v", err)
		return
	}
	r.ren.Copy(r.tex, nil, nil)
	r.ren.Present()
}

// uploadPartial 只把给定矩形上传并呈现。
//
// 局部重绘这一帧动过的像素可能只有 140×140，却仍要按整屏
// （376×960×4 ≈ 1.4MB）上传一次 —— 实测上传 1.4ms，是局部重绘之后
// 渲染里最大的单项。按矩形上传后源数据量降到千分之几。
//
// 任意一块出错就整体退回整屏上传：局部刷新一旦缺块，画面会永久残留，
// 宁可多花一次整屏的时间也不能让画面出错。
func (r *Renderer) uploadPartial(rects []Rect) {
	c := r.Canvas
	pitch := c.W * 4
	done := false
	for _, rc := range rects {
		x, y, w, h := rc.X, rc.Y, rc.W, rc.H
		if x < 0 {
			w += x
			x = 0
		}
		if y < 0 {
			h += y
			y = 0
		}
		if x+w > c.W {
			w = c.W - x
		}
		if y+h > c.H {
			h = c.H - y
		}
		if w <= 0 || h <= 0 {
			continue
		}
		sr := sdl.Rect{X: int32(x), Y: int32(y), W: int32(w), H: int32(h)}
		if err := r.tex.Update(&sr, unsafe.Pointer(&c.Pix[(y*c.W+x)<<2]), pitch); err != nil {
			logx.Printf("局部纹理上传失败，退回整屏: %v", err)
			r.upload()
			return
		}
		if err := r.ren.Copy(r.tex, &sr, &sr); err != nil {
			logx.Printf("局部呈现失败，退回整屏: %v", err)
			r.upload()
			return
		}
		done = true
	}
	if !done {
		r.upload()
		return
	}
	r.ren.Present()
}

func easeOutCubic(t float64) float64 {
	if t <= 0 {
		return 0
	}
	if t >= 1 {
		return 1
	}
	u := 1 - t
	return 1 - u*u*u
}

// easeInOutCubic 页面切换用的缓动。
//
// 换掉的是 easeOutCubic —— 它的**起始速度最大、末端速度归零**，
// 也就是"猛甩过去再撞墙停住"。再加 0.3 秒的时长，就成了"生硬"本身。
// 切换是一个"推"的动作，两端都该有加速与减速。
func easeInOutCubic(t float64) float64 {
	if t <= 0 {
		return 0
	}
	if t >= 1 {
		return 1
	}
	if t < 0.5 {
		return 4 * t * t * t
	}
	u := -2*t + 2
	return 1 - u*u*u/2
}

func (r *Renderer) Cleanup() {
	if r.Fonts != nil {
		r.Fonts.Close()
	}
	if r.tex != nil {
		r.tex.Destroy()
	}
	if r.ren != nil {
		r.ren.Destroy()
	}
	if r.window != nil {
		r.window.Destroy()
	}
	ttf.Quit()
	sdl.Quit()
}

// ------------------------------------------------------------
//  旧的 Web 面板兼容接口已移除（2026-10-28）
//
// SetTextColor / LoadBackground 都是空实现，而对应的 /api/textcolor、
// /api/background 路由仍然挂着 —— 等于留了一个「能往 /etc 写文件、
// 界面毫无反应」的入口。新 UI 用内置渐变背景与主题配色，直接删掉。
// ------------------------------------------------------------
