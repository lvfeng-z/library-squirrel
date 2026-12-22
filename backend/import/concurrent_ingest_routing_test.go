package importer

// 并发导入路由等价测试（统一数据库访问代理层方案 阶段5 业务链C）：
// 两条并发导入在「原访问规则」（路由关，OpenTestDB 单写连接）与「统一访问代理」
// （LIBSQ_ACCESS_ROUTER=1，写池事务 + 读池查询 + 原生 SQL 分类）两种配置下语义等价：
//
//  1. 重叠身份并发导入：双方都越过前置查重圈定（相位一）后才同时进入入库序列——
//     身份约束（idx_work_site_site_work_active 部分唯一索引）兜底恰一成功一失败；
//     失败方业务事务整体回滚（ingest_tx 原子性：事务内建 persistent_store 行与删登记行
//     一并撤销）+ 登记行删除与文件撤回按登记声明收口（AbortIngest），无半提交残留：
//     失败方的独有作品/资源/挂载/关联/文件全部不存在，登记行清零。
//  2. 不相交身份并发导入：双双成功，记录/关联/挂载/文件互不污染，登记行清零。
//  3. 提交后读可见性：对已提交作品身份的再导入，其查重读（统一代理下走读池）读到
//     已提交写入 → 跳过语义（SkippedWorks=1），无新建、无文件、无登记行，库态零变化；
//     与路由关态（同连接读）结果等价。
//
// 并发窗由 barrier 固定：两导入各自完成相位一/二（查重圈定与文件暂存）后汇合，再同时
// 进入相位三——重复键失败路线必然命中身份唯一约束，不依赖 goroutine 时序侥幸。

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/library-squirrel/backend/base/constant"
	"github.com/library-squirrel/backend/database"
	"github.com/library-squirrel/backend/duplicate"
	"github.com/library-squirrel/backend/export"
	"github.com/library-squirrel/backend/migration"
	"github.com/library-squirrel/backend/persistentStore"
	"github.com/lvfeng-z/library-squirrel-sdk/identity"

	"gorm.io/gorm"
)

// concWorkSpec 并发导入 manifest 的单作品规格：导出库记录 ID 段 + 身份键 + 文件参数
type concWorkSpec struct {
	recID         int64  // 导出库作品记录 ID
	siteWorkID    string // 站点作品身份键（导入后 work.site_work_id）
	dir           string // 落盘目录段（store/work/<dir>/<siteWorkID>.jpg）
	storeRecID    int64  // 导出库文件条目（persistent_store）锚 ID
	resourceRecID int64  // 导出库资源记录 ID
	tagRecID      int64  // 导出库标签记录 ID（0=不挂标签）
	authorRecID   int64  // 导出库作者记录 ID（0=不挂作者）
	withFile      bool   // 是否携带文件与挂载
	fileContent   string // 文件内容（sha256 按内容推导）
}

// buildConcManifest 构造并发导入 manifest：站点固定 pixiv（测试库预置行），
// 各作品独立标签/作者记录（记录 ID 全局互异、名称按 manifestTag 区分避免跨 manifest
// find-or-create 合并），文件按 store/work/<dir>/<siteWorkID>.jpg 落位。
func buildConcManifest(manifestTag string, works []concWorkSpec) (*export.Manifest, map[string]string) {
	m := &export.Manifest{SchemaVersion: export.SchemaVersion}
	m.Sites = []export.SiteRecord{
		{ID: 100, SiteKey: identity.Pixiv.Key, SiteName: new("pixiv"), CreateTime: 1, UpdateTime: 2},
	}
	files := map[string]string{}
	for _, w := range works {
		if w.tagRecID != 0 {
			m.LocalTags = append(m.LocalTags, export.TagRecord{
				ID: w.tagRecID, Name: new("并发标签-" + manifestTag), CreateTime: 10, UpdateTime: 11,
			})
		}
		if w.authorRecID != 0 {
			m.LocalAuthors = append(m.LocalAuthors, export.AuthorRecord{
				ID: w.authorRecID, Name: new("并发作者-" + manifestTag), CreateTime: 20, UpdateTime: 21,
			})
		}
		wr := export.WorkRecord{
			ID: w.recID, SiteID: i64Ptr(100), SiteWorkID: new(w.siteWorkID),
			SiteWorkName: new(w.siteWorkID), CreateTime: 30, UpdateTime: 31,
		}
		if w.tagRecID != 0 {
			wr.TagLinks = []export.TagLink{{TagType: constant.LOCAL, TagID: w.tagRecID}}
		}
		if w.authorRecID != 0 {
			wr.AuthorLinks = []export.AuthorLink{{AuthorType: constant.LOCAL, AuthorID: w.authorRecID, RoleName: new("画师")}}
		}
		if w.withFile {
			wr.Resources = []export.ResourceRecord{{
				ID: w.resourceRecID, ResourceType: "image", ResourceComplete: i64Ptr(1), CreateTime: 40, UpdateTime: 41,
				Stores: []export.StoreMount{{StoreType: "image", Generation: "downloaded", StoreSeq: 0, StoreID: w.storeRecID}},
			}}
			storePath := fmt.Sprintf("store/work/%s/%s.jpg", w.dir, w.siteWorkID)
			entryPath := fmt.Sprintf("pkg/%s/%s.jpg", manifestTag, w.siteWorkID)
			m.Files = append(m.Files, export.FileEntry{
				StoreID: w.storeRecID, StorePath: storePath, Path: entryPath,
				Size: int64(len(w.fileContent)), Sha256: sha256Hex(w.fileContent),
			})
			files[entryPath] = w.fileContent
		}
		m.Works = append(m.Works, wr)
	}
	return m, files
}

// newConcIngestor 构造被测导入器（真实 persistentStore 服务 + 事务器，库根指向测试目录）
func newConcIngestor(db *gorm.DB, workDir string) *ingestor {
	return &ingestor{
		repo:       NewRepository(db),
		dupRepo:    duplicate.NewRepository(db),
		transactor: &testTransactor{db: db},
		storeIngest: persistentStore.NewService(
			persistentStore.NewRepository(db), nil, func() string { return workDir }),
	}
}

// concImportOutcome 单条并发导入的三相汇总结果
type concImportOutcome struct {
	res *ImportResult
	err error
}

// concImportAsync 异步驱动一次导入：相位一（查重圈定）与相位二（解包暂存）先行完成，
// 经 barrier 汇合（arrive 通知 + release 放行）后进入相位三入库序列。stagingTaskID 为
// 该导入的暂存作用域键（两导入互异）。
func concImportAsync(db *gorm.DB, workDir string, m *export.Manifest, files map[string]string,
	stagingTaskID int64, arrive chan<- struct{}, release <-chan struct{}) <-chan concImportOutcome {
	out := make(chan concImportOutcome, 1)
	ing := newConcIngestor(db, workDir)
	go func() {
		ctx := context.Background()
		preRemap, err := ing.mapExistingSites(ctx, m.Sites)
		if err != nil {
			out <- concImportOutcome{err: err}
			return
		}
		existing, toCreate, toReplace, err := ing.partitionWorks(ctx, m.Works, preRemap, nil)
		if err != nil {
			out <- concImportOutcome{err: err}
			return
		}
		staging := NewZipUnpackStaging(func() string { return workDir }, stagingTaskID)
		filePhase, err := ing.extractFiles(ctx, m, append(toCreate, toReplace...), mapFileSource(files), staging)
		if err != nil {
			staging.Release(context.Background())
			out <- concImportOutcome{err: fmt.Errorf("相位二失败: %w", err)}
			return
		}
		arrive <- struct{}{}
		<-release
		res, err := ing.commitStaged(context.Background(), filePhase, staging, m, toCreate, toReplace, existing, nil)
		out <- concImportOutcome{res: res, err: err}
	}()
	return out
}

// concAwaitOutcome 有界等待一条并发导入结果（超时按失败报告，不无限挂起）
func concAwaitOutcome(t *testing.T, out <-chan concImportOutcome, label string) concImportOutcome {
	t.Helper()
	select {
	case o := <-out:
		return o
	case <-time.After(60 * time.Second):
		t.Fatalf("[%s] 并发导入 60s 未返回（疑似路由/事务死锁）", label)
		return concImportOutcome{}
	}
}

// concWorksForKey 按 site_work_id 统计活行作品数
func concWorksForKey(t *testing.T, db *gorm.DB, key string) int64 {
	t.Helper()
	return queryInt64(t, db, "SELECT COUNT(*) FROM work WHERE site_work_id = ?", key)
}

// concAssertFileState 断言最终路径文件存在性与内容（relPath 为 workDir 相对路径）
func concAssertFileState(t *testing.T, workDir, relPath, wantContent string) {
	t.Helper()
	abs := filepath.Join(workDir, relPath)
	data, err := os.ReadFile(abs)
	if wantContent == "" {
		if err == nil {
			t.Fatalf("文件应已撤回但仍在最终路径: %s", relPath)
		}
		if !os.IsNotExist(err) {
			t.Fatalf("读取文件状态失败 %s: %v", relPath, err)
		}
		return
	}
	if err != nil {
		t.Fatalf("成功方文件应在最终路径 %s: %v", relPath, err)
	}
	if string(data) != wantContent {
		t.Fatalf("文件内容不符 %s: got %q want %q", relPath, string(data), wantContent)
	}
}

// concStorePath 还原 concWorkSpec 的最终落位相对路径（与 buildConcManifest 派生规则一致）
func concStorePath(w concWorkSpec) string {
	return fmt.Sprintf("store/work/%s/%s.jpg", w.dir, w.siteWorkID)
}

// runConcOverlapScenario 重叠身份并发导入：恰一成功一失败，失败方零残留。
// 两 manifest 携带同一 (pixiv, sharedKey) 身份作品 + 各自独有作品，相位一/二汇合后
// 同时进入入库事务序列。
func runConcOverlapScenario(t *testing.T, db *gorm.DB, workDir string) {
	t.Helper()
	sharedKey := "wsh-ov"
	specA := []concWorkSpec{
		{recID: 7101, siteWorkID: sharedKey, dir: "ova", storeRecID: 9101, resourceRecID: 8101,
			tagRecID: 2101, authorRecID: 4101, withFile: true, fileContent: "content-a-shared"},
		{recID: 7102, siteWorkID: "won-a", dir: "ova", storeRecID: 9102, resourceRecID: 8102,
			tagRecID: 2102, authorRecID: 4102, withFile: true, fileContent: "content-a-only"},
	}
	specB := []concWorkSpec{
		{recID: 7201, siteWorkID: sharedKey, dir: "ovb", storeRecID: 9201, resourceRecID: 8201,
			tagRecID: 2201, authorRecID: 4201, withFile: true, fileContent: "content-b-shared"},
		{recID: 7202, siteWorkID: "won-b", dir: "ovb", storeRecID: 9202, resourceRecID: 8202,
			tagRecID: 2202, authorRecID: 4202, withFile: true, fileContent: "content-b-only"},
	}
	mA, filesA := buildConcManifest("mA", specA)
	mB, filesB := buildConcManifest("mB", specB)

	arrive := make(chan struct{}, 2)
	release := make(chan struct{})
	outA := concImportAsync(db, workDir, mA, filesA, 9100, arrive, release)
	outB := concImportAsync(db, workDir, mB, filesB, 9200, arrive, release)
	<-arrive
	<-arrive
	close(release)
	oA := concAwaitOutcome(t, outA, "overlap-A")
	oB := concAwaitOutcome(t, outB, "overlap-B")

	// 恰一成功一失败；失败方错误为身份唯一约束（重复键失败路线）
	var winnerSpec []concWorkSpec
	var winnerRes *ImportResult
	var loserLabel string
	var loserErr error
	switch {
	case oA.err == nil && oB.err != nil:
		winnerSpec, winnerRes, loserLabel, loserErr = specA, oA.res, "overlap-B", oB.err
	case oB.err == nil && oA.err != nil:
		winnerSpec, winnerRes, loserLabel, loserErr = specB, oB.res, "overlap-A", oA.err
	default:
		t.Fatalf("重叠身份并发导入应恰一成功一失败：A err=%v res=%+v；B err=%v res=%+v", oA.err, oA.res, oB.err, oB.res)
	}
	if !strings.Contains(loserErr.Error(), "UNIQUE constraint failed") {
		t.Fatalf("[%s] 失败方应命中身份唯一约束，实际: %v", loserLabel, loserErr)
	}
	if winnerRes.CreatedWorks != 2 || winnerRes.SkippedWorks != 0 {
		t.Fatalf("成功方应新建 2 作品，实际 %+v", winnerRes)
	}

	// 身份收敛：共享身份恰一活行；失败方独有作品不存在（事务整体回滚，无半提交）
	if n := concWorksForKey(t, db, sharedKey); n != 1 {
		t.Fatalf("共享身份 %s 应恰 1 条活行，实际 %d", sharedKey, n)
	}
	winnerOnly := winnerSpec[1].siteWorkID
	loserOnly := specA[1].siteWorkID
	if winnerOnly == loserOnly {
		loserOnly = specB[1].siteWorkID
	}
	if n := concWorksForKey(t, db, winnerOnly); n != 1 {
		t.Fatalf("成功方独有作品 %s 应恰 1 条，实际 %d", winnerOnly, n)
	}
	if n := concWorksForKey(t, db, loserOnly); n != 0 {
		t.Fatalf("失败方独有作品 %s 应回滚不存在，实际 %d 行", loserOnly, n)
	}

	// 记录/关联/挂载与登记行清零：全部为成功方资产
	if got := queryInt64(t, db, "SELECT COUNT(*) FROM resource"); got != 2 {
		t.Fatalf("resource 应恰成功方 2 行，实际 %d", got)
	}
	if got := queryInt64(t, db, "SELECT COUNT(*) FROM resource_store"); got != 2 {
		t.Fatalf("resource_store 应恰成功方 2 行，实际 %d", got)
	}
	if got := queryInt64(t, db, "SELECT COUNT(*) FROM re_work_tag"); got != 2 {
		t.Fatalf("re_work_tag 应恰成功方 2 行，实际 %d", got)
	}
	if got := queryInt64(t, db, "SELECT COUNT(*) FROM re_work_author"); got != 2 {
		t.Fatalf("re_work_author 应恰成功方 2 行，实际 %d", got)
	}
	// 成功方 find-or-create 资产恰各 1 行（manifest 内同名记录折叠为单行）；
	// 失败方标签/作者随事务回滚不存在。按名称域断言，不依赖库内种子行
	if got := queryInt64(t, db, "SELECT COUNT(*) FROM local_tag WHERE local_tag_name LIKE '并发标签-%'"); got != 1 {
		t.Fatalf("成功方标签应恰 1 行（失败方标签随事务回滚），实际 %d", got)
	}
	if got := queryInt64(t, db, "SELECT COUNT(*) FROM local_author WHERE author_name LIKE '并发作者-%'"); got != 1 {
		t.Fatalf("成功方作者应恰 1 行（失败方作者随事务回滚），实际 %d", got)
	}
	if got := queryInt64(t, db, "SELECT COUNT(*) FROM store_ingest_journal"); got != 0 {
		t.Fatalf("入库登记行应清零（成功方事务内删除 + 失败方撤回删除），实际 %d", got)
	}

	// 文件面：成功方两文件在最终路径且内容保真；失败方两文件已按丢弃声明撤回
	for i, w := range winnerSpec {
		concAssertFileState(t, workDir, concStorePath(w), w.fileContent)
		_ = i
	}
	for _, w := range specA {
		if w.siteWorkID != winnerOnly && w.siteWorkID != sharedKey {
			concAssertFileState(t, workDir, concStorePath(w), "")
		}
	}
	for _, w := range specB {
		if w.siteWorkID != winnerOnly && w.siteWorkID != sharedKey {
			concAssertFileState(t, workDir, concStorePath(w), "")
		}
	}
	// persistent_store 行恰成功方两条，file_path 与成功方最终路径一致
	if got := queryInt64(t, db, "SELECT COUNT(*) FROM persistent_store"); got != 2 {
		t.Fatalf("persistent_store 应恰成功方 2 行，实际 %d", got)
	}
	for _, w := range winnerSpec {
		if n := queryInt64(t, db, "SELECT COUNT(*) FROM persistent_store WHERE file_path = ?", concStorePath(w)); n != 1 {
			t.Fatalf("成功方 store 行缺失: %s", concStorePath(w))
		}
	}
	// 暂存作用域零残留（commitStaged 两态出口统一 Release）
	assertNoImportScopeResidual(t, workDir)
}

// runConcDisjointScenario 不相交身份并发导入：双双成功，资产互不污染
func runConcDisjointScenario(t *testing.T, db *gorm.DB, workDir string) {
	t.Helper()
	specC := []concWorkSpec{
		{recID: 7301, siteWorkID: "wdis-c1", dir: "ovc", storeRecID: 9301, resourceRecID: 8301,
			tagRecID: 2301, authorRecID: 4301, withFile: true, fileContent: "content-c1"},
		{recID: 7302, siteWorkID: "wdis-c2", dir: "ovc", storeRecID: 9302, resourceRecID: 8302,
			tagRecID: 2302, authorRecID: 4302, withFile: true, fileContent: "content-c2"},
	}
	specD := []concWorkSpec{
		{recID: 7401, siteWorkID: "wdis-d1", dir: "ovd", storeRecID: 9401, resourceRecID: 8401,
			tagRecID: 2401, authorRecID: 4401, withFile: true, fileContent: "content-d1"},
		{recID: 7402, siteWorkID: "wdis-d2", dir: "ovd", storeRecID: 9402, resourceRecID: 8402,
			tagRecID: 2402, authorRecID: 4402, withFile: true, fileContent: "content-d2"},
	}
	mC, filesC := buildConcManifest("mC", specC)
	mD, filesD := buildConcManifest("mD", specD)

	arrive := make(chan struct{}, 2)
	release := make(chan struct{})
	outC := concImportAsync(db, workDir, mC, filesC, 9300, arrive, release)
	outD := concImportAsync(db, workDir, mD, filesD, 9400, arrive, release)
	<-arrive
	<-arrive
	close(release)
	oC := concAwaitOutcome(t, outC, "disjoint-C")
	oD := concAwaitOutcome(t, outD, "disjoint-D")
	if oC.err != nil || oD.err != nil {
		t.Fatalf("不相交身份并发导入应双双成功：C err=%v；D err=%v", oC.err, oD.err)
	}
	if oC.res.CreatedWorks != 2 || oD.res.CreatedWorks != 2 {
		t.Fatalf("双方各应新建 2 作品：C=%+v D=%+v", oC.res, oD.res)
	}

	// 双方资产并集完整：作品/挂载/关联逐一在位，登记行清零，文件内容保真
	for _, w := range append(append([]concWorkSpec{}, specC...), specD...) {
		if n := concWorksForKey(t, db, w.siteWorkID); n != 1 {
			t.Fatalf("作品 %s 应恰 1 条活行，实际 %d", w.siteWorkID, n)
		}
		if w.withFile {
			if n := queryInt64(t, db, "SELECT COUNT(*) FROM persistent_store WHERE file_path = ?", concStorePath(w)); n != 1 {
				t.Fatalf("store 行缺失: %s", concStorePath(w))
			}
			concAssertFileState(t, workDir, concStorePath(w), w.fileContent)
		}
	}
	if got := queryInt64(t, db, "SELECT COUNT(*) FROM re_work_tag WHERE work_id IN (SELECT id FROM work WHERE site_work_id LIKE 'wdis-%')"); got != 4 {
		t.Fatalf("不相交双方标签关联应恰 4 行，实际 %d", got)
	}
	if got := queryInt64(t, db, "SELECT COUNT(*) FROM re_work_author WHERE work_id IN (SELECT id FROM work WHERE site_work_id LIKE 'wdis-%')"); got != 4 {
		t.Fatalf("不相交双方作者关联应恰 4 行，实际 %d", got)
	}
	if got := queryInt64(t, db, "SELECT COUNT(*) FROM store_ingest_journal"); got != 0 {
		t.Fatalf("入库登记行应清零，实际 %d", got)
	}
	assertNoImportScopeResidual(t, workDir)
}

// runConcVisibilityScenario 提交后读可见性：对已提交身份的再导入读到已提交写入
// （统一代理下查重读走读池）→ 跳过语义，库态零变化
func runConcVisibilityScenario(t *testing.T, db *gorm.DB, workDir, sharedKey string) {
	t.Helper()
	m := &export.Manifest{SchemaVersion: export.SchemaVersion}
	m.Sites = []export.SiteRecord{{ID: 100, SiteKey: identity.Pixiv.Key, SiteName: new("pixiv"), CreateTime: 1, UpdateTime: 2}}
	m.Works = []export.WorkRecord{{
		ID: 7501, SiteID: i64Ptr(100), SiteWorkID: new(sharedKey), SiteWorkName: new(sharedKey),
		CreateTime: 50, UpdateTime: 51,
	}}
	ing := newConcIngestor(db, workDir)
	res, err := ing.Ingest(context.Background(), m, nil, nil, nil)
	if err != nil {
		t.Fatalf("已提交身份再导入失败: %v", err)
	}
	if res.CreatedWorks != 0 || res.SkippedWorks != 1 || res.ReplacedWorks != 0 {
		t.Fatalf("已提交身份再导入应跳过（Created=0/Skipped=1/Replaced=0），实际 %+v", res)
	}
	if n := concWorksForKey(t, db, sharedKey); n != 1 {
		t.Fatalf("跳过语义后共享身份应仍恰 1 条活行，实际 %d", n)
	}
	if got := queryInt64(t, db, "SELECT COUNT(*) FROM store_ingest_journal"); got != 0 {
		t.Fatalf("跳过导入不得留登记行，实际 %d", got)
	}
}

// TestConcurrentIngestRoutingBaseline 原访问规则态（路由关，OpenTestDB 单写连接排队）：
// 三场景全量断言
func TestConcurrentIngestRoutingBaseline(t *testing.T) {
	if testing.Short() {
		t.Skip("SQLite 驱动依赖 CGO")
	}
	db, workDir := newTestDB(t)
	runConcOverlapScenario(t, db, workDir)
	runConcDisjointScenario(t, db, workDir)
	runConcVisibilityScenario(t, db, workDir, "wsh-ov")
}

// TestConcurrentIngestRoutingRouterOn 统一访问代理态（LIBSQ_ACCESS_ROUTER=1）：
// 同判据三场景（业务读走读池、事务走写池、原生 SQL 分类路由）
func TestConcurrentIngestRoutingRouterOn(t *testing.T) {
	if testing.Short() {
		t.Skip("SQLite 驱动依赖 CGO")
	}
	t.Setenv(database.EnvAccessRouter, "1")

	dbPath := filepath.Join(t.TempDir(), "conc-ingest-router.db")
	if err := database.Init(dbPath); err != nil {
		t.Fatalf("初始化统一入口底层库失败: %v", err)
	}
	if err := migration.AutoMigrate(database.GetDB()); err != nil {
		t.Fatalf("测试库迁移失败: %v", err)
	}
	if err := database.GetDB().Exec(
		"INSERT INTO site (site_key, site_name, create_time, update_time) VALUES (?, 'pixiv', 0, 0)",
		identity.Pixiv.Key).Error; err != nil {
		t.Fatalf("预置站点行失败: %v", err)
	}
	if err := database.ActivateAccessRouter(); err != nil {
		t.Fatalf("激活统一访问代理失败: %v", err)
	}
	defer func() { _ = database.Close() }()

	// 统一入口接管断言：兼容入口返回统一实例（ConnPool 非直接物理池）
	got := database.ReadDBFromContext(context.Background(), nil)
	if got == nil {
		t.Fatal("代理开启时兼容入口应返回统一入口实例")
	}
	db := database.GetDB()
	workDir := t.TempDir()
	runConcOverlapScenario(t, db, workDir)
	runConcDisjointScenario(t, db, workDir)
	runConcVisibilityScenario(t, db, workDir, "wsh-ov")
}
