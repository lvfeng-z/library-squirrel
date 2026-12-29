package download

// 隔离集成测试装配（A1/04 锁内按键重查，用户裁决授权形态）：
// 经 WorkService.SetRunningTaskStopper 注入只记录站点/作品键与调用顺序、不发送取消的替身，
// 使受支持删除流程（work/service.go:335 先停后删编排）真实执行而预读旧 ID 的 T1 存活；
// 查重器为生产 duplicate.Service（真库）加透明观察包装——记录原样结果与调用次序，不伪造结果；
// 软删/重建均走受支持业务入口（SoftDeleteWork / SaveWorkInfo），不直接改数据库行。
// 三变体：同键重建 Y≠X / 仅删除 / 纯资源目标消失。证据 JSON 落 A1_ISOLATED_EVIDENCE_DIR。

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/library-squirrel/backend/authorRole"
	"github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/duplicate"
	"github.com/library-squirrel/backend/journal"
	"github.com/library-squirrel/backend/persistentStore"
	"github.com/library-squirrel/backend/reWorkAuthor"
	"github.com/library-squirrel/backend/reWorkTag"
	"github.com/library-squirrel/backend/reWorkWorkSet"
	"github.com/library-squirrel/backend/resource"
	"github.com/library-squirrel/backend/shareLock"
	"github.com/library-squirrel/backend/tagNamespace"
	"github.com/library-squirrel/backend/task"
	"github.com/library-squirrel/backend/taskManager"
	"github.com/library-squirrel/backend/work"

	sdkdto "github.com/lvfeng-z/library-squirrel-sdk/dto"
)

// ==== 记录替身与观察包装 ====

// stopperCall 停止替身单次调用记录
type stopperCall struct {
	Seq        int    `json:"seq"`
	SiteID     int64  `json:"siteId"`
	SiteWorkID string `json:"siteWorkId"`
}

// recordingTaskStopper 只记录站点/作品键与调用顺序、不发送任何取消的替身
type recordingTaskStopper struct {
	mu    sync.Mutex
	calls []stopperCall
}

func (s *recordingTaskStopper) StopRunningBySiteWork(ctx context.Context, siteID int64, siteWorkID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, stopperCall{Seq: len(s.calls) + 1, SiteID: siteID, SiteWorkID: siteWorkID})
	return nil // 只记录，不发送取消——预读旧 ID 的任务由此存活
}

func (s *recordingTaskStopper) snapshot() []stopperCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]stopperCall, len(s.calls))
	copy(out, s.calls)
	return out
}

// dupCallRecord 查重观察单次记录（原样结果+调用时点窗口在持数）
type dupCallRecord struct {
	At         time.Time `json:"at"`
	Seq        int       `json:"seq"`
	SiteKey    string    `json:"siteKey"`
	SiteWorkID string    `json:"siteWorkId"`
	Roles      []string  `json:"roles"`
	Class      int       `json:"class"`
	WorkID     int64     `json:"workId"`
	Err        string    `json:"err,omitempty"`
	WindowLive int       `json:"windowLive"`
}

// observingDupChecker 透明观察包装：委派生产查重器并原样记录（不改动判定）
type observingDupChecker struct {
	delegate duplicate.DuplicateChecker
	locks    *windowCountingLocks
	mu       sync.Mutex
	calls    []dupCallRecord
}

func (o *observingDupChecker) Check(ctx context.Context, items []duplicate.DuplicateCheckItem) ([]duplicate.DuplicateCheckResult, error) {
	results, err := o.delegate.Check(ctx, items)
	o.mu.Lock()
	for _, it := range items {
		rec := dupCallRecord{At: time.Now(), Seq: len(o.calls) + 1, SiteKey: it.SiteKey, SiteWorkID: it.SiteWorkID, Roles: it.Roles, WindowLive: -1}
		if o.locks != nil {
			rec.WindowLive = o.locks.liveWindows()
		}
		if err != nil {
			rec.Err = err.Error()
		} else if len(results) == 1 {
			rec.Class = int(results[0].Class)
			rec.WorkID = results[0].WorkID
		}
		o.calls = append(o.calls, rec)
	}
	o.mu.Unlock()
	return results, err
}

func (o *observingDupChecker) snapshot() []dupCallRecord {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make([]dupCallRecord, len(o.calls))
	copy(out, o.calls)
	return out
}

// isolatedRsBatchReader resource_store 批读窄适配（真实仓库委派，补齐 work 批读接口方法名）
type isolatedRsBatchReader struct {
	repo *resource.ResourceStoreRepository
}

func (r isolatedRsBatchReader) ListStoresByResourceIds(ctx context.Context, resourceIds []int64) (map[int64][]*entity.ResourceStore, error) {
	rows, err := r.repo.ListByResourceIds(ctx, resourceIds)
	if err != nil {
		return nil, err
	}
	out := make(map[int64][]*entity.ResourceStore, len(resourceIds))
	for _, row := range rows {
		out[row.ResourceID] = append(out[row.ResourceID], row)
	}
	return out, nil
}

// isolatedStoreBatchReader persistent_store 批读窄适配（真实仓库委派，补齐 work 批读接口方法名）
type isolatedStoreBatchReader struct {
	repo *persistentStore.PersistentStoreRepository
}

func (r isolatedStoreBatchReader) GetByIds(ctx context.Context, ids []int64) ([]*entity.PersistentStore, error) {
	return r.repo.ListByIds(ctx, ids)
}

// sequencedConfirmHandle 授权记录与 P 时点动作的先后编排：先经基础柄记录授权（memo 并集
// 与冲突史——WaitReplaceConfirm 内），授权落定后执行 afterAnswer（确认等待已让出锁与执行
// 槽=锁外 P 时点）
type sequencedConfirmHandle struct {
	*confirmHandle
	afterAnswer func(conflicts []taskManager.ConflictInfo)
}

func (h *sequencedConfirmHandle) WaitReplaceConfirm(conflicts []taskManager.ConflictInfo) (taskManager.ReplaceDecision, bool) {
	decision, canceled := h.confirmHandle.WaitReplaceConfirm(conflicts) // 授权记录（memo/冲突史）
	if h.afterAnswer != nil {
		h.afterAnswer(conflicts) // P 时点：授权已记录、锁已释放
	}
	return decision, canceled
}

// ==== 隔离装配 ====

// isolatedEnv 真库+真服务装配（复用 routing 环境与窗口计数锁）
type isolatedEnv struct {
	fx      *replRoutingEnv
	locks   *windowCountingLocks
	workSvc *work.Service
	stopper *recordingTaskStopper
	obs     *observingDupChecker
	wtRepo  *WorkTaskRepository
}

func newIsolatedEnv(t *testing.T) *isolatedEnv {
	t.Helper()
	db := openReplBaselineDB(t)
	fx := newReplRoutingEnv(t, db)
	// 站点夹具行（work.site_id 外键依赖；测试夹具，与 routing 测试 raw 夹具同层，非被测流程）
	siteRow := entity.NewSite()
	siteRow.ID = 1
	siteRow.SiteKey = "test-site"
	siteRow.SiteName = sql.NullString{String: "测试站点", Valid: true}
	if err := db.Create(siteRow).Error; err != nil {
		t.Fatalf("铺站点夹具行失败: %v", err)
	}
	wtRepo := NewWorkTaskRepository(db)
	// 会话任务夹具（newFakeHandle 的 task ID 恒为 1，multi_stream_test.go:157；
	// resource.task_id 外键父行=work_task）：装配期一次性播种，非被测流程
	if err := db.Exec("INSERT INTO task (id, create_time, update_time) VALUES (1, 0, 0)").Error; err != nil {
		t.Fatalf("铺任务夹具行失败: %v", err)
	}
	if err := db.Exec("INSERT INTO work_task (id, create_time, update_time, site_id, plugin_public_id) VALUES (1, 0, 0, 1, 'isolated-fixture')").Error; err != nil {
		t.Fatalf("铺作品任务夹具行失败: %v", err)
	}

	stopper := &recordingTaskStopper{}
	locks := newWindowCountingLocks()
	nsSvc := tagNamespace.NewService(tagNamespace.NewRepository(db))
	roleSvc := authorRole.NewService(authorRole.NewRepository(db))
	reWorkWorkSetRepo := reWorkWorkSet.NewRepository(db)
	realChecker := duplicate.NewService(duplicate.NewRepository(db), fx.resSvc)
	obs := &observingDupChecker{delegate: realChecker, locks: locks}
	workSvc := work.NewService(
		work.NewRepository(db),         // Repository（真库）
		replTxAdapter{db: db},          // Transactor（真实事务适配）
		nil,                            // LocalTagReader
		nil,                            // LocalAuthorReader
		nil,                            // SiteTagReader
		nil,                            // SiteAuthorReader
		nil,                            // SiteReader
		fx.resSvc,                      // ResourceReader（真实件）
		reWorkTag.NewRepository(db),    // ReWorkTagWriter（真实件：SaveWorkInfo 窄域重建）
		reWorkWorkSetRepo,              // ReWorkWorkSetWriter（真实件：SaveWorkInfo 无条件窄域清理）
		fx.resSvc,                      // ResourceDeleter（真实件：软删链活行读取）
		nil,                            // SiteAuthorWriter
		nil,                            // SiteTagWriter
		nil,                            // WorkSetWriter
		reWorkAuthor.NewRepository(db), // ReWorkAuthorWriter（真实件：SaveWorkInfo 窄域重建）
		nil,                            // LocalTagBatchReader
		nil,                            // SiteTagBatchReader
		nil,                            // SiteBatchReader
		nil,                            // LocalAuthorBatchReader
		nil,                            // SiteAuthorBatchReader
		nil,                            // ResourceBatchReader
		isolatedRsBatchReader{repo: fx.assocRepo}, // ResourceStoreBatchReader（真实件窄适配）
		isolatedStoreBatchReader{repo: fx.psRepo}, // StoreBatchReader（真实件）
		nil,                              // ReWorkTagBatchReader
		nil,                              // LocalTagFindOrCreator
		nil,                              // LocalAuthorFindOrCreator
		fx.ps,                            // StoreDeleter（真实件：文件移 backup）
		nil,                              // RunningTaskStopper（经 setter 注入记录替身）
		nil,                              // ResourceStoreHardDeleter
		nil,                              // WorkSetRelationWriter
		nil,                              // CoverReferenceClearer
		shareLock.NewShareLockRegistry(), // WorkLockChecker（真实件）
		nsSvc,                            // TagNamespaceInventoryWriter（真实件：ns 清单登记）
		roleSvc,                          // AuthorRoleInventoryWriter（真实件：role 清单登记）
	)
	workSvc.SetRunningTaskStopper(stopper)
	return &isolatedEnv{fx: fx, locks: locks, workSvc: workSvc, stopper: stopper, obs: obs, wtRepo: wtRepo}
}

// seedTaskWithWorkTask 被测会话的前置夹具：task 行（真仓库 CreateTask）+ work_task 领域行
// （真仓库 CreateForTask，1:1）——resource.task_id 外键父行；测试夹具，非被测流程
func (e *isolatedEnv) seedTaskWithWorkTask(t *testing.T, taskId int64, siteWorkId string) {
	t.Helper()
	ctx := context.Background()
	taskRepo := task.NewRepository(e.fx.db, e.wtRepo, e.wtRepo)
	taskRow := entity.NewTask()
	taskRow.ID = taskId
	if err := taskRepo.CreateTask(ctx, taskRow); err != nil {
		t.Fatalf("铺 task 夹具行失败: %v", err)
	}
	wt := makeReplWorkTask(taskId, siteWorkId)
	if err := e.wtRepo.CreateForTask(ctx, taskId, wt); err != nil {
		t.Fatalf("铺 work_task 夹具行失败: %v", err)
	}
}

// isolatedSession T1 会话（真查重观察包装 + 生产 WorkInfoTx 适配器 + 窗口计数锁）
func (e *isolatedEnv) newSession(t *testing.T, taskId int64, siteWorkId string, handle taskManager.StrategyHandle, workInfo bool, roles []string) *execSession {
	t.Helper()
	wt := makeReplWorkTask(taskId, siteWorkId)
	deps := &Deps{
		WorkDirProvider:     stubWorkDirProvider{dir: e.fx.workDir},
		SiteKeyResolver:     &fakeSiteKeyResolver{keys: map[int64]string{1: "test-site"}},
		DuplicateChecker:    e.obs,
		WorkInfoSaver:       &stubWorkInfoSaver{savedWorkId: 500},
		ResourceReader:      e.fx.resSvc,
		ReplaceStoreOps:     e.fx.replace,
		ResourceSaver:       replResourceSaverAdapter{svc: e.fx.resSvc},
		ResourceUpdater:     replResourceSaverAdapter{svc: e.fx.resSvc},
		StoreIngestor:       e.fx.ps,
		ResourceStoreWriter: e.fx.assocRepo,
		ResourceRecomputer:  e.fx.resSvc,
		Transactor:          replTxAdapter{db: e.fx.db},
		StagingPaths:        stubStagingPaths{},
		CommitLocks:         e.locks,
		DownloadCommits:     &fakeCommitRecorder{},
		WorkInfoTx:          journal.NewSaveWorkInfoTxCommitter(e.workSvc),
	}
	sess := newExecSession(deps, handle, wt)
	sess.mode = runMode{workInfo: workInfo, storeScope: storeScope{kind: scopeAll, roles: roles}}
	return sess
}

// rebuildWork 受支持的重建业务入口（下载提交同款 SaveWorkInfo）
func (e *isolatedEnv) rebuildWork(t *testing.T, taskId int64, siteWorkId, title string) int64 {
	t.Helper()
	task := entity.NewTask()
	wt := makeReplWorkTask(taskId, siteWorkId)
	resp := &sdkdto.WorkResponse{Work: &sdkdto.WorkDTO{SiteWorkId: new(siteWorkId), SiteWorkName: new(title)}}
	yid, err := e.workSvc.SaveWorkInfo(context.Background(), task, wt, resp)
	if err != nil {
		t.Fatalf("受支持重建入口失败: %v", err)
	}
	return yid
}

// isolatedPluginExec 图像流插件执行桩（内容区分轮次）
func isolatedPluginExec(content string) *fakePluginExec {
	return &fakePluginExec{
		startSpecs: []*sdkdto.StoreSpec{{
			Role:       entity.StoreTypeImage,
			Generation: entity.GenerationDownloaded,
			Format:     "png",
			Size:       int64(len(content)),
			ReadCloser: io.NopCloser(strings.NewReader(content)),
		}},
		startResp: stagingWorkResp(),
	}
}

// establishBaselineX 受支持入口建立旧作品 X（SaveWorkInfo 立键 + 全量提交落 store/文件）
func establishBaselineX(t *testing.T, e *isolatedEnv, taskId int64, key string) int64 {
	t.Helper()
	xid := e.rebuildWork(t, taskId, key, "初代作品X")
	_ = xid
	rec := &fakeCommitRecorder{}
	h0, cancel0 := newConfirmHandle()
	defer cancel0()
	e.seedTaskWithWorkTask(t, taskId, key)
	t0 := e.newSession(t, taskId, key, h0, true, nil)
	t0.deps.DownloadCommits = rec
	t0.pluginExec = isolatedPluginExec("x-content")
	if res := t0.runSectionCombo(); res != comboFinished {
		t.Fatalf("X 建立提交应成功: res=%v", res)
	}
	if !replHandleFinished(h0) || replHandleFailed(h0) {
		t.Fatalf("X 建立应真实收口成功: finished=%v failed=%v(%s)", replHandleFinished(h0), replHandleFailed(h0), replHandleFailMsg(h0))
	}
	var xrow struct {
		ID        int64
		DeletedAt int64
	}
	if err := e.fx.db.Raw("SELECT id, deleted_at FROM work WHERE site_work_id = ? AND deleted_at = 0 ORDER BY id LIMIT 1", key).Scan(&xrow).Error; err != nil {
		t.Fatalf("X 行查询失败: %v", err)
	}
	if xrow.ID == 0 || xrow.DeletedAt != 0 {
		t.Fatalf("X 行应在位: %+v", xrow)
	}
	return xrow.ID
}

// isolatedBizSnapshot 正式业务结果快照（活作品/软删标记/资源/挂载/文件）
type isolatedBizSnapshot struct {
	liveWorks   []*entity.Work
	xDeleted    int64
	t1Resources []*entity.Resource
	t1FileRel   string
	liveStores  int
}

func isolatedBizRows(t *testing.T, fx *replRoutingEnv, key string) isolatedBizSnapshot {
	t.Helper()
	out := isolatedBizSnapshot{}
	if err := fx.db.Raw("SELECT * FROM work WHERE deleted_at = 0 ORDER BY id").Scan(&out.liveWorks).Error; err != nil {
		t.Fatalf("活作品查询失败: %v", err)
	}
	var xrow struct {
		DeletedAt int64
	}
	if err := fx.db.Raw("SELECT deleted_at FROM work WHERE site_work_id = ? ORDER BY id LIMIT 1", key).Scan(&xrow).Error; err != nil {
		t.Fatalf("X 行查询失败: %v", err)
	}
	out.xDeleted = xrow.DeletedAt
	if err := fx.db.Raw("SELECT * FROM resource WHERE work_id = (SELECT id FROM work WHERE deleted_at=0 AND site_work_id=? ORDER BY id DESC LIMIT 1) ORDER BY id", key).Scan(&out.t1Resources).Error; err != nil {
		t.Fatalf("T1 资源查询失败: %v", err)
	}
	var rel struct{ FilePath sql.NullString }
	if err := fx.db.Raw("SELECT file_path FROM persistent_store WHERE deleted_at=0 AND file_path LIKE ? ORDER BY id DESC LIMIT 1", "%"+key+"%").Scan(&rel).Error; err != nil {
		t.Fatalf("产物路径查询失败: %v", err)
	}
	out.t1FileRel = rel.FilePath.String
	var stores int64
	if err := fx.db.Raw("SELECT COUNT(*) FROM persistent_store WHERE deleted_at = 0 AND file_path LIKE ?", "%"+key+"%").Scan(&stores).Error; err != nil {
		t.Fatalf("活 store 计数失败: %v", err)
	}
	out.liveStores = int(stores)
	return out
}

func writeIsolatedEvidence(t *testing.T, name string, payload map[string]any) {
	t.Helper()
	dir := os.Getenv("A1_ISOLATED_EVIDENCE_DIR")
	if dir == "" {
		return
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("建证据目录失败: %v", err)
	}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		t.Fatalf("证据序列化失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
		t.Fatalf("证据写入失败: %v", err)
	}
}

// isolatedPluginExecFor 内容桩（保持单一入口）
var _ = isolatedPluginExec

// ==== 变体一：同键重建 Y≠X ====

// TestIsolatedRequery_RebuildNewID T1 预读 X（重验#1 按键命中冲突=读到 X）并记录替换授权与
// 执行标识后停在锁外 P（确认等待=锁外时点，授权已先记录）；真实软删 X（停止器被调用且 T1
// 未取消）、受支持重建入口建立同键 Y≠X；T1 后续窗口按键重查实际读到 Y（非 X），替换落位 Y
// ——旧 ID 零回写、无重复作品、产物落盘哈希可核对
func TestIsolatedRequery_RebuildNewID(t *testing.T) {
	e := newIsolatedEnv(t)
	const key = "sw9001"
	xId := establishBaselineX(t, e, 9000, key)

	h, cancel := newConfirmHandle()
	defer cancel()
	var execID string
	var t1CtxErrAfterDelete error
	observedPreRead := false
	sh := &sequencedConfirmHandle{confirmHandle: h}
	t1 := e.newSession(t, 9001, key, sh, true, nil)
	t1.deps.DownloadCommits = &fakeCommitRecorder{}
	sh.afterAnswer = func(conflicts []taskManager.ConflictInfo) {
		execID = t1.handle.ExecutionID()
		observedPreRead = len(e.obs.snapshot()) >= 1
		t1CtxErrAfterDelete = t1.runCtx().Err()
		if err := e.workSvc.SoftDeleteWork(context.Background(), xId); err != nil {
			t.Errorf("受支持软删 X 失败: %v", err)
		}
		R := map[string]int64{}
		_ = R
		R["yId"] = e.rebuildWork(t, 9002, key, "重建作品Y")
		t1.deps.WorkInfoSaver = &stubWorkInfoSaver{savedWorkId: R["yId"]}
	}
	t1.pluginExec = isolatedPluginExec("t1-content")
	res := t1.runSectionCombo()

	if !replHandleFailed(h) {
		t.Fatalf("授权目标被重建置换后 T1 应被拒绝覆盖守卫收口: res=%v finished=%v failed=%v(%s)", res, replHandleFinished(h), replHandleFailed(h), replHandleFailMsg(h))
	}
	if !strings.Contains(replHandleFailMsg(h), "拒绝覆盖") {
		t.Fatalf("收口原文应为按键解析与授权目标不一致的拒绝覆盖: %s", replHandleFailMsg(h))
	}
	if !observedPreRead || t1CtxErrAfterDelete != nil {
		t.Fatalf("预读与未取消前提不成立: preRead=%v ctxErr=%v", observedPreRead, t1CtxErrAfterDelete)
	}
	calls := e.stopper.snapshot()
	if len(calls) != 1 || calls[0].SiteWorkID != key || calls[0].SiteID != 1 {
		t.Fatalf("停止替身应恰被调用一次且携带站点/作品键: %+v", calls)
	}
	dupCalls := e.obs.snapshot()
	if len(dupCalls) < 3 {
		t.Fatalf("按键读取应至少 3 次（T0/T1#1/T1#2）: %+v", dupCalls)
	}
	pre := dupCalls[len(dupCalls)-2] // T1 重验#1
	post := dupCalls[len(dupCalls)-1]
	yId := t1.deps.WorkInfoSaver.(*stubWorkInfoSaver).savedWorkId
	if pre.Class != int(duplicate.DuplicateHitConflict) || pre.WorkID != xId {
		t.Fatalf("T1 预读应命中旧 ID X: %+v（xId=%d）", pre, xId)
	}
	if post.Class != int(duplicate.DuplicateHitNoConflict) || post.WorkID != yId {
		t.Fatalf("T1 放行后按键重查应读到新 ID Y: %+v（yId=%d）", post, yId)
	}
	if post.WindowLive < 1 {
		t.Fatalf("重查应发生在持锁窗口内（窗口在持计数应≥1）: %+v", post)
	}
	if execID == "" {
		t.Fatal("执行标识应已记录")
	}
	fin := isolatedBizRows(t, e.fx, key)
	yLive := fin.liveWorks
	if len(yLive) != 1 || yLive[0].ID != yId {
		t.Fatalf("应恰一活作品=Y: %+v", yLive)
	}
	if fin.xDeleted == 0 {
		t.Fatal("X 应保持软删（零回写）")
	}
	// 拒绝覆盖守卫形态：授权目标(X)与按键解析(Y)不一致 → T1 收口失败且零资源落位（阻止旧 ID 回写与未授权覆盖）
	if len(fin.t1Resources) != 0 || fin.liveStores != 0 || fin.t1FileRel != "" {
		t.Fatalf("拒绝覆盖应零资源零产物: resources=%+v liveStores=%d file=%q", fin.t1Resources, fin.liveStores, fin.t1FileRel)
	}
	var yrow struct {
		ID        int64
		DeletedAt int64
	}
	if err := e.fx.db.Raw("SELECT id, deleted_at FROM work WHERE id = ?", yId).Scan(&yrow).Error; err != nil {
		t.Fatalf("Y 行查询失败: %v", err)
	}
	if yrow.ID != yId || yrow.DeletedAt != 0 {
		t.Fatalf("Y 应完好存活: %+v（yId=%d）", yrow, yId)
	}
	writeIsolatedEvidence(t, "rebuild.json", map[string]any{
		"variant": "rebuild", "xId": xId, "yId": yId, "execID": execID,
		"stopperCalls": calls, "dupCalls": dupCalls,
		"t1Finished": replHandleFinished(h), "t1Failed": replHandleFailed(h),
		"ctxNotCanceledAfterDelete": t1CtxErrAfterDelete == nil,
		"liveWorks":                 yLive, "t1Resources": fin.t1Resources, "t1FileRel": fin.t1FileRel,
	})
}

// ==== 变体二：仅删除 ====

// TestIsolatedRequery_DeleteOnly T1 预读 X 并授权替换后停在锁外 P；真实软删 X（停止器被调用
// 且 T1 未取消、无重建）；放行后按键重查实际读到「不存在」→ workGone 受控失败——不以已删
// ID 挂载、零产物、零回写
func TestIsolatedRequery_DeleteOnly(t *testing.T) {
	e := newIsolatedEnv(t)
	const key = "sw9002"
	xId := establishBaselineX(t, e, 9100, key)

	h, cancel := newConfirmHandle()
	defer cancel()
	var t1CtxErrAfterDelete error
	observedPreRead := false
	sh := &sequencedConfirmHandle{confirmHandle: h}
	t1 := e.newSession(t, 9101, key, sh, true, nil)
	t1.deps.DownloadCommits = &fakeCommitRecorder{}
	sh.afterAnswer = func(conflicts []taskManager.ConflictInfo) {
		observedPreRead = len(e.obs.snapshot()) >= 1
		t1CtxErrAfterDelete = t1.runCtx().Err()
		if err := e.workSvc.SoftDeleteWork(context.Background(), xId); err != nil {
			t.Errorf("受支持软删 X 失败: %v", err)
		}
		// 仅删除：无重建
	}
	t1.pluginExec = isolatedPluginExec("t1-content")
	res := t1.runSectionCombo()

	if !replHandleFailed(h) {
		t.Fatalf("仅删除后 T1 应受控失败: res=%v failed=%v(%s)", res, replHandleFailed(h), replHandleFailMsg(h))
	}
	if !strings.Contains(replHandleFailMsg(h), "作品已删除") {
		t.Fatalf("受控失败原文应含「作品已删除」: %s", replHandleFailMsg(h))
	}
	if !observedPreRead || t1CtxErrAfterDelete != nil {
		t.Fatalf("预读与未取消前提不成立: preRead=%v ctxErr=%v", observedPreRead, t1CtxErrAfterDelete)
	}
	calls := e.stopper.snapshot()
	if len(calls) != 1 || calls[0].SiteWorkID != key {
		t.Fatalf("停止替身应恰被调用一次: %+v", calls)
	}
	dupCalls := e.obs.snapshot()
	post := dupCalls[len(dupCalls)-1]
	if post.Class != int(duplicate.DuplicateMiss) {
		t.Fatalf("T1 放行后按键重查应读到不存在（Miss）: %+v", post)
	}
	if post.WindowLive < 1 {
		t.Fatalf("重查应发生在持锁窗口内: %+v", post)
	}
	fin := isolatedBizRows(t, e.fx, key)
	if len(fin.liveWorks) != 0 || fin.xDeleted == 0 {
		t.Fatalf("应零活作品且 X 保持软删: live=%d xDeleted=%d", len(fin.liveWorks), fin.xDeleted)
	}
	if len(fin.t1Resources) != 0 || fin.t1FileRel != "" {
		t.Fatalf("零产物判据不成立: resources=%+v file=%q", fin.t1Resources, fin.t1FileRel)
	}
	writeIsolatedEvidence(t, "delete-only.json", map[string]any{
		"variant": "delete-only", "xId": xId, "stopperCalls": calls, "dupCalls": dupCalls,
		"t1Failed": replHandleFailed(h), "failMsg": replHandleFailMsg(h),
		"ctxNotCanceledAfterDelete": t1CtxErrAfterDelete == nil,
		"liveWorks":                 fin.liveWorks, "zeroArtifacts": len(fin.t1Resources) == 0 && fin.t1FileRel == "",
	})
}

// ==== 变体三：纯资源目标消失 ====

// TestIsolatedRequery_PureResourceGone 纯资源重执行（workInfo=false、角色限 image——与
// Redownload 选角色重执行同形）预读 X 并授权替换后停在锁外 P；真实软删 X（停止器被调用且
// T1 未取消）；放行后按键重查读到不存在 → workGone 受控失败——目标消失拒绝挂载
// （零 store/零挂载/零文件）
func TestIsolatedRequery_PureResourceGone(t *testing.T) {
	e := newIsolatedEnv(t)
	const key = "sw9003"
	xId := establishBaselineX(t, e, 9200, key)

	h, cancel := newConfirmHandle()
	defer cancel()
	var t1CtxErrAfterDelete error
	observedPreRead := false
	sh := &sequencedConfirmHandle{confirmHandle: h}
	t1 := e.newSession(t, 9201, key, sh, false, []string{entity.StoreTypeImage})
	t1.deps.DownloadCommits = &fakeCommitRecorder{}
	sh.afterAnswer = func(conflicts []taskManager.ConflictInfo) {
		observedPreRead = len(e.obs.snapshot()) >= 1
		t1CtxErrAfterDelete = t1.runCtx().Err()
		if err := e.workSvc.SoftDeleteWork(context.Background(), xId); err != nil {
			t.Errorf("受支持软删 X 失败: %v", err)
		}
	}
	t1.pluginExec = isolatedPluginExec("t1-content")
	res := t1.runSectionCombo()

	if !replHandleFailed(h) {
		t.Fatalf("纯资源目标消失应受控失败: res=%v failed=%v(%s)", res, replHandleFailed(h), replHandleFailMsg(h))
	}
	if !strings.Contains(replHandleFailMsg(h), "作品已删除") {
		t.Fatalf("受控失败原文应含「作品已删除」: %s", replHandleFailMsg(h))
	}
	if !observedPreRead || t1CtxErrAfterDelete != nil {
		t.Fatalf("预读与未取消前提不成立: preRead=%v ctxErr=%v", observedPreRead, t1CtxErrAfterDelete)
	}
	calls := e.stopper.snapshot()
	if len(calls) != 1 || calls[0].SiteWorkID != key {
		t.Fatalf("停止替身应恰被调用一次: %+v", calls)
	}
	dupCalls := e.obs.snapshot()
	post := dupCalls[len(dupCalls)-1]
	if post.Class != int(duplicate.DuplicateMiss) {
		t.Fatalf("T1 放行后按键重查应读到不存在（Miss）: %+v", post)
	}
	fin := isolatedBizRows(t, e.fx, key)
	if len(fin.liveWorks) != 0 || fin.xDeleted == 0 {
		t.Fatalf("应零活作品且 X 保持软删: live=%d xDeleted=%d", len(fin.liveWorks), fin.xDeleted)
	}
	if len(fin.t1Resources) != 0 || fin.t1FileRel != "" {
		t.Fatalf("拒绝挂载判据不成立: resources=%+v file=%q", fin.t1Resources, fin.t1FileRel)
	}
	writeIsolatedEvidence(t, "pure-resource.json", map[string]any{
		"variant": "pure-resource", "xId": xId, "stopperCalls": calls, "dupCalls": dupCalls,
		"t1Failed": replHandleFailed(h), "failMsg": replHandleFailMsg(h),
		"ctxNotCanceledAfterDelete": t1CtxErrAfterDelete == nil,
		"liveWorks":                 fin.liveWorks, "zeroArtifacts": len(fin.t1Resources) == 0 && fin.t1FileRel == "",
	})
}
