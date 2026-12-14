//go:build windows

package main

import (
	"context"
	"embed"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"deskpinmemo/internal/app"
	"deskpinmemo/internal/datadir"
	"deskpinmemo/internal/logx"
	"deskpinmemo/internal/regtrace"
	"deskpinmemo/internal/scheduler"
	"deskpinmemo/internal/service"
	"deskpinmemo/internal/store"
	"deskpinmemo/internal/winsys"

	"github.com/wailsapp/wails/v2"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"
	"github.com/wailsapp/wails/v2/pkg/options/windows"
	"github.com/wailsapp/wails/v2/pkg/runtime"
)

//go:embed all:frontend/dist
var assets embed.FS

// timeChangeLog 限制「系统时间变更」日志的频率（自动对时一天会触发几十次）。
var timeChangeLog = logx.NewEvery(time.Hour)

// resumeLog 合并同一次唤醒的两条系统通知。
var resumeLog = logx.NewEvery(time.Minute)

// windowTitle 是窗口唯一标题，用于在进程内定位 HWND。
const windowTitle = "DeskPinMemo-Sticky"

func main() {
	exe, _ := os.Executable()
	if os.Getenv("DESKPIN_ALLOW_TEMP") == "" && datadir.RunningFromTempOrArchive(exe, os.TempDir()) {
		// 在压缩包里直接双击 exe：旁边没有 portable.flag，数据和注册表项会散落到系统目录
		fatalDialog("检测到程序正在压缩包或系统临时目录中运行：\n" + filepath.Dir(exe) +
			"\n\n请先把整个压缩包完整解压到一个固定的文件夹（例如 D:\\Tools\\DeskPinMemo），再运行其中的 DeskPinMemo.exe。")
		return
	}
	cfgDir, portable := resolveConfigDir(exe)
	if portable {
		if err := datadir.EnsureWritable(cfgDir); err != nil {
			fatalDialog("绿色版需要在程序所在文件夹里创建 data 子目录保存数据，但该位置不可写：\n" + cfgDir +
				"\n\n原因：" + err.Error() + "\n\n请把程序文件夹复制到可写的位置（如 D:\\Tools）后再运行。")
			return
		}
	}
	// 数据目录（data.db 与 backups）可自定义（FR-605）；日志、WebView 缓存、图标留在配置目录
	res := datadir.Resolution{Dir: cfgDir}
	if !portable {
		res = datadir.Resolve(cfgDir)
	}
	dataDir := res.Dir
	if lw, err := logx.Open(filepath.Join(cfgDir, "logs")); err == nil {
		log.SetOutput(lw)
		defer lw.Close()
	}
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	// 「启动」这一行等真正启动（Wails 的 OnStartup）时才记：重复打开程序时，新进程在那之前就把已有窗口激活并退出了，
	// 不记这一行就不会被误以为程序重启过。启动前就失败的话，在报错前补记。
	var startOnce sync.Once
	logStart := func() {
		startOnce.Do(func() {
			log.Printf("启动 DeskPin Memo %s，配置目录 %s，数据目录 %s", version, cfgDir, dataDir)
			if res.Fallback != "" {
				log.Print(res.Fallback)
			}
		})
	}

	opts := store.Options{}
	if res.Custom || portable { // 自定义（可能是网盘）目录、绿色版（可能在 U 盘上）：用单文件回滚日志模式，没有 -wal/-shm 伴生文件，
		// 文件夹整体拷走更安全
		opts.JournalMode = "DELETE"
	}
	st, err := store.Open(filepath.Join(dataDir, "data.db"), opts)
	if err != nil {
		logStart()
		log.Printf("打开数据库失败: %v", err)
		fatalDialog("无法打开数据库：" + err.Error())
		return
	}
	defer st.Close()
	svc, err := service.New(st, dataDir, service.Options{ConfigDir: cfgDir, Portable: portable, Fallback: res.Fallback, SystemProxy: winsys.SystemProxy(), Version: version})
	if err != nil {
		logStart()
		log.Printf("初始化服务失败: %v", err)
		fatalDialog("初始化失败：" + err.Error())
		return
	}
	a := app.New(svc, &app.NopShell{}, version)
	d := &daemon{app: a, svc: svc, exe: exe, dataDir: cfgDir, silent: hasArg("--autostart"), logStart: logStart}

	err = wails.Run(&options.App{
		Title:             windowTitle,
		Width:             app.DefaultW,
		Height:            app.DefaultH,
		DisableResize:     true, // 缩放由前端缩放柄 + Go 层完成
		Frameless:         true,
		StartHidden:       true,
		HideWindowOnClose: true,
		// 窗口底色（画刷）：启动和缩放时露出的颜色。默认便签黄，之后随便签颜色更新。
		// 注意窗口并不透明（WindowIsTranslucent 关闭），透明度由 winsys 用窗口级 alpha 实现。
		BackgroundColour: &options.RGBA{R: 0xFF, G: 0xF3, B: 0xB0, A: 255},
		AssetServer:      &assetserver.Options{Assets: assets},
		Bind:             []interface{}{a},
		OnStartup:        d.startup,
		OnDomReady:       d.domReady,
		OnShutdown:       d.shutdown,
		SingleInstanceLock: &options.SingleInstanceLock{
			UniqueId:               "9b6f3c1e-0d55-4d0a-9d0e-DeskPinMemo",
			OnSecondInstanceLaunch: d.secondInstance, // NFR-07：重复启动时激活已有实例
		},
		Windows: &windows.Options{
			WebviewIsTransparent: true,
			WindowIsTranslucent:  false,
			DisableWindowIcon:    true,
			WebviewUserDataPath:  filepath.Join(cfgDir, "webview"),
		},
	})
	if err != nil {
		logStart()
		log.Printf("运行失败: %v", err)
	}
}

// daemon 把 Wails 生命周期与 Win32 外壳、调度器、服务连接起来。
type daemon struct {
	app     *app.App
	svc     *service.Service
	exe     string
	dataDir string // 配置目录（图标等）；数据库位置由 service 管理
	silent  bool   // --autostart 启动

	logStart func() // 记「启动」那一行（只记一次）

	toaster  *winsys.Toaster
	iconPath string
	regMu    sync.Mutex
	regState *regtrace.State // 上一次应用到注册表的状态；nil = 尚未应用（刚启动）

	ctx    context.Context
	cancel context.CancelFunc
	shell  *winsys.Shell
	loop   *winsys.Loop
	sched  *scheduler.Scheduler
	once   sync.Once
}

func (d *daemon) startup(ctx context.Context) {
	if d.logStart != nil {
		d.logStart()
	}
	d.ctx, d.cancel = context.WithCancel(ctx)
	emit := func(ev string, data any) { runtime.EventsEmit(ctx, ev, data) }
	d.app.Emit = emit
	d.svc.Emit = emit
}

func (d *daemon) domReady(ctx context.Context) {
	d.once.Do(func() { d.init(ctx) }) // DomReady 在页面刷新时会重复触发，初始化只做一次
}

func (d *daemon) init(ctx context.Context) {
	h, err := winsys.FindWindow(windowTitle, 5*time.Second)
	if err != nil {
		log.Printf("定位窗口失败: %v", err)
		return
	}
	sh := winsys.NewShell(func() { runtime.Quit(ctx) })
	sh.Attach(h)
	// Ctrl 临时恢复交互时通知前端（标题栏徽标变化），既是反馈也便于确认 Ctrl 检测是否生效
	sh.OnInteractive = func(on bool) { d.svc.Emit("window:interactive", on) }
	d.shell = sh
	d.app.SetShell(sh)

	d.iconPath = winsys.PrepareIcon(d.dataDir) // 只写数据目录
	d.toaster = &winsys.Toaster{IconPath: d.iconPath}
	d.app.Notify = func(tag, title, body string) error { // 结果由 Toaster 统一记日志
		return d.toaster.Notify(scheduler.Notification{Tag: tag, Title: title, Body: body})
	}
	settings := d.svc.GetSettings()
	d.applySettings(settings)

	loop, err := winsys.StartLoop(winsys.Callbacks{
		OnQuick:        d.app.OpenQuick,
		OnToggle:       func() { d.app.ToggleVisible() },
		OnClickThrough: func() { _, _ = d.app.ToggleClickThrough() },
		OnBoss:         func() { _, _ = d.app.ToggleBossMode() },
		BossOn:         d.app.BossMode,
		OnResume: func() {
			// 一次唤醒 Windows 会先后发两条通知（自动唤醒 / 用户唤醒）：日志只记一行，重新计算照做（可重复）
			if ok, _ := resumeLog.Allow(time.Now()); ok {
				log.Print("系统唤醒：重新计算提醒")
			}
			d.sched.Kick()
			sh.Repin()
			d.svc.NewsResume()
		},
		OnTimeChange: func() {
			// 自动对时会频繁触发：一小时内只记一条，并附上省略的次数
			if ok, n := timeChangeLog.Allow(time.Now()); ok && n > 0 {
				log.Printf("系统时间变更：重新计算提醒（过去一小时内另有 %d 次，多为自动对时）", n)
			} else if ok {
				log.Print("系统时间变更：重新计算提醒")
			}
			d.sched.Kick()
		},
		OnTaskbar:      func() { log.Print("资源管理器重启：重新钉在桌面"); sh.Repin() },
		OnDisplay:      func() { sh.SetBounds(sh.Bounds()) },
		OnMenu:         d.menu,
		OnEndSession:   func() { d.app.Quit() },
		OnCtrl:         sh.OnCtrl,
		ClickThroughOn: d.app.ClickThroughEnabled,
	}, d.dataDir)
	if err != nil {
		log.Printf("启动消息循环失败: %v", err)
	} else {
		d.loop = loop
		sh.SetLoop(loop)
		d.registerHotkeys(settings)
	}

	// 通知与调度
	toaster := d.toaster
	d.svc.Kick = func() {
		if d.sched != nil {
			d.sched.Kick()
		}
	}
	d.svc.OnOverdue = sh.SetOverdueBadge
	d.svc.OnSettings = d.applySettings
	d.sched = scheduler.New(scheduler.Config{
		Source:        d.svc.Store(),
		Notifier:      notifier{toaster: toaster, app: d.app},
		DND:           d.svc.DND,
		StrongEnabled: func() bool { return d.svc.GetSettings().StrongReminder },
		OnFired:       func() { d.svc.Emit("data:changed", nil); sh.SetOverdueBadge(d.svc.Store().CountOverdue()) },
	})

	// 加密：DPAPI 自动解锁；否则前端显示解锁界面
	d.svc.TryAutoUnlock()
	if err := d.svc.Housekeeping(); err != nil {
		log.Printf("启动维护失败: %v", err)
	}
	if _, err := d.app.ApplyWindow(); err != nil {
		log.Printf("恢复窗口失败: %v", err)
	}
	sh.SetVisible(true) // 开机自启（--autostart）与手动启动一样静默显示便签（SW_SHOWNOACTIVATE，不抢焦点）
	sh.SetOverdueBadge(d.svc.Store().CountOverdue())
	go d.sched.Run(d.ctx)
	go d.svc.RunNews(d.ctx)   // 摸鱼：RSS 新闻（设置里没开启时不联网）
	d.app.MaybeShowOverview() // FR-308：当天首次启动时弹出今日概览

	// 冷启动时由协议链接（通知按钮）拉起：处理命令行参数
	for _, arg := range os.Args[1:] {
		if strings.HasPrefix(strings.Trim(arg, `"`), "deskpin://") {
			_ = d.app.HandleProtocolURL(arg)
		}
	}
}

func (d *daemon) applySettings(s service.Settings) {
	// 注册表只在「系统集成」允许时才写（安装版始终允许；绿色版默认关闭 = 零写入），
	// 决策逻辑与测试在 regtrace.Apply。保存与注册表无关的设置（主题、字号…）时状态不变，不会碰注册表。
	want := regtrace.State{Integration: d.svc.Integration(), Autostart: s.Autostart}
	d.regMu.Lock()
	msgs, cleared, err := winsys.ApplyRegistry(d.exe, d.iconPath, d.regState, want)
	d.regState = &want
	d.regMu.Unlock()
	for _, m := range msgs {
		log.Print(m)
	}
	if err != nil {
		log.Printf("更新注册表失败: %v", err)
	}
	if cleared {
		winsys.ClearToastHistory()
	}
	d.toaster.SetFull(want.Integration)
	if d.loop != nil {
		d.registerHotkeys(s)
	}
}

func (d *daemon) registerHotkeys(s service.Settings) {
	if conflicts := d.loop.RegisterHotkeys(s.HotkeyQuick, s.HotkeyToggle, s.HotkeyClickThrough, s.HotkeyBoss); len(conflicts) > 0 {
		log.Printf("快捷键冲突: %v", conflicts)
		d.svc.Emit("hotkey:conflict", conflicts) // 冲突时提示（FR-501）
	}
}

func (d *daemon) menu(cmd int) {
	switch cmd {
	case winsys.CmdNew:
		d.app.OpenQuick()
	case winsys.CmdToggle:
		d.app.ToggleVisible()
	case winsys.CmdClickThrough:
		_, _ = d.app.ToggleClickThrough()
	case winsys.CmdBoss:
		_, _ = d.app.ToggleBossMode()
	case winsys.CmdResetPos:
		_, _ = d.app.ResetWindowPosition()
	case winsys.CmdSettings:
		d.app.OpenSettings()
	case winsys.CmdQuit:
		d.app.Quit()
	}
}

func (d *daemon) secondInstance(data options.SecondInstanceData) {
	handled := false
	for _, arg := range data.Args {
		if strings.HasPrefix(strings.Trim(arg, `"`), "deskpin://") {
			if err := d.app.HandleProtocolURL(arg); err != nil {
				log.Printf("处理通知操作失败: %v", err)
			}
			handled = true
		}
	}
	if !handled && d.shell != nil { // 重复启动：激活已有实例
		log.Print("再次打开程序：已经在运行，激活已有窗口（新打开的那个自动退出）")
		d.shell.SetVisible(true)
		d.shell.Focus()
	}
}

func (d *daemon) shutdown(ctx context.Context) {
	if d.cancel != nil {
		d.cancel()
	}
	if d.loop != nil {
		d.loop.Close()
	}
}

// notifier 组合系统 Toast 与强提醒窗口。
type notifier struct {
	toaster *winsys.Toaster
	app     *app.App
}

func (n notifier) Notify(nt scheduler.Notification) error {
	if nt.Strong {
		n.app.ShowStrongAlert(nt)
	}
	return n.toaster.Notify(nt)
}

// resolveConfigDir 返回配置目录以及是否为绿色版：绿色版（exe 旁存在 portable.flag）使用 exe 目录下的 data，
// 且不允许改数据目录；否则 %APPDATA%\DeskPinMemo；环境变量 DESKPIN_DATA 优先（便于测试）。
func resolveConfigDir(exe string) (string, bool) {
	if v := os.Getenv("DESKPIN_DATA"); v != "" {
		return v, false
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(exe), "portable.flag")); err == nil {
		return filepath.Join(filepath.Dir(exe), "data"), true
	}
	base := os.Getenv("APPDATA")
	if base == "" {
		base, _ = os.UserConfigDir()
	}
	return filepath.Join(base, "DeskPinMemo"), false
}

func hasArg(a string) bool {
	for _, x := range os.Args[1:] {
		if x == a {
			return true
		}
	}
	return false
}
