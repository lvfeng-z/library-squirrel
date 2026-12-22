package reWorkWorkSet

// 阶段4b 错误保真取证（统一数据库访问代理层方案 阶段4 子批 4b）：MaxSortOrderByWorkSetId
// 由 Row() 改 Scan 路径（阶段3 登记 :357 缺口修正）后的契约回归——
//   - 无作品集成员：MAX 聚合空集 NULL → (0,nil)，原契约保持；
//   - 有成员：返回最大 sort_order；
//   - 错误保真差分（LIBSQ_ACCESS_ROUTER=1）：统一入口连接选择失败（分类器关闭态）
//     经 Error 保真上抛——旧 Row() 形态会经代理空行句柄把该失败 Scan 成 ErrNoRows，
//     真实原因被掩盖为无行错误；新形态断言错误非 nil 且非 ErrNoRows。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	domain "github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/database"
	"github.com/library-squirrel/backend/migration"

	"gorm.io/gorm"
)

// seedMaxSortMembers 落 3 条成员关联（sort_order 5/9/2），返回作品集 ID
func seedMaxSortMembers(t *testing.T, db *gorm.DB) int64 {
	t.Helper()
	// re_work_work_set 两关联列挂真实外键（fkBatches），父行（site→work→work_set）先落再挂关联；
	// (work_id, work_set_id) 唯一索引——三条成员各挂一件独立作品
	siteId := seedRow(t, db, newTestSite("max-sort-site"))
	wsId := seedRow(t, db, newTestWorkSet(siteId, "max-sort-ws"))
	for i, order := range []int64{5, 9, 2} {
		w := seedSiteOrderWork(t, db, siteId, fmt.Sprintf("max-sort-work-%d", i), false)
		row := domain.NewReWorkWorkSet()
		row.WorkID = nullId(w)
		row.WorkSetID = nullId(wsId)
		row.SortOrder = nullId(order)
		if err := db.Create(row).Error; err != nil {
			t.Fatalf("插成员关联失败: %v", err)
		}
	}
	return wsId
}

// TestMaxSortOrderByWorkSetIdContract 基线（路由关闭）业务契约：空集 → (0,nil)；
// 有成员 → 最大 sort_order；不同作品集 → (0,nil)
func TestMaxSortOrderByWorkSetIdContract(t *testing.T) {
	db, repo := newSiteOrderTestDB(t)
	ctx := context.Background()

	if got, err := repo.MaxSortOrderByWorkSetId(ctx, 424242); err != nil || got != 0 {
		t.Fatalf("空集应 (0,nil)，实际 (%d,%v)", got, err)
	}

	wsId := seedMaxSortMembers(t, db)
	if got, err := repo.MaxSortOrderByWorkSetId(ctx, wsId); err != nil || got != 9 {
		t.Fatalf("最大排序值应 9，实际 (%d,%v)", got, err)
	}
	if got, err := repo.MaxSortOrderByWorkSetId(ctx, 424243); err != nil || got != 0 {
		t.Fatalf("无成员作品集应 (0,nil)，实际 (%d,%v)", got, err)
	}
}

// TestMaxSortOrderByWorkSetIdRouterOnErrorFidelity 统一入口开启两态取证：正常路径
// （空集/最大值）经代理分类缓存命中照常返回；分类器关闭态的执行面失败经 Error
// 保真上抛且不得伪装成 ErrNoRows（Row() 形态的历史缺口）
func TestMaxSortOrderByWorkSetIdRouterOnErrorFidelity(t *testing.T) {
	if testing.Short() {
		t.Skip("SQLite 驱动依赖 CGO")
	}
	t.Setenv(database.EnvAccessRouter, "1")

	dbPath := filepath.Join(t.TempDir(), "rwws-max-sort-router-on.db")
	if err := database.Init(dbPath); err != nil {
		t.Fatalf("初始化统一入口底层库失败: %v", err)
	}
	if err := migration.AutoMigrate(database.GetDB()); err != nil {
		t.Fatalf("测试库迁移失败: %v", err)
	}
	if err := database.ActivateAccessRouter(); err != nil {
		t.Fatalf("激活统一访问代理失败: %v", err)
	}
	defer func() { _ = database.Close() }()

	repo := NewRepository(database.GetDB())
	ctx := context.Background()

	// 正常路径：空集 → (0,nil)
	if got, err := repo.MaxSortOrderByWorkSetId(ctx, 424242); err != nil || got != 0 {
		t.Fatalf("RouterOn 空集应 (0,nil)，实际 (%d,%v)", got, err)
	}
	wsId := seedMaxSortMembers(t, database.GetDB())
	if got, err := repo.MaxSortOrderByWorkSetId(ctx, wsId); err != nil || got != 9 {
		t.Fatalf("RouterOn 最大排序值应 9，实际 (%d,%v)", got, err)
	}

	// 错误保真差分：分类器关闭后未知语句即时安全失败（access_router.go 关闭序）——
	// 失败必须以真实错误上抛，不得落 ErrNoRows 伪装
	if err := database.Close(); err != nil {
		t.Fatalf("关闭统一入口失败: %v", err)
	}
	_, err := repo.MaxSortOrderByWorkSetId(ctx, wsId)
	if err == nil {
		t.Fatal("统一入口关闭后查询应保真报错，实际误判成功")
	}
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("错误保真失败：真实执行面错误被伪装成无行错误: %v", err)
	}
}
