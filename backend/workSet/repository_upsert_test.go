package workSet

import (
	"context"
	"database/sql"
	"testing"

	entity2 "github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/migration"
	"github.com/lvfeng-z/library-squirrel-sdk/identity"
)

// newUpsertTestRepo 建内存库（全量迁移终态，含三列唯一索引）并返回仓储
func newUpsertTestRepo(t *testing.T) *WorkSetRepository {
	t.Helper()
	db, err := migration.OpenTestDB()
	if err != nil {
		t.Skipf("内存 SQLite 不可用: %v", err)
	}
	// 站点行种子（work_set.site_id 外键防线，fixture 统一用 siteId=1；site_key NOT NULL 取注册键）
	if err := db.Exec("INSERT OR IGNORE INTO site (id, site_key, create_time, update_time) VALUES (1, ?, 0, 0)", identity.Local.Key).Error; err != nil {
		t.Fatalf("建站点种子失败: %v", err)
	}
	return NewRepository(db)
}

// newKeyedWorkSet 构造指定键与名称的作品集实体
func newKeyedWorkSet(siteId int64, siteWorkSetId, name string) *entity2.WorkSet {
	ws := entity2.NewWorkSet()
	ws.SiteID.Valid, ws.SiteID.Int64 = true, siteId
	ws.SiteWorkSetID.Valid, ws.SiteWorkSetID.String = true, siteWorkSetId
	if name != "" {
		ws.SiteWorkSetName.Valid, ws.SiteWorkSetName.String = true, name
	}
	return ws
}

// TestUpsertLiveRowUpdate 键有活行：upsert 更新元数据（含 NULL 覆盖语义——AssignmentColumns 显式列覆盖）
func TestUpsertLiveRowUpdate(t *testing.T) {
	repo := newUpsertTestRepo(t)
	ctx := context.Background()

	if err := repo.Upsert(ctx, newKeyedWorkSet(1, "abc", "v1")); err != nil {
		t.Fatalf("首插失败: %v", err)
	}
	// 名称置空（SiteWorkSetName 不设值）——AssignmentColumns 语义应把已有值覆盖为 NULL
	if err := repo.Upsert(ctx, newKeyedWorkSet(1, "abc", "")); err != nil {
		t.Fatalf("活行 upsert 失败: %v", err)
	}
	var cnt int64
	var name *string
	repo.GORM().Raw(`SELECT COUNT(*), MAX(site_work_set_name) FROM work_set WHERE deleted_at = 0`).Row().Scan(&cnt, &name)
	if cnt != 1 {
		t.Fatalf("活行 upsert 应更新不新建，行数=%d", cnt)
	}
	if name != nil {
		t.Fatalf("NULL 覆盖语义失效，site_work_set_name=%v", *name)
	}
}

// TestUpsertDeadRowNotRevived 键被已删行占位：upsert 新建放行、已删行不复活
func TestUpsertDeadRowNotRevived(t *testing.T) {
	repo := newUpsertTestRepo(t)
	ctx := context.Background()

	first := newKeyedWorkSet(1, "abc", "旧代")
	if err := repo.Create(ctx, first); err != nil {
		t.Fatalf("首插失败: %v", err)
	}
	if err := repo.Delete(ctx, first.GetID()); err != nil {
		t.Fatalf("软删失败: %v", err)
	}
	if err := repo.Upsert(ctx, newKeyedWorkSet(1, "abc", "新代")); err != nil {
		t.Fatalf("死行占位时 upsert 失败: %v", err)
	}
	var total, alive int64
	var aliveName string
	repo.GORM().Raw(`SELECT COUNT(*), SUM(CASE WHEN deleted_at = 0 THEN 1 ELSE 0 END) FROM work_set`).Row().Scan(&total, &alive)
	repo.GORM().Raw(`SELECT site_work_set_name FROM work_set WHERE deleted_at = 0`).Scan(&aliveName)
	if total != 2 || alive != 1 {
		t.Fatalf("应共存 1 死 1 活，实际 total=%d alive=%d", total, alive)
	}
	if aliveName != "新代" {
		t.Fatalf("活行应为新代，实际 %q", aliveName)
	}
}

// TestUpsertUserCurationColumnsNotInConflictSet 键冲突时用户策展列（nick_name 用户改名、last_view
// 浏览痕迹）不被 excluded（待插入行）零值 NULL 覆盖，站点侧权威列照常刷新。Upsert 与 BatchUpsert
// 共用同一冲突更新列集，两法一并锚定
func TestUpsertUserCurationColumnsNotInConflictSet(t *testing.T) {
	repo := newUpsertTestRepo(t)
	ctx := context.Background()

	seed := newKeyedWorkSet(1, "abc", "站点集名v1")
	seed.NickName = sql.NullString{String: "用户改名", Valid: true}
	seed.LastView = sql.NullInt64{Int64: 111222333, Valid: true}
	if err := repo.Create(ctx, seed); err != nil {
		t.Fatalf("首插失败: %v", err)
	}

	assertPreserved := func(stage string) {
		t.Helper()
		var ws entity2.WorkSet
		if err := repo.GORM().Where("site_work_set_id = ? AND deleted_at = 0", "abc").First(&ws).Error; err != nil {
			t.Fatalf("回查失败(%s): %v", stage, err)
		}
		if ws.SiteWorkSetName.String != "站点集名v2" {
			t.Fatalf("%s: 站点侧集名应刷新，实际 %q", stage, ws.SiteWorkSetName.String)
		}
		if !ws.NickName.Valid || ws.NickName.String != "用户改名" {
			t.Fatalf("%s: nick_name 应保持用户值，实际 Valid=%v value=%q", stage, ws.NickName.Valid, ws.NickName.String)
		}
		if !ws.LastView.Valid || ws.LastView.Int64 != 111222333 {
			t.Fatalf("%s: last_view 应保持用户值，实际 Valid=%v value=%d", stage, ws.LastView.Valid, ws.LastView.Int64)
		}
	}

	// 入库链映射只填站点侧三列，用户列在待插入实体上为零值
	if err := repo.Upsert(ctx, newKeyedWorkSet(1, "abc", "站点集名v2")); err != nil {
		t.Fatalf("Upsert 失败: %v", err)
	}
	assertPreserved("Upsert")

	if err := repo.BatchUpsert(ctx, []*entity2.WorkSet{newKeyedWorkSet(1, "abc", "站点集名v2")}); err != nil {
		t.Fatalf("BatchUpsert 失败: %v", err)
	}
	assertPreserved("BatchUpsert")
}

// TestBatchUpsertMixed 混合批：活行键更新、死行键新建、全新键新建
func TestBatchUpsertMixed(t *testing.T) {
	repo := newUpsertTestRepo(t)
	ctx := context.Background()

	live := newKeyedWorkSet(1, "k1", "旧名")
	if err := repo.Create(ctx, live); err != nil {
		t.Fatalf("k1 首插失败: %v", err)
	}
	dead := newKeyedWorkSet(1, "k2", "死代")
	if err := repo.Create(ctx, dead); err != nil {
		t.Fatalf("k2 首插失败: %v", err)
	}
	if err := repo.Delete(ctx, dead.GetID()); err != nil {
		t.Fatalf("k2 软删失败: %v", err)
	}

	batch := []*entity2.WorkSet{
		newKeyedWorkSet(1, "k1", "k1 新名"), // 活行键 → 更新
		newKeyedWorkSet(1, "k2", "k2 新代"), // 死行键 → 新建
		newKeyedWorkSet(1, "k3", "k3 全新"), // 全新键 → 新建
	}
	if err := repo.BatchUpsert(ctx, batch); err != nil {
		t.Fatalf("混合批 upsert 失败: %v", err)
	}

	var total, alive int64
	repo.GORM().Raw(`SELECT COUNT(*), SUM(CASE WHEN deleted_at = 0 THEN 1 ELSE 0 END) FROM work_set`).Row().Scan(&total, &alive)
	if total != 4 || alive != 3 {
		t.Fatalf("混合批后期望 total=4 alive=3，实际 total=%d alive=%d", total, alive)
	}
	var k1Name string
	repo.GORM().Raw(`SELECT site_work_set_name FROM work_set WHERE site_work_set_id = 'k1' AND deleted_at = 0`).Scan(&k1Name)
	if k1Name != "k1 新名" {
		t.Fatalf("k1 活行应更新为 k1 新名，实际 %q", k1Name)
	}
}

// TestUpsertPartialCarriedColumns 按列集 upsert（作品集声明 proto3 optional 的落库锚点）：
// 新行只写携带列、未携带列为 NULL；键冲突时只覆盖携带列（未携带列保留库中原值）；
// 携带空串/0（Valid=false 的同列实体）落 NULL 清空
func TestUpsertPartialCarriedColumns(t *testing.T) {
	repo := newUpsertTestRepo(t)
	ctx := context.Background()

	// 首插：携带名称、作者、简介；两个时间不携带 → 新行为 NULL
	first := newKeyedWorkSet(1, "abc", "v1")
	first.SiteAuthorID = sql.NullString{String: "author-1", Valid: true}
	first.SiteWorkSetDescription = sql.NullString{String: "desc-1", Valid: true}
	if err := repo.UpsertPartial(ctx, first, []string{"site_work_set_name", "site_author_id", "site_work_set_description"}); err != nil {
		t.Fatalf("首插失败: %v", err)
	}
	var upload, update sql.NullInt64
	repo.GORM().Raw(`SELECT site_upload_time, site_update_time FROM work_set WHERE site_work_set_id = 'abc' AND deleted_at = 0`).Row().Scan(&upload, &update)
	if upload.Valid || update.Valid {
		t.Fatalf("未携带的时间列应为 NULL，实际 upload=%+v update=%+v", upload, update)
	}

	// 第二次：只携带名称 → 作者/简介保留旧值（不填＝不写该列）
	second := newKeyedWorkSet(1, "abc", "v2")
	if err := repo.UpsertPartial(ctx, second, []string{"site_work_set_name"}); err != nil {
		t.Fatalf("第二次 upsert 失败: %v", err)
	}
	var got entity2.WorkSet
	if err := repo.GORM().Where("site_work_set_id = ? AND deleted_at = 0", "abc").First(&got).Error; err != nil {
		t.Fatalf("回查失败: %v", err)
	}
	if got.SiteWorkSetName.String != "v2" {
		t.Fatalf("名称应覆盖为 v2，实际 %q", got.SiteWorkSetName.String)
	}
	if !got.SiteAuthorID.Valid || got.SiteAuthorID.String != "author-1" {
		t.Fatalf("未携带的作者列应保留 author-1，实际 %+v", got.SiteAuthorID)
	}
	if !got.SiteWorkSetDescription.Valid || got.SiteWorkSetDescription.String != "desc-1" {
		t.Fatalf("未携带的简介列应保留 desc-1，实际 %+v", got.SiteWorkSetDescription)
	}

	// 第三次：携带作者空串与上传时间 0 → 两列清空为 NULL（填了空值＝清空）。
	// 回查用新的实体变量：GORM 查询到已带主键的既有结构体时不会用 NULL 覆盖旧扫描值
	var gotAfterClear entity2.WorkSet
	third := newKeyedWorkSet(1, "abc", "v3")
	third.SiteAuthorID = sql.NullString{Valid: false}
	third.SiteUploadTime = sql.NullInt64{Valid: false}
	if err := repo.UpsertPartial(ctx, third, []string{"site_work_set_name", "site_author_id", "site_upload_time"}); err != nil {
		t.Fatalf("第三次 upsert 失败: %v", err)
	}
	if err := repo.GORM().Where("site_work_set_id = ? AND deleted_at = 0", "abc").First(&gotAfterClear).Error; err != nil {
		t.Fatalf("回查失败: %v", err)
	}
	if gotAfterClear.SiteAuthorID.Valid {
		t.Fatalf("携带空串的作者列应清空为 NULL，实际 %+v", gotAfterClear.SiteAuthorID)
	}
	if gotAfterClear.SiteUploadTime.Valid {
		t.Fatalf("携带 0 的上传时间列应清空为 NULL，实际 %+v", gotAfterClear.SiteUploadTime)
	}
	if !gotAfterClear.SiteWorkSetDescription.Valid || gotAfterClear.SiteWorkSetDescription.String != "desc-1" {
		t.Fatalf("未携带的简介列应保留 desc-1，实际 %+v", gotAfterClear.SiteWorkSetDescription)
	}
}

// TestSetCoverWorkIdIfEmpty 原子条件更新：无封面时才写；已有封面不覆盖；不存在的集不写且无错误
func TestSetCoverWorkIdIfEmpty(t *testing.T) {
	repo := newUpsertTestRepo(t)
	ctx := context.Background()

	ws := newKeyedWorkSet(1, "abc", "集")
	if err := repo.Create(ctx, ws); err != nil {
		t.Fatalf("建集失败: %v", err)
	}
	newWork := func() int64 {
		w := entity2.NewWork()
		if err := repo.GORM().Create(w).Error; err != nil {
			t.Fatalf("建作品行失败: %v", err)
		}
		return w.GetID()
	}
	first, second := newWork(), newWork()

	written, err := repo.SetCoverWorkIdIfEmpty(ctx, ws.GetID(), first)
	if err != nil || !written {
		t.Fatalf("集无封面时应写入，written=%v err=%v", written, err)
	}
	written, err = repo.SetCoverWorkIdIfEmpty(ctx, ws.GetID(), second)
	if err != nil || written {
		t.Fatalf("集已有封面时不应写入，written=%v err=%v", written, err)
	}
	wsRow, err := repo.GetById(ctx, ws.GetID())
	if err != nil {
		t.Fatalf("回查集失败: %v", err)
	}
	if !wsRow.CoverWorkID.Valid || wsRow.CoverWorkID.Int64 != first {
		t.Fatalf("封面应保持首次写入的作品 %d，实际 %+v", first, wsRow.CoverWorkID)
	}

	// 不存在的集：不写入、不报错（RowsAffected=0）
	written, err = repo.SetCoverWorkIdIfEmpty(ctx, 999999, second)
	if err != nil || written {
		t.Fatalf("集不存在时应静默不写，written=%v err=%v", written, err)
	}
}
