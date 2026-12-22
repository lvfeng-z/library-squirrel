package work

// 阶段5 业务链A（作品身份收敛）存储层两态取证（方案 4.3「下载任务保存作品信息」行）。
// 「两任务同时越过初次查重」的并发窗口双保障 = SaveWorkInfo 写事务内重查
// （saveOrUpdateWork → GetBySiteAndSiteWorkID，backend/work/service.go:2515）+ 活跃作品
// 部分唯一索引（idx_work_site_site_work_active，migration/migrate.go:324）。同一组判据在
// 原访问规则基线（统一代理关闭，OpenTestDB/WAL 文件库直连）与统一代理开启
// （LIBSQ_ACCESS_ROUTER=1，database.Init→迁移→ActivateAccessRouter 生产装配序）下各跑一遍：
//   - 并发同身份收敛：G 个 goroutine 并发 SaveWorkInfo 同一 (站点, 站点作品 ID) 全部成功、
//     收敛同一行、活行恰 1（后到者走重查 Updates 分支，唯一索引后盾不被触发）；
//   - 跨站独立：同站点作品 ID 在两站各自建行互不拦截，同站重存收敛回既有行；
//   - 唯一索引后盾与错误保真：绕过重查直插同键第二活行必须被拒绝且 UNIQUE 违约如实透传；
//   - 事务内读己之写 + 池外读 WAL 快照：未提交写行对事务内重查可见、对池外查重读不可见
//     （基线=另一池连接 / 开启态=只读池），回滚零残留，提交后立即可见。
// 查重三分类判定与查重读取的两态取证在 backend/duplicate 包（service_routing_test.go）；
// SaveWorkInfo 周边元数据语义的既有断言见 save_work_info_*_test.go（本文件不重复）。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/library-squirrel/backend/authorRole"
	entity2 "github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/database"
	"github.com/library-squirrel/backend/migration"
	"github.com/library-squirrel/backend/reWorkAuthor"
	"github.com/library-squirrel/backend/reWorkTag"
	"github.com/library-squirrel/backend/reWorkWorkSet"
	"github.com/library-squirrel/backend/shareLock"
	"github.com/library-squirrel/backend/siteAuthor"
	"github.com/library-squirrel/backend/siteTag"
	"github.com/library-squirrel/backend/tagNamespace"
	sdkdto "github.com/lvfeng-z/library-squirrel-sdk/dto"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// errRoutingTxRollback 可见性子测试的回滚哨兵：让外层写事务带着未提交行走回滚路径
var errRoutingTxRollback = errors.New("routing visibility rollback sentinel")

// routingConcurrentGoroutines 并发同身份收敛的并发度
const routingConcurrentGoroutines = 6

// newRoutingSaveWorkInfoEnv 与 newSaveWorkInfoTestEnv 同构（复用其真实件装配面：work/
// siteAuthor/siteTag/reWork 系真实服务，其余依赖 nil 空输入早退），但底库由参数注入——
// 基线态传 OpenTestDB 库、开启态传统一入口实例，全部子服务随入口一并置于代理之后
// （与生产装配序一致：仓储在激活后装配接收统一入口）
func newRoutingSaveWorkInfoEnv(t *testing.T, db *gorm.DB) *Service {
	t.Helper()
	return NewService(
		NewRepository(db),
		&txTransactor{db: db},
		nil, // LocalTagReader
		nil, // LocalAuthorReader
		nil, // SiteTagReader
		nil, // SiteAuthorReader
		nil, // SiteReader
		nil, // ResourceReader
		reWorkTag.NewService(reWorkTag.NewRepository(db), &txTransactor{db: db}, tagNamespace.NewService(tagNamespace.NewRepository(db))), // ReWorkTagWriter（真实件）
		reWorkWorkSet.NewRepository(db), // ReWorkWorkSetWriter（真实件）
		nil,                             // ResourceDeleter
		siteAuthor.NewService(siteAuthor.NewRepository(db), nil, nil, nil, nil), // SiteAuthorWriter（真实件）
		siteTag.NewService(siteTag.NewRepository(db), nil, nil, nil, nil, nil),  // SiteTagWriter（真实件）
		nil, // WorkSetWriter
		reWorkAuthor.NewService(reWorkAuthor.NewRepository(db), &txTransactor{db: db}, authorRole.NewService(authorRole.NewRepository(db))), // ReWorkAuthorWriter（真实件）
		nil, nil, nil, nil, // LocalTagBatchReader / SiteTagBatchReader / SiteBatchReader / LocalAuthorBatchReader
		nil, nil, nil, nil, // SiteAuthorBatchReader / ResourceBatchReader / ResourceStoreBatchReader / StoreBatchReader
		nil, nil, nil, nil, // ReWorkTagBatchReader / LocalTagFindOrCreator / LocalAuthorFindOrCreator / StoreDeleter
		nil, nil, nil, nil, // RunningTaskStopper / ResourceStoreHardDeleter / WorkSetRelationWriter / CoverReferenceClearer
		shareLock.NewShareLockRegistry(),                        // WorkLockChecker（真实件：纯内存能力）
		tagNamespace.NewService(tagNamespace.NewRepository(db)), // TagNamespaceInventoryWriter（真实件）
		authorRole.NewService(authorRole.NewRepository(db)),     // AuthorRoleInventoryWriter（真实件）
	)
}

// routingSeedSite 落站点行（键即身份），返回自增 ID
func routingSeedSite(t *testing.T, db *gorm.DB, key string) int64 {
	t.Helper()
	s := entity2.NewSite()
	s.SiteKey = key
	s.SiteName = sql.NullString{String: key + "-名", Valid: true}
	if err := db.Create(s).Error; err != nil {
		t.Fatalf("落站点行失败 key=%s: %v", key, err)
	}
	return s.GetID()
}

// routingSaveWorkResp 最小作品声明（Work 单体：复合键 + 站点侧名，周边元数据空输入早退）
func routingSaveWorkResp(siteWorkId string) *sdkdto.WorkResponse {
	return &sdkdto.WorkResponse{
		Work: &sdkdto.WorkDTO{
			SiteWorkId:   &siteWorkId,
			SiteWorkName: &siteWorkId,
		},
	}
}

func routingBackstopWork(siteId int64, siteWorkId string) *entity2.Work {
	w := entity2.NewWork()
	w.SiteID = sql.NullInt64{Int64: siteId, Valid: true}
	w.SiteWorkID = sql.NullString{String: siteWorkId, Valid: true}
	w.SiteWorkName = sql.NullString{String: "作品" + siteWorkId, Valid: true}
	return w
}

// routingSaveWorkInfo 走完整 SaveWorkInfo 事务入口保存一次（失败即 Fatal）
func routingSaveWorkInfo(t *testing.T, svc *Service, siteId int64, siteWorkId string, label string) int64 {
	t.Helper()
	wt := entity2.NewWorkTask(1)
	wt.SiteID = sql.NullInt64{Int64: siteId, Valid: true}
	id, err := svc.SaveWorkInfo(context.Background(), entity2.NewTask(), wt, routingSaveWorkResp(siteWorkId))
	if err != nil {
		t.Fatalf("%s: SaveWorkInfo 失败 site=%d key=%s: %v", label, siteId, siteWorkId, err)
	}
	return id
}

// routingAssertActiveWorkCount 断言同键活行/全行数（全行经 Unscoped 含软删）
func routingAssertActiveWorkCount(t *testing.T, db *gorm.DB, siteId int64, siteWorkId string, want int64, label string) {
	t.Helper()
	var active, total int64
	if err := db.Model(&entity2.Work{}).Where("site_id = ? AND site_work_id = ?", siteId, siteWorkId).Count(&active).Error; err != nil {
		t.Fatalf("%s: 统计活行失败: %v", label, err)
	}
	if err := db.Unscoped().Model(&entity2.Work{}).Where("site_id = ? AND site_work_id = ?", siteId, siteWorkId).Count(&total).Error; err != nil {
		t.Fatalf("%s: 统计全行失败: %v", label, err)
	}
	if active != want || total != want {
		t.Fatalf("%s: 同键行数不符（双保障应恰 %d 条活行且无软删残行）: 活行=%d 全行=%d", label, want, active, total)
	}
}

// runRoutingConcurrentSave G 个 goroutine 同时越过初次查重窗口并发保存同一身份：
// 后到者应在写事务内重查收敛到 Updates 分支——全部成功、返回 ID 全等、活行恰 1。
// 单写连接下事务串行化（后到事务 Begin 排队于先到事务提交之后，重查必见已提交行），
// 唯一索引不被触发；两态行为等价即「连接选择未掩盖收敛语义」
func runRoutingConcurrentSave(t *testing.T, svc *Service, db *gorm.DB, siteId int64, siteWorkId string, label string) []int64 {
	t.Helper()
	ctx := context.Background()
	ids := make([]int64, routingConcurrentGoroutines)
	errs := make([]error, routingConcurrentGoroutines)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < routingConcurrentGoroutines; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			wt := entity2.NewWorkTask(1)
			wt.SiteID = sql.NullInt64{Int64: siteId, Valid: true}
			ids[i], errs[i] = svc.SaveWorkInfo(ctx, entity2.NewTask(), wt, routingSaveWorkResp(siteWorkId))
		}(i)
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("%s: 并发 SaveWorkInfo #%d 失败（写事务内重查应使后到者收敛 Updates 分支）: %v", label, i, err)
		}
	}
	for i, id := range ids {
		if id != ids[0] {
			t.Fatalf("%s: 并发保存返回 ID 不一致（应收敛同一行）: #%d=%d, #0=%d", label, i, id, ids[0])
		}
	}
	routingAssertActiveWorkCount(t, db, siteId, siteWorkId, 1, label+"：并发保存收敛后")
	return ids
}

// assertRoutingUniqueBackstop 绕过事务内重查直插同键第二活行：部分唯一索引必须拒绝且
// UNIQUE 违约如实透传（错误路径保真，无吞错/改写）——「唯一索引」一腿的独立存在性证明
func assertRoutingUniqueBackstop(t *testing.T, db *gorm.DB, siteId int64, siteWorkId string, label string) {
	t.Helper()
	ctx := context.Background()
	repo := NewRepository(db)
	if err := repo.Create(ctx, routingBackstopWork(siteId, siteWorkId)); err != nil {
		t.Fatalf("%s: 首插应成功: %v", label, err)
	}
	err := repo.Create(ctx, routingBackstopWork(siteId, siteWorkId))
	if err == nil {
		t.Fatalf("%s: 同键第二活行必须被部分唯一索引拒绝", label)
	}
	if !strings.Contains(strings.ToUpper(err.Error()), "UNIQUE") {
		t.Fatalf("%s: 唯一索引违约错误应如实透传（含 UNIQUE 字样）, 实际: %v", label, err)
	}
	routingAssertActiveWorkCount(t, db, siteId, siteWorkId, 1, label+"：唯一索引后盾")
}

// runRoutingCrossSiteIndependence 跨站独立：同站点作品 ID 在两站各自建行互不拦截；
// 同站重存收敛回既有行（Updates 分支，不产生第二行）
func runRoutingCrossSiteIndependence(t *testing.T, svc *Service, db *gorm.DB, siteA, siteB int64, label string) {
	t.Helper()
	const key = "shared-id"
	idA1 := routingSaveWorkInfo(t, svc, siteA, key, label+"：站点A首存")
	idB := routingSaveWorkInfo(t, svc, siteB, key, label+"：站点B首存")
	if idB == idA1 {
		t.Fatalf("%s: 跨站同 ID 不得互相拦截复用同一行: A=%d B=%d", label, idA1, idB)
	}
	idA2 := routingSaveWorkInfo(t, svc, siteA, key, label+"：站点A重存")
	if idA2 != idA1 {
		t.Fatalf("%s: 同站重存应收敛回既有行（重查 Updates 分支）: 首存=%d 重存=%d", label, idA1, idA2)
	}
	routingAssertActiveWorkCount(t, db, siteA, key, 1, label+"：站点A")
	routingAssertActiveWorkCount(t, db, siteB, key, 1, label+"：站点B")
}

// runRoutingTxVisibility 事务内读己之写 + 池外读 WAL 快照（saveOrUpdateWork 重查窗口语义）。
// db 语义：基线=文件 WAL 多连接库直连入口；开启态=统一入口（写事务经代理 BeginTx 落写池，
// 池外查重读落只读池）。须在多连接库上运行——单连接内存库的池外读会排队阻塞形成自锁
func runRoutingTxVisibility(t *testing.T, db *gorm.DB, siteId int64, label string) {
	t.Helper()
	ctx := context.Background()
	repo := NewRepository(db)
	const key = "tx-visibility-key"

	txErr := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		txCtx := context.WithValue(ctx, database.TxKey, tx)
		if err := tx.Create(routingBackstopWork(siteId, key)).Error; err != nil {
			return err
		}
		// 事务内重查（saveOrUpdateWork 窗口）：同一事务连接读己之写
		got, err := repo.GetBySiteAndSiteWorkID(txCtx, siteId, key)
		if err != nil {
			return err
		}
		if got == nil {
			return fmt.Errorf("%s: 事务内重查读不到己之写（saveOrUpdateWork 窗口语义破坏）", label)
		}
		// 池外查重读（基线=另一连接 / 开启态=只读池）：WAL 快照只见已提交数据
		rows, err := repo.ListBySiteAndSiteWorkIDs(ctx, []int64{siteId}, []string{key})
		if err != nil {
			return err
		}
		if len(rows) != 0 {
			return fmt.Errorf("%s: 未提交行对池外查重读可见（WAL 快照应只见已提交数据）, 实际 %d 条", label, len(rows))
		}
		return errRoutingTxRollback
	})
	if !errors.Is(txErr, errRoutingTxRollback) {
		t.Fatalf("%s: 事务应随哨兵回滚, 实际: %v", label, txErr)
	}
	routingAssertActiveWorkCount(t, db, siteId, key, 0, label+"：回滚后")

	// 提交后：池外查重读立即可见（新读快照不滞留旧帧）——短暂轮询容忍连接级时序
	if err := repo.Create(ctx, routingBackstopWork(siteId, key)); err != nil {
		t.Fatalf("%s: 提交阶段落行失败: %v", label, err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		rows, err := repo.ListBySiteAndSiteWorkIDs(ctx, []int64{siteId}, []string{key})
		if err != nil {
			t.Fatalf("%s: 池外查重读失败: %v", label, err)
		}
		if len(rows) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: 提交后查重读持续不可见（读快照滞留旧帧嫌疑）", label)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// newRoutingWALDB 文件 WAL 库（DSN 与生产同形态）+ 完整迁移（外键强制 + 部分唯一索引）
func newRoutingWALDB(t *testing.T) *gorm.DB {
	t.Helper()
	dsn := filepath.Join(t.TempDir(), "work-routing-wal.db") + "?_journal_mode=WAL&_synchronous=NORMAL&_busy_timeout=5000&_foreign_keys=on"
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

// TestSaveWorkInfoIdentityRouterOff 基线态（原访问规则）：并发同身份收敛 + 跨站独立 +
// 唯一索引后盾与错误保真 + WAL 事务可见性
func TestSaveWorkInfoIdentityRouterOff(t *testing.T) {
	if testing.Short() {
		t.Skip("内存 SQLite 依赖 CGO")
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
	svc := newRoutingSaveWorkInfoEnv(t, db)
	siteA := routingSeedSite(t, db, "routing-a")
	siteB := routingSeedSite(t, db, "routing-b")
	runRoutingConcurrentSave(t, svc, db, siteA, "conv-key", "RouterOff")
	runRoutingCrossSiteIndependence(t, svc, db, siteA, siteB, "RouterOff")
	assertRoutingUniqueBackstop(t, db, siteB, "backstop-key", "RouterOff")
	// WAL 多连接形态下的快照可见性（单连接内存库无法表达「另一连接的读」）
	wal := newRoutingWALDB(t)
	runRoutingTxVisibility(t, wal, routingSeedSite(t, wal, "routing-vis"), "RouterOff")
}

// TestSaveWorkInfoIdentityRouterOn 统一代理开启态（生产装配序 Init→迁移→激活）：统一入口
// 接管断言 + 同判据全套重跑。database.Init 进程内仅允许一次（sync.Once）——本测试是本包
// 唯一调用点；基线态判据在 TestSaveWorkInfoIdentityRouterOff
func TestSaveWorkInfoIdentityRouterOn(t *testing.T) {
	if testing.Short() {
		t.Skip("SQLite 驱动依赖 CGO")
	}
	t.Setenv(database.EnvAccessRouter, "1")
	dbPath := filepath.Join(t.TempDir(), "work-routing-on.db")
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

	svc := newRoutingSaveWorkInfoEnv(t, entry)
	siteA := routingSeedSite(t, entry, "routing-a")
	siteB := routingSeedSite(t, entry, "routing-b")
	runRoutingConcurrentSave(t, svc, entry, siteA, "conv-key", "RouterOn")
	runRoutingCrossSiteIndependence(t, svc, entry, siteA, siteB, "RouterOn")
	assertRoutingUniqueBackstop(t, entry, siteB, "backstop-key", "RouterOn")
	runRoutingTxVisibility(t, entry, siteA, "RouterOn")
}
