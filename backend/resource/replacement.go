package resource

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/library-squirrel/backend/base/logger"
	domain "github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/resourceMutation"
	"github.com/library-squirrel/backend/settings"
	"github.com/library-squirrel/backend/shareLock"
	"github.com/library-squirrel/backend/storeRegistry"
)

// ==== 替换链能力（resource 模块提供，插件任务与 share-receive 两发起方复用）====

// StoreRef 被软删 store 行的回滚引用（能力输出与回滚登记载体，不感知任务语义）。
// BackupID=0 表示未完成行废弃分支（无备份文件，复活仅清软删标志、文件缺席交文件监控对账裁决）
type StoreRef struct {
	StoreID    int64  // persistent_store 行 ID
	ResourceID int64  // 所属 resource（回滚后完整度重算）
	BackupID   int64  // 备份清单行 ID（0=无备份）
	FilePath   string // 原文件 relPath（备份还原目标；无备份分支为空）
}

// RestoreScope 失败回滚复活的清单来源（两途二选一）：
//   - WorkID 数据驱动：插件任务场景——按作品+角色派生 victim（同键最新死代圈定，软删行即持久还原点）
//   - Victims 显式清单：策略任务场景——执行器在软删成功后登记的多作品清单
//
// 两途皆空则 no-op；Roles 为显式角色集合，空集=无 victim（「空选择=全量」的展开归发起方）。
// DiscardStoreIDs 为回滚前先物理丢弃的 store 行清单（发起方登记的替换执行期新建行）
type RestoreScope struct {
	WorkID  int64
	Roles   []string
	Victims []StoreRef
	// DiscardStoreIDs 复活前物理丢弃的 store 行清单（行+磁盘文件+resource_store 关联）：
	// 发起方在替换执行期创建/续接 store 行时登记，终态回滚时随载荷传入——旧代复活前先
	// 丢弃新代活行，释放其占用的 file_path（file_path 部分唯一索引对活行生效）
	DiscardStoreIDs []int64
}

// ReplaceStoreOps 替换链能力接口（resource 模块提供）。任务语义（板块选择、确认、任务状态）不进入能力——
// 输入输出为纯领域参数（workId/roles/StoreRef 清单），供插件任务与 share-receive 两发起方复用
type ReplaceStoreOps interface {
	// PlanReplaceVictims 替换软删受害者预读（只读，不改任何状态；阶段5 锁键派生面）：
	// 返回作品指定角色集合的活行 store 清单（store/resource/文件路径），供调用方取得
	// 受害者文件互斥后再执行软删
	PlanReplaceVictims(ctx context.Context, workId int64, roles []string) ([]StoreRef, error)
	// SoftDeleteWorkStoreRoles 替换前置软删：软删作品下指定角色集合的活行 store，返回被软删行清单（供回滚登记）。
	// roles 为显式角色集合（空集=不软删任何行）；「空选择=全量板块」的展开归发起方（如 taskManager
	// 展开为 store_type 封闭枚举全集后传入），能力不承接该语义
	SoftDeleteWorkStoreRoles(ctx context.Context, workId int64, roles []string) ([]StoreRef, error)
	// SoftDeleteWorkStoreRolesLocked 调用方已持有受害者文件互斥的替换软删（阶段5 锁凭据
	// 显式传递——下载提交窗/导入提交窗持有 作品锁+受害者文件锁 覆盖「预读→软删→落位→提交」
	// 全窗口时，本方法不再重复取锁）。lockedRelPaths 为调用方持有锁的受害者相对路径集
	// （relPath 域，入口规范化正斜杠）：派生受害者路径不在集合内即显式失败（锁范围漂移，
	// 不静默无保护软删）。返回被软删行清单（供回滚登记），语义同 SoftDeleteWorkStoreRoles
	SoftDeleteWorkStoreRolesLocked(ctx context.Context, workId int64, roles []string, lockedRelPaths []string) ([]StoreRef, error)
	// RestoreReplacedStores 失败回滚复活（按清单）：备份还原文件、复活 victim，并重算所属资源完整度
	RestoreReplacedStores(ctx context.Context, scope RestoreScope) error
}

// ReplaceStoreLockedDeleter 持锁软删原语（persistentStore.Service 实现，SetLockedDeleter 注入）：
// 上层入口持有受害者文件互斥时的凭据传递入口——共享互斥不可重入，自取锁原语在持锁上下文
// 重复取同键锁会自我等待。未注入时持锁入口显式报装配错误（不静默降级为无保护或自取锁）
type ReplaceStoreLockedDeleter interface {
	DeleteWithBackupSourceLocked(ctx context.Context, id int64, lockedRelPath string) (int64, error)
	SoftDeleteAndDiscardFileSourceLocked(ctx context.Context, id int64, lockedRelPath string) error
}

// ReplaceStorePreallocatedOpDeleter 可选能力：使用调用方预分配的备份操作标识执行持锁
// 软删（完成行把旧文件移入备份并登记业务操作记录时复用该标识）。调用方据此在旧文件移动前
// 把操作标识持久关联到本轮提交记录。
type ReplaceStorePreallocatedOpDeleter interface {
	DeleteWithBackupSourceLockedPreallocated(ctx context.Context, id int64, lockedRelPath string, opID string) (int64, error)
}

// ReplaceMutationLocks 资源变更共享互斥（resourceMutation.Mutex 实现，SetMutationLocks 注入）：
// SoftDeleteWorkStoreRoles 独立入口自取受害者文件互斥用。nil=未装配退化无保护链（仅限测试
// 与独立使用，生产装配必须注入）
type ReplaceMutationLocks interface {
	Acquire(ctx context.Context, keys ...string) (*resourceMutation.Guard, error)
}

// targetFreeRestorer 目标位空闲才复原的补偿纪律（backup.Service 实现 RestoreBackupByIdIfTargetFree，
// 类型断言获得）：回滚复原在目标被占用（他方新代/他方文件）时拒绝移动、两边文件保留——
// 计划 §6.2「补偿不覆盖新代」。断言失败回退 RestoreBackupById 既有语义（测试桩兜底）
type targetFreeRestorer interface {
	RestoreBackupByIdIfTargetFree(ctx context.Context, id int64, targetAbs string) (bool, error)
}

// 依赖接口（由外部模块实现；与 taskManager 侧同名接口同签名不同包，结构性一致）

// ReplaceResourceLister 作品 → resource 查询（由 resource.Service 实现）
type ReplaceResourceLister interface {
	ListByWorkId(ctx context.Context, workId int64) ([]*domain.Resource, error)
}

// ReplaceResourceStoreLister resource → resource_store 关联批量查询（由 ResourceStoreRepository 实现）
type ReplaceResourceStoreLister interface {
	ListByResourceIds(ctx context.Context, resourceIds []int64) ([]*domain.ResourceStore, error)
}

// ReplaceStoreRowReader store 行含删读取与复活（由 persistentStore.Service 实现）
type ReplaceStoreRowReader interface {
	ListByIdsIncludeDeleted(ctx context.Context, ids []int64) []*domain.PersistentStore
	RestoreByIds(ctx context.Context, ids []int64) error
}

// ReplaceStoreDeleter 替换链 store 软删原语（由 persistentStore.Service 实现）
type ReplaceStoreDeleter interface {
	// DeleteWithBackup 删除 store 文件（移入 backup 建保管清单行并写行内 backup_id，记录随软删）；返回备份行 ID
	DeleteWithBackup(ctx context.Context, id int64) (int64, error)
	// SoftDeleteAndDiscardFile 软删记录并废弃其文件（未完成行分支：partial 文件无复原价值不入备份）
	SoftDeleteAndDiscardFile(ctx context.Context, id int64) error
}

// ReplaceAssocRemover 回滚摘除新建行关联（由 ResourceStoreRepository 实现）。
// 新建行物理删前摘其 resource_store 关联——行删除后关联成断链孤儿，混入完整度计数与展示面
type ReplaceAssocRemover interface {
	DeleteByStoreIds(ctx context.Context, storeIds []int64) error
}

// ReplaceRowHardDeleter 回滚物理删除新建 store 行（行+磁盘文件；由 persistentStore.Service 实现）
type ReplaceRowHardDeleter interface {
	// HardDelete 删除记录及对应文件（物理删记录；backup=false 直接删除不产生备份）
	HardDelete(ctx context.Context, id int64, backup bool) (int64, error)
}

// ReplaceBackupRestorer 备份文件还原与清理（由 backup.Service 实现）。
// 还原与删除统一经备份模块执行——模块内判断记录是否共享实际文件，歧义路径（历史重复组）
// 拒绝消费，调用方不自行拼接备份路径或建立防碰撞逻辑
type ReplaceBackupRestorer interface {
	// RestoreBackupById 把清单行 ID 指向的备份文件还原到目标绝对路径
	//（统一还原入口：歧义路径拒绝；源端 backup/ 域操作抑制在实现内登记；
	// 目标端 store/ 白名单抑制仍由调用方登记）
	RestoreBackupById(ctx context.Context, backupId int64, targetAbs string) error
	// DeleteBackup 删除备份的磁盘文件与清单行（文件缺失容忍；真实删除失败不删记录并返回错误）
	DeleteBackup(ctx context.Context, id int64) error
}

// ReplaceWorkLivenessReader 作品活行查询（由 work.Service 实现；回滚守卫：作品已软删则跳过）
type ReplaceWorkLivenessReader interface {
	GetById(ctx context.Context, id int64) (*domain.Work, error)
}

// ReplaceWorkDirProvider 工作目录提供（由 settings.Service 实现；备份还原目标绝对路径的根目录）
type ReplaceWorkDirProvider interface {
	GetWorkDir() string
}

// ReplaceWorkLockChecker 作品锁查询（由 shareLock.ShareLockRegistry 实现）。替换前置软删
// 会移走作品的活行 store 文件，作品正被分享拉取持有时在途拉取会读到源文件消失，须前置拒绝
type ReplaceWorkLockChecker interface {
	IsLocked(ctx context.Context, workID int64) bool
}

// ReplacementService 替换链能力编排：软删作品下所选角色活行 store、失败回滚按清单复活。
// resource_store 关联与活行过滤归 resource 域；store 软删、文件备份、作品活性等能力经接口注入
type ReplacementService struct {
	resources    ReplaceResourceLister      // 作品 → resource
	assocs       ReplaceResourceStoreLister // resource → resource_store 关联
	storeRows    ReplaceStoreRowReader      // store 行含删读取与复活
	replacer     ReplaceStoreDeleter        // 软删（备份/废弃分流）
	backups      ReplaceBackupRestorer      // 备份文件还原
	workLiveness ReplaceWorkLivenessReader  // 作品活性守卫
	recompute    ResourceRecomputer         // 回滚后完整度重算
	workDir      ReplaceWorkDirProvider     // 文件还原目标根目录
	workLock     ReplaceWorkLockChecker     // 替换前置作品锁守卫
	assocRemove  ReplaceAssocRemover        // 回滚摘除新建行关联
	rowDiscard   ReplaceRowHardDeleter      // 回滚物理删新建行
	// lockedDeleter 持锁软删原语（app.go 装配注入）：上层持锁入口的凭据传递面
	lockedDeleter ReplaceStoreLockedDeleter
	// locks 资源变更共享互斥（app.go 装配注入）：SoftDeleteWorkStoreRoles 独立入口自取
	// 受害者文件互斥
	locks ReplaceMutationLocks
}

// NewReplacementService 创建替换链能力服务
func NewReplacementService(
	resources ReplaceResourceLister,
	assocs ReplaceResourceStoreLister,
	storeRows ReplaceStoreRowReader,
	replacer ReplaceStoreDeleter,
	backups ReplaceBackupRestorer,
	workLiveness ReplaceWorkLivenessReader,
	recompute ResourceRecomputer,
	workDir ReplaceWorkDirProvider,
	workLock ReplaceWorkLockChecker,
	assocRemove ReplaceAssocRemover,
	rowDiscard ReplaceRowHardDeleter,
) *ReplacementService {
	return &ReplacementService{
		resources:    resources,
		assocs:       assocs,
		storeRows:    storeRows,
		replacer:     replacer,
		backups:      backups,
		workLiveness: workLiveness,
		recompute:    recompute,
		workDir:      workDir,
		workLock:     workLock,
		assocRemove:  assocRemove,
		rowDiscard:   rowDiscard,
	}
}

// SetLockedDeleter 注入持锁软删原语（app.go 装配调用）。nil 保持退化（持锁入口报装配错误）
func (s *ReplacementService) SetLockedDeleter(d ReplaceStoreLockedDeleter) {
	s.lockedDeleter = d
}

// SetMutationLocks 注入资源变更共享互斥（app.go 装配调用）。nil 退化无保护链（仅限测试）
func (s *ReplacementService) SetMutationLocks(l ReplaceMutationLocks) {
	s.locks = l
}

// replaceVictimRow 受害者行预读载荷：回滚引用 + 软删分流判据（已完成行移备份、未完成行废弃）
type replaceVictimRow struct {
	ref       StoreRef
	completed bool
}

// PlanReplaceVictims 替换软删受害者预读（只读）：作品资源 × 指定角色集合的活行 store 清单，
// 供调用方派生受害者文件互斥键。软删分流的派生面与 SoftDeleteWorkStoreRoles 系列同源单一
func (s *ReplacementService) PlanReplaceVictims(ctx context.Context, workId int64, roles []string) ([]StoreRef, error) {
	rows, err := s.planVictimRows(ctx, workId, roles)
	if err != nil {
		return nil, err
	}
	refs := make([]StoreRef, 0, len(rows))
	for _, vr := range rows {
		refs = append(refs, vr.ref)
	}
	return refs, nil
}

// planVictimRows 受害者行派生（只读）：作品 → 资源 → 关联 → 角色过滤 → 活行筛选。
// 历史残留死代不动（软删语义）；派生面单一（SoftDeleteWorkStoreRoles 系列共用）
func (s *ReplacementService) planVictimRows(ctx context.Context, workId int64, roles []string) ([]replaceVictimRow, error) {
	resources, err := s.resources.ListByWorkId(ctx, workId)
	if err != nil {
		return nil, fmt.Errorf("查询作品资源失败: %w", err)
	}
	resourceIds := make([]int64, 0, len(resources))
	for _, res := range resources {
		resourceIds = append(resourceIds, res.GetID())
	}
	assocs, err := s.assocs.ListByResourceIds(ctx, resourceIds)
	if err != nil {
		return nil, fmt.Errorf("查询资源 store 关联失败: %w", err)
	}
	roleSet := make(map[string]struct{}, len(roles))
	for _, r := range roles {
		roleSet[r] = struct{}{}
	}
	storeIds := make([]int64, 0, len(assocs))
	resourceIdByStore := make(map[int64]int64, len(assocs))
	for _, rs := range assocs {
		if rs.StoreID <= 0 {
			continue
		}
		if _, ok := roleSet[rs.StoreType]; !ok {
			continue
		}
		storeIds = append(storeIds, rs.StoreID)
		resourceIdByStore[rs.StoreID] = rs.ResourceID
	}
	// 角色集为空(或作品无匹配角色关联)时无候选行:显式 no-op,不发查询
	if len(storeIds) == 0 {
		return nil, nil
	}
	rows := s.storeRows.ListByIdsIncludeDeleted(ctx, storeIds)
	victims := make([]replaceVictimRow, 0, len(rows))
	for _, row := range rows {
		if row.DeletedAt != 0 {
			continue // 历史残留代不动
		}
		victims = append(victims, replaceVictimRow{
			ref: StoreRef{
				StoreID:    row.GetID(),
				ResourceID: resourceIdByStore[row.GetID()],
				FilePath:   row.FilePath.String,
			},
			completed: row.CompletedAt > 0,
		})
	}
	return victims, nil
}

// SoftDeleteWorkStoreRoles 替换前置软删：软删作品资源下指定角色集合的活行 store（roles 为显式
// 集合，空集=不软删任何行——空选择的展开归发起方）。
// 已完成行经 DeleteWithBackup 移文件入 backup 并写行内 backup_id（同生共死，失败保全优先报错中断）；
// 未完成行废弃文件后无备份软删（partial 无复原价值）；已软删的历史残留行跳过。
// resource_store 关联不摘——软删行经挂载链可联作品、随作品级联净化，失败回滚复活即挂载回位。
// 返回被软删行清单（供回滚登记）；中途出错返回已软删的部分清单与错误。
// 阶段5：互斥已装配时自取受害者文件互斥（锁内重读派生后经持锁原语软删，「读取到软删更新」
// 全窗口受保护）；上层入口已持有 作品+文件互斥 时改走 SoftDeleteWorkStoreRolesLocked
// （锁不可重入，重复取同键锁会自我等待）
func (s *ReplacementService) SoftDeleteWorkStoreRoles(ctx context.Context, workId int64, roles []string) ([]StoreRef, error) {
	// 前置作品锁守卫：作品正被分享拉取持有时软删会移走在途拉取读取的源文件，拒绝执行
	// （返回哨兵错误供上层透传，用户知情强制解锁后重试本操作）
	if s.workLock.IsLocked(ctx, workId) {
		logger.Log.Infof("[Resource] 替换前置软删被作品锁拒绝: workId=%d 正被分享拉取持有", workId)
		return nil, shareLock.ErrWorkLocked
	}
	rows, err := s.planVictimRows(ctx, workId, roles)
	if err != nil {
		return nil, err
	}
	if s.locks != nil {
		// 受害者文件互斥（多键整体获取，NormalizeKeys 排序去重防死锁；锁等待期间不持
		// 数据库连接——database.md 单写池纪律）
		paths := make([]string, 0, len(rows))
		keys := make([]string, 0, len(rows))
		for _, vr := range rows {
			if vr.ref.FilePath != "" {
				paths = append(paths, vr.ref.FilePath)
				keys = append(keys, resourceMutation.FileLockKey(s.workDir.GetWorkDir(), vr.ref.FilePath))
			}
		}
		if len(resourceMutation.NormalizeKeys(keys)) > 0 {
			guard, lerr := s.locks.Acquire(ctx, keys...)
			if lerr != nil {
				return nil, fmt.Errorf("替换软删等待受害者互斥失败: %w", lerr)
			}
			defer guard.Release()
			fresh, ferr := s.planVictimRows(ctx, workId, roles)
			if ferr != nil {
				return nil, ferr
			}
			return s.softDeleteVictimRowsLocked(ctx, fresh, pathSet(paths))
		}
	}
	// 互斥未装配（测试/独立使用退化）：无保护直接软删（自取锁原语内部同样无锁）
	return s.softDeleteVictimRowsPlain(ctx, rows)
}

// SoftDeleteWorkStoreRolesLocked 调用方已持有受害者文件互斥的替换软删（锁凭据显式传递）。
// lockedRelPaths 为调用方持有锁的受害者相对路径集：派生受害者路径不在集合内即显式失败
// （持锁原语逐行校验）。调用方契约：锁范围须覆盖本调用的完整生命周期（上层提交窗自作品锁
// 建立，软删到提交/补偿完成才释放）。前置作品锁守卫同独立入口
func (s *ReplacementService) SoftDeleteWorkStoreRolesLocked(ctx context.Context, workId int64, roles []string, lockedRelPaths []string) ([]StoreRef, error) {
	if s.lockedDeleter == nil {
		return nil, fmt.Errorf("持锁软删原语未注入，无法在持有文件互斥的范围内执行替换软删（装配缺陷）")
	}
	if s.workLock.IsLocked(ctx, workId) {
		logger.Log.Infof("[Resource] 替换前置软删被作品锁拒绝: workId=%d 正被分享拉取持有", workId)
		return nil, shareLock.ErrWorkLocked
	}
	rows, err := s.planVictimRows(ctx, workId, roles)
	if err != nil {
		return nil, err
	}
	return s.softDeleteVictimRowsLocked(ctx, rows, pathSet(lockedRelPaths))
}

// SoftDeleteWorkStoreRolesLockedWithOps 与 SoftDeleteWorkStoreRolesLocked 相同的持锁软删，
// 另在旧文件移动前为已完成受害者预分配备份操作标识并经 beforeMove 交给调用方持久关联
// （下载提交记录据此在未提交时可撤回本轮替换）。未完成行的废弃无备份操作。锁定原语未
// 实现预分配接口时退回原方法（不调用 beforeMove）。
func (s *ReplacementService) SoftDeleteWorkStoreRolesLockedWithOps(ctx context.Context, workId int64, roles []string, lockedRelPaths []string, beforeMove func(opIDs []string, victimPaths []string) error) ([]StoreRef, error) {
	pre, ok := s.lockedDeleter.(ReplaceStorePreallocatedOpDeleter)
	if !ok {
		return s.SoftDeleteWorkStoreRolesLocked(ctx, workId, roles, lockedRelPaths)
	}
	if s.lockedDeleter == nil {
		return nil, fmt.Errorf("持锁软删原语未注入，无法在持有文件互斥的范围内执行替换软删（装配缺陷）")
	}
	if s.workLock.IsLocked(ctx, workId) {
		logger.Log.Infof("[Resource] 替换前置软删被作品锁拒绝: workId=%d 正被分享拉取持有", workId)
		return nil, shareLock.ErrWorkLocked
	}
	rows, err := s.planVictimRows(ctx, workId, roles)
	if err != nil {
		return nil, err
	}
	opByStore := make(map[int64]string, len(rows))
	ops := make([]string, 0, len(rows))
	victimPaths := make([]string, 0, len(rows))
	for _, vr := range rows {
		if vr.ref.FilePath != "" {
			victimPaths = append(victimPaths, vr.ref.FilePath)
		}
		if vr.completed {
			op := resourceMutation.NewOperationID()
			opByStore[vr.ref.StoreID] = op
			ops = append(ops, op)
		}
	}
	if beforeMove != nil && len(ops) > 0 {
		if err := beforeMove(ops, victimPaths); err != nil {
			return nil, fmt.Errorf("持久关联本轮替换备份操作失败: %w", err)
		}
	}
	lockedPaths := pathSet(lockedRelPaths)
	victims := make([]StoreRef, 0, len(rows))
	for _, vr := range rows {
		ref := vr.ref
		if ref.FilePath != "" {
			if _, held := lockedPaths[filepath.ToSlash(ref.FilePath)]; !held {
				return victims, fmt.Errorf("受害者路径 %s 不在调用方锁集内（锁范围漂移），拒绝无保护软删", ref.FilePath)
			}
		}
		if vr.completed {
			backupID, derr := pre.DeleteWithBackupSourceLockedPreallocated(ctx, ref.StoreID, ref.FilePath, opByStore[ref.StoreID])
			if derr != nil {
				return victims, fmt.Errorf("软删 store(id=%d) 失败: %w", ref.StoreID, derr)
			}
			ref.BackupID = backupID
		} else {
			if derr := s.lockedDeleter.SoftDeleteAndDiscardFileSourceLocked(ctx, ref.StoreID, ref.FilePath); derr != nil {
				return victims, fmt.Errorf("废弃未完成 store(id=%d) 失败: %w", ref.StoreID, derr)
			}
		}
		victims = append(victims, ref)
	}
	logger.Log.Infof("[Resource] 替换前置软删完成: 软删 %d 个 store 行", len(victims))
	return victims, nil
}

// pathSet 相对路径集合规范化（relPath 域入口 ToSlash 一次；持锁凭据逐行判归属用）
func pathSet(paths []string) map[string]struct{} {
	set := make(map[string]struct{}, len(paths))
	for _, p := range paths {
		set[filepath.ToSlash(p)] = struct{}{}
	}
	return set
}

// softDeleteVictimRowsLocked 持锁软删执行：逐受害者按完成分流走持锁原语（行路径无效时
// 无文件身份，持锁原语内跳过凭据校验按原语义处置）
func (s *ReplacementService) softDeleteVictimRowsLocked(ctx context.Context, rows []replaceVictimRow, lockedPaths map[string]struct{}) ([]StoreRef, error) {
	victims := make([]StoreRef, 0, len(rows))
	for _, vr := range rows {
		ref := vr.ref
		if ref.FilePath != "" {
			if _, held := lockedPaths[filepath.ToSlash(ref.FilePath)]; !held {
				return victims, fmt.Errorf("受害者路径 %s 不在调用方锁集内（锁范围漂移），拒绝无保护软删", ref.FilePath)
			}
		}
		if vr.completed {
			backupID, err := s.lockedDeleter.DeleteWithBackupSourceLocked(ctx, ref.StoreID, ref.FilePath)
			if err != nil {
				return victims, fmt.Errorf("软删 store(id=%d) 失败: %w", ref.StoreID, err)
			}
			ref.BackupID = backupID
		} else {
			if err := s.lockedDeleter.SoftDeleteAndDiscardFileSourceLocked(ctx, ref.StoreID, ref.FilePath); err != nil {
				return victims, fmt.Errorf("废弃未完成 store(id=%d) 失败: %w", ref.StoreID, err)
			}
		}
		victims = append(victims, ref)
	}
	logger.Log.Infof("[Resource] 替换前置软删完成: 软删 %d 个 store 行", len(victims))
	return victims, nil
}

// softDeleteVictimRowsPlain 无互斥装配的退化软删（自取锁原语内部同样无锁——仅限测试与独立使用）
func (s *ReplacementService) softDeleteVictimRowsPlain(ctx context.Context, rows []replaceVictimRow) ([]StoreRef, error) {
	victims := make([]StoreRef, 0, len(rows))
	for _, row := range rows {
		ref := row.ref
		if row.completed {
			backupID, err := s.replacer.DeleteWithBackup(ctx, ref.StoreID)
			if err != nil {
				return victims, fmt.Errorf("软删 store(id=%d) 失败: %w", ref.StoreID, err)
			}
			ref.BackupID = backupID
		} else {
			if err := s.replacer.SoftDeleteAndDiscardFile(ctx, ref.StoreID); err != nil {
				return victims, fmt.Errorf("废弃未完成 store(id=%d) 失败: %w", ref.StoreID, err)
			}
		}
		victims = append(victims, ref)
	}
	logger.Log.Infof("[Resource] 替换前置软删完成: 软删 %d 个 store 行", len(victims))
	return victims, nil
}

// RestoreReplacedStores 失败回滚复活：复活被替换软删的旧 store 行。
// 清单来源两途（RestoreScope）：WorkID 数据驱动派生（插件任务，同键最新死代圈定）或
// Victims 显式清单（策略任务，执行器在软删成功后登记）。先丢弃 DiscardStoreIDs 清单内的
// 新建行（行+文件+关联，释放其占用的 file_path——file_path 部分唯一索引对活行生效，
// 新代活行在位时复活旧代整批被拒绝），再还原有备份 victim 的文件，批量复活行
// （RestoreByIds 双列同清，顺带清 backup_id），随后清理已还原的备份清单行——
// 行内 backup_id 未清时删清单行会撞 persistent_store.backup_id 外键拒绝；最后重算
// victim 所属资源完整度（替换开始时被重置为未校验，须刷回回滚前状态）。
// 内部失败为 warn-and-continue（与既有回滚链语义一致），方法返回 nil；
// 工作目录未配置时入口拒绝返回 ErrWorkDirNotConfigured（文件还原目标以库根为基准）
func (s *ReplacementService) RestoreReplacedStores(ctx context.Context, scope RestoreScope) error {
	if err := settings.RefuseIfUnconfigured(s.workDir.GetWorkDir(), "resource"); err != nil {
		return err
	}
	s.discardReplacedNewStores(ctx, scope)
	victims, victimResourceIds := s.resolveVictims(ctx, scope)
	if len(victims) == 0 {
		return nil
	}
	logger.Log.Infof("[Resource] 失败回滚: 复活 %d 个被替换 store 行", len(victims))
	reviveIds := make([]int64, 0, len(victims))
	restoredBackups := make([]int64, 0, len(victims))
	for _, ref := range victims {
		// 无备份 victim（未完成行废弃分支）：仅复活，文件缺席交文件监控对账裁决
		if ref.BackupID > 0 && ref.FilePath != "" {
			relPath := ref.FilePath
			storeRegistry.Suppress(relPath)
			targetAbs := filepath.Join(s.workDir.GetWorkDir(), relPath)
			restored, rerr := s.restoreVictimFile(ctx, ref.BackupID, targetAbs)
			storeRegistry.Release(relPath)
			if rerr != nil {
				logger.Log.Warnf("[Resource] 还原 store 文件失败(跳过该行): %v", rerr)
				continue
			}
			if !restored {
				// 补偿不覆盖新代（计划 §6.2 末行）：目标位已有文件（不属于本操作的新代/
				// 他方文件）——不覆盖、不删除，保留备份与现场报告冲突，该行不复活
				logger.Log.Warnf("[Resource] 补偿复原目标位被占用，保留两边文件与备份（该行不复活）: storeId=%d path=%s", ref.StoreID, relPath)
				continue
			}
			restoredBackups = append(restoredBackups, ref.BackupID)
		}
		reviveIds = append(reviveIds, ref.StoreID)
	}
	// 先复活行并清 backup_id（RestoreByIds 双列同清，persistentStore 复原语义），
	// 再删备份——行内引用未清时 DeleteBackup 删清单行会被 persistent_store.backup_id 外键拒绝
	if err := s.storeRows.RestoreByIds(ctx, reviveIds); err != nil {
		logger.Log.Warnf("[Resource] 复活被替换 store 行失败: %v", err)
	}
	for _, backupID := range restoredBackups {
		if derr := s.backups.DeleteBackup(ctx, backupID); derr != nil {
			logger.Log.Warnf("[Resource] 清理已还原备份 %d 失败: %v", backupID, derr)
		}
	}
	for _, resourceId := range victimResourceIds {
		s.recompute.RecomputeResourceComplete(ctx, resourceId)
	}
	return nil
}

// restoreVictimFile 回滚复原单文件（阶段5 补偿纪律）：备份能力支持「目标位空闲才复原」
// 时优先走该入口（目标被占用返回 false 两边文件保留——不覆盖他方新代）；能力不支持时
// 回退 RestoreBackupById 既有语义（测试桩兜底）
func (s *ReplacementService) restoreVictimFile(ctx context.Context, backupID int64, targetAbs string) (bool, error) {
	if tfr, ok := s.backups.(targetFreeRestorer); ok {
		return tfr.RestoreBackupByIdIfTargetFree(ctx, backupID, targetAbs)
	}
	if err := s.backups.RestoreBackupById(ctx, backupID, targetAbs); err != nil {
		return false, err
	}
	return true, nil
}

// discardReplacedNewStores 丢弃替换执行期新建的 store 行（行+磁盘文件+resource_store 关联）：
// 旧代复活前的让位清理。清单由发起方在创建/续接 store 行时登记、控制面合并累积——
// 行已不存在的按已删跳过（HardDelete 对缺失行返回 nil），失败逐行 warn 继续。
// 受害者清单内的行不参与丢弃：续传降级重跑可把早前会话新建的行软删为受害者（同 ID 同现
// 两清单），按受害者处置复活而非丢弃，其保留的挂载关联不受摘除影响
func (s *ReplacementService) discardReplacedNewStores(ctx context.Context, scope RestoreScope) {
	discardIds := scope.DiscardStoreIDs
	if len(discardIds) == 0 || s.assocRemove == nil || s.rowDiscard == nil {
		return
	}
	if len(scope.Victims) > 0 {
		victimSet := make(map[int64]struct{}, len(scope.Victims))
		for _, v := range scope.Victims {
			victimSet[v.StoreID] = struct{}{}
		}
		filtered := make([]int64, 0, len(discardIds))
		for _, id := range discardIds {
			if _, isVictim := victimSet[id]; isVictim {
				continue
			}
			filtered = append(filtered, id)
		}
		discardIds = filtered
	}
	if len(discardIds) == 0 {
		return
	}
	logger.Log.Infof("[Resource] 失败回滚: 丢弃 %d 个替换期新建 store 行", len(discardIds))
	if err := s.assocRemove.DeleteByStoreIds(ctx, discardIds); err != nil {
		logger.Log.Warnf("[Resource] 回滚摘除新建 store 关联失败: %v", err)
	}
	for _, id := range discardIds {
		if _, err := s.rowDiscard.HardDelete(ctx, id, false); err != nil {
			logger.Log.Warnf("[Resource] 回滚丢弃新建 store(id=%d) 失败: %v", id, err)
		}
	}
}

// resolveVictims 按 RestoreScope 清单来源解析 victim 清单与其涉及的 resource ID 集（回滚后完整度重算用）。
// 显式清单途直接采用登记清单；数据驱动途先过作品活性守卫（作品已软删则两代皆留已删态、归回收站作品条目管理）
func (s *ReplacementService) resolveVictims(ctx context.Context, scope RestoreScope) ([]StoreRef, []int64) {
	if len(scope.Victims) > 0 {
		resourceIds := make([]int64, 0)
		seen := make(map[int64]struct{}, len(scope.Victims))
		for _, ref := range scope.Victims {
			if ref.ResourceID > 0 {
				if _, ok := seen[ref.ResourceID]; !ok {
					seen[ref.ResourceID] = struct{}{}
					resourceIds = append(resourceIds, ref.ResourceID)
				}
			}
		}
		return scope.Victims, resourceIds
	}
	if scope.WorkID <= 0 {
		return nil, nil
	}
	if s.workLiveness != nil {
		work, err := s.workLiveness.GetById(ctx, scope.WorkID)
		if err == nil && work == nil {
			logger.Log.Warnf("[Resource] 失败回滚跳过: 作品 %d 已软删，被替换行归回收站作品条目", scope.WorkID)
			return nil, nil
		}
	}
	return s.deriveReplaceVictims(ctx, scope.WorkID, scope.Roles)
}

// replaceVictimKey 替换 victim 派生的挂载键（resource_id + store_type + store_seq，
// 与多轨续传身份、文件名消歧同维度）
type replaceVictimKey struct {
	resourceId int64
	role       string
	seq        int
}

// deriveReplaceVictims 圈定替换 victim：作品资源 × 指定角色集合，按挂载键取最新死代。
// 同时返回 victim 涉及的 resource ID 集（回滚后完整度重算用）。活行残留的键跳过——复活会与残留
// 活行同 file_path 撞部分唯一索引（活行残留仅在新建 store 清理失败的异常态出现）；
// 非替换任务的派生天然为空（新建作品的资源下无软删行）；roles 空集=无 victim
func (s *ReplacementService) deriveReplaceVictims(ctx context.Context, workId int64, roles []string) ([]StoreRef, []int64) {
	resources, err := s.resources.ListByWorkId(ctx, workId)
	if err != nil || len(resources) == 0 {
		return nil, nil
	}
	resourceIds := make([]int64, 0, len(resources))
	for _, res := range resources {
		resourceIds = append(resourceIds, res.GetID())
	}
	assocs, err := s.assocs.ListByResourceIds(ctx, resourceIds)
	if err != nil {
		logger.Log.Warnf("[Resource] 回滚派生查询关联失败: %v", err)
		return nil, nil
	}
	roleSet := make(map[string]struct{}, len(roles))
	for _, r := range roles {
		roleSet[r] = struct{}{}
	}
	storeIds := make([]int64, 0, len(assocs))
	for _, rs := range assocs {
		if rs.StoreID <= 0 {
			continue
		}
		if _, ok := roleSet[rs.StoreType]; !ok {
			continue
		}
		storeIds = append(storeIds, rs.StoreID)
	}
	rows := s.storeRows.ListByIdsIncludeDeleted(ctx, storeIds)
	rowById := make(map[int64]*domain.PersistentStore, len(rows))
	for _, row := range rows {
		rowById[row.GetID()] = row
	}
	type keyState struct {
		hasLive    bool
		newestDead *domain.PersistentStore
	}
	states := make(map[replaceVictimKey]*keyState)
	for _, rs := range assocs {
		if rs.StoreID <= 0 {
			continue
		}
		if _, ok := roleSet[rs.StoreType]; !ok {
			continue
		}
		row := rowById[rs.StoreID]
		if row == nil {
			continue
		}
		key := replaceVictimKey{resourceId: rs.ResourceID, role: rs.StoreType, seq: rs.StoreSeq}
		state := states[key]
		if state == nil {
			state = &keyState{}
			states[key] = state
		}
		if row.DeletedAt == 0 {
			state.hasLive = true
			continue
		}
		if state.newestDead == nil || row.DeletedAt > state.newestDead.DeletedAt {
			state.newestDead = row
		}
	}
	victims := make([]StoreRef, 0, len(states))
	victimResourceIds := make([]int64, 0)
	seenResources := make(map[int64]struct{})
	for key, state := range states {
		if !state.hasLive && state.newestDead != nil {
			var backupID int64
			if state.newestDead.BackupID.Valid {
				backupID = state.newestDead.BackupID.Int64
			}
			victims = append(victims, StoreRef{
				StoreID:    state.newestDead.GetID(),
				ResourceID: key.resourceId,
				BackupID:   backupID,
				FilePath:   state.newestDead.FilePath.String,
			})
			if _, ok := seenResources[key.resourceId]; !ok {
				seenResources[key.resourceId] = struct{}{}
				victimResourceIds = append(victimResourceIds, key.resourceId)
			}
		}
	}
	return victims, victimResourceIds
}
