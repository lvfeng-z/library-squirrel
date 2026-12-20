package download

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/library-squirrel/backend/base/model"
	"github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/database"
	"github.com/library-squirrel/backend/taskManager"
	"github.com/library-squirrel/backend/util"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// WorkTaskRepository 作品任务领域行仓储。BaseRepository 以私有字段组合——
// 通用写方法（可直写任意主键的 Create/Save/Updates）不外漏，写路径收口到 ForTask 后缀方法族
type WorkTaskRepository struct {
	base *database.BaseRepository[entity.WorkTask]
}

// NewWorkTaskRepository 创建作品任务领域行仓储
func NewWorkTaskRepository(db *gorm.DB) *WorkTaskRepository {
	return &WorkTaskRepository{
		base: database.NewBaseRepository[entity.WorkTask](db),
	}
}

// dbFromCtx 从 context 获取事务 DB，无事务时返回默认 DB
func (r *WorkTaskRepository) dbFromCtx(ctx context.Context) *gorm.DB {
	return database.DBFromContext(ctx, r.base.GORM())
}

// CreateForTask 为任务 taskID 建作品任务领域行。领域行主键与核心行共享值：
// 入参对象携带的 id 一律覆写为 taskID（不信任调用方赋值）；非正任务 id 拒绝写入
func (r *WorkTaskRepository) CreateForTask(ctx context.Context, taskID int64, wt *entity.WorkTask) error {
	if taskID <= 0 {
		return fmt.Errorf("创建 work_task 领域行失败: 所属任务 ID 须为正数，实际 %d", taskID)
	}
	wt.SetID(taskID)
	fillSharedKeyTimestamps(wt.BaseEntity)
	return r.base.Create(ctx, wt)
}

// SaveForTask 为任务 taskID 全字段 UPSERT 作品任务领域行（GORM Save 语义：存在即完整替换）。
// 主键同样覆写为 taskID，不信任调用方赋值；供通用编辑端点写领域行，执行面写入走 CreateForTask/原生 SQL
func (r *WorkTaskRepository) SaveForTask(ctx context.Context, taskID int64, wt *entity.WorkTask) error {
	if taskID <= 0 {
		return fmt.Errorf("保存 work_task 领域行失败: 所属任务 ID 须为正数，实际 %d", taskID)
	}
	wt.SetID(taskID)
	fillSharedKeyTimestamps(wt.BaseEntity)
	return r.base.Save(ctx, wt)
}

// CreateBatchForTask 批量建作品任务领域行：各领域行须已持核心行共享主键（核心行批量落库后
// 由调用方回填 id），任一 id 非正即拒绝整批
func (r *WorkTaskRepository) CreateBatchForTask(ctx context.Context, wts []*entity.WorkTask) error {
	if len(wts) == 0 {
		return nil
	}
	for _, wt := range wts {
		if wt.GetID() <= 0 {
			return fmt.Errorf("批量创建 work_task 领域行失败: 领域行须已持核心行 id，实际 %d", wt.GetID())
		}
		fillSharedKeyTimestamps(wt.BaseEntity)
	}
	return r.base.CreateBatch(ctx, wts)
}

// GetById 按共享主键（=所属任务 id）查询领域行
func (r *WorkTaskRepository) GetById(ctx context.Context, id int64) (*entity.WorkTask, error) {
	return r.base.GetById(ctx, id)
}

// ListByIds 按共享主键集合批量查询领域行（树/分页双查的领域行装配步）
func (r *WorkTaskRepository) ListByIds(ctx context.Context, ids []int64) (map[int64]*entity.WorkTask, error) {
	result := make(map[int64]*entity.WorkTask, len(ids))
	if len(ids) == 0 {
		return result, nil
	}
	vals := make([]any, len(ids))
	for i, id := range ids {
		vals[i] = id
	}
	rows, err := r.base.List(ctx, &database.QueryOption{
		Conditions: []clause.Expression{clause.IN{Column: clause.Column{Name: "id"}, Values: vals}},
	})
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		result[row.GetID()] = row
	}
	return result, nil
}

// pluginIdentityChunkRows 插件身份窄投影的切块行数上限：每行恰一个绑定变量（id），
// 取值远低于批量状态写入的绑定变量预算口径（task.BatchSetStatusChunkRows 的推导上界
// 32766，见 backend/task/repository.go），整批 21k 行分 3 块执行
const pluginIdentityChunkRows = 8192

// ListPluginIdentities 按共享主键集合批量窄投影插件任务身份（仅 id/plugin_public_id/
// plugin_extension_id 三列，不携带领域载荷）：树装载一次取得任务管理器通知跳过判定的
// （插件, 条目）寻址键，暂停路径不得为判定逐任务查库。行缺失或身份字段为空的条目不写入
// 结果映射（身份不确定→判定保守通知）。绑定变量按 pluginIdentityChunkRows 切块顺序执行
func (r *WorkTaskRepository) ListPluginIdentities(ctx context.Context, ids []int64) (map[int64]taskManager.PluginTaskIdentity, error) {
	result := make(map[int64]taskManager.PluginTaskIdentity, len(ids))
	if len(ids) == 0 {
		return result, nil
	}
	for start := 0; start < len(ids); start += pluginIdentityChunkRows {
		end := min(start+pluginIdentityChunkRows, len(ids))
		var rows []struct {
			ID                int64          `gorm:"column:id"`
			PluginPublicID    sql.NullString `gorm:"column:plugin_public_id"`
			PluginExtensionID sql.NullString `gorm:"column:plugin_extension_id"`
		}
		err := r.dbFromCtx(ctx).WithContext(ctx).
			Table(entity.WorkTask{}.TableName()).
			Select("id", "plugin_public_id", "plugin_extension_id").
			Where("id IN ?", ids[start:end]).
			Scan(&rows).Error
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			result[row.ID] = taskManager.PluginTaskIdentity{
				PluginPublicId:    row.PluginPublicID.String,
				PluginExtensionId: row.PluginExtensionID.String,
			}
		}
	}
	return result, nil
}

// UpdateRedownloadSections 批量更新任务的板块重执行选择(store_roles + include_work_info)（作品任务领域行）。
// include_work_info 经 map 写入规避 GORM Updates 跳零值（置 false 须落库）
func (r *WorkTaskRepository) UpdateRedownloadSections(ctx context.Context, taskIds []int64, storeRoles sql.NullString, includeWorkInfo bool) error {
	if len(taskIds) == 0 {
		return nil
	}
	result := r.dbFromCtx(ctx).WithContext(ctx).Model(&entity.WorkTask{}).Where("id IN ?", taskIds).
		Updates(map[string]any{
			"store_roles":       storeRoles,
			"include_work_info": includeWorkInfo,
		})
	return result.Error
}

// fillSharedKeyTimestamps 共享主键非零时 BaseRepository.Create/Save 不补 CreateTime
// （其自动填充以零主键为条件），零值时间戳在此补齐；调用方已带核心行时间戳（同事务同值场景）则不覆盖
func fillSharedKeyTimestamps(base *model.BaseEntity) {
	if base.GetCreateTime() == 0 {
		base.SetCreateTime(util.GetCurrentTimestamp())
	}
}
