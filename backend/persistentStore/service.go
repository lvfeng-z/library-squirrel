package persistentStore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/library-squirrel/backend/base/logger"
	domain "github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/database"
	"github.com/library-squirrel/backend/resourceMutation"
	"github.com/library-squirrel/backend/settings"
	"github.com/library-squirrel/backend/storeRegistry"
	"github.com/library-squirrel/backend/util"
	"github.com/library-squirrel/backend/util/fingerprint"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Repository 文件持久存储仓储接口（由 service 定义需要的数据库操作方法）
type Repository interface {
	// Create 新建记录（Create 后通过指针回填 ID）
	Create(ctx context.Context, store *domain.PersistentStore) error
	// Save 全字段覆写记录（UPSERT；提交点复用同路径活行时清除旧哈希/元数据零值用）
	Save(ctx context.Context, store *domain.PersistentStore) error
	// Updates 更新记录
	Updates(ctx context.Context, store *domain.PersistentStore) error
	// GetById 根据 ID 获取记录
	GetById(ctx context.Context, id int64) (*domain.PersistentStore, error)
	// GetByIdUnscoped 按 ID 获取记录（含已软删行；回收站文件条目清理链读取）
	GetByIdUnscoped(ctx context.Context, id int64) (*domain.PersistentStore, error)
	// List 查询列表
	List(ctx context.Context, opt *database.QueryOption) ([]*domain.PersistentStore, error)
	// GetByFilePath 根据路径获取记录
	GetByFilePath(ctx context.Context, filePath string) (*domain.PersistentStore, error)
	// DeleteUnscoped 物理删除记录（绕过软删改写；软删仅作品软删链经 DeleteWithBackup/MarkInvalid 使用）
	DeleteUnscoped(ctx context.Context, id int64) error
	// DeleteUnscopedByIds 批量物理删除记录（单条 SQL；目标为已软删行的物理删除通路——
	// HardDelete 的 GetById 受软删 scope 保护会静默跳过已删行，作品彻底删除链的目标行全为软删行故走此直删）
	DeleteUnscopedByIds(ctx context.Context, ids []int64) error
	// RestoreByIds 批量清软删标志（复原链复活记录）
	RestoreByIds(ctx context.Context, ids []int64) error
	// Delete 删除记录
	Delete(ctx context.Context, id int64) error
	// SoftDeleteWithBackup 软删记录并写入备份清单行引用（backup_id 与 deleted_at 单条 UPDATE 同生共死）
	SoftDeleteWithBackup(ctx context.Context, id int64, backupId int64) error
	// SoftDeleteWithBackupRows 软删并写备份引用，返回受影响行数（CAS 行数核验：0=行已被其他操作完成）
	SoftDeleteWithBackupRows(ctx context.Context, id int64, backupId int64) (int64, error)
	// SoftDeleteAliveRowWithBackup 软删活行并写备份引用（启动恢复自动收口，路径守卫：
	// 行活+路径一致才写），返回受影响行数（0=守卫未命中）
	SoftDeleteAliveRowWithBackup(ctx context.Context, id int64, filePath string, backupId int64) (int64, error)
	// LinkBackupToDeletedRow 已删行补写备份引用（守卫式：已删+引用空+路径一致才写），返回是否写入
	LinkBackupToDeletedRow(ctx context.Context, id int64, filePath string, backupId int64) (bool, error)
	// ReviveCompensatedRow 补偿复原后复活软删受害行（守卫式：已删+引用指向本操作备份+路径一致
	// 才复活），返回是否写入（0 行=守卫未命中，调用方按实况收口）
	ReviveCompensatedRow(ctx context.Context, id int64, filePath string, backupId int64) (bool, error)
	// ExistsByFilePath 检查文件路径是否已存在记录
	ExistsByFilePath(ctx context.Context, filePath string) bool
	// NormalizeFilePaths 将 file_path 反斜杠统一为正斜杠（数据规范化迁移，幂等）
	NormalizeFilePaths(ctx context.Context) (int64, error)
	// RenameDirectoryPrefix 批量替换 file_path 的目录前缀（目录改名同步）
	RenameDirectoryPrefix(ctx context.Context, oldPrefix string, newPrefix string) (int64, error)
	// ListReferencedBackupIds 全量投影行内引用的备份清单行 ID（含已删行——软删行是合法引用者；
	// 供备份治理引用集对账）
	ListReferencedBackupIds(ctx context.Context) ([]int64, error)
	// ClearBackupRefsByBackupIds 按引用目标清 backup_id（悬空引用清列；含已删行）
	ClearBackupRefsByBackupIds(ctx context.Context, ids []int64) error
	// ClearIllegalAliveBackupRefs 清活行（deleted_at=0）携带备份引用的非法态列，返回受影响行数
	ClearIllegalAliveBackupRefs(ctx context.Context) (int64, error)
	// CreateIngestJournals 批量登记入库意图（入库事务 API；ID 经切片指针回填）
	CreateIngestJournals(ctx context.Context, rows []*domain.StoreIngestJournal) error
	// ListIngestJournals 全量列出登记行（启动恢复逐行收口）
	ListIngestJournals(ctx context.Context) ([]*domain.StoreIngestJournal, error)
	// ListIngestJournalsByIds 按 ID 批量查登记行（落位与撤回取回登记内容）
	ListIngestJournalsByIds(ctx context.Context, ids []int64) ([]*domain.StoreIngestJournal, error)
	// DeleteIngestJournalsByIds 批量物理删登记行（CommitIngest 在调用方事务内删行）
	DeleteIngestJournalsByIds(ctx context.Context, ids []int64) error
}

// tryDecodeImageDimensions 若为图片则读取文件头部解码返回宽高，否则返回无效值
func tryDecodeImageDimensions(filePath, ext sql.NullString, workDir string) (width, height sql.NullInt64) {
	if !ext.Valid || !filePath.Valid {
		return
	}
	if !util.IsImageExt(ext.String) {
		return
	}
	absPath := filepath.Join(workDir, filePath.String)
	w, h, err := util.DecodeImageDimensions(absPath)
	if err != nil {
		logger.Log.Warnw("提取图片宽高失败，留空", "path", absPath, "error", err)
		return
	}
	return sql.NullInt64{Int64: int64(w), Valid: true}, sql.NullInt64{Int64: int64(h), Valid: true}
}

// fillImageDimensions 若记录为图片，读取文件头部解码填入 Width/Height。
// 解码失败时仅记日志、留 0，不阻断入库主流程。
func fillImageDimensions(store *domain.PersistentStore, workDir string) {
	if store == nil {
		return
	}
	store.Width, store.Height = tryDecodeImageDimensions(store.FilePath, store.FilenameExtension, workDir)
}

// FileMover 文件移动备份接口（由 persistentStore 定义，backup.Service 实现）
type FileMover interface {
	// MoveToBackup 将文件移动到备份目录并建保管清单行，返回清单行 ID（供行内嵌 backup_id 引用）
	MoveToBackup(ctx context.Context, absFilePath string) (int64, error)
}

// MutationLocker 资源变更共享互斥（消费方定义的窄接口，由 app.go 装配的
// resourceMutation.Mutex 实现——SERVICE_DEPENDENCY_VIA_INTERFACE）。软删链在资源记录
// 权威读取之前取得源文件锁，保护到软删更新与失败处理完成（计划 §5.1）；
// nil=未装配退化无锁，仅限测试与独立使用，生产装配必须注入
type MutationLocker interface {
	Acquire(ctx context.Context, keys ...string) (*resourceMutation.Guard, error)
}

// SourceLockedMover 持锁落位能力（backup.Service 实现，持有者经类型断言获得）：调用方已
// 持有源文件锁时的带操作标识移动备份入口——锁凭据显式传递（共享互斥不可重入，持有源
// 文件锁时经普通入口移动会在落位内部重复取同键锁而自我等待）
type SourceLockedMover interface {
	MoveToBackupSourceLocked(ctx context.Context, opID string, absFilePath string) (int64, error)
}

// BackupClaimer 以操作标识认领已提交备份清单（backup.Service 实现）：移动失败收口据此
// 判定账本实况（清单已提交/未提交/不存在），失败错误经
// resourceMutation.ErrClaimOperationUnknown / ErrClaimOperationNotCommitted 可判定
type BackupClaimer interface {
	ClaimBackupByOperation(ctx context.Context, opID string) (int64, error)
}

// BackupCompensator 软删失败补偿的备份消费能力（backup.Service 实现）：复原仅当目标位
// 空闲（禁止覆盖纪律），复原成功后消费式删除备份清单行
type BackupCompensator interface {
	RestoreBackupByIdIfTargetFree(ctx context.Context, id int64, targetAbs string) (bool, error)
	DeleteBackup(ctx context.Context, id int64) error
}

// MutationJournal 软删业务操作恢复记录（resourceMutation.JournalService 实现）：移动前
// 登记、阶段推进单独落盘，业务提交标记与软删更新同事务写入（dbFromCtx 形态并入调用方事务）
type MutationJournal interface {
	// BeginStoreSoftDelete 登记软删操作记录（移动前持久化，stage=intent）
	BeginStoreSoftDelete(ctx context.Context, opID string, workdir string, storeID int64, filePath string) error
	// AdvanceStoreSoftDelete 推进阶段（failReason 空串=保留现值；confirmBackupID>0 追加
	// 确认备份集；committedAt>0 写入业务提交标记）
	AdvanceStoreSoftDelete(ctx context.Context, opID string, stage domain.ResourceMutationStage, failReason string, confirmBackupID int64, committedAt int64) error
	// ListPendingIngestIntentIds 未收口操作记录关联的入库登记行 ID（RecoverIngest 跳过保全）
	ListPendingIngestIntentIds(ctx context.Context) ([]int64, error)
}

// CommitIngestProtection 下载提交记录对入库登记行的保护投影（downloadCommit.Service 实现）：
// 通用 RecoverIngest 必须跳过被未收口提交记录关联的登记行（保全在途提交的文件），由其
// 登记的提交记录在正确顺序下统一收口；保护范围无法确定时整轮跳过（宁留勿毁）。
type CommitIngestProtection interface {
	ProtectedIngestIntentIDs() (ids []int64, complete bool)
}

// Transactor 数据库事务执行器（app.go 以 dbTransactorAdapter 装配）：软删 CAS 更新与
// 操作记录业务提交标记收进单事务。nil 仅限测试与独立使用（退化无同事务保证）
type Transactor interface {
	ExecInTransaction(ctx context.Context, fn func(ctx context.Context) error) error
}

// errSoftDeleteRowTaken 软删 CAS 零行内部哨兵：行已被其他操作软删/清除（软删事务回滚，
// 调用方按操作所有权分派——备份保留待恢复，不纳入调用方回滚清单）
var errSoftDeleteRowTaken = errors.New("软删 CAS 零行：资源行已被其他操作完成")

// Service 文件存取服务
type Service struct {
	repo          Repository
	fileMover     FileMover            // 可选依赖，nil 时不备份
	fingerprinter fingerprint.Computer // 可选依赖，nil 时不计算内容指纹
	workDirGetter func() string        // 每次调用获取最新的 workDir（从设置管理器读取）
	// mutationLocker 资源变更共享互斥（app.go 装配注入）：软删链在资源记录权威读取之前
	// 取得源文件锁，保护到软删更新与失败处理完成（计划 §5.1）。nil 退化无锁（仅限测试）
	mutationLocker MutationLocker
	// transactor 事务执行器（app.go 装配 dbTransactorAdapter）：软删 CAS 更新与操作记录
	// 业务提交标记同事务（计划 §6.1）。nil 仅限测试与独立使用
	transactor Transactor
	// mutationJournal 软删业务操作恢复记录（app.go 装配 resourceMutation.JournalService）：
	// 移动前登记稳定唯一操作标识、收口所有权与业务提交标记。nil 退化无记录闭环（仅限测试）
	mutationJournal MutationJournal
	// commitProtection 下载提交记录保护投影（app.go 装配 downloadCommit.Service）：通用
	// 入库恢复跳过被未收口提交记录关联的登记行。nil=未装配（测试）按既有行为
	commitProtection CommitIngestProtection
}

// NewService 创建文件存取服务
func NewService(repo Repository, fileMover FileMover, workDirGetter func() string) *Service {
	return &Service{
		repo:          repo,
		fileMover:     fileMover,
		workDirGetter: workDirGetter,
	}
}

// SetFingerprinter 注入内容指纹计算器（可选依赖，外部变更监控启用时注入）
func (s *Service) SetFingerprinter(fp fingerprint.Computer) {
	s.fingerprinter = fp
}

// SetMutationLocker 注入资源变更共享互斥（app.go 装配调用；setter 形态与既有构造签名
// 兼容，避免溢出本阶段涉及文件清单）。nil 退化无锁，仅限测试与独立使用
func (s *Service) SetMutationLocker(l MutationLocker) {
	s.mutationLocker = l
}

// SetTransactor 注入事务执行器（app.go 装配调用）。nil 仅限测试与独立使用
func (s *Service) SetTransactor(t Transactor) {
	s.transactor = t
}

// SetMutationJournal 注入软删业务操作恢复记录（app.go 装配调用）。nil 退化无记录闭环，
// 仅限测试与独立使用
func (s *Service) SetMutationJournal(j MutationJournal) {
	s.mutationJournal = j
}

// SetCommitProtection 注入下载提交记录保护投影（app.go 装配调用）。nil=未装配按既有行为
func (s *Service) SetCommitProtection(p CommitIngestProtection) {
	s.commitProtection = p
}

// NormalizeFilePaths 将 file_path 反斜杠统一为正斜杠（数据规范化，启动时调用）
func (s *Service) NormalizeFilePaths(ctx context.Context) (int64, error) {
	return s.repo.NormalizeFilePaths(ctx)
}

// RenameDirectoryPrefix 批量替换 file_path 的目录前缀（目录改名同步：下级文件路径批量更新）
func (s *Service) RenameDirectoryPrefix(ctx context.Context, oldPrefix string, newPrefix string) (int64, error) {
	return s.repo.RenameDirectoryPrefix(ctx, oldPrefix, newPrefix)
}

// UpdateFilePath 更新记录的 file_path（移动/重命名修复：DB 路径同步到文件新位置）
// 仅改 file_path 字段，其余保留。记录须未失效。
func (s *Service) UpdateFilePath(ctx context.Context, id int64, newFilePath string) error {
	// 路径须在 store/ 白名单内：file_path 指向 backup/ 等白名单外路径（如误报的
	// "移动到备份"被确认同步）会令记录指向非受管文件，后续读取/对账全部失效
	if err := storeRegistry.ValidatePath(newFilePath); err != nil {
		return fmt.Errorf("目标路径不在 store/ 白名单内: %w", err)
	}
	record := domain.NewPersistentStore()
	record.SetID(id)
	record.FilePath = sql.NullString{String: newFilePath, Valid: true}
	return s.repo.Updates(ctx, record)
}

// MarkInvalid 置记录失效（外部删除且用户不复原 / 移出 workDir 的用户裁决）
// 经记录级软删（deleted_at 打时间戳）实现，行保留可追溯；invalid_at 列已退役并入 deleted_at。
// 阶段5 接入共享互斥（计划 §5.1「共享入口同样服从文件所有权」）：预读派生文件锁键，锁内
// 重读幂等（行已删/已消失直接返回），再落软删——与软删链对同一行的处置串行，不产生
// 「互斥等待中行已换代」的盲写。互斥未装配（nil）退化为直接软删（仅限测试与独立使用）
func (s *Service) MarkInvalid(ctx context.Context, id int64) error {
	if s.mutationLocker == nil {
		return s.repo.Delete(ctx, id)
	}
	record, err := s.repo.GetById(ctx, id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return err
	}
	if record == nil {
		return nil
	}
	if record.FilePath.Valid && record.FilePath.String != "" {
		guard, err := s.mutationLocker.Acquire(ctx, resourceMutation.FileLockKey(s.getWorkDir(), filepath.ToSlash(record.FilePath.String)))
		if err != nil {
			return fmt.Errorf("置失效等待同源互斥失败: %w", err)
		}
		defer guard.Release()
		// 锁内重读：等待期间行可能已被他方软删（幂等）或消失
		record, err = s.repo.GetById(ctx, id)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}
		if record == nil {
			return nil
		}
	}
	return s.repo.Delete(ctx, id)
}

// BackfillFingerprints 存量指纹回填：扫描所有 Status=Complete 但 ContentFingerprint 缺失的记录，
// 对磁盘仍存在的文件算指纹填入。磁盘已无的记录留空（交对账处理）。
// 未注入 Fingerprinter 时直接返回。异步调用，不阻塞主流程。
func (s *Service) BackfillFingerprints(ctx context.Context) {
	if s.fingerprinter == nil {
		return
	}
	go s.runBackfillFingerprints(ctx)
}

func (s *Service) runBackfillFingerprints(ctx context.Context) {
	workDir := s.getWorkDir()
	if workDir == "" {
		logger.Log.Info("[persistentStore] 工作目录未配置，跳过存量指纹回填（记录相对路径须以已配置的库根解析）")
		return
	}
	records, err := s.repo.List(ctx, &database.QueryOption{})
	if err != nil {
		logger.Log.Warnw("[persistentStore] 回填指纹：查询记录失败", "error", err)
		return
	}
	filled := 0
	for _, r := range records {
		// 仅回填已完成且指纹缺失的记录
		if r.CompletedAt == 0 {
			continue
		}
		if r.ContentFingerprint.Valid {
			continue
		}
		if !r.FilePath.Valid {
			continue
		}
		absPath := filepath.Join(workDir, r.FilePath.String)
		if _, err := os.Stat(absPath); err != nil {
			continue // 磁盘已无，留空交对账
		}
		fp, err := s.fingerprinter.Fingerprint(ctx, absPath)
		if err != nil {
			logger.Log.Warnw("[persistentStore] 回填指纹：计算失败", "path", absPath, "error", err)
			continue
		}
		r.ContentFingerprint = sql.NullString{String: fp.Digest, Valid: true}
		if err := s.repo.Updates(ctx, r); err != nil {
			logger.Log.Warnw("[persistentStore] 回填指纹：更新失败", "id", r.GetID(), "error", err)
			continue
		}
		filled++
	}
	if filled > 0 {
		logger.Log.Infof("[persistentStore] 指纹回填完成，共 %d 条", filled)
	}
}

// computeFingerprint 若注入了 Fingerprinter，计算绝对路径文件指纹并返回可落库的 NullString；否则返回无效值
func (s *Service) computeFingerprint(absPath string) sql.NullString {
	if s.fingerprinter == nil {
		return sql.NullString{}
	}
	fp, err := s.fingerprinter.Fingerprint(context.Background(), absPath)
	if err != nil {
		logger.Log.Warnw("计算内容指纹失败，留空", "path", absPath, "error", err)
		return sql.NullString{}
	}
	return sql.NullString{String: fp.Digest, Valid: true}
}

// fillFingerprint 若注入了 Fingerprinter，计算绝对路径文件指纹填入 store.ContentFingerprint
func (s *Service) fillFingerprint(store *domain.PersistentStore, absPath string) {
	if store == nil || s.fingerprinter == nil {
		return
	}
	store.ContentFingerprint = s.computeFingerprint(absPath)
}

// getWorkDir 获取当前 workDir（每次从设置管理器读取最新值）
func (s *Service) getWorkDir() string {
	return s.workDirGetter()
}

// CleanupFileResult 删除指定相对路径的磁盘文件并返回真实失败（文件缺失容忍返回 nil）。
// 供删除流「先文件后记录」两阶段的 Phase A——文件删不动即中止（记录未动），由调用方决定仅删记录或放弃
func (s *Service) CleanupFileResult(relPath string) error {
	if err := settings.RefuseIfUnconfigured(s.getWorkDir(), "persistentStore"); err != nil {
		return err
	}
	storeRegistry.Suppress(relPath)
	defer storeRegistry.Release(relPath)
	absPath := filepath.Join(s.getWorkDir(), relPath)
	if err := os.Remove(absPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// CleanupFile 清理指定相对路径的磁盘文件（用于事务回滚后的文件清理）
func (s *Service) CleanupFile(relPath string) {
	if err := s.CleanupFileResult(relPath); err != nil {
		logger.Log.Warnw("清理文件失败", "path", filepath.Join(s.getWorkDir(), relPath), "error", err)
	}
}

// CommitStore 提交点建行：为已 rename 就位的下载产物建完整 persistent_store 行（下载执行面
// 暂存模式的提交事务内调用）。文件由调用方先行 rename 到最终路径，本方法只建/复用 DB 行：
// completed_at 即时置位（必然完整——暂存写满与完整性校验已过），宽高按扩展名图片判定解码、
// 头指纹按最终路径计算，哈希双列由调用方传入（暂存写入流
// 边写边算，零额外读盘）。同路径已有活行时复用该行全字段覆写（重下覆盖语义，行 ID 不变）；
// 旧文件已被调用方 rename 原子替换，此处不再触碰磁盘。返回行 ID（提交点挂载 resource_store 用）
func (s *Service) CommitStore(ctx context.Context, relPath string, fileName string, expectedSha, actualSha sql.NullString) (int64, error) {
	if err := settings.RefuseIfUnconfigured(s.getWorkDir(), "persistentStore"); err != nil {
		return 0, err
	}
	if err := storeRegistry.ValidatePath(relPath); err != nil {
		return 0, err
	}
	// 入口规范化为正斜杠（PATH_SEPARATOR_DISCIPLINE）：查旧/落库全程与 DB 基准一致
	relPath = filepath.ToSlash(relPath)

	ext := filepath.Ext(fileName)
	if ext == "" {
		ext = filepath.Ext(relPath)
	}

	store := domain.NewPersistentStore()
	store.FilePath = sql.NullString{String: relPath, Valid: true}
	store.FileName = sql.NullString{String: fileName, Valid: true}
	store.FilenameExtension = sql.NullString{String: ext, Valid: true}
	store.CompletedAt = util.GetCurrentTimestamp()
	fillImageDimensions(store, s.getWorkDir())
	s.fillFingerprint(store, filepath.Join(s.getWorkDir(), relPath))
	store.ExpectedSha256 = expectedSha
	store.ActualSha256 = actualSha

	existing, err := s.repo.GetByFilePath(ctx, relPath)
	if err != nil {
		return 0, fmt.Errorf("查询同路径已有记录失败: %w", err)
	}
	if existing != nil {
		// 复用同路径活行：全字段覆写（Save 含零值，旧哈希/旧元数据一并清除）
		store.SetID(existing.GetID())
		if err := s.repo.Save(ctx, store); err != nil {
			return 0, fmt.Errorf("覆写已有记录失败: %w", err)
		}
		return existing.GetID(), nil
	}
	if err := s.repo.Create(ctx, store); err != nil {
		return 0, fmt.Errorf("保存记录失败: %w", err)
	}
	return store.GetID(), nil
}

// GetById 根据 ID 获取记录
func (s *Service) GetById(ctx context.Context, id int64) (*domain.PersistentStore, error) {
	return s.repo.GetById(ctx, id)
}

// ListByFingerprint 按内容指纹查询已完成记录候选（排除指定路径），供文件移动关联匹配。
// 返回全部候选并按 id 升序（入库序）确定性排序——同指纹多副本（CA 方案各作品各存一份）下
// 「首条」不再依赖引擎扫描序（此前无 ORDER BY，正确性依赖扫描序属「碰巧正确」）。
// 候选是否可判移动（记录源路径是否仍在盘）由关联层源活性检查裁决，本查询不做磁盘检查。
// 已删行（外部删除裁决/作品软删）经 GORM 软删 scope 自动排除。无命中返回空切片。
func (s *Service) ListByFingerprint(ctx context.Context, fingerprint string, excludePath string) ([]*domain.PersistentStore, error) {
	opt := &database.QueryOption{
		Conditions: []clause.Expression{
			clause.Eq{Column: "content_fingerprint", Value: fingerprint},
			clause.Neq{Column: "file_path", Value: excludePath},
			clause.Expr{SQL: "completed_at > 0"},
		},
		OrderBy: []clause.Expression{clause.OrderBy{Columns: []clause.OrderByColumn{{Column: clause.Column{Name: "id"}}}}},
	}
	return s.repo.List(ctx, opt)
}

// GetByFilePathComplete 按路径查询已完成记录（移动场景：旧路径记录存在且已完成）
// 已删行经 GORM 软删 scope 自动排除。无命中返回 (nil, nil)
func (s *Service) GetByFilePathComplete(ctx context.Context, filePath string) (*domain.PersistentStore, error) {
	opt := &database.QueryOption{
		Conditions: []clause.Expression{
			clause.Eq{Column: "file_path", Value: filePath},
			clause.Expr{SQL: "completed_at > 0"},
		},
		Limit: 1,
	}
	records, err := s.repo.List(ctx, opt)
	if err != nil {
		return nil, err
	}
	if len(records) == 0 {
		return nil, nil
	}
	return records[0], nil
}

// ListValidComplete 全量查询已完成（completed_at>0）且在位的记录，供 fsmonitor 离线对账
// （已删行——外部删除裁决/作品软删——经 GORM 软删 scope 自动排除，不进对账基线）
func (s *Service) ListValidComplete(ctx context.Context) ([]*domain.PersistentStore, error) {
	opt := &database.QueryOption{
		Conditions: []clause.Expression{
			clause.Expr{SQL: "completed_at > 0"},
		},
	}
	return s.repo.List(ctx, opt)
}

// GetByIds 根据 ID 列表批量查询记录
func (s *Service) GetByIds(ctx context.Context, ids []int64) ([]*domain.PersistentStore, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	opt := &database.QueryOption{
		Conditions: []clause.Expression{
			clause.IN{Column: "id", Values: func() []any {
				v := make([]any, len(ids))
				for i, id := range ids {
					v[i] = id
				}
				return v
			}()},
		},
	}
	return s.repo.List(ctx, opt)
}

// GetByFilePath 根据路径获取记录
func (s *Service) GetByFilePath(ctx context.Context, filePath string) (*domain.PersistentStore, error) {
	return s.repo.GetByFilePath(ctx, filePath)
}

// GetDeletedStore 按 ID 获取已软删记录行（含行内 backup_id 与 file_path；回收站文件条目清理链入口校验，
// nil = 行不存在或非已删态）
func (s *Service) GetDeletedStore(ctx context.Context, id int64) (*domain.PersistentStore, error) {
	record, err := s.repo.GetByIdUnscoped(ctx, id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	if record.DeletedAt == 0 {
		return nil, nil
	}
	return record, nil
}

// DeleteUnscopedByIds 批量物理删除记录（目标为已软删行的物理删除通路，见仓储方法注释）
func (s *Service) DeleteUnscopedByIds(ctx context.Context, ids []int64) error {
	return s.repo.DeleteUnscopedByIds(ctx, ids)
}

// HardDelete 删除记录及对应文件（物理删记录；软删语义的 Delete 归作品软删链经 DeleteWithBackup/MarkInvalid）
// backup: 是否对已完成文件进行移动备份，返回备份记录 ID（0 表示未备份）。
// 阶段5 接入共享互斥：文件在库内的记录先取源文件锁（保护「移动/删除文件 ↔ 他方对该
// 路径的软删/复原」交叉），锁内完成文件动作与物理删行。互斥未装配（nil）退化无锁
// （仅限测试与独立使用）。调用方已持有同一路径文件锁时改走 HardDeleteSourceLocked，
// 重复取锁会自我等待（锁不可重入）
func (s *Service) HardDelete(ctx context.Context, id int64, backup bool) (int64, error) {
	if err := settings.RefuseIfUnconfigured(s.getWorkDir(), "persistentStore"); err != nil {
		return 0, err
	}
	// 1. 根据 ID 查询记录
	record, err := s.repo.GetById(ctx, id)
	if err != nil {
		// 记录不存在视为已删除：返回 nil 而非错误，使备份调用方判定“无需备份”而非“备份失败”
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return 0, nil
		}
		return 0, err
	}
	if record == nil {
		return 0, nil
	}

	// 源文件互斥（预读仅派生锁键）：保护文件动作全程（阶段5，锁等待期间不持数据库连接）
	if s.mutationLocker != nil && record.FilePath.Valid && record.FilePath.String != "" {
		guard, lerr := s.mutationLocker.Acquire(ctx, resourceMutation.FileLockKey(s.getWorkDir(), filepath.ToSlash(record.FilePath.String)))
		if lerr != nil {
			return 0, fmt.Errorf("物理删除等待同源互斥失败: %w", lerr)
		}
		defer guard.Release()
	}

	return s.hardDeleteEstablished(ctx, id, record, backup)
}

// HardDeleteSourceLocked 调用方已持有源文件互斥的物理删除（锁凭据显式传递——锁不可重入，
// 重复取同键锁会自我等待）。lockedRelPath 为调用方持有锁的文件相对路径（relPath 域正斜杠），
// 行实际路径与之不符时显式失败（锁范围漂移，不静默无保护删除）。互斥未装配时拒绝执行
// （调用方声称持锁而互斥不存在属装配缺陷）。backup 语义同 HardDelete
func (s *Service) HardDeleteSourceLocked(ctx context.Context, id int64, lockedRelPath string, backup bool) (int64, error) {
	if s.mutationLocker == nil {
		return 0, fmt.Errorf("调用方声称已持有源文件互斥，但互斥能力未装配（装配缺陷）")
	}
	if err := settings.RefuseIfUnconfigured(s.getWorkDir(), "persistentStore"); err != nil {
		return 0, err
	}
	record, err := s.repo.GetById(ctx, id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return 0, nil
		}
		return 0, err
	}
	if record == nil {
		return 0, nil
	}
	if record.FilePath.Valid && record.FilePath.String != "" &&
		filepath.ToSlash(record.FilePath.String) != filepath.ToSlash(lockedRelPath) {
		return 0, fmt.Errorf("源文件锁凭据与行路径漂移(锁定=%s 行=%s)，拒绝物理删除", lockedRelPath, record.FilePath.String)
	}
	return s.hardDeleteEstablished(ctx, id, record, backup)
}

// hardDeleteEstablished 文件动作 + 物理删行主体（锁已由入口建立）。从 HardDelete 抽出供
// 自取锁/持锁凭据两条入口共用
func (s *Service) hardDeleteEstablished(ctx context.Context, id int64, record *domain.PersistentStore, backup bool) (int64, error) {
	var backupId int64
	if record.FilePath.Valid {
		storeRegistry.Suppress(record.FilePath.String)
		defer storeRegistry.Release(record.FilePath.String)
		workDir := s.getWorkDir()
		absPath := filepath.Join(workDir, record.FilePath.String)

		// 对已完成的文件进行移动备份（可选）
		if backup && record.CompletedAt > 0 && s.fileMover != nil {
			// 源文件锁已持有（或互斥未装配的退化链）：必经持锁落位入口，落位内部不再取锁
			movedId, merr := s.moveBackup(ctx, absPath, resourceMutation.NewOperationID(), s.mutationLocker != nil)
			if merr != nil {
				logger.Log.Warnw("备份文件失败，降级为直接删除", "path", absPath, "error", merr)
				_ = os.Remove(absPath)
			} else {
				backupId = movedId
			}
		} else {
			if err := os.Remove(absPath); err != nil && !os.IsNotExist(err) {
				logger.Log.Warnw("删除文件失败（将仅删除记录）", "path", absPath, "error", err)
			}
		}
	}

	// 物理删除数据库记录（本方法为物理删语义；软删仅作品软删链经 DeleteWithBackup/MarkInvalid 内部使用）
	if err := s.repo.DeleteUnscoped(ctx, id); err != nil {
		return backupId, err
	}
	return backupId, nil
}

// DeleteWithBackup 删除 store 文件——移入 backup 目录建保管清单行，同时软删记录并写入行内 backup_id
// （backup_id 与 deleted_at 单条 UPDATE 同生共死：记录状态如实反映文件去向，复原/彻底删除按行内引用定位备份）。
// 供作品软删除链使用，均在调用方事务外执行。
// 与 HardDelete(id, backup=true) 的契约区别：后者仅备份已完成文件、失败降级为直接删除、物理删记录；
// 本方法不看文件完成状态、失败返回错误中断调用方流程（保全优先——降级删除会销毁待复原文件）。
// 返回备份清单行 ID；0 = 无备份或「本次未执行」（记录不存在/已删行幂等、路径无效、源文件缺失、
// 未注入 FileMover，或软删 CAS 零行——行已被其他操作完成，本操作不产出可回滚引用；调用方
// 据此区分实际受害者与无副作用操作，不得把 0 备份的行纳入自己的备份回滚清单）。
//
// 同源并发保护与所有权闭环（计划 §5.1/§5.2/§6.1，阶段3）：资源记录权威读取之前先取得源
// 文件互斥（预读仅为派生锁键），保护到软删更新与失败处理完成；锁内重读活行与实际文件状态，
// 已删行按幂等「本次未执行」返回。移动前持久化业务操作记录（稳定唯一操作标识），经持锁落位
// 入口移动备份，软删 CAS 更新与操作记录业务提交标记同事务写入；CAS 零行/事务失败/移动失败
// 按操作身份认领、复原或保留待处理副本，所有权记录终态保留失败留痕。未注入互斥/记录/事务
// 能力（nil）时退化为无保护直接移动与软删，仅限测试与独立使用——生产装配必须注入
// （app.go 装配点）。已注入互斥时移动必经持锁落位入口（锁不可重入）
func (s *Service) DeleteWithBackup(ctx context.Context, id int64) (int64, error) {
	if err := settings.RefuseIfUnconfigured(s.getWorkDir(), "persistentStore"); err != nil {
		return 0, err
	}
	// 预读活行仅为派生文件锁键：真实查询错误传播（计划 §5.1，避免被误判为不存在）；
	// 已删行/不存在的行按幂等「本次未执行」返回
	record, err := s.repo.GetById(ctx, id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return 0, nil
		}
		return 0, fmt.Errorf("查询 store 记录失败: %w", err)
	}
	if record == nil || !record.FilePath.Valid {
		return 0, nil
	}
	workDir := s.getWorkDir()

	// 业务/文件保护：权威读取之前建立（预读仅派生锁键），保护到软删更新与失败处理完成。
	// 锁等待期间不持任何数据库连接（database.md 单写池纪律）
	if s.mutationLocker != nil {
		guard, err := s.mutationLocker.Acquire(ctx, resourceMutation.FileLockKey(workDir, filepath.ToSlash(record.FilePath.String)))
		if err != nil {
			return 0, fmt.Errorf("软删等待同源互斥失败: %w", err)
		}
		defer guard.Release()
	}
	// 锁内权威重读活行：等待期间行可能已被他方软删（幂等返回）或换代
	record, err = s.repo.GetById(ctx, id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return 0, nil // 他方已完成的软删：本次未执行
		}
		return 0, fmt.Errorf("锁内重读 store 记录失败: %w", err)
	}
	if record == nil || !record.FilePath.Valid {
		return 0, nil
	}

	return s.deleteWithBackupEstablished(ctx, id, workDir, record.FilePath.String, s.mutationLocker != nil)
}

// DeleteWithBackupSourceLocked 调用方已持有源文件互斥的软删闭环（阶段5 锁凭据显式传递——
// 共享互斥不可重入，上层入口〔下载提交窗/导入提交窗/作品软删/回收站置换/合并 overwrite〕
// 持有 FileLockKey(workDir, lockedRelPath) 覆盖「读取到软删更新」全窗口时，本方法不再重复
// 取同一把锁）。lockedRelPath 为调用方持有锁的文件相对路径（relPath 域，入口规范化正斜杠）：
// 行实际路径与之不符时显式失败（锁范围漂移，不静默无保护移动）；行不存在/已删行幂等返回
// 「本次未执行」。互斥未装配时拒绝执行（调用方声称持锁而互斥不存在属装配缺陷）
func (s *Service) DeleteWithBackupSourceLocked(ctx context.Context, id int64, lockedRelPath string) (int64, error) {
	if s.mutationLocker == nil {
		return 0, fmt.Errorf("调用方声称已持有源文件互斥，但互斥能力未装配（装配缺陷）")
	}
	if err := settings.RefuseIfUnconfigured(s.getWorkDir(), "persistentStore"); err != nil {
		return 0, err
	}
	record, err := s.repo.GetById(ctx, id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return 0, nil // 他方已完成的软删：本次未执行
		}
		return 0, fmt.Errorf("查询 store 记录失败: %w", err)
	}
	if record == nil || !record.FilePath.Valid {
		return 0, nil
	}
	if filepath.ToSlash(record.FilePath.String) != filepath.ToSlash(lockedRelPath) {
		return 0, fmt.Errorf("源文件锁凭据与行路径漂移(锁定=%s 行=%s)，拒绝无保护软删", lockedRelPath, record.FilePath.String)
	}
	return s.deleteWithBackupEstablished(ctx, id, s.getWorkDir(), record.FilePath.String, true)
}

// DeleteWithBackupSourceLockedPreallocated 同 DeleteWithBackupSourceLocked，但使用调用方
// 预分配的备份操作标识（下载提交记录须在旧文件移动前持久关联该标识）。opID 为空时按原
// 语义新生成。
func (s *Service) DeleteWithBackupSourceLockedPreallocated(ctx context.Context, id int64, lockedRelPath string, opID string) (int64, error) {
	if s.mutationLocker == nil {
		return 0, fmt.Errorf("调用方声称已持有源文件互斥，但互斥能力未装配（装配缺陷）")
	}
	if err := settings.RefuseIfUnconfigured(s.getWorkDir(), "persistentStore"); err != nil {
		return 0, err
	}
	record, err := s.repo.GetById(ctx, id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return 0, nil
		}
		return 0, fmt.Errorf("查询 store 记录失败: %w", err)
	}
	if record == nil || !record.FilePath.Valid {
		return 0, nil
	}
	if filepath.ToSlash(record.FilePath.String) != filepath.ToSlash(lockedRelPath) {
		return 0, fmt.Errorf("源文件锁凭据与行路径漂移(锁定=%s 行=%s)，拒绝无保护软删", lockedRelPath, record.FilePath.String)
	}
	return s.deleteWithBackupEstablishedOp(ctx, id, s.getWorkDir(), record.FilePath.String, true, opID)
}

// deleteWithBackupEstablished 软删主体（源文件锁已由入口建立；holdsSourceLock 决定移动走
// 持锁落位还是落位自取锁）。自取锁入口与持锁凭据入口共用
func (s *Service) deleteWithBackupEstablished(ctx context.Context, id int64, workDir string, relPath string, holdsSourceLock bool) (int64, error) {
	return s.deleteWithBackupEstablishedOp(ctx, id, workDir, relPath, holdsSourceLock, "")
}

// deleteWithBackupEstablishedOp 同 deleteWithBackupEstablished，opID 非空时用作操作记录
// 与备份账本标识（调用方已持久关联，须与落盘标识一致）。
func (s *Service) deleteWithBackupEstablishedOp(ctx context.Context, id int64, workDir string, relPath string, holdsSourceLock bool, opID string) (int64, error) {
	// 文件操作前登记操作抑制：文件离开 store/ 会触发旧路径 Remove 事件（MoveBackup 汇点亦登记，此处同层加固）
	storeRegistry.Suppress(relPath)
	defer storeRegistry.Release(relPath)

	if s.fileMover == nil {
		logger.Log.Warnw("未注入 FileMover，跳过备份（文件留存原地）", "storeId", id)
		return 0, s.softDeleteNoBackupChecked(ctx, id)
	}
	absPath := filepath.Join(workDir, relPath)
	exists, err := fileExistsAt(absPath)
	if err != nil {
		// 真实 IO 查询错误传播：缺失与故障不可区分时不得写入无备份删除结果
		return 0, fmt.Errorf("查询源文件状态失败: %w", err)
	}
	if !exists {
		logger.Log.Warnw("源文件不存在，跳过备份", "storeId", id, "path", absPath)
		return 0, s.softDeleteNoBackupChecked(ctx, id)
	}

	// 无操作记录能力（测试/独立使用退化）：无所有权闭环，直接移动 + CAS 软删
	if s.mutationJournal == nil {
		backupId, err := s.moveBackup(ctx, absPath, resourceMutation.NewOperationID(), holdsSourceLock)
		if err != nil {
			return 0, fmt.Errorf("移动 store 文件到备份失败: %w", err)
		}
		rows, err := s.repo.SoftDeleteWithBackupRows(ctx, id, backupId)
		if err != nil {
			return 0, err
		}
		if rows == 0 {
			return 0, nil // 行已被其他操作完成：本次未执行（无记录闭环，备份交治理保留期收敛）
		}
		return backupId, nil
	}

	// 带所有权闭环的软删：登记 → 持锁落位 → CAS+提交标记同事务 → 按实况收口
	return s.deleteWithBackupJournaled(ctx, id, workDir, absPath, relPath, holdsSourceLock, opID)
}

// softDeleteNoBackupChecked 无备份软删（文件留存原地/缺失分支）：CAS 行数核验，零行=行已被
// 其他操作完成，按幂等成功返回（本次未执行）
func (s *Service) softDeleteNoBackupChecked(ctx context.Context, id int64) error {
	rows, err := s.repo.SoftDeleteWithBackupRows(ctx, id, 0)
	if err != nil {
		return err
	}
	if rows == 0 {
		return nil
	}
	return nil
}

// moveBackup 按本方法的持锁状态选择移动入口：已持有源文件锁时必须走持锁落位（锁凭据
// 显式传递——锁不可重入，重复取同键锁会自我等待）；未持锁时走普通入口（落位内部自取锁）。
// opID 仅持锁落位需要（账本操作标识；无记录闭环时无人认领，账本随清单行治理清理收口）
func (s *Service) moveBackup(ctx context.Context, absPath string, opID string, holdsSourceLock bool) (int64, error) {
	if holdsSourceLock {
		locked, ok := s.fileMover.(SourceLockedMover)
		if !ok {
			return 0, fmt.Errorf("文件移动能力未实现持锁落位（SourceLockedMover），无法在持有源文件锁下移动（装配缺陷）")
		}
		return locked.MoveToBackupSourceLocked(ctx, opID, absPath)
	}
	return s.fileMover.MoveToBackup(ctx, absPath)
}

// deleteWithBackupJournaled 带所有权闭环的软删执行：登记操作记录（移动前持久化）→ 持锁
// 落位（holdsSourceLock=true 时复用调用方持有的源文件锁凭据）→ 软删 CAS 与业务提交标记
// 同事务 → CAS 零行/事务失败按操作所有权收口。返回备份清单行 ID（0=本次未执行）
func (s *Service) deleteWithBackupJournaled(ctx context.Context, id int64, workDir string, absPath string, relPath string, holdsSourceLock bool, opID string) (int64, error) {
	if opID == "" {
		opID = resourceMutation.NewOperationID()
	} else if err := resourceMutation.ValidateOperationID(opID); err != nil {
		return 0, fmt.Errorf("预分配备份操作标识非法: %w", err)
	}
	// 移动前持久化业务操作记录（先账本后动作）：登记或推进失败不移动
	if err := s.mutationJournal.BeginStoreSoftDelete(ctx, opID, workDir, id, filepath.ToSlash(relPath)); err != nil {
		return 0, fmt.Errorf("登记软删操作记录失败: %w", err)
	}
	if err := s.mutationJournal.AdvanceStoreSoftDelete(ctx, opID, domain.StageMutationPlacing, "", 0, 0); err != nil {
		return 0, fmt.Errorf("推进软删操作记录失败: %w", err)
	}
	backupId, moveErr := s.moveBackup(ctx, absPath, opID, holdsSourceLock)
	if moveErr != nil {
		return 0, s.concludeMoveFailure(ctx, opID, moveErr)
	}
	// 文件已移动：推进 placed（记账失败仅告警——状态机容忍 placing 直接跳终态，恢复按
	// 认领实况判读；placed 记录的确认集已钉住备份引用）
	if err := s.mutationJournal.AdvanceStoreSoftDelete(ctx, opID, domain.StageMutationPlaced, "", backupId, 0); err != nil {
		logger.Log.Warnw("推进软删操作记录 placed 失败（恢复按认领实况判读）", "opId", opID, "storeId", id, "error", err)
	}
	// 阶段6补验专用确定性故障注入（lp2 定点，修订 R2，仅 LIBSQ_TEST_FAULT=crash_after_manifest
	// 时生效）：备份清单/账本已提交（MoveToBackup 完成）、操作记录已推进 placed、资源行软删
	// CAS 未执行——真实进程终止（计划 §6.2 矩阵行「文件移动或清单提交完成、资源软删更新未
	// 完成」）。此点落点为「行活+文件已移+归属可确定」，启动恢复经 resolvePlacedLike→
	// completeOwnedSoftDelete（CompleteSoftDeleteForRecovery，修订 R1）确定性自动收口。
	// 未设置环境变量时本行零行为差异
	crashPointAfterManifest()
	// 软删 CAS 更新与操作记录业务提交标记同事务（计划 §6.1：提交标记与最终业务更新同写）
	txErr := s.execSoftDeleteCommitted(ctx, opID, id, backupId)
	if txErr == nil {
		return backupId, nil
	}
	if errors.Is(txErr, errSoftDeleteRowTaken) {
		// CAS 零行：行已被其他操作完成。备份按操作身份保留待处理副本（引用保护由记录确认集
		// 承接，治理不清），不把他人完成的资源行纳入调用方回滚清单——「本次未执行」
		logger.Log.Warnw("软删 CAS 零行：资源行已被其他操作完成，备份保留待恢复", "opId", opID, "storeId", id, "backupId", backupId)
		s.advanceJournalWarn(ctx, opID, domain.StageMutationVerifyPending, "软删 CAS 零行：资源行已被其他操作完成", backupId)
		return 0, nil
	}
	// 事务失败：软删未发生（回滚），文件已入备份——明确的失败执行复原（目标位空闲才复原）
	logger.Log.Warnw("软删更新事务失败，转入补偿复原", "opId", opID, "storeId", id, "backupId", backupId, "error", txErr)
	s.advanceJournalWarn(ctx, opID, domain.StageMutationCompensating, fmt.Sprintf("软删更新事务失败: %v", txErr), backupId)
	s.compensateRestoreSource(ctx, opID, id, backupId, absPath)
	return 0, txErr
}

// execSoftDeleteCommitted 软删 CAS 更新 + 操作记录业务提交标记同事务执行；经事务执行器
// 开事务（dbFromCtx 形态并入），CAS 零行返回 errSoftDeleteRowTaken 哨兵（事务回滚）
func (s *Service) execSoftDeleteCommitted(ctx context.Context, opID string, id int64, backupId int64) error {
	committedAt := util.GetCurrentTimestamp()
	commit := func(txCtx context.Context) error {
		rows, err := s.repo.SoftDeleteWithBackupRows(txCtx, id, backupId)
		if err != nil {
			return err
		}
		if rows == 0 {
			return errSoftDeleteRowTaken
		}
		return s.mutationJournal.AdvanceStoreSoftDelete(txCtx, opID, domain.StageMutationCommitted, "", backupId, committedAt)
	}
	if s.transactor != nil {
		return s.transactor.ExecInTransaction(ctx, commit)
	}
	// 未装配事务执行器（测试/独立使用退化）：无同事务保证，顺序执行并显式告警
	logger.Log.Warnw("事务执行器未装配，软删与操作记录提交标记失去同事务保证（仅限测试与独立使用）", "opId", opID)
	return commit(ctx)
}

// concludeMoveFailure 移动失败收口：按备份账本实况落所有权记录并返回原错误（保全优先中断
// 调用方）。账本不存在（干净回滚/未发生）→ 失败终态收口；清单已提交（如跨卷「清单已提交、
// 删源待核验」的可诊断失败）或账本待决 → 待核验保留备份；认领能力缺失或查询失败 → 保守待核验
func (s *Service) concludeMoveFailure(ctx context.Context, opID string, moveErr error) error {
	failReason := fmt.Sprintf("备份移动失败: %v", moveErr)
	claimID, state := int64(0), claimStateUnavailable
	if claimer, ok := s.fileMover.(BackupClaimer); ok {
		claimID, claimErr := claimer.ClaimBackupByOperation(ctx, opID)
		switch {
		case claimErr == nil && claimID > 0:
			state = claimStateCommitted
		case errors.Is(claimErr, resourceMutation.ErrClaimOperationNotCommitted):
			state = claimStatePending
		case errors.Is(claimErr, resourceMutation.ErrClaimOperationUnknown):
			state = claimStateUnknown
		}
	}
	switch state {
	case claimStateCommitted:
		s.advanceJournalWarn(ctx, opID, domain.StageMutationVerifyPending, failReason+"（备份已提交待恢复）", claimID)
	case claimStatePending, claimStateUnavailable:
		s.advanceJournalWarn(ctx, opID, domain.StageMutationVerifyPending, failReason+"（备份账本待决）", 0)
	default:
		s.advanceJournalWarn(ctx, opID, domain.StageMutationDone, failReason, 0)
	}
	return moveErr
}

// claimState 移动失败后的备份账本判定结论
type claimState int

const (
	claimStateCommitted   claimState = iota // 清单已提交（已认领）
	claimStatePending                       // 账本在但清单未提交（待启动恢复收敛）
	claimStateUnknown                       // 账本不存在（干净回滚/未发生）
	claimStateUnavailable                   // 认领能力未装配或查询失败（保守待决）
)

// compensateRestoreSource 事务失败补偿：标记后把备份文件复原回源位（仅当目标位空闲——
// 禁止覆盖他方新代文件），复原成功即消费备份并把记录收口为失败终态（fail_reason 保留）；
// 目标被占用/复原失败/消费失败转待核验，引用保护由记录确认集承接，启动恢复续行
func (s *Service) compensateRestoreSource(ctx context.Context, opID string, id int64, backupId int64, absPath string) {
	compensator, ok := s.fileMover.(BackupCompensator)
	if !ok {
		s.advanceJournalWarn(ctx, opID, domain.StageMutationVerifyPending, "补偿复原能力未装配，保留待启动恢复收口", backupId)
		return
	}
	restored, err := compensator.RestoreBackupByIdIfTargetFree(ctx, backupId, absPath)
	if err != nil {
		s.advanceJournalWarn(ctx, opID, domain.StageMutationVerifyPending, fmt.Sprintf("补偿复原失败: %v", err), backupId)
		return
	}
	if !restored {
		s.advanceJournalWarn(ctx, opID, domain.StageMutationVerifyPending, "补偿复原目标位被占用（两边文件保留），保留待启动恢复收口", backupId)
		return
	}
	if err := compensator.DeleteBackup(ctx, backupId); err != nil {
		logger.Log.Warnw("补偿复原成功但备份清单行删除失败（交治理保留期清理）", "opId", opID, "backupId", backupId, "error", err)
	}
	s.advanceJournalWarn(ctx, opID, domain.StageMutationDone, "", 0)
	logger.Log.Infow("软删事务失败补偿完成：文件已复原回源位、备份已消费", "opId", opID, "storeId", id, "backupId", backupId)
}

// advanceJournalWarn 记账推进（失败仅告警，不改变主流程返回——所有权记录状态由下次
// 启动恢复按实况收敛）
func (s *Service) advanceJournalWarn(ctx context.Context, opID string, stage domain.ResourceMutationStage, failReason string, confirmBackupID int64) {
	if err := s.mutationJournal.AdvanceStoreSoftDelete(ctx, opID, stage, failReason, confirmBackupID, 0); err != nil {
		logger.Log.Warnw("推进软删操作记录失败（保留待启动恢复收敛）", "opId", opID, "stage", stage, "error", err)
	}
}

// DeletedStoreRowState 查询 store 行软删态（含已删行）——实现 resourceMutation.MutationStoreRows：
// 启动恢复按行实况判定「完成已能确认的软删」或保全待决
func (s *Service) DeletedStoreRowState(ctx context.Context, storeID int64) (rowFound bool, deleted bool, backupID int64, filePath string, err error) {
	row, err := s.repo.GetByIdUnscoped(ctx, storeID)
	if err != nil {
		return false, false, 0, "", err
	}
	if row == nil {
		return false, false, 0, "", nil
	}
	if row.BackupID.Valid {
		backupID = row.BackupID.Int64
	}
	if row.FilePath.Valid {
		filePath = row.FilePath.String
	}
	return true, row.DeletedAt > 0, backupID, filePath, nil
}

// LinkBackupToDeletedRow 已删行补写备份引用（守卫式）——实现 resourceMutation.MutationStoreRows
func (s *Service) LinkBackupToDeletedRow(ctx context.Context, storeID int64, filePath string, backupID int64) (bool, error) {
	return s.repo.LinkBackupToDeletedRow(ctx, storeID, filePath, backupID)
}

// ReviveCompensatedRow 补偿复原后复活软删受害行（「行+账+文件」同生共死）——实现
// resourceMutation.MutationStoreRows：compensating 记录的旧文件已复原回源位后，仍按本操作
// 备份保持软删的受害行随文件一并复活（整笔业务事务未提交的局部软删不构成最终状态）；
// 行内 backup_id 置空同时解除对备份清单行的外键引用，使备份可被消费删除
func (s *Service) ReviveCompensatedRow(ctx context.Context, storeID int64, filePath string, backupID int64) (bool, error) {
	return s.repo.ReviveCompensatedRow(ctx, storeID, filePath, backupID)
}

// CompleteSoftDeleteForRecovery 完成已确认归属的未竟软删（启动恢复自动收口，修订 R1）——
// 实现 resourceMutation.MutationStoreRows：软删 CAS（行活+路径守卫，SoftDeleteAliveRowWithBackup）
// 与操作记录业务提交标记（stage=committed、committed_at）同事务，与在线软删链
// execSoftDeleteCommitted 同型同事务路径（计划 §6.2「完成已能确认的软删」）；CAS 零行返回
// 未写入（行已被其他操作完成/路径漂移，调用方保全待决，不报错）
func (s *Service) CompleteSoftDeleteForRecovery(ctx context.Context, opID string, storeID int64, filePath string, backupID int64) (bool, error) {
	if s.mutationJournal == nil {
		return false, fmt.Errorf("完成未竟软删失败: 操作记录能力未装配（装配缺陷）")
	}
	committedAt := util.GetCurrentTimestamp()
	commit := func(txCtx context.Context) error {
		rows, err := s.repo.SoftDeleteAliveRowWithBackup(txCtx, storeID, filePath, backupID)
		if err != nil {
			return err
		}
		if rows == 0 {
			return errSoftDeleteRowTaken
		}
		return s.mutationJournal.AdvanceStoreSoftDelete(txCtx, opID, domain.StageMutationCommitted, "", backupID, committedAt)
	}
	if s.transactor != nil {
		if err := s.transactor.ExecInTransaction(ctx, commit); err != nil {
			if errors.Is(err, errSoftDeleteRowTaken) {
				return false, nil
			}
			return false, err
		}
		return true, nil
	}
	// 未装配事务执行器（测试/独立使用退化）：无同事务保证，顺序执行并显式告警
	logger.Log.Warnw("事务执行器未装配，恢复软删与操作记录提交标记失去同事务保证（仅限测试与独立使用）", "opId", opID)
	if err := commit(ctx); err != nil {
		if errors.Is(err, errSoftDeleteRowTaken) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// SoftDeleteAndDiscardFile 软删记录并废弃其文件（未完成行进入软删产道的分支：partial 文件无复原价值，
// 移入 backup/ 只会膨胀备份目录）。文件尽力删（扑空容忍+操作抑制登记），软删经 SoftDeleteWithBackup
// 单点写入（backup_id=NULL）。完成后行复活时无文件，交文件监控对账裁决。
// 阶段5 接入共享互斥（计划 §5.1「共享入口同样服从文件所有权」）：预读派生文件锁键，锁内
// 重读幂等后执行废弃与软删。互斥未装配（nil）退化无锁；调用方已持有同一路径文件锁时改走
// SoftDeleteAndDiscardFileSourceLocked（重复取锁会自我等待）
func (s *Service) SoftDeleteAndDiscardFile(ctx context.Context, id int64) error {
	if err := settings.RefuseIfUnconfigured(s.getWorkDir(), "persistentStore"); err != nil {
		return err
	}
	record, err := s.repo.GetById(ctx, id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return err
	}
	if record == nil {
		return nil
	}
	if s.mutationLocker != nil && record.FilePath.Valid && record.FilePath.String != "" {
		guard, lerr := s.mutationLocker.Acquire(ctx, resourceMutation.FileLockKey(s.getWorkDir(), filepath.ToSlash(record.FilePath.String)))
		if lerr != nil {
			return fmt.Errorf("废弃等待同源互斥失败: %w", lerr)
		}
		defer guard.Release()
		// 锁内重读：等待期间行可能已被他方处置（幂等）
		record, err = s.repo.GetById(ctx, id)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}
		if record == nil {
			return nil
		}
	}
	return s.softDeleteAndDiscardEstablished(ctx, record)
}

// SoftDeleteAndDiscardFileSourceLocked 调用方已持有源文件互斥的废弃软删（锁凭据显式传递——
// 锁不可重入）。lockedRelPath 为调用方持有锁的文件相对路径（relPath 域，入口规范化正斜杠）：
// 行实际路径与之不符时显式失败（锁范围漂移，不静默无保护删除）；行不存在/已删行幂等返回。
// 互斥未装配时拒绝执行（装配缺陷）
func (s *Service) SoftDeleteAndDiscardFileSourceLocked(ctx context.Context, id int64, lockedRelPath string) error {
	if s.mutationLocker == nil {
		return fmt.Errorf("调用方声称已持有源文件互斥，但互斥能力未装配（装配缺陷）")
	}
	if err := settings.RefuseIfUnconfigured(s.getWorkDir(), "persistentStore"); err != nil {
		return err
	}
	record, err := s.repo.GetById(ctx, id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		return err
	}
	if record == nil {
		return nil
	}
	if record.FilePath.Valid && record.FilePath.String != "" &&
		filepath.ToSlash(record.FilePath.String) != filepath.ToSlash(lockedRelPath) {
		return fmt.Errorf("源文件锁凭据与行路径漂移(锁定=%s 行=%s)，拒绝无保护废弃", lockedRelPath, record.FilePath.String)
	}
	return s.softDeleteAndDiscardEstablished(ctx, record)
}

// softDeleteAndDiscardEstablished 废弃 + 软删主体（锁已由入口建立）
func (s *Service) softDeleteAndDiscardEstablished(ctx context.Context, record *domain.PersistentStore) error {
	if record.FilePath.Valid && record.FilePath.String != "" {
		s.CleanupFile(record.FilePath.String)
	}
	return s.repo.SoftDeleteWithBackup(ctx, record.GetID(), 0)
}

// RestoreByIds 批量复活记录（清软删标志与 backup_id，复原链：文件还原回 store/ 后调用）
func (s *Service) RestoreByIds(ctx context.Context, ids []int64) error {
	return s.repo.RestoreByIds(ctx, ids)
}

// ListByIdsIncludeDeleted 按 ID 集合查记录行（含已删行；复原/彻底删除链取行内 backup_id 与 file_path）
func (s *Service) ListByIdsIncludeDeleted(ctx context.Context, ids []int64) []*domain.PersistentStore {
	if len(ids) == 0 {
		return []*domain.PersistentStore{}
	}
	idVals := make([]any, len(ids))
	for i, id := range ids {
		idVals[i] = id
	}
	records, err := s.repo.List(ctx, &database.QueryOption{
		Conditions:     []clause.Expression{clause.IN{Column: "id", Values: idVals}},
		IncludeDeleted: true,
	})
	if err != nil {
		logger.Log.Warnw("按 ID 批量查询 store 记录（含删）失败", "error", err)
		return []*domain.PersistentStore{}
	}
	return records
}

// Exists 检查文件是否存在（记录存在且磁盘文件存在）
func (s *Service) Exists(ctx context.Context, id int64) bool {
	record, err := s.repo.GetById(ctx, id)
	if err != nil || record == nil {
		return false
	}
	if !record.FilePath.Valid {
		return false
	}
	workDir := s.getWorkDir()
	absPath := filepath.Join(workDir, record.FilePath.String)
	_, err = os.Stat(absPath)
	return err == nil
}

// GetAbsPath 获取记录对应文件的绝对路径
func (s *Service) GetAbsPath(store *domain.PersistentStore) string {
	if store == nil || !store.FilePath.Valid {
		return ""
	}
	workDir := s.getWorkDir()
	return filepath.Join(workDir, store.FilePath.String)
}

// ResolveFileState 按相对路径解析记录状态（含已删行；活行优先，全删时取最新删代）
// completed = 文件曾完整落盘；deleted = 记录已软删（文件移 backup 或外部裁决失效）；
// backupId = 行内嵌的备份清单行 ID（0 = 无备份，行内存储 NULL=无备份），供已删分支定位备份文件
// 无记录时 completed=true 兜底（向后兼容：按磁盘文件 fallback，如 store/ 白名单内的非受管文件）
func (s *Service) ResolveFileState(ctx context.Context, relPath string) (completed bool, deleted bool, backupId int64) {
	activeOpt := &database.QueryOption{
		Conditions: []clause.Expression{clause.Eq{Column: "file_path", Value: relPath}},
		Limit:      1,
	}
	if records, err := s.repo.List(ctx, activeOpt); err == nil && len(records) > 0 {
		return records[0].CompletedAt > 0, false, records[0].BackupID.Int64
	}
	deletedOpt := &database.QueryOption{
		Conditions: []clause.Expression{
			clause.Eq{Column: "file_path", Value: relPath},
			clause.Expr{SQL: "deleted_at > 0"},
		},
		OrderBy:        []clause.Expression{clause.OrderBy{Columns: []clause.OrderByColumn{{Column: clause.Column{Name: "deleted_at"}, Desc: true}}}},
		IncludeDeleted: true,
		Limit:          1,
	}
	if records, err := s.repo.List(ctx, deletedOpt); err == nil && len(records) > 0 {
		return records[0].CompletedAt > 0, true, records[0].BackupID.Int64
	}
	return true, false, 0
}

// ResolveStorePath 解析存储相对路径为绝对路径
// relPath: 相对于 {workDir} 的路径
func (s *Service) ResolveStorePath(relPath string) string {
	if strings.TrimSpace(relPath) == "" {
		return ""
	}
	workDir := s.getWorkDir()
	return filepath.Join(workDir, relPath)
}

// Name 引用方展示名（实现 backupGovernance.BackupReferencer：监视哨统计分组与备份管理面板用）
func (s *Service) Name() string {
	return "作品存储"
}

// ListReferencedBackupIDs 全量行内引用的备份清单行 ID（实现 backupGovernance.BackupReferencer）。
// 含已删行——软删行是合法引用者（回收站待复原），漏含即活备份被治理误判无主清删
func (s *Service) ListReferencedBackupIDs(ctx context.Context) ([]int64, error) {
	return s.repo.ListReferencedBackupIds(ctx)
}

// ClearBackupRefsByBackupIDs 按引用目标清 backup_id（实现 backupGovernance.BackupReferencer：
// 治理方算出悬空 ID 后调用）。含已删行
func (s *Service) ClearBackupRefsByBackupIDs(ctx context.Context, ids []int64) error {
	return s.repo.ClearBackupRefsByBackupIds(ctx, ids)
}

// ClearIllegalAliveBackupRefs 清活行携带备份引用的非法态列（实现
// backupGovernance.IllegalBackupRefSanitizer）。构造上不可达：backup_id 与 deleted_at 单条
// UPDATE 同生共死、复原双列同清——检出即外部直改数据库痕迹，返回受影响行数
func (s *Service) ClearIllegalAliveBackupRefs(ctx context.Context) (int64, error) {
	return s.repo.ClearIllegalAliveBackupRefs(ctx)
}
