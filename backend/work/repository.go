package work

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/library-squirrel/backend/base/model"
	domain "github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/base/probe"
	"github.com/library-squirrel/backend/database"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// WorkRepository 作品仓储实现
type WorkRepository struct {
	*database.BaseRepository[domain.Work]
}

// NewRepository 创建作品仓储
func NewRepository(db *gorm.DB) *WorkRepository {
	return &WorkRepository{
		BaseRepository: database.NewBaseRepository[domain.Work](db),
	}
}

// GORM 返回底层 GORM DB 实例
func (r *WorkRepository) GORM() *gorm.DB {
	return r.BaseRepository.GORM()
}

// dbFromCtx 获取当前 context 对应的 GORM DB 实例，支持事务感知
func (r *WorkRepository) dbFromCtx(ctx context.Context) *gorm.DB {
	return database.DBFromContext(ctx, r.BaseRepository.GORM())
}

// GetBySiteAndSiteWorkID 根据站点和站点作品ID查询
func (r *WorkRepository) GetBySiteAndSiteWorkID(ctx context.Context, siteId int64, siteWorkId string) (*domain.Work, error) {
	opt := &database.QueryOption{
		Conditions: []clause.Expression{
			clause.And(
				clause.Eq{Column: "site_id", Value: siteId},
				clause.Eq{Column: "site_work_id", Value: siteWorkId},
			),
		},
	}
	return r.Get(ctx, opt)
}

// ListByIds 根据ID列表批量查询
func (r *WorkRepository) ListByIds(ctx context.Context, ids []int64) ([]*domain.Work, error) {
	if len(ids) == 0 {
		return []*domain.Work{}, nil
	}
	opt := &database.QueryOption{
		Conditions: []clause.Expression{clause.IN{Column: "id", Values: toInterfaceSlice(ids)}},
	}
	return r.List(ctx, opt)
}

// UpdateLastViewBatch 批量更新最后查看时间
func (r *WorkRepository) UpdateLastViewBatch(ctx context.Context, ids []int64, lastView int64) error {
	if len(ids) == 0 {
		return nil
	}
	return r.GORM().
		WithContext(ctx).
		Model(new(domain.Work)).
		Where("id IN ?", ids).
		Update("last_view", lastView).Error
}

// GetDeletedById 按ID查询已软删行（复原链入口校验；Unscoped 逃逸软删过滤）
func (r *WorkRepository) GetDeletedById(ctx context.Context, id int64) (*domain.Work, error) {
	work, err := r.GetByIdUnscoped(ctx, id)
	if err != nil {
		return nil, err
	}
	if work == nil || work.DeletedAt == 0 {
		return nil, nil
	}
	return work, nil
}

// ClearDeletedFlag 清软删标志（复原核心：一行 UPDATE；Unscoped 逃逸 Update 的软删过滤）
func (r *WorkRepository) ClearDeletedFlag(ctx context.Context, id int64) error {
	return r.GORM().
		WithContext(ctx).
		Unscoped().
		Model(new(domain.Work)).
		Where("id = ?", id).
		Update("deleted_at", 0).Error
}

// ClearLocalAuthorOnWorks 清作品的本地作者镜像列（work.local_author_id 置 NULL；删除本地作者链调用，
// 由 localAuthor 经窄接口注入）。原生 UPDATE 覆盖含软删行——GORM 软删 scope 会排除已删作品，而
// 外键拦截不分行态，软删行引用不清则删作者行即被拒；作者已删，软删行镜像列置 NULL 语义同样正确
func (r *WorkRepository) ClearLocalAuthorOnWorks(ctx context.Context, localAuthorId int64) error {
	return r.dbFromCtx(ctx).
		WithContext(ctx).
		Exec("UPDATE work SET local_author_id = NULL WHERE local_author_id = ?", localAuthorId).Error
}

// ListDeletedBefore 查询软删时间早于 expireBefore（毫秒时间戳）的已删行，供 TTL 清理
func (r *WorkRepository) ListDeletedBefore(ctx context.Context, expireBefore int64) ([]*domain.Work, error) {
	return r.List(ctx, &database.QueryOption{
		Conditions: []clause.Expression{
			clause.Expr{SQL: "deleted_at > 0 AND deleted_at < ?", Vars: []any{expireBefore}},
		},
		IncludeDeleted: true,
	})
}

// SitePluginIdentity 站点的插件寻址身份（历史作品任务行携带的 plugin_public_id/plugin_extension_id；
// 原站序聚合同步候选的恢复扫描按站点重建待办时寻址插件用——同一站点的作品集由同一插件提供）
type SitePluginIdentity struct {
	PluginPublicID    sql.NullString `gorm:"column:plugin_public_id"`
	PluginExtensionID sql.NullString `gorm:"column:plugin_extension_id"`
}

// GetSitePluginIdentity 取该站点任一历史作品任务行的插件身份。无携带身份的历史任务行
// 返回 nil,nil（非错误——恢复扫描的对应集合本轮收敛跳过，等该站下次导入以正确身份重建）
func (r *WorkRepository) GetSitePluginIdentity(ctx context.Context, siteId int64) (*SitePluginIdentity, error) {
	var row SitePluginIdentity
	err := r.GORM().
		WithContext(ctx).
		Table("work_task").
		Select("plugin_public_id", "plugin_extension_id").
		Where("site_id = ? AND plugin_public_id IS NOT NULL AND plugin_public_id != ''", siteId).
		First(&row).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &row, nil
}

// batchSizeOfSiteWorkQuery 批量查重每批的 (site_id, site_work_id) 对数量上限
// 控制单条 SQL 的键数与绑定参数数，避免超大批查询的规划与绑定开销；批内 WHERE 形态见 ListBySiteAndSiteWorkIDs
const batchSizeOfSiteWorkQuery = 200

// ListBySiteAndSiteWorkIDs 批量根据站点和站点作品ID查询
// siteIds[i] 与 siteWorkIds[i] 一一对应
// 按 batchSizeOfSiteWorkQuery 分批查询并合并结果；批内 WHERE 由逐对 OR 改写为按站点
// 分组的等值 IN（site_id = ? AND site_work_id IN (...)，跨站批分支间 OR 连接，见
// siteWorkBatchCond）——行集与行多重性和原逐对 OR 逐字节等价（WHERE 逐行求值，重复
// 请求键、跨站同键各只命中一次；软删过滤仍由同一 scope 附加 deleted_at = 0），且等值
// 前缀可复用复合部分唯一身份索引 idx_work_site_site_work_active，查询成本与活跃库
// 规模解耦。等价元组 IN 形态 (site_id, site_work_id) IN ((?,?)…) 在应用同版本驱动上
// 实测不命中该索引（走 idx_work_deleted_at + LIST SUBQUERY + Bloom 过滤），故不采用
// （阶段2候选证据：runs/20261217-大批量任务执行吞吐/stage2-candidate/）。
// 测点启用时逐批发 dup_batch、汇总发 dup_query（每批尺寸、来源标识、分段耗时）
func (r *WorkRepository) ListBySiteAndSiteWorkIDs(ctx context.Context, siteIds []int64, siteWorkIds []string) ([]*domain.Work, error) {
	if len(siteIds) == 0 {
		return []*domain.Work{}, nil
	}
	caller := probe.CallerOf(ctx)
	span := probe.Start("dup_query", map[string]any{"caller": caller, "pairs": len(siteIds)})
	batches := 0
	var all []*domain.Work
	for start := 0; start < len(siteIds); start += batchSizeOfSiteWorkQuery {
		end := min(start+batchSizeOfSiteWorkQuery, len(siteIds))
		condSQL, vars := siteWorkBatchCond(siteIds[start:end], siteWorkIds[start:end])
		batches++
		batchSpan := probe.Start("dup_batch", map[string]any{
			"caller": caller, "batch_index": batches, "batch_size": end - start,
		})
		batch, err := r.List(ctx, &database.QueryOption{
			Conditions: []clause.Expression{clause.Expr{SQL: condSQL, Vars: vars}},
		})
		if err != nil {
			batchSpan.End(map[string]any{"err": true, "err_msg": err.Error()})
			span.End(map[string]any{"err": true, "batches": batches})
			return nil, err
		}
		batchSpan.End(map[string]any{"returned": len(batch)})
		all = append(all, batch...)
	}
	span.End(map[string]any{"batches": batches, "returned": len(all)})
	return all, nil
}

// siteWorkBatchCond 把一批 (site_id, site_work_id) 对构造成按站点分组的等值 IN 条件
// （SQL 片段 + 顺序绑定的参数）：同站键合并为一条 site_id = ? AND site_work_id IN (...)，
// 站点按批内首现顺序排布，跨站分支之间 OR 连接，多站时整段再包一层括号——保证与软删
// 过滤条件 AND 连接时的括号优先级由本函数自身决定、不依赖 GORM 对含 OR 文本的重包裹。
// 与逐对 OR 的行集与行多重性等价：WHERE 对每行求值，任一分支命中即返回该行一次
func siteWorkBatchCond(siteIds []int64, siteWorkIds []string) (string, []any) {
	order := make([]int64, 0, len(siteIds))           // 站点首现顺序
	grouped := make(map[int64][]string, len(siteIds)) // 站点 → 该站键（保持对序）
	for i, sid := range siteIds {
		if _, seen := grouped[sid]; !seen {
			order = append(order, sid)
		}
		grouped[sid] = append(grouped[sid], siteWorkIds[i])
	}
	vars := make([]any, 0, len(siteIds)+len(order))
	var b strings.Builder
	for gi, sid := range order {
		if gi > 0 {
			b.WriteString(" OR ")
		}
		b.WriteString("(site_id = ? AND site_work_id IN (")
		vars = append(vars, sid)
		for j, wid := range grouped[sid] {
			if j > 0 {
				b.WriteByte(',')
			}
			b.WriteByte('?')
			vars = append(vars, wid)
		}
		b.WriteString("))")
	}
	cond := b.String()
	if len(order) > 1 {
		cond = "(" + cond + ")"
	}
	return cond, vars
}

// WorkQueryFilter 作品过滤查询条件（名称/作者名/标签名/时间范围的过滤语义单一落点；
// 零值字段 = 不过滤。作者名/标签名命中指本地轨或站点轨任一关联名匹配）
type WorkQueryFilter struct {
	SiteID          int64  // 站点过滤（精确；0=全部站点）
	NameKeyword     string // 作品名模糊匹配（site_work_name；空=不过滤）
	AuthorKeyword   string // 作者名匹配（关联的本地/站点作者 author_name；空=不过滤）
	TagKeyword      string // 标签名匹配（关联的本地/站点标签名；空=不过滤）
	CreateTimeStart int64  // 入库时间下界（毫秒时间戳，含；0=不限）
	CreateTimeEnd   int64  // 入库时间上界（毫秒时间戳，含；0=不限）
}

// PageByFilter 按过滤条件分页查询作品（GORM 管线，软删行经 scope 自动排除），
// 按入库时间倒序、id 倒序保证稳定分页顺序
func (r *WorkRepository) PageByFilter(ctx context.Context, filter *WorkQueryFilter, page, pageSize int) (*model.Page[domain.Work], error) {
	var conds []clause.Expression
	if filter.SiteID > 0 {
		conds = append(conds, clause.Eq{Column: "site_id", Value: filter.SiteID})
	}
	if filter.NameKeyword != "" {
		conds = append(conds, clause.Like{Column: "site_work_name", Value: "%" + filter.NameKeyword + "%"})
	}
	if filter.AuthorKeyword != "" {
		authorLike := "%" + filter.AuthorKeyword + "%"
		conds = append(conds, clause.Expr{
			SQL: `(EXISTS (SELECT 1 FROM re_work_author rwa JOIN local_author la ON rwa.local_author_id = la.id WHERE rwa.work_id = work.id AND la.author_name LIKE ?)
				OR EXISTS (SELECT 1 FROM re_work_author rwa JOIN site_author sa ON rwa.site_author_id = sa.id WHERE rwa.work_id = work.id AND sa.author_name LIKE ?))`,
			Vars: []any{authorLike, authorLike},
		})
	}
	if filter.TagKeyword != "" {
		tagLike := "%" + filter.TagKeyword + "%"
		conds = append(conds, clause.Expr{
			SQL: `(EXISTS (SELECT 1 FROM re_work_tag rwt JOIN local_tag lt ON rwt.local_tag_id = lt.id WHERE rwt.work_id = work.id AND lt.local_tag_name LIKE ?)
				OR EXISTS (SELECT 1 FROM re_work_tag rwt JOIN site_tag st ON rwt.site_tag_id = st.id WHERE rwt.work_id = work.id AND st.site_tag_name LIKE ?))`,
			Vars: []any{tagLike, tagLike},
		})
	}
	if filter.CreateTimeStart > 0 {
		conds = append(conds, clause.Gte{Column: "create_time", Value: filter.CreateTimeStart})
	}
	if filter.CreateTimeEnd > 0 {
		conds = append(conds, clause.Lte{Column: "create_time", Value: filter.CreateTimeEnd})
	}
	return r.Page(ctx, &database.PageOption{
		Conditions: conds,
		OrderBy: []clause.Expression{
			clause.OrderBy{Columns: []clause.OrderByColumn{
				{Column: clause.Column{Name: "create_time"}, Desc: true},
				{Column: clause.Column{Name: "id"}, Desc: true},
			}},
		},
		Page:     page,
		PageSize: pageSize,
	})
}

// toInterfaceSlice converts int64 slice to interface{} slice
func toInterfaceSlice(ids []int64) []any {
	result := make([]any, len(ids))
	for i, id := range ids {
		result[i] = id
	}
	return result
}
