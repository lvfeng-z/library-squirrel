package work

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/library-squirrel/backend/authorRole"
	"github.com/library-squirrel/backend/base/constant"
	entity2 "github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/localAuthor"
	"github.com/library-squirrel/backend/migration"
	"github.com/library-squirrel/backend/reWorkAuthor"
	"github.com/library-squirrel/backend/reWorkSetWorkSet"
	"github.com/library-squirrel/backend/reWorkTag"
	"github.com/library-squirrel/backend/reWorkWorkSet"
	"github.com/library-squirrel/backend/shareLock"
	"github.com/library-squirrel/backend/site"
	"github.com/library-squirrel/backend/siteAuthor"
	"github.com/library-squirrel/backend/siteTag"
	"github.com/library-squirrel/backend/tagNamespace"
	"github.com/library-squirrel/backend/workSet"
	sdkdto "github.com/lvfeng-z/library-squirrel-sdk/dto"

	"gorm.io/gorm"
)

// 本文件单测原站序聚合同步（LIBSQ_SORT_AGG 门控默认启用，方案阶段3：减少重复全序同步和写回）。
// 正确性不变量 ↔ 测试映射（stage3-sort-agg/design.md 第三节）：
//  1. 新入库成员正确入序            → TestSortAggInv1_NewMemberGetsSiteOrder
//  2. 并发更新不丢失（聚合同步）    → TestSortAggInv2_CoalesceConcurrentChanges
//  3. 旧结果不覆盖新结果（时序单调）→ TestSortAggInv3_LatestGenerationWins
//  4. 失败可重试、不产生重复关联    → TestSortAggInv4_FetchFailureRetriedThenApplied
//  5. 重启后排序能从库态重建        → TestSortAggInv5_RecoverFromDbStateAfterRestart
//  6. 同站匹配/跨站独立/软删语义 + 门控关回基线路径
//                                   → TestSortAggInv6_SiteFilterSoftDeleteAndCrossSite
//                                   → TestSaveWorkInfoGateOffKeepsBaselinePath
// 真实内存库走 migration.OpenTestDB（无 CGO 环境自动 skip，与 save_work_info_*_test.go 同形态）。

// withSortAgg 门控开关（包级变量进程启动读取一次；测试内直改并恢复，模拟两种启动环境）
func withSortAgg(t *testing.T, enabled bool) {
	t.Helper()
	prev := sortAggEnabled
	sortAggEnabled = enabled
	t.Cleanup(func() { sortAggEnabled = prev })
}

// TestSortAggEnvResolution 门控取值解析：默认启用（未设置/非关值，含阶段4 转正后的
// 默认启动形态），明确「关」值（0/false/off/no，大小写不敏感）显式关闭——与
// LIBSQ_POOL_RW 同一口径
func TestSortAggEnvResolution(t *testing.T) {
	cases := []struct {
		raw  string
		want bool
	}{
		{"", true}, // 未设置 → 默认启用
		{"1", true},
		{"true", true}, // 非关值一律启用
		{"on", true},
		{"0", false}, // 明确关值显式关闭
		{"false", false},
		{"OFF", false}, // 关值大小写不敏感
		{"No", false},
	}
	for _, c := range cases {
		t.Setenv(sortAggEnv, c.raw)
		if got := sortAggEnvEnabled(); got != c.want {
			t.Fatalf("LIBSQ_SORT_AGG=%q 门控应得 %v，实际 %v", c.raw, c.want, got)
		}
	}
}

// fakeFetchCall 记录一次插件全序拉取（plugin 寻址参数 + 站点/集键）
type fakeFetchCall struct {
	pluginPublicId    string
	pluginExtensionId string
	siteId            int64
	siteWorkSetId     string
}

// fakeWorkSetOrderFetcher 可编排的插件全序拉取替身：errSeq/alwaysErr 控失败注入，
// gens 按调用次序给不同代序（耗尽后恒用末代），entered/release 控「首轮阻塞」以验证
// 聚合窗口，inFetch/overlap 见证同集同步循环从不并发重叠
type fakeWorkSetOrderFetcher struct {
	mu        sync.Mutex
	calls     []fakeFetchCall
	errSeq    []error
	alwaysErr bool
	gens      [][]*sdkdto.WorkOrderEntry
	entered   chan struct{}
	release   chan struct{}
	inFetch   bool
	overlap   bool
}

func (f *fakeWorkSetOrderFetcher) QueryWorkSetOrder(_ context.Context, pluginPublicId, extensionId string, siteId int64, siteWorkSetId string) ([]*sdkdto.WorkOrderEntry, error) {
	f.mu.Lock()
	f.calls = append(f.calls, fakeFetchCall{pluginPublicId, extensionId, siteId, siteWorkSetId})
	idx := len(f.calls) - 1
	var err error
	switch {
	case f.alwaysErr:
		err = errors.New("fetch 注入失败")
	case idx < len(f.errSeq):
		err = f.errSeq[idx]
	}
	entries := f.gens[len(f.gens)-1]
	if idx < len(f.gens) {
		entries = f.gens[idx]
	}
	if f.inFetch {
		f.overlap = true
	}
	f.inFetch = true
	block := f.release != nil
	f.mu.Unlock()

	if block {
		if f.entered != nil {
			f.entered <- struct{}{}
		}
		<-f.release
		f.mu.Lock()
		f.release = nil // 首轮放行后不再阻塞（尾随重跑轮直接过）
		f.mu.Unlock()
	}

	f.mu.Lock()
	f.inFetch = false
	f.mu.Unlock()

	if err != nil {
		return nil, err
	}
	return entries, nil
}

func (f *fakeWorkSetOrderFetcher) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeWorkSetOrderFetcher) hasOverlap() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.overlap
}

func (f *fakeWorkSetOrderFetcher) lastCall() fakeFetchCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[len(f.calls)-1]
}

// entry 构造插件全序条目
func entry(siteWorkId string, order int64) *sdkdto.WorkOrderEntry {
	return &sdkdto.WorkOrderEntry{SiteWorkId: siteWorkId, SortOrder: order}
}

// sortAggTestEnv 聚合候选测试环境：全新内存库 + sortAggServiceOnDb 装配
// （拉取替身由各测试自建并经 SetWorkSetOrderFetcher 注入，便于按用例编排失败/分代/阻塞）
func sortAggTestEnv(t *testing.T) (*gorm.DB, *Service) {
	t.Helper()
	if testing.Short() {
		t.Skip("内存 SQLite 依赖 CGO")
	}
	db, err := migration.OpenTestDB()
	if err != nil {
		t.Skipf("环境无 CGO SQLite，跳过: %v", err)
	}
	return db, sortAggServiceOnDb(t, db)
}

// sortAggServiceOnDb 在指定测试库上装配 Service（与 newCrossSiteTestEnv 同构：work/siteAuthor/
// siteTag/reWork 系真实服务 + 真实 WorkSetWriter/ReWorkWorkSetWriter + 封面「未设置才写」）；
// 调用方经 SetWorkSetOrderFetcher 注入拉取替身。同库可多次装配（不变量5的「重启后新进程」）
func sortAggServiceOnDb(t *testing.T, db *gorm.DB) *Service {
	t.Helper()
	svc := NewService(
		NewRepository(db),
		&txTransactor{db: db},
		nil,                                     // LocalTagReader
		nil,                                     // LocalAuthorReader
		nil,                                     // SiteTagReader
		nil,                                     // SiteAuthorReader
		site.NewService(site.NewRepository(db)), // SiteReader（真实件）
		nil,                                     // ResourceReader
		reWorkTag.NewService(reWorkTag.NewRepository(db), &txTransactor{db: db}, tagNamespace.NewService(tagNamespace.NewRepository(db))), // ReWorkTagWriter（真实件）
		reWorkWorkSet.NewRepository(db), // ReWorkWorkSetWriter（真实件）
		nil,                             // ResourceDeleter
		siteAuthor.NewService(siteAuthor.NewRepository(db), nil, nil, nil, nil),                                                             // SiteAuthorWriter（真实件）
		siteTag.NewService(siteTag.NewRepository(db), nil, nil, nil, nil, nil),                                                              // SiteTagWriter（真实件）
		&crossSiteTestWorkSetWriter{WorkSetRepository: workSet.NewRepository(db)},                                                           // WorkSetWriter（真实件）
		reWorkAuthor.NewService(reWorkAuthor.NewRepository(db), &txTransactor{db: db}, authorRole.NewService(authorRole.NewRepository(db))), // ReWorkAuthorWriter（真实件）
		nil, // LocalTagBatchReader
		nil, // SiteTagBatchReader
		nil, // SiteBatchReader
		localAuthor.NewService(localAuthor.NewRepository(db), &txTransactor{db: db}, nil, nil, nil), // LocalAuthorBatchReader（真实件）
		nil, // SiteAuthorBatchReader
		nil, // ResourceBatchReader
		nil, // ResourceStoreBatchReader
		nil, // StoreBatchReader
		nil, // ReWorkTagBatchReader
		nil, // LocalTagFindOrCreator
		localAuthor.NewService(localAuthor.NewRepository(db), &txTransactor{db: db}, nil, nil, nil), // LocalAuthorFindOrCreator（真实件）
		nil,                              // StoreDeleter
		nil,                              // RunningTaskStopper
		nil,                              // ResourceStoreHardDeleter
		nil,                              // WorkSetRelationWriter
		nil,                              // CoverReferenceClearer
		shareLock.NewShareLockRegistry(), // WorkLockChecker（真实件）
		tagNamespace.NewService(tagNamespace.NewRepository(db)), // TagNamespaceInventoryWriter（真实件）
		authorRole.NewService(authorRole.NewRepository(db)),     // AuthorRoleInventoryWriter（真实件）
	)
	svc.SetWorkSetCoverWriter(workSet.NewService(
		workSet.NewRepository(db),
		reWorkWorkSet.NewRepository(db),
		reWorkSetWorkSet.NewRepository(db),
		&txTransactor{db: db},
		nil,
		nil,
	))
	return svc
}

// seedAggWorkSetRow 落作品集行；返回 DB ID（名带 Agg 前缀：repull_source_narrow_rebuild_test.go
// 已有同名 seedWorkSetRow，签名不同，避免本包重名）
func seedAggWorkSetRow(t *testing.T, db *gorm.DB, siteId int64, siteWorkSetId string) int64 {
	t.Helper()
	ws := entity2.NewWorkSet()
	ws.SiteID = sql.NullInt64{Int64: siteId, Valid: true}
	ws.SiteWorkSetID = sql.NullString{String: siteWorkSetId, Valid: true}
	if err := db.Create(ws).Error; err != nil {
		t.Fatalf("落作品集行失败 key=%s: %v", siteWorkSetId, err)
	}
	return ws.GetID()
}

// seedMemberRow 落成员关联行（site_sort_order 留空待同步）
func seedMemberRow(t *testing.T, db *gorm.DB, workId, workSetId int64) {
	t.Helper()
	rel := entity2.NewReWorkWorkSet()
	rel.WorkID = sql.NullInt64{Int64: workId, Valid: true}
	rel.WorkSetID = sql.NullInt64{Int64: workSetId, Valid: true}
	rel.Source = constant.PLUGIN
	if err := db.Create(rel).Error; err != nil {
		t.Fatalf("落成员关联行失败 work=%d set=%d: %v", workId, workSetId, err)
	}
}

// memberOrderRow 成员关联行的 site_sort_order 与 update_time 断言面
type memberOrderRow struct {
	SiteSortOrder sql.NullInt64
	UpdateTime    int64
}

func readMemberOrder(t *testing.T, db *gorm.DB, workId, workSetId int64) memberOrderRow {
	t.Helper()
	var row memberOrderRow
	err := db.Table("re_work_work_set").
		Select("site_sort_order AS site_sort_order, update_time AS update_time").
		Where("work_id = ? AND work_set_id = ?", workId, workSetId).
		Scan(&row).Error
	if err != nil {
		t.Fatalf("读成员排序现态失败 work=%d set=%d: %v", workId, workSetId, err)
	}
	return row
}

// assertMemberOrderEventually 轮询等待成员 site_sort_order 达到目标值（异步同步收口确定性）
func assertMemberOrderEventually(t *testing.T, db *gorm.DB, workId, workSetId int64, want int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		row := readMemberOrder(t, db, workId, workSetId)
		if row.SiteSortOrder.Valid && row.SiteSortOrder.Int64 == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("成员 site_sort_order 未达 %d（实际 valid=%v val=%d）work=%d set=%d",
				want, row.SiteSortOrder.Valid, row.SiteSortOrder.Int64, workId, workSetId)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// aggWorkTask 构造指向指定站点、携带插件身份的作品任务领域行（派发寻址来源）
func aggWorkTask(siteId int64, pluginPublicId, pluginExtensionId string) *entity2.WorkTask {
	wt := entity2.NewWorkTask(1)
	wt.SiteID = sql.NullInt64{Int64: siteId, Valid: true}
	wt.PluginPublicID = sql.NullString{String: pluginPublicId, Valid: true}
	wt.PluginExtensionID = sql.NullString{String: pluginExtensionId, Valid: true}
	return wt
}

// aggWorkResp 构造单作品 + 单作品集声明的入库响应（SiteWorkId 逐次唯一）
func aggWorkResp(siteWorkId, siteWorkSetId string) *sdkdto.WorkResponse {
	return &sdkdto.WorkResponse{
		Work: &sdkdto.WorkDTO{SiteWorkId: &siteWorkId, SiteWorkName: &siteWorkId},
		WorkSets: []*sdkdto.TaskWorkSetDTO{
			{SiteWorkSetId: siteWorkSetId, WorkSetName: "聚合测试集-" + siteWorkSetId},
		},
	}
}

// memberSetId 反查作品关联的作品集 DB ID（单关联场景）
func memberSetId(t *testing.T, db *gorm.DB, workId int64) int64 {
	t.Helper()
	var setId int64
	if err := db.Table("re_work_work_set").Select("work_set_id").Where("work_id = ?", workId).Scan(&setId).Error; err != nil || setId == 0 {
		t.Fatalf("反查成员作品集失败 work=%d: %v (setId=%d)", workId, err, setId)
	}
	return setId
}

// TestSortAggInv1_NewMemberGetsSiteOrder 不变量1：新入库成员正确入序——公开 SaveWorkInfo
// 全链（建行 → 提交 → 聚合派发 → diff 同步）后成员获得原站序关联，寻址参数正确、恰一轮同步
func TestSortAggInv1_NewMemberGetsSiteOrder(t *testing.T) {
	withSortAgg(t, true)
	db, svc := sortAggTestEnv(t)
	f := &fakeWorkSetOrderFetcher{gens: [][]*sdkdto.WorkOrderEntry{{entry("agg-w-1", 7)}}}
	svc.SetWorkSetOrderFetcher(f)
	pixiv := seedSite(t, db, "pixiv")

	workId, err := svc.SaveWorkInfo(context.Background(), entity2.NewTask(), aggWorkTask(pixiv.GetID(), "test-plugin", "ext"), aggWorkResp("agg-w-1", "agg-ws1"))
	if err != nil {
		t.Fatalf("SaveWorkInfo 失败: %v", err)
	}
	if !svc.sortAggWaitIdle(5 * time.Second) {
		t.Fatalf("聚合同步未静默（超时）")
	}

	assertMemberOrderEventually(t, db, workId, memberSetId(t, db, workId), 7)
	last := f.lastCall()
	if last.siteWorkSetId != "agg-ws1" || last.siteId != pixiv.GetID() || last.pluginPublicId != "test-plugin" || last.pluginExtensionId != "ext" {
		t.Fatalf("拉取寻址参数错误: %+v", last)
	}
	if n := f.callCount(); n != 1 {
		t.Fatalf("聚合拉取次数 = %d, want 1", n)
	}
}

// TestSortAggInv2_CoalesceConcurrentChanges 不变量2：并发更新不丢失——首循环拉取阻塞期间
// 到达的第二导入被聚合（不并跑），尾随重跑后同集两成员终态与逐次同步一致，且全程零并发重叠
func TestSortAggInv2_CoalesceConcurrentChanges(t *testing.T) {
	withSortAgg(t, true)
	db, svc := sortAggTestEnv(t)
	f := &fakeWorkSetOrderFetcher{
		gens:    [][]*sdkdto.WorkOrderEntry{{entry("agg-a", 0), entry("agg-b", 1)}},
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	svc.SetWorkSetOrderFetcher(f)
	pixiv := seedSite(t, db, "pixiv")

	workA, err := svc.SaveWorkInfo(context.Background(), entity2.NewTask(), aggWorkTask(pixiv.GetID(), "test-plugin", "ext"), aggWorkResp("agg-a", "agg-ws1"))
	if err != nil {
		t.Fatalf("导入 A 失败: %v", err)
	}
	<-f.entered // 首循环已阻塞在拉取中（在途窗口开启）

	// 在途窗口内导入 B：应被聚合（dirty 置位），不得并发并跑第二个拉取
	workB, err := svc.SaveWorkInfo(context.Background(), entity2.NewTask(), aggWorkTask(pixiv.GetID(), "test-plugin", "ext"), aggWorkResp("agg-b", "agg-ws1"))
	if err != nil {
		t.Fatalf("导入 B 失败: %v", err)
	}
	close(f.release) // 放行首循环

	if !svc.sortAggWaitIdle(5 * time.Second) {
		t.Fatalf("聚合同步未静默（超时）")
	}

	assertMemberOrderEventually(t, db, workA, memberSetId(t, db, workA), 0)
	assertMemberOrderEventually(t, db, workB, memberSetId(t, db, workB), 1)
	if n := f.callCount(); n != 2 {
		t.Fatalf("聚合拉取次数 = %d, want 2（B 的变更应折叠进尾随重跑而非并跑）", n)
	}
	if f.hasOverlap() {
		t.Fatalf("同集聚合循环出现并发重叠（违反串行化单调保证）")
	}
}

// TestSortAggInv3_LatestGenerationWins 不变量3：旧结果不覆盖新结果——站点序变更后，后续同步
// 以最新全序刷新既有成员（re-pull 覆盖写语义保留），终态全体=最新代
func TestSortAggInv3_LatestGenerationWins(t *testing.T) {
	withSortAgg(t, true)
	db, svc := sortAggTestEnv(t)
	f := &fakeWorkSetOrderFetcher{gens: [][]*sdkdto.WorkOrderEntry{
		{entry("agg-a", 0)},                    // 第一代：仅 A=0
		{entry("agg-a", 5), entry("agg-b", 1)}, // 第二代：A 重排为 5、新增 B=1
	}}
	svc.SetWorkSetOrderFetcher(f)
	pixiv := seedSite(t, db, "pixiv")

	workA, err := svc.SaveWorkInfo(context.Background(), entity2.NewTask(), aggWorkTask(pixiv.GetID(), "test-plugin", "ext"), aggWorkResp("agg-a", "agg-ws1"))
	if err != nil {
		t.Fatalf("导入 A 失败: %v", err)
	}
	if !svc.sortAggWaitIdle(5 * time.Second) {
		t.Fatalf("第一轮聚合同步未静默")
	}
	assertMemberOrderEventually(t, db, workA, memberSetId(t, db, workA), 0)

	// 站点序变更后导入 B：最新代全序刷新 A（旧值 0 不得覆盖新值 5）
	workB, err := svc.SaveWorkInfo(context.Background(), entity2.NewTask(), aggWorkTask(pixiv.GetID(), "test-plugin", "ext"), aggWorkResp("agg-b", "agg-ws1"))
	if err != nil {
		t.Fatalf("导入 B 失败: %v", err)
	}
	if !svc.sortAggWaitIdle(5 * time.Second) {
		t.Fatalf("第二轮聚合同步未静默")
	}
	assertMemberOrderEventually(t, db, workA, memberSetId(t, db, workA), 5)
	assertMemberOrderEventually(t, db, workB, memberSetId(t, db, workB), 1)
}

// TestSortAggInv4_FetchFailureRetriedThenApplied 不变量4：失败可重试——首次拉取报错不吞事件，
// 轮内重试后兑现；写回只 UPDATE 既有成员行，不产生重复关联
func TestSortAggInv4_FetchFailureRetriedThenApplied(t *testing.T) {
	withSortAgg(t, true)
	db, svc := sortAggTestEnv(t)
	f := &fakeWorkSetOrderFetcher{
		gens:   [][]*sdkdto.WorkOrderEntry{{entry("agg-f", 7)}},
		errSeq: []error{errors.New("首次拉取注入失败")},
	}
	svc.SetWorkSetOrderFetcher(f)
	pixiv := seedSite(t, db, "pixiv")

	workId, err := svc.SaveWorkInfo(context.Background(), entity2.NewTask(), aggWorkTask(pixiv.GetID(), "test-plugin", "ext"), aggWorkResp("agg-f", "agg-ws1"))
	if err != nil {
		t.Fatalf("SaveWorkInfo 失败: %v", err)
	}
	if !svc.sortAggWaitIdle(8 * time.Second) {
		t.Fatalf("聚合同步未静默（超时）")
	}

	assertMemberOrderEventually(t, db, workId, memberSetId(t, db, workId), 7)
	if n := f.callCount(); n < 2 {
		t.Fatalf("拉取次数 = %d, want ≥2（失败应重试而非吞事件）", n)
	}
	var links int64
	if err := db.Model(&entity2.ReWorkWorkSet{}).Where("work_id = ?", workId).Count(&links).Error; err != nil {
		t.Fatalf("统计关联失败: %v", err)
	}
	if links != 1 {
		t.Fatalf("作品集关联应恰 1 行（不产生重复关联），实际 %d", links)
	}
}

// TestSortAggInv5_RecoverFromDbStateAfterRestart 不变量5：重启后排序能恢复——svc1 全败弃单
// （对齐基线失败即弃），svc2（同库新 Service=重启后新进程）经库态恢复扫描（缺失序成员的集合
// 重新入队）补齐原站序；插件身份按站点从历史作品任务行解析
func TestSortAggInv5_RecoverFromDbStateAfterRestart(t *testing.T) {
	withSortAgg(t, true)
	db, svc1 := sortAggTestEnv(t)
	f1 := &fakeWorkSetOrderFetcher{
		gens:      [][]*sdkdto.WorkOrderEntry{{entry("agg-r", 7)}},
		alwaysErr: true,
	}
	svc1.SetWorkSetOrderFetcher(f1)
	pixiv := seedSite(t, db, "pixiv")

	workId, err := svc1.SaveWorkInfo(context.Background(), entity2.NewTask(), aggWorkTask(pixiv.GetID(), "test-plugin", "ext"), aggWorkResp("agg-r", "agg-ws1"))
	if err != nil {
		t.Fatalf("SaveWorkInfo 失败: %v", err)
	}
	if !svc1.sortAggWaitIdle(20 * time.Second) {
		t.Fatalf("svc1 聚合同步未静默（弃单流程超时）")
	}
	if row := readMemberOrder(t, db, workId, memberSetId(t, db, workId)); row.SiteSortOrder.Valid {
		t.Fatalf("svc1 恒败弃单后 site_sort_order 应仍为 NULL，实际 %d", row.SiteSortOrder.Int64)
	}
	if n := f1.callCount(); n < 4 {
		t.Fatalf("弃单前拉取次数 = %d, want ≥4（轮内重试 + 轮间重派）", n)
	}

	// 「重启」：同库新 Service，插件全序拉取恢复 + 历史作品任务行携带站点插件身份
	svc2 := sortAggServiceOnDb(t, db)
	f2 := &fakeWorkSetOrderFetcher{gens: [][]*sdkdto.WorkOrderEntry{{entry("agg-r", 7)}}}
	svc2.SetWorkSetOrderFetcher(f2)
	task := entity2.NewTask()
	if err := db.Create(task).Error; err != nil {
		t.Fatalf("落任务行失败: %v", err)
	}
	wtRow := entity2.NewWorkTask(task.GetID())
	wtRow.SiteID = sql.NullInt64{Int64: pixiv.GetID(), Valid: true}
	wtRow.PluginPublicID = sql.NullString{String: "test-plugin", Valid: true}
	wtRow.PluginExtensionID = sql.NullString{String: "ext", Valid: true}
	if err := db.Create(wtRow).Error; err != nil {
		t.Fatalf("落作品任务行失败: %v", err)
	}

	// 库态恢复扫描：缺失序成员的集合重建待办并兑现
	svc2.recoverPendingSiteOrders()
	if !svc2.sortAggWaitIdle(5 * time.Second) {
		t.Fatalf("svc2 恢复扫描同步未静默")
	}
	assertMemberOrderEventually(t, db, workId, memberSetId(t, db, workId), 7)
	if f2.callCount() == 0 {
		t.Fatalf("恢复扫描未触发插件拉取")
	}
}

// TestSortAggInv6_SiteFilterSoftDeleteAndCrossSite 不变量6：成员现态读与基线 ListBySiteAndSiteWorkIDs
// 语义逐条对齐——同站活跃成员入序、重复条目键后值胜出、跨站作品成员独立排除、软删作品成员排除
func TestSortAggInv6_SiteFilterSoftDeleteAndCrossSite(t *testing.T) {
	withSortAgg(t, true)
	db, svc := sortAggTestEnv(t)
	pixiv := seedSite(t, db, "pixiv")
	bili := seedSite(t, db, "bilibili")
	workRepo := NewRepository(db)

	w1 := insertWork(t, workRepo, pixiv.GetID(), "inv6-w1", false) // 本站活跃：应入序
	w3 := insertWork(t, workRepo, pixiv.GetID(), "inv6-w3", true)  // 本站软删：应排除
	w2 := insertWork(t, workRepo, bili.GetID(), "inv6-w2", false)  // 跨站作品：应排除
	w4 := insertWork(t, workRepo, pixiv.GetID(), "inv6-w4", false) // 本站活跃 + 重复条目键
	ws1 := seedAggWorkSetRow(t, db, pixiv.GetID(), "inv6-ws1")
	seedMemberRow(t, db, w1, ws1)
	seedMemberRow(t, db, w3, ws1)
	seedMemberRow(t, db, w2, ws1)
	seedMemberRow(t, db, w4, ws1)

	f := &fakeWorkSetOrderFetcher{gens: [][]*sdkdto.WorkOrderEntry{
		{entry("inv6-w1", 0), entry("inv6-w2", 1), entry("inv6-w3", 2), entry("inv6-w4", 1), entry("inv6-w4", 9)},
	}}
	svc.SetWorkSetOrderFetcher(f)

	// 直接派发（成员行为直种，绕过 SaveWorkInfo 的建行面）
	svc.enqueueSiteOrderSync(aggWorkTask(pixiv.GetID(), "test-plugin", "ext"),
		&sdkdto.WorkResponse{WorkSets: []*sdkdto.TaskWorkSetDTO{{SiteWorkSetId: "inv6-ws1", WorkSetName: "inv6集"}}})
	if !svc.sortAggWaitIdle(5 * time.Second) {
		t.Fatalf("聚合同步未静默")
	}

	if row := readMemberOrder(t, db, w1, ws1); !row.SiteSortOrder.Valid || row.SiteSortOrder.Int64 != 0 {
		t.Fatalf("本站活跃成员应入序 0，实际 valid=%v val=%d", row.SiteSortOrder.Valid, row.SiteSortOrder.Int64)
	}
	if row := readMemberOrder(t, db, w4, ws1); !row.SiteSortOrder.Valid || row.SiteSortOrder.Int64 != 9 {
		t.Fatalf("重复条目键应后值胜出 9，实际 valid=%v val=%d", row.SiteSortOrder.Valid, row.SiteSortOrder.Int64)
	}
	if row := readMemberOrder(t, db, w2, ws1); row.SiteSortOrder.Valid {
		t.Fatalf("跨站作品成员不应被写序（跨站同 ID 独立），实际 %d", row.SiteSortOrder.Int64)
	}
	if row := readMemberOrder(t, db, w3, ws1); row.SiteSortOrder.Valid {
		t.Fatalf("软删作品成员不应被写序（软删语义），实际 %d", row.SiteSortOrder.Int64)
	}
}

// TestSaveWorkInfoGateOffKeepsBaselinePath 门控显式关冒烟：LIBSQ_SORT_AGG=0（关值口径，
// 与 LIBSQ_POOL_RW 同一关值集合）关闭回退时，SaveWorkInfo 仍经 syncSiteSortOrders 基线
// 全序同步入序——行为与 5972d5cb 逐字节一致
func TestSaveWorkInfoGateOffKeepsBaselinePath(t *testing.T) {
	withSortAgg(t, false)
	db, svc := sortAggTestEnv(t)
	f := &fakeWorkSetOrderFetcher{gens: [][]*sdkdto.WorkOrderEntry{{entry("gate-off-w", 7)}}}
	svc.SetWorkSetOrderFetcher(f)
	pixiv := seedSite(t, db, "pixiv")

	workId, err := svc.SaveWorkInfo(context.Background(), entity2.NewTask(), aggWorkTask(pixiv.GetID(), "test-plugin", "ext"), aggWorkResp("gate-off-w", "gate-ws1"))
	if err != nil {
		t.Fatalf("SaveWorkInfo 失败: %v", err)
	}
	// 基线异步 goroutine：轮询等待入序
	assertMemberOrderEventually(t, db, workId, memberSetId(t, db, workId), 7)
	if n := f.callCount(); n != 1 {
		t.Fatalf("基线路径拉取次数 = %d, want 1", n)
	}
}
