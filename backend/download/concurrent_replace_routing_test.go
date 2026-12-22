package download

// 阶段5 业务链B（替换确认与资源/文件一致性）：原访问规则（基线）与统一代理
// （LIBSQ_ACCESS_ROUTER=1 经 ActivateAccessRouter 激活）两态定向验证。
// 与 stub 级替换矩阵（staging_test.go）不同，本文件按生产装配形态接线真实依赖——
// 真实 persistentStore.Service（StoreIngestor 四调用 + 替换软删原语）、真实
// resource.Service/仓储（资源查询/挂载/完整度）、真实 resource.ReplacementService、
// 真实 backup.Service（FileMover/备份还原）与真实 DB 事务（WithTransactionContext），
// 在真实文件系统上验证六场景：
//  1. 确认等待期间受害者行被其他路径软删——提交窗口重查 victim 集=空的收口语义两态等价；
//  2. 确认等待期间所选角色出现新活行——victim 集按提交窗口现状圈定（新行并入本次替换）；
//  3. 事务提交失败及其补偿——无孤儿文件、无悬空资源记录、登记行收口；
//  4. 并发替换同一资源（同步点交错）——file_path 活行唯一 + 记录↔文件一致性定点实验；
//  5. 并发替换同一资源（自然并发）——全局不变量裁决（-race 下并发安全）；
//  6. 并发下取消传播——被取消方中断交控制面零 DB 副作用，另一方正常完成。
// 对账断言（assertReplReconciliation）：活 persistent_store 行 ↔ 磁盘文件、同挂载键至多
// 一条指向活行的关联、store_ingest_journal 清空。
// 结构说明：database.Init 为进程级 once——Close 后二次 Init 不重建全局入口，故 RouterOn
// 态激活一次、六场景共享统一入口库，场景间以 workId/派生路径域隔离（基线态每场景独立
// OpenTestDB，无共享）。归属纪律：两态同现记基线既有，仅单态出现方记分流回归。

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/library-squirrel/backend/backup"
	"github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/database"
	"github.com/library-squirrel/backend/duplicate"
	"github.com/library-squirrel/backend/migration"
	"github.com/library-squirrel/backend/persistentStore"
	"github.com/library-squirrel/backend/resource"
	"github.com/library-squirrel/backend/shareLock"
	"github.com/library-squirrel/backend/storeRegistry"
	"github.com/library-squirrel/backend/taskManager"

	sdkdto "github.com/lvfeng-z/library-squirrel-sdk/dto"
	"gorm.io/gorm"
)

// ==== 两态引导与真实依赖装配 ====

// replStoreRegOnce store/work 白名单注册进程级一次（生产由装配期注册；测试二进制内共享）
var replStoreRegOnce sync.Once

func registerReplStoreDir(t *testing.T) {
	t.Helper()
	replStoreRegOnce.Do(func() {
		if err := storeRegistry.Register(storeRegistry.StoreDir{Path: "store/work", Owner: "phase5-repl-routing-test"}); err != nil {
			t.Fatalf("注册 store/work 白名单失败: %v", err)
		}
	})
}

// openReplBaselineDB 基线态引导：OpenTestDB（原访问规则，每场景独立内存库）
func openReplBaselineDB(t *testing.T) *gorm.DB {
	t.Helper()
	registerReplStoreDir(t)
	db, err := migration.OpenTestDB()
	if err != nil {
		t.Skipf("环境无 CGO SQLite，跳过: %v", err)
	}
	return db
}

// openReplRouterOnDB 统一入口态引导：t.Setenv + Init + AutoMigrate + ActivateAccessRouter
// （database.Init 为 once——本函数在 RouterOn 父级子测试调用一次，六场景共享入口库，
// 场景间以 workId/派生路径域隔离）
func openReplRouterOnDB(t *testing.T) *gorm.DB {
	t.Helper()
	registerReplStoreDir(t)
	if testing.Short() {
		t.Skip("统一入口依赖 CGO SQLite")
	}
	t.Setenv(database.EnvAccessRouter, "1")
	dbPath := filepath.Join(t.TempDir(), "repl-routing-router-on.db")
	if err := database.Init(dbPath); err != nil {
		t.Fatalf("初始化统一入口底层库失败: %v", err)
	}
	if err := migration.AutoMigrate(database.GetDB()); err != nil {
		t.Fatalf("测试库迁移失败: %v", err)
	}
	if err := database.ActivateAccessRouter(); err != nil {
		t.Fatalf("激活统一访问代理失败: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return database.GetDB()
}

// replTxAdapter 生产 dbTransactorAdapter 同构事务执行器（download.Transactor 实现）
type replTxAdapter struct {
	db *gorm.DB
}

func (a replTxAdapter) ExecInTransaction(ctx context.Context, fn func(ctx context.Context) error) error {
	return database.WithTransactionContext(ctx, a.db, func(tx *gorm.DB) error {
		txCtx := context.WithValue(ctx, database.TxKey, tx)
		return fn(txCtx)
	})
}

// replWorkLiveness 作品活行查询适配（resource.ReplaceWorkLivenessReader）：
// 查无行=已软删语义（返回 nil, nil，resolveVictims 跳过派生）
type replWorkLiveness struct {
	db *gorm.DB
}

func (l replWorkLiveness) GetById(ctx context.Context, id int64) (*entity.Work, error) {
	var w entity.Work
	err := l.db.WithContext(ctx).First(&w, id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &w, nil
}

// replResourceSaverAdapter 资源保存适配（download.ResourceSaver；生产 resourceSaverAdapter 同构）
type replResourceSaverAdapter struct {
	svc *resource.Service
}

func (a replResourceSaverAdapter) Save(ctx context.Context, res *entity.Resource) (int64, error) {
	if err := a.svc.Save(ctx, res); err != nil {
		return 0, err
	}
	return res.GetID(), nil
}

func (a replResourceSaverAdapter) Updates(ctx context.Context, res *entity.Resource) error {
	return a.svc.Updates(ctx, res)
}

// replRoutingEnv 真实依赖装配（生产 app.go 装配形态；DB 可为基线库或统一入口库）
type replRoutingEnv struct {
	db        *gorm.DB
	workDir   string
	psRepo    *persistentStore.PersistentStoreRepository
	ps        *persistentStore.Service // StoreIngestor + ReplaceStoreDeleter/RowReader/HardDeleter
	resSvc    *resource.Service        // ResourceReader/ResourceRecomputer/ReplaceResourceLister
	resRepo   *resource.ResourceRepository
	assocRepo *resource.ResourceStoreRepository
	replace   resource.ReplaceStoreOps // 真实 ReplacementService
	lock      shareLock.ShareLockRegistry
	backupSvc *backup.Service
}

func newReplRoutingEnv(t *testing.T, db *gorm.DB) *replRoutingEnv {
	t.Helper()
	workDir := t.TempDir()
	psRepo := persistentStore.NewRepository(db)
	assocRepo := resource.NewResourceStoreRepository(db)
	resRepo := resource.NewRepository(db)
	backupSvc := backup.NewService(backup.NewRepository(db), func() string { return workDir })
	ps := persistentStore.NewService(psRepo, backupSvc, func() string { return workDir })
	resSvc := resource.NewService(resRepo, assocRepo, ps)
	lock := shareLock.NewShareLockRegistry()
	replace := resource.NewReplacementService(
		resSvc,    // ReplaceResourceLister
		assocRepo, // ReplaceResourceStoreLister
		ps,        // ReplaceStoreRowReader
		ps,        // ReplaceStoreDeleter
		backupSvc, // ReplaceBackupRestorer
		replWorkLiveness{db: db},
		resSvc, // ResourceRecomputer
		stubWorkDirProvider{dir: workDir},
		lock,      // ReplaceWorkLockChecker
		assocRepo, // ReplaceAssocRemover
		ps,        // ReplaceRowHardDeleter
	)
	return &replRoutingEnv{
		db: db, workDir: workDir,
		psRepo: psRepo,
		ps:     ps, resSvc: resSvc, resRepo: resRepo, assocRepo: assocRepo,
		replace: replace, lock: lock, backupSvc: backupSvc,
	}
}

// ==== 场景域派生（共享统一入口库的场景隔离键） ====

// replSiteWorkId 场景派生复合键（workId 一一对应，隔离共享库内的派生目录域）
func replSiteWorkId(workId int64) string { return fmt.Sprintf("sw%d", workId) }

// replDirRel 派生落盘目录 relPath（与 resolveStoreDir 同构：store/work/{桶}/test-site_{sw}）
func replDirRel(siteWorkId string) string {
	return "store/work/" + bucketOf("test-site", siteWorkId) + "/test-site_" + siteWorkId
}

// replFinalRel 派生最终落盘 relPath
func replFinalRel(siteWorkId, fileName string) string {
	return replDirRel(siteWorkId) + "/" + fileName
}

// makeReplWorkTask 领域行（makeResumeWorkTask 同构，复合键按场景派生）
func makeReplWorkTask(taskId int64, siteWorkId string) *entity.WorkTask {
	wt := entity.NewWorkTask(taskId)
	wt.PluginPublicID = sql.NullString{String: "pub-1", Valid: true}
	wt.ResourceType = sql.NullString{String: entity.ResourceTypeImage, Valid: true}
	wt.SiteID = sql.NullInt64{Int64: 1, Valid: true}
	wt.SiteWorkID = sql.NullString{String: siteWorkId, Valid: true}
	wt.IncludeWorkInfo = true
	return wt
}

// replDupResult 查重桩判定（WorkID 按场景作品）
func replDupResult(class duplicate.DuplicateClass, workId int64, roles []string) duplicate.DuplicateCheckResult {
	return duplicate.DuplicateCheckResult{Class: class, WorkID: workId, WorkName: "已存在作品", ConflictRoles: roles}
}

// newReplSession 真实依赖执行会话（查重桩预置判定、板块模式 All）
func newReplSession(t *testing.T, fx *replRoutingEnv, taskId int64, siteWorkId string,
	dup duplicate.DuplicateCheckResult, handle taskManager.StrategyHandle) *execSession {
	t.Helper()
	wt := makeReplWorkTask(taskId, siteWorkId)
	deps := &Deps{
		WorkDirProvider:     stubWorkDirProvider{dir: fx.workDir},
		SiteKeyResolver:     &fakeSiteKeyResolver{keys: map[int64]string{1: "test-site"}},
		DuplicateChecker:    &fakeDupChecker{result: dup},
		WorkInfoSaver:       &stubWorkInfoSaver{savedWorkId: 500},
		ResourceReader:      fx.resSvc,
		ReplaceStoreOps:     fx.replace,
		ResourceSaver:       replResourceSaverAdapter{svc: fx.resSvc},
		ResourceUpdater:     replResourceSaverAdapter{svc: fx.resSvc},
		StoreIngestor:       fx.ps,
		ResourceStoreWriter: fx.assocRepo,
		ResourceRecomputer:  fx.resSvc,
		Transactor:          replTxAdapter{db: fx.db},
		StagingPaths:        stubStagingPaths{},
	}
	sess := newExecSession(deps, handle, wt)
	sess.mode = runMode{storeScope: storeScope{kind: scopeAll}}
	return sess
}

// seedReplVictimWork 预置替换受害者图（真库+真文件）：
// work {workId} → resource {workId+200} → image 活行（已完成、文件在派生最终路径）。
// 返回 resource ID、受害者 store 行 ID 与最终 relPath
func seedReplVictimWork(t *testing.T, fx *replRoutingEnv, workId int64, siteWorkId, oldContent string) (int64, int64, string) {
	t.Helper()
	ctx := context.Background()
	if err := fx.db.Exec("INSERT INTO work (id, create_time, update_time, deleted_at) VALUES (?, 0, 0, 0)", workId).Error; err != nil {
		t.Fatalf("铺 work 行失败: %v", err)
	}
	resourceId := workId + 200
	res := entity.NewResource()
	res.ID = resourceId
	res.WorkID = workId
	res.ResourceType = entity.ResourceTypeImage
	if err := fx.resRepo.Create(ctx, res); err != nil {
		t.Fatalf("铺 resource 行失败: %v", err)
	}
	finalRel := replFinalRel(siteWorkId, "image_000.png")
	victim := entity.NewPersistentStore()
	victim.FilePath = sql.NullString{String: finalRel, Valid: true}
	victim.FileName = sql.NullString{String: "image_000.png", Valid: true}
	victim.CompletedAt = 1
	if err := fx.psRepo.Create(ctx, victim); err != nil {
		t.Fatalf("铺受害者 store 行失败: %v", err)
	}
	assoc := entity.NewResourceStore()
	assoc.ResourceID = resourceId
	assoc.StoreType = entity.StoreTypeImage
	assoc.StoreSeq = 0
	assoc.StoreID = victim.GetID()
	if err := fx.assocRepo.Create(ctx, assoc); err != nil {
		t.Fatalf("铺受害者挂载关联失败: %v", err)
	}
	victimAbs := filepath.Join(fx.workDir, filepath.FromSlash(finalRel))
	if err := os.MkdirAll(filepath.Dir(victimAbs), 0o755); err != nil {
		t.Fatalf("建受害者目录失败: %v", err)
	}
	if err := os.WriteFile(victimAbs, []byte(oldContent), 0o644); err != nil {
		t.Fatalf("预置受害者文件失败: %v", err)
	}
	return resourceId, victim.GetID(), finalRel
}

// newReplReadyStream 构建已写满收尾的单流控制器（真实暂存写入器落会话暂存作用域内，
// 内容写出并 finalize 实测 SHA256——与下载循环写满后的流状态同形，供直驱提交点）
func newReplReadyStream(t *testing.T, fx *replRoutingEnv, taskId int64, role, generation string,
	finalRel string, content []byte, continuable bool) *streamController {
	t.Helper()
	stagingDir := stubStagingPaths{}.StagingPath(fx.workDir, taskId)
	if err := os.MkdirAll(stagingDir, 0o755); err != nil {
		t.Fatalf("建暂存目录失败: %v", err)
	}
	stagingAbs := filepath.Join(stagingDir, fmt.Sprintf("%s_%03d.png", role, 0))
	w, err := newStagingWriterFresh(stagingAbs, "")
	if err != nil {
		t.Fatalf("打开暂存写入器失败: %v", err)
	}
	if _, err := w.Write(content); err != nil {
		t.Fatalf("写暂存内容失败: %v", err)
	}
	actual, err := w.finalize()
	if err != nil {
		t.Fatalf("暂存收尾失败: %v", err)
	}
	spec := &sdkdto.StoreSpec{Role: role, Generation: generation}
	if continuable {
		spec.Continuable = new(true)
	}
	sc := newStreamController(spec, 0, w, stagingAbs, finalRel, filepath.Base(finalRel))
	sc.actualSha = actual
	return sc
}

// ==== 同步点包装（提交窗口交错控制） ====

// sequencedIngestor 落位前后同步点包装（其余调用直委派）
type sequencedIngestor struct {
	delegate    StoreIngestor
	beforePlace func()
	afterPlace  func()
}

func (s *sequencedIngestor) PrepareIngest(ctx context.Context, items []persistentStore.IngestItem) ([]int64, error) {
	return s.delegate.PrepareIngest(ctx, items)
}

func (s *sequencedIngestor) PlaceIngest(ctx context.Context, intentIds []int64) error {
	if s.beforePlace != nil {
		s.beforePlace()
	}
	err := s.delegate.PlaceIngest(ctx, intentIds)
	if err == nil && s.afterPlace != nil {
		s.afterPlace()
	}
	return err
}

func (s *sequencedIngestor) CommitIngest(ctx context.Context, intentId int64, relPath string, fileName string, expectedSha, actualSha sql.NullString) (int64, error) {
	return s.delegate.CommitIngest(ctx, intentId, relPath, fileName, expectedSha, actualSha)
}

func (s *sequencedIngestor) AbortIngest(ctx context.Context, intentIds []int64) error {
	return s.delegate.AbortIngest(ctx, intentIds)
}

// sequencedTransactor 事务前同步点包装
type sequencedTransactor struct {
	delegate Transactor
	beforeTx func()
}

func (t *sequencedTransactor) ExecInTransaction(ctx context.Context, fn func(ctx context.Context) error) error {
	if t.beforeTx != nil {
		t.beforeTx()
	}
	return t.delegate.ExecInTransaction(ctx, fn)
}

// sequencedReplaceOps 软删前后同步点包装（并发替换实验串行化两请求软删相位——
// 隔离「双 MoveToBackup 竞态」这一非本实验目标的变量，其余调用直委派）
type sequencedReplaceOps struct {
	delegate         resource.ReplaceStoreOps
	beforeSoftDelete func()
	afterSoftDelete  func()
}

func (s *sequencedReplaceOps) SoftDeleteWorkStoreRoles(ctx context.Context, workId int64, roles []string) ([]resource.StoreRef, error) {
	if s.beforeSoftDelete != nil {
		s.beforeSoftDelete()
	}
	victims, err := s.delegate.SoftDeleteWorkStoreRoles(ctx, workId, roles)
	if err == nil && s.afterSoftDelete != nil {
		s.afterSoftDelete()
	}
	return victims, err
}

func (s *sequencedReplaceOps) RestoreReplacedStores(ctx context.Context, scope resource.RestoreScope) error {
	return s.delegate.RestoreReplacedStores(ctx, scope)
}

// ==== 观测与断言 ====

// 终态观测（staging_test.go 的 handleFinished/failMsgView 只认 *confirmHandle 具体类型，
// 本文件的包装柄经此观测——类型断言按动态类型精确匹配）
func replHandleFinished(h taskManager.StrategyHandle) bool {
	switch v := h.(type) {
	case *confirmHandle:
		return v.finished && !v.failed
	case *windowConfirmHandle:
		return v.finished && !v.failed
	case *blockingConfirmHandle:
		return v.finished && !v.failed
	}
	return false
}

func replHandleFailed(h taskManager.StrategyHandle) bool {
	switch v := h.(type) {
	case *confirmHandle:
		return v.failed
	case *windowConfirmHandle:
		return v.failed
	case *blockingConfirmHandle:
		return v.failed
	}
	return false
}

func replHandleSkipped(h taskManager.StrategyHandle) bool {
	switch v := h.(type) {
	case *confirmHandle:
		return len(v.skipMsgs) > 0
	case *windowConfirmHandle:
		return len(v.skipMsgs) > 0
	case *blockingConfirmHandle:
		return len(v.skipMsgs) > 0
	}
	return false
}

func replHandleFailMsg(h taskManager.StrategyHandle) string {
	switch v := h.(type) {
	case *confirmHandle:
		return v.failMsg
	case *windowConfirmHandle:
		return v.failMsg
	case *blockingConfirmHandle:
		return v.failMsg
	}
	return ""
}

// replRowView 行观测载荷
type replRowView struct {
	ID        int64
	DeletedAt int64
	ActualSha sql.NullString
}

// replRowAt 按路径查行（含已删；ORDER BY id 取首行）
func replRowAt(t *testing.T, fx *replRoutingEnv, relPath string) replRowView {
	t.Helper()
	var v replRowView
	err := fx.db.Raw("SELECT id, deleted_at, actual_sha256 FROM persistent_store WHERE file_path = ? ORDER BY id", relPath).
		Row().Scan(&v.ID, &v.DeletedAt, &v.ActualSha)
	if err != nil {
		t.Fatalf("按路径查行失败(%s): %v", relPath, err)
	}
	return v
}

// replLiveRowAt 按路径查活行（deleted_at=0；无活行 Fatal——语义=「该路径应有活行」）
func replLiveRowAt(t *testing.T, fx *replRoutingEnv, relPath string) replRowView {
	t.Helper()
	var v replRowView
	err := fx.db.Raw("SELECT id, deleted_at, actual_sha256 FROM persistent_store WHERE file_path = ? AND deleted_at = 0 ORDER BY id", relPath).
		Row().Scan(&v.ID, &v.DeletedAt, &v.ActualSha)
	if err != nil {
		t.Fatalf("按路径查活行失败(%s): %v", relPath, err)
	}
	return v
}

// liveRowCountInDir 场景目录域内活 persistent_store 行数（instr 前缀匹配，避免 LIKE 通配歧义）
func liveRowCountInDir(t *testing.T, fx *replRoutingEnv, dirRel string) int64 {
	t.Helper()
	var n int64
	if err := fx.db.Raw("SELECT COUNT(*) FROM persistent_store WHERE deleted_at = 0 AND instr(file_path, ?) = 1", dirRel+"/").Scan(&n).Error; err != nil {
		t.Fatalf("查活行数失败: %v", err)
	}
	return n
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// assertReplReconciliation 资源记录与文件一致性对账（①②按场景目录域收窄——RouterOn 态
// 六场景共享统一入口库，跨场景行/文件互不可见）：
// ① 场景目录域内每条活 persistent_store 行的 file_path 在磁盘在位；
// ② store/work 子树下每个磁盘文件有对应活行（无孤儿文件；workDir 每场景独立）；
// ③ 同挂载键（resource_id+store_type+store_seq）至多一条指向活行 store 的关联（无双活挂载）；
// ④ store_ingest_journal 清空（提交窗口收口完毕，无滞留登记）。
func assertReplReconciliation(t *testing.T, fx *replRoutingEnv, dirRel string) {
	t.Helper()
	// ① 场景目录域内活行 → 文件在位（字段名 FilePath 对应列 file_path）
	type row struct {
		ID       int64
		FilePath string
	}
	rows := []row{}
	if err := fx.db.Raw("SELECT id, file_path FROM persistent_store WHERE deleted_at = 0 AND instr(file_path, ?) = 1", dirRel+"/").Scan(&rows).Error; err != nil {
		t.Fatalf("对账查询活行失败: %v", err)
	}
	liveByPath := make(map[string]int64, len(rows))
	for _, r := range rows {
		if r.FilePath == "" {
			t.Fatalf("活行 %d file_path 为空", r.ID)
		}
		if _, dup := liveByPath[r.FilePath]; dup {
			t.Fatalf("file_path 活行重复（部分唯一索引应拒）: %s", r.FilePath)
		}
		liveByPath[r.FilePath] = r.ID
		abs := filepath.Join(fx.workDir, filepath.FromSlash(r.FilePath))
		if _, err := os.Stat(abs); err != nil {
			t.Fatalf("活行 %d 文件应落盘在位(%s): %v", r.ID, r.FilePath, err)
		}
	}
	// ② 磁盘文件 → 活行存在（无孤儿文件；store/work 目录缺席=零活行形态，直接通过）
	storeRoot := filepath.Join(fx.workDir, "store", "work")
	if _, serr := os.Stat(storeRoot); serr == nil {
		werr := filepath.WalkDir(storeRoot, func(p string, d os.DirEntry, werr error) error {
			if werr != nil {
				return werr
			}
			if d.IsDir() {
				return nil
			}
			rel, rerr := filepath.Rel(fx.workDir, p)
			if rerr != nil {
				return rerr
			}
			relSlash := filepath.ToSlash(rel)
			if _, ok := liveByPath[relSlash]; !ok {
				return fmt.Errorf("孤儿文件（无活行）: %s", relSlash)
			}
			return nil
		})
		if werr != nil {
			t.Fatalf("对账孤儿文件失败: %v", werr)
		}
	}
	// ③ 同挂载键至多一条活行指向关联
	type mount struct {
		ResourceID int64
		StoreType  string
		StoreSeq   int
		N          int64
	}
	mounts := []mount{}
	if err := fx.db.Raw(`SELECT rs.resource_id, rs.store_type, rs.store_seq, COUNT(*) AS n
		FROM resource_store rs JOIN persistent_store ps ON ps.id = rs.store_id AND ps.deleted_at = 0
		GROUP BY rs.resource_id, rs.store_type, rs.store_seq HAVING n > 1`).Scan(&mounts).Error; err != nil {
		t.Fatalf("对账挂载键查询失败: %v", err)
	}
	if len(mounts) != 0 {
		t.Fatalf("发现同挂载键多条活行关联（无双活挂载应成立）: %+v", mounts)
	}
	// ④ 入库登记表清空
	var journals int64
	if err := fx.db.Raw("SELECT COUNT(*) FROM store_ingest_journal").Scan(&journals).Error; err != nil {
		t.Fatalf("对账登记表查询失败: %v", err)
	}
	if journals != 0 {
		t.Fatalf("入库登记表应清空（提交窗口收口完毕），实际残留 %d 行", journals)
	}
}

// waitForCond 条件等待（超时即 Fatal）
func waitForCond(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("条件等待超时")
}

// ==== 场景柄（确认等待时点注入 / 可阻塞等待） ====

// windowConfirmHandle 确认等待时点注入窗（进入 WaitReplaceConfirm 时执行 onWait——
// 模拟「用户确认等待期间其他路径改动资源」）
type windowConfirmHandle struct {
	*confirmHandle
	onWait func()
}

func (h *windowConfirmHandle) WaitReplaceConfirm(conflicts []taskManager.ConflictInfo) (taskManager.ReplaceDecision, bool) {
	if h.onWait != nil {
		h.onWait()
	}
	return h.confirmHandle.WaitReplaceConfirm(conflicts)
}

// blockingConfirmHandle 可阻塞确认等待柄（取消传播实验：cancelWaitCh 关闭=控制面取消等待
// 返回 canceled；releaseCh 预留放行答复形态）
type blockingConfirmHandle struct {
	*confirmHandle
	releaseCh    chan struct{}
	cancelWaitCh chan struct{}
}

func (h *blockingConfirmHandle) WaitReplaceConfirm(conflicts []taskManager.ConflictInfo) (taskManager.ReplaceDecision, bool) {
	h.mu.Lock()
	h.confirmCalls++
	h.conflicts = append(h.conflicts, conflicts)
	h.mu.Unlock()
	select {
	case <-h.releaseCh:
		return h.decision, false
	case <-h.cancelWaitCh:
		return 0, true
	}
}

// ==== 两态驱动入口 ====

type replScenario func(t *testing.T, fx *replRoutingEnv, workId int64)

// TestReplaceRoutingPhase5Equivalence 阶段5 业务链B 两态定向验证入口：基线（每场景独立
// OpenTestDB）与 RouterOn（激活一次统一入口，六场景共享入口库、按场景域隔离）同判据执行。
// 场景 workId 依序 500..505（共享库内互不重叠）
func TestReplaceRoutingPhase5Equivalence(t *testing.T) {
	scenarios := []struct {
		name string
		run  replScenario
	}{
		{"确认窗口_受害者被删", scenarioConfirmWindowVictimRemoved},
		{"确认窗口_角色新行", scenarioConfirmWindowNewRowInRole},
		{"提交失败补偿", scenarioCommitFailureCompensation},
		{"并发替换_同步交错", scenarioConcurrentSameWorkSynced},
		{"并发替换_自然并发", scenarioConcurrentSameWorkNatural},
		{"并发取消传播", scenarioConcurrentCancelDuringConfirm},
	}
	t.Run("基线", func(t *testing.T) {
		for i, sc := range scenarios {
			sc := sc
			t.Run(sc.name, func(t *testing.T) {
				db := openReplBaselineDB(t)
				fx := newReplRoutingEnv(t, db)
				sc.run(t, fx, int64(500+i))
			})
		}
	})
	t.Run("RouterOn", func(t *testing.T) {
		db := openReplRouterOnDB(t)
		for i, sc := range scenarios {
			sc := sc
			t.Run(sc.name, func(t *testing.T) {
				fx := newReplRoutingEnv(t, db)
				sc.run(t, fx, int64(500+i))
			})
		}
	})
}

// ==== 场景1：确认等待期间受害者行被其他路径软删 ====

// scenarioConfirmWindowVictimRemoved 确认等待期间受害者行被其他路径软删（回收站/
// 用户删除链经真实 DeleteWithBackup——行软删、文件移 backup）：确认答复替换后提交窗口
// 重查 victim 集=空（无活行可删）→ 零回滚登记、零重复软删、落位建行照常——
// 「过期确认按提交窗口现状收口」语义两态等价
func scenarioConfirmWindowVictimRemoved(t *testing.T, fx *replRoutingEnv, workId int64) {
	siteWorkId := replSiteWorkId(workId)
	_, victimId, finalRel := seedReplVictimWork(t, fx, workId, siteWorkId, "old-image")

	h, cancel := newConfirmHandle()
	defer cancel()
	wh := &windowConfirmHandle{confirmHandle: h}
	wh.onWait = func() {
		// 确认等待期间：另一路径（作品软删链原语）软删受害者行（文件移 backup）
		if _, err := fx.ps.DeleteWithBackup(context.Background(), victimId); err != nil {
			t.Errorf("窗口期软删受害者失败: %v", err)
		}
	}
	sess := newReplSession(t, fx, 1, siteWorkId, replDupResult(duplicate.DuplicateHitConflict, workId, []string{entity.StoreTypeImage}), wh)
	sess.pluginExec = &fakePluginExec{
		startSpecs: []*sdkdto.StoreSpec{{
			Role: entity.StoreTypeImage, Generation: entity.GenerationDownloaded, Format: "png", Size: 3,
			ReadCloser: io.NopCloser(strings.NewReader("new")),
		}},
		startResp: stagingWorkResp(),
	}

	res := sess.runSectionCombo()

	if res != comboFinished || !replHandleFinished(wh) || replHandleFailed(wh) {
		t.Fatalf("确认后替换应成功收口: res=%v finished=%v failed=%v(%s)",
			res, replHandleFinished(wh), replHandleFailed(wh), replHandleFailMsg(wh))
	}
	// 提交窗口重查：受害者已在确认等待期被软删——零新软删（旧代不动）、零回滚登记
	if got := replRowAt(t, fx, finalRel); got.ID != victimId || got.DeletedAt == 0 {
		t.Fatalf("受害者行应保持窗口期软删态（提交窗口零重复软删），实际 %+v", got)
	}
	var victims int
	for _, rb := range wh.rollbacks {
		victims += len(rb.Victims)
	}
	if victims != 0 {
		t.Fatalf("提交窗口无活行可删应零回滚登记，实际 %d", victims)
	}
	// 落位建行照常：新行在位（新建非复用——受害者已死）、内容为新、文件在位
	newRow := replLiveRowAt(t, fx, finalRel)
	if newRow.ID == victimId {
		t.Fatal("新行应为新建行（复用语义仅在活行存在时成立，此处受害者已死）")
	}
	got, err := os.ReadFile(filepath.Join(fx.workDir, filepath.FromSlash(finalRel)))
	if err != nil || string(got) != "new" {
		t.Fatalf("最终路径应为新内容: err=%v got=%q", err, got)
	}
	assertReplReconciliation(t, fx, replDirRel(siteWorkId))
}

// ==== 场景2：确认等待期间所选角色出现新活行 ====

// scenarioConfirmWindowNewRowInRole 确认等待期间所选角色出现新活行（另一路径落新 store 行
// +挂载关联——merge 残留/复原置换形态）：提交窗口重查把新活行一并圈入 victim 软删
// （victim 集按提交窗口现状经挂载关联圈定、授权语义=所选角色集合整体替换）——
// 零残留活行、登记清单覆盖两行，两态等价。该「确认后新冲突并入本次替换」属基线既有语义
// （软删时点重查），非分流行为
func scenarioConfirmWindowNewRowInRole(t *testing.T, fx *replRoutingEnv, workId int64) {
	siteWorkId := replSiteWorkId(workId)
	resourceId, _, finalRel := seedReplVictimWork(t, fx, workId, siteWorkId, "old-image")
	mergeRel := replFinalRel(siteWorkId, "image_001.png")

	h, cancel := newConfirmHandle()
	defer cancel()
	wh := &windowConfirmHandle{confirmHandle: h}
	wh.onWait = func() {
		// 确认等待期间：另一路径在所选角色下落新活行（不同路径避开唯一索引 + 挂载关联——
		// 软删 victim 圈定走 resource_store 关联）
		ctx := context.Background()
		row := entity.NewPersistentStore()
		row.FilePath = sql.NullString{String: mergeRel, Valid: true}
		row.CompletedAt = 1
		if err := fx.psRepo.Create(ctx, row); err != nil {
			t.Errorf("窗口期铺新活行失败: %v", err)
			return
		}
		assoc := entity.NewResourceStore()
		assoc.ResourceID = resourceId
		assoc.StoreType = entity.StoreTypeImage
		assoc.StoreSeq = 1
		assoc.StoreID = row.GetID()
		if err := fx.assocRepo.Create(ctx, assoc); err != nil {
			t.Errorf("窗口期铺新挂载关联失败: %v", err)
			return
		}
		abs := filepath.Join(fx.workDir, filepath.FromSlash(mergeRel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			t.Errorf("建窗口期新行目录失败: %v", err)
			return
		}
		if err := os.WriteFile(abs, []byte("merge-row"), 0o644); err != nil {
			t.Errorf("预置窗口期新行文件失败: %v", err)
		}
	}
	sess := newReplSession(t, fx, 1, siteWorkId, replDupResult(duplicate.DuplicateHitConflict, workId, []string{entity.StoreTypeImage}), wh)
	sess.pluginExec = &fakePluginExec{
		startSpecs: []*sdkdto.StoreSpec{{
			Role: entity.StoreTypeImage, Generation: entity.GenerationDownloaded, Format: "png", Size: 3,
			ReadCloser: io.NopCloser(strings.NewReader("new")),
		}},
		startResp: stagingWorkResp(),
	}

	res := sess.runSectionCombo()

	if res != comboFinished || !replHandleFinished(wh) || replHandleFailed(wh) {
		t.Fatalf("确认后替换应成功收口: res=%v finished=%v failed=%v(%s)",
			res, replHandleFinished(wh), replHandleFailed(wh), replHandleFailMsg(wh))
	}
	// 提交窗口重查把窗口期新活行一并软删：两行 victim 全登记
	var victims []int64
	for _, rb := range wh.rollbacks {
		for _, v := range rb.Victims {
			victims = append(victims, v.StoreID)
		}
	}
	if len(victims) != 2 {
		t.Fatalf("提交窗口应圈定两行 victim（原受害者+窗口期新活行），实际 %v", victims)
	}
	// 终态：本场景目录域内唯一下载新行存活，窗口期新活行与原受害者皆死
	if got := liveRowCountInDir(t, fx, replDirRel(siteWorkId)); got != 1 {
		t.Fatalf("终态目录域内应恰一条活行（本次下载产物），实际 %d", got)
	}
	if row := replRowAt(t, fx, mergeRel); row.DeletedAt == 0 {
		t.Fatalf("窗口期新活行应被提交窗口软删并入 victim，实际 %+v", row)
	}
	if row := replLiveRowAt(t, fx, finalRel); row.DeletedAt != 0 {
		t.Fatalf("本次下载产物（最终路径）应为唯一活行，实际 %+v", row)
	}
	assertReplReconciliation(t, fx, replDirRel(siteWorkId))
}

// ==== 场景3：事务提交失败及其补偿 ====

// failingRealIngestor 前 n-1 次建行委派真实服务、第 n 次失败（事务失败注入；其余直委派）
type failingRealIngestor struct {
	delegate  StoreIngestor
	failOnNth int64
	n         int64
}

func (f *failingRealIngestor) PrepareIngest(ctx context.Context, items []persistentStore.IngestItem) ([]int64, error) {
	return f.delegate.PrepareIngest(ctx, items)
}

func (f *failingRealIngestor) PlaceIngest(ctx context.Context, intentIds []int64) error {
	return f.delegate.PlaceIngest(ctx, intentIds)
}

func (f *failingRealIngestor) CommitIngest(ctx context.Context, intentId int64, relPath string, fileName string, expectedSha, actualSha sql.NullString) (int64, error) {
	f.n++
	if f.n == f.failOnNth {
		return 0, errors.New("注入建行失败（提交事务失败）")
	}
	return f.delegate.CommitIngest(ctx, intentId, relPath, fileName, expectedSha, actualSha)
}

func (f *failingRealIngestor) AbortIngest(ctx context.Context, intentIds []int64) error {
	return f.delegate.AbortIngest(ctx, intentIds)
}

// scenarioCommitFailureCompensation 提交事务失败（建行段注入失败→事务回滚）：
// 已落位文件按声明撤回（可续传轨退回暂存保字节）、登记行收口、零新行零新挂载、受害者保留
// 软删态与回滚登记（复活归控制面 setFailed 单点）——无孤儿文件、无悬空资源记录，两态等价
func scenarioCommitFailureCompensation(t *testing.T, fx *replRoutingEnv, workId int64) {
	siteWorkId := replSiteWorkId(workId)
	resourceId, victimId, finalRel := seedReplVictimWork(t, fx, workId, siteWorkId, "old-image")

	h, cancel := newConfirmHandle()
	defer cancel()
	sess := newReplSession(t, fx, 1, siteWorkId, replDupResult(duplicate.DuplicateHitNoConflict, workId, nil), h)
	// 建行段第 1 次失败（事务内错误→回滚）；登记/落位/撤回调真实服务
	sess.deps.StoreIngestor = &failingRealIngestor{delegate: fx.ps, failOnNth: 1}
	sess.isReplace = true
	sess.workId = workId
	sess.streams = []*streamController{
		newReplReadyStream(t, fx, 1, entity.StoreTypeImage, entity.GenerationDownloaded, finalRel, []byte("new"), true),
	}

	if err := sess.commitStaged(); err == nil {
		t.Fatal("建行失败应上抛错误转失败收口")
	}
	if !h.failed {
		sess.comboFail("提交资源失败")
	}
	// 文件补偿：可续传轨退回暂存（内容保住）、最终路径无残留（受害者文件已移 backup，
	// 新文件已撤回）——无孤儿文件
	stagingFile := filepath.Join(stubStagingPaths{}.StagingPath(fx.workDir, 1), "image_000.png")
	got, err := os.ReadFile(stagingFile)
	if err != nil || string(got) != "new" {
		t.Fatalf("可续传轨应退回暂存且内容保住: err=%v got=%q", err, got)
	}
	if _, err := os.Stat(filepath.Join(fx.workDir, filepath.FromSlash(finalRel))); !os.IsNotExist(err) {
		t.Fatalf("最终路径不应残留已撤回文件: %v", err)
	}
	// 记录补偿：事务回滚零新行；受害者保持软删态（复活归控制面）
	if n := liveRowCountInDir(t, fx, replDirRel(siteWorkId)); n != 0 {
		t.Fatalf("事务失败应零活行，实际 %d", n)
	}
	if row := replRowAt(t, fx, finalRel); row.ID != victimId || row.DeletedAt == 0 {
		t.Fatalf("受害者应保持软删态待控制面复活，实际 %+v", row)
	}
	var mounts int64
	if err := fx.db.Raw("SELECT COUNT(*) FROM resource_store WHERE resource_id = ?", resourceId).Scan(&mounts).Error; err != nil {
		t.Fatalf("查挂载失败: %v", err)
	}
	if mounts != 1 { // 仅受害者原关联（保留形态，复活即挂载回位）
		t.Fatalf("事务失败应零新挂载（受害者原关联保留），实际 %d", mounts)
	}
	// 回滚登记到位（控制面 setFailed 单点据此复活）
	var victims int
	for _, rb := range h.rollbacks {
		victims += len(rb.Victims)
	}
	if victims != 1 {
		t.Fatalf("受害者应登记供控制面复活，实际 %v", h.rollbacks)
	}
	assertReplReconciliation(t, fx, replDirRel(siteWorkId))
}

// ==== 场景4：并发替换同一资源（同步点交错） ====

// scenarioConcurrentSameWorkSynced 同步点交错并发替换（两任务同作品同派生路径）：
// 串行化软删相位后强制交错 A落位→B落位→B事务提交→A事务提交——两请求提交窗口重叠的
// 静态疑点（方案自曝风险3）定向复现。断言：file_path 活行唯一（部分唯一索引）、
// 挂载无双活、登记表清空；并定点记录↔文件一致性——后提交事务复用同路径活行全字段覆写
// （A 元数据）而磁盘文件为先落位后覆写的 B 内容：actual_sha256 与磁盘内容不符
// （记录↔文件内容失配）。该竞态两态同现=基线既有缺陷（并发同作品替换缺少互斥），
// 非分流回归
func scenarioConcurrentSameWorkSynced(t *testing.T, fx *replRoutingEnv, workId int64) {
	siteWorkId := replSiteWorkId(workId)
	_, _, finalRel := seedReplVictimWork(t, fx, workId, siteWorkId, "old-image")

	contentA := []byte("content-A")
	contentB := []byte("content-B")

	aPlaced := make(chan struct{})
	bTxDone := make(chan struct{})
	aSoftDeleted := make(chan struct{})
	var once sync.Once

	// 会话 A：软删先行（信号放行 B 的软删），落位后等 B 事务提交完成再进事务
	//（复用 B 建的同路径活行）
	hA, cancelA := newConfirmHandle()
	defer cancelA()
	sessA := newReplSession(t, fx, 1, siteWorkId, replDupResult(duplicate.DuplicateHitNoConflict, workId, nil), hA)
	sessA.deps.StoreIngestor = &sequencedIngestor{delegate: fx.ps, afterPlace: func() { close(aPlaced) }}
	sessA.deps.Transactor = &sequencedTransactor{delegate: replTxAdapter{db: fx.db}, beforeTx: func() { <-bTxDone }}
	sessA.deps.ReplaceStoreOps = &sequencedReplaceOps{delegate: fx.replace, afterSoftDelete: func() { close(aSoftDeleted) }}
	sessA.isReplace = true
	sessA.workId = workId
	sessA.streams = []*streamController{
		newReplReadyStream(t, fx, 1, entity.StoreTypeImage, entity.GenerationDownloaded, finalRel, contentA, false),
	}

	// 会话 B：软删等 A 软删完成（零重复备份移动），落位等 A 落位完成后进行
	//（覆盖 A 的文件内容），事务先行
	hB, cancelB := newConfirmHandle()
	defer cancelB()
	sessB := newReplSession(t, fx, 2, siteWorkId, replDupResult(duplicate.DuplicateHitNoConflict, workId, nil), hB)
	sessB.deps.StoreIngestor = &sequencedIngestor{delegate: fx.ps, beforePlace: func() { <-aPlaced }}
	sessB.deps.Transactor = &sequencedTransactor{delegate: replTxAdapter{db: fx.db}, beforeTx: func() { once.Do(func() { close(bTxDone) }) }}
	sessB.deps.ReplaceStoreOps = &sequencedReplaceOps{delegate: fx.replace, beforeSoftDelete: func() { <-aSoftDeleted }}
	sessB.isReplace = true
	sessB.workId = workId
	sessB.streams = []*streamController{
		newReplReadyStream(t, fx, 2, entity.StoreTypeImage, entity.GenerationDownloaded, finalRel, contentB, false),
	}

	errA := make(chan error, 1)
	errB := make(chan error, 1)
	go func() { errA <- sessA.commitStaged() }()
	go func() { errB <- sessB.commitStaged() }()

	// 时序护栏：交错如未按预期推进（死锁/乱序），2s 内未收口即失败报时序未达成
	for i := 0; i < 2; i++ {
		select {
		case err := <-errA:
			if err != nil {
				t.Fatalf("会话 A 提交应成功（复用同路径活行）: %v", err)
			}
		case err := <-errB:
			if err != nil {
				t.Fatalf("会话 B 提交应成功: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("并发提交窗口交错未按时序收口（可能死锁）")
		}
	}

	// file_path 活行唯一：本场景目录域内恰一条活行（部分唯一索引下第二事务复用覆写，非二行）
	if got := liveRowCountInDir(t, fx, replDirRel(siteWorkId)); got != 1 {
		t.Fatalf("并发替换后应恰一条活行（同路径复用覆写），实际 %d", got)
	}
	row := replLiveRowAt(t, fx, finalRel)
	// 后提交者（A）复用活行全字段覆写：actual_sha256=A 实测哈希；磁盘文件=B 落位内容
	// → 记录↔文件内容失配（并发窗口竞态的定点证据，两态同现）
	if !row.ActualSha.Valid || row.ActualSha.String != sha256Hex(contentA) {
		t.Fatalf("后提交事务（A）应覆写行哈希为 A 实测值，实际 %+v", row.ActualSha)
	}
	onDisk, err := os.ReadFile(filepath.Join(fx.workDir, filepath.FromSlash(finalRel)))
	if err != nil {
		t.Fatalf("读最终文件失败: %v", err)
	}
	if string(onDisk) != string(contentB) {
		t.Fatalf("后落位者（B）内容应占据磁盘（B 落位晚于 A），实际 %q", onDisk)
	}
	if row.ActualSha.String == sha256Hex(onDisk) {
		t.Fatal("预期复现记录↔文件内容失配（行哈希=A、磁盘=B），实验未达成时序")
	}
	assertReplReconciliation(t, fx, replDirRel(siteWorkId))
}

// ==== 场景5：并发替换同一资源（自然并发） ====

// scenarioConcurrentSameWorkNatural 自然并发替换（无同步点，调度自然交错）：
// 两任务同作品同时越过提交窗口，全局不变量裁决——目录域内至多一条活行、无双活挂载、
// 登记表清空、两会话各自成功或受控失败（无悬挂半提交态）；-race 下并发安全。两态各跑
func scenarioConcurrentSameWorkNatural(t *testing.T, fx *replRoutingEnv, workId int64) {
	siteWorkId := replSiteWorkId(workId)
	_, _, finalRel := seedReplVictimWork(t, fx, workId, siteWorkId, "old-image")

	build := func(taskId int64, content string) (*execSession, *confirmHandle, context.CancelFunc) {
		h, cancel := newConfirmHandle()
		sess := newReplSession(t, fx, taskId, siteWorkId, replDupResult(duplicate.DuplicateHitNoConflict, workId, nil), h)
		sess.isReplace = true
		sess.workId = workId
		sess.streams = []*streamController{
			newReplReadyStream(t, fx, taskId, entity.StoreTypeImage, entity.GenerationDownloaded, finalRel, []byte(content), false),
		}
		return sess, h, cancel
	}
	sessA, hA, cancelA := build(1, "content-A")
	defer cancelA()
	sessB, hB, cancelB := build(2, "content-B")
	defer cancelB()

	type outcome struct {
		err     error
		failed  bool
		victims int
	}
	runOne := func(sess *execSession, h *confirmHandle) outcome {
		err := sess.commitStaged()
		o := outcome{err: err}
		if err != nil {
			sess.comboFail("提交资源失败")
		}
		o.failed = h.failed
		for _, rb := range h.rollbacks {
			o.victims += len(rb.Victims)
		}
		return o
	}
	chA := make(chan outcome, 1)
	chB := make(chan outcome, 1)
	go func() { chA <- runOne(sessA, hA) }()
	go func() { chB <- runOne(sessB, hB) }()

	collect := func(tag string) outcome {
		select {
		case o := <-chA:
			return o
		case o := <-chB:
			return o
		case <-time.After(10 * time.Second):
			t.Fatalf("%s 并发提交 10s 未收口（可能死锁）", tag)
		}
		return outcome{}
	}
	o1 := collect("第一路")
	o2 := collect("第二路")
	for tag, o := range map[string]outcome{"第一路": o1, "第二路": o2} {
		if o.err != nil && !o.failed {
			t.Fatalf("%s 失败应同步失败收口: err=%v failed=%v", tag, o.err, o.failed)
		}
	}
	// 全局不变量：本场景目录域内至多一条活行、无双活挂载、登记表清空（对账内置）
	if got := liveRowCountInDir(t, fx, replDirRel(siteWorkId)); got > 1 {
		t.Fatalf("并发替换后活行至多一条（部分唯一索引），实际 %d", got)
	}
	if got := liveRowCountInDir(t, fx, replDirRel(siteWorkId)); got == 1 {
		row := replLiveRowAt(t, fx, finalRel)
		if row.DeletedAt != 0 {
			t.Fatalf("幸存活行应存活: %+v", row)
		}
	}
	assertReplReconciliation(t, fx, replDirRel(siteWorkId))
}

// ==== 场景6：并发下取消传播 ====

// scenarioConcurrentCancelDuringConfirm 并发替换的取消传播：两请求同作品同入各自阶段，
// 一方阻塞于确认等待后被取消（控制面取消等待=canceled 返回）→ 中断交控制面、零 DB 副作用
// （零软删零建行零登记）；另一方答复命中无冲突直达提交窗口正常完成替换。两态等价
func scenarioConcurrentCancelDuringConfirm(t *testing.T, fx *replRoutingEnv, workId int64) {
	siteWorkId := replSiteWorkId(workId)
	_, victimId, finalRel := seedReplVictimWork(t, fx, workId, siteWorkId, "old-image")

	// 会话 A（被取消方）：确认等待阻塞，等 B 完成后被取消
	hA, cancelA := newConfirmHandle()
	defer cancelA()
	blockA := &blockingConfirmHandle{confirmHandle: hA, releaseCh: make(chan struct{}), cancelWaitCh: make(chan struct{})}
	sessA := newReplSession(t, fx, 1, siteWorkId, replDupResult(duplicate.DuplicateHitConflict, workId, []string{entity.StoreTypeImage}), blockA)
	sessA.pluginExec = &fakePluginExec{
		startSpecs: []*sdkdto.StoreSpec{{
			Role: entity.StoreTypeImage, Generation: entity.GenerationDownloaded, Format: "png", Size: 3,
			ReadCloser: io.NopCloser(strings.NewReader("AAA")),
		}},
		startResp: stagingWorkResp(),
	}
	doneA := make(chan comboResult, 1)
	go func() { doneA <- sessA.runSectionCombo() }()

	// 等 A 真正进入确认等待（confirmCalls>0），再启动 B
	waitForCond(t, 2*time.Second, func() bool {
		blockA.mu.Lock()
		defer blockA.mu.Unlock()
		return blockA.confirmCalls > 0
	})

	// 会话 B（完成方）：查重命中无冲突（无弹窗）直达提交窗口完成替换
	hB, cancelB := newConfirmHandle()
	defer cancelB()
	sessB := newReplSession(t, fx, 2, siteWorkId, replDupResult(duplicate.DuplicateHitNoConflict, workId, nil), hB)
	sessB.pluginExec = &fakePluginExec{
		startSpecs: []*sdkdto.StoreSpec{{
			Role: entity.StoreTypeImage, Generation: entity.GenerationDownloaded, Format: "png", Size: 3,
			ReadCloser: io.NopCloser(strings.NewReader("BBB")),
		}},
		startResp: stagingWorkResp(),
	}
	if res := sessB.runSectionCombo(); res != comboFinished || !replHandleFinished(hB) || replHandleFailed(hB) {
		t.Fatalf("完成方 B 应成功替换: res=%v finished=%v failed=%v(%s)",
			res, replHandleFinished(hB), replHandleFailed(hB), replHandleFailMsg(hB))
	}

	// B 完成后取消 A 的确认等待（控制面取消=canceled 语义）
	close(blockA.cancelWaitCh)
	select {
	case res := <-doneA:
		if res != comboInterrupted {
			t.Fatalf("确认等待取消应中断交控制面，实际 %v", res)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("被取消方 A 未退出确认等待")
	}
	if replHandleSkipped(blockA) || replHandleFinished(blockA) || replHandleFailed(blockA) {
		t.Fatal("取消返回不应有任何收口上报")
	}
	// A 零 DB 副作用：未进下载窗口（零软删零建行零登记）
	if len(blockA.rollbacks) != 0 {
		t.Fatalf("被取消方应零回滚登记，实际 %v", blockA.rollbacks)
	}
	// 终态全局对账：B 的替换在位（新活行，非受害者行复用）、无登记残留
	if got := liveRowCountInDir(t, fx, replDirRel(siteWorkId)); got != 1 {
		t.Fatalf("终态应恰一条活行（B 替换产物），实际 %d", got)
	}
	row := replLiveRowAt(t, fx, finalRel)
	if row.ID == victimId {
		t.Fatalf("B 替换后应为新活行（受害者已死不复用），实际 %+v", row)
	}
	assertReplReconciliation(t, fx, replDirRel(siteWorkId))
}
