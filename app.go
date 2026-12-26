package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/library-squirrel/backend/base"
	"github.com/library-squirrel/backend/base/logger"
	"github.com/library-squirrel/backend/base/model"
	"github.com/library-squirrel/backend/base/model/dto"
	entity2 "github.com/library-squirrel/backend/base/model/entity"
	extension2 "github.com/library-squirrel/backend/plugin/extension"
	pluginsdkdto "github.com/lvfeng-z/library-squirrel-sdk/dto"
	"github.com/wailsapp/wails/v3/pkg/application"
	"gorm.io/gorm"

	"github.com/library-squirrel/backend/appLauncher"
	"github.com/library-squirrel/backend/assetserver"
	"github.com/library-squirrel/backend/authorInfo"
	"github.com/library-squirrel/backend/authorRole"
	"github.com/library-squirrel/backend/backup"
	"github.com/library-squirrel/backend/backupGovernance"
	"github.com/library-squirrel/backend/base/constant"
	"github.com/library-squirrel/backend/config"
	"github.com/library-squirrel/backend/database"
	"github.com/library-squirrel/backend/download"
	"github.com/library-squirrel/backend/downloadCommit"
	"github.com/library-squirrel/backend/duplicate"
	"github.com/library-squirrel/backend/export"
	"github.com/library-squirrel/backend/externalapi"
	"github.com/library-squirrel/backend/fileSysUtil"
	"github.com/library-squirrel/backend/frontendLog"
	"github.com/library-squirrel/backend/fsmonitor"
	importer "github.com/library-squirrel/backend/import"
	"github.com/library-squirrel/backend/journal"
	"github.com/library-squirrel/backend/localAuthor"
	"github.com/library-squirrel/backend/localTag"
	"github.com/library-squirrel/backend/merge"
	"github.com/library-squirrel/backend/migration"
	"github.com/library-squirrel/backend/persistentStore"
	"github.com/library-squirrel/backend/plugin"
	"github.com/library-squirrel/backend/plugin/participation"
	"github.com/library-squirrel/backend/plugin/settingresolver"
	"github.com/library-squirrel/backend/pluginTaskUrlListener"
	"github.com/library-squirrel/backend/pluginpreference"
	"github.com/library-squirrel/backend/reWorkAuthor"
	"github.com/library-squirrel/backend/reWorkSetWorkSet"
	"github.com/library-squirrel/backend/reWorkTag"
	"github.com/library-squirrel/backend/reWorkWorkSet"
	"github.com/library-squirrel/backend/recycleBin"
	"github.com/library-squirrel/backend/resource"
	"github.com/library-squirrel/backend/resourceMutation"
	"github.com/library-squirrel/backend/search"
	"github.com/library-squirrel/backend/secretkey"
	"github.com/library-squirrel/backend/settings"
	"github.com/library-squirrel/backend/share"
	"github.com/library-squirrel/backend/shareLock"
	"github.com/library-squirrel/backend/site"
	"github.com/library-squirrel/backend/siteAuthor"
	"github.com/library-squirrel/backend/siteBrowser"
	"github.com/library-squirrel/backend/siteTag"
	"github.com/library-squirrel/backend/staging"
	"github.com/library-squirrel/backend/stickymemory"
	"github.com/library-squirrel/backend/storageLocation"
	"github.com/library-squirrel/backend/storeRegistry"
	"github.com/library-squirrel/backend/tagNamespace"
	"github.com/library-squirrel/backend/task"
	"github.com/library-squirrel/backend/taskManager"
	"github.com/library-squirrel/backend/util"
	"github.com/library-squirrel/backend/util/fingerprint"
	"github.com/library-squirrel/backend/window"
	"github.com/library-squirrel/backend/work"
	"github.com/library-squirrel/backend/workSet"
	"github.com/library-squirrel/backend/workdirGuard"
)

// App Wails应用主结构
type App struct {
	// 配置
	cfg *config.Config
	// 数据库
	db *gorm.DB

	// 业务服务
	LocalTagService        *localTag.Service
	LocalAuthorService     *localAuthor.Service
	SiteTagService         *siteTag.Service
	SiteAuthorService      *siteAuthor.Service
	SiteService            *site.Service
	ResourceService        *resource.Service
	MergeService           *resource.MergeService
	ReplaceService         *resource.ReplacementService // 替换链能力（taskManager 替换链改接；分享收件接入见阶段5）
	DuplicateService       *duplicate.Service           // 查重判定能力（taskManager 查重改接；分享收件接入见阶段5）
	ReWorkAuthorService    *reWorkAuthor.Service
	ReWorkTagService       *reWorkTag.Service
	TagNamespaceService    *tagNamespace.Service
	AuthorRoleService      *authorRole.Service
	WorkService            *work.Service
	WorkSetService         *workSet.Service
	SearchService          *search.Service
	SettingsService        *settings.Service
	BackupService          *backup.Service
	AppLauncherService     *appLauncher.Service
	StorageLocationService *storageLocation.Service
	FileSysUtilService     *fileSysUtil.Service
	FrontendLogService     *frontendLog.Service
	PluginService          *plugin.Service
	PluginStorageService   *plugin.PluginStorageService
	PluginSettingService   *plugin.PluginSettingService
	ParticipationManager   *participation.Manager
	TaskService            *task.Service
	TaskManagerService     *taskManager.Manager
	SiteBrowserService     *siteBrowser.Service
	PersistentStoreService *persistentStore.Service
	AuthorInfoService      *authorInfo.Service
	StickyMemoryService    *stickymemory.Service
	// 插件偏好记忆（运行时面：插件侧读/写/列，无删除；供插件 HostService 桥接消费）
	PluginPreferenceService *pluginpreference.Service
	// 插件偏好记忆管理面（列表 + 删除——删除仅此面，「忘掉」是用户权利）
	PluginPreferenceManagementService *pluginpreference.ManagementService
	ExportService                     *export.Service
	ShareService                      *share.Service
	ShareLockRegistry                 shareLock.ShareLockRegistry
	RecycleBinService                 *recycleBin.Service
	FsmonitorService                  *fsmonitor.Service
	BackupGovernanceService           *backupGovernance.Service
	WorkDirGuard                      workdirGuard.Guard
	// 领域记账服务（append-only 账表，无服务依赖）。任务终态记账经组合推送器 fan-out 接入，
	// 见 wrapTaskPusherWithJournal（journal.TaskTerminalPusher）
	JournalService *journal.Service
	// 外部接口服务（本机回环 HTTP 操作面：监听器起停、token 鉴权、操作注册表分发）
	ExternalApiServer *externalapi.Server
	// 外部接口生命周期管理器（设置目标态→监听起停/发现文件写删/token 换钥的差量同步）
	ExternalApiLifecycle *externalapi.Lifecycle
	// 外部操作记录服务（外部接口调用的事后问责账：分发层落账 + 游标/分页读取）
	ExternalApiOpRecordService *externalapi.OpRecordService
	// 外部接口读取面 handler（设置页外部操作记录只读列表的 Wails 绑定入口）
	ExternalApiOpRecordHandler *externalapi.Handler

	// 任务仓储（用于TaskManager）
	taskRepo *task.TaskRepository
	// 作品/分享任务领域行仓储（与 taskRepo 同库；插件 RPC 路径查询与收件领域行写入用）。
	// 作品任务领域行仓储在 download 模块，taskRepo 经窄接口注入消费
	workTaskRepo  *download.WorkTaskRepository
	shareTaskRepo *task.ShareTaskRepository

	// 同库跨进程独占锁（进程生命周期持有，锁随进程消亡）：取得后才初始化数据库与任务
	// 服务，同数据目录的后到实例拿不到锁即退出
	dbOwnerLock *dbOwnerLock

	// 库根（workdir）跨进程独占锁（阶段2 裁决A）：owner lock 只保护数据目录，不同数据
	// 目录实例指向同一库根时由本锁拒绝；库根未配置时不持锁，运行期改库根经设置保存回调
	// 换挂（switchWorkDirOwnerLock）
	workDirOwnerLock *workDirOwnerLock

	// 资源变更共享互斥（联合治理方案 §3.2.5：共享锁服务由 app.go 装配，同进程业务入口
	// 共用同一实例）。阶段2 接入 backup 同源落位串行；作品/文件互斥的业务入口接入
	// （persistentStore/资源替换链）按阶段3/4 计划推进，接入时复用本实例
	MutationLocks *resourceMutation.Mutex
	// 资源变更业务操作恢复记录（阶段3）：软删等业务操作的所有权账本（resource_mutation_journal），
	// 承接 backup 恢复账本与入库登记的跨账本操作归属；启动恢复两步与治理引用方投影共用本实例
	MutationJournal *resourceMutation.JournalService
	// 操作记录仓储（阶段4 提交窗重验的待恢复查询适配与 MutationJournal 共用同一仓储实例）
	mutationJournalRepo *resourceMutation.JournalRepository
	// 下载提交记录（叶任务执行编号隔离、待提交/已提交/恢复状态与文件保护范围）：
	// 启动保护范围加载、恢复数据层与任务派发/叶终态核对共用本实例
	DownloadCommitService *downloadCommit.Service

	// 导出产物回灌导入能力（import handler 与 share-receive 任务执行器共用同一实例）
	manifestIngestor importer.ManifestIngestor

	// 扩展注册中心
	WorkFetchRegistry         *extension2.WorkFetchRegistry
	SiteBrowserRegistry       *extension2.SiteBrowserRegistry
	FrontendExtensionRegistry *extension2.FrontendExtensionRegistry

	// 插件加载器
	pluginLoader *extension2.Loader

	// 插件库查询依赖（Tier 1 只读；各域 repository 组装一次，激活插件时构造共享查询核心注入）
	pluginLibraryQueryDeps extension2.LibraryQueryDeps

	// 主窗口原生句柄
	mainHWND uintptr
	// 主窗口实例（用于实时获取原生句柄，标题栏等能力使用）
	mainWindow *application.WebviewWindow

	// 静态资源服务
	StaticResourceService *extension2.StaticResourceService

	// HTTP 路由
	AssetRouter      *assetserver.Router
	StoreFileHandler *assetserver.StoreFileHandler

	// 任务URL监听器
	PluginTaskUrlListenerSvc *pluginTaskUrlListener.Service

	// 插件加载一次守卫（LoadPlugins 重入 CAS：异常信号重复触发窗口就绪事件时跳过整轮重复激活）
	pluginsLoaded atomic.Bool

	// Wails 事件发射器（用于任务进度推送）
	taskProgressEmitter taskManager.WailsEventEmitter
	// 前端事件监听函数（用于插件 SubscribeFrontend）
	frontendEventOn func(topic string, callback func(data any)) func()

	// Handlers（用于 Bind[] 参数）
	LocalTagHandler              *localTag.Handler
	LocalAuthorHandler           *localAuthor.Handler
	SiteTagHandler               *siteTag.Handler
	SiteAuthorHandler            *siteAuthor.Handler
	SiteHandler                  *site.Handler
	ResourceHandler              *resource.Handler
	WorkHandler                  *work.Handler
	WorkSetHandler               *workSet.Handler
	SearchHandler                *search.Handler
	SettingsHandler              *settings.Handler
	AppLauncherHandler           *appLauncher.Handler
	StorageLocationHandler       *storageLocation.Handler
	FileSysUtilHandler           *fileSysUtil.Handler
	FrontendLogHandler           *frontendLog.Handler
	PluginHandler                *plugin.Handler
	PluginSettingHandler         *plugin.SettingHandler
	StickyMemoryHandler          *stickymemory.Handler
	PluginPreferenceHandler      *pluginpreference.Handler
	TaskHandler                  *task.Handler
	TaskManagerHandler           *taskManager.Handler
	FrontendExtensionHandler     *extension2.FrontendExtensionHandler
	SiteBrowserHandler           *siteBrowser.Handler
	ReWorkAuthorHandler          *reWorkAuthor.Handler
	ReWorkTagHandler             *reWorkTag.Handler
	TagNamespaceHandler          *tagNamespace.Handler
	AuthorRoleHandler            *authorRole.Handler
	PluginTaskUrlListenerHandler *pluginTaskUrlListener.Handler
	RecycleBinHandler            *recycleBin.Handler
	ExportHandler                *export.Handler
	ShareHandler                 *share.Handler
	ImportHandler                *importer.Handler
	FsmonitorHandler             *fsmonitor.Handler
	BackupGovernanceHandler      *backupGovernance.Handler
	WorkDirGuardHandler          *workdirGuard.Handler
	AuthorInfoHandler            *authorInfo.Handler
	WindowHandler                *window.Handler
	// BackupAuditHandler 备份保管路径核对只读查询 Handler（旧库升级核对命令的 Wails 绑定入口，
	// main 包内定义——核对能力跨 backup 与治理引用方装配面，不落单一业务模块）
	BackupAuditHandler *BackupAuditHandler
}

// BackupAuditHandler 备份保管路径核对只读查询（Wails Service）：转发 App 同名命令。
// 只读——不改写任何记录、不触碰任何文件
type BackupAuditHandler struct {
	app *App
}

// ListBackupPathDuplicates 只读查询备份保管路径重复组与无效路径行（旧库升级核对用）。
// 逐组逐行含旧清单 ID、引用方、文件状态与内容校验值（SHA-256）
func (h *BackupAuditHandler) ListBackupPathDuplicates(ctx context.Context) (*backup.BackupPathAuditReport, error) {
	return h.app.ListBackupPathDuplicates(ctx)
}

// NewApp 创建Wails应用实例
func NewApp() (*App, error) {
	app := &App{}

	// 0. 解析用户数据目录（全部写输出的根；失败致命——解析结果进程内固化，见 util.DataDir）
	dataDir, err := util.DataDir()
	if err != nil {
		logger.Log.Errorf("解析用户数据目录失败: %v", err)
		return nil, err
	}

	// 1. 加载配置
	cfg, err := config.LoadFromDir(dataDir)
	if err != nil {
		logger.Log.Errorf("加载配置失败: %v", err)
		return nil, err
	}
	app.cfg = cfg
	logger.Log.Infof("配置已加载")
	for _, note := range cfg.MigrationNotes {
		logger.Log.Warnf("配置迁移: %s", note)
	}

	// 1.5 同库跨进程独占：先于数据库初始化取得库文件独占锁。锁未取得=同数据目录已有
	// 应用实例在运行，本实例以 errDataDirOwnedByAnotherInstance 退出——不初始化数据库、
	// 不启动任务服务、不接管在途任务（wails 单实例互斥体在 application.New 才生效，
	// 覆盖不到 NewApp 初始化窗口期，防双开抢库以本锁为准）
	dbPath := filepath.Join(dataDir, "database/database.db")
	ownerLock, err := AcquireDbOwnerLock(dbPath)
	if err != nil {
		if !errors.Is(err, errDataDirOwnedByAnotherInstance) {
			logger.Log.Errorf("取得数据库独占锁失败: %v", err)
		}
		return nil, err
	}
	app.dbOwnerLock = ownerLock

	// 2. 初始化数据库
	if err := database.Init(dbPath); err != nil {
		logger.Log.Errorf("初始化数据库失败: %v", err)
		return nil, err
	}
	logger.Log.Infof("数据库已初始化: %s", dbPath)

	// 自动迁移数据库表结构。迁移先于业务路由启用（方案 2.3）：迁移及外键舞步走
	// 代理接管前的独立写 GORM 入口，由基础设施显式持有指定物理连接
	if err := migration.AutoMigrate(database.GetDB()); err != nil {
		logger.Log.Errorf("数据库迁移失败: %v", err)
		return nil, err
	}
	logger.Log.Infof("数据库迁移完成")

	// 激活统一数据库访问入口（启动迁移成功后；开关关闭时零动作恢复旧分流路径）。
	// 失败按启动期既有错误规则明确报告（含新旧开关配置冲突）
	if err := database.ActivateAccessRouter(); err != nil {
		logger.Log.Errorf("激活统一数据库访问入口失败: %v", err)
		return nil, err
	}
	app.db = database.GetDB()

	// 3. 初始化扩展注册中心
	app.WorkFetchRegistry = extension2.NewWorkFetchRegistry()
	app.SiteBrowserRegistry = extension2.NewSiteBrowserRegistry()
	app.FrontendExtensionRegistry = extension2.NewFrontendExtensionRegistry()
	// FrontendExtensionPusher 会在 SetEventEmitter 中创建并接入 FrontendExtensionRegistry

	// 3.5 初始化静态资源服务
	app.StaticResourceService = extension2.NewStaticResourceService()
	app.StoreFileHandler = assetserver.NewStoreFileHandler(nil) // statusChecker 在 initBaseServices 后设置

	// 4. 初始化基础服务（按依赖顺序）
	app.initBaseServices(dataDir)

	// 4.2 库根跨进程独占锁（阶段2 裁决A）：对已配置的库根取得跨进程文件独占锁，同库根
	// 第二实例明确报错拒绝（errWorkDirOwnedByAnotherInstance，经 main 启动失败退出并留
	// 用户可读错误）。库根未配置（空串）是合法显式状态——不持锁，由各依赖模块的未配置
	// 守卫处理；锁取得后任何库根文件操作都在本实例独占之下（fsmonitor/恢复/清扫均在其后）
	if workDir := app.SettingsService.GetWorkDir(); workDir != "" {
		wdLock, err := AcquireWorkDirOwnerLock(workDir)
		if err != nil {
			return nil, err
		}
		app.workDirOwnerLock = wdLock
	}

	// 4.5 注册表投影同步：站点表 = identity 注册表的本库投影（insert-only），缺失键补建。
	// 同步失败即启动失败——站点表缺行会让任务创建/导入报「站点未找到」等衍生错误掩盖根因，
	// 须在插件安装/加载前完成（插件激活不承担站点建行职责）
	if err := app.SiteService.SyncFromRegistry(context.Background()); err != nil {
		logger.Log.Errorf("站点注册表投影同步失败: %v", err)
		return nil, err
	}
	logger.Log.Infof("站点注册表投影同步完成")

	// 4.6 维度内置集投影同步：tag_namespace / author_role 清单表 = 后端内置常量集的本库投影
	//（insert-only，缺失值按权威值补建；同 site 投影同语义——既有行不动）。失败即启动失败（fail-fast）
	if err := app.TagNamespaceService.SyncBuiltins(context.Background()); err != nil {
		logger.Log.Errorf("tag namespace 内置集投影同步失败: %v", err)
		return nil, err
	}
	if err := app.AuthorRoleService.SyncBuiltins(context.Background()); err != nil {
		logger.Log.Errorf("author role 内置集投影同步失败: %v", err)
		return nil, err
	}
	logger.Log.Infof("维度内置集投影同步完成")

	// 5. 初始化高级服务
	if err := app.initAdvancedServices(); err != nil {
		return nil, err
	}

	// 6. 初始化 Handlers
	app.initHandlers()

	// 7. 加载已安装的插件
	// 插件加载延迟到 SetEventEmitter 之后，由 LoadPlugins 显式调用

	return app, nil
}

// SetWailsApp 设置 Wails 应用实例（延迟注入，供需要 Dialog 等运行时能力的服务使用）
func (app *App) SetWailsApp(wailsApp *application.App) {
	if app.FileSysUtilService != nil {
		app.FileSysUtilService.SetApp(wailsApp)
	}
}

// SetMainWindow 设置主窗口实例（供模态对话框等服务使用）
func (app *App) SetMainWindow(window application.Window) {
	if app.FileSysUtilService != nil {
		app.FileSysUtilService.SetWindow(window)
	}
}

// ListBackupPathDuplicates 只读查询命令：备份保管路径重复组与无效路径行清单（旧库升级
// 核对用）。逐组逐行给出旧清单 ID、引用方、文件状态与内容校验值（SHA-256），引用方标注
// 取自装配期登记的 BackupReferencer 枚举（persistent_store / plugin 现役引用集）。
// 不改写任何记录、不触碰任何文件——历史重复组归属确认后的人工处置走既有删除/确认链路
func (app *App) ListBackupPathDuplicates(ctx context.Context) (*backup.BackupPathAuditReport, error) {
	report, err := app.BackupService.AuditBackupPaths(ctx)
	if err != nil {
		return nil, err
	}
	// 引用方标注：各引用方引用集一次查齐构建集合（禁逐行查询），行内 ID 命中即补引用方名
	type refSource struct {
		name string
		ids  map[int64]struct{}
	}
	sources := make([]refSource, 0, 2)
	for _, s := range []struct {
		name   string
		lookup func() ([]int64, error)
	}{
		{"persistentStore", func() ([]int64, error) { return app.PersistentStoreService.ListReferencedBackupIDs(ctx) }},
		{"plugin", func() ([]int64, error) { return app.PluginService.ListReferencedBackupIDs(ctx) }},
	} {
		ids, err := s.lookup()
		if err != nil {
			// 引用集查询失败标注留空（与治理对账的失败熔断同形：宁可少标不误标）
			logger.Log.Warnw("备份路径核对引用集查询失败（引用方标注留空）", "referencer", s.name, "error", err)
			continue
		}
		set := make(map[int64]struct{}, len(ids))
		for _, id := range ids {
			set[id] = struct{}{}
		}
		sources = append(sources, refSource{name: s.name, ids: set})
	}
	mark := func(rows []backup.BackupPathRowAudit) {
		for i := range rows {
			for _, src := range sources {
				if _, hit := src.ids[rows[i].ManifestID]; hit {
					rows[i].ReferencedBy = append(rows[i].ReferencedBy, src.name)
				}
			}
		}
	}
	for gi := range report.Duplicates {
		mark(report.Duplicates[gi].Rows)
	}
	mark(report.InvalidRows)
	return report, nil
}

// LoadPlugins 加载已安装的插件（必须在 SetEventEmitter 之后、主窗口 native handle 就绪后调用）。
// 一次守卫：异常信号重复触发窗口就绪事件时直接跳过——生命周期状态机对重复激活本已幂等，
// 守卫为异常留痕与免整轮空转而设
func (app *App) LoadPlugins() {
	if !app.pluginsLoaded.CompareAndSwap(false, true) {
		logger.Log.Warn("LoadPlugins 重入，跳过本次加载")
		return
	}
	app.loadInstalledPlugins()
}

// InstallBundledPlugins 安装 config.yaml 中声明的捆绑插件
func (app *App) InstallBundledPlugins() {
	ctx := context.Background()
	cfg := config.Get()
	if len(cfg.Plugins) == 0 {
		return
	}

	rootPath := util.RootPath() // 捆绑包源在程序目录（只读程序资源）；解包目标由 PluginService 落数据目录
	for _, pc := range cfg.Plugins {
		path := pc.PackagePath
		if pc.PathType == "Relative" || pc.PathType == "" {
			path = filepath.Join(rootPath, path)
		}

		if !util.FileExists(path) {
			logger.Log.Warnf("捆绑插件包不存在: %s", path)
			continue
		}

		bundledPlugin, err := app.PluginService.InstallBundled(ctx, path)
		if err != nil {
			logger.Log.Errorf("安装捆绑插件失败: %s, %v", path, err)
			continue
		}
		if bundledPlugin != nil {
			logger.Log.Infof("捆绑插件已安装: %s", bundledPlugin.PublicID.String)
		}
	}
}

// SetEventEmitter 设置 Wails 事件发射器并创建 FrontendExtensionPusher 和 TaskEventPusher
func (app *App) SetEventEmitter(emitter extension2.WailsEventEmitter, onEvent func(topic string, callback func(data any)) func()) {
	pusher := extension2.NewWailsFrontendExtensionPusher(emitter)
	app.FrontendExtensionRegistry.SetPusher(pusher)
	app.taskProgressEmitter = emitter
	app.frontendEventOn = onEvent
	// Manager 在 initAdvancedServices 中已创建（此时 emitter 尚未就绪），需要补设 pusher
	if app.TaskManagerService != nil {
		var pusher taskManager.TaskEventPusher
		if app.cfg.Task.PushMode == config.TaskPushModeSnapshot {
			// 显式回退：旧整份快照推送（重启生效；需要回退时同时只能有这一条桌面消费路径）
			pusher = taskManager.NewSnapshotPusher(emitter, app.TaskManagerService, 50)
		} else {
			// 默认桌面推送：订阅式有界发送（原始事件仍同步进入订阅中心，终态记账包装在外层）
			bounded := taskManager.NewBoundedTaskEventPusher(emitter, app.TaskManagerService, taskManager.DefaultTaskSubscriptionBudget())
			app.TaskManagerService.SetSubscriptionHub(bounded.Hub())
			pusher = bounded
		}
		app.TaskManagerService.SetPusher(app.wrapTaskPusherWithJournal(pusher))
	}
	// 工作目录未配置通知的发射口接线（settings 包级发射口；闭包延迟读取发射器，规避初始化时序问题）
	settings.SetUnconfiguredEmitter(func() settings.EventEmitter { return app.taskProgressEmitter })
}

// wrapTaskPusherWithJournal 把任务推送器包成两路组合推送器：原推送器（Wails/Snapshot/Noop）
// 纯透传保持语义不变，另一路经记账适配器落任务终态账（适配器内部仅终态落账，进度类零落账）。
// 记账接入的唯一装配缝在此：taskManager 域代码零改动
func (app *App) wrapTaskPusherWithJournal(pusher taskManager.TaskEventPusher) taskManager.TaskEventPusher {
	if pusher == nil || app.JournalService == nil {
		return pusher
	}
	return journal.NewTaskTerminalPusher(pusher, journal.NewTaskTerminalRecorder(app.JournalService))
}

// taskPageSubscriptionInvalidator 任务页订阅失效适配器：把任务模块的页成员变化声明转发给
// 任务管理器订阅中心（hub 由 SetEventEmitter 延迟装配，调用时实时读取；未装配时为空操作）
type taskPageSubscriptionInvalidator struct {
	mgr *taskManager.Manager
}

// InvalidateChildrenPage 声明指定父任务的子任务页成员可能变化
func (a *taskPageSubscriptionInvalidator) InvalidateChildrenPage(parentID int64) {
	hub := a.mgr.SubscriptionHub()
	if hub == nil {
		return
	}
	hub.Invalidate(taskManager.TaskSubscriptionScope{
		Kind:     taskManager.TaskSubscriptionScopeChildrenPage,
		ParentID: parentID,
	})
}

// InvalidateParentSummaries 声明根任务页（父任务与独立任务）成员可能变化
func (a *taskPageSubscriptionInvalidator) InvalidateParentSummaries() {
	hub := a.mgr.SubscriptionHub()
	if hub == nil {
		return
	}
	hub.Invalidate(taskManager.TaskSubscriptionScope{Kind: taskManager.TaskSubscriptionScopeParentSummaries})
}

// CreateAssetHandler 创建路由多路复用器并注册所有路由
func (app *App) CreateAssetHandler(frontendAssets fs.FS) http.Handler {
	router := assetserver.NewRouter(frontendAssets)
	router.Handle("/plugin/", app.StaticResourceService, 0)
	router.Handle("/store/", app.StoreFileHandler, 0)
	app.AssetRouter = router
	return router
}

// loadInstalledPlugins 加载所有已安装且需要启动时激活的插件
func (app *App) loadInstalledPlugins() {
	ctx := context.Background()

	// 插件运行体落用户数据目录（安装解包目标，见 PluginService.getAppRoot）
	dataDir, err := util.DataDir()
	if err != nil {
		logger.Log.Errorf("解析用户数据目录失败: %v", err)
		return
	}

	// 查询所有插件
	plugins, err := app.PluginService.List(ctx, &database.QueryOption{})
	if err != nil {
		logger.Log.Errorf("查询已安装插件失败: %v", err)
		return
	}

	runtimeLoaded := 0
	pureUICount := 0
	pendingTrust := 0      // trusted=false 未激活（需用户手动信任）
	restrictedSkipped := 0 // 受限模式下跳过的非 bundled 插件

	restrictedMode := false
	if app.SettingsService != nil {
		restrictedMode = app.SettingsService.GetSettings().PluginSettings.RestrictedMode
	}

	for _, p := range plugins {
		// 跳过已卸载的插件
		if p.Uninstalled.Valid && p.Uninstalled.Bool {
			continue
		}

		// 信任门控（决策6）：trusted 非真（未设置或显式 false）不激活
		if !p.Trusted.Valid || !p.Trusted.Bool {
			pendingTrust++
			logger.Log.Infof("插件未信任，跳过激活（需手动信任）: %s", p.PublicID.String)
			continue
		}

		// 受限模式（决策4）：开启时跳过所有非 bundled 插件（来源未设置视作非 bundled）
		if restrictedMode && (!p.Source.Valid || p.Source.String != plugin.SourceBundled) {
			restrictedSkipped++
			logger.Log.Infof("受限模式启用，跳过非 bundled 插件: %s", p.PublicID.String)
			continue
		}

		if err := app.PluginService.ActivatePlugin(ctx, p); err != nil {
			logger.Log.Warnf("启动期激活插件失败: %s, %v", p.PublicID.String, err)
			continue
		}

		// 统计类型
		pluginRootDir := filepath.Join(dataDir, p.RootPath.String)
		manifestPath := filepath.Join(pluginRootDir, "plugin.json")
		manifestBytes, _ := os.ReadFile(manifestPath)
		var manifest dto.PluginManifest
		_ = json.Unmarshal(manifestBytes, &manifest)
		if manifest.Extensions != nil {
			// 运行时判据与安装闸门（service.go parsePluginPackage 的声明11 修正）同源：
			// siteAuthorFetch 的拉取 RPC 由插件进程承载，纯该段插件也是运行时插件
			hasRuntime := len(manifest.Extensions.WorkFetch) > 0 || len(manifest.Extensions.SiteBrowsers) > 0 ||
				len(manifest.Extensions.SiteAuthorFetch) > 0
			if hasRuntime {
				runtimeLoaded++
			} else {
				pureUICount++
			}
		}
	}

	logger.Log.Infof("插件加载完成: %d 个运行时, %d 个纯 UI, 共 %d 个; 未信任待激活 %d 个, 受限模式跳过 %d 个",
		runtimeLoaded, pureUICount, len(plugins), pendingTrust, restrictedSkipped)
}

// parseFrontendExtensionContent 按 kind 解析 content 字段并填充 FrontendExtensionConfig（决策6：各类定位键非空校验统一在后端）
func parseFrontendExtensionContent(fe dto.FrontendExtensionDeclaration, cfg *base.FrontendExtensionConfig, publicId, cacheKey string) error {
	if len(fe.Content) == 0 {
		return nil
	}

	switch cfg.Kind {
	case base.FrontendExtensionKindEmbed:
		var c dto.EmbedContent
		if err := json.Unmarshal(fe.Content, &c); err != nil {
			return fmt.Errorf("解析 embed content 失败: %w", err)
		}
		if c.Position == "" {
			return fmt.Errorf("embed 前端扩展 position 不能为空")
		}
		cfg.ContentType = base.ContentType(c.ContentType)
		cfg.Content = resolveSourceURLs(c.Source, c.ContentType, publicId, cacheKey)
		cfg.Position = c.Position
		cfg.Props = c.Props

	case base.FrontendExtensionKindView:
		var c dto.ViewContent
		if err := json.Unmarshal(fe.Content, &c); err != nil {
			return fmt.Errorf("解析 view content 失败: %w", err)
		}
		cfg.ContentType = base.ContentType(c.ContentType)
		cfg.Content = resolveSourceURLs(c.Source, c.ContentType, publicId, cacheKey)
		cfg.Title = c.Title
		cfg.Parent = c.Parent
		cfg.KeepAlive = c.KeepAlive
		cfg.Props = c.Props

	case base.FrontendExtensionKindMenu:
		var c dto.MenuContent
		if err := json.Unmarshal(fe.Content, &c); err != nil {
			return fmt.Errorf("解析 menu content 失败: %w", err)
		}
		// menu 须为叶子项（viewId 跳转）或父项（children 展开）之一，两者皆空为无效声明
		if c.ViewId == "" && len(c.Children) == 0 {
			return fmt.Errorf("menu 前端扩展须提供 viewId（叶子项）或 children（父项）")
		}
		cfg.ViewId = c.ViewId
		cfg.Children = convertFrontendExtensionChildren(c.Children, cfg.Metadata.PluginID, publicId, cacheKey)
		if c.Icon != "" {
			if strings.HasPrefix(c.Icon, hostIconRefPrefix) {
				// 宿主图标名引用（ep:<Name>）：原样透传，前端摄入层按名解析为 Element Plus 图标组件
				cfg.Icon = c.Icon
			} else {
				cfg.Icon = resolveIconURL(c.Icon, publicId, cacheKey)
			}
		}

	case base.FrontendExtensionKindSiteBrowserList:
		var c dto.SiteBrowserListContent
		if err := json.Unmarshal(fe.Content, &c); err != nil {
			return fmt.Errorf("解析 siteBrowserList content 失败: %w", err)
		}
		if c.ExtensionId == "" {
			return fmt.Errorf("siteBrowserList 前端扩展 extensionId 不能为空")
		}
		cfg.ExtensionId = c.ExtensionId
		if c.Icon != "" {
			cfg.Icon = resolveIconURL(c.Icon, publicId, cacheKey)
		}

	case base.FrontendExtensionKindReplaceView:
		var c dto.ReplaceViewContent
		if err := json.Unmarshal(fe.Content, &c); err != nil {
			return fmt.Errorf("解析 replaceView content 失败: %w", err)
		}
		if c.Target == "" {
			return fmt.Errorf("replaceView 前端扩展 target 不能为空")
		}
		cfg.ContentType = base.ContentType(c.ContentType)
		cfg.Content = resolveSourceURLs(c.Source, c.ContentType, publicId, cacheKey)
		cfg.Target = c.Target
		cfg.Props = c.Props

	case base.FrontendExtensionKindDialog:
		var c dto.DialogContent
		if err := json.Unmarshal(fe.Content, &c); err != nil {
			return fmt.Errorf("解析 dialog content 失败: %w", err)
		}
		cfg.ContentType = base.ContentType(c.ContentType)
		cfg.Content = resolveSourceURLs(c.Source, c.ContentType, publicId, cacheKey)
		cfg.Props = c.Props

	case base.FrontendExtensionKindResourceViewer:
		var c dto.ResourceViewerContent
		if err := json.Unmarshal(fe.Content, &c); err != nil {
			return fmt.Errorf("解析 resourceViewer content 失败: %w", err)
		}
		// resourceType 必填：前端按 resourceType 路由渲染器，空值无法命中
		if c.ResourceType == "" {
			return fmt.Errorf("resourceViewer 前端扩展 resourceType 不能为空")
		}
		cfg.ContentType = base.ContentType(c.ContentType)
		cfg.Content = resolveSourceURLs(c.Source, c.ContentType, publicId, cacheKey)
		cfg.ResourceType = c.ResourceType
		cfg.Props = c.Props
	}

	return nil
}

// convertFrontendExtensionChildren 递归转换子前端扩展声明为 FrontendExtensionConfig
func convertFrontendExtensionChildren(children []dto.FrontendExtensionDeclaration, pluginID int64, publicId, cacheKey string) []base.FrontendExtensionConfig {
	if len(children) == 0 {
		return nil
	}
	result := make([]base.FrontendExtensionConfig, len(children))
	for i, child := range children {
		result[i].Metadata = &model.ExtensionMetadata{
			Type:           model.ExtensionTypeFrontendExtension,
			ID:             child.ID,
			PluginID:       pluginID,
			PluginPublicID: publicId,
			Name:           child.Name,
			Description:    child.Description,
		}
		result[i].Kind = base.FrontendExtensionKind(child.Kind)
		result[i].Order = child.Order

		if err := parseFrontendExtensionContent(child, &result[i], publicId, cacheKey); err != nil {
			logger.Log.Warnf("解析子前端扩展 content 失败 %s/%s: %v", publicId, child.ID, err)
		}
	}
	return result
}

// resolveSourceURLs 将组件源中的相对路径转换为完整 URL
func resolveSourceURLs(source json.RawMessage, contentType, publicId, cacheKey string) json.RawMessage {
	if len(source) == 0 || contentType == "code" {
		return source
	}

	var c map[string]string
	if err := json.Unmarshal(source, &c); err != nil {
		return source
	}

	prefix := "/plugin/" + publicId + "/" + cacheKey + "/"
	for key, path := range c {
		if path != "" {
			c[key] = prefix + path
		}
	}

	result, err := json.Marshal(c)
	if err != nil {
		return source
	}
	return result
}

// hostIconRefPrefix 宿主图标名引用前缀（menu content.icon 的另一种声明形态）：
// "ep:<Name>" 原样透传给前端，由前端摄入层解析为宿主注册表内的 Element Plus 图标组件
const hostIconRefPrefix = "ep:"

// resolveIconURL 将图标相对路径转换为完整 URL
func resolveIconURL(iconPath, publicId, cacheKey string) string {
	if iconPath == "" {
		return ""
	}
	return "/plugin/" + publicId + "/" + cacheKey + "/" + iconPath
}

type taskCreateAdapter struct {
	svc *task.Service
}

func (a *taskCreateAdapter) Submission(plugin, id, site string) pluginsdkdto.SubmitConsumer {
	return a.svc.Submission(plugin, id, site)
}

func (a *taskCreateAdapter) CreateTaskByURL(ctx context.Context, url string) (*pluginsdkdto.CreateTaskResult, error) {
	resp, err := a.svc.CreateTaskByURL(ctx, url)
	if err != nil {
		return nil, err
	}
	return &pluginsdkdto.CreateTaskResult{
		Succeed:       resp.Succeed,
		AddedQuantity: resp.AddedQuantity,
		Msg:           resp.Msg,
	}, nil
}

// taskStagingAdapter task 模块暂存基建（路径派生/命名/作用域确保的包级函数）适配为
// download.StagingPaths 窄接口——download 与 task 双向零 import，装配层缝合（先例同 WorkTaskWriter/Reader）
type taskStagingAdapter struct{}

func (taskStagingAdapter) StagingPath(workDir string, taskID int64) string {
	return task.DownloadStagingPath(workDir, taskID)
}

func (taskStagingAdapter) StagingFileName(role string, storeSeq int, ext string) string {
	return task.StagingFileName(role, storeSeq, ext)
}

func (taskStagingAdapter) EnsureStagingScope(ctx context.Context, workDir string, taskID int64) (string, error) {
	return task.EnsureDownloadScope(ctx, workDir, taskID)
}

// taskStagingCleaner task 模块暂存基建适配为 taskManager.StagingCleaner 窄接口（按任务 ID
// 集合删下载暂存目录，work 删除链治理用）——缝合形态同 taskStagingAdapter
type taskStagingCleaner struct {
	workDirGetter    func() string
	commitProtection *downloadCommit.Service
}

func (c taskStagingCleaner) CleanStagingByTaskIds(ctx context.Context, taskIds []int64) error {
	if c.commitProtection != nil {
		if c.commitProtection.GloballyBlocked() {
			logger.Log.Warnf("[staging] 下载提交保护范围不确定，暂缓清理任务下载暂存（%d 个任务）", len(taskIds))
			return nil
		}
		filtered := make([]int64, 0, len(taskIds))
		for _, id := range taskIds {
			if c.commitProtection.TaskProtected(id) {
				logger.Log.Infof("[staging] 任务 %d 存在未收口下载提交记录，保留其暂存作用域", id)
				continue
			}
			filtered = append(filtered, id)
		}
		taskIds = filtered
	}
	return task.CleanupStagingByTaskIds(c.workDirGetter(), taskIds)
}

// outboxJournalPublisher 下载提交待发事件的接收端：journal.Service.AppendOnce 在同一事务内
// 以事件键唯一去重（重复投递只产生一次账行）；下载待发事件都是入库域 work_ingested。
type outboxJournalPublisher struct {
	svc *journal.Service
}

func (p outboxJournalPublisher) DeliverOnce(ctx context.Context, eventKey, eventType string, subjectID int64, payload string) error {
	_, err := p.svc.AppendOnce(ctx, eventKey, entity2.JournalDomainIngest, eventType, subjectID, payload)
	return err
}

// pluginExecFactoryAdapter 实现 download.PluginExecFactory：经作品拉取注册表取插件任务执行器
type pluginExecFactoryAdapter struct {
	registry *extension2.WorkFetchRegistry
}

// Executor 按插件公开 ID 取执行器（执行器按注册表现取，插件身份在调用参数中携带）
func (a *pluginExecFactoryAdapter) Executor(pluginPublicId string) (download.PluginExecutor, error) {
	return extension2.NewTaskExecutor(a.registry), nil
}

// wailsFrontendEventProvider 桥接 Wails Events 实现前后端通信
// 使用延迟获取避免初始化时序问题（插件加载早于 SetEventEmitter）
type wailsFrontendEventProvider struct {
	emitterFunc func() extension2.WailsEventEmitter
	onEventFunc func() func(topic string, callback func(data any)) func()
}

func (p *wailsFrontendEventProvider) PublishToFrontend(topic string, data []byte) error {
	emitter := p.emitterFunc()
	if emitter != nil {
		emitter.Emit(topic, data)
	} else {
		logger.Log.Warnw("插件事件转发失败: emitter 为 nil", "topic", topic)
	}
	return nil
}

func (p *wailsFrontendEventProvider) SubscribeFrontend(topic string, pushCh func([]byte)) (func(), error) {
	onEvent := p.onEventFunc()
	if onEvent == nil {
		logger.Log.Warnw("插件订阅前端事件失败: onEvent 为 nil", "topic", topic)
		return func() {}, nil
	}
	cancel := onEvent(topic, func(data any) {
		var bytes []byte
		switch v := data.(type) {
		case []byte:
			bytes = v
		case string:
			bytes = []byte(v)
		default:
			bytes, _ = json.Marshal(v)
		}
		if bytes != nil {
			pushCh(bytes)
		}
	})
	logger.Log.Infow("插件已订阅前端事件", "topic", topic)
	return cancel, nil
}

func (p *wailsFrontendEventProvider) UnsubscribeFrontend(topic string) error {
	return nil
}

// initBaseServices 初始化基础服务（无服务依赖）。dataDir 为用户数据目录
// （NewApp 已解析，写输出——settings.json/share-instance-id/对话框默认路径——均落在其下）
func (app *App) initBaseServices(dataDir string) {
	// 领域记账服务（纯 append-only 账表写读，无服务依赖；任务终态记账的记账一路在此注入）
	app.JournalService = journal.NewService(journal.NewRepository(app.db))

	// 维度清单服务（tag namespace / author role 关联级维度的候选值清单，同构独立两模块）。
	// 先于 reWorkTag/reWorkAuthor 创建——两者的手动挂联链注入清单登记与事务执行器
	app.TagNamespaceService = tagNamespace.NewService(tagNamespace.NewRepository(app.db))
	app.AuthorRoleService = authorRole.NewService(authorRole.NewRepository(app.db))

	// localTag 服务（删除编排注入事务执行器与 siteTag/reWorkTag 仓储——siteTag 服务构造依赖
	// localTag 服务，经仓储接线满足窄接口以打破装配环）
	localTagRepo := localTag.NewRepository(app.db)
	siteTagRepo := siteTag.NewRepository(app.db)
	reWorkTagRepo := reWorkTag.NewRepository(app.db)
	app.LocalTagService = localTag.NewService(localTagRepo, &dbTransactorAdapter{db: app.db}, siteTagRepo, reWorkTagRepo)

	// reWorkAuthor 服务（localAuthor 删除编排的关联删除提供方，须先于 localAuthor 创建；
	// 手动挂联链注入事务执行器与 role 清单登记——关联写入与清单登记同事务）
	reWorkAuthorRepo := reWorkAuthor.NewRepository(app.db)
	app.ReWorkAuthorService = reWorkAuthor.NewService(reWorkAuthorRepo, &dbTransactorAdapter{db: app.db}, app.AuthorRoleService)

	// localAuthor 服务（删除编排注入：事务执行器 + 站点绑定/镜像列清理仓储 + 关联删除服务）
	localAuthorRepo := localAuthor.NewRepository(app.db)
	siteAuthorRepo := siteAuthor.NewRepository(app.db)
	workRepo := work.NewRepository(app.db)
	app.LocalAuthorService = localAuthor.NewService(
		localAuthorRepo,
		&dbTransactorAdapter{db: app.db},
		siteAuthorRepo,          // SiteAuthorBindingClearer（清 site_author 绑定列）
		app.ReWorkAuthorService, // ReWorkAuthorDeleter（删 re_work_author 关联）
		workRepo,                // WorkAuthorMirrorClearer（清 work 镜像列，含软删行）
	)

	// site 服务（需在 siteTag 之前初始化，因为 siteTag 依赖 site 的查询接口）
	siteRepo := site.NewRepository(app.db)
	app.SiteService = site.NewService(siteRepo)

	// siteTag 服务（删除编排注入事务执行器与 reWorkTag 仓储——reWorkTag 服务构造在其后，
	// 经仓储接线满足窄接口，与 localTag 删除编排同款）
	app.SiteTagService = siteTag.NewService(siteTagRepo, app.LocalTagService, app.LocalTagService, app.SiteService,
		&dbTransactorAdapter{db: app.db}, reWorkTagRepo) // ReWorkTagDeleter（删 re_work_tag 关联）

	// siteAuthor 服务（仓储已随 localAuthor 删除编排提前创建；删除编排注入事务执行器与 reWorkAuthor 服务）
	app.SiteAuthorService = siteAuthor.NewService(siteAuthorRepo, app.LocalAuthorService, app.SiteService,
		&dbTransactorAdapter{db: app.db}, app.ReWorkAuthorService) // ReWorkAuthorDeleter（删 re_work_author 关联）

	// shareLock 作品锁注册中心（进程内内存态能力包单例：拉取会话登记/解除作品引用，
	// 触碰作品的操作前查询防竞态；进程退出自动解除，无持久化）
	app.ShareLockRegistry = shareLock.NewShareLockRegistry()

	// 资源变更共享互斥（进程内单例，阶段2 装配）：可取消键互斥，同键串行/异键并行；
	// backup 同源落位串行经 SetMutationLocker 接入本实例
	app.MutationLocks = resourceMutation.NewMutex()

	// backup 服务
	backupRepo := backup.NewRepository(app.db)
	app.BackupService = backup.NewService(backupRepo, func() string {
		return app.SettingsService.GetWorkDir()
	})
	app.BackupService.SetMutationLocker(app.MutationLocks)
	// persistentStore 服务
	psRepo := persistentStore.NewRepository(app.db)
	app.PersistentStoreService = persistentStore.NewService(psRepo, app.BackupService, func() string {
		return app.SettingsService.GetWorkDir()
	})
	// 软删链业务互斥与所有权闭环装配（阶段3）：persistentStore 取共享互斥的源文件锁 +
	// 经 resourceMutation journal 登记操作所有权，软删 CAS 与提交标记同事务；
	// journal 的启动恢复经 backup/persistentStore 能力收口
	// 操作记录仓储提为字段（提交窗重验的待恢复查询适配与 journal 服务共用同一仓储实例）
	app.mutationJournalRepo = resourceMutation.NewJournalRepository(app.db)
	app.MutationJournal = resourceMutation.NewJournalService(
		app.mutationJournalRepo,
		func() string { return app.SettingsService.GetWorkDir() },
	)
	app.PersistentStoreService.SetMutationLocker(app.MutationLocks)
	app.PersistentStoreService.SetTransactor(&dbTransactorAdapter{db: app.db})
	app.PersistentStoreService.SetMutationJournal(app.MutationJournal)
	app.MutationJournal.SetBackupClaims(app.BackupService)
	app.MutationJournal.SetStoreRows(app.PersistentStoreService)
	// 下载提交记录数据层（阶段2）：与软删链/备份共用同一互斥单例；保护投影注入入库恢复面
	app.DownloadCommitService = downloadCommit.NewService(downloadCommit.NewRepository(app.db), func() string {
		return app.SettingsService.GetWorkDir()
	})
	app.DownloadCommitService.SetMutex(app.MutationLocks)
	app.DownloadCommitService.SetIngestAborter(app.PersistentStoreService)
	app.DownloadCommitService.SetMutationRecovery(app.MutationJournal)
	app.DownloadCommitService.SetOutboxPublisher(outboxJournalPublisher{svc: app.JournalService})
	app.PersistentStoreService.SetCommitProtection(app.DownloadCommitService)
	app.StoreFileHandler.SetStateResolver(app.PersistentStoreService)
	// /store/ 状态路由：软删记录的文件在 backup/，按 original_file_path 反查服务
	app.StoreFileHandler.SetBackupResolver(app.BackupService)

	// resource 服务（store 行读取注入 persistentStore.Service：分享收件逐文件内容判定第二跳）
	resourceRepo := resource.NewRepository(app.db)
	resourceStoreRepo := resource.NewResourceStoreRepository(app.db)
	app.ResourceService = resource.NewService(resourceRepo, resourceStoreRepo, app.PersistentStoreService)
	// 已提交记录恢复后补做提交后被崩溃跳过的资源完整度重算
	app.DownloadCommitService.SetResourceCompleter(app.ResourceService)

	// reWorkTag 服务（手动挂联链注入事务执行器与 ns 清单登记——关联写入与清单登记同事务）
	app.ReWorkTagService = reWorkTag.NewService(reWorkTagRepo, &dbTransactorAdapter{db: app.db}, app.TagNamespaceService)

	// settings 服务
	settingsFilePath := filepath.Join(dataDir, "config/settings.json")
	app.SettingsService = settings.NewService(settingsFilePath)

	// 粘性记忆服务（交互冲突面显选的记/取；authorInfo 手动拉取面与 task 任务 URL 创建面
	// 共用同一实例，后续冲突面按同接口接入）
	app.StickyMemoryService = stickymemory.NewService(stickymemory.NewRepository(app.db))

	// 插件偏好记忆服务（插件经问答沉淀的用户决策）：运行时面与管理面共享同一仓储——
	// 管理面删除后运行时读取即无记录，插件下次问答重新发起
	pluginPreferenceRepo := pluginpreference.NewRepository(app.db)
	app.PluginPreferenceService = pluginpreference.NewService(pluginPreferenceRepo)
	app.PluginPreferenceManagementService = pluginpreference.NewManagementService(pluginPreferenceRepo)

	// authorInfo 服务（作者个人信息编排：site 侧拉取主链元数据回写+头像四调用入库、local 侧
	// 头像导入/移除、作者删除联动头像清理）。拉取能力桥依赖插件加载器，经 SetSiteAuthorFetcher
	// 在插件装配段延迟注入
	app.AuthorInfoService = authorInfo.NewService(
		app.SiteAuthorService,      // SiteAuthorStore（目标行反查/元数据回写/引用列）
		app.LocalAuthorService,     // LocalAuthorStore（local 头像导入：行校验/引用列）
		app.PersistentStoreService, // StoreIngestor（四调用入库）
		app.PersistentStoreService, // AvatarStoreOps（换头像删旧行/删除联动行清理）
		app.SettingsService,        // AuthorFetchSettings
		app.SettingsService,        // WorkDirProvider
		&dbTransactorAdapter{db: app.db},
		app.StickyMemoryService, // DisambiguationMemory（手动拉取冲突显选的记忆读写）
	)
	// 删除联动接线：siteAuthor/localAuthor 删除编排经窄接口清理被删作者的头像行与文件
	app.SiteAuthorService.SetAvatarFileCleaner(app.AuthorInfoService)
	app.LocalAuthorService.SetAvatarFileCleaner(app.AuthorInfoService)
	// 头像展示 enrich 接线：siteAuthor/localAuthor 展示链组装处批量补头像路径（persistentStore
	// 服务在两服务之后创建，经 setter 注入）；reWorkAuthor 的 Ranked* 产出（作品卡片/详情的作者
	// 数据源）经两侧路径解析器后置补齐
	app.SiteAuthorService.SetAvatarStoreReader(app.PersistentStoreService)
	app.LocalAuthorService.SetAvatarStoreReader(app.PersistentStoreService)
	app.ReWorkAuthorService.SetAvatarPathResolvers(app.SiteAuthorService, app.LocalAuthorService)

	// 设置工作目录
	app.StoreFileHandler.SetWorkDir(app.SettingsService.GetWorkDir())

	// appLauncher 服务
	app.AppLauncherService = appLauncher.NewService(app.SettingsService)

	// storageLocation 服务（三目录契约展示面：程序目录/用户数据目录/资源库目录，设置页「存储位置」区块数据源）
	app.StorageLocationService = storageLocation.NewService(app.SettingsService)

	// fileSysUtil 服务（对话框默认路径指向用户数据目录——正式安装在 Program Files 时
	// 程序目录不可写也非用户惯常浏览起点）
	app.FileSysUtilService = fileSysUtil.NewService(dataDir)

	// frontendLog 服务
	app.FrontendLogService = frontendLog.NewService()

	// export 服务（导出数据收集 + 导出任务两步创建编排；工作目录取 settings。打包执行归
	// ExportExecution 执行面策略，注册进任务管理器策略表；导出任务创建/启动能力经适配器
	// 延迟取用——ExportService 先于 TaskService/TaskManager 创建）
	app.ExportService = export.NewService(
		export.NewRepository(app.db),
		export.NewExportTaskRepository(app.db),
		func() string { return constant.AppVersion },
		func() string { return app.SettingsService.GetWorkDir() },
	)
	app.ExportService.SetTaskControl(&exportTaskControlAdapter{
		getTaskSvc: func() *task.Service { return app.TaskService },
		getMgr:     func() *taskManager.Manager { return app.TaskManagerService },
	})

	// share 服务（分享方发布：复用 export 收集/规划数据面 + 出站隧道连中继；事件走 share-events）。
	// 数据面依赖经接口注入（export.Service 实现 Collect、export.Packer 实现 Plan——发起方 share 编排）；
	// 设备绑定实例 ID 持久化于数据目录 config/，读取失败降级为本次运行的随机实例（溯源锚点不阻断分享）
	shareInstanceID, err := share.LoadOrCreateInstanceID(filepath.Join(dataDir, "config", "share-instance-id"))
	if err != nil {
		shareInstanceID = fmt.Sprintf("ephemeral-%d", time.Now().UnixNano())
		logger.Log.Warnf("[share] 实例 ID 持久化失败，本次运行使用临时实例: %v", err)
	}
	app.ShareService = share.NewService(
		share.NewRepository(app.db),
		app.ExportService,
		export.NewPacker(),
		func() string { return app.SettingsService.GetSettings().ShareSettings.RelayAddress },
		func() string { return app.SettingsService.GetWorkDir() },
		shareInstanceID,
		share.NewWailsShareEmitter(func() share.EventEmitter { return app.taskProgressEmitter }),
		// share-receive 收件任务创建/启动能力：task.Service + taskManager 经适配器组合；
		// 二者在本阶段之后创建，经闭包运行期取用（收件拉取调用时均已就绪）
		&builtinTaskControlAdapter{
			getTaskSvc: func() *task.Service { return app.TaskService },
			getMgr:     func() *taskManager.Manager { return app.TaskManagerService },
		},
		// 供流作品锁登记/解除：收件人拉取中的作品防宿主本地替换/删除（与替换链/回收站查锁同一单例）
		app.ShareLockRegistry,
	)
	// 分享包内文件名模板与导出任务同源取值（同名同式），经设置服务读取
	app.ShareService.SetFileNameFormat(app.SettingsService.GetFileNameFormat)
	// 收件拨号统筹器（进程级单例，并发 8 槽 + 速率 50/min）：注入分享服务——Receive 预拉
	// manifest 与各收件子任务文件拉取共享同一门控，接收方把并发流数与拨号速率对齐到发送方
	// 会话上限与中继限流之内，避免并发自由竞争触发流被拒与拨号限流的拥塞反馈。
	app.ShareService.SetDialCoordinator(share.NewDialCoordinator(8, 50))

	// 外部接口服务（本机回环 HTTP 操作面）：监听默认关闭，起停由设置侧控制。操作注册表
	// 当前仅样例操作（无业务依赖，自检注册表与信封通路）。token 恒非空不变量：设置为空
	//（首次启动或整体重置后）即生成随机值持久化，监听器、设置页展示、发现文件三方同值
	externalApiToken := app.SettingsService.GetSettings().ExternalApi.Token
	if externalApiToken == "" {
		if generated, genErr := externalapi.GenerateToken(); genErr != nil {
			logger.Log.Warnf("外部接口 token 生成失败，交由监听器构造随机兜底: %v", genErr)
		} else if saveErr := app.SettingsService.SaveSettings([]settings.SettingChange{
			{Path: "externalApi.token", Value: generated},
		}); saveErr != nil {
			logger.Log.Warnf("外部接口 token 持久化失败: %v", saveErr)
		} else {
			externalApiToken = generated
		}
	}
	externalApiRegistry := externalapi.NewRegistry()
	if err := externalapi.RegisterSampleOperation(externalApiRegistry); err != nil {
		logger.Log.Warnf("外部接口样例操作注册失败: %v", err)
	}
	app.ExternalApiServer, err = externalapi.NewServer(externalApiRegistry, externalApiToken)
	if err != nil {
		logger.Log.Warnf("外部接口服务装配失败: %v", err)
	} else {
		// 外部操作记录面：外部调用的问责账由监听器在操作分发层统一落库（尽力而为，
		// 写账失败不影响操作响应），游标查询端点与设置页只读列表读同一账表
		app.ExternalApiOpRecordService = externalapi.NewOpRecordService(externalapi.NewOpRecordRepository(app.db))
		app.ExternalApiServer.SetOpRecordStore(app.ExternalApiOpRecordService)
		// 生命周期管理器：设置保存回调与设置页控制方法经它差量同步监听起停与发现文件
		// 写删；发现文件位于用户数据目录（外部智能体寻址鉴权的契约文件）
		app.ExternalApiLifecycle = externalapi.NewLifecycle(app.ExternalApiServer, dataDir)
		// 启动即按设置应用目标态：上次开着→起监听+写发现文件。失败降级为日志（设置页
		// 开关仍为开，用户重开一次即重试）
		if externalApiCfg := app.SettingsService.GetSettings().ExternalApi; externalApiCfg.Enabled {
			if syncErr := app.ExternalApiLifecycle.SyncExternalApi(externalApiCfg.Enabled, externalApiCfg.Port, externalApiCfg.Token); syncErr != nil {
				logger.Log.Warnf("外部接口监听启动失败: %v", syncErr)
			}
		}
	}
}

// registerStoreDirs 装配期注册 store 存储目录白名单（调用须先于 fsmonitor 启动——
// 对账扫描根与 USN 缓存种子在监控启动时取注册快照）。各业务域在此登记自己的库内持久
// 数据子树，persistentStore 据此代管落盘校验与对账监控。
func registerStoreDirs() error {
	// 作品资源域条目（store/work）的路径与属主声明在作品资源模块，单一源，此处仅按装配时序调用
	if err := resource.RegisterStoreDirs(); err != nil {
		return err
	}
	// 作者头像域条目（store/avatar/local|site）的路径与属主声明在作者个人信息模块，
	// 单一源，此处仅按装配时序调用
	if err := authorInfo.RegisterStoreDirs(); err != nil {
		return err
	}
	return nil
}

// switchWorkDirOwnerLock 库根切换链的独占锁换挂（设置保存/重置回调调用；幂等——同指
// 库根重复保存不换锁）。库根变化时释放旧库根锁并取得新库根锁；新库根已被其他实例占用
// 或加锁失败时记录用户可读错误并保持无锁（fsmonitor 已按库根变更暂停等待重启，重启后
// 启动期锁检查硬拒绝该库根）
func (app *App) switchWorkDirOwnerLock(newWorkDir string) {
	if app.workDirOwnerLock != nil && sameWorkDirPath(app.workDirOwnerLock.workDir, newWorkDir) {
		return
	}
	if app.workDirOwnerLock != nil {
		oldDir := app.workDirOwnerLock.workDir
		app.workDirOwnerLock.release()
		app.workDirOwnerLock = nil
		logger.Log.Infof("已释放原库根独占锁: %s", oldDir)
	}
	if newWorkDir == "" {
		return
	}
	wdLock, err := AcquireWorkDirOwnerLock(newWorkDir)
	if err != nil {
		logger.Log.Errorw("切换资源库目录未能取得库根独占锁（新库根可能已被另一个应用实例占用）",
			"workDir", newWorkDir, "error", err)
		return
	}
	app.workDirOwnerLock = wdLock
}

// initAdvancedServices 初始化高级服务（依赖其他服务）
func (app *App) initAdvancedServices() error {
	// workSet 仓储（提前创建，用于 workSetWriterAdapter + 复原引用校验）
	workSetRepo := workSet.NewRepository(app.db)
	// reWorkWorkSet 仓储（提前创建，复用给 work 的 Writer/Reader 与 workSet/search）
	reWorkWorkSetRepo := reWorkWorkSet.NewRepository(app.db)
	// reWorkSetWorkSet 仓储（作品集间父子关联，workSet 传递包含原语 CollectDescendantWorkIDs 用）
	reWorkSetWorkSetRepo := reWorkSetWorkSet.NewRepository(app.db)

	// work 服务
	workRepo := work.NewRepository(app.db)
	workResourceStoreRepo := resource.NewResourceStoreRepository(app.db)
	app.WorkService = work.NewService(
		workRepo,
		&dbTransactorAdapter{db: app.db},
		app.LocalTagService,
		app.LocalAuthorService,
		app.SiteTagService,
		app.SiteAuthorService,
		app.SiteService,
		app.ResourceService,
		app.ReWorkTagService,
		reWorkWorkSetRepo,
		app.ResourceService,
		app.SiteAuthorService,
		app.SiteTagService,
		&workSetWriterAdapter{repo: workSetRepo},
		app.ReWorkAuthorService,
		app.LocalTagService,
		app.SiteTagService,
		app.SiteService,
		app.LocalAuthorService,
		app.ReWorkAuthorService,
		app.ResourceService,
		app.ResourceService, // ResourceStoreBatchReader(ListStoresByResourceIds)
		app.PersistentStoreService,
		app.ReWorkTagService,
		app.LocalTagService,
		app.LocalAuthorService,
		app.PersistentStoreService,
		nil,
		workResourceStoreRepo, // ResourceStoreHardDeleter(DeleteByResourceIds)
		reWorkSetWorkSetRepo,
		workSetRepo,             // CoverReferenceClearer（purge 链首步清封面引用）
		app.ShareLockRegistry,   // WorkLockChecker（软删除前置作品锁守卫）
		app.TagNamespaceService, // TagNamespaceInventoryWriter（入库链 ns 清单登记）
		app.AuthorRoleService,   // AuthorRoleInventoryWriter（入库链 role 清单登记）
	)

	// fsmonitor 工作目录监控服务（事件驱动监控外部文件操作 + workDir 切换暂停）
	// 操作抑制开关（D7）：按设置注入 storeRegistry，关闭则不抑制内部写入（退回误报原状态）
	storeRegistry.SetSuppressEnabled(app.SettingsService.GetSettings().FsmonitorSettings.SuppressEnabled)
	// D7 开关即时生效：设置保存/重置后联动同步到 storeRegistry（避免改开关需重启）
	app.SettingsService.SetAfterSave(func(s *settings.Settings) {
		storeRegistry.SetSuppressEnabled(s.FsmonitorSettings.SuppressEnabled)
		// /store/ 文件服务的工作目录快照随保存即时刷新（保存即生效，无需重启）；
		// fsmonitor 懒启动经评估降级为重启生效（保存成功后前端提示），此处不联动
		app.StoreFileHandler.SetWorkDir(s.WorkDir)
		// 库根跨进程独占锁随切换链换挂（阶段2 裁决A）：库根实际变化时释放旧库根锁并取得
		// 新库根锁（fsmonitor watchWorkDir 轮询到变更会暂停监控等待重启）；新库根已被其他
		// 实例占用时设置已落盘不可回滚，本实例记录用户可读错误并保持无锁运行，重启后启动
		// 期锁检查硬拒绝
		app.switchWorkDirOwnerLock(s.WorkDir)
		// 外部接口设置联动（差量同步：开关起停监听与发现文件写删、固定端口换绑、token
		// 换钥）。同步失败降级为日志——设置已持久化，设置页开关操作另有带失败原因的响应附注
		if app.ExternalApiLifecycle != nil {
			if syncErr := app.ExternalApiLifecycle.SyncExternalApi(s.ExternalApi.Enabled, s.ExternalApi.Port, s.ExternalApi.Token); syncErr != nil {
				logger.Log.Errorw("外部接口设置联动失败", "error", syncErr)
			}
		}
	})
	// 启动监控前规范化 file_path 分隔符（历史数据统一正斜杠，避免对账路径比对误报）
	if n, err := app.PersistentStoreService.NormalizeFilePaths(context.Background()); err != nil {
		logger.Log.Warnf("规范化 file_path 分隔符失败: %v", err)
	} else if n > 0 {
		logger.Log.Infof("[persistentStore] file_path 分隔符规范化完成，共 %d 条", n)
	}
	// 下载提交记录保护范围加载（须先于入库恢复与暂存清扫/任务派发）：未收口提交记录关联的
	// 叶任务、替换备份操作、入库登记行与文件路径进入保护快照；加载失败时快照转全局保护
	// （宁停勿写），后续 RecoverIngest 据该投影跳过关联登记行
	if _, err := app.DownloadCommitService.LoadProtection(context.Background()); err != nil {
		logger.Log.Warnf("[downloadCommit] 下载提交保护范围加载失败（按全局保护暂停写入与清扫）: %v", err)
	}
	// 业务操作记录恢复第一步（须早于入库/备份通用恢复与 fsmonitor/治理启动——计划 §6.3
	// 「读取未完成业务操作并保护相关引用和路径」）：凡备份账本已提交清单行的未收口记录，
	// 先认领并把清单行 ID 落入确认集，引用保护随记录持久化先生效
	if claimed, err := app.MutationJournal.ClaimPendingOperationBackups(context.Background()); err != nil {
		logger.Log.Warnf("[resourceMutation] 操作记录认领失败（待下次启动重试）: %v", err)
	} else if claimed > 0 {
		logger.Log.Infof("[resourceMutation] 操作记录认领完成，钉住 %d 条在途备份引用", claimed)
	}
	// 入库登记行启动恢复（须早于 fsmonitor 启动——文件收口动作先于任何监控事件发生）：
	// 未提交入库的登记行按登记时声明的处置收口（退回暂存/丢弃/未落位删行），库根不匹配行
	// 保留；已被未收口业务操作记录关联的登记行跳过保全；工作目录未配置时 RecoverIngest 内部短路
	if recovered, err := app.PersistentStoreService.RecoverIngest(context.Background()); err != nil {
		logger.Log.Warnf("[persistentStore] 入库登记行恢复失败: %v", err)
	} else if recovered > 0 {
		logger.Log.Infof("[persistentStore] 入库登记行恢复完成，收口 %d 条", recovered)
	}
	// backup 清单行同款规范化：历史反斜杠行与 fsmonitor backup 域对账的正斜杠磁盘键永不匹配即恒判缺失
	if n, err := app.BackupService.NormalizeFilePaths(context.Background()); err != nil {
		logger.Log.Warnf("[backup] 规范化 file_path 分隔符失败: %v", err)
	} else if n > 0 {
		logger.Log.Infof("[backup] file_path 分隔符规范化完成，共 %d 条", n)
	}
	// 备份落位中断恢复（须早于 fsmonitor/治理启动——文件收口动作先于任何监控事件与
	// 治理巡检发生）：逐条收敛 backup/recovery/ 下未决账本（幂等）；工作目录未配置时内部短路。
	// 仍处于恢复中的清单行已排除在治理清理候选之外（ListCreatedBefore）
	if err := app.BackupService.RecoverPendingOperations(context.Background()); err != nil {
		logger.Log.Warnf("[backup] 落位中断恢复失败（待决现场保留，下次启动重试）: %v", err)
	}
	// 下载提交记录的待提交轮次：在操作记录通用收口之前把关联的替换备份操作转入补偿，
	// 避免通用恢复把尚未提交的软删前向收口为成功；随后由既有的「目标位空闲才复原」协议
	// 恢复旧文件（与普通软删补偿同一互斥顺序与同一协议）
	if prepared, err := app.DownloadCommitService.PreparePendingCompensation(context.Background()); err != nil {
		logger.Log.Warnf("[downloadCommit] 关联替换备份操作转入补偿失败（记录保留，下次启动重试）: %v", err)
	} else if prepared > 0 {
		logger.Log.Infof("[downloadCommit] 关联替换备份操作转入补偿 %d 条", prepared)
	}
	// 业务操作记录恢复第二步（计划 §6.3「依业务提交标记执行撤回、复原或成功收尾」，在备份
	// 账本收敛之后执行——先认领备份再依业务标记收口）：placed/verify_pending 记录按行实况
	// 完成已能确认的软删或保全待决；compensating 记录复原源文件后消费备份；单记录失败不阻断
	if closed, err := app.MutationJournal.ResolvePendingOperations(context.Background()); err != nil {
		logger.Log.Warnf("[resourceMutation] 操作记录收口失败（待决记录保留，下次启动重试）: %v", err)
	} else if closed > 0 {
		logger.Log.Infof("[resourceMutation] 操作记录恢复收口完成，收口 %d 条", closed)
	}
	// 下载提交记录启动恢复（既有备份认领/入库恢复/备份账本收敛/操作记录收口之后）：待提交
	// 记录确认补偿完成后写中断失败终态并同事务销记；已提交记录按目标终态补写并同事务销记；
	// 失败记录保留并继续保护。须早于 fsmonitor 与暂存清扫/任务派发
	if report, err := app.DownloadCommitService.RecoverStartup(context.Background()); err != nil {
		logger.Log.Warnf("[downloadCommit] 下载提交记录启动恢复失败（记录保留待下次启动重试）: %v", err)
	} else if report.Scanned > 0 {
		logger.Log.Infof("[downloadCommit] 下载提交记录启动恢复完成：扫描 %d 条，收口 %d 条，失败 %d 条",
			report.Scanned, report.Closed, report.Failed)
	}
	// task 仓储在本处先行构造，供启动父状态重聚合使用；TaskService 在后续装配阶段复用同一实例
	// （作品任务领域行仓储在 download 模块，taskRepo 建树写/双查读经其注入）。
	app.workTaskRepo = download.NewWorkTaskRepository(app.db)
	app.taskRepo = task.NewRepository(app.db, app.workTaskRepo, app.workTaskRepo)
	// 恢复链写完叶终态后的父状态重聚合：从叶状态重算全部父任务（重算中断后下次启动再次
	// 全量重算即可补齐；须早于 fsmonitor 启动、任务派发与前端快照读取）。此处 TaskService
	// 尚未装配，直接经仓储执行，不经由为空的 app.TaskService。
	if n, err := app.taskRepo.RecomputeParentStatusesFromLeaves(context.Background()); err != nil {
		logger.Log.Warnf("[task] 启动父任务状态重算失败（下次启动重试）: %v", err)
	} else if n > 0 {
		logger.Log.Infof("[task] 启动父任务状态重算完成: %d 行", n)
	}
	// 提交后可靠事件 outbox 启动重放（独立于提交记录/终态销记保留）：投递失败保留待发项；
	// 接收端 journal.AppendOnce 同事务唯一键去重（崩溃在投递成功后删除待发行前只产生一次效果）
	if outbox := app.DownloadCommitService.PublishOutbox(context.Background()); outbox.Delivered > 0 || outbox.Failed > 0 {
		logger.Log.Infof("[downloadCommit] 启动待发事件重放：投递 %d 条，失败 %d 条", outbox.Delivered, outbox.Failed)
	}
	// 暂存清理凭据启动重试（独立于提交记录与任务行保留；成功后删除凭据，受保护路径暂缓）
	if cleanup := app.DownloadCommitService.RetryStagingCleanups(context.Background()); cleanup.Scanned > 0 {
		logger.Log.Infof("[downloadCommit] 暂存清理凭据重试：扫描 %d 条，清理 %d 条，失败 %d 条，受保护暂缓 %d 条",
			cleanup.Scanned, cleanup.Cleaned, cleanup.Failed, cleanup.Deferred)
	}
	// store 存储目录注册（须先于 fsmonitor 启动——对账扫描根与 USN 缓存种子在监控启动时取注册
	// 快照）：各业务域的库内持久数据子树在此登记，persistentStore 据白名单代管（落盘校验、指纹、
	// 记录行、抑制登记）。前缀冲突/路径非法属装配错误，fail-fast 阻断启动
	if err := registerStoreDirs(); err != nil {
		logger.Log.Errorf("store 存储目录注册失败: %v", err)
		return err
	}
	cursorRepo := fsmonitor.NewCursorRepository(app.db)
	fsmonitorDeps := fsmonitor.NewPlatformDeps(app.SettingsService.GetWorkDir(), app.SettingsService.GetSettings().FsmonitorSettings.UsnEnabled, cursorRepo)
	fsmonitorDeps.StoreReader = &storeReaderAdapter{svc: app.PersistentStoreService}
	fsmonitorDeps.StoreRepairer = &storeRepairerAdapter{svc: app.PersistentStoreService}
	fsmonitorDeps.BackupReader = &backupReaderAdapter{svc: app.BackupService}
	fsmonitorDeps.BackupRepairer = &backupRepairerAdapter{svc: app.BackupService}
	// backup 域文件复原（「复原」动作统一经备份模块：歧义路径拒绝、禁止覆盖移回、
	// 目标占用返回冲突保留两边文件）
	fsmonitorDeps.BackupFileRestorer = app.BackupService
	// 治理服务在 fsmonitor 之后创建（引用方枚举依赖 plugin），闭包延迟解析——确认流调用发生在运行期，届时已就绪
	fsmonitorDeps.BackupMissingConfirmer = &backupMissingConfirmerAdapter{getSvc: func() *backupGovernance.Service { return app.BackupGovernanceService }}
	fsmonitorDeps.Scanner = fsmonitor.NewScanner(fsmonitorDeps.StoreReader, fsmonitorDeps.BackupReader, func() string { return app.SettingsService.GetWorkDir() })
	app.FsmonitorService = fsmonitor.NewService(
		fsmonitorDeps,
		func() string { return app.SettingsService.GetWorkDir() },
		func() fsmonitor.EventEmitter { return app.taskProgressEmitter },
	)
	// 注入自动修复设置读取器（读取时点惰性闭包：用户运行时改开关/策略即时生效，避免构造期快照）
	app.FsmonitorService.SetAutoRepairReader(func() fsmonitor.AutoRepairConfig {
		f := app.SettingsService.GetSettings().FsmonitorSettings
		return fsmonitor.AutoRepairConfig{Enabled: f.AutoRepairEnabled, Policies: f.AutoRepairPolicies}
	})
	// 把内容指纹计算器注入 persistentStore（落盘完成时同步算指纹落库）
	app.PersistentStoreService.SetFingerprinter(fingerprint.NewHeadComputer())
	// 存量指纹回填（异步，不阻塞启动）
	app.PersistentStoreService.BackfillFingerprints(context.Background())
	app.FsmonitorService.Start()

	// workdirGuard 工作目录外部操作防护（Windows 受控文件夹访问引导 + 可写性探针；其余平台 no-op 依赖 fsmonitor 兜底）
	app.WorkDirGuard = workdirGuard.NewPlatformGuard()

	// workSet 服务
	app.WorkSetService = workSet.NewService(workSetRepo, reWorkWorkSetRepo, reWorkSetWorkSetRepo, &dbTransactorAdapter{db: app.db}, app.WorkService, app.WorkService)
	// 作品集封面「未设置才写」能力回注 work 服务：work 先于 workSet 构造（workSet 依赖 work 的
	// FullWorkReader/WorkReader），故延迟注入；入库链处理插件声明的 coverSiteWorkId 经此通道落库
	app.WorkService.SetWorkSetCoverWriter(app.WorkSetService)

	// search 服务
	searchRepo := search.NewRepository(app.db)
	app.SearchService = search.NewService(
		searchRepo,
		app.WorkSetService, // CoverResolver：封面引用（work_set.cover_work_id）+ MIN(sort_order) 兜底
		app.WorkService,
		app.ResourceService,
		app.PersistentStoreService, // StoreBatchReader
		app.ResourceService,        // ResourceStoreBatchReader
		app.LocalTagService,
		app.SiteTagService,
		app.LocalAuthorService,
		app.SiteAuthorService,
		app.WorkService, // FullWorkAssembler：主页作品分页的完整信息组装（WorkFullDTO 单产源）
	)

	// recycleBin 服务（work/search/persistentStore/resource/workSet 之后创建：WorkRestorer=app.WorkService、
	// 查询链转发 search.Service（作品条目+文件条目+作品集条目+挂载身份）、StoreCleaner/StoreRestorer=
	// app.PersistentStoreService（文件条目清理/复原置换）、ResourceRecomputer=app.ResourceService（
	// 复原置换后重算完整度）、WorkSetRestorer=app.WorkSetService（作品集条目软删/复原/级联）；
	// 文件还原的 workDir 经设置读取器闭包注入；
	// Transactor=dbTransactorAdapter、StoreAssociationCleaner=ResourceStoreRepository（purge 文件条目
	// 事务内先摘 resource_store 关联再物理删行——外键强制下的删除前置义务）；
	// WorkLockChecker=ShareLockRegistry（复原置换/覆盖转移前置作品锁守卫）、ResourceWorkReader=
	// app.ResourceService（守卫反查活行挂载键所属作品））
	app.RecycleBinService = recycleBin.NewService(
		app.WorkService,
		app.BackupService,
		app.SearchService,
		app.SearchService,
		app.PersistentStoreService,
		app.PersistentStoreService,
		app.ResourceService,
		app.SettingsService,
		func() string { return app.SettingsService.GetWorkDir() },
		app.WorkSetService,
		app.SearchService,
		&dbTransactorAdapter{db: app.db},
		resource.NewResourceStoreRepository(app.db),
		app.ShareLockRegistry,
		app.ResourceService,
	)
	// 启动 TTL 自动清理后台 goroutine（启动即清理一次 + 每 24h）
	app.RecycleBinService.StartCleanup()

	// siteBrowser 服务
	app.SiteBrowserService = siteBrowser.NewService(app.SiteBrowserRegistry)

	// pluginTaskUrlListener 服务
	pluginTaskUrlListenerManager := pluginTaskUrlListener.NewManager()
	app.PluginTaskUrlListenerSvc = pluginTaskUrlListener.NewService(pluginTaskUrlListenerManager)

	// plugin 服务
	app.pluginLoader = extension2.NewLoader(app.WorkFetchRegistry, app.SiteBrowserRegistry)
	// URL 监听派生索引的清理回调：插件卸载/崩溃（进程表条目消失）时整插件注销其监听条目
	app.pluginLoader.SetUrlListenerCleaner(func(pluginPublicId string) {
		app.PluginTaskUrlListenerSvc.Unregister(pluginPublicId, "")
	})
	pluginRepo := plugin.NewRepository(app.db)
	app.PluginService = plugin.NewService(pluginRepo, app.BackupService)
	// 数据目录根（插件域各根解析共用；插件运行体/设置脚本均落数据目录侧）
	dataDir, err := util.DataDir()
	if err != nil {
		return fmt.Errorf("解析用户数据目录失败: %w", err)
	}
	// 存储加密钥：密钥文件与 database.db 同目录（{DataDir}/database/secret.key）；
	// 密钥装载层无建目录语义，目录不存在则先建（database.Init 已建时为幂等空操作）
	secretKeyPath := filepath.Join(dataDir, "database", "secret.key")
	if err := os.MkdirAll(filepath.Dir(secretKeyPath), 0o755); err != nil {
		return fmt.Errorf("创建密钥目录失败: %w", err)
	}
	storageCipher, err := secretkey.NewProvider(secretKeyPath)
	if err != nil {
		return fmt.Errorf("构造存储加密钥失败: %w", err)
	}
	app.PluginStorageService = plugin.NewPluginStorageService(plugin.NewStorageRepository(app.db), storageCipher)
	// 存量密文迁移（启动期一次性数据修复，晚于 AutoMigrate、先于插件进程拉起——
	// 插件加载在 LoadPlugins 显式调用，晚于本装配序列）：legacy 固定钥密文重写为 v2、
	// 双败行隔离改名；单行失败已在迁移内部 Warn 跳过，整体失败仅记日志不阻断启动
	if migrated, quarantined, mErr := app.PluginStorageService.MigrateLegacyCiphertexts(context.Background()); mErr != nil {
		logger.Log.Warnw("存量密文迁移失败（不影响启动）", "error", mErr)
	} else if migrated > 0 || quarantined > 0 {
		logger.Log.Infow("存量密文迁移完成", "migrated", migrated, "quarantined", quarantined)
	}
	// 参与度真相层（设置→条目参与度覆盖表）：全量设置读取面由插件 KV 存储服务承担
	// （加密项解密随读取完成）；参与者注册见装配尾部（激活相位末位）
	app.ParticipationManager = participation.NewManager(app.PluginStorageService, dataDir)
	// 设置变更通知器：设置落库后向已激活插件进程推送 SettingChanged（尽力而为——
	// 未激活跳过、发送失败/超时静默降级，不影响保存结果）
	app.PluginSettingService = plugin.NewPluginSettingService(pluginRepo, app.PluginStorageService, dataDir, app.ParticipationManager, plugin.NewSettingChangeNotifier(app.pluginLoader))

	// 插件库查询依赖（Tier 1 只读）：各域 repository 直连组装（extension 定义注入接口，
	// 过滤语义落在各域 repository 的 GORM 管线，provider 不自拼 SQL）
	app.pluginLibraryQueryDeps = extension2.LibraryQueryDeps{
		Works:          work.NewRepository(app.db),
		Sites:          site.NewRepository(app.db),
		Resources:      resource.NewRepository(app.db),
		ResourceStores: resource.NewResourceStoreRepository(app.db),
		Stores:         persistentStore.NewRepository(app.db),
		LocalAuthors:   localAuthor.NewRepository(app.db),
		SiteAuthors:    siteAuthor.NewRepository(app.db),
		LocalTags:      localTag.NewRepository(app.db),
		SiteTags:       siteTag.NewRepository(app.db),
		WorkTagRels:    reWorkTag.NewRepository(app.db),
		WorkSets:       workSet.NewRepository(app.db),
		WorkWorkSets:   reWorkWorkSet.NewRepository(app.db),
		WorkSetGraph:   reWorkSetWorkSet.NewRepository(app.db),
		WorkDir:        app.SettingsService,
	}
	// 插件生命周期参与者：凡持有插件运行痕迹的域注册为参与者（注册顺序即激活相位顺序，
	// 停用按注册逆序清理），清单集中于此；进程参与者与任务否决参与者在各自依赖就绪后注册
	app.PluginService.RegisterLifecycleParticipant(&staticResourceParticipant{svc: app.StaticResourceService})
	frontendExtParticipant := &frontendExtensionParticipant{
		registry: app.FrontendExtensionRegistry,
		sources:  make(map[string]frontendExtensionSource),
	}
	app.PluginService.RegisterLifecycleParticipant(frontendExtParticipant)
	// 设置驱动的条目级热生效：point=frontendExtensions 的参与度翻转经条目注册/注销下行
	// 单条事件（订阅先于任何激活发生——装配期接线，激活相位末尾的首评通知即经此回调）
	app.ParticipationManager.SubscribeChanges(frontendExtParticipant.handleParticipationChange)
	// 后端五面的设置驱动热生效：Loader 接线候选/能力查询过滤与 resourceTypes/siteBrowsers
	// 条目级注册联动，URL 监听派生索引接线 workFetch 条目级登记/摘除（订阅先于任何激活
	// 发生——装配期接线，激活相位末尾的首评通知即经这些回调）
	app.pluginLoader.AttachParticipation(app.ParticipationManager)
	app.PluginTaskUrlListenerSvc.AttachParticipation(app.ParticipationManager)
	// 崩溃路径与显式停用共用参与者清理集合：Loader 摘除进程表条目后回调触发统一清理
	app.pluginLoader.SetCrashNotifier(func(pluginPublicId string) {
		app.PluginService.NotifyPluginCrashed(context.Background(), pluginPublicId)
	})
	app.PluginService.SetRuntimeStatusProvider(&runtimeStatusAdapter{loader: app.pluginLoader})
	app.PluginService.SetExtensionListProvider(&extensionListProviderAdapter{
		workFetchRegistry:         app.WorkFetchRegistry,
		siteBrowserRegistry:       app.SiteBrowserRegistry,
		frontendExtensionRegistry: app.FrontendExtensionRegistry,
	})
	// 管理页「声明 × 状态」数据面：GetPluginStatus 序列化时现读参与度真相层
	app.PluginService.SetParticipationStatusProvider(app.ParticipationManager)

	// backupGovernance 备份治理服务（backup/plugin 两个引用方就绪后创建：双向对账 + 监视哨 + 24h 巡检）。
	// ★ 引用方枚举登记处（唯一落点）：新增「业务行内嵌 backup_id 列引用保管清单行」的模块时，必须在此
	// 追加其 BackupReferencer 实现——漏登记=该方备份被治理误判无主清理；登记时须确认该方自带终态清理
	// 路径（消费式复原/物理删联动/手工入口），否则其引用永不释放、备份永不清（监视哨按年龄暴露）
	app.BackupGovernanceService = backupGovernance.NewService(
		app.BackupService, // BackupCatalog（保管清单目录面 + 缺失确认链的在位核验/仅删记录）
		[]backupGovernance.BackupReferencer{
			app.PersistentStoreService, // persistent_store.backup_id（作品软删链，含已删行引用）
			app.PluginService,          // plugin.backup_id（安装包备份，仅服务已安装版本的重装修复；卸载/换版直清，无长寿命引用）
			app.MutationJournal,        // resource_mutation_journal 非终态操作记录的确认备份集（软删/入库在途操作所有权——终态 committed 的引用由业务行承接，done 无在途引用）
		},
		app.SettingsService, // RetentionDaysProvider（无主备份保留期）
	)
	// 缺失确认链事务执行器：引用清列与清单行删除收进单事务（失败整体回滚，条目保留可重新确认）
	app.BackupGovernanceService.SetMissingConfirmTx(&dbTransactorAdapter{db: app.db})
	// 启动治理巡检后台 goroutine（启动即巡检一次 + 每 24h）
	app.BackupGovernanceService.Start()

	// task 仓储已在启动恢复链前构造完成，此处不再重建；taskManager 等后续消费者复用同一实例。
	app.shareTaskRepo = task.NewShareTaskRepository(app.db)
	// share 收件任务领域行存取（ShareService 创建早于 task 仓储，此处回填）
	app.ShareService.SetShareTaskStore(app.shareTaskRepo)

	// 粘性记忆服务已在 initBaseServices 建立（authorInfo 手动拉取面先消费），任务 URL 创建面共用
	stickyMemorySvc := app.StickyMemoryService

	// task 服务（依赖 WorkFetchRegistry 作为 WorkFetchProvider）
	app.TaskService = task.NewService(
		app.taskRepo,
		&dbTransactorAdapter{db: app.db}, // Transactor
		app.WorkFetchRegistry,            // 直接满足 WorkFetchProvider 接口
		app.PluginTaskUrlListenerSvc,
		app.SiteService,
		app.SettingsService.GetWorkDir, // 删除链清理下载暂存目录取 workDir（空串容忍跳过）
		stickyMemorySvc,                // 交互面消歧记忆（冲突免问直路由）
	)
	// 任务删除入口的下载提交保护：存在未收口提交记录（或保护范围不确定）时拒绝删除，
	// 关联文件与暂存保留待恢复
	app.TaskService.SetCommitDeleteProtection(app.DownloadCommitService)

	// taskManager 服务
	var taskManagerPusher taskManager.TaskEventPusher
	if app.taskProgressEmitter != nil {
		taskManagerPusher = taskManager.NewWailsTaskEventPusher(app.taskProgressEmitter)
	} else {
		taskManagerPusher = taskManager.NewNoopEventPusher()
	}
	// 任务终态记账装配：组合推送器两路 fan-out（此处 emitter 常未就绪，SetEventEmitter 就绪后
	// 以同款包装替换，两处注入保证任一阶段都有记账一路）
	taskManagerPusher = app.wrapTaskPusherWithJournal(taskManagerPusher)

	// 创建 ResourceSaver 适配器
	resourceSaverAdapter := &resourceSaverAdapter{svc: app.ResourceService}
	// resource_store 仓储(download 多轨续传使用;initBaseServices 中也有一个用于 ResourceService)
	taskMgrResourceStoreRepo := resource.NewResourceStoreRepository(app.db)

	// 替换链能力（resource 模块提供；download 替换链与 share-receive 收件复用）。
	// store 软删/文件备份/作品活性等能力经接口注入（persistentStore/backup/work/settings 实现）
	app.ReplaceService = resource.NewReplacementService(
		app.ResourceService,        // ReplaceResourceLister(ListByWorkId)
		taskMgrResourceStoreRepo,   // ReplaceResourceStoreLister(ListByResourceIds)
		app.PersistentStoreService, // ReplaceStoreRowReader + ReplaceStoreDeleter
		app.PersistentStoreService, // ReplaceStoreDeleter(软删原语)
		app.BackupService,          // ReplaceBackupRestorer(备份文件还原)
		app.WorkService,            // ReplaceWorkLivenessReader(作品活性守卫)
		app.ResourceService,        // ResourceRecomputer(完整度重算)
		app.SettingsService,        // ReplaceWorkDirProvider(文件还原目标根目录)
		app.ShareLockRegistry,      // ReplaceWorkLockChecker(前置作品锁守卫)
		taskMgrResourceStoreRepo,   // ReplaceAssocRemover(回滚摘除新建行关联)
		app.PersistentStoreService, // ReplaceRowHardDeleter(回滚物理删新建行)
	)
	// 阶段5 交叉入口接线：替换链能力接入共享互斥单例——独立入口自取受害者文件互斥
	// （SetMutationLocks）与上层持锁入口的凭据传递原语（SetLockedDeleter，持锁软删/废弃）
	app.ReplaceService.SetMutationLocks(app.MutationLocks)
	app.ReplaceService.SetLockedDeleter(app.PersistentStoreService)
	// 作品软删除链接入共享互斥（阶段5）：作品复合键+受害者文件键整体互斥、持锁软删原语、
	// 互斥键的库根读取
	app.WorkService.SetMutationLocks(app.MutationLocks)
	app.WorkService.SetStoreLockedDeleter(app.PersistentStoreService)
	app.WorkService.SetWorkDirGetter(app.SettingsService.GetWorkDir)
	// 回收站复原/彻底删除链接入共享互斥（阶段5）：作品复合键解析经 work 服务（app 适配）、
	// 覆盖转移持锁软删、置换持锁软删原语
	app.RecycleBinService.SetMutationProtection(app.MutationLocks,
		recycleBinWorkKeyAdapter{work: app.WorkService},
		app.WorkService,
		app.PersistentStoreService)

	// 查重判定能力先行构建（download 查重与 import ingestor 复用其共享查询仓储）
	dupRepo := duplicate.NewRepository(app.db)
	app.DuplicateService = duplicate.NewService(dupRepo, app.ResourceService)

	// 导入能力先行构建（import handler 与 share-receive 任务执行器共用同一实例）；
	// 外包 journal 入库记账装饰器（ManifestIngestJournalDecorator）：Ingest 成功后按
	// ImportResult.CreatedWorkIDs 建行清单逐作品落账（写账失败仅日志，业务语义不变）——
	// 分享收件（share/task_execution.go:170）与 zip 导入（import/task_execution.go:154）
	// 两路径共用此装饰实例
	ingestRecorder := journal.NewWorkIngestRecorder(app.JournalService)
	app.manifestIngestor = journal.NewManifestIngestJournalDecorator(
		importer.NewIngestor(
			dupRepo,
			importer.NewRepository(app.db),
			&dbTransactorAdapter{db: app.db},
			app.PersistentStoreService,
		),
		ingestRecorder,
		app.WorkService, // WorkTitleReader（建行作品标题批量读取）
	)

	// 插件下载执行面策略（plugin-download 任务的执行面；依赖提供方与任务管理器共享同批服务实例）
	pluginDownloadStrategy := download.NewPluginDownloadStrategy(&download.Deps{
		WorkTasks:         app.workTaskRepo,
		PluginExecFactory: &pluginExecFactoryAdapter{registry: app.WorkFetchRegistry},
		WorkInfoSaver: journal.NewSaveWorkInfoIngestDecorator(
			app.WorkService, // 原保存器（实现 WorkInfoSaver 接口）
			ingestRecorder,  // 外包入库记账装饰：保存成功后按返回作品 ID 落账（写账失败仅日志）
		), // 结构化类型满足 download.WorkInfoSaver 注入面
		// 提交期作品信息：事务内保存 + 业务事务提交后才发异步同步/入库事件
		WorkInfoTx:          journal.NewSaveWorkInfoTxCommitter(app.WorkService),
		WorkLocator:         app.WorkService, // 实现 WorkLocator 接口（续传会话按复合键定位作品）
		ResourceSaver:       resourceSaverAdapter,
		WorkDirProvider:     app.SettingsService,
		DuplicateChecker:    app.DuplicateService,       // 实现 DuplicateChecker 接口（查重判定能力）
		SiteKeyResolver:     app.SiteService,            // 实现 SiteKeyResolver 接口（查重输入键形态统一）
		ResourceReader:      app.ResourceService,        // 实现 ResourceReader 接口
		ReplaceStoreOps:     app.ReplaceService,         // 实现 ReplaceStoreOps 接口（替换链能力）
		ResourceUpdater:     resourceSaverAdapter,       // 替换场景更新 Resource 的 Store 字段
		StoreIngestor:       app.PersistentStoreService, // 实现 StoreIngestor 接口（提交点入库事务：登记→落位→事务内建行+删登记）
		ResourceStoreWriter: taskMgrResourceStoreRepo,   // 实现 ResourceStoreWriter 接口
		ResourceRecomputer:  app.ResourceService,        // 实现 ResourceRecomputer 接口（完整度共享重算）
		Transactor:          &dbTransactorAdapter{db: app.db},
		TaskCoreReader:      app.taskRepo,         // 实现 TaskCoreReader 接口（中断通知组装 TaskResParam）
		StagingPaths:        taskStagingAdapter{}, // task 模块暂存基建适配（双向零 import 缝合）
		// 阶段4 K 提交窗保护：共享互斥窄消费面（与软删链同一单例）与未收口操作记录查询
		// （提交窗重验「待恢复操作」项）
		CommitLocks:           mutationCommitLocks{mu: app.MutationLocks},
		PendingMutationReader: pendingMutationReaderAdapter{journal: app.mutationJournalRepo},
		// 下载提交记录（真实下载提交点 Register/Attach/MarkCommitted 与保护判定）
		DownloadCommits: app.DownloadCommitService,
	})

	// 提交窗互斥协调（阶段4 决策6）：等待互斥不占执行槽位、事件驱动唤醒、先到先得不旁路
	// 插队。锁释放观察者回流协调器——互斥单例的全部释放（软删链/备份收存/提交窗）都成为
	// 提交等待者的可感知事件（观察者回调仅读登记表与非阻塞投递，不重入互斥）
	commitLockCoordinator := taskManager.NewCommitLockCoordinator(mutationLockCore{mu: app.MutationLocks})
	app.MutationLocks.SetReleaseObserver(commitLockCoordinator.OnKeysReleased)

	app.TaskManagerService = taskManager.NewManager(
		app.SettingsService.GetSettings().ImportSettings.MaxParallelImport,
		app.taskRepo,
		taskManagerPusher,
		&taskManager.TaskDeps{
			Pusher:          taskManagerPusher,     // 状态/进度/事件推送
			WorkLockChecker: app.ShareLockRegistry, // 实现 WorkLockChecker 接口(替换确认投递前置作品锁守卫)
			ReplaceStoreOps: app.ReplaceService,    // 实现 ReplaceStoreOps 接口(终态回滚单点复活)
			CommitLocks:     commitLockCoordinator, // 提交窗互斥协调（阶段4 决策6，共享互斥单例）
			// InterruptContract 实现 InterruptContractSource(清单声明面 interruptOnlyAfterExecution
			// 契约查询——从未实际执行任务的中断通知跳过判定按(插件,条目)寻址已加载清单)
			InterruptContract: app.pluginLoader,
			// PluginIdentity 实现 PluginIdentitySource(树装载一次分块窄投影插件任务身份，
			// 供通知跳过判定寻址；暂停路径不逐任务查库)
			PluginIdentity: app.workTaskRepo,
			// DownloadCommits 下载提交记录保护判定与叶终态同事务销记（阶段2 数据层）
			DownloadCommits: app.DownloadCommitService,
		},
		// 任务类型执行面策略表：plugin-download=插件下载（download 模块）、share-receive=分享
		// 收件拉取（回灌导入，ManifestIngestor 与 import handler 共用同一实例）、export=导出
		// （读 export_task 领域行打包 zip）、import=zip 导入（读 import_task 领域行，zip 条目
		// 流文件源 + 任务作用域暂存层回灌，前置编排共用 importer.ReplacePlanner）。分享方发布
		// 不经任务模块（发布直跑 + share_record 生命周期，见 backend/share/service.go）
		map[string]taskManager.ExecutionStrategy{
			entity2.TaskTypePluginDownload: pluginDownloadStrategy,
			share.TaskTypeReceive: share.NewReceiveExecution(app.ShareService, app.shareTaskRepo, app.manifestIngestor,
				app.DuplicateService, app.ReplaceService, app.MutationLocks, app.ResourceService),
			export.TaskTypeExport: export.NewExportExecution(app.ExportService, export.NewPacker(), app.SettingsService),
			importer.TaskTypeImport: importer.NewImportExecution(app.SettingsService.GetWorkDir,
				importer.NewImportTaskRepository(app.db), app.manifestIngestor,
				app.DuplicateService, app.ReplaceService, app.MutationLocks, app.ResourceService),
		},
		app.workTaskRepo, // WorkTaskProjector（活跃插件计数窄投影）
		taskStagingCleaner{workDirGetter: app.SettingsService.GetWorkDir, commitProtection: app.DownloadCommitService}, // StagingCleaner（work 删除链清下载暂存）
	)

	// 关窗等待插件生命周期操作完成：登记为退出阻断项，排在任务优雅关闭之后（任务模块在
	// NewManager 内自注册为首个阻断项）。按项预算 20 秒（停进程最长 5 秒 + 解压安装与激活；
	// 激活无超时、只能给上限）——任务暂停用满自己的预算时不挤占这份等待；本项等待在
	// shutdownPlugins 停全部插件进程之前完成，进行中的操作不被截断
	app.TaskManagerService.ShutdownGate().RegisterWithBudget("plugin.lifecycleOps", 20*time.Second, app.PluginService.WaitOperationsIdle)

	// 进程参与者注册在静态资源/前端扩展之后（停用逆序即先停进程再清痕迹）、任务否决参与者之前；
	// 其激活相位依赖的 TaskService 等服务此时已就绪，mainHWND 窗口就绪后才写入、经 *App 惰性读取
	app.PluginService.RegisterLifecycleParticipant(&pluginProcessParticipant{app: app})
	// taskManager 在 Manager 创建后注册为参与者（拦截该插件运行中任务的停用/换版操作）
	app.PluginService.RegisterLifecycleParticipant(&taskManagerParticipant{mgr: app.TaskManagerService})
	// 参与度真相层末位注册：激活相位序列的最后一步——基线注册完毕且晚于进程 Activate RPC
	// 的 KV 自迁移后首次求值，激活完成时覆盖表已就位；停用逆序最先清空覆盖表
	app.PluginService.RegisterLifecycleParticipant(&participationParticipant{mgr: app.ParticipationManager})

	// merge 合并服务（音视频合并编排；ffmpeg 缺失时 merger=nil，合并调用返回 ErrMergeUnavailable）
	mergeResourceStoreRepo := resource.NewResourceStoreRepository(app.db)
	mergeResourceRepo := resource.NewRepository(app.db)
	var mergeMerger resource.Merger
	if m, ferr := merge.NewFFmpegMuxer(); ferr == nil {
		mergeMerger = m
	} else {
		logger.Log.Warnf("ffmpeg 未安装，音视频合并功能不可用: %v", ferr)
	}
	app.MergeService = resource.NewMergeService(
		mergeResourceStoreRepo,
		mergeResourceRepo,
		app.WorkService, // MergeWorkReader（合并产物目录名派生：resource → work 反查站点复合键）
		app.SiteService, // MergeSiteReader（siteId → site_key 反查）
		mergeMerger,
		app.PersistentStoreService, // StoreOps（store 行查询/软删与绝对路径）
		app.PersistentStoreService, // StoreIngestor（提交点入库事务：登记→落位→事务内建行+删登记；合并产物撤回处置恒丢弃）
		app.SettingsService,
		app.SettingsService, // MergeWorkDirProvider（合并产物暂存作用域与最终落位的根目录）
		&dbTransactorAdapter{db: app.db},
		app.ResourceService, // ResourceRecomputer（资源完整度重算，按活行 store 角色计数）
		resource.NewWailsMergeEmitter(func() resource.EventEmitter { return app.taskProgressEmitter }),
		app.ShareLockRegistry, // MergeWorkLockChecker（overwrite 原轨道置换前置作品锁守卫）
	)
	// 合并 overwrite 链接入共享互斥（阶段5）：产物落位/建行挂载/原轨软删同窗互斥
	app.MergeService.SetMutationProtection(app.MutationLocks, app.PersistentStoreService)
	// 作者资料入库接入共享互斥（阶段5）：头像提交窗/换删与头像清理以头像文件键互斥
	// （头像路径域 store/avatar/* 与作品路径域 store/work/* 不相交——互斥承载头像域内
	// 并发变更串行，跨入口作品路径竞争不涉及头像）
	app.AuthorInfoService.SetMutationLocks(app.MutationLocks)

	// 将 TaskManager 注入到 TaskService 作为内存状态提供者
	app.TaskService.SetMemoryProvider(app.TaskManagerService)
	// 将 TaskManager（持执行面策略表）注入 TaskService 作为已知任务类型提供者（创建路径成员校验）
	app.TaskService.SetTaskTypeRegistry(app.TaskManagerService)
	// 将 TaskManager 注入 TaskService 作为运行态任务停止器（任务删除链「先停后删」编排）
	app.TaskService.SetRunningStopper(app.TaskManagerService)
	// 将 TaskManager 的任务订阅中心接入 TaskService：任务行增删或筛选相关字段变化时
	// 声明对应任务页范围失效（订阅中心未装配时适配器为空操作）
	app.TaskService.SetPageSubscriptionInvalidator(&taskPageSubscriptionInvalidator{mgr: app.TaskManagerService})

	// 将 TaskManager 注入到 work 作为运行中任务停止器（打破 work ↔ TaskManager 循环依赖）
	app.WorkService.SetRunningTaskStopper(app.TaskManagerService)

	// 注入原站序获取能力（plugin 提供，work 作品入库后异步拉取写 site_sort_order；registry 已就绪）
	app.WorkService.SetWorkSetOrderFetcher(extension2.NewWorkSetOrderFetcher(app.WorkFetchRegistry, app.pluginLoader))
	// 注入作品集父集关系获取能力（plugin 提供，work 作品入库后异步拉取建立层级 + 写 site_sort_order）
	app.WorkService.SetWorkSetRelationFetcher(extension2.NewWorkSetRelationFetcher(app.WorkFetchRegistry, app.pluginLoader))
	// 注入站点作者信息拉取能力（plugin 能力桥提供，候选广播路由内嵌于实现侧）+ work 入库后自动触发面接线
	app.AuthorInfoService.SetSiteAuthorFetcher(extension2.NewSiteAuthorFetcher(app.pluginLoader, app.pluginLoader, app.pluginLoader))
	app.WorkService.SetSiteAuthorRefreshScheduler(app.AuthorInfoService)

	// 深链协议自注册（便携分发：HKCU 幂等自写；安装版 HKLM 由 NSIS 管理；失败仅记日志不阻断）
	if err := share.EnsureShareProtocolRegistered(); err != nil {
		logger.Log.Warnf("[share] 深链协议自注册失败: %v", err)
	}

	// 暂存域启动治理（先于任何能创建作用域的服务执行——任务派发均需用户操作，此时尚无作用域
	// 可被误回收）：① 旧版暂存根（task-staging/ 与 share-receive/）一次性整体作废回收；② 新暂存
	// 总根（staging/）按根注册表统一清扫——任务属主根（download/share-receive/import）按任务
	// 行存在性判活（ID 集合一次装载；import 根下旧铸造键作用域非数字键判死自动回收——存量
	// 兼容），merge 启动清空，export 按描述账本回收
	if workDir := app.SettingsService.GetWorkDir(); workDir != "" {
		sweepCtx := context.Background()
		if err := staging.RetireLegacyRoots(sweepCtx, workDir); err != nil {
			logger.Log.Warnf("[staging] 旧版暂存根回收失败: %v", err)
		}
		ownerAlive, aliveErr := task.NewStagingOwnerAlive(sweepCtx, app.taskRepo)
		if aliveErr != nil {
			// 谓词装载失败不阻断清扫：任务属主根下作用域宁留勿毁（staging 包内置语义），下次启动重试
			logger.Log.Warnf("[staging] 装载任务归属判活集合失败: %v", aliveErr)
		}
		// 保护优先：未收口下载提交记录关联的叶任务（含任务行已删除者）暂存作用域必须保留；
		// 保护范围无法确定时整轮按全部存活处理（暂停清扫）。谓词装载失败时保持 nil=全保留
		effectiveAlive := ownerAlive
		if aliveErr == nil {
			baseAlive := ownerAlive
			effectiveAlive = func(scopeKey string) bool {
				if app.DownloadCommitService.GloballyBlocked() {
					return true
				}
				if id, perr := strconv.ParseInt(scopeKey, 10, 64); perr == nil && app.DownloadCommitService.TaskProtected(id) {
					return true
				}
				return baseAlive(scopeKey)
			}
		}
		if err := staging.SweepAtStartup(sweepCtx, workDir, effectiveAlive); err != nil {
			logger.Log.Warnf("[staging] 暂存启动清扫失败: %v", err)
		}
	}

	// 未完成创建树启动接管：上次运行中断的创建中树与清理未竟的待清理树登记为待清理后
	// 交后台分批清理（实际删除异步推进）。须先于任何新建任务流与执行入口开放（handlers
	// 在 NewApp 返回后才可达），调用前提的同库独占权在 NewApp 步骤 1.5 已取得。失败不阻断
	// 启动——未完成树保持创建状态拦截执行，下次启动重新接管
	if err := app.TaskService.TakeoverAbandonedCreationTrees(context.Background()); err != nil {
		logger.Log.Warnf("未完成创建树启动接管失败（保持执行拦截，下次启动重试）: %v", err)
	}

	return nil
}

// workSetWriterAdapter WorkSetWriter 接口适配器（打破 work ↔ workSet 循环依赖）
type workSetWriterAdapter struct {
	repo *workSet.WorkSetRepository
}

// recycleBinWorkKeyAdapter work.Service 的作品复合锁键解析适配（recycleBin 阶段5 互斥键圈定）
type recycleBinWorkKeyAdapter struct {
	work *work.Service
}

func (a recycleBinWorkKeyAdapter) WorkLockKeyForWork(ctx context.Context, workId int64) (string, error) {
	return a.work.WorkLockKeyOf(ctx, workId)
}

// builtinTaskControlAdapter 将任务创建与启动能力适配为 share.BuiltinTaskControl /
// importer.TaskControl（share-receive 收件拉取与 import 建树用）。taskService/taskManager
// 在 task/taskManager 之前创建的服务中经闭包运行期取用（调用时均已就绪）。
type builtinTaskControlAdapter struct {
	getTaskSvc func() *task.Service
	getMgr     func() *taskManager.Manager
}

func (a *builtinTaskControlAdapter) CreateBuiltinTask(ctx context.Context, taskType string, taskName string) (int64, error) {
	t, err := a.getTaskSvc().CreateBuiltinTask(ctx, taskType, taskName)
	if err != nil {
		return 0, err
	}
	return t.GetID(), nil
}

func (a *builtinTaskControlAdapter) StartTasks(ctx context.Context, taskIds []int64) error {
	return a.getMgr().StartTaskTrees(ctx, taskIds)
}

// CreateBuiltinTaskTree 委托 task.Service 原子建树（父容器 + N 子任务，事务内父 ID 回填子 pid）
func (a *builtinTaskControlAdapter) CreateBuiltinTaskTree(ctx context.Context, taskType string, parentName string, children []task.BuiltinTaskChild) (*entity2.Task, error) {
	return a.getTaskSvc().CreateBuiltinTaskTree(ctx, taskType, parentName, children)
}

// CreateBuiltinTaskParent 委托 task.Service 建父容器（收件建树先建父拿 parentID，再落盘共享清单后补子）
func (a *builtinTaskControlAdapter) CreateBuiltinTaskParent(ctx context.Context, taskType string, parentName string) (*entity2.Task, error) {
	return a.getTaskSvc().CreateBuiltinTaskParent(ctx, taskType, parentName)
}

// CreateBuiltinTaskChildren 委托 task.Service 在既有父任务下补建子任务，返回创建的子任务
// （share 据此逐子任务写 share_task 领域行）
func (a *builtinTaskControlAdapter) CreateBuiltinTaskChildren(ctx context.Context, taskType string, parentID int64, children []task.BuiltinTaskChild) ([]*entity2.Task, error) {
	return a.getTaskSvc().CreateBuiltinTaskChildren(ctx, taskType, parentID, children)
}

// DeleteTask 委托 task.Service 批量删除任务（含子任务；建树失败回滚用）
func (a *builtinTaskControlAdapter) DeleteTask(ctx context.Context, ids []int64) error {
	return a.getTaskSvc().DeleteTask(ctx, ids)
}

// exportTaskControlAdapter 导出任务控制适配器（task.Service + taskManager 组合实现
// export.TaskControl；二者创建晚于 ExportService，经闭包运行期取用）
type exportTaskControlAdapter struct {
	getTaskSvc func() *task.Service
	getMgr     func() *taskManager.Manager
}

func (a *exportTaskControlAdapter) CreateBuiltinTask(ctx context.Context, taskType string, taskName string) (int64, error) {
	t, err := a.getTaskSvc().CreateBuiltinTask(ctx, taskType, taskName)
	if err != nil {
		return 0, err
	}
	return t.GetID(), nil
}

func (a *exportTaskControlAdapter) StartTasks(ctx context.Context, taskIds []int64) error {
	return a.getMgr().StartTaskTrees(ctx, taskIds)
}

// DeleteTask 委托 task.Service 批量删除任务（含子任务；建任务失败回滚用）
func (a *exportTaskControlAdapter) DeleteTask(ctx context.Context, ids []int64) error {
	return a.getTaskSvc().DeleteTask(ctx, ids)
}

// dbTransactorAdapter 数据库事务执行器适配器
type dbTransactorAdapter struct {
	db *gorm.DB
}

func (a *dbTransactorAdapter) ExecInTransaction(ctx context.Context, fn func(ctx context.Context) error) error {
	return database.WithTransactionContext(ctx, a.db, func(tx *gorm.DB) error {
		txCtx := context.WithValue(ctx, database.TxKey, tx)
		return fn(txCtx)
	})
}

// mutationLockCore 适配共享资源互斥单例至 taskManager.CommitLockCore（阶段4 提交窗协调；
// 释放事件由下方装配把互斥释放观察者接到协调器 OnKeysReleased 回流，不在凭据内通知）
type mutationLockCore struct {
	mu *resourceMutation.Mutex
}

func (a mutationLockCore) TryLock(keys []string) (taskManager.CommitLockCoreGuard, bool) {
	g, ok := a.mu.TryAcquire(keys...)
	if !ok {
		return nil, false
	}
	return g, true
}

// mutationCommitLocks 适配共享资源互斥单例至 download.CommitLocks（下载提交窗直接消费面：
// 快路径/阻塞获取同一互斥；阻塞获取供提交序列内的文件锁阶段与无协调器句柄的回退）
type mutationCommitLocks struct {
	mu *resourceMutation.Mutex
}

func (a mutationCommitLocks) TryAcquire(keys ...string) (download.CommitLockGuard, bool) {
	g, ok := a.mu.TryAcquire(keys...)
	if !ok {
		return nil, false
	}
	return g, true
}

func (a mutationCommitLocks) Acquire(ctx context.Context, keys ...string) (download.CommitLockGuard, error) {
	g, err := a.mu.Acquire(ctx, keys...)
	if err != nil {
		return nil, err
	}
	return g, nil
}

// pendingMutationReaderAdapter 适配操作恢复记录服务至 download.PendingMutationReader
// （提交窗重验「待恢复操作」项：未收口记录声明的受害者路径与本次目标路径命中即暂缓）
type pendingMutationReaderAdapter struct {
	journal *resourceMutation.JournalRepository
}

func (a pendingMutationReaderAdapter) HasPendingMutationForPaths(ctx context.Context, relPaths []string) (bool, error) {
	rows, err := a.journal.ListPending(ctx)
	if err != nil {
		return false, err
	}
	if len(relPaths) == 0 || len(rows) == 0 {
		return false, nil
	}
	target := make(map[string]struct{}, len(relPaths))
	for _, p := range relPaths {
		target[p] = struct{}{}
	}
	for _, row := range rows {
		var victims []string
		if err := json.Unmarshal([]byte(row.VictimFilePaths), &victims); err != nil {
			// 损坏行按空集处理（同 journal 侧解析纪律：保全待决归启动恢复，不在提交窗消费面断言）
			continue
		}
		for _, victim := range victims {
			if _, hit := target[victim]; hit {
				return true, nil
			}
		}
	}
	return false, nil
}

// storeReaderAdapter 将 persistentStore.Service 适配为 fsmonitor.StoreReader，
// domain.PersistentStore → fsmonitor.StoreRecord 转换，避免 fsmonitor 依赖 domain 实体
type storeReaderAdapter struct {
	svc *persistentStore.Service
}

func (a *storeReaderAdapter) ListByFingerprint(ctx context.Context, fingerprint string, excludePath string) ([]fsmonitor.StoreRecord, error) {
	records, err := a.svc.ListByFingerprint(ctx, fingerprint, excludePath)
	if err != nil {
		return nil, err
	}
	result := make([]fsmonitor.StoreRecord, 0, len(records))
	for _, r := range records {
		result = append(result, *toStoreRecord(r))
	}
	return result, nil
}

func (a *storeReaderAdapter) GetByFilePathComplete(ctx context.Context, filePath string) (*fsmonitor.StoreRecord, error) {
	r, err := a.svc.GetByFilePathComplete(ctx, filePath)
	if err != nil || r == nil {
		return nil, err
	}
	return toStoreRecord(r), nil
}

func (a *storeReaderAdapter) ListValidComplete(ctx context.Context) ([]fsmonitor.StoreRecord, error) {
	records, err := a.svc.ListValidComplete(ctx)
	if err != nil {
		return nil, err
	}
	result := make([]fsmonitor.StoreRecord, 0, len(records))
	for _, r := range records {
		result = append(result, *toStoreRecord(r))
	}
	return result, nil
}

// storeRepairerAdapter 将 persistentStore.Service 适配为 fsmonitor.StoreRepairer
type storeRepairerAdapter struct {
	svc *persistentStore.Service
}

func (a *storeRepairerAdapter) UpdateFilePath(ctx context.Context, id int64, newFilePath string) error {
	return a.svc.UpdateFilePath(ctx, id, newFilePath)
}

func (a *storeRepairerAdapter) MarkInvalid(ctx context.Context, id int64) error {
	return a.svc.MarkInvalid(ctx, id)
}

func (a *storeRepairerAdapter) RenameDirectoryPrefix(ctx context.Context, oldPrefix string, newPrefix string) (int64, error) {
	return a.svc.RenameDirectoryPrefix(ctx, oldPrefix, newPrefix)
}

// toStoreRecord domain.PersistentStore → fsmonitor.StoreRecord
func toStoreRecord(r *entity2.PersistentStore) *fsmonitor.StoreRecord {
	rec := &fsmonitor.StoreRecord{ID: r.GetID()}
	if r.FilePath.Valid {
		rec.FilePath = r.FilePath.String
	}
	if r.ContentFingerprint.Valid {
		rec.ContentFingerprint = r.ContentFingerprint.String
	}
	return rec
}

// backupReaderAdapter 将 backup.Service 适配为 fsmonitor.BackupReader，
// entity.Backup → fsmonitor.BackupRecord 转换，避免 fsmonitor 依赖 domain 实体
type backupReaderAdapter struct {
	svc *backup.Service
}

func (a *backupReaderAdapter) GetByFilePath(ctx context.Context, filePath string) (*fsmonitor.BackupRecord, error) {
	r, err := a.svc.GetByFilePath(ctx, filePath)
	if err != nil || r == nil {
		return nil, err
	}
	return toBackupRecord(r), nil
}

func (a *backupReaderAdapter) ListByPathPrefix(ctx context.Context, prefix string) ([]fsmonitor.BackupRecord, error) {
	rows, err := a.svc.ListByPathPrefix(ctx, prefix)
	if err != nil {
		return nil, err
	}
	result := make([]fsmonitor.BackupRecord, 0, len(rows))
	for _, r := range rows {
		result = append(result, *toBackupRecord(r))
	}
	return result, nil
}

func (a *backupReaderAdapter) ListAllInWorkDir(ctx context.Context) ([]fsmonitor.BackupRecord, error) {
	rows, err := a.svc.ListAllInWorkDir(ctx)
	if err != nil {
		return nil, err
	}
	result := make([]fsmonitor.BackupRecord, 0, len(rows))
	for _, r := range rows {
		result = append(result, *toBackupRecord(r))
	}
	return result, nil
}

// backupRepairerAdapter 将 backup.Service 适配为 fsmonitor.BackupRepairer（移动同步：改清单行保管路径）
type backupRepairerAdapter struct {
	svc *backup.Service
}

func (a *backupRepairerAdapter) UpdateFilePath(ctx context.Context, id int64, newFilePath string) error {
	return a.svc.UpdateFilePath(ctx, id, newFilePath)
}

// backupMissingConfirmerAdapter 延迟解析 backupGovernance.Service 的缺失确认适配器。
// 装配时治理服务尚未创建（fsmonitor 段在前、治理段依赖 plugin 在后），经闭包运行期取用。
// 确认链只影响数据库：文件在位由治理侧核验跳过误报，真实缺失单事务内清引用+删清单行
type backupMissingConfirmerAdapter struct {
	getSvc func() *backupGovernance.Service
}

func (a *backupMissingConfirmerAdapter) ConfirmMissingBackup(ctx context.Context, backupId int64) error {
	return a.getSvc().ConfirmMissingBackup(ctx, backupId)
}

// toBackupRecord entity.Backup → fsmonitor.BackupRecord
func toBackupRecord(r *entity2.Backup) *fsmonitor.BackupRecord {
	rec := &fsmonitor.BackupRecord{ID: r.GetID()}
	if r.FilePath.Valid {
		rec.FilePath = r.FilePath.String
	}
	return rec
}

func (a *workSetWriterAdapter) SaveOrUpdateByCompositeKey(ctx context.Context, ws *entity2.WorkSet) (int64, error) {
	existing, err := a.repo.GetBySiteAndSiteWorkSetID(ctx, ws.SiteID.Int64, ws.SiteWorkSetID.String)
	if err == nil && existing != nil {
		ws.ID = existing.ID
		if err := a.repo.Updates(ctx, ws); err != nil {
			return 0, err
		}
		return existing.ID, nil
	}
	if err := a.repo.Create(ctx, ws); err != nil {
		return 0, err
	}
	return ws.ID, nil
}

func (a *workSetWriterAdapter) GetBySiteAndSiteWorkSetID(ctx context.Context, siteId int64, siteWorkSetId string) (*entity2.WorkSet, error) {
	return a.repo.GetBySiteAndSiteWorkSetID(ctx, siteId, siteWorkSetId)
}

func (a *workSetWriterAdapter) BatchUpsert(ctx context.Context, workSets []*entity2.WorkSet) error {
	return a.repo.BatchUpsert(ctx, workSets)
}

func (a *workSetWriterAdapter) UpsertPartial(ctx context.Context, ws *entity2.WorkSet, columns []string) error {
	return a.repo.UpsertPartial(ctx, ws, columns)
}

func (a *workSetWriterAdapter) ListBySiteAndSiteWorkSetIDs(ctx context.Context, siteId int64, siteWorkSetIds []string) ([]*entity2.WorkSet, error) {
	return a.repo.ListBySiteAndSiteWorkSetIDs(ctx, siteId, siteWorkSetIds)
}

// ResourceSaverAdapter ResourceSaver 接口适配器
type resourceSaverAdapter struct {
	svc *resource.Service
}

func (a *resourceSaverAdapter) Save(ctx context.Context, resource *entity2.Resource) (int64, error) {
	if err := a.svc.Save(ctx, resource); err != nil {
		return 0, err
	}
	return resource.GetID(), nil
}

func (a *resourceSaverAdapter) Updates(ctx context.Context, resource *entity2.Resource) error {
	return a.svc.Updates(ctx, resource)
}

// initHandlers 初始化 Handlers（用于 Bind[] 参数暴露给前端）
func (app *App) initHandlers() {
	app.LocalTagHandler = localTag.NewHandler(app.LocalTagService)
	app.LocalAuthorHandler = localAuthor.NewHandler(app.LocalAuthorService)
	app.SiteTagHandler = siteTag.NewHandler(app.SiteTagService)
	app.SiteAuthorHandler = siteAuthor.NewHandler(app.SiteAuthorService)
	app.SiteHandler = site.NewHandler(app.SiteService)
	app.ResourceHandler = resource.NewHandler(app.ResourceService, app.MergeService)
	app.WorkHandler = work.NewHandler(app.WorkService)
	app.WorkSetHandler = workSet.NewHandler(app.WorkSetService)
	app.SearchHandler = search.NewHandler(app.SearchService)
	// 外部接口控制方法的运行时联动注入（生命周期管理器在基础服务阶段创建；装配失败时
	// 传 nil 接口——控制方法降级为纯持久化，不因 nil 具体指针触发接口非空陷阱）
	var externalApiRuntime settings.ExternalApiRuntime
	if app.ExternalApiLifecycle != nil {
		externalApiRuntime = app.ExternalApiLifecycle
	}
	app.SettingsHandler = settings.NewHandler(app.SettingsService, externalApiRuntime)
	app.AppLauncherHandler = appLauncher.NewHandler(app.AppLauncherService)
	app.StorageLocationHandler = storageLocation.NewHandler(app.StorageLocationService)
	app.FileSysUtilHandler = fileSysUtil.NewHandler(app.FileSysUtilService)
	app.FrontendLogHandler = frontendLog.NewHandler(app.FrontendLogService)
	app.PluginHandler = plugin.NewHandler(app.PluginService)
	app.PluginSettingHandler = plugin.NewSettingHandler(app.PluginSettingService)
	// 粘性记忆管理面：列表展示的候选显示名从插件加载器的清单条目声明解析（插件未加载回落原始 id）
	app.StickyMemoryHandler = stickymemory.NewHandler(app.StickyMemoryService, app.pluginLoader)
	// 插件偏好管理面（记忆管理页分区 + 插件设置区只读列表；删除仅经此面）
	app.PluginPreferenceHandler = pluginpreference.NewHandler(app.PluginPreferenceManagementService)
	app.TaskHandler = task.NewHandler(app.TaskService)
	// 板块重执行选择写行（download 提供；重下载 handler 两步编排的第一步——父任务请求展开到全部子成员）
	app.TaskManagerHandler = taskManager.NewHandler(app.TaskManagerService,
		download.NewSectionRecorder(app.workTaskRepo, app.taskRepo))
	app.FrontendExtensionHandler = extension2.NewFrontendExtensionHandler(app.FrontendExtensionRegistry)
	app.SiteBrowserHandler = siteBrowser.NewHandler(app.SiteBrowserService)
	app.ReWorkAuthorHandler = reWorkAuthor.NewHandler(app.ReWorkAuthorService)
	app.ReWorkTagHandler = reWorkTag.NewHandler(app.ReWorkTagService)
	app.TagNamespaceHandler = tagNamespace.NewHandler(app.TagNamespaceService)
	app.AuthorRoleHandler = authorRole.NewHandler(app.AuthorRoleService)
	app.PluginTaskUrlListenerHandler = pluginTaskUrlListener.NewHandler(app.PluginTaskUrlListenerSvc)
	app.RecycleBinHandler = recycleBin.NewHandler(app.RecycleBinService, app.ShareLockRegistry)
	app.ExportHandler = export.NewHandler(app.ExportService)
	app.ShareHandler = share.NewHandler(app.ShareService)
	// import：导出产物回灌导入 handler——StartImport 建树入口（父容器「导入（N 项）」+ 每作品
	// 一子任务 + import_task 领域行 + manifest 原字节落盘 staging/import/{父任务ID}/）。任务
	// 创建/启动能力经适配器组合（task.Service 与 taskManager 均晚于此创建，闭包运行期取用，
	// share 收件装配同款）；回灌 Ingest 归执行面策略（与 share-receive 执行器共用
	// app.manifestIngestor 同一实例，不经 Handler）
	app.ImportHandler = importer.NewHandler(
		app.SettingsService.GetWorkDir,
		&builtinTaskControlAdapter{
			getTaskSvc: func() *task.Service { return app.TaskService },
			getMgr:     func() *taskManager.Manager { return app.TaskManagerService },
		},
		importer.NewImportTaskRepository(app.db),
	)
	app.FsmonitorHandler = fsmonitor.NewHandler(app.FsmonitorService)
	app.BackupGovernanceHandler = backupGovernance.NewHandler(app.BackupGovernanceService)
	// 备份保管路径核对只读查询 Handler（旧库升级核对命令；转发 App.ListBackupPathDuplicates）
	app.BackupAuditHandler = &BackupAuditHandler{app: app}
	app.WorkDirGuardHandler = workdirGuard.NewHandler(app.WorkDirGuard)
	app.AuthorInfoHandler = authorInfo.NewHandler(app.AuthorInfoService)
	// 主窗口句柄实时获取（构造时窗口尚未创建，运行时通过 mainWindow 实时读取原生句柄）
	app.WindowHandler = window.NewHandler(window.NewService(func() uintptr {
		if app.mainWindow == nil {
			return 0
		}
		if handle := app.mainWindow.NativeWindow(); handle != nil {
			return uintptr(handle)
		}
		return 0
	}))
	// 外部接口操作注册：注册表由监听器持有，各操作的目标方法面即上面构造的 handler，故须
	// 在全部 handler 就位后注册——任一依赖缺失注册函数即整体报错（缺实现的操作标识会误导外部
	// 调用方）。注册后能力清单与统一操作端点自监听可达起即可用
	if app.ExternalApiServer != nil {
		if regErr := externalapi.RegisterQueryOperations(app.ExternalApiServer.Registry(), externalapi.QueryDeps{
			Search:          app.SearchHandler,
			Work:            app.WorkHandler,
			Task:            app.TaskHandler,
			TaskManager:     app.TaskManagerHandler,
			Plugin:          app.PluginHandler,
			StorageLocation: app.StorageLocationHandler,
			Resource:        app.ResourceHandler,
			Journal:         app.JournalService,
		}); regErr != nil {
			logger.Log.Warnf("外部接口只读操作注册失败: %v", regErr)
		}
		// 任务创建与控制操作（写面）：URL 建任务、任务树启停/重试/强停、覆盖确认——确认
		// 与消歧复用任务模块既有状态机，此处只是第二入口
		if regErr := externalapi.RegisterTaskOperations(app.ExternalApiServer.Registry(), externalapi.TaskDeps{
			Task:        app.TaskHandler,
			TaskManager: app.TaskManagerHandler,
		}); regErr != nil {
			logger.Log.Warnf("外部接口任务操作注册失败: %v", regErr)
		}
	}
	// 外部接口读取面 handler（设置页外部操作记录只读列表；记录服务未装配时列表方法回失败）
	app.ExternalApiOpRecordHandler = externalapi.NewHandler(app.ExternalApiOpRecordService)
}

// onDomReady 窗口 DOM 准备就绪时的回调（内部使用，不暴露给前端）
func (app *App) onDomReady() {
	logger.Log.Info("[———————————————— Library Squirrel  已启动🛰️ ————————————————]")
	// 分享自动复原（应用启动稳定后）：active 分享记录逐条 bind 重绑复活，链接不变。
	// 事件通道此时已就绪，复原会话的 state 事件可直达前端
	go app.ShareService.RestoreAll(context.Background())
}

// extensionListProviderAdapter 聚合三个 Registry 的扩展点查询能力
type extensionListProviderAdapter struct {
	workFetchRegistry         *extension2.WorkFetchRegistry
	siteBrowserRegistry       *extension2.SiteBrowserRegistry
	frontendExtensionRegistry *extension2.FrontendExtensionRegistry
}

func (a *extensionListProviderAdapter) GetWorkFetchersByPlugin(pluginPublicId string) []plugin.ExtensionMeta {
	exts, _ := a.workFetchRegistry.GetByPlugin(pluginPublicId)
	result := make([]plugin.ExtensionMeta, 0, len(exts))
	for _, ext := range exts {
		result = append(result, plugin.ExtensionMeta{ID: ext.Metadata.ID, Name: ext.Metadata.Name, Description: ext.Metadata.Description})
	}
	return result
}

func (a *extensionListProviderAdapter) GetSiteBrowsersByPlugin(pluginPublicId string) []plugin.ExtensionMeta {
	exts, _ := a.siteBrowserRegistry.GetByPlugin(pluginPublicId)
	result := make([]plugin.ExtensionMeta, 0, len(exts))
	for _, ext := range exts {
		result = append(result, plugin.ExtensionMeta{ID: ext.Metadata.ID, Name: ext.Metadata.Name, Description: ext.Metadata.Description})
	}
	return result
}

func (a *extensionListProviderAdapter) GetFrontendExtensionsByPlugin(pluginPublicId string) []plugin.FrontendExtensionMeta {
	exts, _ := a.frontendExtensionRegistry.GetByPlugin(pluginPublicId)
	result := make([]plugin.FrontendExtensionMeta, 0, len(exts))
	for _, ext := range exts {
		cfg := ext.Instance
		result = append(result, plugin.FrontendExtensionMeta{ID: cfg.Metadata.ID, Name: cfg.Metadata.Name, Kind: string(cfg.Kind)})
	}
	return result
}

// manifestCacheKey 插件静态资产缓存键：构建身份 buildId 优先（同源码状态永远同值、
// 源码变化必变，令资产 URL/ETag 随构建失效，immutable 长缓存才安全）；未打标包回落 version
func manifestCacheKey(manifest *dto.PluginManifest, plugin *entity2.Plugin) string {
	cacheKey := manifest.BuildID
	if cacheKey == "" && plugin.Version.Valid {
		cacheKey = plugin.Version.String
	}
	return cacheKey
}

// staticResourceParticipant 静态资源生命周期参与者：激活时把插件根目录注册为静态资源站点根，停用后注销
type staticResourceParticipant struct {
	svc *extension2.StaticResourceService
}

func (p *staticResourceParticipant) Activate(ctx context.Context, plugin *entity2.Plugin, manifest *dto.PluginManifest) error {
	// 插件运行体（解包产物）在用户数据目录
	dataDir, err := util.DataDir()
	if err != nil {
		return fmt.Errorf("解析用户数据目录失败: %w", err)
	}
	pluginRootDir := filepath.Join(dataDir, plugin.RootPath.String)
	p.svc.RegisterPlugin(plugin.PublicID.String, pluginRootDir, manifestCacheKey(manifest, plugin))
	logger.Log.Infof("插件 %s: 静态资源已注册", plugin.PublicID.String)
	return nil
}

func (p *staticResourceParticipant) PrepareStop(ctx context.Context, pluginPublicId string, op plugin.PluginStopOp, force bool) error {
	return nil // 静态资源无否决条件
}

func (p *staticResourceParticipant) OnStopped(ctx context.Context, pluginPublicId string) {
	p.svc.UnregisterPlugin(pluginPublicId)
}

// frontendExtensionParticipant 前端扩展生命周期参与者：激活时按 manifest 声明逐条注册，
// 停用后注销全部前端扩展（触发前端注销事件）。另作为参与度变更订阅方：point=frontendExtensions
// 的条目翻转经条目级注册/注销热生效（单条事件下行，前端动态装卸 view/replaceView 不整页刷新）
type frontendExtensionParticipant struct {
	registry *extension2.FrontendExtensionRegistry

	// mu 保护 sources：激活相位写入、参与度变更回调（求值 goroutine）并发读取
	mu      sync.Mutex
	sources map[string]frontendExtensionSource // key: pluginPublicId
}

// frontendExtensionSource 热切换重注册所需的激活期快照。清单安装后不可变（运行期热调整
// 只写真相层内存），激活后条目重注册直接取缓存声明，不重读磁盘
type frontendExtensionSource struct {
	plugin   *entity2.Plugin
	manifest *dto.PluginManifest
	cacheKey string
}

func (p *frontendExtensionParticipant) Activate(ctx context.Context, plugin *entity2.Plugin, manifest *dto.PluginManifest) error {
	ext := manifest.Extensions
	if ext == nil || len(ext.FrontendExtensions) == 0 {
		return nil
	}
	src := frontendExtensionSource{plugin: plugin, manifest: manifest, cacheKey: manifestCacheKey(manifest, plugin)}
	p.mu.Lock()
	p.sources[plugin.PublicID.String] = src
	p.mu.Unlock()

	registered := 0
	for _, fe := range ext.FrontendExtensions {
		if p.applyDeclaredEntry(src, fe) {
			registered++
		}
	}
	logger.Log.Infof("插件 %s: 已注册 %d 个前端扩展", plugin.PublicID.String, registered)
	return nil
}

// applyDeclaredEntry 条目级注册（激活整批循环与参与度热切换的单条重注册共用）：
// 由清单声明构造 FrontendExtensionConfig 并注册进注册中心，成功即触发前端单条注册事件。
// 解析或注册失败跳过该条，不株连插件其余扩展
func (p *frontendExtensionParticipant) applyDeclaredEntry(src frontendExtensionSource, fe dto.FrontendExtensionDeclaration) bool {
	publicId := src.plugin.PublicID.String
	feConfig := base.NewFrontendExtensionConfig()
	feConfig.Metadata.ID = fe.ID
	feConfig.Metadata.PluginID = src.plugin.GetID()
	feConfig.Metadata.PluginPublicID = publicId
	feConfig.Metadata.Name = fe.Name
	feConfig.Metadata.Description = fe.Description
	feConfig.Kind = base.FrontendExtensionKind(fe.Kind)
	feConfig.Order = fe.Order

	// 按 kind 解析 content
	if err := parseFrontendExtensionContent(fe, feConfig, publicId, src.cacheKey); err != nil {
		logger.Log.Errorf("解析前端扩展 content 失败 %s/%s: %v", publicId, fe.ID, err)
		return false
	}

	// 设置页弹窗呈现标记：清单声明 dialog 呈现且 settingsPage 指向本条目时，view 条目携带
	// 标记注册（注册事件载荷透出，前端见标记只入扩展注册表、不挂路由）
	if fe.Kind == string(base.FrontendExtensionKindView) &&
		src.manifest.SettingsPage == fe.ID &&
		src.manifest.SettingsPresent == dto.SettingsPresentDialog {
		feConfig.SettingsDialog = true
	}

	extension := model.NewExtension(*feConfig.Metadata, feConfig)
	if err := p.registry.Register(extension); err != nil {
		logger.Log.Errorf("注册前端扩展失败 %s/%s: %v", publicId, fe.ID, err)
		return false
	}
	return true
}

// handleParticipationChange 参与度条目变更回调（仅本面条目）：停用方向条目级注销（触发
// 前端单条注销事件，视图动态卸载）；参与方向按激活期清单声明重注册——重新注册即重新下发，
// 同 target 的呈现由前端最近一次注册接管（最近启用动作胜）。在求值 goroutine 上串行调用
func (p *frontendExtensionParticipant) handleParticipationChange(change participation.Change) {
	if change.Point != settingresolver.PointFrontendExtensions {
		return
	}
	if !change.Active {
		if err := p.registry.Unregister(change.PluginPublicId, change.ID); err != nil {
			logger.Log.Warnf("参与度停用注销前端扩展失败 %s/%s: %v", change.PluginPublicId, change.ID, err)
		}
		return
	}
	p.mu.Lock()
	src, ok := p.sources[change.PluginPublicId]
	p.mu.Unlock()
	if !ok {
		logger.Log.Warnf("参与度启用重注册前端扩展跳过：插件无激活期清单缓存 %s/%s", change.PluginPublicId, change.ID)
		return
	}
	for _, fe := range src.manifest.Extensions.FrontendExtensions {
		if fe.ID == change.ID {
			p.applyDeclaredEntry(src, fe)
			return
		}
	}
	logger.Log.Warnf("参与度启用重注册前端扩展跳过：清单无该条目声明 %s/%s", change.PluginPublicId, change.ID)
}

func (p *frontendExtensionParticipant) PrepareStop(ctx context.Context, pluginPublicId string, op plugin.PluginStopOp, force bool) error {
	return nil // 前端扩展注册无否决条件
}

func (p *frontendExtensionParticipant) OnStopped(ctx context.Context, pluginPublicId string) {
	p.mu.Lock()
	delete(p.sources, pluginPublicId)
	p.mu.Unlock()
	if err := p.registry.UnregisterAll(pluginPublicId); err != nil {
		logger.Log.Warnf("停用注销前端扩展失败: %s, %v", pluginPublicId, err)
	}
}

// pluginProcessParticipant 插件进程生命周期参与者：激活相位组装插件信息与宿主上下文并
// 启动运行时子进程（进程 Activate 就绪后按清单声明派生注册作品拉取/站点浏览器代理，
// 子进程加载成功后按清单 workFetch 条目 urlPatterns 登记 URL 监听派生索引）；
// 停用相位停止子进程并清理其所属运行时注册表（作品拉取/站点浏览器/URL 监听）。
// 激活相位依赖的 TaskService 等服务与 mainHWND 均在本参与者构造后才绪，
// 统一经 *App 惰性读取（激活只发生在装配完成与窗口就绪后）
type pluginProcessParticipant struct {
	app *App
}

func (p *pluginProcessParticipant) Activate(ctx context.Context, plugin *entity2.Plugin, manifest *dto.PluginManifest) error {
	app := p.app
	publicId := plugin.PublicID.String

	// 无入口路径 = 纯 UI 插件，不起子进程，激活即成功；入口在场即运行时插件——含仅用
	// 宿主查询与前端 view、无任务/浏览器扩展声明的工具型形态（进程判据以入口为准）
	if !plugin.EntryPath.Valid || plugin.EntryPath.String == "" {
		logger.Log.Infof("插件 %s: 纯 UI 插件，跳过子进程", publicId)
		return nil
	}

	// 插件运行体（入口 exe 与根路径解析基准）在用户数据目录
	rootPath, err := util.DataDir()
	if err != nil {
		return fmt.Errorf("解析用户数据目录失败: %w", err)
	}
	pluginPath := filepath.Join(rootPath, plugin.EntryPath.String)
	pluginInfo := &extension2.PluginInfo{
		ID:                  plugin.GetID(),
		PublicID:            publicId,
		Name:                plugin.Name.String,
		Version:             plugin.Version.String,
		ContractVersion:     int(plugin.ContractVersion.Int64),
		ConfigSchemaVersion: plugin.ConfigSchemaVersion.Int64,
		Author:              plugin.Author.String,
		EntryPath:           plugin.EntryPath.String,
		RootPath:            plugin.RootPath.String,
	}
	// 声明面（扩展点条目/站点归属/自定义资源类型）取自已解析的清单：清单是声明的唯一来源，不入库
	extension2.ApplyManifestDeclarations(pluginInfo, manifest)

	pluginCtx := extension2.NewPluginContext(extension2.PluginContextDeps{
		PluginInfo: pluginInfo,
		RootPath:   rootPath,
		Storage:    app.PluginStorageService,
		TaskCreate: &taskCreateAdapter{svc: app.TaskService},
		FrontendEvent: &wailsFrontendEventProvider{
			emitterFunc: func() extension2.WailsEventEmitter { return app.taskProgressEmitter },
			onEventFunc: func() func(topic string, callback func(data any)) func() { return app.frontendEventOn },
		},
		LibraryQuery: extension2.NewLibraryQueryProvider(app.pluginLibraryQueryDeps),
		Preference:   app.PluginPreferenceService,
	})

	logger.Log.Infof("插件 %s: 正在启动子进程 %s", publicId, pluginPath)
	if err := app.pluginLoader.LoadPluginProcess(pluginPath, publicId, extension2.PluginProcessDeps{
		PluginInfo: pluginInfo,
		PluginCtx:  pluginCtx,
		MainHWND:   app.mainHWND,
	}); err != nil {
		return fmt.Errorf("加载插件失败 %s: %w", publicId, err)
	}

	// URL 监听派生索引随进程表登记而立：任务创建候选枚举的数据源，条目键 = 插件公开 ID +
	// 清单条目 id；停用/崩溃随进程表条目消失经清理回调整插件注销
	app.PluginTaskUrlListenerSvc.RegisterDeclared(plugin, manifest.Extensions.WorkFetch)
	return nil
}

func (p *pluginProcessParticipant) PrepareStop(ctx context.Context, pluginPublicId string, op plugin.PluginStopOp, force bool) error {
	return nil // 进程停止无否决条件（任务级拦截由 taskManagerParticipant 负责）
}

func (p *pluginProcessParticipant) OnStopped(ctx context.Context, pluginPublicId string) {
	if err := p.app.pluginLoader.UnloadPlugin(pluginPublicId); err != nil {
		logger.Log.Warnf("停用卸载插件进程失败: %s, %v", pluginPublicId, err)
	}
}

// taskManagerParticipant 任务生命周期参与者：插件停用/换版的任务封堵与强制停用的任务终止。
// 非强制停用统一拦「运行中加排队中」（Waiting 计入——未取得并发名额，名额一空即被自动
// 唤醒；Paused 不拦，存续由用户处置；计数读库失败按错误拒绝停用，不按零放行）；取消信任
// 不否决——安全意图执行，任务经强制停用钩子一并立即失败，代价由前端确认对话框明示
type taskManagerParticipant struct {
	mgr *taskManager.Manager
}

func (p *taskManagerParticipant) Activate(ctx context.Context, plugin *entity2.Plugin, manifest *dto.PluginManifest) error {
	return nil // 任务域不持插件激活痕迹，纯否决型参与者
}

func (p *taskManagerParticipant) PrepareStop(ctx context.Context, pluginPublicId string, op plugin.PluginStopOp, force bool) error {
	if op == plugin.PluginStopOpUntrust {
		return nil
	}
	running, queued, err := p.mgr.CountByPlugin(pluginPublicId)
	if err != nil {
		// 拿不到如实数字时拒绝停用（任务状态未知哨兵错误经状态机包装直达调用方）
		return err
	}
	if n := running + queued; n > 0 {
		return fmt.Errorf("该插件有 %d 个任务正在运行或排队，请先暂停或等待其完成后再操作", n)
	}
	return nil
}

// OnForcedStop 强制停用钩子：按操作类型给定失败原因，立即终止该插件运行中与排队中的任务
// （取消信任→「所属插件已取消信任」，其余强制停用→「所属插件已停用」）。状态机锁内被调，
// StopTasksByPlugin 同步摘等待队列/确认条目并投停止命令、不等应答；圈定失败降级为任务在
// 插件不在时的自有失败路径，仅记警告
func (p *taskManagerParticipant) OnForcedStop(ctx context.Context, pluginPublicId string, op plugin.PluginStopOp) {
	failReason := "所属插件已停用"
	if op == plugin.PluginStopOpUntrust {
		failReason = "所属插件已取消信任"
	}
	if err := p.mgr.StopTasksByPlugin(ctx, pluginPublicId, failReason); err != nil {
		logger.Log.Warnf("强制停用终止插件任务失败（任务将按插件不在路径自失败）: %s, %v", pluginPublicId, err)
	}
}

func (p *taskManagerParticipant) OnStopped(ctx context.Context, pluginPublicId string) {
	// 任务侧无停用后清理：非运行中任务保留原状，插件重装后由用户手动恢复
}

// participationParticipant 参与度真相层生命周期参与者（末位注册）：激活相位末尾登记
// 声明集并同步完成首次 resolver 求值（清单声明 settingsResolver 时），停用/激活失败
// 回滚时清空该插件参与度会话
type participationParticipant struct {
	mgr *participation.Manager
}

func (p *participationParticipant) Activate(ctx context.Context, plugin *entity2.Plugin, manifest *dto.PluginManifest) error {
	p.mgr.StartSession(ctx, plugin, manifest)
	return nil // 求值失败不构成激活失败：无覆盖 = 全基线，降级态入真相层状态面
}

func (p *participationParticipant) PrepareStop(ctx context.Context, pluginPublicId string, op plugin.PluginStopOp, force bool) error {
	return nil // 参与度覆盖表无否决条件
}

func (p *participationParticipant) OnStopped(ctx context.Context, pluginPublicId string) {
	p.mgr.StopSession(pluginPublicId)
}

// runtimeStatusAdapter 将 extension.RuntimeStatus 适配为 plugin.RuntimeStatus
type runtimeStatusAdapter struct {
	loader *extension2.Loader
}

func (a *runtimeStatusAdapter) GetPluginRuntimeStatus(pluginPublicId string) *plugin.RuntimeStatus {
	rt := a.loader.GetPluginRuntimeStatus(pluginPublicId)
	return &plugin.RuntimeStatus{
		IsRunning:   rt.IsRunning,
		PID:         rt.PID,
		ActivatedAt: rt.ActivatedAt.UnixMilli(),
	}
}

// shutdownPlugins 关闭所有已加载的插件（停止子进程、注销扩展点和静态资源）
func (app *App) shutdownPlugins() {
	// 停止回收站 TTL 自动清理 goroutine（在 database.Close 前停止，避免操作已关闭的 DB）
	if app.RecycleBinService != nil {
		app.RecycleBinService.Stop()
	}

	// 停止备份治理巡检 goroutine（在 database.Close 前停止，避免操作已关闭的 DB）
	if app.BackupGovernanceService != nil {
		app.BackupGovernanceService.Stop()
	}

	// 停止工作目录监控（在数据库关闭前停止，避免操作已关闭的资源）
	if app.FsmonitorService != nil {
		app.FsmonitorService.Stop()
	}

	if app.pluginLoader == nil {
		return
	}

	// 关机直清不经生命周期状态机：主进程即将退出，前端注销事件推送无接收方、
	// 停用否决也无意义，直接停进程并清注册表即可
	// UnloadAll 返回已卸载的插件 ID 列表，并已注销 WorkFetch/SiteBrowser
	ids := app.pluginLoader.UnloadAll()

	// 逐个清理静态资源和前端扩展（复用卸载时的 onUnload 逻辑）
	for _, id := range ids {
		app.StaticResourceService.UnregisterPlugin(id)
		app.FrontendExtensionRegistry.UnregisterAll(id)
	}

	// 清理纯 UI 插件注册的前端扩展（没有运行时进程的插件不在 Loader.processes 中）
	if app.FrontendExtensionRegistry != nil {
		app.FrontendExtensionRegistry.UnregisterAll("")
	}

	logger.Log.Infof("所有插件已关闭，共 %d 个运行时插件", len(ids))
}
