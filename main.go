package main

import (
	"context"
	"embed"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/library-squirrel/backend/base/logger"
	"github.com/library-squirrel/backend/config"
	"github.com/library-squirrel/backend/database"
	"github.com/library-squirrel/backend/share"
	"github.com/library-squirrel/backend/util"
	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
)

// Wails uses Go's `embed` package to embed the frontend files into the binary.
// Any files in the frontend/dist folder will be embedded into the binary and
// made available to the frontend.
// See https://pkg.go.dev/embed for more information.

//go:embed all:frontend/dist
var assets embed.FS

func init() {
	// Register a custom event whose associated data type is string.
	// This is not required, but the binding generator will pick up registered events
	// and provide a strongly typed JS/TS API for them.
	application.RegisterEvent[string]("time")
}

// singleInstanceUniqueID 单实例互斥体标识：默认按用户数据目录派生（同一数据目录=同一库，
// 双开被互斥；不同数据目录的应用实例可并存——多库多开、本地生产与开发环境并存做双端联调
// 均属此列），可用 LS_INSTANCE_ID 环境变量显式覆盖。防双开仅针对同数据目录（同库并发写
// SQLite），不同库互不干扰故不互斥。Windows 命名互斥体名禁反斜杠，数据目录路径需净化后拼入。
// 数据目录解析失败为启动期致命错误（失败结果进程内固化不重试，见 util.DataDir）。
func singleInstanceUniqueID() string {
	id, err := util.DataDir()
	if err != nil {
		logger.Log.Fatalf("解析用户数据目录失败（单实例互斥键派生）: %v", err)
	}
	if override := os.Getenv("LS_INSTANCE_ID"); override != "" {
		id = override
	}
	var b strings.Builder
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '.' || r == '_' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return "com.lvfeng.library-squirrel-" + b.String()
}

// webviewUserDataPath WebView2 用户数据目录（三目录契约之「用户数据目录」的 webview2/
// 子目录）：重定向至 <DataDir>/webview2/{exe 名}，消除 go-webview2 空 dataPath 兜底的
// %APPDATA%\{exe 名} 泄漏。exe 名子目录保留「同一数据目录 + 不同 exe 名」的双实例
// 隔离（与 wails/go-webview2 惯例一致）。数据目录解析失败为启动期致命错误（失败结果
// 进程内固化不重试，见 util.DataDir）。
func webviewUserDataPath() string {
	dataDir, err := util.DataDir()
	if err != nil {
		logger.Log.Fatalf("解析用户数据目录失败（WebView2 用户数据目录重定向）: %v", err)
	}
	exePath, err := os.Executable()
	if err != nil {
		logger.Log.Fatalf("获取可执行文件路径失败（WebView2 用户数据目录重定向）: %v", err)
	}
	return filepath.Join(dataDir, "webview2", filepath.Base(exePath))
}

// main function serves as the application's entry point. It initializes the application, creates a window,
// and starts a goroutine that emits a time-based event every second. It subsequently runs the application and
// logs any error that might occur.
func main() {
	// 初始化日志（最优先，确保后续所有代码都可使用 logger.Log）
	if err := logger.Init(); err != nil {
		panic("Failed to init logger: " + err.Error())
	}
	defer logger.Sync()
	logger.Log.Info("[———————————————— Library Squirrel  初始化⛽ ————————————————]")

	// 深链二启早退：argv 携带深链且已有实例运行时，跳过重初始化以极简实例转发退出
	if share.FindShareDeepLinkArg(os.Args) != "" && anotherInstanceRunning() {
		forwardDeepLinkToRunningInstance()
		return
	}

	// Create App instance
	app, err := NewApp()
	if err != nil {
		// 同数据目录已有应用实例持有库锁：本实例未初始化数据库与服务、未接管在途任务，
		// 经单实例通道聚焦既有实例后退出
		if errors.Is(err, errDataDirOwnedByAnotherInstance) {
			exitFocusingRunningInstance()
		}
		logger.Log.Fatalf("Failed to create app: %v", err)
	}

	// 用用户配置重建日志（应用轮转、级别等设置）
	if err := logger.Reinit(config.Get().Log); err != nil {
		logger.Log.Warnf("日志配置重初始化失败，使用默认配置: %v", err)
	}

	// 启动横幅（作为两次运行之间的边界标识）
	logger.Log.Info("[———————————————— Library Squirrel  开始启动🚀 ————————————————]")

	// Create a new Wails application by providing the necessary options.
	// Variables 'Name' and 'Description' are for application metadata.
	// 'Assets' configures the asset server with the 'FS' variable pointing to the frontend files.
	// 'Bind' is a list of Go struct instances. The frontend has access to the methods of these instances.
	// 'Mac' options tailor the application when running an macOS.
	// 主窗口引用先声明后赋值：单实例回调在 New 时注册、窗口在其后创建，经闭包延迟读取
	var mainWindow *application.WebviewWindow
	wailsApp := application.New(application.Options{
		Name:        "library-squirrel",
		Description: "A personal resource library with tag-based search",
		Windows: application.WindowsOptions{
			// 实机测试通道：设置 LS_CDP_PORT 环境变量时开启 WebView2 CDP 远程调试，
			// 供外部进程驱动真实前端（调用 bindings/读取页面状态）；未设置时零影响
			AdditionalBrowserArgs: cdpArgsFromEnv(),
			// WebView2 缓存/用户数据重定向至用户数据目录下 webview2/{exe 名} 子目录
			WebviewUserDataPath: webviewUserDataPath(),
		},
		// 单实例：二启进程经互斥体检测后将 argv（含深链 URL）转发首实例后自动退出
		// （顺带根治双开两实例抢 SQLite）；首实例回调提取深链进分享拉取流程并聚焦主窗口
		SingleInstance: &application.SingleInstanceOptions{
			UniqueID: singleInstanceUniqueID(),
			OnSecondInstanceLaunch: func(data application.SecondInstanceData) {
				if url := share.FindShareDeepLinkArg(data.Args); url != "" {
					app.ShareService.NotifyIncomingLink(url)
				}
				if mainWindow != nil {
					mainWindow.Show()
					mainWindow.Focus()
				}
			},
		},
		Services: []application.Service{
			application.NewService(app.LocalTagHandler),
			application.NewService(app.LocalAuthorHandler),
			application.NewService(app.SiteTagHandler),
			application.NewService(app.SiteAuthorHandler),
			application.NewService(app.SiteHandler),
			application.NewService(app.ResourceHandler),
			application.NewService(app.WorkHandler),
			application.NewService(app.WorkSetHandler),
			application.NewService(app.SearchHandler),
			application.NewService(app.SettingsHandler),
			application.NewService(app.AppLauncherHandler),
			application.NewService(app.StorageLocationHandler),
			application.NewService(app.FileSysUtilHandler),
			application.NewService(app.FrontendLogHandler),
			application.NewService(app.PluginHandler),
			application.NewService(app.PluginSettingHandler),
			application.NewService(app.StickyMemoryHandler),
			application.NewService(app.PluginPreferenceHandler),
			application.NewService(app.TaskHandler),
			application.NewService(app.TaskManagerHandler),
			application.NewService(app.FrontendExtensionHandler),
			application.NewService(app.SiteBrowserHandler),
			application.NewService(app.ReWorkAuthorHandler),
			application.NewService(app.ReWorkTagHandler),
			application.NewService(app.TagNamespaceHandler),
			application.NewService(app.AuthorRoleHandler),
			application.NewService(app.PluginTaskUrlListenerHandler),
			application.NewService(app.RecycleBinHandler),
			application.NewService(app.ExportHandler),
			application.NewService(app.ShareHandler),
			application.NewService(app.ImportHandler),
			application.NewService(app.FsmonitorHandler),
			application.NewService(app.BackupGovernanceHandler),
			// 备份保管路径核对只读查询（旧库升级核对命令：重复组+无效路径行+引用方+内容校验值）
			application.NewService(app.BackupAuditHandler),
			application.NewService(app.WorkDirGuardHandler),
			application.NewService(app.AuthorInfoHandler),
			application.NewService(app.WindowHandler),
			application.NewService(app.ExternalApiOpRecordHandler),
		},
		Assets: application.AssetOptions{
			Handler: app.CreateAssetHandler(assets),
			// 拦截 /wails/custom.js，避免 @wailsio/runtime 的 loadOptionalScript 产生 404 控制台报错
			Middleware: func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/wails/custom.js" {
						w.Header().Set("Content-Type", "application/javascript")
						w.WriteHeader(http.StatusOK)
						return
					}
					next.ServeHTTP(w, r)
				})
			},
		},
		Mac: application.MacOptions{
			ApplicationShouldTerminateAfterLastWindowClosed: true,
		},
	})

	// Create a new window with the necessary options.
	// 'Title' is the title of the window.
	// 'Mac' options tailor the window when running on macOS.
	// 'BackgroundColour' is the background colour of the window.
	// 'URL' is the URL that will be loaded into the webview.
	window := wailsApp.Window.NewWithOptions(application.WebviewWindowOptions{
		Title:            "Library Squirrel",
		Width:            1280,
		Height:           720,
		MinWidth:         800,
		MinHeight:        450,
		BackgroundColour: application.NewRGB(217, 217, 217),
		URL:              "/",
		Mac: application.MacWindow{
			InvisibleTitleBarHeight: 50,
			Backdrop:                application.MacBackdropTranslucent,
			TitleBar:                application.MacTitleBarHiddenInset,
		},
	})
	mainWindow = window

	// 深链冷启动（argv 携带 URL）经 wails URL 事件进入（事件判定要求单 URL 参数；
	// dev 模式 argv 有附加参数不满足，下方 argv 兜底扫描补位；双通道同源由服务端去重）
	wailsApp.Event.OnApplicationEvent(events.Common.ApplicationLaunchedWithUrl, func(e *application.ApplicationEvent) {
		if url := e.Context().URL(); url != "" {
			app.ShareService.NotifyIncomingLink(url)
		}
	})
	// argv 深链兜底扫描（URL 事件判定不满足的启动形态；深链事件可能先于前端就绪，由
	// NotifyIncomingLink 缓存 + 前端启动消费式拉取衔接）
	if url := share.FindShareDeepLinkArg(os.Args); url != "" {
		app.ShareService.NotifyIncomingLink(url)
	}

	// Set the Wails event emitter for frontend extension pusher and frontend event listener
	app.SetEventEmitter(wailsApp.Event, func(topic string, callback func(data any)) func() {
		return wailsApp.Event.On(topic, func(event *application.CustomEvent) {
			callback(event.Data)
		})
	})

	// 注入 Wails 应用实例（供 Dialog 等运行时能力使用）
	app.SetWailsApp(wailsApp)
	// 注入主窗口实例（供模态对话框使用）
	app.SetMainWindow(window)
	app.mainWindow = window

	// 安装捆绑插件（仅写入 DB 不激活，不依赖窗口）
	app.InstallBundledPlugins()

	// Register window event callbacks
	window.OnWindowEvent(events.Common.WindowRuntimeReady, func(e *application.WindowEvent) {
		// 窗口就绪后：native handle 已创建，设置 mainHWND 并加载插件
		// 激活插件时随 Activate 传递 mainHWND，供插件 OpenWindow 作为 owner，使弹窗能置顶主窗口
		if nativeHandle := window.NativeWindow(); nativeHandle != nil {
			app.mainHWND = uintptr(nativeHandle)
		}
		app.LoadPlugins()
		app.onDomReady()
	})

	// Create a goroutine that emits an event containing the current time every second.
	// The frontend can listen to this event and update the UI accordingly.
	go func() {
		for {
			now := time.Now().Format(time.RFC1123)
			wailsApp.Event.Emit("time", now)
			time.Sleep(time.Second)
		}
	}()

	// Run the application. This blocks until the application has been exited.
	err = wailsApp.Run()

	// If an error occurred while running the application, log it and exit.
	if err != nil {
		logger.Log.Fatal(err)
	}

	// 停止外部接口监听（未启动时为幂等空操作）：先于任务收尾阻断点切断外部操作入口，
	// 关闭序列内不再接受外部调用
	if app.ExternalApiServer != nil {
		if externalApiErr := app.ExternalApiServer.Stop(); externalApiErr != nil {
			logger.Log.Warnf("外部接口监听停止异常: %v", externalApiErr)
		}
	}

	// 程序关闭阻断点：窗口已销毁、进程退出前，有界等待全部任务真正暂停完成并落盘。
	// 窗口关闭事件不做此等待（wails 窗口事件监听器并发分发且窗口无条件销毁，事件处理器
	// 内的等待拦不住进程退出）；阻断点由任务模块统一封装，其他模块的退出前收尾经
	// 同一 ShutdownGate 注册。总上界 60s=各项预算之和（任务优雅关闭 40s〔现值不变：单任务
	// 暂停应答上界 35s+排空超时 2s+收口余量〕+ 插件生命周期操作 20s〔app.go 按项登记〕）；
	// 带预算项各按自己的上限等待、互不挤占（任务暂停用满自己的预算时不挤占插件等待），
	// 超时记录后继续退出兜底
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 60*time.Second)
	if gateErr := app.TaskManagerService.ShutdownGate().WaitAll(shutdownCtx); gateErr != nil {
		logger.Log.Warnf("程序关闭阻断等待未正常完成，强制退出: %v", gateErr)
	}
	shutdownCancel()

	// 关闭所有插件子进程
	app.shutdownPlugins()

	// 关闭数据库连接
	err = database.Close()
	if err != nil {
		logger.Log.Fatal(err)
		return
	}

	// 关闭完成标记（如果进程异常退出，此行不会出现在日志中）
	logger.Log.Info("[———————————————— Library Squirrel  已关闭🪂 ————————————————]")
}

// exitFocusingRunningInstance 数据目录同库被其他应用实例占用时的二启收尾：构造仅含单实例
// 配置的极简应用实例——wails 检测到既有实例在运行即转发并按其退出码退出（既有实例聚焦
// 主窗口）；未在 New 内退出属竞态（既有实例恰已退出，库锁判定已过期），记日志后按失败退出。
// 本路径不携带深链转发：深链二启在 main 早期由 anotherInstanceRunning 探针先行处理
func exitFocusingRunningInstance() {
	_ = application.New(application.Options{
		Name: "library-squirrel",
		SingleInstance: &application.SingleInstanceOptions{
			UniqueID: singleInstanceUniqueID(),
		},
	})
	logger.Log.Warn("[main] 同数据目录已有应用实例在运行（数据库独占锁未取得），本实例退出")
	os.Exit(1)
}

// cdpArgsFromEnv 读取 LS_CDP_PORT 环境变量构造 WebView2 附加浏览器参数。
// 设置该变量（如 9222）时开启 CDP 远程调试端口，供实机测试的外部驱动进程接入；
// 未设置时返回 nil（不附加任何参数）
func cdpArgsFromEnv() []string {
	port := os.Getenv("LS_CDP_PORT")
	if port == "" {
		return nil
	}
	return []string{"--remote-debugging-port=" + port}
}
