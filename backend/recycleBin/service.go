package recycleBin

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/library-squirrel/backend/base/logger"
	"github.com/library-squirrel/backend/base/model"
	"github.com/library-squirrel/backend/base/model/dto"
	domain "github.com/library-squirrel/backend/base/model/entity"
	pkgerr "github.com/library-squirrel/backend/error"
	"github.com/library-squirrel/backend/resourceMutation"
	"github.com/library-squirrel/backend/settings"
	"github.com/library-squirrel/backend/shareLock"
	"github.com/library-squirrel/backend/storeRegistry"
	"github.com/library-squirrel/backend/util"

	"gorm.io/gorm"
)

// 错误定义
var (
	ErrRecycleItemNotFound    = &pkgerr.BusinessError{Code: 404, Message: "回收站条目不存在"}
	ErrRecycleStoreNotFound   = &pkgerr.BusinessError{Code: 404, Message: "回收站文件条目不存在"}
	ErrRecycleWorkSetNotFound = &pkgerr.BusinessError{Code: 404, Message: "回收站作品集条目不存在"}
	ErrRestoreConflict        = &pkgerr.BusinessError{Code: 409, Message: "作品复原冲突：该作品已存在，请选择放弃或覆盖"}
	ErrRestoreWorkSetConflict = &pkgerr.BusinessError{Code: 409, Message: "作品集复原冲突：该作品集已存在，请选择放弃或覆盖"}
	// ErrRestoreStoreNoBackup 无备份（外部裁决失效行/备份缺失）不可复原——仅清理态
	ErrRestoreStoreNoBackup = &pkgerr.BusinessError{Code: 409, Message: "该条目无备份，不可复原"}
	// ErrRestoreStoreUnreachable 挂载链断或作品已软删——复原目标作品不可达
	ErrRestoreStoreUnreachable = &pkgerr.BusinessError{Code: 409, Message: "该条目所属作品不可达，不可复原"}
	// ErrRestoreStorePathConflict 还原目标路径被其他资源的活行占用（路径冲突异常态，须人工处理）
	ErrRestoreStorePathConflict = &pkgerr.BusinessError{Code: 409, Message: "还原目标路径被其他资源占用，请先处理该文件"}
)

// WorkRestorer 作品软删/复原能力接口（由 work.Service 实现）
type WorkRestorer interface {
	// GetBySiteAndSiteWorkID 检查 (site_id, site_work_id) 是否已存在活作品，返回已存在作品（nil 表示无冲突）
	GetBySiteAndSiteWorkID(ctx context.Context, siteId int64, siteWorkId string) (*domain.Work, error)
	// SoftDeleteWork 软删除作品（复原"覆盖"分支：占位新作品转入回收站，让出业务键与文件路径）
	SoftDeleteWork(ctx context.Context, workId int64) error
	// GetDeletedWork 按ID获取已软删作品（nil = 非已删条目）
	GetDeletedWork(ctx context.Context, id int64) (*domain.Work, error)
	// RestoreDeletedWork 清软删标志（复原核心，文件还原由本模块编排）
	RestoreDeletedWork(ctx context.Context, id int64) error
	// RestoreWorkStores 复原作品的复活集 store 记录（同键最新死代，清软删标志与 backup_id，文件还原由本模块编排）
	RestoreWorkStores(ctx context.Context, workId int64) error
	// ListWorkStoresIncludeDeleted 取作品的全部 store 记录行（含已删行；彻底删除链按行内 backup_id 定位备份）
	ListWorkStoresIncludeDeleted(ctx context.Context, workId int64) []*domain.PersistentStore
	// ListRevivableWorkStores 取作品的复活集（同键最新死代行；文件还原链按此圈定，避免更早死代备份还原互相覆盖）
	ListRevivableWorkStores(ctx context.Context, workId int64) []*domain.PersistentStore
	// ListDeletedBefore 查询软删时间早于 expireBefore（毫秒时间戳）的已删作品，供 TTL 清理
	ListDeletedBefore(ctx context.Context, expireBefore int64) ([]*domain.Work, error)
	// DeleteWorkAndSurroundingData 物理级联删除（彻底删除链：删 work 谱系行与 store 记录/文件）
	DeleteWorkAndSurroundingData(ctx context.Context, id int64) error
}

// BackupReader 备份消费能力接口（由 backup.Service 实现）。
// 还原与删除统一经备份模块执行——模块内判断记录是否共享实际文件，歧义路径（历史重复组）
// 拒绝消费，调用方不自行拼接备份路径或建立防碰撞逻辑
type BackupReader interface {
	// RestoreBackupById 把清单行 ID 指向的备份文件还原到目标绝对路径
	//（统一还原入口：歧义路径拒绝；源端 backup/ 域操作抑制在实现内登记；
	// 目标端 store/ 白名单抑制仍由调用方登记）
	RestoreBackupById(ctx context.Context, backupId int64, targetAbs string) error
	// DeleteBackup 删除备份的磁盘文件与清单行（文件缺失容忍；真实删除失败不删记录并返回错误）
	DeleteBackup(ctx context.Context, id int64) error
	// DeleteBackupFile 仅删除备份的磁盘文件（清单行不动；文件缺失容忍，真实删除失败返回错误）——
	// 删除流「先文件后记录」两阶段的 Phase A
	DeleteBackupFile(ctx context.Context, id int64) error
	// DeleteBackupRecord 仅删除备份清单行（不动磁盘文件）——删除流「先文件后记录」两阶段的 Phase B 记录侧
	DeleteBackupRecord(ctx context.Context, id int64) error
}

// WorkSetRestorer 作品集软删/复原能力接口（由 workSet.Service 实现）
type WorkSetRestorer interface {
	// GetDeletedWorkSet 按ID获取已软删作品集（nil = 非已删条目）
	GetDeletedWorkSet(ctx context.Context, id int64) (*domain.WorkSet, error)
	// GetBySiteAndSiteWorkSetID 查业务键 (site_id, site_work_set_id) 的活作品集（复原冲突检测；
	// 无占位时返回 gorm.ErrRecordNotFound）
	GetBySiteAndSiteWorkSetID(ctx context.Context, siteId int64, siteWorkSetId string) (*domain.WorkSet, error)
	// SoftDeleteWorkSet 软删除作品集（复原"覆盖"分支：占位新作品集转入回收站，让出业务键）
	SoftDeleteWorkSet(ctx context.Context, id int64) error
	// RestoreDeletedWorkSet 清软删标志（复原核心；关联行保留，一条 UPDATE 即全恢复）
	RestoreDeletedWorkSet(ctx context.Context, id int64) error
	// DeleteWorkSetAndAssociations 物理级联删除（彻底删除链：作品集行 + 成员关联 + 父子关联双向）
	DeleteWorkSetAndAssociations(ctx context.Context, id int64) error
	// ListDeletedBefore 查询软删时间早于 expireBefore（毫秒时间戳）的已删作品集，供 TTL 清理
	ListDeletedBefore(ctx context.Context, expireBefore int64) ([]*domain.WorkSet, error)
}

// RecycleWorkSetQuerier 回收站作品集条目查询接口（由 search.Service 实现；作品集域平铺条件体系）
type RecycleWorkSetQuerier interface {
	// QueryRecycleWorkSetPage 分页查询回收站作品集条目（work_set 已删行）
	QueryRecycleWorkSetPage(ctx context.Context, page, pageSize int, query *dto.RecycleWorkSetPageQuery) (*model.Page[dto.RecycleWorkSetDTO], error)
}

// RecycleWorkQuerier 回收站作品查询接口（由 search.Service 实现；条件体系复用作品搜索 SearchCondition）
type RecycleWorkQuerier interface {
	// QueryRecycleWorkPage 分页查询回收站作品（work 已删行）
	QueryRecycleWorkPage(ctx context.Context, page, pageSize int, conditions []*dto.SearchCondition, sortField string, sortDesc bool) (*model.Page[dto.RecycleWorkDTO], error)
}

// RecycleStoreQuerier 回收站文件条目查询接口（由 search.Service 实现；文件域条件体系见 RecycleStorePageQuery）
type RecycleStoreQuerier interface {
	// QueryRecycleStorePage 分页查询回收站文件条目（persistent_store 已删行，非「作品已删」聚合形态）
	QueryRecycleStorePage(ctx context.Context, page, pageSize int, query *dto.RecycleStorePageQuery) (*model.Page[dto.RecycleStoreDTO], error)
	// ListRecycleStoreIdsDeletedBefore 圈定删除时间早于 expireBefore 的文件条目 ID（TTL 清理；
	// 与列表查询同谓词，「作品已删」聚合行不被圈定）
	ListRecycleStoreIdsDeletedBefore(ctx context.Context, expireBefore int64) ([]int64, error)
	// GetRecycleStoreMount 查询单个 store 行的挂载身份与作品活性（复原置换链）
	GetRecycleStoreMount(ctx context.Context, storeId int64) (*dto.StoreMountDTO, error)
	// GetAliveStoreIdByKey 查挂载键 (resource_id, store_type, store_seq) 下的活行 store ID（无则 0）
	GetAliveStoreIdByKey(ctx context.Context, resourceId int64, storeType string, storeSeq int) (int64, error)
}

// StoreCleaner store 行清理能力接口（由 persistentStore.Service 实现）
type StoreCleaner interface {
	// GetDeletedStore 按 ID 获取已软删记录行（nil = 行不存在或非已删态）
	GetDeletedStore(ctx context.Context, id int64) (*domain.PersistentStore, error)
	// CleanupFile 尽力删行 file_path 指向的磁盘文件（扑空容忍；操作抑制登记）
	CleanupFile(relPath string)
	// CleanupFileResult 删行 file_path 指向的磁盘文件并返回真实失败（扑空容忍返回 nil）——「先文件后记录」Phase A
	CleanupFileResult(relPath string) error
	// DeleteUnscopedByIds 批量物理删行（目标为已软删行）
	DeleteUnscopedByIds(ctx context.Context, ids []int64) error
}

// StoreAssociationCleaner resource_store 关联行清理能力接口（由 resource 的 ResourceStoreRepository 实现）
type StoreAssociationCleaner interface {
	// DeleteByStoreIds 按 store ID 集合物理删除 resource_store 关联行
	DeleteByStoreIds(ctx context.Context, storeIds []int64) error
}

// Transactor 事务执行器接口
type Transactor interface {
	ExecInTransaction(ctx context.Context, fn func(ctx context.Context) error) error
}

// StoreRestorer store 行复原置换能力接口（由 persistentStore.Service 实现；版本回滚置换链）
type StoreRestorer interface {
	// GetById 按 ID 查活行记录行（置换对象完成态分派用；nil = 行不存在或已删）
	GetById(ctx context.Context, id int64) (*domain.PersistentStore, error)
	// GetByFilePath 按路径查活行记录行（置换的路径占位检测；nil = 无活行占位）
	GetByFilePath(ctx context.Context, filePath string) (*domain.PersistentStore, error)
	// DeleteWithBackup 删除 store 文件（移入 backup 建保管清单行并写行内 backup_id，记录随软删）
	DeleteWithBackup(ctx context.Context, id int64) (int64, error)
	// SoftDeleteAndDiscardFile 软删记录并废弃其文件（未完成占位行分支：partial 文件不入备份）
	SoftDeleteAndDiscardFile(ctx context.Context, id int64) error
	// RestoreByIds 批量复活记录（清软删标志与 backup_id；文件还原回 store/ 后调用）
	RestoreByIds(ctx context.Context, ids []int64) error
}

// ResourceRecomputer 资源完整度重算（由 resource.Service 实现；复原置换改变角色构成后刷新）
type ResourceRecomputer interface {
	RecomputeResourceComplete(ctx context.Context, resourceId int64)
}

// RecycleBinSettingsProvider 回收站设置提供者接口（由 settings.Service 实现）
type RecycleBinSettingsProvider interface {
	// GetRecycleBinSettings 获取回收站自动清理设置（启用标志、保留天数）
	GetRecycleBinSettings() (enabled bool, retentionDays int)
}

// WorkLockChecker 作品锁查询（由 shareLock.ShareLockRegistry 实现）。复原置换与覆盖转移
// 会移走作品的活行 store 文件，作品正被分享拉取持有时在途拉取会读到源文件消失，须前置拒绝
type WorkLockChecker interface {
	IsLocked(ctx context.Context, workID int64) bool
}

// ResourceWorkReader resource 行查询（由 resource.Service 实现）。文件条目复原置换链的
// 活行挂载键只有 resource 维度，锁按作品粒度，须反查所属作品
type ResourceWorkReader interface {
	GetById(ctx context.Context, resourceId int64) (*domain.Resource, error)
}

// MutationLocks 资源变更共享互斥（阶段5 接线，resourceMutation.Mutex 实现，经
// SetMutationProtection 注入；SERVICE_DEPENDENCY_VIA_INTERFACE）。复原/彻底删除在键集
// 预读之后、首个文件/行动作之前取得 作品复合键+文件键 的整体互斥（多键规范化排序获取，
// 与下载/导入提交窗、作品软删、合并同一单例——同一作品/路径的变更依次执行）。nil=未装配
// 退化无互斥（仅限测试与独立使用，生产装配必须注入）
type MutationLocks interface {
	Acquire(ctx context.Context, keys ...string) (*resourceMutation.Guard, error)
}

// WorkLockKeyResolver 作品复合锁键解析（work.Service.WorkLockKeyOf 经 app.go 适配注入；
// 空串=复合键缺失，无作品维度互斥面，文件键仍承载保护）
type WorkLockKeyResolver interface {
	WorkLockKeyForWork(ctx context.Context, workId int64) (string, error)
}

// WorkLockedSoftDeleter 持锁软删作品（work.Service 实现，SetMutationProtection 注入）：
// 复原覆盖转移在外层互斥内软删占位作品的凭据传递入口（锁不可重入）
type WorkLockedSoftDeleter interface {
	SoftDeleteWorkSourceLocked(ctx context.Context, workId int64, lockedFilePaths []string) error
}

// StoreLockedDeleter 持锁软删原语（persistentStore.Service 实现，SetMutationProtection
// 注入）：置换在外层互斥内的凭据传递入口（锁不可重入，自取锁原语会自我等待）
type StoreLockedDeleter interface {
	DeleteWithBackupSourceLocked(ctx context.Context, id int64, lockedRelPath string) (int64, error)
	SoftDeleteAndDiscardFileSourceLocked(ctx context.Context, id int64, lockedRelPath string) error
}

// Service 回收站服务（软删除模型：作品条目 = work 已删行聚合其内；文件条目 = persistent_store
// 已删行且非「作品已删」聚合形态——work 不可达（离链孤儿自愈落入）或 work 存活（MarkInvalid 失效行、
// J' 替换/merge 软删残留），条目单位是 store 行、TTL 按行自身 deleted_at）
type Service struct {
	workRestorer          WorkRestorer
	backupReader          BackupReader
	recycleQuerier        RecycleWorkQuerier
	storeQuerier          RecycleStoreQuerier
	storeCleaner          StoreCleaner
	storeRestorer         StoreRestorer
	resourceRecomputer    ResourceRecomputer
	settingsReader        RecycleBinSettingsProvider
	workDirGetter         func() string // 每次调用获取最新 workDir（文件还原拼绝对路径用）
	workSetRestorer       WorkSetRestorer
	recycleWorkSetQuerier RecycleWorkSetQuerier
	transactor            Transactor
	storeAssocCleaner     StoreAssociationCleaner
	workLock              WorkLockChecker    // 复原置换/覆盖转移前置作品锁守卫
	resourceWorkReader    ResourceWorkReader // 活行挂载键反查所属作品（作品锁按作品粒度）
	// 阶段5 交叉入口保护（SetMutationProtection 注入；nil 退化无互斥，仅限测试）
	mutationLocks   MutationLocks
	workKeyResolver WorkLockKeyResolver
	workSoftDeleter WorkLockedSoftDeleter
	storeLockedDel  StoreLockedDeleter
	stopCh          chan struct{}
}

// NewService 创建回收站服务
func NewService(workRestorer WorkRestorer, backupReader BackupReader, recycleQuerier RecycleWorkQuerier, storeQuerier RecycleStoreQuerier, storeCleaner StoreCleaner, storeRestorer StoreRestorer, resourceRecomputer ResourceRecomputer, settingsReader RecycleBinSettingsProvider, workDirGetter func() string, workSetRestorer WorkSetRestorer, recycleWorkSetQuerier RecycleWorkSetQuerier, transactor Transactor, storeAssocCleaner StoreAssociationCleaner, workLock WorkLockChecker, resourceWorkReader ResourceWorkReader) *Service {
	return &Service{
		workRestorer:          workRestorer,
		backupReader:          backupReader,
		recycleQuerier:        recycleQuerier,
		storeQuerier:          storeQuerier,
		storeCleaner:          storeCleaner,
		storeRestorer:         storeRestorer,
		resourceRecomputer:    resourceRecomputer,
		settingsReader:        settingsReader,
		workDirGetter:         workDirGetter,
		workSetRestorer:       workSetRestorer,
		recycleWorkSetQuerier: recycleWorkSetQuerier,
		transactor:            transactor,
		storeAssocCleaner:     storeAssocCleaner,
		workLock:              workLock,
		resourceWorkReader:    resourceWorkReader,
		stopCh:                make(chan struct{}),
	}
}

// SetMutationProtection 注入阶段5 交叉入口保护（app.go 装配调用）：共享互斥、作品复合锁键
// 解析、持锁软删作品与持锁软删原语。任一为 nil 退化无互斥（仅限测试与独立使用）
func (s *Service) SetMutationProtection(locks MutationLocks, keyResolver WorkLockKeyResolver,
	workSoftDeleter WorkLockedSoftDeleter, storeLockedDeleter StoreLockedDeleter) {
	s.mutationLocks = locks
	s.workKeyResolver = keyResolver
	s.workSoftDeleter = workSoftDeleter
	s.storeLockedDel = storeLockedDeleter
}

// acquireScope 组装并整体获取互斥键集（阶段5）：作品复合键 + 文件键多键一次申请
// （NormalizeKeys 排序去重防死锁；锁等待期间不持数据库连接——database.md 单写池纪律）。
// 互斥未装配或键集为空返回 nil 凭据（退化无互斥链）
func (s *Service) acquireScope(ctx context.Context, workKeys []string, filePaths []string) (*resourceMutation.Guard, error) {
	if s.mutationLocks == nil {
		return nil, nil
	}
	keys := make([]string, 0, len(workKeys)+len(filePaths))
	keys = append(keys, workKeys...)
	workDir := s.workDirGetter()
	for _, p := range filePaths {
		if p != "" {
			keys = append(keys, resourceMutation.FileLockKey(workDir, p))
		}
	}
	if len(resourceMutation.NormalizeKeys(keys)) == 0 {
		return nil, nil
	}
	guard, err := s.mutationLocks.Acquire(ctx, keys...)
	if err != nil {
		return nil, fmt.Errorf("回收站操作等待资源互斥失败: %w", err)
	}
	return guard, nil
}

// workKeyOf 作品复合锁键（解析失败不阻断——键缺失退化为纯文件键保护）
func (s *Service) workKeyOf(ctx context.Context, workId int64) string {
	if s.workKeyResolver == nil {
		return ""
	}
	key, err := s.workKeyResolver.WorkLockKeyForWork(ctx, workId)
	if err != nil {
		logger.Log.Warnf("[RecycleBin] 作品复合锁键解析失败（退化为文件键保护）: workId=%d %v", workId, err)
		return ""
	}
	return key
}

// storePathOf 已删 store 行的文件相对路径（互斥键圈定面；无路径返回空集语义）
func storePathOf(st *domain.PersistentStore) []string {
	if st == nil || !st.FilePath.Valid || st.FilePath.String == "" {
		return nil
	}
	return []string{st.FilePath.String}
}

// liveStoreFilePaths 收集作品活行 store 的文件相对路径（覆盖转移占位作品的让位文件键圈定；
// 行读取异常返回空集——键缺失退化为纯作品键保护）
func (s *Service) liveStoreFilePaths(ctx context.Context, workId int64) []string {
	rows := s.workRestorer.ListWorkStoresIncludeDeleted(ctx, workId)
	paths := make([]string, 0, len(rows))
	for _, row := range rows {
		if row.DeletedAt == 0 && row.FilePath.Valid && row.FilePath.String != "" {
			paths = append(paths, row.FilePath.String)
		}
	}
	return paths
}

// PageWorks 分页查询回收站作品条目（转发作品搜索查询链）
// conditions 条件体系与作品搜索一致（作者/标签/站点/时间范围）；sortBy: createTime | 空=deleteTime
func (s *Service) PageWorks(ctx context.Context, page int, pageSize int, conditions []*dto.SearchCondition, sortBy string, sortOrder string) (*model.Page[dto.RecycleWorkDTO], error) {
	sortField := "deleted_at"
	if sortBy == "createTime" {
		sortField = "create_time"
	}
	sortDesc := sortOrder != "asc"
	result, err := s.recycleQuerier.QueryRecycleWorkPage(ctx, page, pageSize, conditions, sortField, sortDesc)
	if err != nil {
		return nil, err
	}
	s.fillExpireDaysLeft(result)
	return result, nil
}

// PageStores 分页查询回收站文件条目（persistent_store 已删行，非「作品已删」聚合形态；
// 文件域条件体系见 RecycleStorePageQuery）
func (s *Service) PageStores(ctx context.Context, page int, pageSize int, query *dto.RecycleStorePageQuery) (*model.Page[dto.RecycleStoreDTO], error) {
	result, err := s.storeQuerier.QueryRecycleStorePage(ctx, page, pageSize, query)
	if err != nil {
		return nil, err
	}
	s.fillStoreExpireDaysLeft(result)
	return result, nil
}

// PageWorkSets 分页查询回收站作品集条目（work_set 已删行；作品集域平铺条件体系见 RecycleWorkSetPageQuery）
func (s *Service) PageWorkSets(ctx context.Context, page int, pageSize int, query *dto.RecycleWorkSetPageQuery) (*model.Page[dto.RecycleWorkSetDTO], error) {
	result, err := s.recycleWorkSetQuerier.QueryRecycleWorkSetPage(ctx, page, pageSize, query)
	if err != nil {
		return nil, err
	}
	s.fillWorkSetExpireDaysLeft(result)
	return result, nil
}

// computeExpireDaysLeft 按 TTL 设置计算距自动清理的剩余整天数（向上取整、负值归 0；未启用时 null）
func (s *Service) computeExpireDaysLeft(deleteTime int64) *int {
	enabled, retentionDays := s.settingsReader.GetRecycleBinSettings()
	if !enabled || retentionDays <= 0 {
		return nil
	}
	now := util.GetCurrentTimestamp()
	retentionMillis := int64(retentionDays) * 24 * 60 * 60 * 1000
	daysLeft := max(int(retentionMillis-(now-deleteTime)+24*60*60*1000-1)/(24*60*60*1000), 0)
	return &daysLeft
}

// fillExpireDaysLeft 作品条目的 TTL 剩余天数填充
func (s *Service) fillExpireDaysLeft(result *model.Page[dto.RecycleWorkDTO]) {
	for _, item := range result.Data {
		item.ExpireDaysLeft = s.computeExpireDaysLeft(item.DeleteTime)
	}
}

// fillStoreExpireDaysLeft 文件条目的 TTL 剩余天数填充（与作品条目共享保留期设置，按行自身删除时间计）
func (s *Service) fillStoreExpireDaysLeft(result *model.Page[dto.RecycleStoreDTO]) {
	for _, item := range result.Data {
		item.ExpireDaysLeft = s.computeExpireDaysLeft(item.DeleteTime)
	}
}

// fillWorkSetExpireDaysLeft 作品集条目的 TTL 剩余天数填充（共享保留期设置）
func (s *Service) fillWorkSetExpireDaysLeft(result *model.Page[dto.RecycleWorkSetDTO]) {
	for _, item := range result.Data {
		item.ExpireDaysLeft = s.computeExpireDaysLeft(item.DeleteTime)
	}
}

// RestoreWork 复原已软删作品
// overwrite: 检测到 (site_id, site_work_id) 被活作品占位时是否覆盖（占位作品转入回收站）
// 冲突且 overwrite=false 时返回 ErrRestoreConflict
func (s *Service) RestoreWork(ctx context.Context, workId int64, overwrite bool) (int64, error) {
	// 文件还原目标路径以库根为基准，未配置即整体拒绝（restoreWorkFiles 对单文件失败仅告警续走，
	// 拒绝须在入口收口）
	if err := settings.RefuseIfUnconfigured(s.workDirGetter(), "recycleBin"); err != nil {
		return 0, err
	}
	// 1. 校验为已删条目（预检；互斥建立后锁内重验——条目可能在预读与取锁之间被他方处置）
	work, err := s.workRestorer.GetDeletedWork(ctx, workId)
	if err != nil {
		return 0, err
	}
	if work == nil {
		return 0, ErrRecycleItemNotFound
	}

	// 2. 锁键圈定（预读，不改状态）：复活集还原目标路径 + 覆盖转移占位作品的让位文件路径。
	// 占位预检仅取身份用于键圈定，权威判定在锁内重读（§6.2「补偿不覆盖新代」同款纪律）
	revivable := s.workRestorer.ListRevivableWorkStores(ctx, workId)
	revivablePaths := make([]string, 0, len(revivable))
	for _, st := range revivable {
		if st.FilePath.Valid && st.FilePath.String != "" {
			revivablePaths = append(revivablePaths, st.FilePath.String)
		}
	}
	occupyPaths := []string(nil)
	occupyingPreID := int64(0)
	if work.SiteID.Valid && work.SiteWorkID.Valid {
		existing, err := s.workRestorer.GetBySiteAndSiteWorkID(ctx, work.SiteID.Int64, work.SiteWorkID.String)
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return 0, err
		}
		if existing != nil && existing.GetID() != workId {
			if !overwrite {
				return 0, ErrRestoreConflict
			}
			// 覆盖转移会把占位作品的活行 store 文件移入 backup，作品正被分享拉取持有
			// 时在途拉取会读到源文件消失，前置拒绝（用户知情强制解锁后重试）
			if s.workLock.IsLocked(ctx, existing.GetID()) {
				logger.Log.Infof("[RecycleBin] 复原覆盖转移被作品锁拒绝: 占位作品 %d 正被分享拉取持有", existing.GetID())
				return 0, shareLock.ErrWorkLocked
			}
			occupyingPreID = existing.GetID()
			occupyPaths = s.liveStoreFilePaths(ctx, occupyingPreID)
		}
	}

	// 3. 阶段5 互斥：作品复合键（占位作品与目标同业务键——一把键串行同键全部变更）+
	// 受害文件键整体获取（锁等待期间不持数据库连接）
	workKey := s.workKeyOf(ctx, workId)
	guard, lerr := s.acquireScope(ctx, []string{workKey}, append(append([]string{}, revivablePaths...), occupyPaths...))
	if lerr != nil {
		return 0, lerr
	}
	if guard != nil {
		defer guard.Release()
	}
	// 锁内重验：目标仍为已删条目（预读与取锁之间被他方复原/彻底删除则可判定拒绝）
	work, err = s.workRestorer.GetDeletedWork(ctx, workId)
	if err != nil {
		return 0, err
	}
	if work == nil {
		return 0, ErrRecycleItemNotFound
	}

	// 4. 冲突检测（锁内权威判定）：业务键占位关系重读；占位漂移（不同于键圈定所用的预读
	// 占位——互斥键可能缺让位文件面）保守拒绝，用户重试即按新占位重新圈定
	var occupying *domain.Work
	if work.SiteID.Valid && work.SiteWorkID.Valid {
		existing, err := s.workRestorer.GetBySiteAndSiteWorkID(ctx, work.SiteID.Int64, work.SiteWorkID.String)
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return 0, err
		}
		if existing != nil && existing.GetID() != workId {
			if !overwrite {
				return 0, ErrRestoreConflict
			}
			if occupyingPreID != 0 && existing.GetID() != occupyingPreID {
				return 0, ErrRestoreConflict
			}
			occupying = existing
		}
	}

	// 5. 覆盖：占位新作品转入回收站（文件移 backup 让出 store/ 路径、业务键释放），反悔可再
	// 复原。外层互斥在位走持锁凭据（锁不可重入）；互斥未装配退化普通入口
	if occupying != nil {
		var serr error
		if s.workSoftDeleter != nil {
			serr = s.workSoftDeleter.SoftDeleteWorkSourceLocked(ctx, occupying.GetID(), occupyPaths)
		} else {
			serr = s.workRestorer.SoftDeleteWork(ctx, occupying.GetID())
		}
		if serr != nil {
			return 0, fmt.Errorf("覆盖转移冲突作品失败: %w", serr)
		}
	}

	// 6. [事务外] 文件还原（backup → store/ 原路径；缺文件警告后继续=部分复原）
	restoredBackups, err := s.restoreWorkFiles(ctx, workId)
	if err != nil {
		return 0, err
	}

	// 7. 复活 store 记录（复活集=同键最新死代）+ 清作品软删标志（从属行从未离开，仅状态复位）
	if err := s.workRestorer.RestoreWorkStores(ctx, workId); err != nil {
		return 0, err
	}
	if err := s.workRestorer.RestoreDeletedWork(ctx, workId); err != nil {
		return 0, err
	}

	// 8. 清理已还原的备份清单行——RestoreWorkStores 已清 store 行 backup_id，外键放行；
	// 先删备份会撞 persistent_store.backup_id 外键拒绝（与 RestoreReplacedStores 同因）。
	// 失败残余清单行由无主治理兜底
	for _, backupID := range restoredBackups {
		if derr := s.backupReader.DeleteBackup(ctx, backupID); derr != nil {
			logger.Log.Warnf("清理已还原备份 %d 失败: %v", backupID, derr)
		}
	}
	return workId, nil
}

// restoreWorkFiles 还原作品复活集的备份文件（backup → store/ 原路径），返回已还原的备份行 ID。
// 备份清单行删除不在此处——store 行 backup_id 未清时删清单行会被 persistent_store.backup_id
// 外键拒绝（与 RestoreReplacedStores 同因），由 RestoreWork 在复活清引用后执行。
// 复活集=同键最新死代（与 RestoreWorkStores 共用派生）——更早死代的备份不动，避免同路径多代
// 文件还原互相覆盖；备份按行内 backup_id 定位（与作品经 store 行精确圈定，同路径多代互不干扰）；
// 目标路径在 store/ 监控白名单内，逐文件登记操作抑制避免还原写入被 fsmonitor 误报
func (s *Service) restoreWorkFiles(ctx context.Context, workId int64) ([]int64, error) {
	stores := s.workRestorer.ListRevivableWorkStores(ctx, workId)
	restored := make([]int64, 0, len(stores))
	for _, st := range stores {
		if !st.BackupID.Valid || !st.FilePath.Valid {
			// 无备份行（外部删除失效或备份失败残留）无文件可还原
			continue
		}
		relPath := st.FilePath.String
		storeRegistry.Suppress(relPath)
		targetAbs := filepath.Join(s.workDirGetter(), relPath)
		err := s.backupReader.RestoreBackupById(ctx, st.BackupID.Int64, targetAbs)
		storeRegistry.Release(relPath)
		if err != nil {
			logger.Log.Warnf("还原作品 %d 备份文件失败（跳过继续，部分复原）: %v", workId, err)
			continue
		}
		restored = append(restored, st.BackupID.Int64)
	}
	return restored, nil
}

// PurgeWork 彻底删除回收站作品条目（不可恢复）
// 物理级联删 work 谱系行 + store 记录行 + 按行内 backup_id 清理备份磁盘文件与清单行
func (s *Service) PurgeWork(ctx context.Context, workId int64) error {
	// 1. 校验为已删条目（预检）
	work, err := s.workRestorer.GetDeletedWork(ctx, workId)
	if err != nil {
		return err
	}
	if work == nil {
		return ErrRecycleItemNotFound
	}

	// 2. 级联前收集 store 行与行内 backup_id（物理级联会删行，之后无处可查）
	stores := s.workRestorer.ListWorkStoresIncludeDeleted(ctx, workId)
	backupIds := make([]int64, 0, len(stores))
	filePaths := make([]string, 0, len(stores))
	for _, st := range stores {
		if st.BackupID.Valid {
			backupIds = append(backupIds, st.BackupID.Int64)
		}
		if st.FilePath.Valid && st.FilePath.String != "" {
			filePaths = append(filePaths, st.FilePath.String)
		}
	}

	// 阶段5 互斥：作品复合键 + 全部文件键（store 路径面）整体获取——与并发的复原/置换对
	// 同一作品/路径的变更串行（复原会还原文件、复活行，purge 在无互斥下与其交错会「删掉
	// 刚复原的文件/复活中的行」）。锁内重验条目仍为已删（§6.2：现场已变不覆盖、报告冲突）
	workKey := s.workKeyOf(ctx, workId)
	guard, lerr := s.acquireScope(ctx, []string{workKey}, filePaths)
	if lerr != nil {
		return lerr
	}
	if guard != nil {
		defer guard.Release()
	}
	work, err = s.workRestorer.GetDeletedWork(ctx, workId)
	if err != nil {
		return err
	}
	if work == nil {
		return ErrRecycleItemNotFound
	}

	// 3. Phase A 先删文件（store 行 file_path + 行内备份文件）：任一真实失败即返回、记录未动——
	// 文件删不动就删记录会制造「记录消失、文件残留」的孤儿（RECORD_STATE_TRUTHFUL），
	// 由调用方询问用户仅删记录（PurgeWorkRecords）或放弃。软删正常流文件已移 backup/，
	// store/ 原路径扑空无害；软删移入失败的历史残迹文件随行清除
	for _, st := range stores {
		if st.FilePath.Valid && st.FilePath.String != "" {
			if err := s.storeCleaner.CleanupFileResult(st.FilePath.String); err != nil {
				return fmt.Errorf("文件删除失败（记录已保留）: %w", err)
			}
		}
	}
	for _, backupId := range backupIds {
		if err := s.backupReader.DeleteBackupFile(ctx, backupId); err != nil {
			return fmt.Errorf("文件删除失败（记录已保留）: %w", err)
		}
	}

	// 4. Phase B 物理级联删除（事务内删 work 谱系行与 store 记录行）并消费式删备份记录（文件已在 Phase A 删除）
	if err := s.workRestorer.DeleteWorkAndSurroundingData(ctx, workId); err != nil {
		return fmt.Errorf("物理删除作品数据失败: %w", err)
	}
	for _, backupId := range backupIds {
		if err := s.backupReader.DeleteBackupRecord(ctx, backupId); err != nil {
			return fmt.Errorf("清理备份 %d 失败: %w", backupId, err)
		}
	}
	return nil
}

// PurgeWorkRecords 仅删除回收站作品条目记录（不动磁盘文件）——文件删除失败后用户明确选择
// 「仅删记录」的降级路径（PurgeWork 的 Phase A 已保留记录）；文件残留在磁盘由用户自行处理
func (s *Service) PurgeWorkRecords(ctx context.Context, workId int64) error {
	work, err := s.workRestorer.GetDeletedWork(ctx, workId)
	if err != nil {
		return err
	}
	if work == nil {
		return ErrRecycleItemNotFound
	}
	stores := s.workRestorer.ListWorkStoresIncludeDeleted(ctx, workId)
	backupIds := make([]int64, 0, len(stores))
	filePaths := make([]string, 0, len(stores))
	for _, st := range stores {
		if st.BackupID.Valid {
			backupIds = append(backupIds, st.BackupID.Int64)
		}
		if st.FilePath.Valid && st.FilePath.String != "" {
			filePaths = append(filePaths, st.FilePath.String)
		}
	}
	// 阶段5 互斥：仅删记录仍须与复原串行（复原复活行与记录删除交错会「记录已删、行又复活」
	// 的悬空复活）；锁内重验条目仍为已删
	workKey := s.workKeyOf(ctx, workId)
	guard, lerr := s.acquireScope(ctx, []string{workKey}, filePaths)
	if lerr != nil {
		return lerr
	}
	if guard != nil {
		defer guard.Release()
	}
	work, err = s.workRestorer.GetDeletedWork(ctx, workId)
	if err != nil {
		return err
	}
	if work == nil {
		return ErrRecycleItemNotFound
	}
	if err := s.workRestorer.DeleteWorkAndSurroundingData(ctx, workId); err != nil {
		return fmt.Errorf("物理删除作品数据失败: %w", err)
	}
	for _, backupId := range backupIds {
		if err := s.backupReader.DeleteBackupRecord(ctx, backupId); err != nil {
			return fmt.Errorf("清理备份 %d 失败: %w", backupId, err)
		}
	}
	return nil
}

// PurgeStore 彻底删除回收站文件条目（不可恢复，条目单位=store 行）
// 尽力删行内 file_path 指向的文件 + 事务内摘 resource_store 关联并物理删行 + 按行内 backup_id
// 消费式删备份（终态清理义务，不产生「删行不清备份」的通路；失败模式=无主备份由治理兜底，与 PurgeWork 同族）
func (s *Service) PurgeStore(ctx context.Context, storeId int64) error {
	// 1. 校验为已删条目（预检）
	st, err := s.storeCleaner.GetDeletedStore(ctx, storeId)
	if err != nil {
		return err
	}
	if st == nil {
		return ErrRecycleStoreNotFound
	}

	// 阶段5 互斥：行文件路径键整体获取——与并发的文件条目复原置换（同路径键）、下载/导入
	// 提交窗（同路径目标/受害者键）串行；锁内重验条目仍为已删
	guard, lerr := s.acquireScope(ctx, nil, storePathOf(st))
	if lerr != nil {
		return lerr
	}
	if guard != nil {
		defer guard.Release()
	}
	st, err = s.storeCleaner.GetDeletedStore(ctx, storeId)
	if err != nil {
		return err
	}
	if st == nil {
		return ErrRecycleStoreNotFound
	}

	// 2. Phase A 先删文件（store 行 file_path + 行内备份文件）：任一真实失败即返回、记录未动——
	// 文件删不动就删记录会制造「记录消失、文件残留」的孤儿（RECORD_STATE_TRUTHFUL），
	// 由调用方询问用户仅删记录（PurgeStoreRecords）或放弃。正常软删行文件已移 backup/ 或已离场
	// （扑空无害）；file_path 指向 backup/ 域的历史残迹行文件随行清除
	if st.FilePath.Valid && st.FilePath.String != "" {
		if err := s.storeCleaner.CleanupFileResult(st.FilePath.String); err != nil {
			return fmt.Errorf("文件删除失败（记录已保留）: %w", err)
		}
	}
	if st.BackupID.Valid {
		if err := s.backupReader.DeleteBackupFile(ctx, st.BackupID.Int64); err != nil {
			return fmt.Errorf("文件删除失败（记录已保留）: %w", err)
		}
	}

	// 3. Phase B 事务内摘除指向该行的 resource_store 关联并物理删行（外键强制下关联未摘即删行被拒）
	if err := s.transactor.ExecInTransaction(ctx, func(txCtx context.Context) error {
		if err := s.storeAssocCleaner.DeleteByStoreIds(txCtx, []int64{storeId}); err != nil {
			return fmt.Errorf("摘除 store 关联失败: %w", err)
		}
		if err := s.storeCleaner.DeleteUnscopedByIds(txCtx, []int64{storeId}); err != nil {
			return fmt.Errorf("物理删除 store 记录失败: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}

	// 4. Phase B 消费式清理行内引用的备份记录（文件已在 Phase A 删除）
	if st.BackupID.Valid {
		if err := s.backupReader.DeleteBackupRecord(ctx, st.BackupID.Int64); err != nil {
			return fmt.Errorf("清理备份 %d 失败: %w", st.BackupID.Int64, err)
		}
	}
	return nil
}

// PurgeStoreRecords 仅删除回收站文件条目记录（不动磁盘文件）——文件删除失败后用户明确选择
// 「仅删记录」的降级路径（PurgeStore 的 Phase A 已保留记录）；文件残留在磁盘由用户自行处理
func (s *Service) PurgeStoreRecords(ctx context.Context, storeId int64) error {
	st, err := s.storeCleaner.GetDeletedStore(ctx, storeId)
	if err != nil {
		return err
	}
	if st == nil {
		return ErrRecycleStoreNotFound
	}
	// 阶段5 互斥：仅删记录仍须与文件条目复原置换串行（同路径键）；锁内重验条目仍为已删
	guard, lerr := s.acquireScope(ctx, nil, storePathOf(st))
	if lerr != nil {
		return lerr
	}
	if guard != nil {
		defer guard.Release()
	}
	st, err = s.storeCleaner.GetDeletedStore(ctx, storeId)
	if err != nil {
		return err
	}
	if st == nil {
		return ErrRecycleStoreNotFound
	}
	if err := s.transactor.ExecInTransaction(ctx, func(txCtx context.Context) error {
		if err := s.storeAssocCleaner.DeleteByStoreIds(txCtx, []int64{storeId}); err != nil {
			return fmt.Errorf("摘除 store 关联失败: %w", err)
		}
		if err := s.storeCleaner.DeleteUnscopedByIds(txCtx, []int64{storeId}); err != nil {
			return fmt.Errorf("物理删除 store 记录失败: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}
	if st.BackupID.Valid {
		if err := s.backupReader.DeleteBackupRecord(ctx, st.BackupID.Int64); err != nil {
			return fmt.Errorf("清理备份 %d 失败: %w", st.BackupID.Int64, err)
		}
	}
	return nil
}

// RestoreStore 复原文件条目（版本回滚置换：行内备份还原为当前版本，被置换的当前活行转入回收站，
// 其自身可再复原——回滚即一次替换，机制单态）。前置：行已软删、有备份、挂载链可达活作品。
// 关联零操作：本行关联保留（复活即挂载回位）、被置换行关联保留成死（双关联标准形态）
func (s *Service) RestoreStore(ctx context.Context, storeId int64) error {
	// 文件还原目标路径以库根为基准，未配置即整体拒绝
	if err := settings.RefuseIfUnconfigured(s.workDirGetter(), "recycleBin"); err != nil {
		return err
	}
	// 1. 校验：已删行 + 行内备份 + 挂载活作品
	st, err := s.storeCleaner.GetDeletedStore(ctx, storeId)
	if err != nil {
		return err
	}
	if st == nil {
		return ErrRecycleStoreNotFound
	}
	if !st.BackupID.Valid || !st.FilePath.Valid {
		return ErrRestoreStoreNoBackup
	}
	mount, err := s.storeQuerier.GetRecycleStoreMount(ctx, storeId)
	if err != nil {
		return err
	}
	if mount.ResourceId == 0 || !mount.WorkAlive {
		return ErrRestoreStoreUnreachable
	}

	// 前置作品锁守卫：置换会移走挂载作品的活行 store 文件（同键当前代与同路径占位行
	// 入 backup），作品正被分享拉取持有时在途拉取会读到源文件消失，拒绝执行
	// （用户知情强制解锁后重试）
	if err := s.guardWorkLockByResource(ctx, mount.ResourceId); err != nil {
		return err
	}

	// 阶段5 互斥：挂载作品复合键 + 还原目标路径文件键整体获取（置换与复原对同一路径的
	// 全部动作——置换当前代、置换路径占位、文件还原、复活——在同一互斥窗口内，消除
	// 「置换释放→他方插入→文件还原」的空窗）。锁内重验行仍为已删且有备份
	workKey := ""
	if res, rerr := s.resourceWorkReader.GetById(ctx, mount.ResourceId); rerr == nil && res != nil {
		workKey = s.workKeyOf(ctx, res.WorkID)
	}
	guard, lerr := s.acquireScope(ctx, []string{workKey}, []string{st.FilePath.String})
	if lerr != nil {
		return lerr
	}
	if guard != nil {
		defer guard.Release()
	}
	st, err = s.storeCleaner.GetDeletedStore(ctx, storeId)
	if err != nil {
		return err
	}
	if st == nil {
		return ErrRecycleStoreNotFound
	}
	if !st.BackupID.Valid || !st.FilePath.Valid {
		return ErrRestoreStoreNoBackup
	}

	// 2. 置换同键当前代：挂载键 (resource,role,seq) 的活行让位（软删入回收站，可再复原）——
	// 不置换会出现同键双活行，破坏挂载不变量并令完整度计数翻倍
	if aliveId, err := s.storeQuerier.GetAliveStoreIdByKey(ctx, mount.ResourceId, mount.Role, mount.Seq); err != nil {
		return err
	} else if aliveId > 0 && aliveId != storeId {
		if err := s.swapOutLiveRow(ctx, aliveId, st.FilePath.String); err != nil {
			return err
		}
	}

	// 3. 置换同路径占位行：还原目标路径上的其他活行让出路径；跨资源占位为路径冲突异常态，拒绝人工处理
	if holder, err := s.storeRestorer.GetByFilePath(ctx, st.FilePath.String); err != nil {
		return err
	} else if holder != nil && holder.GetID() != storeId {
		holderMount, err := s.storeQuerier.GetRecycleStoreMount(ctx, holder.GetID())
		if err != nil {
			return err
		}
		if holderMount.ResourceId != mount.ResourceId {
			return ErrRestoreStorePathConflict
		}
		if err := s.swapOutLiveRow(ctx, holder.GetID(), st.FilePath.String); err != nil {
			return err
		}
	}

	// 4. 文件还原（backup → 原路径；操作抑制登记防 fsmonitor 误报；歧义路径由备份模块拒绝）
	relPath := st.FilePath.String
	storeRegistry.Suppress(relPath)
	targetAbs := filepath.Join(s.workDirGetter(), relPath)
	rerr := s.backupReader.RestoreBackupById(ctx, st.BackupID.Int64, targetAbs)
	storeRegistry.Release(relPath)
	if rerr != nil {
		return fmt.Errorf("还原备份文件失败: %w", rerr)
	}

	// 5. 复活本行（清软删标志与 backup_id）
	if err := s.storeRestorer.RestoreByIds(ctx, []int64{storeId}); err != nil {
		return fmt.Errorf("复活记录失败: %w", err)
	}

	// 6. 清备份清单行（行已复活引用已清；失败则残余清单行由无主治理兜底）
	if err := s.backupReader.DeleteBackup(ctx, st.BackupID.Int64); err != nil {
		logger.Log.Warnf("清理已还原备份 %d 失败: %v", st.BackupID.Int64, err)
	}

	// 7. 重算完整度（角色构成可能变化，如合并回滚补回轨道）
	s.resourceRecomputer.RecomputeResourceComplete(ctx, mount.ResourceId)
	return nil
}

// guardWorkLockByResource 按资源反查所属作品并校验作品锁，作品被持有时返回哨兵错误。
// 锁为防误触软防护：资源行缺失或反查异常时告警放行，不因守卫自身故障阻断复原
func (s *Service) guardWorkLockByResource(ctx context.Context, resourceId int64) error {
	res, err := s.resourceWorkReader.GetById(ctx, resourceId)
	if err != nil || res == nil {
		logger.Log.Warnf("[RecycleBin] 作品锁守卫反查资源 %d 失败（放行继续）: %v", resourceId, err)
		return nil
	}
	if s.workLock.IsLocked(ctx, res.WorkID) {
		logger.Log.Infof("[RecycleBin] 复原置换被作品锁拒绝: 资源 %d 所属作品 %d 正被分享拉取持有", resourceId, res.WorkID)
		return shareLock.ErrWorkLocked
	}
	return nil
}

// swapOutLiveRow 置换活行：已完成入备份软删（自身入回收站可再复原），未完成废弃文件软删
// （partial 文件无复原价值不入备份）。lockedRelPath 为调用方持有互斥的置换行文件路径
// （阶段5 凭据传递——互斥未装配传空串走自取锁原语退化链）
func (s *Service) swapOutLiveRow(ctx context.Context, id int64, lockedRelPath string) error {
	row, err := s.storeRestorer.GetById(ctx, id)
	if err != nil {
		return err
	}
	if row == nil {
		return nil // 已非活行（并发变更），幂等跳过
	}
	if row.CompletedAt > 0 {
		if _, err := s.swapOutDeleteWithBackup(ctx, id, lockedRelPath); err != nil {
			return fmt.Errorf("置换当前版本(id=%d) 失败: %w", id, err)
		}
		return nil
	}
	if err := s.swapOutDiscard(ctx, id, lockedRelPath); err != nil {
		return fmt.Errorf("置换未完成占位行(id=%d) 失败: %w", id, err)
	}
	return nil
}

// swapOutDeleteWithBackup 置换软删分派（已完成行）：外层互斥在位走持锁凭据（锁不可重入），
// 互斥未装配退化普通入口
func (s *Service) swapOutDeleteWithBackup(ctx context.Context, id int64, lockedRelPath string) (int64, error) {
	if s.storeLockedDel != nil && lockedRelPath != "" {
		return s.storeLockedDel.DeleteWithBackupSourceLocked(ctx, id, lockedRelPath)
	}
	return s.storeRestorer.DeleteWithBackup(ctx, id)
}

// swapOutDiscard 置换软删分派（未完成行废弃分支）：外层互斥在位走持锁凭据，互斥未装配退化普通入口
func (s *Service) swapOutDiscard(ctx context.Context, id int64, lockedRelPath string) error {
	if s.storeLockedDel != nil && lockedRelPath != "" {
		return s.storeLockedDel.SoftDeleteAndDiscardFileSourceLocked(ctx, id, lockedRelPath)
	}
	return s.storeRestorer.SoftDeleteAndDiscardFile(ctx, id)
}

// RestoreWorkSet 复原已软删作品集（关联行保留，清标志即全恢复——层级/成员/封面）
// overwrite: 检测到业务键 (site_id, site_work_set_id) 被活作品集占位时是否覆盖（占位作品集转入回收站）
// 冲突且 overwrite=false 时返回 ErrRestoreWorkSetConflict；本地手建集（键 NULL）不参与唯一性、无冲突可能
func (s *Service) RestoreWorkSet(ctx context.Context, workSetId int64, overwrite bool) (int64, error) {
	// 1. 校验为已删条目
	ws, err := s.workSetRestorer.GetDeletedWorkSet(ctx, workSetId)
	if err != nil {
		return 0, err
	}
	if ws == nil {
		return 0, ErrRecycleWorkSetNotFound
	}

	// 2. 冲突检测：业务键是否被活作品集占位（重新下载同键作品集场景）
	if ws.SiteID.Valid && ws.SiteWorkSetID.Valid {
		existing, err := s.workSetRestorer.GetBySiteAndSiteWorkSetID(ctx, ws.SiteID.Int64, ws.SiteWorkSetID.String)
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return 0, err
		}
		if existing != nil && existing.GetID() != workSetId {
			if !overwrite {
				return 0, ErrRestoreWorkSetConflict
			}
			// 覆盖：占位新作品集转入回收站让出业务键，反悔可再复原
			if err := s.workSetRestorer.SoftDeleteWorkSet(ctx, existing.GetID()); err != nil {
				return 0, fmt.Errorf("覆盖转移冲突作品集失败: %w", err)
			}
		}
	}

	// 3. 清软删标志
	if err := s.workSetRestorer.RestoreDeletedWorkSet(ctx, workSetId); err != nil {
		return 0, err
	}
	return workSetId, nil
}

// PurgeWorkSet 彻底删除回收站作品集条目（不可恢复）
// 物理级联删作品集行 + 成员关联 + 父子关联双向；作品集无自有文件与备份，无文件面
func (s *Service) PurgeWorkSet(ctx context.Context, workSetId int64) error {
	ws, err := s.workSetRestorer.GetDeletedWorkSet(ctx, workSetId)
	if err != nil {
		return err
	}
	if ws == nil {
		return ErrRecycleWorkSetNotFound
	}
	return s.workSetRestorer.DeleteWorkSetAndAssociations(ctx, workSetId)
}

// StartCleanup 启动 TTL 自动清理后台 goroutine（启动即清理一次，随后每 24h）
// 必须在 NewService 后调用；应用关闭时调 Stop 终止。
// 工作目录未配置（空串）时不启动：清理物理删除条目对应文件，空串基准下
// 文件定位相对化为进程工作目录而非资源库
func (s *Service) StartCleanup() {
	if s.workDirGetter() == "" {
		logger.Log.Infof("[RecycleBin] 工作目录未配置，回收站 TTL 自动清理未启动")
		return
	}
	go s.cleanupLoop()
}

// Stop 停止 TTL 自动清理后台 goroutine
func (s *Service) Stop() {
	select {
	case <-s.stopCh:
		// 已关闭，避免重复 close panic
	default:
		close(s.stopCh)
	}
}

// cleanupLoop TTL 清理循环：启动即清理一次（清理上次运行期间过期的条目），随后每 24h；stopCh 关闭时退出
func (s *Service) cleanupLoop() {
	s.runCleanup()
	ticker := time.NewTicker(24 * time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-s.stopCh:
			return
		case <-ticker.C:
			s.runCleanup()
		}
	}
}

// runCleanup 执行一次 TTL 清理：两轮——过期作品条目（work 级，级联清从属行与备份）后
// 过期文件条目（store 行级）；作品与文件条目共享保留期设置
func (s *Service) runCleanup() {
	enabled, retentionDays := s.settingsReader.GetRecycleBinSettings()
	if !enabled || retentionDays <= 0 {
		return
	}
	ctx := context.Background()
	// 过期阈值 = 当前时间 - 保留天数（毫秒）
	expireBefore := util.GetCurrentTimestamp() - int64(retentionDays)*24*60*60*1000

	// 第一轮：过期作品条目
	works, err := s.workRestorer.ListDeletedBefore(ctx, expireBefore)
	if err != nil {
		logger.Log.Warnf("[RecycleBin] 查询过期回收站条目失败: %v", err)
		return
	}
	for _, work := range works {
		if err := s.PurgeWork(ctx, work.GetID()); err != nil {
			logger.Log.Warnf("[RecycleBin] 清理过期回收站条目 %d 失败: %v", work.GetID(), err)
		}
	}

	// 第二轮：过期文件条目（圈定与列表查询同谓词——「作品已删」聚合行已被第一轮级联处理，不被此轮圈定）
	storeIds, err := s.storeQuerier.ListRecycleStoreIdsDeletedBefore(ctx, expireBefore)
	if err != nil {
		logger.Log.Warnf("[RecycleBin] 查询过期文件条目失败: %v", err)
		return
	}
	for _, storeId := range storeIds {
		if err := s.PurgeStore(ctx, storeId); err != nil {
			logger.Log.Warnf("[RecycleBin] 清理过期文件条目 %d 失败: %v", storeId, err)
		}
	}

	// 第三轮：过期作品集条目（级联清关联行；共享保留期设置）
	if s.workSetRestorer != nil {
		workSets, err := s.workSetRestorer.ListDeletedBefore(ctx, expireBefore)
		if err != nil {
			logger.Log.Warnf("[RecycleBin] 查询过期作品集条目失败: %v", err)
			return
		}
		for _, ws := range workSets {
			if err := s.PurgeWorkSet(ctx, ws.GetID()); err != nil {
				logger.Log.Warnf("[RecycleBin] 清理过期作品集条目 %d 失败: %v", ws.GetID(), err)
			}
		}
	}
}
