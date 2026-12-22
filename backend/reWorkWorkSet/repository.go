package reWorkWorkSet

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/library-squirrel/backend/base/constant"
	domain "github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/database"
	"github.com/library-squirrel/backend/util"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ReWorkWorkSetRepository 作品-作品集关联仓储实现
type ReWorkWorkSetRepository struct {
	*database.BaseRepository[domain.ReWorkWorkSet]
}

// NewRepository 创建关联仓储
func NewRepository(db *gorm.DB) *ReWorkWorkSetRepository {
	return &ReWorkWorkSetRepository{
		BaseRepository: database.NewBaseRepository[domain.ReWorkWorkSet](db),
	}
}

// dbFromCtx 获取当前 context 对应的 GORM DB 实例，支持事务感知
func (r *ReWorkWorkSetRepository) dbFromCtx(ctx context.Context) *gorm.DB {
	return database.DBFromContext(ctx, r.BaseRepository.GORM())
}

// DeleteByWorkAndWorkSet 根据作品ID和作品集ID删除
func (r *ReWorkWorkSetRepository) DeleteByWorkAndWorkSet(ctx context.Context, workId, workSetId int64) error {
	return r.dbFromCtx(ctx).
		WithContext(ctx).
		Where("work_id = ? AND work_set_id = ?", workId, workSetId).
		Delete(new(domain.ReWorkWorkSet)).Error
}

// DeleteByWorkSetId 根据作品集ID删除所有关联
func (r *ReWorkWorkSetRepository) DeleteByWorkSetId(ctx context.Context, workSetId int64) error {
	return r.dbFromCtx(ctx).
		WithContext(ctx).
		Where("work_set_id = ?", workSetId).
		Delete(new(domain.ReWorkWorkSet)).Error
}

// DeleteByWorkId 根据作品ID删除所有关联
func (r *ReWorkWorkSetRepository) DeleteByWorkId(ctx context.Context, workId int64) error {
	return r.dbFromCtx(ctx).
		WithContext(ctx).
		Where("work_id = ?", workId).
		Delete(new(domain.ReWorkWorkSet)).Error
}

// DeletePluginByWorkIdExcluding 删除作品插件来源的作品集成员关联中不在 keepWorkSetIds 内的行
// （重拉窄域重建用：站点移出合集时插件本次未声明的成员关联自动清理；用户来源关联——手动挂联/
// 物理纳入复制——与本次声明的关联均不动）。keepWorkSetIds 空 = 清空该作品全部插件来源成员关联
func (r *ReWorkWorkSetRepository) DeletePluginByWorkIdExcluding(ctx context.Context, workId int64, keepWorkSetIds []int64) error {
	query := r.dbFromCtx(ctx).
		WithContext(ctx).
		Where("work_id = ? AND source = ?", workId, constant.PLUGIN)
	if len(keepWorkSetIds) > 0 {
		query = query.Where("work_set_id NOT IN ?", keepWorkSetIds)
	}
	return query.Delete(new(domain.ReWorkWorkSet)).Error
}

// ListByWorkSetId 查询作品集关联的所有作品ID
func (r *ReWorkWorkSetRepository) ListByWorkSetId(ctx context.Context, workSetId int64) ([]int64, error) {
	var workIds []int64
	err := r.dbFromCtx(ctx).
		WithContext(ctx).
		Model(new(domain.ReWorkWorkSet)).
		Where("work_set_id = ?", workSetId).
		Order("sort_order ASC").
		Pluck("work_id", &workIds).Error
	return workIds, err
}

// ListByWorkId 查询作品关联的所有作品集ID
func (r *ReWorkWorkSetRepository) ListByWorkId(ctx context.Context, workId int64) ([]int64, error) {
	var workSetIds []int64
	err := r.dbFromCtx(ctx).
		WithContext(ctx).
		Model(new(domain.ReWorkWorkSet)).
		Where("work_id = ?", workId).
		Pluck("work_set_id", &workSetIds).Error
	return workSetIds, err
}

// ListWorkIdsByWorkSetIds 批量查询多个作品集关联的去重作品ID（传递包含原语用，消除 N+1）
func (r *ReWorkWorkSetRepository) ListWorkIdsByWorkSetIds(ctx context.Context, workSetIds []int64) ([]int64, error) {
	if len(workSetIds) == 0 {
		return []int64{}, nil
	}
	var workIds []int64
	err := r.dbFromCtx(ctx).
		WithContext(ctx).
		Model(new(domain.ReWorkWorkSet)).
		Where("work_set_id IN ?", workSetIds).
		Pluck("DISTINCT work_id", &workIds).Error
	return workIds, err
}

// ListRelationsByWorkId 查询作品关联的所有作品集关联记录（原始实体，含 sort_order）
func (r *ReWorkWorkSetRepository) ListRelationsByWorkId(ctx context.Context, workId int64) ([]*domain.ReWorkWorkSet, error) {
	var items []*domain.ReWorkWorkSet
	err := r.dbFromCtx(ctx).
		WithContext(ctx).
		Where("work_id = ?", workId).
		Find(&items).Error
	return items, err
}

// GetByWorkAndWorkSet 根据作品ID和作品集ID获取关联
func (r *ReWorkWorkSetRepository) GetByWorkAndWorkSet(ctx context.Context, workId, workSetId int64) (*domain.ReWorkWorkSet, error) {
	var result domain.ReWorkWorkSet
	err := r.dbFromCtx(ctx).
		WithContext(ctx).
		Where("work_id = ? AND work_set_id = ?", workId, workSetId).
		First(&result).Error
	if err != nil {
		return nil, err
	}
	return &result, nil
}

// CountByWorkSetId 统计作品集关联的作品数量
func (r *ReWorkWorkSetRepository) CountByWorkSetId(ctx context.Context, workSetId int64) (int64, error) {
	var count int64
	err := r.dbFromCtx(ctx).
		WithContext(ctx).
		Model(new(domain.ReWorkWorkSet)).
		Where("work_set_id = ?", workSetId).
		Count(&count).Error
	return count, err
}

// UpdateSortOrder 更新排序顺序
func (r *ReWorkWorkSetRepository) UpdateSortOrder(ctx context.Context, workId, workSetId int64, sortOrder int) error {
	return r.dbFromCtx(ctx).
		WithContext(ctx).
		Model(new(domain.ReWorkWorkSet)).
		Where("work_id = ? AND work_set_id = ?", workId, workSetId).
		Update("sort_order", sortOrder).Error
}

// UpdateSortOrders 批量更新排序顺序
func (r *ReWorkWorkSetRepository) UpdateSortOrders(ctx context.Context, workSetId int64, sortOrders map[int64]int) error {
	if len(sortOrders) == 0 {
		return nil
	}
	return r.dbFromCtx(ctx).
		WithContext(ctx).
		Model(new(domain.ReWorkWorkSet)).
		Where("work_set_id = ?", workSetId).
		Where("work_id IN ?", getMapKeys(sortOrders)).
		Updates(map[string]any{
			"sort_order":  gorm.Expr(buildCaseExpression(sortOrders)),
			"update_time": util.GetCurrentTimestamp(),
		}).Error
}

// UpdateSiteSortOrders 批量更新原站排序顺序（写 site_sort_order 列，不影响本地 sort_order）
func (r *ReWorkWorkSetRepository) UpdateSiteSortOrders(ctx context.Context, workSetId int64, sortOrders map[int64]int) error {
	if len(sortOrders) == 0 {
		return nil
	}
	return r.dbFromCtx(ctx).
		WithContext(ctx).
		Model(new(domain.ReWorkWorkSet)).
		Where("work_set_id = ?", workSetId).
		Where("work_id IN ?", getMapKeys(sortOrders)).
		Updates(map[string]any{
			"site_sort_order": gorm.Expr(buildCaseExpression(sortOrders)),
			"update_time":     util.GetCurrentTimestamp(),
		}).Error
}

// ApplySiteOrder 把作品集的原站序(site_sort_order)拷贝到本地序(sort_order)，仅对 site_sort_order 非空成员
func (r *ReWorkWorkSetRepository) ApplySiteOrder(ctx context.Context, workSetId int64) error {
	return r.dbFromCtx(ctx).
		WithContext(ctx).
		Model(new(domain.ReWorkWorkSet)).
		Where("work_set_id = ? AND site_sort_order IS NOT NULL", workSetId).
		Update("sort_order", gorm.Expr("site_sort_order")).Error
}

// getMapKeys 获取map的key列表
func getMapKeys(m map[int64]int) []int64 {
	keys := make([]int64, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

// buildCaseExpression 构建CASE表达式
func buildCaseExpression(sortOrders map[int64]int) string {
	var cases []string
	for workId, order := range sortOrders {
		cases = append(cases, fmt.Sprintf("WHEN %d THEN %d", workId, order))
	}
	return "CASE work_id " + strings.Join(cases, " ") + " END"
}

// SaveBatchOnConflict 批量保存，遇 (work_id, work_set_id) 唯一冲突跳过该行（OnConflict DoNothing）
// 物理纳入复制用：单条重复不拒绝整批（决策7）
func (r *ReWorkWorkSetRepository) SaveBatchOnConflict(ctx context.Context, reWorkWorkSets []*domain.ReWorkWorkSet) error {
	if len(reWorkWorkSets) == 0 {
		return nil
	}
	now := util.GetCurrentTimestamp()
	for _, rel := range reWorkWorkSets {
		if rel.GetID() == 0 {
			rel.SetCreateTime(now)
		}
		rel.SetUpdateTime(now)
	}
	return r.dbFromCtx(ctx).
		WithContext(ctx).
		Clauses(clause.OnConflict{DoNothing: true}).
		Create(reWorkWorkSets).Error
}

// MaxSortOrderByWorkSetId 查询作品集下最大的 sort_order（无作品返回 0），物理纳入续排起点用
func (r *ReWorkWorkSetRepository) MaxSortOrderByWorkSetId(ctx context.Context, workSetId int64) (int64, error) {
	var maxSort sql.NullInt64
	// Scan 路径（非 Row()）：统一入口连接选择失败（边界拒绝/分类失败）经 Error 保真
	// 上抛——Row() 的空 *sql.Row 会把该类失败 Scan 成 ErrNoRows，掩盖真实原因。
	// MAX 聚合恒返单行（空集为 NULL → 0），无行/NULL/错误的原返回契约不变
	err := r.dbFromCtx(ctx).
		WithContext(ctx).
		Model(new(domain.ReWorkWorkSet)).
		Where("work_set_id = ?", workSetId).
		Select("MAX(sort_order)").
		Scan(&maxSort).Error
	if err != nil {
		return 0, err
	}
	if maxSort.Valid {
		return maxSort.Int64, nil
	}
	return 0, nil
}

// ========== 原站序聚合同步候选（LIBSQ_SORT_AGG 默认启用；显式关闭时以下方法不被调用，回退基线路径） ==========

// ListMemberSiteOrderState 读取作品集成员的排序现态投影行（原站序 diff 同步的读取基线，
// 取代基线 applySiteSortOrders 的 21k 键分批映射）：成员关联行 JOIN 作品行取站点身份键，
// work 侧按 site_id 与软删过滤——与 ListBySiteAndSiteWorkIDs 的「同站匹配 + 活跃行」语义
// 逐条对齐（跨站挂联成员与软删作品成员天然排除，不进入 diff）
func (r *ReWorkWorkSetRepository) ListMemberSiteOrderState(ctx context.Context, siteId, workSetId int64) ([]*domain.WorkSetMemberSiteOrderState, error) {
	var rows []*domain.WorkSetMemberSiteOrderState
	err := r.dbFromCtx(ctx).
		WithContext(ctx).
		Table("re_work_work_set AS r").
		Select("r.work_id AS work_id, w.site_work_id AS site_work_id, r.site_sort_order AS site_sort_order").
		Joins("JOIN work AS w ON w.id = r.work_id AND w.site_id = ? AND w.deleted_at = 0", siteId).
		Where("r.work_set_id = ?", workSetId).
		Scan(&rows).Error
	return rows, err
}

// UpdateSiteSortOrdersChangedOnly 仅更新现态与目标不一致的成员行（原站序聚合 diff 的定向
// 写回）：SQL 层再加变更守卫——并发/重复同步下已被写到目标值的行不再产生写放大（WAL/慢日志
// 面与基线全树 CASE 写回的差异来源）。写到的行刷新 update_time，未达行完全不动
func (r *ReWorkWorkSetRepository) UpdateSiteSortOrdersChangedOnly(ctx context.Context, workSetId int64, sortOrders map[int64]int) error {
	if len(sortOrders) == 0 {
		return nil
	}
	return r.dbFromCtx(ctx).
		WithContext(ctx).
		Model(new(domain.ReWorkWorkSet)).
		Where("work_set_id = ?", workSetId).
		Where("work_id IN ?", getMapKeys(sortOrders)).
		// 变更守卫自包一层括号：OR 优先级不得外溢到与 work_set_id/work_id 条件的 AND 连接
		Where("(site_sort_order IS NULL OR site_sort_order <> " + buildCaseExpression(sortOrders) + ")").
		Updates(map[string]any{
			"site_sort_order": gorm.Expr(buildCaseExpression(sortOrders)),
			"update_time":     util.GetCurrentTimestamp(),
		}).Error
}

// ListWorkSetsWithMissingSiteOrder 枚举存在原站序缺失成员的 (站点, 作品集) 对（重启后
// 排序待办的库态重建入口，无需持久化队列）：只计本站活跃作品成员（跨站挂联成员的 NULL
// 属不可填充终态、软删作品成员不可达，均不产生待办），work_set 侧限定未删集——
// 无法寻址的集不进待办（免重试风暴）。site_sort_order 有索引（idx_re_work_work_set_site_sort_order），
// NULL 扫描走索引
func (r *ReWorkWorkSetRepository) ListWorkSetsWithMissingSiteOrder(ctx context.Context) ([]*domain.WorkSetMissingSiteOrderPair, error) {
	var pairs []*domain.WorkSetMissingSiteOrderPair
	err := r.dbFromCtx(ctx).
		WithContext(ctx).
		Table("re_work_work_set AS r").
		Select("DISTINCT ws.site_id AS site_id, ws.site_work_set_id AS site_work_set_id").
		Joins("JOIN work_set AS ws ON ws.id = r.work_set_id AND ws.deleted_at = 0").
		Joins("JOIN work AS w ON w.id = r.work_id AND w.site_id = ws.site_id AND w.deleted_at = 0").
		Where("r.site_sort_order IS NULL").
		Scan(&pairs).Error
	return pairs, err
}
