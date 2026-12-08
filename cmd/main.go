package main

import (
	"net/http"
	"sync"

	"fmt"
	"os"
	"sync/atomic"
	"time"

	"github.com/veandco/go-sdl2/sdl"

	"r1-toolbox/internal/alerts"
	"r1-toolbox/internal/config"
	"r1-toolbox/internal/hardware"
	"r1-toolbox/internal/history"
	"r1-toolbox/internal/logx"
	"r1-toolbox/internal/monitor"
	"r1-toolbox/internal/netinfo"
	"r1-toolbox/internal/screen"
	"r1-toolbox/internal/ui"
	"r1-toolbox/internal/watchdog"
	"r1-toolbox/internal/web"
)

// 版本信息由 -ldflags 注入（见 Makefile）：
//
//	go build -ldflags "-X main.version=v0.6.0 -X main.commit=a1b2c3d"
//
// 硬编码在源码里的话，屏幕上的版本号与 git tag 迟早对不上。
var (
	version = "dev"
	commit  = "dev"
)

// clockModeText 日志用：把布尔值翻成人话
func clockModeText(h24 bool) string {
	if h24 {
		return "24 小时制"
	}
	return "12 小时制"
}

// netProbe 公网连通性的轻量探测：连续失败交给告警引擎做防抖，
// 这里只负责"此刻通不通"。30s 缓存 —— 10s 一轮的告警检查不该
// 每轮都真发请求（那是对上游端点的小型 DDoS）。
type netProbeState struct {
	mu     sync.Mutex
	ok     bool
	at     time.Time
	client *http.Client
}

func newNetProbe() *netProbeState {
	return &netProbeState{ok: true, client: &http.Client{Timeout: 4 * time.Second}}
}

func (p *netProbeState) reachable() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if time.Since(p.at) < 30*time.Second {
		return p.ok
	}
	resp, err := p.client.Get("https://connect.rom.miui.com/generate_204")
	ok := err == nil && resp != nil && resp.StatusCode == 204
	if resp != nil {
		resp.Body.Close()
	}
	if !ok {
		logx.Printf("【网络】探测失败 err=%v", err)
	}
	p.ok, p.at = ok, time.Now()
	return p.ok
}

const (
	// 帧率分档。
	//
	// 页面滑动单独给 60fps：376px 宽的位移在 0.38s 内完成，
	// 30fps 只有 11 帧、每帧跳 34px —— 无论缓动怎么调都会"一顿一顿"。
	//
	// 入场编排（滑动结束后的卡片错峰浮入）30fps：位移只有 10px，
	// 30fps 已是丝滑区间，再翻倍只是白烧 CPU。
	//
	// 静止（既没有换页也没有缓动）8fps 心跳，配合跳帧机制，
	// 静态页 8 帧里 7 帧什么都不画，纯粹保触摸响应。
	fpsSlide = 60
	fpsEnter = 30
	fpsEase  = 12
	fpsIdle  = 8

	// bannerHold 触摸屏幕后横幅继续显示多久。
	// 到期只隐藏横幅，告警本身仍活跃；告警内容一变会重新显示。
	bannerHold = 5 * time.Second
)

// 命令行只做两件事：查版本、看用法；不带参数时才进入常驻显示循环。
//
// 加这一段之前，`r1-toolbox --version` 会被当成普通启动 —— 在已经跑着服务的
// 机器上执行它等于起第二个实例，和 systemd 那个抢 DRM，屏幕会闪一下再恢复。
// 安装脚本要确认装上了什么版本，排障时也总要问一句，得有条安全的路。
func printVersionOrHelp() bool {
	for _, a := range os.Args[1:] {
		switch a {
		case "-version", "--version", "-v":
			fmt.Printf("r1-toolbox %s (%s)\n", version, commit)
			return true
		case "-h", "--help":
			fmt.Print(`R1 FrontScreen — 海康 R1 / R1X 前置触摸屏

用法：
  r1-toolbox              启动显示服务（由应用中心或 systemd 管理）
  r1-toolbox --version    打印版本与提交后退出
  r1-toolbox --help       打印这段说明

配置：
  应用中心安装  $TRIM_PKGETC/config.yaml
  命令行安装    /etc/r1-toolbox/config.yaml

服务：
  应用中心      应用中心「R1 前置屏」→ 启动 / 停止
  命令行        systemctl status r1-toolbox

日志：
  应用中心      $TRIM_PKGVAR/service.log
  命令行        journalctl -u r1-toolbox -f
`)
			return true
		}
	}
	return false
}

func main() {
	if printVersionOrHelp() {
		return
	}

	logx.Printf("R1 Toolbox %s (%s) 启动中...", version, commit)

	// ---------------- 配置 ----------------
	store, err := config.NewStore(config.ConfigPath())
	if err != nil {
		// 读不出来时用默认值继续（屏幕必须能亮），但错误必须打出来 ——
		// 静默回落会让用户的亮度/风扇曲线在毫无提示的情况下全部丢失。
		logx.Printf("配置读取失败，已用默认值启动: %v", err)
	}
	cfg := store.Get()

	if cfg.Debug || os.Getenv("R1_DEBUG") == "1" {
		logx.SetDebug(true)
		logx.Printf("明细日志已开启（性能/采样审计）")
	}

	ui.Version = version

	// 版本号在屏上被弱化了（用户不需要看它是第几版），但排查时必须能查 ——
	// 放在启动日志第一行，`journalctl -u r1-toolbox | head -3` 一眼就看到。
	logx.Printf("R1 FrontScreen %s 启动", version)

	// ---------------- 硬件 ----------------
	mon := monitor.NewSystemMonitor()

	fanCtrl := hardware.NewFanController()
	fanCtrl.SetCPUTempRange(cfg.Fan.CPU.MinTemp, cfg.Fan.CPU.MaxTemp)
	fanCtrl.SetHDDTempRange(cfg.Fan.HDD.MinTemp, cfg.Fan.HDD.MaxTemp)
	fanCtrl.SetCPUMode(cfg.Fan.CPU.Mode)
	fanCtrl.SetHDDMode(cfg.Fan.HDD.Mode)
	// 机箱风扇的自动调速改为跟踪**真实盘体温度**（多盘取最高）。
	// 数据源就是硬盘页用的那个 DiskMonitor —— 屏幕上看到的盘温与调速用的盘温
	// 永远同源，不会出现"界面 37°C、风扇却按 48°C 吹"这种对不上的情况。
	fanCtrl.SetHDDTempSource(func() float64 { return mon.Disk.MaxDiskTemp() })
	fanCtrl.Init()

	rgbCtrl := hardware.NewRGBController()
	rgbCtrl.SetMode(cfg.RGB.Mode, cfg.RGB.Color)

	// 背光路径：配置优先，为空则现场探测。
	//
	// 配置里存的是完整 PCI 绝对路径（.../card0/card0-DSI-1/...），而实际机器
	// 可能是 card1 —— 路径失效时读写都会失败，表现是「亮度显示 0%、怎么调
	// 都没反应」，且没有任何报错（2026-12-05 应用中心差评的根因）。
	// 所以这里不只判空：真读一次，失败就换 /sys/class/backlight 的稳定软链。
	brightnessPath := cfg.Hardware.BrightnessPath
	if brightnessPath == "" {
		brightnessPath = hardware.DiscoverBrightnessPath()
	}
	brightness := hardware.NewBrightnessController(
		brightnessPath, 0, hardware.ReadMaxBrightness(brightnessPath, 96000))
	if _, err := brightness.Get(); err != nil {
		if alt := hardware.DiscoverBrightnessPath(); alt != "" && alt != brightnessPath {
			logx.Printf("【背光】配置路径不可读（%v），改用 %s", err, alt)
			brightnessPath = alt
			brightness = hardware.NewBrightnessController(
				alt, 0, hardware.ReadMaxBrightness(alt, 96000))
		} else {
			logx.Printf("【背光】配置路径不可读（%v），亮度调节将不可用", err)
		}
	}

	// ---------------- 屏幕状态机 ----------------
	//
	// 渲染器依赖 screenCtl（系统页的亮度滑条要读写它），screenCtl 又需要
	// 一个回调控渲染器 —— 用 atomic 指针打破这个循环，顺便保证回调
	// 在不同协程里读到的是同一个渲染器实例。
	var rendererPtr atomic.Pointer[ui.Renderer]

	screenCtl := screen.New(brightness,
		cfg.Screen.Brightness, cfg.Screen.NightBrightness,
		ui.IsNight,
		func(off bool) {
			if r := rendererPtr.Load(); r != nil {
				r.SetScreenOff(off)
			}
		},
		func(day, night int) {
			// 手动亮度落盘：夜里调的亮度记到 night，白天调的记到 day，
			// 这样跨界之后用户的选择还在。
			if err := store.Update(func(c *config.Config) {
				c.Screen.Brightness = day
				c.Screen.NightBrightness = night
			}); err != nil {
				logx.Printf("保存亮度配置失败: %v", err)
			}
		})

	// ---------------- Web 面板鉴权 ----------------
	//
	// 2026-12-05 洋哥定的默认流程：装好即用。
	// 不再自动生成令牌，也不再要求用户在后台里输令牌 —— 自动生成会让
	// 每个新装用户都被弹窗挡一次，而令牌又只显示在屏幕上，等于把
	// 「能不能用」变成一道必答题。
	//
	// web.auth=false（默认）= 免登录；改成 true 才启用令牌校验，
	// 且此时 token 必须非空，否则所有 /api/* 直接拒绝（防止误以为有保护）。
	switch {
	case !cfg.Web.Enabled:
		logx.Printf("Web 面板已在配置中禁用")
	case !cfg.Web.Auth:
		logx.Printf("Web 面板：免登录模式（web.auth=false），局域网内可直接访问")
	case cfg.Web.Token == "":
		logx.Printf("Web 面板：已启用鉴权但 token 为空，所有 /api/* 将拒绝访问")
	default:
		logx.Printf("Web 面板：已启用令牌鉴权")
	}

	// ---------------- 渲染器 ----------------
	renderer, err := ui.NewRenderer(mon, fanCtrl, screenCtl)
	if err != nil {
		logx.Printf("渲染器初始化失败: %v", err)
		os.Exit(1)
	}
	defer renderer.Cleanup()
	rendererPtr.Store(renderer)
	// 免登录时不要把旧令牌交给渲染器：系统页要显示「面板免登录」，
	// 而不是一个点了也没内容的「点按显示」入口。
	if wc := store.Get().Web; wc.Auth {
		renderer.Ctx.WebToken = wc.Token
	}

	// 显示设置：主题必须在首帧之前定下来，否则用户会先看到 ink 闪一下
	// 再跳到他选的主题（rebuildBackground + needFull 也白做一次）。
	dc := store.Get().Display
	if dc.Theme != "" && dc.Theme != renderer.Theme().Name {
		renderer.SetTheme(dc.Theme)
	}
	renderer.ApplyDisplay(dc)
	renderer.ApplyPages(dc.EnabledPages())

	// 启动即按昼夜定亮度：夜里重启服务不再被白天亮度闪一下眼
	brightness.Set(screenCtl.Target())
	logx.Printf("背光初始值 %d（%s）", screenCtl.Target(), dayNightText())

	go fanCtrl.Run()

	// ---------------- 后台采样 ----------------
	//
	// CPU/内存/网络 2 秒、磁盘/Docker 60 秒，全部在独立协程里跑。
	// 渲染线程每帧只取一次快照（值拷贝），smartctl 的 359ms 与
	// Docker socket 的 3 秒超时再也卡不到触摸响应。
	sampler := monitor.NewSampler(mon, time.Duration(cfg.Display.SampleSec)*time.Second)
	sampler.Start()
	defer sampler.Stop()

	// ---------------- 外网信息（公网 IP / 天气）----------------
	netSvc := netinfo.New()
	netSvc.Start()
	renderer.Ctx.Net = netSvc

	// 系统页协议：关闭屏幕按钮走统一状态机
	renderer.Ctx.OnScreenOff = func() { screenCtl.Off("界面按钮") }

	// 启动首帧渲染完成后播一次入场编排（卡片错峰浮入）
	renderer.ArmEnter()

	// ---------------- 异常横幅 + Bark（P2）----------------
	//
	// 引擎不认识 monitor —— main 把各数据源装进 Inputs 喂给它。
	// 公网探测独立于 netinfo 的 30 分钟 IP 轮询：掉线检测要分钟级，
	// 且结果带 30s 缓存，不在渲染/采样路径上。
	alertLog := alerts.LogPath
	bark := alerts.NewBark(func() string { return store.Get().Alerts.BarkURL })
	alertEng := alerts.NewEngine(func() alerts.Config {
		a := store.Get().Alerts
		return alerts.Config{
			Enabled:  a.Enabled,
			TempWarn: a.TempWarn, TempCrit: a.TempCrit,
			BarkOn:   a.Enabled && a.BarkURL != "",
			Debounce: a.Debounce,
			Silence:  time.Duration(a.SilenceMin) * time.Minute,
		}
	}, alertLog, bark)
	renderer.SetBanner(alertEng.CurrentView())
	alertEng.OnChange(func(v *alerts.View) { renderer.SetBanner(v) })

	netProbe := newNetProbe()
	go alertEng.Run(10*time.Second, func() alerts.Inputs {
		snap := mon.Snapshot()
		cpuRPM, hddRPM := fanCtrl.GetFanSpeeds()
		smartBad, smartDetail := monitor.SMARTBad(mon.Disk.BaseDevices())

		// snap.Docker 可能为 nil（读不到 Docker socket），直接解引用会
		// panic —— 整个进程每 10 秒被干一次，表现为屏幕反复重启、告警横幅
		// 反复重来（2026-12-06 实机抓到 goroutine 70 SIGSEGV）。
		// 用 -1 表示「未知」：既不触发容器告警，也不把已触发的误判成恢复。
		dockerAbnormal := -1
		if snap.Docker != nil {
			dockerAbnormal = snap.Docker.ContainersAbnormal
		}

		return alerts.Inputs{
			Now:            time.Now(),
			CPUTemp:        snap.CPUTemp,
			MaxDiskTemp:    mon.Disk.MaxDiskTemp(),
			SMARTBad:       smartBad,
			SMARTDetail:    smartDetail,
			DockerAbnormal: dockerAbnormal,
			FanRPM:         [2]int{cpuRPM, hddRPM},
			FanSensorStale: fanCtrl.StaleSensorNames(),
			NetOK:          netProbe.reachable(),
		}
	})

	// ---------------- 24 小时历史（P4）----------------
	//
	// 每 2 秒喂一个瞬时样本，Store 内部按自然分钟聚合、满一分钟才落库。
	// 独立协程而不是塞进采样器：历史只是观测，写库慢（磁盘 IO）绝不能
	// 拖住采样 —— smartctl 卡 359ms 拖死触摸的教训还在 sampler.go 注释里。
	var hist *history.Store
	if h, herr := history.Open(history.Path); herr != nil {
		logx.Printf("【历史】未启用: %v", herr)
	} else {
		hist = h
		go func() {
			t := time.NewTicker(2 * time.Second)
			defer t.Stop()
			for range t.C {
				snap := mon.Snapshot()
				maxPct := 0.0
				for _, v := range mon.Disk.GetVolumes() {
					if v.UsedPercent > maxPct {
						maxPct = v.UsedPercent
					}
				}
				hist.Add(history.Sample{
					CPU: snap.CPUPercent, Mem: snap.MemPercent,
					Temp: snap.CPUTemp, Disk: maxPct,
					NetRx: snap.NetRecvMBps, NetTx: snap.NetSendMBps,
				})
			}
		}()
		logx.Printf("【历史】已启用（%s，保留 %d 小时）", history.Path, int(history.Retain.Hours()))
	}

	// ---------------- Web 面板 ----------------
	//
	// 免登录模式（web.auth=false）不需要令牌，不能再用 "Token != """ 当启动条件
	// —— 否则配置里没有令牌时面板直接不启动，浏览器只能看到"无法连接服务器"。
	// 只有显式开启鉴权时才要求令牌非空（空令牌在 auth=true 下本来就是配置错误）。
	if cfg.Web.Enabled && (!cfg.Web.Auth || cfg.Web.Token != "") {
		webServer := web.NewServer(mon, fanCtrl, rgbCtrl, brightness, store, screenCtl)
		// 实时预览：面板要看屏上现在显示什么 —— 同一份快照离屏重绘
		webServer.Preview = func(page string) ([]byte, error) {
			return renderer.PreviewPNG(page)
		}
		webServer.Alerts = alertEng
		webServer.Bark = bark
		webServer.History = hist
		// 面板改了显示设置 → 立刻反映到屏幕上（不必重启服务）
		webServer.OnDisplay = func(dc config.DisplayConfig) {
			pages := dc.EnabledPages()
			if dc.Theme != renderer.Theme().Name {
				renderer.SetTheme(dc.Theme)
			}
			renderer.ApplyDisplay(dc)
			renderer.RequestPages(pages)
			logx.Printf("【显示】主题 %s · %s · 天气 %v · 采样 %d 秒 · 页面 %v",
				dc.Theme, clockModeText(dc.Clock24), dc.Weather, dc.SampleSec,
				dc.EnabledPages())
		}
		go func() {
			addr := fmt.Sprintf(":%d", cfg.Web.Port)
			logx.Printf("Web 面板启动在 %s", addr)
			if err := webServer.Run(addr); err != nil {
				logx.Printf("Web 服务器错误: %v", err)
			}
		}()
	}

	// ---------------- 触摸 ----------------
	useSDLTouch := false
	touchHandler, err := ui.NewTouchHandlerWithI2C()
	if err != nil {
		logx.Printf("I2C触摸屏直连不可用（R1固件预期行为），已回退SDL触摸: %v", err)
		touchHandler = ui.NewTouchHandler()
		useSDLTouch = true
	} else {
		logx.Println("使用 I2C 触摸屏")
		defer touchHandler.Close()
	}

	startTime := time.Now()
	screenTimeout := time.Duration(cfg.Screen.Timeout) * time.Second
	if screenTimeout <= 0 {
		logx.Println("屏幕模式: 常亮（不自动息屏）")
	}

	slideDur := time.Second / fpsSlide
	idleDur := time.Second / fpsIdle
	easeDur := time.Second / fpsEase
	enterDur := time.Second / fpsEnter

	configReloadTicker := time.NewTicker(5 * time.Second)
	defer configReloadTicker.Stop()

	// 处理点击：派发给当前页（若支持）
	dispatchTap := func(x, y int) {
		if screenCtl.IsOff() {
			return
		}
		// 按压脉冲：点到的卡片会闪一层极淡的光（260ms 衰减）
		renderer.Ctx.RegisterPress(x, y)
		if tp, ok := renderer.CurrentPage().(ui.Tappable); ok {
			tp.Tap(x, y, renderer.Ctx)
			// 点按会改页面状态（风扇模式、亮度读数等），这些不经数据采样，
			// 跳帧机制感知不到 —— 显式强制下一帧全屏重绘，反馈才不会"卡 2 秒"。
			renderer.Invalidate()
		}
	}

	logx.Printf("初始化完成，共 %d 个页面", renderer.PageCount())
	watchdog.Ready()

	// ---------------- 主循环 ----------------
	running := true
	// 唤醒屏幕的那一次触摸序列要整体吞掉：手指按下时唤醒、抬起时才产生"点击"，
	// 若不吞掉，唤醒动作会顺带触发底下的按钮（例如又按到「关闭屏幕」）。
	var swallowUntil time.Time

	lastDataGen := uint64(0)
	lastNightCheck := time.Now()
	var lastBeat time.Time
	beatEvery := watchdog.Interval()

	for running {
		frameStart := time.Now()

		// ---------------- SDL 事件 ----------------
		for event := sdl.PollEvent(); event != nil; event = sdl.PollEvent() {
			if _, ok := event.(*sdl.QuitEvent); ok {
				logx.Println("收到退出信号")
				running = false
				continue
			}

			// 触摸/鼠标事件是 SDL 唯一可能把指针重新显示出来的时机，这里保持关闭。
			if v, _ := sdl.ShowCursor(sdl.QUERY); v == sdl.ENABLE {
				sdl.ShowCursor(sdl.DISABLE)
				logx.Println("鼠标指针被重新打开，已再次隐藏")
			}

			gesture, tap := touchHandler.HandleEvent(event)

			// 消化唤醒序列：收到抬起事件即解除，另有 2 秒兜底
			if swallowUntil.After(frameStart) {
				switch e := event.(type) {
				case *sdl.TouchFingerEvent:
					if e.Type == sdl.FINGERUP {
						swallowUntil = time.Time{}
					}
				case *sdl.MouseButtonEvent:
					if e.Type == sdl.MOUSEBUTTONUP {
						swallowUntil = time.Time{}
					}
				}
				continue
			}

			woke := false
			if useSDLTouch {
				switch event.(type) {
				case *sdl.TouchFingerEvent, *sdl.MouseButtonEvent:
					screenCtl.MarkActive()
					if screenCtl.IsOff() {
						screenCtl.Wake()
						woke = true
						swallowUntil = frameStart.Add(2 * time.Second)
					} else {
						// 亮屏时的触摸：横幅 5 秒后自动隐藏。
						// 唤醒那一下不计时 —— 屏幕刚亮，用户还没看见横幅。
						// 连续触摸只是把截止时刻往后推，不会叠加计时器。
						renderer.HoldBanner(bannerHold)
					}
				}
			}
			if woke {
				continue
			}

			switch gesture {
			case ui.GestureSwipeLeft:
				renderer.SwitchPage(1)
			case ui.GestureSwipeRight:
				renderer.SwitchPage(-1)
			case ui.GestureSwipeUp:
				renderer.NextTheme()
			}

			if tap != nil {
				dispatchTap(int(tap.X), int(tap.Y))
			}
		}

		// ---------------- I2C 触摸 ----------------
		if !useSDLTouch && touchHandler != nil {
			if g := touchHandler.ReadI2CTouch(); g != ui.GestureNone {
				screenCtl.MarkActive()
				if !screenCtl.IsOff() {
					renderer.HoldBanner(bannerHold)
				}
				screenCtl.Wake()
				switch g {
				case ui.GestureSwipeLeft:
					renderer.SwitchPage(1)
				case ui.GestureSwipeRight:
					renderer.SwitchPage(-1)
				case ui.GestureSwipeUp:
					renderer.NextTheme()
				}
			}
			if tap := touchHandler.ReadTap(); tap != nil {
				screenCtl.MarkActive()
				if !screenCtl.IsOff() {
					renderer.HoldBanner(bannerHold)
				}
				dispatchTap(int(tap.X), int(tap.Y))
			}
		}

		// ---------------- 配置热重载 ----------------
		select {
		case <-configReloadTicker.C:
			if fresh, err := config.LoadFrom(store.Path()); err == nil {
				screenTimeout = time.Duration(fresh.Screen.Timeout) * time.Second
				screenCtl.SetDayNight(fresh.Screen.Brightness, fresh.Screen.NightBrightness)
				// P6：风扇映射热重载 —— 配置文件被外部改动也生效。
				// 两个方法的内部判等：值没变直接返回，不刷日志、不写 hwmon。
				fanCtrl.SetPWMIndex("cpu", fresh.Fan.CPU.PWMIndex)
				fanCtrl.SetPWMIndex("hdd", fresh.Fan.HDD.PWMIndex)
				fanCtrl.SetTempSensor("cpu", fresh.Fan.CPU.TempSensor)
				fanCtrl.SetTempSensor("hdd", fresh.Fan.HDD.TempSensor)
				store.Replace(*fresh)
				if fresh.Debug != cfg.Debug {
					logx.SetDebug(fresh.Debug)
					cfg.Debug = fresh.Debug
				}
			}
		default:
		}

		// ---------------- 夜间自动调暗（每 30s 检查一次昼夜切换）----------------
		//
		// 只在切换瞬间调一次，不做周期拉回 —— 夜间通过 Web 面板手动调的
		// 亮度不会被覆盖，一直保留到下一次跨界。状态全在 screenCtl 里，
		// Web 息屏时这里不会再"顺手把屏点亮"。
		if time.Since(lastNightCheck) >= 30*time.Second {
			lastNightCheck = frameStart
			screenCtl.SyncNight()
		}

		// ---------------- 数据变化 → 通知重绘 ----------------
		//
		// 采样在后台跑，主循环只比较版本号。版本变了说明屏幕上的数字
		// 该刷新了，退一次全屏（或让页面走局部矩形）。
		if v := sampler.Version(); v != lastDataGen {
			lastDataGen = v
			renderer.Ctx.BumpData()
		}

		// ---------------- 自动息屏（timeout 为 0 时常亮）----------------
		// 活动时间统一由 screenCtl 记录：触摸、Web 点亮、调亮度都会刷新。
		// 旧实现只看主循环的 lastTouchTime，Web 点亮之后仍判为「已空闲」，
		// 下一帧立刻关屏（唤醒与关屏落在同一秒）。
		if screenTimeout > 0 && !screenCtl.IsOff() && screenCtl.IdleFor(frameStart) > screenTimeout {
			screenCtl.Off("超时自动息屏")
		}

		// ---------------- 看门狗心跳 ----------------
		//
		// 主循环活着就等于心跳。若某天某个调用把主循环卡死，systemd 会在
		// WatchdogSec 后杀掉进程重启 —— 而不是让屏幕定格在一小时前的画面。
		if time.Since(lastBeat) >= beatEvery {
			lastBeat = frameStart
			watchdog.Watchdog()
		}

		// ---------------- 渲染 ----------------
		// Tick 放在判定之前：换页刚被触发的那一帧就要立刻切到 60fps，
		// 否则第一帧仍按静止档的 125ms 间隔走，动画开场就少掉两帧。
		renderer.Ctx.Now = time.Now()
		renderer.Ctx.T = frameStart.Sub(startTime).Seconds()
		renderer.Tick(frameStart)
		switching := renderer.Animating()
		animating := switching || renderer.Ctx.NeedsAnim()
		renderer.Ctx.BeginFrame()
		renderer.Render(renderer.Ctx)

		// ---------------- 帧率控制 ----------------
		//
		// 滑动 60fps（位移敏感）> 入场编排 30fps（10px 上浮，30 已丝滑）>
		// 数值缓动 12fps（0.16s 过渡落 2 帧）> 静止 8fps 心跳。
		target := idleDur
		if screenCtl.IsOff() {
			target = time.Second // 息屏时画面全黑，无需高频重绘
		} else if switching {
			target = slideDur // 滑动：最高优先级
		} else if renderer.EnterAnimating() {
			target = enterDur
		} else if animating {
			target = easeDur
		}
		if spent := time.Since(frameStart); spent < target {
			time.Sleep(target - spent)
		}
	}

	logx.Println("R1 Toolbox 退出")
}

// dayNightText 当前昼夜状态的中文描述（仅用于启动日志）
func dayNightText() string {
	if ui.IsNight() {
		return "夜间窗口"
	}
	return "日间"
}
