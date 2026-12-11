package plugin

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"github.com/library-squirrel/backend/base"
	"github.com/library-squirrel/backend/base/logger"
	"github.com/library-squirrel/backend/base/model"
	domain "github.com/library-squirrel/backend/base/model/dto"
	entity2 "github.com/library-squirrel/backend/base/model/entity"
	querypkg "github.com/library-squirrel/backend/base/query"
	"github.com/library-squirrel/backend/database"
	"github.com/library-squirrel/backend/plugin/extension"
	"github.com/library-squirrel/backend/plugin/participation"
	"github.com/library-squirrel/backend/util"
)

const (
	// PluginRoot 插件根目录
	PluginRoot = "plugin"
	// PluginPackageRoot 插件包目录
	PluginPackageRoot = "plugin/package"

	// 插件来源枚举（plugin.Source 字段取值，由主程序按安装入口判定，不由插件声明）
	SourceBundled     = "bundled"
	SourceLocal       = "local"
	SourceURL         = "url"
	SourceMarketplace = "marketplace"
)

// 错误定义
var (
	ErrPluginNotFound      = errors.New("plugin not found")
	ErrPluginAlreadyExists = errors.New("plugin already exists")
	ErrInvalidPackage      = errors.New("invalid plugin package")
	ErrInvalidManifest     = errors.New("invalid plugin manifest")
	ErrBackupNotFound      = errors.New("backup not found")
	// ErrPluginStateChanged 并发守卫命中：读取行后行内备份引用已被其他流程（重装/换版）改写，
	// 本次操作中止，由调用方引导重试
	ErrPluginStateChanged = errors.New("plugin state changed since read")
)

// installContext 安装上下文：来源与信任（由安装入口判定，服务端权威；与承载 manifest 数据的 installDTO 正交）
type installContext struct {
	Source  string // 来源枚举 SourceBundled/SourceLocal/SourceURL/SourceMarketplace
	Trusted bool   // 信任标记；bundled=true，第三方经用户确认后 true，绕过 UI 的异常安装为 false
}

// resolveReinstallContext 据原插件来源与原记录的信任值解析重装上下文：
// 来源沿用原插件记录（NULL 兜底 local），bundled 强制信任（不论原记录值），第三方沿用
// 原记录的信任值——重装不重写用户对插件的信任声明（修复/升级后信任状态保持不变）
func resolveReinstallContext(source sql.NullString, trusted bool) installContext {
	resolved := SourceLocal
	if source.Valid {
		resolved = source.String
	}
	resolvedTrusted := trusted
	if resolved == SourceBundled {
		resolvedTrusted = true
	}
	return installContext{Source: resolved, Trusted: resolvedTrusted}
}

// trustedOf 取插件记录的信任值：NULL 视为未信任（与激活信任门控同口径），重装链读原记录
// 信任值时统一经此取（修复保持原信任状态）
func trustedOf(plugin *entity2.Plugin) bool {
	return plugin.Trusted.Valid && plugin.Trusted.Bool
}

// Repository 插件仓储接口（由 service 定义需要的数据库操作方法）
type Repository interface {
	// Create 新建
	Create(ctx context.Context, plugin *entity2.Plugin) error
	// CreateBatch 批量新建
	CreateBatch(ctx context.Context, plugins []*entity2.Plugin) error
	// Updates 更新（部分更新，仅非零字段）
	Updates(ctx context.Context, plugin *entity2.Plugin) error
	// Save 完整替换（GORM Save，含零值；重新安装等场景使用）
	Save(ctx context.Context, plugin *entity2.Plugin) error
	// GetById 根据ID获取
	GetById(ctx context.Context, id int64) (*entity2.Plugin, error)
	// List 查询列表
	List(ctx context.Context, opt *database.QueryOption) ([]*entity2.Plugin, error)
	// Count 统计数量
	Count(ctx context.Context, opt *database.QueryOption) (int64, error)
	// Page 分页查询
	Page(ctx context.Context, opt *database.PageOption) (*model.Page[entity2.Plugin], error)
	// CheckInstalled 检查插件是否已安装
	CheckInstalled(ctx context.Context, publicId string) (bool, error)
	// GetByPublicId 根据公开ID获取
	GetByPublicId(ctx context.Context, publicId string) (*entity2.Plugin, error)
	// ListReferencedBackupIds 全量投影行内 BackupID（供备份治理引用集对账）
	ListReferencedBackupIds(ctx context.Context) ([]int64, error)
	// ClearBackupRefsByBackupIds 按引用目标清列（悬空引用清列，BackupID 置 NULL）
	ClearBackupRefsByBackupIds(ctx context.Context, ids []int64) error
	// MarkUninstalledAndClearBackup 标记已卸载并清空备份引用（expectedBackupId 为并发守卫——
	// 行内引用与捕获值不符时 0 行受影响，返回 ErrPluginStateChanged 由调用方引导重试）
	MarkUninstalledAndClearBackup(ctx context.Context, publicId string, expectedBackupId int64) error
}

// BackupProvider 备份提供者接口（由 plugin service 定义需要的备份能力）
type BackupProvider interface {
	// CreateBackup 复制源文件到备份目录并建保管清单行（插件安装包备份，保留源文件）
	CreateBackup(ctx context.Context, sourcePath string) (*entity2.Backup, error)
	// GetById 按清单行 ID 获取备份（行内 BackupID 引用直查）
	GetById(ctx context.Context, id int64) (*entity2.Backup, error)
	// DeleteBackup 删除备份的磁盘文件与清单行（文件缺失容忍；卸载/换版直清旧备份）
	DeleteBackup(ctx context.Context, id int64) error
	// ResolveBackupPathById 按清单行 ID 解析备份文件绝对路径（重装入口统一经备份模块
	// 解析可用文件：歧义路径拒绝，行缺失/无保管位置返回空串）
	ResolveBackupPathById(ctx context.Context, backupId int64) (string, error)
}

// Service 插件服务
type Service struct {
	repo           Repository
	backupProvider BackupProvider
	lifecycle      *lifecycleManager

	runtimeStatusProvider RuntimeStatusProvider
	extensionListProvider ExtensionListProvider
	// 参与度概要提供者（真相层查询面）：GetPluginStatus 序列化时现读，无独立状态追踪
	participationStatusProvider ParticipationStatusProvider

	pendingMu       sync.Mutex                      // 检查更新待办列表互斥锁
	pendingUpgrades map[string]*pendingUpgradeEntry // 启动期检测出的更新待办（内存态，重启重检）

	// opLocks 操作占位表：同一插件一次只做一个改动操作的唯一互斥点。公开入口取占位、
	// 内部实现不取；先取占位再进生命周期状态机锁
	opLocks *opLockTable
}

// NewService 创建插件服务。激活期读清单时经声明面校验（加载期闸门）：不合格的清单不入参与者相位、
// 插件不激活，原因仅落日志
func NewService(repo Repository, backupProvider BackupProvider) *Service {
	lifecycle := newLifecycleManager()
	lifecycle.readManifest = readValidatedManifest
	return &Service{
		repo:            repo,
		backupProvider:  backupProvider,
		lifecycle:       lifecycle,
		pendingUpgrades: make(map[string]*pendingUpgradeEntry),
		opLocks:         newOpLockTable(),
	}
}

// readValidatedManifest 读取插件清单原文并校验声明面（加载期闸门，覆盖「旧版本装的、新版本跑」：
// 行存量与升级后的校验规则可能不符）。不合格时返回错误，激活在参与者相位之前中止、插件保持未激活；
// 原因仅落日志，不进管理页/IPC
func readValidatedManifest(plugin *entity2.Plugin) (*domain.PluginManifest, error) {
	manifestBytes, err := readPluginManifestBytes(plugin)
	if err != nil {
		return nil, err
	}
	if err := extension.ValidateManifestDeclarations(manifestBytes); err != nil {
		logger.Log.Warnf("插件 %s 清单声明面校验不合格，跳过激活: %v", plugin.PublicID.String, err)
		return nil, err
	}
	return parsePluginManifest(plugin.PublicID.String, manifestBytes)
}

// ActivatePlugin 激活插件（公开入口，操作名「运行」；启动期批量加载/安装/信任/「设置」确认流
// 四条路径共用）：持有操作占位后交内部实现。
// 状态机内建幂等：已运行的插件直接跳过返回成功；与该插件进行中瞬态交错的调用被
// ErrPluginLifecycleBusy 拒绝；与该插件进行中的其它改动操作交错被操作占位拒绝
func (s *Service) ActivatePlugin(ctx context.Context, plugin *entity2.Plugin) error {
	if !plugin.PublicID.Valid || plugin.PublicID.String == "" {
		return fmt.Errorf("插件缺少 PublicID")
	}
	if err := s.opLocks.acquire(plugin.PublicID.String, opNameRun); err != nil {
		return err
	}
	defer s.opLocks.release(plugin.PublicID.String, opNameRun)
	return s.activatePlugin(ctx, plugin)
}

// activatePlugin 激活的内部实现（不取操作占位——install 与 SetTrusted 在各自占位内直达本方法）：
// 信任门控与必填字段校验后，交生命周期状态机读 manifest 并按参与者相位编排注册
func (s *Service) activatePlugin(ctx context.Context, plugin *entity2.Plugin) error {
	// 信任门控：trusted 非真（未设置或显式 false）不激活，需用户在管理页显式信任后重新激活
	if !plugin.Trusted.Valid || !plugin.Trusted.Bool {
		return fmt.Errorf("插件未信任，拒绝激活: %s", plugin.PublicID.String)
	}
	if !plugin.RootPath.Valid || plugin.RootPath.String == "" {
		return fmt.Errorf("插件缺少 RootPath")
	}
	return s.lifecycle.activate(ctx, plugin)
}

// WaitOperationsIdle 等待全部插件的改动操作完成（操作占位表清空）：表空立即返回成功；
// 等待期间超时/上下文结束返回错误并携带仍在进行的操作名（关窗等待据此判定截断风险）。
// 供关窗等待闸门登记为退出阻断项（app.go 按项 20 秒预算登记——前序阻断项耗尽自己的预算
// 不挤占这份等待）；关窗开始后不另设「拒绝新操作」的开关：窗口已销毁、前端调用方不复存在，
// 外部接口监听在等待之前已停止
func (s *Service) WaitOperationsIdle(ctx context.Context) error {
	return s.opLocks.waitIdle(ctx)
}

// RuntimeStatusProvider 运行时状态提供者接口
type RuntimeStatusProvider interface {
	GetPluginRuntimeStatus(pluginPublicId string) *RuntimeStatus
}

// RuntimeStatus 运行时状态（plugin 包内部类型，供 Provider 返回）
type RuntimeStatus struct {
	IsRunning   bool
	PID         int
	ActivatedAt int64 // Unix 毫秒
}

// ExtensionListProvider 扩展点列表提供者接口
type ExtensionListProvider interface {
	GetWorkFetchersByPlugin(pluginPublicId string) []ExtensionMeta
	GetSiteBrowsersByPlugin(pluginPublicId string) []ExtensionMeta
	GetFrontendExtensionsByPlugin(pluginPublicId string) []FrontendExtensionMeta
}

// ExtensionMeta 扩展点元数据
type ExtensionMeta struct {
	ID          string
	Name        string
	Description string
}

// FrontendExtensionMeta 前端扩展元数据
type FrontendExtensionMeta struct {
	ID   string
	Name string
	Kind string
}

// SetRuntimeStatusProvider 设置运行时状态提供者
func (s *Service) SetRuntimeStatusProvider(provider RuntimeStatusProvider) {
	s.runtimeStatusProvider = provider
}

// SetExtensionListProvider 设置扩展点列表提供者
func (s *Service) SetExtensionListProvider(provider ExtensionListProvider) {
	s.extensionListProvider = provider
}

// SetParticipationStatusProvider 设置参与度概要提供者（真相层查询面，*participation.Manager
// 结构性实现）
func (s *Service) SetParticipationStatusProvider(provider ParticipationStatusProvider) {
	s.participationStatusProvider = provider
}

// GetById 根据ID获取
func (s *Service) GetById(ctx context.Context, id int64) (*entity2.Plugin, error) {
	return s.repo.GetById(ctx, id)
}

// Page 分页查询
func (s *Service) Page(ctx context.Context, page *model.Page[entity2.Plugin], query PluginQueryDTO) (*model.Page[entity2.Plugin], error) {
	// 默认过滤已卸载的插件
	if query.Uninstalled.IsEmpty() {
		query.Uninstalled.Value = new(bool)
	}
	conv := querypkg.NewConverter(entity2.Plugin{})
	opt, err := conv.ToPageOption(query, page.PageNumber, page.PageSize, nil)
	if err != nil {
		return nil, err
	}
	return s.repo.Page(ctx, opt)
}

// List 查询列表
func (s *Service) List(ctx context.Context, opt *database.QueryOption) ([]*entity2.Plugin, error) {
	return s.repo.List(ctx, opt)
}

// Count 统计数量
func (s *Service) Count(ctx context.Context, opt *database.QueryOption) (int64, error) {
	return s.repo.Count(ctx, opt)
}

// CheckInstalled 检查插件是否已安装
func (s *Service) CheckInstalled(ctx context.Context, publicId string) (bool, error) {
	return s.repo.CheckInstalled(ctx, publicId)
}

// GetByPublicId 根据公开ID获取插件
func (s *Service) GetByPublicId(ctx context.Context, publicId string) (*entity2.Plugin, error) {
	return s.repo.GetByPublicId(ctx, publicId)
}

// InstallFromPath 从本地插件包路径安装插件。来源固定 local；trusted 由调用方透传用户的知情同意结果，
// 缺省/绕过 UI 的异常安装为 false（运行门控：trusted=false 的插件不激活，需用户在管理页显式信任）。
// degraded 非空表示安装成功但激活失败（降级文案，安装主体不回滚）
func (s *Service) InstallFromPath(ctx context.Context, packagePath string, trusted bool) (*entity2.Plugin, string, error) {
	// 验证文件存在
	if !util.FileExists(packagePath) {
		return nil, "", fmt.Errorf("plugin package not found: %s", packagePath)
	}

	// 加载插件包
	installDTO, err := s.loadPluginPackage(packagePath)
	if err != nil {
		return nil, "", err
	}

	// 安装类入口在解析出包内插件身份后取占位（包解析失败不占位）
	if err := s.opLocks.acquire(installDTO.PublicID, opNameInstall); err != nil {
		return nil, "", err
	}
	defer s.opLocks.release(installDTO.PublicID, opNameInstall)

	return s.install(ctx, installDTO, false, installContext{Source: SourceLocal, Trusted: trusted})
}

// loadPluginPackage 加载插件安装包
func (s *Service) loadPluginPackage(packagePath string) (*domain.PluginInstallDTO, error) {
	// 读取包字节
	pkgBytes, err := os.ReadFile(packagePath)
	if err != nil {
		return nil, ErrInvalidPackage
	}

	// 打开 ZIP
	reader, err := zip.NewReader(bytes.NewReader(pkgBytes), int64(len(pkgBytes)))
	if err != nil {
		return nil, ErrInvalidPackage
	}

	// 查找 plugin.json
	var manifestBytes []byte
	for _, file := range reader.File {
		if file.Name == "plugin.json" {
			rc, err := file.Open()
			if err != nil {
				return nil, ErrInvalidPackage
			}
			manifestBytes, err = io.ReadAll(rc)
			rc.Close()
			if err != nil {
				return nil, ErrInvalidPackage
			}
			break
		}
	}

	if len(manifestBytes) == 0 {
		return nil, ErrInvalidManifest
	}

	// 解析 manifest
	var manifest domain.PluginManifest
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		return nil, ErrInvalidManifest
	}

	logger.Log.Infof("解析插件包: id=%s name=%s version=%s author=%s",
		manifest.ID, manifest.Name, manifest.Version, manifest.Author)

	// 验证必要字段
	if manifest.ID == "" || manifest.Name == "" || manifest.Version == "" || manifest.Author == "" {
		return nil, ErrInvalidManifest
	}
	// 身份键校验（id 即 publicId）：反向域名格式，且拒绝旧身份 UUID 后缀残留（防新旧格式混存产生双身份记录）
	if err := domain.ValidatePluginID(manifest.ID); err != nil {
		return nil, err
	}
	if manifest.Extensions == nil {
		return nil, ErrInvalidManifest
	}
	ext := manifest.Extensions
	// 站点作者拉取能力包的拉取 RPC 由插件进程承载，计入运行时扩展点（urlPatterns 挂 workFetch
	// 条目级，条目在场即随其计入）
	hasRuntime := len(ext.WorkFetch) > 0 || len(ext.SiteBrowsers) > 0 || len(ext.SiteAuthorFetch) > 0
	hasExtensions := hasRuntime || len(ext.FrontendExtensions) > 0
	if !hasExtensions {
		return nil, ErrInvalidManifest
	}
	// EntryFile 仅在有运行时扩展点时必填
	if hasRuntime && manifest.EntryFile == "" {
		return nil, ErrInvalidManifest
	}

	// 契约版本兼容校验（安装期预检；过新/过旧均拒绝安装，与加载期 LoadPluginProcess 终检互为兜底）
	if err := extension.ValidateContractVersion(manifest.ContractVersion); err != nil {
		return nil, err
	}

	// 声明面校验（安装期闸门）：不合格即拒收，错误文本点名不合格项与期望形态
	if err := extension.ValidateManifestDeclarations(manifestBytes); err != nil {
		return nil, err
	}

	// settingsPage 指向性校验（安装期闸门，清单校验簇同层）：指向性不合格即拒收
	if err := validateSettingsPagePointer(&manifest); err != nil {
		return nil, err
	}

	// settingsPresent 声明校验（安装期闸门，清单校验簇同层）：枚举与联动不合格即拒收
	if err := validateSettingsPresent(&manifest); err != nil {
		return nil, err
	}

	// view 条目 parent 层级声明校验（安装期闸门，清单校验簇同层）：非 view 声明、指向非 view、
	// 同插件闭环、menu 引用冲突任一即拒收
	if err := validateViewParentDeclarations(&manifest); err != nil {
		return nil, err
	}

	// settingsResolver 安装期闸门（清单校验簇同层）：声明在场时随包校验脚本工件并
	// 以声明默认值 dry-run；不带该字段的插件零行为变化
	scriptName := ""
	if manifest.SettingsResolver != nil {
		scriptName = manifest.SettingsResolver.Script
	}
	if err := participation.ValidateResolverForInstall(&manifest, readPackageFile(reader, scriptName)); err != nil {
		return nil, err
	}

	// 构建安装 DTO
	installDTO := manifest.ToPluginInstallDTO(packagePath)
	return installDTO, nil
}

// validateSettingsPagePointer 校验清单根级 settingsPage 的指向性（安装期闸门）：非空时所指条目
// 必须存在于 frontendExtensions 且 kind=view。设置页是 view 条目的角色指针而非新的渲染形态——
// 复用 view 的路由注册与参与度联动全套机制，非 view 条目无法承载路由页面。清单安装后不可变，
// 安装/重装/换版共用本闸门（均经 loadPluginPackage）即覆盖全部进入路径；缺省（旧清单）零值通过
func validateSettingsPagePointer(manifest *domain.PluginManifest) error {
	if manifest.SettingsPage == "" {
		return nil
	}
	if manifest.Extensions != nil {
		for _, fe := range manifest.Extensions.FrontendExtensions {
			if fe.ID != manifest.SettingsPage {
				continue
			}
			if fe.Kind != string(base.FrontendExtensionKindView) {
				return fmt.Errorf("%w: settingsPage 指向的条目 %q kind 为 %q，须指向 kind=view 的前端扩展条目（设置页以 view 条目承载，激活后注册为路由页面）",
					ErrInvalidManifest, manifest.SettingsPage, fe.Kind)
			}
			return nil
		}
	}
	return fmt.Errorf("%w: settingsPage 指向的条目 %q 不在 frontendExtensions 声明内",
		ErrInvalidManifest, manifest.SettingsPage)
}

// validateSettingsPresent 校验清单根级 settingsPresent（安装期闸门）：取值限 route/dialog
// （空 = 缺省 route，旧清单零值兼容）；在场时 settingsPage 须同场（呈现形式只对自定义设置页
// 有意义）；取 dialog 时所指 view 条目不得被 menu 条目引用——弹窗呈现条目不注册路由，菜单
// 引用将点开无路由可跳。安装/重装/换版共用本闸门（均经 loadPluginPackage）即覆盖全部进入路径
func validateSettingsPresent(manifest *domain.PluginManifest) error {
	switch manifest.SettingsPresent {
	case "", domain.SettingsPresentRoute, domain.SettingsPresentDialog:
	default:
		return fmt.Errorf("%w: settingsPresent 取值 %q 非法，合法取值：route（整页路由）、dialog（弹窗）",
			ErrInvalidManifest, manifest.SettingsPresent)
	}
	if manifest.SettingsPresent == "" {
		return nil
	}
	if manifest.SettingsPage == "" {
		return fmt.Errorf("%w: settingsPresent 在场但 settingsPage 为空，呈现形式仅对自定义设置页（settingsPage 指向的 view 条目）有意义",
			ErrInvalidManifest)
	}
	if manifest.SettingsPresent != domain.SettingsPresentDialog {
		return nil
	}
	if menuReferencesViewEntry(manifest.Extensions, manifest.SettingsPage) {
		return fmt.Errorf("%w: settingsPage 指向的条目 %q 为 dialog 呈现，被 menu 条目引用（弹窗呈现条目不注册路由，菜单点击无路由可跳）",
			ErrInvalidManifest, manifest.SettingsPage)
	}
	return nil
}

// validateViewParentDeclarations 校验 view 条目 content.parent 层级声明（安装期闸门）：parent
// 值为父页面路由名——或指向本插件另一 view 条目（宿主激活期拼复合路由名），或为宿主路由名
// （不指向本插件任何条目即按此理解，后端不校验存在性，注册期前端兜底）。parent 仅对 view
// 条目有意义；层级子页与 menu 引用互斥（进菜单即一级页面）。安装/重装/换版共用本闸门
// （均经 loadPluginPackage）即覆盖全部进入路径
func validateViewParentDeclarations(manifest *domain.PluginManifest) error {
	if manifest.Extensions == nil {
		return nil
	}
	// id → kind 索引：parent 命中本插件条目时的指向性判据（先建全量索引再逐条判定，
	// 声明顺序不影响指向语义）
	kinds := make(map[string]string, len(manifest.Extensions.FrontendExtensions))
	for _, fe := range manifest.Extensions.FrontendExtensions {
		kinds[fe.ID] = fe.Kind
	}
	// viewId → parent 边表（仅收录指向本插件 view 条目的边；宿主路由名边不构成本插件内链）
	viewParents := make(map[string]string)
	for _, fe := range manifest.Extensions.FrontendExtensions {
		if fe.Kind != string(base.FrontendExtensionKindView) {
			if contentDeclaresKey(fe.Content, "parent") {
				return fmt.Errorf("%w: 前端扩展条目 %q kind 为 %q，content 内 parent 仅对 kind=view 条目有意义（非 view 条目不注册路由页面，无层级可挂）",
					ErrInvalidManifest, fe.ID, fe.Kind)
			}
			continue
		}
		var c domain.ViewContent
		if len(fe.Content) > 0 {
			if err := json.Unmarshal(fe.Content, &c); err != nil {
				// content 非法形态不构成本闸门的判定对象（激活期解析失败跳过该条目，与 menu 引用判定同宽）
				continue
			}
		}
		if c.Parent == "" {
			continue
		}
		if kind, hit := kinds[c.Parent]; hit {
			if kind != string(base.FrontendExtensionKindView) {
				return fmt.Errorf("%w: view 条目 %q 的 parent 指向条目 %q kind 为 %q，同插件指向须指向 kind=view 的条目（层级父页须为可注册路由的页面）",
					ErrInvalidManifest, fe.ID, c.Parent, kind)
			}
			viewParents[fe.ID] = c.Parent
		}
		if menuReferencesViewEntry(manifest.Extensions, fe.ID) {
			return fmt.Errorf("%w: view 条目 %q 声明了 parent 且被 menu 条目引用（含子项）——进菜单即一级页面，层级子页与菜单入口不可兼得",
				ErrInvalidManifest, fe.ID)
		}
	}
	return validateViewParentChainAcyclic(viewParents)
}

// validateViewParentChainAcyclic 校验同插件 parent 链无环：每个 view 条目至多一条 parent 边，
// 自任一条目沿边上溯，重回已访节点即闭环（自指为长度 1 的环）。闭环链上任何条目都无法抵达
// 无层级的一级页面，面包屑上溯无从终止
func validateViewParentChainAcyclic(viewParents map[string]string) error {
	for start := range viewParents {
		visited := map[string]bool{}
		path := ""
		cur := start
		cyclic := false
		for {
			if visited[cur] {
				cyclic = true
				break
			}
			visited[cur] = true
			if path != "" {
				path += " → "
			}
			path += fmt.Sprintf("%q", cur)
			parent, ok := viewParents[cur]
			if !ok {
				break
			}
			cur = parent
		}
		if cyclic {
			return fmt.Errorf("%w: view 条目 %q 的 parent 链在本插件内闭环（%s），层级链须终于无 parent 的 view 条目或宿主路由名",
				ErrInvalidManifest, start, path+" → "+fmt.Sprintf("%q", cur))
		}
	}
	return nil
}

// contentDeclaresKey 判断前端扩展 content 原文内指定键是否在场（只问键在场与否，不看取值，
// 值为 null 亦算在场；content 非对象或非法 JSON 形态不构成判定对象）
func contentDeclaresKey(content json.RawMessage, key string) bool {
	if len(content) == 0 {
		return false
	}
	keys := map[string]json.RawMessage{}
	if err := json.Unmarshal(content, &keys); err != nil {
		return false
	}
	_, present := keys[key]
	return present
}

// menuReferencesViewEntry 判断 frontendExtensions 中的 menu 条目（含递归子项）是否引用给定
// view 条目。menu 叶子项经 content.viewId 指向 view 条目；viewId 为空时不构成引用（空目标
// 无法命中任何条目）
func menuReferencesViewEntry(ext *domain.PluginExtensions, viewId string) bool {
	if ext == nil || viewId == "" {
		return false
	}
	for _, fe := range ext.FrontendExtensions {
		if fe.Kind != string(base.FrontendExtensionKindMenu) {
			continue
		}
		if menuDeclarationReferencesView(fe, viewId) {
			return true
		}
	}
	return false
}

// menuDeclarationReferencesView 递归判定单个 menu 声明（含 children 子项）是否引用目标 view
// 条目。content 解析失败的条目不参与判定（激活期注册同样因解析失败跳过，不构成可点击引用）
func menuDeclarationReferencesView(fe domain.FrontendExtensionDeclaration, viewId string) bool {
	var c domain.MenuContent
	if len(fe.Content) > 0 {
		if err := json.Unmarshal(fe.Content, &c); err != nil {
			return false
		}
	}
	if c.ViewId == viewId {
		return true
	}
	for _, child := range c.Children {
		if menuDeclarationReferencesView(child, viewId) {
			return true
		}
	}
	return false
}

// readPackageFile 按条目名读取安装包内文件内容（精确名匹配，名为空、条目不在场或不可读
// 返回 nil）
func readPackageFile(reader *zip.Reader, name string) []byte {
	if name == "" {
		return nil
	}
	for _, file := range reader.File {
		if file.Name != name {
			continue
		}
		rc, err := file.Open()
		if err != nil {
			return nil
		}
		data, _ := io.ReadAll(rc)
		rc.Close()
		return data
	}
	return nil
}

// install 安装插件（包含激活）。reinstall=true 为重装/升级（复用同 publicId 原记录覆盖），false 为全新安装（已存在且未卸载则报错）。
// degraded 非空表示安装主体成功（DB 已落库）但激活失败，携带降级文案供前端提示；未信任安装被
// 信任门控拦下属设计内状态（待用户在管理页显式信任），不产生降级
func (s *Service) install(ctx context.Context, installDTO *domain.PluginInstallDTO, reinstall bool, ictx installContext) (*entity2.Plugin, string, error) {
	plugin, err := s.installCore(ctx, installDTO, reinstall, ictx)
	if err != nil {
		return nil, "", err
	}

	// 激活插件（含信任门控）；激活失败不回滚安装主体，原因经 degraded 透传前端
	if err := s.activatePlugin(ctx, plugin); err != nil {
		logger.Log.Warnf("插件激活失败: %s, %v", installDTO.PublicID, err)
		if ictx.Trusted {
			return plugin, fmt.Sprintf("已安装（已信任）但激活失败: %v", err), nil
		}
	}

	return plugin, "", nil
}

// InstallBundled 安装捆绑插件（检查更新流的检测入口）。仅 pre-Run 由启动扫描调用：
// 运行期换版必须走 ApplyPendingUpgrade（含参与者否决），勿复用本方法——强制分支的直装会绕过否决。
// 分支优先级（已装且未卸载、判变成立时）：契约不兼容强制 > 拒绝标记短路 > 未打标记默升级 > 记 available 待办。
// 仅 bundled 来源记录参与判变（尊重用户手动安装的版本）；非 bundled 静默跳过。
// 与 InstallFromPath 的区别：不激活（pre-Run 阶段窗口与事件通道未就绪），已安装时不报错
func (s *Service) InstallBundled(ctx context.Context, packagePath string) (*entity2.Plugin, error) {
	// 加载插件包：失败（含契约不兼容装不进）记 error 待办供管理页告知，原错误继续上抛（调用方记日志）
	installDTO, err := s.loadPluginPackage(packagePath)
	if err != nil {
		s.recordPending(&pendingUpgradeEntry{
			PluginName:  filepath.Base(packagePath),
			Kind:        PendingKindError,
			Source:      SourceBundled,
			PackagePath: packagePath,
			Message:     err.Error(),
		})
		return nil, err
	}

	// 安装类入口在解析出包内插件身份后取占位（包解析失败不占位）；占位覆盖检测分支与
	// 直装分支全程
	if err := s.opLocks.acquire(installDTO.PublicID, opNameInstall); err != nil {
		return nil, err
	}
	defer s.opLocks.release(installDTO.PublicID, opNameInstall)

	// 检查是否已安装且未卸载
	existing, err := s.repo.GetByPublicId(ctx, installDTO.PublicID)
	if err != nil {
		return nil, err
	}
	if existing != nil && existing.Uninstalled.Valid && !existing.Uninstalled.Bool {
		if needBundledUpgrade(existing, installDTO) {
			// 已装契约不兼容：旧版无法在当前主程序加载，保留无意义——强制直装换版（pre-Run 无进程可停，
			// 无视拒绝标记），记 forced 待办供管理页告知
			if forceErr := extension.ValidateContractVersion(contractVersionOf(existing)); forceErr != nil {
				logger.Log.Warnf("已装插件契约不兼容，强制升级重装: %s, %v", installDTO.PublicID, forceErr)
				plugin, installErr := s.installCore(ctx, installDTO, true, resolveReinstallContext(existing.Source, trustedOf(existing)))
				if installErr != nil {
					return nil, installErr
				}
				s.recordPending(&pendingUpgradeEntry{
					PublicID:         installDTO.PublicID,
					PluginName:       installDTO.Name,
					InstalledVersion: versionString(existing.Version),
					TargetVersion:    installDTO.Version,
					TargetBuildID:    installDTO.BuildID,
					Direction:        upgradeDirection(versionString(existing.Version), installDTO.Version),
					Kind:             PendingKindForced,
					Source:           SourceBundled,
					PackagePath:      packagePath,
					Message:          forceErr.Error(),
				})
				return plugin, nil
			}
			// 拒绝标记等值短路：用户已跳过此构建，不再记待办（新 buildId 到来自动失效）
			if existing.UpgradeDeclinedBuildID.Valid && existing.UpgradeDeclinedBuildID.String == installDTO.BuildID {
				logger.Log.Infof("捆绑插件升级已被用户跳过(buildId=%s): %s", installDTO.BuildID, installDTO.PublicID)
				return nil, nil
			}
			// 未打标包：判据回落 version，维持静默升级（不进检查更新流；打标校验由构建管线兜底）
			if installDTO.BuildID == "" {
				logger.Log.Infof("捆绑插件包未打标，按 version 静默升级重装: %s", installDTO.PublicID)
				return s.installCore(ctx, installDTO, true, resolveReinstallContext(existing.Source, trustedOf(existing)))
			}
			// 可升级：记 available 待办，保留旧版继续运行（红点提醒，答复走 ApplyPendingUpgrade 当次生效）
			logger.Log.Infof("捆绑插件有新构建(buildId=%s)，记入更新待办: %s", installDTO.BuildID, installDTO.PublicID)
			s.recordPending(&pendingUpgradeEntry{
				PublicID:         installDTO.PublicID,
				PluginName:       installDTO.Name,
				InstalledVersion: versionString(existing.Version),
				TargetVersion:    installDTO.Version,
				TargetBuildID:    installDTO.BuildID,
				Direction:        upgradeDirection(versionString(existing.Version), installDTO.Version),
				Kind:             PendingKindAvailable,
				Source:           SourceBundled,
				PackagePath:      packagePath,
			})
			return nil, nil
		}
		logger.Log.Infof("捆绑插件已安装，跳过: %s", installDTO.PublicID)
		// 存量官方身份证实（启动扫描顺带）：历史手动安装的官方包在此按已装目录内容纠正 Official 标记
		installedDir := ""
		if existing.RootPath.Valid && existing.RootPath.String != "" {
			if appRoot, rootErr := s.getAppRoot(); rootErr == nil {
				installedDir = filepath.Join(appRoot, existing.RootPath.String)
			} else {
				logger.Log.Warnf("解析数据目录失败，跳过已装目录内容核实: %v", rootErr)
			}
		}
		s.verifyExistingOfficial(ctx, officialRoster(), existing, installedDir)
		return nil, nil
	}

	return s.installCore(ctx, installDTO, false, installContext{Source: SourceBundled, Trusted: true})
}

// needBundledUpgrade 判断已安装记录是否需随捆绑包升级重装：
// 仅 bundled 来源的记录受此约束。判据优先 buildId（构建身份，同源码状态永远同值）——
// 不一致或已装缺失（历史记录）即重装；zip 未打标时回落 version 比较（同版本跳过，
// 该盲区由 build:plugins 的打标校验兜底，仅绕过管线的疑似手工包会落入）
func needBundledUpgrade(existing *entity2.Plugin, installDTO *domain.PluginInstallDTO) bool {
	if !existing.Source.Valid || existing.Source.String != SourceBundled {
		return false
	}
	if installDTO.BuildID != "" {
		return !existing.BuildID.Valid || existing.BuildID.String != installDTO.BuildID
	}
	return !existing.Version.Valid || existing.Version.String != installDTO.Version
}

// installCore 安装插件核心逻辑（解压 + 写 DB + 备份），不含激活。
// reinstall=true 为重装/升级：复用同 publicId 原记录（保留 ID 与 CreateTime）覆盖，不论其卸载状态；
// reinstall=false 为全新安装：同 publicId 且未卸载的记录视为重复安装，返回 ErrPluginAlreadyExists。
func (s *Service) installCore(ctx context.Context, installDTO *domain.PluginInstallDTO, reinstall bool, ictx installContext) (*entity2.Plugin, error) {
	// 检查是否已安装
	existing, err := s.repo.GetByPublicId(ctx, installDTO.PublicID)
	if err != nil {
		return nil, err
	}

	// reusePlugin 非 nil 时复用该记录（保留 ID 与 CreateTime）覆盖写入；nil 时新建
	var reusePlugin *entity2.Plugin
	if existing != nil {
		if reinstall {
			// 重装/升级：复用原记录覆盖
			reusePlugin = existing
		} else {
			// 全新安装：同 publicId 且未卸载的记录视为重复
			if existing.Uninstalled.Valid && !existing.Uninstalled.Bool {
				return nil, ErrPluginAlreadyExists
			}
			reusePlugin = existing
		}
	}

	// 构建安装路径（插件安装到用户数据目录的插件包根）
	appRoot, err := s.getAppRoot()
	if err != nil {
		return nil, err
	}
	pathRelative := filepath.Join(installDTO.PublicID, installDTO.Version)
	installPath := filepath.Join(appRoot, PluginPackageRoot, pathRelative)

	// 创建目录并解压
	if err := util.CreateDirIfNotExists(installPath); err != nil {
		return nil, err
	}
	logger.Log.Infof("解压插件包到: %s", installPath)
	if err := util.ExtractZip(installDTO.PackagePath, installPath); err != nil {
		return nil, err
	}

	// 构建插件记录
	plugin := entity2.NewPlugin()
	plugin.PublicID = sql.NullString{String: installDTO.PublicID, Valid: true}
	plugin.Author = sql.NullString{String: installDTO.Author, Valid: true}
	plugin.Name = sql.NullString{String: installDTO.Name, Valid: true}
	plugin.Version = sql.NullString{String: installDTO.Version, Valid: true}
	plugin.ContractVersion = sql.NullInt64{Int64: int64(installDTO.ContractVersion), Valid: installDTO.ContractVersion > 0}
	plugin.ConfigSchemaVersion = sql.NullInt64{Int64: int64(installDTO.ConfigSchemaVersion), Valid: true} // 0=legacy/未管理，总是写入
	// entryFile 缺席 = 纯 UI 插件（无子进程），EntryPath 不落值——空文件名拼接会得出目录
	// 路径且非空，激活期会被判为运行时插件而尝试以目录为可执行文件起进程
	if installDTO.EntryFile != "" {
		plugin.EntryPath = sql.NullString{String: filepath.Join(PluginPackageRoot, pathRelative, installDTO.EntryFile), Valid: true}
	} else {
		plugin.EntryPath = sql.NullString{Valid: false}
	}
	plugin.RootPath = sql.NullString{String: filepath.Join(PluginPackageRoot, pathRelative), Valid: true}
	plugin.ActivationType = sql.NullString{String: string(rune(installDTO.Activation.Type + '0')), Valid: true}
	plugin.Uninstalled = sql.NullBool{Bool: false, Valid: true}
	plugin.Source = sql.NullString{String: ictx.Source, Valid: ictx.Source != ""}
	plugin.SourceDetail = sql.NullString{String: installDTO.PackagePath, Valid: installDTO.PackagePath != ""}
	plugin.BuildID = sql.NullString{String: installDTO.BuildID, Valid: installDTO.BuildID != ""}
	plugin.Trusted = sql.NullBool{Bool: ictx.Trusted, Valid: true}
	// 官方身份统一查名单推导（单一推导点，重装链换内容后随此重算）：与渠道/信任均正交
	plugin.Official = s.matchOfficial(installDTO)

	// 捕获重装前的旧备份引用（换版直清目标；Save 全字段覆盖后行内旧值即失）
	prevBackupID := int64(0)
	if reusePlugin != nil && reusePlugin.BackupID.Valid {
		prevBackupID = reusePlugin.BackupID.Int64
	}

	if reusePlugin != nil {
		// 复用原记录（重装/升级，或重装已卸载插件）：完整替换该记录的所有字段，保留原始 ID 与 CreateTime
		plugin.ID = reusePlugin.ID
		plugin.SetCreateTime(reusePlugin.GetCreateTime())
		if err := s.repo.Save(ctx, plugin); err != nil {
			return nil, err
		}
	} else {
		// 新建插件
		if err := s.repo.Create(ctx, plugin); err != nil {
			return nil, err
		}
	}

	// 创建备份（安装包复制入 backup/，清单行 ID 内嵌 plugin.BackupID 引用）
	backup, err := s.backupProvider.CreateBackup(ctx, installDTO.PackagePath)
	if err != nil {
		return nil, err
	}
	plugin.BackupID = sql.NullInt64{Int64: backup.ID, Valid: true}
	if err := s.repo.Updates(ctx, plugin); err != nil {
		return nil, err
	}

	// 换版直清旧备份：备份仅服务当前安装版本的重装修复，行内引用已指向新备份后旧备份无用；
	// 失败留无主备份由治理保留期兜底
	if prevBackupID > 0 && prevBackupID != backup.ID {
		if err := s.backupProvider.DeleteBackup(ctx, prevBackupID); err != nil {
			logger.Log.Warnf("换版后清理旧安装包备份 %d 失败（留待治理清理）: %v", prevBackupID, err)
		}
	}

	// 重装时清理旧安装目录（解压与落库均已成功后执行，失败最多留垃圾目录、不产生半损态）：
	// publicId 改名或版本变更都会使安装路径变化，旧目录不再被任何记录引用
	if reusePlugin != nil && reusePlugin.RootPath.Valid && reusePlugin.RootPath.String != "" &&
		reusePlugin.RootPath.String != plugin.RootPath.String {
		oldInstallPath := filepath.Join(appRoot, reusePlugin.RootPath.String)
		if err := util.RemoveDir(oldInstallPath); err != nil {
			logger.Log.Warnf("清理旧插件目录失败: %s, %v", oldInstallPath, err)
		} else {
			// 逐级回收空父目录（如身份键简化前残留的 author 层；os.Remove 仅空目录成功，非空静默失败）
			_ = os.Remove(filepath.Dir(oldInstallPath))
			_ = os.Remove(filepath.Dir(filepath.Dir(oldInstallPath)))
		}
	}

	logger.Log.Infof("插件已安装: %s/%s-%s", installDTO.Author, installDTO.Name, installDTO.Version)
	return plugin, nil
}

// Name 引用方展示名（实现 backupGovernance.BackupReferencer：监视哨统计分组与备份管理面板用）
func (s *Service) Name() string {
	return "插件"
}

// ListReferencedBackupIDs 全量行内 BackupID 引用的清单行 ID（实现 backupGovernance.BackupReferencer）。
// 卸载链清空 backup_id，已卸载行不再持有备份引用——投影集即当前已安装版本的现役引用
func (s *Service) ListReferencedBackupIDs(ctx context.Context) ([]int64, error) {
	return s.repo.ListReferencedBackupIds(ctx)
}

// ClearBackupRefsByBackupIDs 按引用目标清列（实现 backupGovernance.BackupReferencer：治理方算出
// 悬空 ID 后调用，BackupID 置 NULL）
func (s *Service) ClearBackupRefsByBackupIDs(ctx context.Context, ids []int64) error {
	return s.repo.ClearBackupRefsByBackupIds(ctx, ids)
}

// Reinstall 重新安装插件（公开入口，操作名「修复」；按行内备份引用解析安装包）。
// 信任与来源均沿用原插件记录：bundled 强制已信任，第三方保持修复前的信任状态（重装不
// 重写信任声明）。degraded 非空表示重装成功但激活失败（降级文案，重装主体不回滚）
func (s *Service) Reinstall(ctx context.Context, pluginPublicId string) (*entity2.Plugin, string, error) {
	if err := s.opLocks.acquire(pluginPublicId, opNameRepair); err != nil {
		return nil, "", err
	}
	defer s.opLocks.release(pluginPublicId, opNameRepair)

	// 获取插件
	plugin, err := s.repo.GetByPublicId(ctx, pluginPublicId)
	if err != nil {
		return nil, "", err
	}
	if plugin == nil {
		return nil, "", ErrPluginNotFound
	}
	if !plugin.BackupID.Valid || plugin.BackupID.Int64 == 0 {
		return nil, "", ErrBackupNotFound
	}

	// 经备份模块解析可用安装包文件（统一消费入口：歧义路径拒绝——历史重复组的
	// 共享路径不作为重装来源；行缺失/无保管位置按备份缺失处理）
	packagePath, err := s.backupProvider.ResolveBackupPathById(ctx, plugin.BackupID.Int64)
	if err != nil {
		return nil, "", err
	}
	if packagePath == "" {
		return nil, "", ErrBackupNotFound
	}

	return s.reinstallFromPath(ctx, pluginPublicId, packagePath)
}

// ReinstallFromPath 从指定路径重新安装插件（公开入口，操作名「修复」）。
// 信任与来源均沿用原插件记录：bundled 强制已信任，第三方保持修复前的信任状态
// （换上新安装包同样保持）。degraded 非空表示重装成功但激活失败（降级文案，重装主体不回滚）
func (s *Service) ReinstallFromPath(ctx context.Context, pluginPublicId string, packagePath string) (*entity2.Plugin, string, error) {
	if err := s.opLocks.acquire(pluginPublicId, opNameRepair); err != nil {
		return nil, "", err
	}
	defer s.opLocks.release(pluginPublicId, opNameRepair)
	return s.reinstallFromPath(ctx, pluginPublicId, packagePath)
}

// reinstallFromPath 从指定路径重装的内部实现（不取操作占位——修复与升级入口在各自占位内
// 调用本方法）。停旧版、验包、重装并激活；信任与来源沿用原插件记录；degraded 语义同公开入口
func (s *Service) reinstallFromPath(ctx context.Context, pluginPublicId string, packagePath string) (*entity2.Plugin, string, error) {
	if packagePath == "" {
		return nil, "", fmt.Errorf("package path is required")
	}

	// 获取原插件信息
	plugin, err := s.repo.GetByPublicId(ctx, pluginPublicId)
	if err != nil {
		return nil, "", err
	}
	if plugin == nil {
		return nil, "", ErrPluginNotFound
	}

	// 停止旧插件运行时并删除旧文件（不修改数据库状态）
	if err := s.deactivate(ctx, pluginPublicId, PluginStopOpUpdate); err != nil {
		return nil, "", err
	}

	// 加载新插件包
	installDTO, err := s.loadPluginPackage(packagePath)
	if err != nil {
		return nil, "", err
	}

	// 验证 publicId 一致
	if installDTO.PublicID != pluginPublicId {
		return nil, "", fmt.Errorf("plugin publicId mismatch")
	}

	// 重新安装（来源与信任沿用原插件记录：bundled 强制信任、第三方保持原信任值）
	return s.install(ctx, installDTO, true, resolveReinstallContext(plugin.Source, trustedOf(plugin)))
}

// Uninstall 卸载插件（公开入口，操作名「卸载」）
func (s *Service) Uninstall(ctx context.Context, pluginPublicId string) error {
	if err := s.opLocks.acquire(pluginPublicId, opNameUninstall); err != nil {
		return err
	}
	defer s.opLocks.release(pluginPublicId, opNameUninstall)

	// 获取插件
	plugin, err := s.repo.GetByPublicId(ctx, pluginPublicId)
	if err != nil {
		return err
	}
	if plugin == nil {
		return ErrPluginNotFound
	}

	return s.uninstall(ctx, pluginPublicId)
}

// SetTrusted 设置插件信任状态（公开入口，操作名按方向取「设置信任」/「取消信任」；手动信任/取消信任入口）。
// trusted=true 落标记后立即激活；trusted=false 即时停用运行时（停进程+清痕迹，不删文件不卸载标记），
// 停用成功才落标记——参与者否决（如运行中任务拦截）时插件保持运行、标记不变；
// force=true 跳过否决检查（前端确认对话框明示代价后传入）。
// degraded 非空表示信任标记已落库但激活失败（降级文案，标记不回滚）
func (s *Service) SetTrusted(ctx context.Context, pluginPublicId string, trusted bool, force bool) (*entity2.Plugin, string, error) {
	opName := opNameSetTrusted
	if !trusted {
		opName = opNameUntrust
	}
	if err := s.opLocks.acquire(pluginPublicId, opName); err != nil {
		return nil, "", err
	}
	defer s.opLocks.release(pluginPublicId, opName)

	plugin, err := s.repo.GetByPublicId(ctx, pluginPublicId)
	if err != nil {
		return nil, "", err
	}
	if plugin == nil {
		return nil, "", ErrPluginNotFound
	}

	if !trusted {
		if err := s.lifecycle.deactivate(ctx, pluginPublicId, PluginStopOpUntrust, force); err != nil {
			return nil, "", err
		}
	}

	plugin.Trusted = sql.NullBool{Bool: trusted, Valid: true}
	if err := s.repo.Save(ctx, plugin); err != nil {
		return nil, "", err
	}

	if trusted {
		if err := s.activatePlugin(ctx, plugin); err != nil {
			logger.Log.Warnf("信任后激活插件失败: %s, %v", pluginPublicId, err)
			return plugin, fmt.Sprintf("已安装（已信任）但激活失败: %v", err), nil
		}
	}

	logger.Log.Infof("插件信任状态已更新: %s trusted=%v", pluginPublicId, trusted)
	return plugin, "", nil
}

// uninstall 卸载插件核心逻辑
func (s *Service) uninstall(ctx context.Context, pluginPublicId string) error {
	// 停止运行时并删除文件
	if err := s.deactivate(ctx, pluginPublicId, PluginStopOpUninstall); err != nil {
		return err
	}

	// 获取插件记录，捕获卸载前的备份引用（直清目标）
	plugin, err := s.repo.GetByPublicId(ctx, pluginPublicId)
	if err != nil {
		return err
	}
	if plugin == nil {
		return ErrPluginNotFound
	}
	oldBackupID := int64(0)
	if plugin.BackupID.Valid {
		oldBackupID = plugin.BackupID.Int64
	}

	// 标记已卸载并清空备份引用（单条 UPDATE，map 形态零值安全——结构体 Updates 跳过 NULL 列）。
	// backup_id 条件为并发守卫：读取后引用被重装/换版并发改写时条件不中，中止并引导重试
	if err := s.repo.MarkUninstalledAndClearBackup(ctx, pluginPublicId, oldBackupID); err != nil {
		return err
	}

	// 直清安装包备份（备份仅服务已安装版本的重装修复，卸载后无用；失败留无主备份由治理保留期兜底）
	if oldBackupID > 0 {
		if err := s.backupProvider.DeleteBackup(ctx, oldBackupID); err != nil {
			logger.Log.Warnf("卸载后清理安装包备份 %d 失败（留待治理清理）: %v", oldBackupID, err)
		}
	}

	// 清理该插件的更新待办（防卸载后残留可操作项）
	s.removePending(pluginPublicId)

	logger.Log.Infof("插件已卸载: %s", pluginPublicId)
	return nil
}

// deactivate 停止插件运行时并删除插件文件，不修改数据库记录（卸载/重装共用）。
// op 透传给参与者否决检查（卸载/重装/取消信任的拦截标准不同）
func (s *Service) deactivate(ctx context.Context, pluginPublicId string, op PluginStopOp) error {
	plugin, err := s.repo.GetByPublicId(ctx, pluginPublicId)
	if err != nil {
		return err
	}
	if plugin == nil {
		return ErrPluginNotFound
	}

	logger.Log.Infof("正在停用插件: %s (op=%s)", pluginPublicId, op)

	if err := s.lifecycle.deactivate(ctx, pluginPublicId, op, false); err != nil {
		return err
	}

	s.removeFiles(plugin)
	return nil
}

// getAppRoot 获取插件文件操作根目录（用户数据目录——插件解包与删除均落在数据目录侧，
// 与程序目录解耦）。失败为启动期致命语义（解析结果进程内固化，见 util.DataDir）
func (s *Service) getAppRoot() (string, error) {
	return util.DataDir()
}

// GetPluginRoot 获取插件根目录
func (s *Service) GetPluginRoot() string {
	return PluginPackageRoot
}

// GetPluginStatus 获取插件状态
func (s *Service) GetPluginStatus(ctx context.Context, pluginPublicId string) (*PluginStatusDTO, error) {
	plugin, err := s.repo.GetByPublicId(ctx, pluginPublicId)
	if err != nil {
		return nil, err
	}
	if plugin == nil {
		return nil, ErrPluginNotFound
	}

	status := &PluginStatusDTO{}

	// 生命周期状态与最近一次激活失败原因
	lifecycleState, activateErr := s.lifecycle.lifecycleStatusOf(pluginPublicId)
	status.LifecycleState = lifecycleState
	if activateErr != nil {
		status.ActivateError = activateErr.Error()
	}

	// 运行时状态
	if s.runtimeStatusProvider != nil {
		rt := s.runtimeStatusProvider.GetPluginRuntimeStatus(pluginPublicId)
		status.IsRunning = rt.IsRunning
		status.PID = rt.PID
		if rt.ActivatedAt > 0 {
			status.ActivatedAt = rt.ActivatedAt
		}
	}

	// 扩展点列表
	if s.extensionListProvider != nil {
		for _, ext := range s.extensionListProvider.GetWorkFetchersByPlugin(pluginPublicId) {
			status.WorkFetch = append(status.WorkFetch, ExtensionInfo{ID: ext.ID, Name: ext.Name, Description: ext.Description})
		}
		for _, ext := range s.extensionListProvider.GetSiteBrowsersByPlugin(pluginPublicId) {
			status.SiteBrowsers = append(status.SiteBrowsers, ExtensionInfo{ID: ext.ID, Name: ext.Name, Description: ext.Description})
		}
		for _, item := range s.extensionListProvider.GetFrontendExtensionsByPlugin(pluginPublicId) {
			status.FrontendExtensions = append(status.FrontendExtensions, FrontendExtensionInfo{ID: item.ID, Name: item.Name, Kind: item.Kind})
		}
	}

	// 清单静态声明面（现读安装目录清单，插件未运行也可展示；读取失败保持零值，不阻断状态面板其余字段）
	declared := readPluginManifestBestEffort(plugin)
	// URL 监听规则（作品拉取条目 urlPatterns 跨条目聚合）
	status.UrlPatterns = declaredUrlPatterns(declared)
	// 自定义设置页条目 id（静态面：未激活插件同样返回，前端据此分流设置入口——直达自定义页/先激活/标准弹窗）
	status.SettingsPageExtensionId = declaredSettingsPage(declared)
	// 设置页呈现形式（静态面：与条目 id 同源现读清单，未声明归一为缺省 route）
	status.SettingsPresent = declaredSettingsPresent(declared)

	// 参与度概要（真相层序列化快照；插件未激活无会话时保持 nil，前端不渲染该节）
	status.Participation = s.participationOverviewOf(pluginPublicId)

	return status, nil
}

// participationOverviewOf 组装插件参与度概要（每次查询现读真相层内存表）：条目态取
// Entries（声明集 ⊕ 覆盖表），求值状态取 StatusOf；无会话（插件未激活/已停用）返回 nil
func (s *Service) participationOverviewOf(pluginPublicId string) *ParticipationOverview {
	if s.participationStatusProvider == nil {
		return nil
	}
	evalStatus := s.participationStatusProvider.StatusOf(pluginPublicId)
	if evalStatus == nil {
		return nil
	}
	entries := s.participationStatusProvider.Entries(pluginPublicId)
	overview := &ParticipationOverview{Entries: make([]ParticipationEntryState, 0, len(entries))}
	for _, e := range entries {
		overview.Entries = append(overview.Entries, ParticipationEntryState{
			Point:  string(e.Point),
			ID:     e.ID,
			Active: e.Active,
			Reason: e.Reason,
		})
	}
	if !evalStatus.LastEvalAt.IsZero() {
		overview.Status.LastEvalAt = evalStatus.LastEvalAt.UnixMilli()
	}
	overview.Status.HasResolver = evalStatus.HasResolver
	overview.Status.LastFailure = evalStatus.LastFailure
	overview.Status.LastFailureMsg = evalStatus.LastFailureMsg
	overview.Status.LastRejected = evalStatus.LastRejected
	return overview
}

// readPluginManifestBestEffort 状态面板静态声明面的数据源：读插件安装目录清单。展示面
// best-effort——读取/解析失败返回 nil（等同无声明），不阻断状态面板其余字段
func readPluginManifestBestEffort(plugin *entity2.Plugin) *domain.PluginManifest {
	manifest, err := readPluginManifest(plugin)
	if err != nil {
		return nil
	}
	return manifest
}

// declaredUrlPatterns 清单声明的 URL 监听模式（作品拉取条目 urlPatterns 跨条目聚合）
func declaredUrlPatterns(manifest *domain.PluginManifest) []string {
	if manifest == nil || manifest.Extensions == nil {
		return nil
	}
	var patterns []string
	for _, handler := range manifest.Extensions.WorkFetch {
		patterns = append(patterns, handler.UrlPatterns...)
	}
	return patterns
}

// declaredSettingsPage 清单声明的自定义设置页条目 id（清单缺席返回空串——等同无自定义页）
func declaredSettingsPage(manifest *domain.PluginManifest) string {
	if manifest == nil {
		return ""
	}
	return manifest.SettingsPage
}

// declaredSettingsPresent 清单声明的设置页呈现形式（清单缺席或未声明归一为缺省 route，
// 状态面只携带非空呈现值）
func declaredSettingsPresent(manifest *domain.PluginManifest) string {
	if manifest == nil || manifest.SettingsPresent == "" {
		return domain.SettingsPresentRoute
	}
	return manifest.SettingsPresent
}
