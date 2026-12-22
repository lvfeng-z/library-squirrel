//go:build cgo

package duplicate

// 阶段5 业务链A（查重/作品身份一致性）真实库两态取证（方案 4.3「作品查重」行验收面）。
// 同一组判据在原访问规则基线（统一代理关闭，显式置 0 防环境残留）与统一代理开启
// （LIBSQ_ACCESS_ROUTER=1，database.Init→迁移→ActivateAccessRouter 生产装配序）下各跑一遍：
//   - 查重三分类逐项（未命中 / 命中无冲突 / 命中有冲突）、已软删行、跨站同 ID、批量下标对齐、
//     软删行不占活跃身份（部分唯一索引放行形态）；
//   - WAL 快照可见性：未提交写事务对池外查重读不可见（基线=直连入口另一连接 / 开启态=只读池）、
//     提交后可见（读池新读快照不滞留旧帧）；
//   - 事务内读己之写：查重定位查询在写事务 ctx 下取事务连接读到未提交行
//     （import find-or-create 事务内复用同一条查询的语义，repository.go dbFromCtx）。
// 逻辑三分类的桩级断言见 service_test.go（fake 面）；本文件验证真实仓储 SQL 在两种访问
// 规则下判定等价，且开启态无被连接选择掩盖的回归。并发写入收敛与唯一索引后盾的
// 存储层取证在 backend/work 包（save_work_info_routing_test.go——SaveWorkInfo 写事务内
// 重查 + 活跃作品部分唯一索引是「两任务同时越过初次查重」双保障的业务落点）。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/database"
	"github.com/library-squirrel/backend/migration"
	"github.com/library-squirrel/backend/resource"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// errVisRollback 可见性子测试的回滚哨兵：让外层写事务带着未提交行走回滚路径
var errVisRollback = errors.New("visibility rollback sentinel")

const (
	routingSitePixiv    = "routing-pixiv"
	routingSiteBilibili = "routing-bilibili"
	routingSiteVis      = "routing-vis"
)

// routingSeedSite 落站点行（键即身份），返回自增 ID
func routingSeedSite(t *testing.T, db *gorm.DB, key string) int64 {
	t.Helper()
	s := entity.NewSite()
	s.SiteKey = key
	s.SiteName = sql.NullString{String: key + "-名", Valid: true}
	if err := db.Create(s).Error; err != nil {
		t.Fatalf("落站点行失败 key=%s: %v", key, err)
	}
	return s.GetID()
}

func routingWorkEntity(siteId int64, siteWorkId string, deleted bool) *entity.Work {
	w := entity.NewWork()
	w.SiteID = sql.NullInt64{Int64: siteId, Valid: true}
	w.SiteWorkID = sql.NullString{String: siteWorkId, Valid: true}
	w.SiteWorkName = sql.NullString{String: "作品" + siteWorkId, Valid: true}
	if deleted {
		w.DeletedAt = 1700000000000 // 任意非零毫秒时间戳 = 已删（同 repository_site_work_test 口径）
	}
	return w
}

func routingSeedWork(t *testing.T, db *gorm.DB, siteId int64, siteWorkId string, deleted bool) int64 {
	t.Helper()
	w := routingWorkEntity(siteId, siteWorkId, deleted)
	if err := db.Create(w).Error; err != nil {
		t.Fatalf("落作品行失败 site=%d key=%s: %v", siteId, siteWorkId, err)
	}
	return w.GetID()
}

// routingSeedWorkStores 给作品落 resource + 活 persistent_store + resource_store 关联行
// （活行角色集合查询按行活性 JOIN，store 行须真实存在）
func routingSeedWorkStores(t *testing.T, db *gorm.DB, workId int64, roles ...string) {
	t.Helper()
	r := entity.NewResource()
	r.WorkID = workId
	r.ResourceType = "image"
	if err := db.Create(r).Error; err != nil {
		t.Fatalf("落 resource 行失败 work=%d: %v", workId, err)
	}
	for _, role := range roles {
		ps := entity.NewPersistentStore()
		ps.CompletedAt = 1
		if err := db.Create(ps).Error; err != nil {
			t.Fatalf("落 persistent_store 行失败: %v", err)
		}
		rs := entity.NewResourceStore()
		rs.ResourceID = r.GetID()
		rs.StoreType = role
		rs.Generation = entity.GenerationDownloaded
		rs.StoreID = ps.GetID()
		if err := db.Create(rs).Error; err != nil {
			t.Fatalf("落 resource_store 关联失败 role=%s: %v", role, err)
		}
	}
}

// newRoutingRoleSets 真实活行角色集合提供方（resource.Service，两跳批量拼接真实件）
func newRoutingRoleSets(db *gorm.DB) StoreRoleSetProvider {
	return resource.NewService(resource.NewRepository(db), resource.NewResourceStoreRepository(db), nil)
}

func checkRouting(t *testing.T, svc *Service, label string, item DuplicateCheckItem) DuplicateCheckResult {
	t.Helper()
	results, err := svc.Check(context.Background(), []DuplicateCheckItem{item})
	if err != nil {
		t.Fatalf("%s: Check 失败: %v", label, err)
	}
	if len(results) != 1 {
		t.Fatalf("%s: 结果数期望 1, 实际 %d", label, len(results))
	}
	return results[0]
}

// runDuplicateRealDBSuite 查重三分类真实仓储断言（两态同判据）。对应方案 4.3 验证项：
// 未命中、命中无资源冲突、命中有冲突、已软删行、跨站同 ID。
func runDuplicateRealDBSuite(t *testing.T, db *gorm.DB, label string) {
	t.Helper()
	svc := NewService(NewRepository(db), newRoutingRoleSets(db))

	pixiv := routingSeedSite(t, db, routingSitePixiv)
	bili := routingSeedSite(t, db, routingSiteBilibili)
	w1001 := routingSeedWork(t, db, pixiv, "1001", false)
	routingSeedWorkStores(t, db, w1001, entity.StoreTypeImage, entity.StoreTypeThumbnail)
	w1002 := routingSeedWork(t, db, pixiv, "1002", false)
	routingSeedWork(t, db, pixiv, "1002", true) // 活行+软删行同键并存：部分唯一索引放行，软删行不占活跃身份
	routingSeedWork(t, db, pixiv, "1003", true) // 仅软删行的键：定位须排除（GORM scope）
	wBili := routingSeedWork(t, db, bili, "1001", false)
	routingSeedWorkStores(t, db, wBili, entity.StoreTypeAudioTrack)
	_ = w1002

	// ① 未命中三形态：站点不存在 / 作品未收录 / 空站点键
	res := checkRouting(t, svc, label, DuplicateCheckItem{SiteKey: "no-such-site", SiteWorkID: "1001"})
	if res.Class != DuplicateMiss || res.WorkID != 0 {
		t.Fatalf("%s: 站点不存在期望未命中, 实际 class=%d WorkID=%d", label, res.Class, res.WorkID)
	}
	res = checkRouting(t, svc, label, DuplicateCheckItem{SiteKey: routingSitePixiv, SiteWorkID: "404"})
	if res.Class != DuplicateMiss {
		t.Fatalf("%s: 作品未收录期望未命中, 实际 class=%d", label, res.Class)
	}
	res = checkRouting(t, svc, label, DuplicateCheckItem{SiteKey: "", SiteWorkID: "1001"})
	if res.Class != DuplicateMiss {
		t.Fatalf("%s: 空站点键期望未命中, 实际 class=%d", label, res.Class)
	}

	// ② 命中有冲突：交集非空，载荷按期望角色原序
	res = checkRouting(t, svc, label, DuplicateCheckItem{SiteKey: routingSitePixiv, SiteWorkID: "1001",
		Roles: []string{entity.StoreTypeImage, entity.StoreTypeVideoTrack}})
	if res.Class != DuplicateHitConflict || res.WorkID != w1001 {
		t.Fatalf("%s: 交集非空期望命中冲突(WorkID=%d), 实际 class=%d WorkID=%d", label, w1001, res.Class, res.WorkID)
	}
	if len(res.ConflictRoles) != 1 || res.ConflictRoles[0] != entity.StoreTypeImage {
		t.Fatalf("%s: 冲突载荷期望 [image], 实际 %v", label, res.ConflictRoles)
	}

	// ③ 板块空：载荷=已有行角色全集（字母序）
	res = checkRouting(t, svc, label, DuplicateCheckItem{SiteKey: routingSitePixiv, SiteWorkID: "1001"})
	if res.Class != DuplicateHitConflict {
		t.Fatalf("%s: 板块空+已有行期望命中冲突, 实际 class=%d", label, res.Class)
	}
	if len(res.ConflictRoles) != 2 || res.ConflictRoles[0] != entity.StoreTypeImage || res.ConflictRoles[1] != entity.StoreTypeThumbnail {
		t.Fatalf("%s: 冲突载荷期望 [image thumbnail], 实际 %v", label, res.ConflictRoles)
	}

	// ④ 交集为空 → 命中无冲突
	res = checkRouting(t, svc, label, DuplicateCheckItem{SiteKey: routingSitePixiv, SiteWorkID: "1001",
		Roles: []string{entity.StoreTypeVideoTrack}})
	if res.Class != DuplicateHitNoConflict || res.WorkID != w1001 {
		t.Fatalf("%s: 交集空期望命中无冲突(WorkID=%d), 实际 class=%d WorkID=%d", label, w1001, res.Class, res.WorkID)
	}

	// ⑤ 零 store 行 → 命中无冲突（活行+软删行同键并存，软删行不占活跃身份）
	res = checkRouting(t, svc, label, DuplicateCheckItem{SiteKey: routingSitePixiv, SiteWorkID: "1002",
		Roles: []string{entity.StoreTypeImage}})
	if res.Class != DuplicateHitNoConflict {
		t.Fatalf("%s: 零行期望命中无冲突, 实际 class=%d", label, res.Class)
	}

	// ⑥ 软删行不参与定位（GORM scope 排除）→ 未命中（夹具中 1003 只有软删行）
	res = checkRouting(t, svc, label, DuplicateCheckItem{SiteKey: routingSitePixiv, SiteWorkID: "1003",
		Roles: []string{entity.StoreTypeImage}})
	if res.Class != DuplicateMiss {
		t.Fatalf("%s: 仅软删行期望未命中, 实际 class=%d", label, res.Class)
	}

	// ⑦ 跨站同 ID 各自命中本站行
	res = checkRouting(t, svc, label, DuplicateCheckItem{SiteKey: routingSiteBilibili, SiteWorkID: "1001"})
	if res.Class != DuplicateHitConflict {
		t.Fatalf("%s: 跨站同 ID 期望命中 bilibili 行, 实际 class=%d", label, res.Class)
	}
	if len(res.ConflictRoles) != 1 || res.ConflictRoles[0] != entity.StoreTypeAudioTrack {
		t.Fatalf("%s: bilibili 行冲突载荷期望 [audioTrack], 实际 %v", label, res.ConflictRoles)
	}

	// ⑧ 批量下标对齐（结果与输入一一对应，互不串位）
	items := []DuplicateCheckItem{
		{SiteKey: routingSitePixiv, SiteWorkID: "1001", Roles: []string{entity.StoreTypeVideoTrack}}, // 命中无冲突
		{SiteKey: routingSiteBilibili, SiteWorkID: "1001", Roles: nil},                               // 命中冲突
		{SiteKey: routingSitePixiv, SiteWorkID: "404", Roles: []string{entity.StoreTypeImage}},       // 未命中
	}
	results, err := svc.Check(context.Background(), items)
	if err != nil {
		t.Fatalf("%s: 批量 Check 失败: %v", label, err)
	}
	if len(results) != 3 {
		t.Fatalf("%s: 批量结果数期望 3, 实际 %d", label, len(results))
	}
	if results[0].Class != DuplicateHitNoConflict || results[0].WorkID != w1001 {
		t.Fatalf("%s: 批量第0项期望命中无冲突(%d), 实际 class=%d WorkID=%d", label, w1001, results[0].Class, results[0].WorkID)
	}
	if results[1].Class != DuplicateHitConflict || len(results[1].ConflictRoles) != 1 || results[1].ConflictRoles[0] != entity.StoreTypeAudioTrack {
		t.Fatalf("%s: 批量第1项期望命中冲突([audioTrack]), 实际 class=%d roles=%v", label, results[1].Class, results[1].ConflictRoles)
	}
	if results[2].Class != DuplicateMiss || results[2].WorkID != 0 {
		t.Fatalf("%s: 批量第2项期望未命中, 实际 class=%d WorkID=%d", label, results[2].Class, results[2].WorkID)
	}
}

// runDuplicateWALVisibility WAL 快照可见性与事务内读己之写两态取证。
// db 语义：基线=文件 WAL 多连接库直连入口（查重读与写事务各取各的池连接）；开启态=
// 统一入口（查重读自动落只读池，写事务经代理 BeginTx 落写池）。
func runDuplicateWALVisibility(t *testing.T, db *gorm.DB, label string) {
	t.Helper()
	ctx := context.Background()
	repo := NewRepository(db)
	svc := NewService(repo, newRoutingRoleSets(db))
	siteId := routingSeedSite(t, db, routingSiteVis)
	const key = "vis-1001"

	res := checkRouting(t, svc, label, DuplicateCheckItem{SiteKey: routingSiteVis, SiteWorkID: key})
	if res.Class != DuplicateMiss {
		t.Fatalf("%s: 初始态期望未命中, 实际 class=%d", label, res.Class)
	}

	// 未提交写事务：事务连接读己之写成立；池外查重读不见未提交行（WAL 快照只见已提交数据）；
	// 哨兵回滚零残留
	txErr := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		txCtx := context.WithValue(ctx, database.TxKey, tx)
		if err := tx.Create(routingWorkEntity(siteId, key, false)).Error; err != nil {
			return err
		}
		rows, err := repo.ListWorksBySiteAndWorkIDs(txCtx, siteId, []string{key})
		if err != nil {
			return err
		}
		if len(rows) != 1 {
			return fmt.Errorf("%s: 事务内查重定位读不到己之写（应见未提交行恰 1 条）, 实际 %d 条", label, len(rows))
		}
		res, err := svc.Check(ctx, []DuplicateCheckItem{{SiteKey: routingSiteVis, SiteWorkID: key}})
		if err != nil {
			return err
		}
		if res[0].Class != DuplicateMiss {
			return fmt.Errorf("%s: 未提交行对池外查重读可见（WAL 快照应只见已提交数据）, 实际 class=%d", label, res[0].Class)
		}
		return errVisRollback
	})
	if !errors.Is(txErr, errVisRollback) {
		t.Fatalf("%s: 事务应随哨兵回滚, 实际: %v", label, txErr)
	}
	res = checkRouting(t, svc, label, DuplicateCheckItem{SiteKey: routingSiteVis, SiteWorkID: key})
	if res.Class != DuplicateMiss {
		t.Fatalf("%s: 回滚后查重应未命中, 实际 class=%d", label, res.Class)
	}

	// 提交后：新读快照立即可见（读池连接不滞留旧帧）——短暂轮询容忍连接级时序
	if err := db.Create(routingWorkEntity(siteId, key, false)).Error; err != nil {
		t.Fatalf("%s: 提交阶段落行失败: %v", label, err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		res, err := svc.Check(ctx, []DuplicateCheckItem{{SiteKey: routingSiteVis, SiteWorkID: key}})
		if err != nil {
			t.Fatalf("%s: 池外查重读失败: %v", label, err)
		}
		if res[0].Class == DuplicateHitNoConflict && res[0].WorkID != 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: 提交后查重读持续不可见（读快照滞留旧帧嫌疑）, class=%d", label, res[0].Class)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// newRoutingWALDB 文件 WAL 库（DSN 与生产同形态）+ 完整迁移（外键强制 + 部分唯一索引）。
// 基线态可见性子测试用：内存单连接库无法表达「另一连接的读」
func newRoutingWALDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := filepath.Join(t.TempDir(), "duplicate-routing-wal.db") + "?_journal_mode=WAL&_synchronous=NORMAL&_busy_timeout=5000&_foreign_keys=on"
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("打开 WAL 测试库失败: %v", err)
	}
	if err := migration.AutoMigrate(db); err != nil {
		t.Fatalf("WAL 测试库迁移失败: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, e := db.DB(); e == nil {
			_ = sqlDB.Close()
		}
	})
	return db
}

// TestDuplicateCheckRouterOffEquivalence 基线态（原访问规则）：真实仓储三分类逐项 +
// WAL 快照可见性 + 事务内读己之写
func TestDuplicateCheckRouterOffEquivalence(t *testing.T) {
	if testing.Short() {
		t.Skip("SQLite 驱动依赖 CGO")
	}
	t.Setenv(database.EnvAccessRouter, "0")
	db, err := migration.OpenTestDB()
	if err != nil {
		t.Skipf("环境无 CGO SQLite，跳过: %v", err)
	}
	defer func() {
		if sqlDB, e := db.DB(); e == nil {
			_ = sqlDB.Close()
		}
	}()
	runDuplicateRealDBSuite(t, db, "RouterOff")
	runDuplicateWALVisibility(t, newRoutingWALDB(t), "RouterOff")
}

// TestDuplicateCheckRouterOnEquivalence 统一代理开启态（生产装配序 Init→迁移→激活）：
// 同判据全套重跑 + 统一入口接管断言（兼容入口返回统一实例，ConnPool 非直接物理池）。
// database.Init 进程内仅允许一次（sync.Once）——本测试是本包唯一调用点
func TestDuplicateCheckRouterOnEquivalence(t *testing.T) {
	if testing.Short() {
		t.Skip("SQLite 驱动依赖 CGO")
	}
	t.Setenv(database.EnvAccessRouter, "1")
	dbPath := filepath.Join(t.TempDir(), "duplicate-routing-on.db")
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

	entry := database.GetDB()
	got := database.ReadDBFromContext(context.Background(), nil)
	if got == nil {
		t.Fatal("代理开启时兼容入口应返回统一入口实例")
	}
	if _, isPhysical := got.Statement.ConnPool.(*sql.DB); isPhysical {
		t.Fatal("代理开启后统一入口 ConnPool 应为代理（非直接物理池）")
	}

	runDuplicateRealDBSuite(t, entry, "RouterOn")
	runDuplicateWALVisibility(t, entry, "RouterOn")
}
