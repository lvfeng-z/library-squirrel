package persistentStore

import (
	"context"
	"strings"

	domain "github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/database"
	"github.com/library-squirrel/backend/util"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// PersistentStoreRepository 文件持久存储仓储实现
type PersistentStoreRepository struct {
	*database.BaseRepository[domain.PersistentStore]
	// journalRepo 入库登记表仓储（store_ingest_journal——persistent_store 自有账本，
	// 与 store 行同库，经独立泛型仓储实例获得 BaseRepository 全套能力）
	journalRepo *database.BaseRepository[domain.StoreIngestJournal]
}

// NewRepository 创建文件持久存储仓储
func NewRepository(db *gorm.DB) *PersistentStoreRepository {
	return &PersistentStoreRepository{
		BaseRepository: database.NewBaseRepository[domain.PersistentStore](db),
		journalRepo:    database.NewBaseRepository[domain.StoreIngestJournal](db),
	}
}

// CreateIngestJournals 批量登记入库意图（每文件一行；单条 INSERT 语句随语句提交——
// 登记独立于调用方后续的业务事务，进程在任何时点崩溃后启动恢复都能凭登记行收口）。
// ID 经切片指针回填
func (r *PersistentStoreRepository) CreateIngestJournals(ctx context.Context, rows []*domain.StoreIngestJournal) error {
	return r.journalRepo.CreateBatch(ctx, rows)
}

// ListIngestJournals 全量列出登记行（启动恢复逐行收口）
func (r *PersistentStoreRepository) ListIngestJournals(ctx context.Context) ([]*domain.StoreIngestJournal, error) {
	return r.journalRepo.List(ctx, &database.QueryOption{})
}

// ListIngestJournalsByIds 按 ID 批量查登记行（落位与撤回取回登记内容）
func (r *PersistentStoreRepository) ListIngestJournalsByIds(ctx context.Context, ids []int64) ([]*domain.StoreIngestJournal, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	return r.journalRepo.List(ctx, &database.QueryOption{
		Conditions: []clause.Expression{
			clause.IN{Column: "id", Values: util.ToAnySlice(ids)},
		},
	})
}

// DeleteIngestJournalsByIds 批量物理删登记行（表无软删列，DELETE 即物理删；登记行生命
// 周期止于提交/撤回/恢复的收口）。dbFromCtx 模式：CommitIngest 在调用方事务内删行，
// 与建 persistent_store 行同事务
func (r *PersistentStoreRepository) DeleteIngestJournalsByIds(ctx context.Context, ids []int64) error {
	return r.journalRepo.DeleteBatch(ctx, ids)
}

// GetByFilePath 根据文件路径获取记录
func (r *PersistentStoreRepository) GetByFilePath(ctx context.Context, filePath string) (*domain.PersistentStore, error) {
	opt := &database.QueryOption{
		Conditions: []clause.Expression{
			clause.Eq{Column: "file_path", Value: filePath},
		},
		Limit: 1,
	}
	list, err := r.BaseRepository.List(ctx, opt)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, nil
	}
	return list[0], nil
}

// ExistsByFilePath 检查文件路径是否已存在记录
func (r *PersistentStoreRepository) ExistsByFilePath(ctx context.Context, filePath string) bool {
	record, err := r.GetByFilePath(ctx, filePath)
	if err != nil {
		return false
	}
	return record != nil
}

// ListByIds 根据ID列表批量查询（软删行经 GORM scope 自动排除）
func (r *PersistentStoreRepository) ListByIds(ctx context.Context, ids []int64) ([]*domain.PersistentStore, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	opt := &database.QueryOption{
		Conditions: []clause.Expression{
			clause.IN{Column: "id", Values: util.ToAnySlice(ids)},
		},
	}
	return r.List(ctx, opt)
}

// dbFromCtx 获取当前 context 对应的 GORM DB 实例，支持事务感知
func (r *PersistentStoreRepository) dbFromCtx(ctx context.Context) *gorm.DB {
	return database.DBFromContext(ctx, r.GORM())
}

// DeleteUnscopedByIds 批量物理删除记录（单条 DELETE IN）。dbFromCtx 模式：可安全用于事务内
// （作品彻底删除链在事务内调用）。目标为已软删行时 HardDelete 的 GetById 会静默跳过，故走此直删
func (r *PersistentStoreRepository) DeleteUnscopedByIds(ctx context.Context, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	return r.dbFromCtx(ctx).WithContext(ctx).
		Unscoped().
		Where("id IN ?", ids).
		Delete(new(domain.PersistentStore)).Error
}

// RestoreByIds 批量清软删标志与备份引用（复原链：文件还原回 store/ 后记录复活，
// backup_id 指向的清单行已随还原删除故一并清空；Unscoped 逃逸 Update 的软删过滤）。
// dbFromCtx 模式：复原/失败回滚/置换链编排方可能包事务，可安全用于事务内
func (r *PersistentStoreRepository) RestoreByIds(ctx context.Context, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	return r.dbFromCtx(ctx).WithContext(ctx).
		Unscoped().
		Model(new(domain.PersistentStore)).
		Where("id IN ?", ids).
		Updates(map[string]any{"deleted_at": 0, "backup_id": nil}).Error
}

// SoftDeleteWithBackup 软删记录并写入备份清单行引用（单条 UPDATE 同生共死：
// 文件移动入 backup/ 成功后调用，backup_id 与 deleted_at 原子落盘；backupId<=0 表无备份的软删，
// 行内引用写 NULL）。dbFromCtx 模式：置换/替换链编排方可能包事务，可安全用于事务内
func (r *PersistentStoreRepository) SoftDeleteWithBackup(ctx context.Context, id int64, backupId int64) error {
	backupRef := any(backupId)
	if backupId <= 0 {
		backupRef = nil
	}
	return r.dbFromCtx(ctx).WithContext(ctx).
		Unscoped().
		Model(new(domain.PersistentStore)).
		Where("id = ? AND deleted_at = 0", id).
		Updates(map[string]any{
			"deleted_at": util.GetCurrentTimestamp(),
			"backup_id":  backupRef,
		}).Error
}

// SoftDeleteWithBackupRows 软删并写备份引用，返回受影响行数（CAS 行数核验，计划 §5.1
// 「软删更新检查受影响行数」）：0 = 行已被其他操作软删（或物理清除）——调用方按操作
// 所有权判定归属，不得把他人完成的资源行纳入自己的回滚清单。dbFromCtx 模式可入事务
func (r *PersistentStoreRepository) SoftDeleteWithBackupRows(ctx context.Context, id int64, backupId int64) (int64, error) {
	backupRef := any(backupId)
	if backupId <= 0 {
		backupRef = nil
	}
	result := r.dbFromCtx(ctx).WithContext(ctx).
		Unscoped().
		Model(new(domain.PersistentStore)).
		Where("id = ? AND deleted_at = 0", id).
		Updates(map[string]any{
			"deleted_at": util.GetCurrentTimestamp(),
			"backup_id":  backupRef,
		})
	return result.RowsAffected, result.Error
}

// SoftDeleteAliveRowWithBackup 软删活行并写备份引用（启动恢复自动收口专用，路径守卫）：
// 行活（deleted_at=0）且行内路径与操作记录受害路径一致才写——守卫把「核验→更新」窗口内
// 的换代/路径漂移一并拒绝（计划 §6.2「数据库唯一索引和文件存在检查均不能独立证明归属」
// 的收口侧防线）。返回受影响行数（0=守卫未命中，调用方保全待决）。dbFromCtx 模式可入事务
func (r *PersistentStoreRepository) SoftDeleteAliveRowWithBackup(ctx context.Context, id int64, filePath string, backupId int64) (int64, error) {
	result := r.dbFromCtx(ctx).WithContext(ctx).
		Unscoped().
		Model(new(domain.PersistentStore)).
		Where("id = ? AND deleted_at = 0 AND file_path = ?", id, filePath).
		Updates(map[string]any{
			"deleted_at": util.GetCurrentTimestamp(),
			"backup_id":  backupId,
		})
	return result.RowsAffected, result.Error
}

// LinkBackupToDeletedRow 已删行补写备份引用（启动恢复「完成已能确认的软删」）：守卫式
// 单条 UPDATE——行存在且已删、行内引用为空、行内路径与操作记录受害路径一致才写；
// 返回是否写入（0 行=守卫未命中，调用方保全待决）。dbFromCtx 模式可入事务
func (r *PersistentStoreRepository) LinkBackupToDeletedRow(ctx context.Context, id int64, filePath string, backupId int64) (bool, error) {
	result := r.dbFromCtx(ctx).WithContext(ctx).
		Unscoped().
		Model(new(domain.PersistentStore)).
		Where("id = ? AND deleted_at > 0 AND backup_id IS NULL AND file_path = ?", id, filePath).
		Update("backup_id", backupId)
	return result.RowsAffected > 0, result.Error
}

// ReviveCompensatedRow 补偿复原后复活软删受害行（启动恢复 compensating 收口，
// 「行+账+文件」同生共死——cp-oldmoved1 缺口修复）：守卫式单条 UPDATE——行已删、行内
// 备份引用指向本操作备份、行内路径与操作记录受害路径一致才复活（deleted_at=0、backup_id
// 置空，解除对备份清单行的外键引用使备份可消费）。返回是否写入（0 行=行已被他方处理或
// 已复活，调用方按实况收口，不阻断复原后的备份消费）。dbFromCtx 模式可入事务
func (r *PersistentStoreRepository) ReviveCompensatedRow(ctx context.Context, id int64, filePath string, backupId int64) (bool, error) {
	result := r.dbFromCtx(ctx).WithContext(ctx).
		Unscoped().
		Model(new(domain.PersistentStore)).
		Where("id = ? AND deleted_at > 0 AND backup_id = ? AND file_path = ?", id, backupId, filePath).
		Updates(map[string]any{
			"deleted_at": 0,
			"backup_id":  nil,
		})
	return result.RowsAffected > 0, result.Error
}

// NormalizeFilePaths 将 file_path 中的反斜杠统一为正斜杠（符合存储规范）
// 幂等：无反斜杠时无操作。返回受影响行数
func (r *PersistentStoreRepository) NormalizeFilePaths(ctx context.Context) (int64, error) {
	result := r.dbFromCtx(ctx).WithContext(ctx).Exec(
		"UPDATE persistent_store SET file_path = REPLACE(file_path, '\\', '/') WHERE file_path LIKE '%\\%'",
	)
	return result.RowsAffected, result.Error
}

// RenameDirectoryPrefix 批量替换 file_path 的目录前缀（目录改名同步：oldPrefix/ → newPrefix/）
// 匹配 oldPrefix 开头的所有下级文件路径。返回受影响行数
func (r *PersistentStoreRepository) RenameDirectoryPrefix(ctx context.Context, oldPrefix string, newPrefix string) (int64, error) {
	// DB file_path 统一正斜杠，入参规范化防 Windows 反斜杠导致匹配失败
	oldPrefix = strings.ReplaceAll(oldPrefix, "\\", "/")
	newPrefix = strings.ReplaceAll(newPrefix, "\\", "/")
	// 用 GLOB 而非 LIKE：GLOB 区分大小写→走 file_path 索引（LIKE 默认不区分大小写→全表扫）
	result := r.dbFromCtx(ctx).WithContext(ctx).Exec(
		"UPDATE persistent_store SET file_path = REPLACE(file_path, ?, ?) WHERE file_path GLOB ?",
		oldPrefix+"/", newPrefix+"/", oldPrefix+"/*",
	)
	return result.RowsAffected, result.Error
}

// ListReferencedBackupIds 全量投影行内引用的备份清单行 ID（DISTINCT backup_id WHERE backup_id IS NOT NULL）。
// Unscoped 含已删行——软删行是合法引用者（回收站待复原），GORM 默认软删 scope 排除即活备份被误判无主
func (r *PersistentStoreRepository) ListReferencedBackupIds(ctx context.Context) ([]int64, error) {
	var ids []int64
	err := r.dbFromCtx(ctx).WithContext(ctx).
		Unscoped().
		Model(new(domain.PersistentStore)).
		Where("backup_id IS NOT NULL").
		Distinct().
		Pluck("backup_id", &ids).Error
	return ids, err
}

// ClearBackupRefsByBackupIds 按引用目标清 backup_id（悬空引用清列）。
// Unscoped 含已删行——已删行持有引用同样须清
func (r *PersistentStoreRepository) ClearBackupRefsByBackupIds(ctx context.Context, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	return r.dbFromCtx(ctx).WithContext(ctx).
		Unscoped().
		Model(new(domain.PersistentStore)).
		Where("backup_id IN ?", ids).
		Update("backup_id", nil).Error
}

// ClearIllegalAliveBackupRefs 清活行（deleted_at=0）携带备份引用的非法态列，返回受影响行数。
// 构造上不可达（backup_id 与 deleted_at 单条 UPDATE 同生共死、复原双列同清），防御外部直改数据库
func (r *PersistentStoreRepository) ClearIllegalAliveBackupRefs(ctx context.Context) (int64, error) {
	result := r.dbFromCtx(ctx).WithContext(ctx).
		Unscoped().
		Model(new(domain.PersistentStore)).
		Where("deleted_at = 0 AND backup_id IS NOT NULL").
		Update("backup_id", nil)
	return result.RowsAffected, result.Error
}
