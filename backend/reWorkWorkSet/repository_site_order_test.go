package reWorkWorkSet

import (
	"context"
	"database/sql"
	"testing"

	"github.com/library-squirrel/backend/base/constant"
	"github.com/library-squirrel/backend/base/model"
	domain "github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/migration"

	"gorm.io/gorm"
)

// 本文件单测原站序聚合同步候选（LIBSQ_SORT_AGG 门控默认启用）的三个仓储新面：
//  1. ListMemberSiteOrderState 成员现态投影读：同站活跃成员、NULL 序/NULL 键扫描、软删与跨站排除；
//  2. UpdateSiteSortOrdersChangedOnly 变更行定向写回：未变行不动（update_time 哨兵）、变更/NULL 行刷新；
//  3. ListWorkSetsWithMissingSiteOrder 恢复扫描枚举：缺失序成员的 (站点, 作品集) 对，排除不可填充形态。
// 真实内存库走 migration.OpenTestDB（无 CGO 环境自动 skip）。

func newSiteOrderTestDB(t *testing.T) (*gorm.DB, *ReWorkWorkSetRepository) {
	t.Helper()
	if testing.Short() {
		t.Skip("内存 SQLite 依赖 CGO")
	}
	db, err := migration.OpenTestDB()
	if err != nil {
		t.Skipf("环境无 CGO SQLite，跳过: %v", err)
	}
	return db, NewRepository(db)
}

func nullStr(s string) sql.NullString { return sql.NullString{String: s, Valid: true} }
func nullId(v int64) sql.NullInt64    { return sql.NullInt64{Int64: v, Valid: true} }

func seedRow(t *testing.T, db *gorm.DB, row any) int64 {
	t.Helper()
	if err := db.Create(row).Error; err != nil {
		t.Fatalf("落行失败 %T: %v", row, err)
	}
	switch v := row.(type) {
	case *domain.Site:
		return v.GetID()
	case *domain.Work:
		return v.ID
	case *domain.WorkSet:
		return v.GetID()
	case *domain.ReWorkWorkSet:
		return v.GetID()
	default:
		t.Fatalf("未支持的建行类型 %T", row)
		return 0
	}
}

// seedSiteOrderWork 落作品行（deleted=true 软删；siteWorkId 传 "" 表示 NULL 站点键）
func seedSiteOrderWork(t *testing.T, db *gorm.DB, siteId int64, siteWorkId string, deleted bool) int64 {
	t.Helper()
	w := &domain.Work{
		BaseEntity:   &model.BaseEntity{},
		SiteID:       nullId(siteId),
		SiteWorkID:   nullStr(siteWorkId),
		SiteWorkName: nullStr("作品" + siteWorkId),
	}
	if siteWorkId == "" {
		w.SiteWorkID = sql.NullString{} // NULL 站点键（无身份成员形态）
	}
	if deleted {
		w.DeletedAt = 1700000000000
	}
	return seedRow(t, db, w)
}

func newTestSite(key string) *domain.Site {
	s := domain.NewSite()
	s.SiteKey = key
	s.SiteName = nullStr(key + "-站名")
	return s
}

func newTestWorkSet(siteId int64, key string) *domain.WorkSet {
	ws := domain.NewWorkSet()
	ws.SiteID = nullId(siteId)
	ws.SiteWorkSetID = nullStr(key)
	return ws
}

func newTestWorkSetDeleted(siteId int64, key string) *domain.WorkSet {
	ws := newTestWorkSet(siteId, key)
	ws.DeletedAt = 1700000000000
	return ws
}

func newTestMember(workId, workSetId int64, siteOrder sql.NullInt64) *domain.ReWorkWorkSet {
	rel := domain.NewReWorkWorkSet()
	rel.WorkID = nullId(workId)
	rel.WorkSetID = nullId(workSetId)
	rel.SiteSortOrder = siteOrder
	rel.SortOrder = nullId(0)
	rel.Source = constant.PLUGIN
	return rel
}

// TestListMemberSiteOrderState 成员现态投影读的过滤与 NULL 扫描语义
func TestListMemberSiteOrderState(t *testing.T) {
	db, repo := newSiteOrderTestDB(t)
	ctx := context.Background()

	site1 := seedRow(t, db, newTestSite("site-order-a"))
	site2 := seedRow(t, db, newTestSite("site-order-b"))
	ws1 := seedRow(t, db, newTestWorkSet(site1, "ws-a"))

	wActive := seedSiteOrderWork(t, db, site1, "key-a", false) // 同站活跃：应返回
	wDeleted := seedSiteOrderWork(t, db, site1, "key-b", true) // 同站软删：应排除
	wCross := seedSiteOrderWork(t, db, site2, "key-c", false)  // 跨站：应排除
	wNoKey := seedSiteOrderWork(t, db, site1, "", false)       // 同站无站点键：返回但键无效

	seedRow(t, db, newTestMember(wActive, ws1, nullId(10)))       // 已有序
	seedRow(t, db, newTestMember(wDeleted, ws1, sql.NullInt64{})) // 软删成员
	seedRow(t, db, newTestMember(wCross, ws1, sql.NullInt64{}))   // 跨站成员
	seedRow(t, db, newTestMember(wNoKey, ws1, sql.NullInt64{}))   // 无键成员

	rows, err := repo.ListMemberSiteOrderState(ctx, site1, ws1)
	if err != nil {
		t.Fatalf("ListMemberSiteOrderState 失败: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("应仅返回同站活跃成员 2 行（软删/跨站排除），实际 %d: %+v", len(rows), rows)
	}
	byWork := map[int64]*domain.WorkSetMemberSiteOrderState{}
	for _, r := range rows {
		byWork[r.WorkID] = r
	}
	got, ok := byWork[wActive]
	if !ok || !got.SiteWorkID.Valid || got.SiteWorkID.String != "key-a" || !got.SiteSortOrder.Valid || got.SiteSortOrder.Int64 != 10 {
		t.Fatalf("同站活跃成员现态错误: %+v (found=%v)", got, ok)
	}
	gotNoKey, ok := byWork[wNoKey]
	if !ok || gotNoKey.SiteWorkID.Valid || gotNoKey.SiteSortOrder.Valid {
		t.Fatalf("无键成员应返回但键与序均无效: %+v (found=%v)", gotNoKey, ok)
	}
}

// TestUpdateSiteSortOrdersChangedOnly 变更行定向写回：未变行不动（update_time 哨兵不动）、
// 变更行与 NULL 行刷新（update_time 更新）、已到目标值的行幂等重放零写
func TestUpdateSiteSortOrdersChangedOnly(t *testing.T) {
	db, repo := newSiteOrderTestDB(t)
	ctx := context.Background()

	site1 := seedRow(t, db, newTestSite("site-order-c"))
	ws1 := seedRow(t, db, newTestWorkSet(site1, "ws-c"))
	// 写回键 = 作品 DB ID（CASE work_id 匹配），关联行 id 仅作断言寻址
	wSame := seedSiteOrderWork(t, db, site1, "c-same", false)
	wDiff := seedSiteOrderWork(t, db, site1, "c-diff", false)
	wNull := seedSiteOrderWork(t, db, site1, "c-null", false)
	mSame := seedRow(t, db, newTestMember(wSame, ws1, nullId(10)))
	mDiff := seedRow(t, db, newTestMember(wDiff, ws1, nullId(20)))
	mNull := seedRow(t, db, newTestMember(wNull, ws1, sql.NullInt64{}))

	// update_time 远古哨兵：写入后未变行保持 1，变更行 > 1
	if err := db.Table("re_work_work_set").Where("id IN ?", []int64{mSame, mDiff, mNull}).Update("update_time", 1).Error; err != nil {
		t.Fatalf("设置远古 update_time 哨兵失败: %v", err)
	}

	if err := repo.UpdateSiteSortOrdersChangedOnly(ctx, ws1, map[int64]int{wSame: 10, wDiff: 25, wNull: 30}); err != nil {
		t.Fatalf("UpdateSiteSortOrdersChangedOnly 失败: %v", err)
	}
	assertOrderRow(t, db, mSame, 10, 1, "未变行应完全不动")
	assertOrderRow(t, db, mDiff, 25, -1, "变更行应刷新（序=25 新 update_time）")
	assertOrderRow(t, db, mNull, 30, -1, "NULL 行应写入（序=30 新 update_time）")

	// 幂等复写：已到目标值的行重放应零写（update_time 不再变化）
	if err := repo.UpdateSiteSortOrdersChangedOnly(ctx, ws1, map[int64]int{wSame: 10, wDiff: 25, wNull: 30}); err != nil {
		t.Fatalf("幂等重放失败: %v", err)
	}
	t1 := readOrderRow(t, db, mDiff)
	if err := repo.UpdateSiteSortOrdersChangedOnly(ctx, ws1, map[int64]int{wDiff: 25}); err != nil {
		t.Fatalf("二次重放失败: %v", err)
	}
	t2 := readOrderRow(t, db, mDiff)
	if t2.UpdateTime != t1.UpdateTime {
		t.Fatalf("已到目标值的行重放不应被写（update_time %d → %d）", t1.UpdateTime, t2.UpdateTime)
	}
}

// orderRow 关联行断言面（order 可空：NULL 场景扫描）
type orderRow struct {
	SiteSortOrder sql.NullInt64
	UpdateTime    int64
}

func readOrderRow(t *testing.T, db *gorm.DB, relId int64) orderRow {
	t.Helper()
	var row orderRow
	err := db.Table("re_work_work_set").
		Select("site_sort_order AS site_sort_order, update_time AS update_time").
		Where("id = ?", relId).
		Scan(&row).Error
	if err != nil {
		t.Fatalf("读关联行失败 id=%d: %v", relId, err)
	}
	return row
}

// assertOrderRow 断言关联行序值与 update_time；wantUpdate<1 表示只断言序值、时间应大于 1
func assertOrderRow(t *testing.T, db *gorm.DB, relId int64, wantOrder int64, wantUpdate int64, msg string) {
	t.Helper()
	row := readOrderRow(t, db, relId)
	if !row.SiteSortOrder.Valid || row.SiteSortOrder.Int64 != wantOrder {
		t.Fatalf("%s: 序应 %d，实际 valid=%v val=%d (id=%d)", msg, wantOrder, row.SiteSortOrder.Valid, row.SiteSortOrder.Int64, relId)
	}
	if wantUpdate >= 1 {
		if row.UpdateTime != wantUpdate {
			t.Fatalf("%s: update_time 应 %d，实际 %d (id=%d)", msg, wantUpdate, row.UpdateTime, relId)
		}
	} else if row.UpdateTime <= 1 {
		t.Fatalf("%s: update_time 应刷新（>1），实际 %d (id=%d)", msg, row.UpdateTime, relId)
	}
}

// TestListWorkSetsWithMissingSiteOrder 恢复扫描枚举：只含「本站活跃成员缺序」的集合，
// 排除已全序、软删作品成员、跨站成员与已删集合
func TestListWorkSetsWithMissingSiteOrder(t *testing.T) {
	db, repo := newSiteOrderTestDB(t)
	ctx := context.Background()

	site1 := seedRow(t, db, newTestSite("site-order-d"))
	site2 := seedRow(t, db, newTestSite("site-order-e"))

	wsMissing := seedRow(t, db, newTestWorkSet(site1, "ws-d1"))    // 有缺失成员：应命中
	wsFull := seedRow(t, db, newTestWorkSet(site1, "ws-d2"))       // 全已序：不应命中
	wsDel := seedRow(t, db, newTestWorkSetDeleted(site1, "ws-d3")) // 已删集合：不应命中

	seedRow(t, db, newTestMember(seedSiteOrderWork(t, db, site1, "d-1", false), wsMissing, sql.NullInt64{}))
	seedRow(t, db, newTestMember(seedSiteOrderWork(t, db, site1, "d-2", false), wsMissing, nullId(3)))
	seedRow(t, db, newTestMember(seedSiteOrderWork(t, db, site1, "d-3", false), wsFull, nullId(1)))
	seedRow(t, db, newTestMember(seedSiteOrderWork(t, db, site1, "d-4", true), wsMissing, sql.NullInt64{}))  // 软删缺序成员（不算待办）
	seedRow(t, db, newTestMember(seedSiteOrderWork(t, db, site2, "d-5", false), wsMissing, sql.NullInt64{})) // 跨站缺序成员（不可填充）
	seedRow(t, db, newTestMember(seedSiteOrderWork(t, db, site1, "d-6", false), wsDel, sql.NullInt64{}))     // 已删集合的缺序成员

	pairs, err := repo.ListWorkSetsWithMissingSiteOrder(ctx)
	if err != nil {
		t.Fatalf("ListWorkSetsWithMissingSiteOrder 失败: %v", err)
	}
	if len(pairs) != 1 {
		t.Fatalf("应仅枚举 1 对（wsMissing），实际 %d: %+v", len(pairs), pairs)
	}
	if pairs[0].SiteID != site1 || pairs[0].SiteWorkSetID != "ws-d1" {
		t.Fatalf("枚举对错误: %+v (want site=%d key=ws-d1)", pairs[0], site1)
	}
}
