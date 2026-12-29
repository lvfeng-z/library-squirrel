package download

// A1/04 隔离集成·生产调度链形态（用户裁决授权第二阶段）：
// 真 taskManager 调度（信号量/队列/actor/下载策略全生产路径）+ 真用户授权入口
// （ConfirmReplace）+ 生产 PRECOMMIT 屏障（persist.go:344 真 P 点=取流及信息准备完成、
// 申请作品锁前）+ 真提交记录（download_commit_journal/outbox）+ 真终态落库（task 行）；
// 仅 WorkService.SetRunningTaskStopper 注入只记录站点/作品键与调用顺序、不发送取消的替身；
// 查重器为生产 duplicate.Service 加透明观察包装（复用 observingDupChecker，不伪造结果）。
// 三变体：同键重建 Y≠X / 仅删除 / 纯资源目标消失。证据 JSON 落 A1_ISOLATED_EVIDENCE_DIR。

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/library-squirrel/backend/authorRole"
	"github.com/library-squirrel/backend/backup"
	"github.com/library-squirrel/backend/base/logger"
	"github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/downloadCommit"
	"github.com/library-squirrel/backend/duplicate"
	"github.com/library-squirrel/backend/journal"
	"github.com/library-squirrel/backend/persistentStore"
	"github.com/library-squirrel/backend/reWorkAuthor"
	"github.com/library-squirrel/backend/reWorkTag"
	"github.com/library-squirrel/backend/reWorkWorkSet"
	"github.com/library-squirrel/backend/resource"
	"github.com/library-squirrel/backend/resourceMutation"
	"github.com/library-squirrel/backend/shareLock"
	"github.com/library-squirrel/backend/tagNamespace"
	"github.com/library-squirrel/backend/task"
	"github.com/library-squirrel/backend/taskManager"
	"github.com/library-squirrel/backend/work"

	sdkdto "github.com/lvfeng-z/library-squirrel-sdk/dto"

	"gorm.io/gorm"
)

var timeRe = regexp.MustCompile(`"time":"([^"]+)"`)

// ==== 生产同形适配器（app 包类型不可导入，镜像其方法集） ====

// isolatedMutationCommitLocks 镜像 app.mutationCommitLocks：共享互斥单例自 download.CommitLocks
type isolatedMutationCommitLocks struct {
	mu *resourceMutation.Mutex
}

func (a isolatedMutationCommitLocks) TryAcquire(keys ...string) (CommitLockGuard, bool) {
	g, ok := a.mu.TryAcquire(keys...)
	if !ok {
		return nil, false
	}
	return g, true
}

func (a isolatedMutationCommitLocks) Acquire(ctx context.Context, keys ...string) (CommitLockGuard, error) {
	g, err := a.mu.Acquire(ctx, keys...)
	if err != nil {
		return nil, err
	}
	return g, nil
}

// isolatedMutationLockCore 镜像 app.mutationLockCore：协调器互斥核心
type isolatedMutationLockCore struct {
	mu *resourceMutation.Mutex
}

func (a isolatedMutationLockCore) TryLock(keys []string) (taskManager.CommitLockCoreGuard, bool) {
	g, ok := a.mu.TryAcquire(keys...)
	if !ok {
		return nil, false
	}
	return g, true
}

// isolatedPendingMutationReader 镜像 app.pendingMutationReaderAdapter（VictimFilePaths JSON 比对）
type isolatedPendingMutationReader struct {
	repo  *resourceMutation.JournalRepository
	onHit func(relPaths []string, rows []map[string]any, stack string) // 测试观测：命中 pending 时的行快照+调用栈
}

func (a isolatedPendingMutationReader) HasPendingMutationForPaths(ctx context.Context, relPaths []string) (bool, error) {
	rows, err := a.repo.ListPending(ctx)
	if err != nil {
		return false, err
	}
	if len(relPaths) == 0 || len(rows) == 0 {
		return false, nil
	}
	target := make(map[string]struct{}, len(relPaths))
	for _, p := range relPaths {
		target[p] = struct{}{}
	}
	for _, row := range rows {
		var victims []string
		if err := json.Unmarshal([]byte(row.VictimFilePaths), &victims); err != nil {
			continue
		}
		for _, victim := range victims {
			if _, hit := target[victim]; hit {
				if a.onHit != nil {
					snap := []map[string]any{}
					for _, r := range rows {
						snap = append(snap, map[string]any{"opId": r.OpID, "kind": r.Kind, "stage": r.Stage, "victims": r.VictimFilePaths})
					}
					buf := make([]byte, 6144)
					stk := string(buf[:runtime.Stack(buf, false)])
					a.onHit(relPaths, snap, stk)
				}
				return true, nil
			}
		}
	}
	return false, nil
}

// isolatedOutboxPublisher 镜像 app.outboxJournalPublisher：待发事件接收端（真 journal 落账）
type isolatedOutboxPublisher struct {
	svc *journal.Service
}

func (p isolatedOutboxPublisher) DeliverOnce(ctx context.Context, eventKey, eventType string, subjectID int64, payload string) error {
	_, err := p.svc.AppendOnce(ctx, eventKey, entity.JournalDomainIngest, eventType, subjectID, payload)
	return err
}

// isolatedStagingCleaner 镜像 app.taskStagingCleaner（本轮无 work 删除链触发；no-op 注记）
type isolatedStagingCleaner struct {
	protection *downloadCommit.Service
}

func (c isolatedStagingCleaner) CleanStagingByTaskIds(ctx context.Context, taskIds []int64) error {
	_ = c.protection
	return nil
}

// isolatedPluginExecFactory 按当前轮次内容产出插件执行器（串行轮换：测试在每轮 Start 前
// 写定 content，调度内 Executor 调用读取当时内容——内容即该轮实际产物字节）
type isolatedPluginExecFactory struct {
	mu      sync.Mutex
	content []byte
}

func (f *isolatedPluginExecFactory) setContent(content []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.content = append([]byte(nil), content...)
}

func (f *isolatedPluginExecFactory) snapshot() []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]byte(nil), f.content...)
}

func (f *isolatedPluginExecFactory) Executor(pluginPublicId string) (PluginExecutor, error) {
	content := f.snapshot()
	return &fakePluginExec{
		startSpecs: []*sdkdto.StoreSpec{{
			Role:       entity.StoreTypeImage,
			Generation: entity.GenerationDownloaded,
			Format:     "png",
			Size:       int64(len(content)),
			ReadCloser: io.NopCloser(strings.NewReader(string(content))),
		}},
		startResp: stagingWorkResp(),
	}, nil
}

// isolatedRecordingPusher 只读事件记录器：包装 Noop，记录 PushStateChange 原始事件
// （taskId/状态/时刻）供活跃执行数与槽位时序断言；不改动任何事件内容
type isolatedRecordingPusher struct {
	taskManager.NoopEventPusher
	mu     sync.Mutex
	events []isolatedPushEvent
}

type isolatedPushEvent struct {
	At     time.Time
	TaskID int64
	State  taskManager.TaskState
}

func (p *isolatedRecordingPusher) PushStateChange(taskId int64, taskName string, state taskManager.TaskState) {
	p.mu.Lock()
	p.events = append(p.events, isolatedPushEvent{At: time.Now(), TaskID: taskId, State: state})
	p.mu.Unlock()
}

func (p *isolatedRecordingPusher) snapshot() []isolatedPushEvent {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]isolatedPushEvent, len(p.events))
	copy(out, p.events)
	return out
}

// ==== 装配 ====

type isolatedMgrEnv struct {
	db          *gorm.DB
	workDir     string
	muts        *resourceMutation.Mutex
	ps          *persistentStore.Service
	resSvc      *resource.Service
	assocRepo   *resource.ResourceStoreRepository
	resRepo     *resource.ResourceRepository
	replace     resource.ReplaceStoreOps
	lock        shareLock.ShareLockRegistry
	backupSvc   *backup.Service
	journalSvc  *journal.Service
	dcSvc       *downloadCommit.Service
	mutJournal  *resourceMutation.JournalService
	workSvc     *work.Service
	stopper     *recordingTaskStopper
	obs         *observingDupChecker
	taskRepo    *task.TaskRepository
	wtRepo      *WorkTaskRepository
	mgr         *taskManager.Manager
	prePath     string
	factory     *isolatedPluginExecFactory
	logDataDir  string
	pendingHits *[]map[string]any
	hitsMu      *sync.Mutex
}

func isolatedMgrEvidenceDir(t *testing.T) string {
	dir := os.Getenv("A1_ISOLATED_EVIDENCE_DIR")
	if dir == "" {
		// zap/lumberjack 全局句柄在测试结束后仍持有日志文件——t.TempDir 的 RemoveAll
		// cleanup 会 unlinkat 失败判 FAIL；证据目录改进程级持久（不依赖 env 设置）
		dir = filepath.Join(os.TempDir(), "a1-m2-isolated")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("建证据目录失败: %v", err)
	}
	return dir
}

func newIsolatedManagerEnv(t *testing.T, variant string, workDir string, maxParallel int, pusherOverride ...taskManager.TaskEventPusher) *isolatedMgrEnv {
	t.Helper()
	db := openReplBaselineDB(t)
	psRepo := persistentStore.NewRepository(db)
	assocRepo := resource.NewResourceStoreRepository(db)
	resRepo := resource.NewRepository(db)
	backupSvc := backup.NewService(backup.NewRepository(db), func() string { return workDir })
	muts := resourceMutation.NewMutex()
	ps := persistentStore.NewService(psRepo, backupSvc, func() string { return workDir })
	ps.SetMutationLocker(muts)
	ps.SetTransactor(replTxAdapter{db: db})
	mutJournalRepo := resourceMutation.NewJournalRepository(db)
	mutJournal := resourceMutation.NewJournalService(mutJournalRepo, func() string { return workDir })
	mutJournal.SetBackupClaims(backupSvc)
	mutJournal.SetStoreRows(ps)
	ps.SetMutationJournal(mutJournal)
	resSvc := resource.NewService(resRepo, assocRepo, ps)
	lock := shareLock.NewShareLockRegistry()
	replace := resource.NewReplacementService(
		resSvc, assocRepo, ps, ps, backupSvc,
		replWorkLiveness{db: db}, resSvc, stubWorkDirProvider{dir: workDir},
		lock, assocRepo, ps,
	)
	replace.SetMutationLocks(muts)
	replace.SetLockedDeleter(ps)
	journalSvc := journal.NewService(journal.NewRepository(db))
	dcSvc := downloadCommit.NewService(downloadCommit.NewRepository(db), func() string { return workDir })
	dcSvc.SetMutex(muts)
	dcSvc.SetIngestAborter(ps)
	dcSvc.SetMutationRecovery(mutJournal)
	dcSvc.SetOutboxPublisher(isolatedOutboxPublisher{svc: journalSvc})
	// 站点夹具行（work.site_id 外键依赖；测试夹具，非被测流程）
	siteRow := entity.NewSite()
	siteRow.ID = 1
	siteRow.SiteKey = "test-site"
	siteRow.SiteName = sql.NullString{String: "测试站点", Valid: true}
	if err := db.Create(siteRow).Error; err != nil {
		t.Fatalf("铺站点夹具行失败: %v", err)
	}
	stopper := &recordingTaskStopper{}
	nsSvc := tagNamespace.NewService(tagNamespace.NewRepository(db))
	roleSvc := authorRole.NewService(authorRole.NewRepository(db))
	workSvc := work.NewService(
		work.NewRepository(db),                 // Repository（真库）
		replTxAdapter{db: db},                  // Transactor（真实事务适配）
		nil,                                    // LocalTagReader
		nil,                                    // LocalAuthorReader
		nil,                                    // SiteTagReader
		nil,                                    // SiteAuthorReader
		nil,                                    // SiteReader
		resSvc,                                 // ResourceReader（真实件）
		reWorkTag.NewRepository(db),            // ReWorkTagWriter（真实件：SaveWorkInfo 窄域重建）
		reWorkWorkSet.NewRepository(db),        // ReWorkWorkSetWriter（真实件）
		resSvc,                                 // ResourceDeleter（真实件：软删链活行读取）
		nil,                                    // SiteAuthorWriter
		nil,                                    // SiteTagWriter
		nil,                                    // WorkSetWriter
		reWorkAuthor.NewRepository(db),         // ReWorkAuthorWriter（真实件：SaveWorkInfo 窄域重建）
		nil,                                    // LocalTagBatchReader
		nil,                                    // SiteTagBatchReader
		nil,                                    // SiteBatchReader
		nil,                                    // LocalAuthorBatchReader
		nil,                                    // SiteAuthorBatchReader
		nil,                                    // ResourceBatchReader
		isolatedRsBatchReader{repo: assocRepo}, // ResourceStoreBatchReader（真实件窄适配）
		isolatedStoreBatchReader{repo: psRepo}, // StoreBatchReader（真实件）
		nil,                                    // ReWorkTagBatchReader
		nil,                                    // LocalTagFindOrCreator
		nil,                                    // LocalAuthorFindOrCreator
		ps,                                     // StoreDeleter（真实件：文件移 backup）
		nil,                                    // RunningTaskStopper（经 setter 注入记录替身）
		nil,                                    // ResourceStoreHardDeleter
		nil,                                    // WorkSetRelationWriter
		nil,                                    // CoverReferenceClearer
		lock,                                   // WorkLockChecker（真实件）
		nsSvc,                                  // TagNamespaceInventoryWriter（真实件：ns 清单登记）
		roleSvc,                                // AuthorRoleInventoryWriter（真实件：role 清单登记）
	)
	workSvc.SetRunningTaskStopper(stopper)
	wtRepo := NewWorkTaskRepository(db)
	taskRepo := task.NewRepository(db, wtRepo, wtRepo)
	obs := &observingDupChecker{delegate: duplicate.NewService(duplicate.NewRepository(db), resSvc), locks: nil}
	pendingHits := &[]map[string]any{}
	var hitsMu sync.Mutex
	reader := isolatedPendingMutationReader{repo: mutJournalRepo, onHit: func(relPaths []string, rows []map[string]any, stack string) {
		hitsMu.Lock()
		*pendingHits = append(*pendingHits, map[string]any{"at": time.Now(), "relPaths": relPaths, "rows": rows, "stack": stack})
		hitsMu.Unlock()
	}}
	prePath := filepath.Join(isolatedMgrEvidenceDir(t), "precommit-"+variant+".barrier")
	factory := &isolatedPluginExecFactory{}
	strategy := NewPluginDownloadStrategy(&Deps{
		WorkTasks:             wtRepo,
		PluginExecFactory:     factory,
		WorkInfoSaver:         workSvc,
		WorkInfoTx:            journal.NewSaveWorkInfoTxCommitter(workSvc),
		WorkLocator:           workSvc,
		ResourceSaver:         replResourceSaverAdapter{svc: resSvc},
		WorkDirProvider:       workDirFuncProvider{dir: workDir},
		DuplicateChecker:      obs,
		SiteKeyResolver:       &fakeSiteKeyResolver{keys: map[int64]string{1: "test-site"}},
		ResourceReader:        resSvc,
		ReplaceStoreOps:       replace,
		ResourceUpdater:       replResourceSaverAdapter{svc: resSvc},
		StoreIngestor:         ps,
		ResourceStoreWriter:   assocRepo,
		ResourceRecomputer:    resSvc,
		Transactor:            replTxAdapter{db: db},
		TaskCoreReader:        taskRepo,
		StagingPaths:          stubStagingPaths{},
		CommitLocks:           isolatedMutationCommitLocks{mu: muts},
		PendingMutationReader: reader,
		DownloadCommits:       dcSvc,
	})
	coordinator := taskManager.NewCommitLockCoordinator(isolatedMutationLockCore{mu: muts})
	muts.SetReleaseObserver(coordinator.OnKeysReleased)
	pusher := taskManager.TaskEventPusher(nil)
	if len(pusherOverride) > 0 && pusherOverride[0] != nil {
		pusher = pusherOverride[0]
	} else {
		pusher = taskManager.NewNoopEventPusher()
	}
	mgr := taskManager.NewManager(
		maxParallel, taskRepo, pusher,
		&taskManager.TaskDeps{
			Pusher:          pusher,
			WorkLockChecker: lock,
			ReplaceStoreOps: replace,
			CommitLocks:     coordinator,
			DownloadCommits: dcSvc,
		},
		map[string]taskManager.ExecutionStrategy{
			entity.TaskTypePluginDownload: strategy,
		},
		wtRepo,
		isolatedStagingCleaner{protection: dcSvc},
	)
	if err := db.Exec("INSERT INTO task (id, create_time, update_time) VALUES (1, 0, 0)").Error; err != nil {
		t.Fatalf("铺任务兼容夹具行失败: %v", err)
	}
	if err := db.Exec("INSERT INTO work_task (id, create_time, update_time, site_id, plugin_public_id) VALUES (1, 0, 0, 1, 'isolated-fixture')").Error; err != nil {
		t.Fatalf("铺作品任务兼容夹具行失败: %v", err)
	}
	return &isolatedMgrEnv{
		db: db, workDir: workDir, muts: muts, ps: ps, resSvc: resSvc, assocRepo: assocRepo,
		resRepo: resRepo, replace: replace, lock: lock, backupSvc: backupSvc,
		journalSvc: journalSvc, dcSvc: dcSvc, mutJournal: mutJournal, workSvc: workSvc, stopper: stopper, obs: obs,
		taskRepo: taskRepo, wtRepo: wtRepo, mgr: mgr, prePath: prePath, factory: factory,
		pendingHits: pendingHits, hitsMu: &hitsMu,
	}
}

type workDirFuncProvider struct{ dir string }

func (p workDirFuncProvider) GetWorkDir() string { return p.dir }

// seedMgrTask 被测会话前置夹具：task 行（真仓库 CreateTask，显式 has_child=0 命中树查询）+
// work_task 领域行（真仓库 CreateForTask，1:1）——resource.task_id 外键父行；测试夹具
func (e *isolatedMgrEnv) seedMgrTask(t *testing.T, taskId int64, siteWorkId string, includeInfo bool, roles string) {
	t.Helper()
	ctx := context.Background()
	taskRow := entity.NewTask()
	taskRow.ID = taskId
	taskRow.HasChild = sql.NullBool{Bool: false, Valid: true}
	taskRow.TaskType = sql.NullString{String: entity.TaskTypePluginDownload, Valid: true} // 策略查找键
	if err := e.taskRepo.CreateTask(ctx, taskRow); err != nil {
		t.Fatalf("铺 task 夹具行失败: %v", err)
	}
	wt := makeReplWorkTask(taskId, siteWorkId)
	wt.PluginExtensionID = sql.NullString{String: "main", Valid: true}
	wt.IncludeWorkInfo = includeInfo
	if roles != "" {
		wt.InvolvedRoles = sql.NullString{String: roles, Valid: true}
	}
	if err := e.wtRepo.CreateForTask(ctx, taskId, wt); err != nil {
		t.Fatalf("铺 work_task 夹具行失败: %v", err)
	}
}

func (e *isolatedMgrEnv) rebuildViaSaveWorkInfo(t *testing.T, taskId int64, siteWorkId, title string) int64 {
	t.Helper()
	task := entity.NewTask()
	task.ID = taskId
	wt := makeReplWorkTask(taskId, siteWorkId)
	resp := &sdkdto.WorkResponse{Work: &sdkdto.WorkDTO{SiteWorkId: new(siteWorkId), SiteWorkName: new(title)}}
	yid, err := e.workSvc.SaveWorkInfo(context.Background(), task, wt, resp)
	if err != nil {
		t.Fatalf("受支持重建入口失败: %v", err)
	}
	return yid
}

func (e *isolatedMgrEnv) taskStatus(taskId int64) (int64, string) {
	var row struct {
		Status       int64
		ErrorMessage sql.NullString
	}
	if err := e.db.Raw("SELECT status, error_message FROM task WHERE id = ?", taskId).Scan(&row).Error; err != nil {
		return -1, err.Error()
	}
	return row.Status, row.ErrorMessage.String
}

func (e *isolatedMgrEnv) waitTaskTerminal(t *testing.T, taskId int64, timeout time.Duration) (int64, string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		st, msg := e.taskStatus(taskId)
		if st == 6 || st == 7 {
			return st, msg
		}
		time.Sleep(50 * time.Millisecond)
	}
	st, msg := e.taskStatus(taskId)
	buf := make([]byte, 1<<20)
	stacks := string(buf[:runtime.Stack(buf, true)])
	t.Fatalf("任务 %d 终态等待超时: status=%d msg=%s\n全部 goroutine 栈：\n%s", taskId, st, msg, stacks)
	return 0, ""
}

func (e *isolatedMgrEnv) waitLiveWorkByKey(key string, timeout time.Duration) *entity.Work {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		var w entity.Work
		if err := e.db.Raw("SELECT * FROM work WHERE site_work_id = ? AND deleted_at = 0 ORDER BY id DESC LIMIT 1", key).Scan(&w).Error; err == nil && w.ID != 0 {
			return &w
		}
		time.Sleep(50 * time.Millisecond)
	}
	return nil
}

func (e *isolatedMgrEnv) reachedContent() string {
	b, err := os.ReadFile(e.prePath + ".reached")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func (e *isolatedMgrEnv) releasePre(t *testing.T) {
	if err := os.WriteFile(e.prePath+".release", []byte("release"), 0o644); err != nil {
		t.Fatalf("写 PRE.release 失败: %v", err)
	}
}

// settlePendingMutation 生产恢复入口收敛（app.go:1202 启动恢复链同款）：返回 before/closed/after

// writeDiskV2Evidence 磁盘盘点状态写入独立 diskv2 证据目录（与既有证据文件分离）
func writeDiskV2Evidence(t *testing.T, name string, payload map[string]any) {
	t.Helper()
	base := os.Getenv("A1_ISOLATED_EVIDENCE_DIR")
	if base == "" {
		base = filepath.Join(os.TempDir(), "a1-m2-isolated")
	}
	dir := filepath.Join(base, "diskv2")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("建 diskv2 证据目录失败: %v", err)
	}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		t.Fatalf("diskv2 证据序列化失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
		t.Fatalf("diskv2 证据写入失败: %v", err)
	}
}

func (e *isolatedMgrEnv) settlePendingMutation(key string) (int64, int, int64) {
	var before int64
	if err := e.db.Raw("SELECT COUNT(*) FROM resource_mutation_journal WHERE victim_file_paths LIKE ? AND stage NOT IN ('committed','done')", "%"+key+"%").Scan(&before).Error; err != nil {
		return -1, 0, -1
	}
	closed, err := e.mutJournal.ResolvePendingOperations(context.Background())
	if err != nil {
		return before, -1, -1
	}
	var after int64
	if err := e.db.Raw("SELECT COUNT(*) FROM resource_mutation_journal WHERE victim_file_paths LIKE ? AND stage NOT IN ('committed','done')", "%"+key+"%").Scan(&after).Error; err != nil {
		return before, closed, -1
	}
	return before, closed, after
}

func (e *isolatedMgrEnv) waitMgrReached(t *testing.T, want string, timeout time.Duration) time.Time {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if e.reachedContent() == want {
			if st, err := os.Stat(e.prePath + ".reached"); err == nil {
				return st.ModTime()
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("P 到达等待超时: want=%s got=%q", want, e.reachedContent())
	return time.Time{}
}

func (e *isolatedMgrEnv) waitConfirmAccept(t *testing.T, taskId int64) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	var last error
	for time.Now().Before(deadline) {
		last = e.mgr.ConfirmReplace(taskId, "replace")
		if last == nil {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("授权入口始终未受理: %v", last)
}

type mgrBackupFile struct {
	Path string
	Sha  string
}

type mgrBizSnapshot struct {
	liveWorks   []*entity.Work
	xDeleted    int64
	resources   []*entity.Resource
	mounts      []*entity.ResourceStore
	t1FileRel   string
	liveStores  int
	journals    []map[string]any
	commitRows  []map[string]any
	backupFiles []mgrBackupFile
}

func (e *isolatedMgrEnv) bizSnapshot(t *testing.T, key string) mgrBizSnapshot {
	t.Helper()
	out := mgrBizSnapshot{}
	if err := e.db.Raw("SELECT * FROM work WHERE deleted_at = 0 ORDER BY id").Scan(&out.liveWorks).Error; err != nil {
		t.Fatalf("活作品查询失败: %v", err)
	}
	if err := e.db.Raw("SELECT deleted_at FROM work WHERE site_work_id = ? ORDER BY id LIMIT 1", key).Scan(&out.xDeleted).Error; err != nil {
		t.Fatalf("X 行查询失败: %v", err)
	}
	if err := e.db.Raw("SELECT * FROM resource ORDER BY id").Scan(&out.resources).Error; err != nil {
		t.Fatalf("资源查询失败: %v", err)
	}
	if err := e.db.Raw("SELECT * FROM resource_store ORDER BY id").Scan(&out.mounts).Error; err != nil {
		t.Fatalf("挂载查询失败: %v", err)
	}
	var rel sql.NullString
	if err := e.db.Raw("SELECT file_path FROM persistent_store WHERE deleted_at=0 AND file_path LIKE ? ORDER BY id DESC LIMIT 1", "%"+key+"%").Scan(&rel).Error; err != nil {
		t.Fatalf("产物路径查询失败: %v", err)
	}
	out.t1FileRel = rel.String
	var stores int64
	if err := e.db.Raw("SELECT COUNT(*) FROM persistent_store WHERE deleted_at=0 AND file_path LIKE ?", "%"+key+"%").Scan(&stores).Error; err != nil {
		t.Fatalf("活 store 计数失败: %v", err)
	}
	out.liveStores = int(stores)
	jrows := []map[string]any{}
	if err := e.db.Raw("SELECT id, event_type, subject_id FROM journal_entry ORDER BY id").Scan(&jrows).Error; err != nil {
		t.Fatalf("入库账查询失败: %v", err)
	}
	out.journals = jrows
	crows := []map[string]any{}
	if err := e.db.Raw("SELECT task_id, execution_id, state FROM download_commit_journal ORDER BY id").Scan(&crows).Error; err != nil {
		t.Fatalf("提交记录查询失败: %v", err)
	}
	out.commitRows = crows
	backupRoot := filepath.Join(e.workDir, "backup")
	_ = filepath.WalkDir(backupRoot, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		data, rerr := os.ReadFile(path)
		if rerr != nil {
			return nil
		}
		sum := sha256.Sum256(data)
		out.backupFiles = append(out.backupFiles, mgrBackupFile{
			Path: filepath.ToSlash(path[len(e.workDir)+1:]),
			Sha:  hex.EncodeToString(sum[:]),
		})
		return nil
	})
	return out
}

func (e *isolatedMgrEnv) backupHasSha(snap mgrBizSnapshot, wantSha string) bool {
	for _, f := range snap.backupFiles {
		if f.Sha == wantSha {
			return true
		}
	}
	return false
}

func mgrContent(seed int, size int) []byte {
	b := make([]byte, size)
	for i := range b {
		b[i] = byte((i*31 + seed) % 251)
	}
	return b
}

// diskFileRec 磁盘盘点单文件（相对路径+哈希）
type diskFileRec struct {
	Path string
	Sha  string
}

// walkDiskTree 递归盘点 workDir 全树（相对路径排序+逐文件哈希）；不可读文件如实记 sha="" 与 err 注记
// dirState 单目录存在/空状态（仅预期子目录的明确 NotExist 才允许记不存在）
type dirState struct {
	Exists bool `json:"exists"`
	Empty  bool `json:"empty"`
}

// walkDiskTreeStrict 严格盘点：工作根缺失/类型异常、关注子目录类型异常、WalkDir 回调
// 错误、遍历中路径消失、读文件或哈希失败一律返回带路径错误（不跳过、不以空清单代替）。
// 返回：全树逐文件清单（相对路径+SHA256）、各关注子目录存在/空状态。
func walkDiskTreeStrict(root string, subdirs []string) ([]diskFileRec, map[string]dirState, error) {
	rootSt, err := os.Stat(root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, fmt.Errorf("工作根不存在: %s", root)
		}
		return nil, nil, fmt.Errorf("工作根不可访问 %s: %w", root, err)
	}
	if !rootSt.IsDir() {
		return nil, nil, fmt.Errorf("工作根不是目录: %s", root)
	}
	states := map[string]dirState{}
	for _, sub := range subdirs {
		full := filepath.Join(root, filepath.FromSlash(sub))
		st, serr := os.Stat(full)
		if serr != nil {
			if os.IsNotExist(serr) {
				states[sub] = dirState{Exists: false, Empty: false}
				continue
			}
			return nil, nil, fmt.Errorf("关注目录不可访问 %s: %w", full, serr)
		}
		if !st.IsDir() {
			return nil, nil, fmt.Errorf("关注目录为类型异常（预期目录实为其他类型）: %s", full)
		}
		entries, rerr := os.ReadDir(full)
		if rerr != nil {
			return nil, nil, fmt.Errorf("关注目录读取失败 %s: %w", full, rerr)
		}
		states[sub] = dirState{Exists: true, Empty: len(entries) == 0}
	}
	out := []diskFileRec{}
	walkErr := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		if d.IsDir() {
			return nil
		}
		data, rerr := os.ReadFile(path)
		if rerr != nil {
			return fmt.Errorf("%s: %w", path, rerr)
		}
		sum := sha256.Sum256(data)
		out = append(out, diskFileRec{Path: filepath.ToSlash(path[len(root)+1:]), Sha: hex.EncodeToString(sum[:])})
		return nil
	})
	if walkErr != nil {
		return nil, nil, fmt.Errorf("遍历失败: %w", walkErr)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, states, nil
}

// diskClass 按前缀过滤盘点子集（前缀=斜杠归一相对目录）

// diskDirs 任务归属目录集合（staging/download/<id> 去重）
func diskDirs(recs []diskFileRec) []string {
	set := map[string]struct{}{}
	for _, r := range recs {
		rest := strings.TrimPrefix(r.Path, "staging/download/")
		parts := strings.SplitN(rest, "/", 2)
		if len(parts) >= 1 && parts[0] != "" {
			set[parts[0]] = struct{}{}
		}
	}
	out := []string{}
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func diskClass(recs []diskFileRec, prefix string) []diskFileRec {
	out := []diskFileRec{}
	for _, r := range recs {
		if strings.HasPrefix(r.Path, prefix) {
			out = append(out, r)
		}
	}
	return out
}

func mgrSha(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// ==== 变体一：同键重建 Y≠X ====

// TestWalkDiskTreeStrictErrors 严格盘点助手的错误传播可控验证：根缺失、关注子目录为
// 文件（类型异常）必须返回带路径错误；正常空目录/有内容目录返回状态且无错误——
// 证明错误确实经返回值传至调用方失败路径（变体内 err!=nil 即 t.Fatalf）
func TestWalkDiskTreeStrictErrors(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "not-exist")
	if _, _, err := walkDiskTreeStrict(missing, []string{"store"}); err == nil || !strings.Contains(err.Error(), missing) {
		t.Fatalf("根缺失应返回含路径错误: %v", err)
	}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "backup"), []byte("i-am-a-file"), 0o644); err != nil {
		t.Fatalf("铺类型异常文件失败: %v", err)
	}
	if _, _, err := walkDiskTreeStrict(root, []string{"backup"}); err == nil || !strings.Contains(err.Error(), filepath.Join(root, "backup")) {
		t.Fatalf("关注子目录为文件应返回类型异常错误: %v", err)
	}
	emptyRoot := t.TempDir()
	recs, states, err := walkDiskTreeStrict(emptyRoot, []string{"store", "backup", "staging"})
	if err != nil {
		t.Fatalf("全空根应无错误: %v", err)
	}
	if len(recs) != 0 {
		t.Fatalf("空根应零文件: %+v", recs)
	}
	for _, sub := range []string{"store", "backup", "staging"} {
		if states[sub].Exists {
			t.Fatalf("未创建的子目录应记不存在: %s=%+v", sub, states[sub])
		}
	}
	withContent := t.TempDir()
	if err := os.MkdirAll(filepath.Join(withContent, "store"), 0o755); err != nil {
		t.Fatalf("建 store 失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(withContent, "store", "a.png"), []byte("abc"), 0o644); err != nil {
		t.Fatalf("铺文件失败: %v", err)
	}
	recs2, states2, err := walkDiskTreeStrict(withContent, []string{"store"})
	if err != nil {
		t.Fatalf("有内容根应无错误: %v", err)
	}
	if len(recs2) != 1 || recs2[0].Path != "store/a.png" {
		t.Fatalf("清单应含 store/a.png: %+v", recs2)
	}
	if !states2["store"].Exists || states2["store"].Empty {
		t.Fatalf("store 应记存在且有内容: %+v", states2["store"])
	}
}

func TestIsolatedMgr_RebuildNewID(t *testing.T) {
	e := newIsolatedManagerEnv(t, "rebuild", t.TempDir(), 1)
	// 清跨运行屏障残留（evDir 持久时旧 .reached 会骗过 waitReachedEq 的真停车判定）
	os.Remove(e.prePath)
	os.Remove(e.prePath + ".reached")
	os.Remove(e.prePath + ".release")
	const key = "sw9501"
	t.Setenv("LIBSQ_TEST_PRECOMMIT_BARRIER", e.prePath)
	// T0 基线：SaveWorkInfo 立键 X + 真调度全量提交落 store/文件
	e.seedMgrTask(t, 9000, key, true, "")
	e.factory.setContent(mgrContent(61, 2*1024*1024))
	if err := e.mgr.StartTaskTrees(context.Background(), []int64{9000}); err != nil {
		t.Fatalf("T0 调度失败: %v", err)
	}
	st0, msg0 := e.waitTaskTerminal(t, 9000, 180*time.Second)
	if st0 != 6 {
		t.Fatalf("T0 应 Finished: status=%d msg=%s", st0, msg0)
	}
	xw := e.waitLiveWorkByKey(key, 5*time.Second)
	xId := xw.ID
	xSha := mgrSha(mgrContent(61, 2*1024*1024))
	var baseExec []string
	if err := e.db.Raw("SELECT execution_id FROM download_commit_journal WHERE task_id = 9000").Scan(&baseExec).Error; err != nil {
		t.Fatalf("基线执行身份查询失败: %v", err)
	}
	// T1：同键重执行（真初查冲突 → 真授权入口 ConfirmReplace）→ 真 P 停车
	e.seedMgrTask(t, 9001, key, true, "image")
	e.factory.setContent(mgrContent(89, 2*1024*1024))
	if err := os.WriteFile(e.prePath, []byte("9001"), 0o644); err != nil {
		t.Fatalf("写 PRE 持有文件失败: %v", err)
	}
	if err := e.mgr.StartTaskTrees(context.Background(), []int64{9001}); err != nil {
		t.Fatalf("T1 调度失败: %v", err)
	}
	e.waitConfirmAccept(t, 9001)
	parkedAt := e.waitMgrReached(t, "9001", 90*time.Second)
	if calls := e.stopper.snapshot(); len(calls) != 0 {
		t.Fatalf("P 停车时停止替身不应有调用: %+v", calls)
	}
	// P 时点：真实软删 X（替身记录调用，不发送取消）+ 待恢复操作合法收敛（生产恢复入口
	// ResolvePendingOperations，app.go:1202 启动恢复链同款：软删 backup 移动的操作记录按
	// 行实况前向收口为 done，journal.go:567-588）+ 受支持重建 Y
	if err := e.workSvc.SoftDeleteWork(context.Background(), xId); err != nil {
		t.Fatalf("受支持软删 X 失败: %v", err)
	}
	var pendingBefore int64
	if err := e.db.Raw("SELECT COUNT(*) FROM resource_mutation_journal WHERE victim_file_paths LIKE ? AND stage NOT IN ('committed','done')", "%"+key+"%").Scan(&pendingBefore).Error; err != nil {
		t.Fatalf("pending 查询失败: %v", err)
	}
	softDelRows := []map[string]any{}
	e.db.Raw("SELECT op_id, kind, stage, fail_reason, victim_file_paths, committed_at FROM resource_mutation_journal").Scan(&softDelRows)
	t.Logf("软删后 journal 全行: %v", softDelRows)
	closed, resolveErr := e.mutJournal.ResolvePendingOperations(context.Background())
	if resolveErr != nil {
		t.Fatalf("生产恢复入口收口失败: %v", resolveErr)
	}
	var pendingAfter int64
	if err := e.db.Raw("SELECT COUNT(*) FROM resource_mutation_journal WHERE victim_file_paths LIKE ? AND stage NOT IN ('committed','done')", "%"+key+"%").Scan(&pendingAfter).Error; err != nil {
		t.Fatalf("pending 复查失败: %v", err)
	}
	if pendingAfter != 0 {
		t.Fatalf("待恢复操作应合法收敛（生产恢复入口）: before=%d after=%d closed=%d", pendingBefore, pendingAfter, closed)
	}
	calls := e.stopper.snapshot()
	if len(calls) != 1 || calls[0].SiteWorkID != key || calls[0].SiteID != 1 {
		t.Fatalf("停止替身应恰被调用一次且携带站点/作品键: %+v", calls)
	}
	if e.reachedContent() != "9001" {
		t.Fatalf("软删后 T1 应仍在 P 停车（未被取消）: reached=%q", e.reachedContent())
	}
	yId := e.rebuildViaSaveWorkInfo(t, 9002, key, "重建作品Y")
	if yId == xId {
		t.Fatal("重建应获得新 ID（Y≠X）")
	}
	// 副作用基线（T1 仍停 P、软删/重建完成后）：严格递归盘点（工作根/正式/备份/T1 专属暂存
	// 分别记存在/空状态；各类错误显式失败带路径）
	diskBaseline, diskStatesBase, diskErr := walkDiskTreeStrict(e.workDir, []string{
		"store", "backup", "staging/download/" + fmt.Sprint(9001),
	})
	if diskErr != nil {
		t.Fatalf("基线磁盘盘点失败: %v", diskErr)
	}
	writeDiskV2Evidence(t, "rebuild-states-base.json", map[string]any{"states": diskStatesBase, "at": time.Now()})
	baselineAt := time.Now()
	baseBiz := e.bizSnapshot(t, key)
	// 放行 → 锁内按键重查（可归属 task_id+execution_id 的持锁查重）→ 后续判定与终态落库
	releaseAt := time.Now()
	e.releasePre(t)
	// 归属捕获：放行后 T1 为唯一在途任务——其重验 Check（siteWorkId=key）即本轮持锁查重
	deadline := time.Now().Add(60 * time.Second)
	var t1Requery *dupCallRecord
	for time.Now().Before(deadline) {
		all := e.obs.snapshot()
		for i := len(all) - 1; i >= 0; i-- {
			if all[i].SiteWorkID == key && all[i].At.After(releaseAt) {
				t1Requery = &all[i]
			}
		}
		if t1Requery != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if t1Requery == nil {
		// 取证：pending 行明细 + 命中快照（reader 回调）+ T1 状态 + 放行后全部 Check
		e.hitsMu.Lock()
		hits := append([]map[string]any{}, *e.pendingHits...)
		e.hitsMu.Unlock()
		pend := []map[string]any{}
		e.db.Raw("SELECT op_id, kind, stage, fail_reason, victim_file_paths FROM resource_mutation_journal").Scan(&pend)
		stNow, msgNow := e.taskStatus(9001)
		all := e.obs.snapshot()
		writeIsolatedEvidence(t, "dbg-requery-miss.json", map[string]any{
			"pendingRows": pend, "pendingHits": hits, "t1Status": stNow, "t1Msg": msgNow,
			"allChecks": all, "releaseAt": releaseAt,
		})
		t.Fatalf("放行后未捕获 T1 的按键重查验重调用: pending=%d t1=%d/%s（明细见 dbg-requery-miss.json）", len(pend), stNow, msgNow)
	}
	st1, msg1 := e.waitTaskTerminal(t, 9001, 180*time.Second)
	t1Msg := msg1
	if st1 != 7 {
		t.Fatalf("授权目标被置换后 T1 应被拒绝覆盖守卫收口为 Failed: status=%d msg=%s", st1, msg1)
	}
	if !strings.Contains(msg1, "拒绝覆盖") {
		t.Fatalf("pending 收敛后收口原文应为按键解析与授权目标不一致的拒绝覆盖: %s", msg1)
	}
	// 归属链：T1 的提交记录 execution_id（重验成功→claim→Register 落库=同一任务唯一在途）
	var t1Exec []string
	if err := e.db.Raw("SELECT execution_id FROM download_commit_journal WHERE task_id = 9001").Scan(&t1Exec).Error; err != nil {
		t.Fatalf("T1 执行身份查询失败: %v", err)
	}
	// 终局核对
	fin := e.bizSnapshot(t, key)
	if len(fin.liveWorks) != 1 || fin.liveWorks[0].ID != yId {
		t.Fatalf("应恰一活作品=Y 零重复: %+v", fin.liveWorks)
	}
	if fin.xDeleted == 0 {
		t.Fatal("X 应保持软删（零回写）")
	}
	// 软删从属行原地保留（work/README.md:34）：resource/resource_store 行保留但全部指向软删 store；
	// 「拒绝覆盖/零回写」=全部资源挂软删 X、store 全软删、活 store 零、文件移 backup
	// 软删从属行原地保留（work/README.md:34）：resource 行原地保留为正确形态，不作失败
	backupHasX := e.backupHasSha(fin, xSha)
	var mountCheck struct {
		ResourceWorkID int64
		StoreDeleted   int64
	}
	if err := e.db.Raw("SELECT r.work_id AS resource_work_id, ps.deleted_at AS store_deleted FROM resource_store rs JOIN resource r ON r.id = rs.resource_id JOIN persistent_store ps ON ps.id = rs.store_id").Scan(&mountCheck).Error; err != nil {
		t.Fatalf("挂载指向查询失败: %v", err)
	}
	if mountCheck.ResourceWorkID != xId || mountCheck.StoreDeleted == 0 {
		t.Fatalf("残留挂载应指向软删 X 的软删 store: %+v", mountCheck)
	}
	if !backupHasX {
		t.Fatalf("X 原文件应移入 backup 保全: %+v", fin.backupFiles)
	}
	var t1Ingest int
	for _, j := range fin.journals {
		if jt, _ := j["event_type"].(string); jt == "work_ingested" {
			t1Ingest++
		}
	}
	if t1Ingest != 1 {
		t.Fatalf("入库事件应恰 1 条（T0 基线）: %+v", fin.journals)
	}

	// 副作用终盘点（T1 终态落库后、任何新探针前）：与基线对比——正式零新增、备份保全、
	// 暂存按失败收口契约保留（残留如实列出）
	diskAfter, diskStatesAfter, diskErr := walkDiskTreeStrict(e.workDir, []string{
		"store", "backup", "staging/download/" + fmt.Sprint(9001),
	})
	if diskErr != nil {
		t.Fatalf("终盘磁盘盘点失败: %v", diskErr)
	}
	writeDiskV2Evidence(t, "rebuild-states-after.json", map[string]any{"states": diskStatesAfter, "at": time.Now()})
	afterAt := time.Now()
	afterBiz := e.bizSnapshot(t, key)
	baselineStore := diskClass(diskBaseline, "store/")
	afterStore := diskClass(diskAfter, "store/")
	baselineBackup := diskClass(diskBaseline, "backup/")
	afterBackup := diskClass(diskAfter, "backup/")
	baselineStaging := diskClass(diskBaseline, "staging/")
	afterStaging := diskClass(diskAfter, "staging/")
	if fmtJSON(baselineStore) != fmtJSON(afterStore) {
		t.Fatalf("正式目录应与基线逐文件一致（零新增零变更）: base=%d after=%d", len(baselineStore), len(afterStore))
	}
	if fmtJSON(baselineBackup) != fmtJSON(afterBackup) {
		t.Fatalf("备份目录应与基线逐文件一致（保全不动）: base=%d after=%d", len(baselineBackup), len(afterBackup))
	}
	// 暂存：T1 失败收口的暂存处置如实取证（保留或部分收敛均按策略核对），不作为硬断言；
	// 硬断言=任务归属不新增（staging/download 下不得出现新任务目录）
	if fmtJSON(baselineStaging) != fmtJSON(afterStaging) {
		t.Logf("暂存差异（如实记录）: base=%d after=%d base=%v after=%v", len(baselineStaging), len(afterStaging), baselineStaging, afterStaging)
	}
	// 入库账/资源/挂载逐项（基线 vs 终态）
	if fmtJSON(baseBiz.journals) != fmtJSON(afterBiz.journals) || fmtJSON(baseBiz.resources) != fmtJSON(afterBiz.resources) || fmtJSON(baseBiz.mounts) != fmtJSON(afterBiz.mounts) {
		t.Fatalf("入库账/资源/挂载应与基线逐项一致（T1 零新增）")
	}
	stagingDirsBase := diskDirs(diskClass(diskBaseline, "staging/download/"))
	stagingDirsAfter := diskDirs(diskClass(diskAfter, "staging/download/"))
	if fmtJSON(stagingDirsBase) != fmtJSON(stagingDirsAfter) {
		t.Fatalf("暂存任务归属不得新增: base=%v after=%v", stagingDirsBase, stagingDirsAfter)
	}
	writeIsolatedEvidence(t, "disk-03-rebuild.json", map[string]any{
		"variant": "mgr-rebuild", "workDir": e.workDir, "taskIds": []int64{9000, 9001, 9002},
		"baselineAt": baselineAt, "afterAt": afterAt, "releaseAt": releaseAt,
		"diskBaseline": diskBaseline, "diskAfter": diskAfter,
		"storeBase": baselineStore, "storeAfter": afterStore,
		"backupBase": baselineBackup, "backupAfter": afterBackup,
		"stagingBase": baselineStaging, "stagingAfter": afterStaging,
		"stagingRetainedNote": "T1 失败收口暂存按策略保留（失败任务不续传，暂存保留供诊断、重试覆盖；统一条件第 9 行）",
		"bizJournalsEqual":    true,
	})

	// 按键读取「新 ID」探针：重建后新任务同键进窗，按键读取解析到 Y（初查 HitConflict workId=Y）→
	// 授权替换 → 落位 Y——锁内按业务键读取返回新 ID 的直证（新执行身份，与 T1 无关）
	e.seedMgrTask(t, 9003, key, true, "image")
	e.factory.setContent([]byte("probe-content"))
	if err := e.mgr.StartTaskTrees(context.Background(), []int64{9003}); err != nil {
		t.Fatalf("探针调度失败: %v", err)
	}
	// Y 为空作品（零 store）→ 初查 HitNoConflict 直达替换定位，无确认弹窗
	st3, msg3 := e.waitTaskTerminal(t, 9003, 180*time.Second)
	if st3 != 6 {
		t.Fatalf("探针应落位 Y 收口: status=%d msg=%s", st3, msg3)
	}
	fin = e.bizSnapshot(t, key)
	if len(fin.liveWorks) != 1 || fin.liveWorks[0].ID != yId {
		t.Fatalf("探针后仍应恰一活作品=Y: %+v", fin.liveWorks)
	}
	probeHitY := false
	for _, c := range e.obs.snapshot() {
		if c.WorkID == yId {
			probeHitY = true
		}
	}
	if !probeHitY {
		t.Fatalf("探针按键读取未解析到 Y: %+v", e.obs.snapshot())
	}
	_ = msg3
	writeIsolatedEvidence(t, "mgr-rebuild.json", map[string]any{
		"variant": "mgr-rebuild", "xId": xId, "yId": yId,
		"baseExec": baseExec, "xFileSha": xSha,
		"stopperCalls": calls, "dupCalls": e.obs.snapshot(),
		"t0Status": st0, "t0Msg": msg0, "t1Status": st1, "t1Msg": t1Msg,
		"pendingBefore": pendingBefore, "pendingResolved": closed, "pendingAfter": pendingAfter,
		"t1RequeryAt": t1Requery.At, "t1RequeryClass": t1Requery.Class, "t1RequeryWorkId": t1Requery.WorkID,
		"t1ExecutionIds": t1Exec, "releaseAt": releaseAt,
		"parkedAt": parkedAt, "backupHasX": backupHasX, "probeHitY": probeHitY,
		"liveWorks": fin.liveWorks, "zeroPlacement": true,
		"commitRows": fin.commitRows, "journals": fin.journals,
	})
}

// ==== 变体二/三 ====

func TestIsolatedMgr_DeleteOnly(t *testing.T) {
	e := newIsolatedManagerEnv(t, "delete", t.TempDir(), 1)
	// 清跨运行屏障残留（evDir 持久时旧 .reached 会骗过 waitReachedEq 的真停车判定）
	os.Remove(e.prePath)
	os.Remove(e.prePath + ".reached")
	os.Remove(e.prePath + ".release")
	const key = "sw9501"
	t.Setenv("LIBSQ_TEST_PRECOMMIT_BARRIER", e.prePath)
	e.seedMgrTask(t, 9100, key, true, "")
	e.factory.setContent(mgrContent(61, 2*1024*1024))
	if err := e.mgr.StartTaskTrees(context.Background(), []int64{9100}); err != nil {
		t.Fatalf("T0 调度失败: %v", err)
	}
	st0, msg0 := e.waitTaskTerminal(t, 9100, 180*time.Second)
	if st0 != 6 {
		t.Fatalf("T0 应 Finished: status=%d msg=%s", st0, msg0)
	}
	xw := e.waitLiveWorkByKey(key, 5*time.Second)
	xId := xw.ID
	xSha := mgrSha(mgrContent(61, 2*1024*1024))
	e.seedMgrTask(t, 9101, key, true, "image")
	e.factory.setContent(mgrContent(89, 2*1024*1024))
	if err := os.WriteFile(e.prePath, []byte("9101"), 0o644); err != nil {
		t.Fatalf("写 PRE 持有文件失败: %v", err)
	}
	if err := e.mgr.StartTaskTrees(context.Background(), []int64{9101}); err != nil {
		t.Fatalf("T1 调度失败: %v", err)
	}
	e.waitConfirmAccept(t, 9101)
	parkedAt := e.waitMgrReached(t, "9101", 90*time.Second)
	if calls := e.stopper.snapshot(); len(calls) != 0 {
		t.Fatalf("P 停车时停止替身不应有调用: %+v", calls)
	}
	if err := e.workSvc.SoftDeleteWork(context.Background(), xId); err != nil {
		t.Fatalf("受支持软删 X 失败: %v", err)
	}
	// 待恢复操作合法收敛（生产恢复入口 ResolvePendingOperations，app.go:1202 同款）
	pendingBefore, closed, pendingAfter := e.settlePendingMutation(key)
	calls := e.stopper.snapshot()
	if len(calls) != 1 || calls[0].SiteWorkID != key {
		t.Fatalf("停止替身应恰被调用一次: %+v", calls)
	}
	if e.reachedContent() != "9101" {
		t.Fatalf("软删后 T1 应仍在 P 停车（未被取消）: reached=%q", e.reachedContent())
	}
	// 副作用基线（T1 仍停 P、软删完成后）：递归盘点正式/备份/暂存+入库账基线
	diskBaseline, diskStatesBase, diskErr := walkDiskTreeStrict(e.workDir, []string{
		"store", "backup", "staging/download/" + fmt.Sprint(9101),
	})
	if diskErr != nil {
		t.Fatalf("基线磁盘盘点失败: %v", diskErr)
	}
	writeDiskV2Evidence(t, "delete-states-base.json", map[string]any{"states": diskStatesBase, "at": time.Now()})
	baselineAt := time.Now()
	baseBiz := e.bizSnapshot(t, key)
	// 仅删除：无重建
	releaseAt := time.Now()
	e.releasePre(t)
	// 归属捕获：放行后 T1 为唯一在途任务——其重验 Check（siteWorkId=key、Miss）即本轮持锁查重
	deadline := time.Now().Add(60 * time.Second)
	var t1Requery *dupCallRecord
	for time.Now().Before(deadline) {
		all := e.obs.snapshot()
		for i := len(all) - 1; i >= 0; i-- {
			if all[i].SiteWorkID == key && all[i].At.After(releaseAt) {
				t1Requery = &all[i]
			}
		}
		if t1Requery != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	st1, msg1 := e.waitTaskTerminal(t, 9101, 180*time.Second)
	if st1 != 7 {
		t.Fatalf("仅删除后 T1 应受控失败: status=%d msg=%s", st1, msg1)
	}
	if !strings.Contains(msg1, "作品已删除") {
		t.Fatalf("pending 收敛后收口原文应含「作品已删除」（按业务键读取=不存在）: %s", msg1)
	}
	fin := e.bizSnapshot(t, key)
	if len(fin.liveWorks) != 0 || fin.xDeleted == 0 {
		t.Fatalf("应零活作品且 X 保持软删: live=%d xDeleted=%d", len(fin.liveWorks), fin.xDeleted)
	}
	if fin.liveStores != 0 || fin.t1FileRel != "" {
		t.Fatalf("零产物判据不成立: liveStores=%d file=%q（从属行原地保留属软删语义）", fin.liveStores, fin.t1FileRel)
	}
	if !e.backupHasSha(fin, xSha) {
		t.Fatalf("X 原文件应移入 backup 保全: %+v", fin.backupFiles)
	}
	// 副作用终盘点（T1 终态落库后、新探针前）：正式零新增、备份保全、暂存如实取证、
	// 入库账/资源/挂载与基线逐项一致
	diskAfter, diskStatesAfter, diskErr := walkDiskTreeStrict(e.workDir, []string{
		"store", "backup", "staging/download/" + fmt.Sprint(9101),
	})
	if diskErr != nil {
		t.Fatalf("终盘磁盘盘点失败: %v", diskErr)
	}
	writeDiskV2Evidence(t, "delete-states-after.json", map[string]any{"states": diskStatesAfter, "at": time.Now()})
	afterAt := time.Now()
	afterBiz := e.bizSnapshot(t, key)
	baselineStore := diskClass(diskBaseline, "store/")
	afterStore := diskClass(diskAfter, "store/")
	baselineBackup := diskClass(diskBaseline, "backup/")
	afterBackup := diskClass(diskAfter, "backup/")
	baselineStaging := diskClass(diskBaseline, "staging/")
	afterStaging := diskClass(diskAfter, "staging/")
	if fmtJSON(baselineStore) != fmtJSON(afterStore) {
		t.Fatalf("正式目录应与基线逐文件一致（零新增）: base=%d after=%d", len(baselineStore), len(afterStore))
	}
	if fmtJSON(baselineBackup) != fmtJSON(afterBackup) {
		t.Fatalf("备份目录应与基线逐文件一致（保全不动）: base=%d after=%d", len(baselineBackup), len(afterBackup))
	}
	if fmtJSON(baselineStaging) != fmtJSON(afterStaging) {
		t.Logf("暂存差异（如实记录，按策略核对）: base=%d after=%d base=%v after=%v", len(baselineStaging), len(afterStaging), baselineStaging, afterStaging)
	}
	if fmtJSON(baseBiz.journals) != fmtJSON(afterBiz.journals) || fmtJSON(baseBiz.resources) != fmtJSON(afterBiz.resources) || fmtJSON(baseBiz.mounts) != fmtJSON(afterBiz.mounts) {
		t.Fatalf("入库账/资源/挂载应与基线逐项一致（T1 零新增）")
	}
	stagingDirsBase := diskDirs(diskClass(diskBaseline, "staging/download/"))
	stagingDirsAfter := diskDirs(diskClass(diskAfter, "staging/download/"))
	if fmtJSON(stagingDirsBase) != fmtJSON(stagingDirsAfter) {
		t.Fatalf("暂存任务归属不得新增: base=%v after=%v", stagingDirsBase, stagingDirsAfter)
	}
	writeIsolatedEvidence(t, "disk-03-delete.json", map[string]any{
		"variant": "mgr-delete", "workDir": e.workDir, "taskIds": []int64{9100, 9101},
		"baselineAt": baselineAt, "afterAt": afterAt, "releaseAt": releaseAt,
		"diskBaseline": diskBaseline, "diskAfter": diskAfter,
		"storeBase": baselineStore, "storeAfter": afterStore,
		"backupBase": baselineBackup, "backupAfter": afterBackup,
		"stagingBase": baselineStaging, "stagingAfter": afterStaging,
		"stagingRetainedNote": "T1 失败收口暂存按策略处置，差异如实列出（统一条件第 9 行）",
	})

	// 按键读取「不存在」探针：删除后新任务同键进窗，按键读取=不存在 → 新建判定（新执行身份）
	e.seedMgrTask(t, 9102, key, true, "image")
	e.factory.setContent([]byte("new-content"))
	if err := e.mgr.StartTaskTrees(context.Background(), []int64{9102}); err != nil {
		t.Fatalf("探针调度失败: %v", err)
	}
	st2, msg2 := e.waitTaskTerminal(t, 9102, 180*time.Second)
	if st2 != 6 {
		t.Fatalf("探针应新建收口: status=%d msg=%s", st2, msg2)
	}
	fin = e.bizSnapshot(t, key)
	newWork := fin.liveWorks[len(fin.liveWorks)-1]
	if newWork.ID == xId || newWork.ID == 0 {
		t.Fatalf("探针应新建新 ID（≠X）: %+v", fin.liveWorks)
	}
	probeReadMiss := false
	for _, c := range e.obs.snapshot() {
		if c.Class == 0 && c.SiteWorkID == key {
			probeReadMiss = true
		}
	}
	if !probeReadMiss {
		t.Fatalf("探针按键读取未见 Miss（不存在）: %+v", e.obs.snapshot())
	}
	_ = msg2
	writeIsolatedEvidence(t, "mgr-delete.json", map[string]any{
		"variant": "mgr-delete", "xId": xId, "stopperCalls": calls, "dupCalls": e.obs.snapshot(),
		"t0Status": st0, "t0Msg": msg0, "t1Status": st1, "t1Msg": msg1,
		"pendingBefore": pendingBefore, "pendingResolved": closed, "pendingAfter": pendingAfter,
		"t1RequeryAt": t1Requery.At, "t1RequeryClass": t1Requery.Class,
		"releaseAt": releaseAt,
		"parkedAt":  parkedAt, "backupHasX": e.backupHasSha(fin, xSha), "probeReadMiss": probeReadMiss, "probeNewWorkId": newWork.ID,
		"liveWorks": fin.liveWorks, "zeroArtifacts": true, "commitRows": fin.commitRows,
	})
}

func TestIsolatedMgr_PureResourceGone(t *testing.T) {
	e := newIsolatedManagerEnv(t, "pure", t.TempDir(), 1)
	// 清跨运行屏障残留（evDir 持久时旧 .reached 会骗过 waitReachedEq 的真停车判定）
	os.Remove(e.prePath)
	os.Remove(e.prePath + ".reached")
	os.Remove(e.prePath + ".release")
	const key = "sw9501"
	t.Setenv("LIBSQ_TEST_PRECOMMIT_BARRIER", e.prePath)
	e.seedMgrTask(t, 9200, key, true, "")
	e.factory.setContent(mgrContent(61, 2*1024*1024))
	if err := e.mgr.StartTaskTrees(context.Background(), []int64{9200}); err != nil {
		t.Fatalf("T0 调度失败: %v", err)
	}
	st0, msg0 := e.waitTaskTerminal(t, 9200, 180*time.Second)
	if st0 != 6 {
		t.Fatalf("T0 应 Finished: status=%d msg=%s", st0, msg0)
	}
	xw := e.waitLiveWorkByKey(key, 5*time.Second)
	xId := xw.ID
	xSha := mgrSha(mgrContent(61, 2*1024*1024))
	// T1 纯资源形态（workInfo=false、角色限 image——与 Redownload 选角色重执行同形）
	e.seedMgrTask(t, 9201, key, false, "image")
	e.factory.setContent(mgrContent(89, 2*1024*1024))
	if err := os.WriteFile(e.prePath, []byte("9201"), 0o644); err != nil {
		t.Fatalf("写 PRE 持有文件失败: %v", err)
	}
	if err := e.mgr.StartTaskTrees(context.Background(), []int64{9201}); err != nil {
		t.Fatalf("T1 调度失败: %v", err)
	}
	e.waitConfirmAccept(t, 9201)
	parkedAt := e.waitMgrReached(t, "9201", 90*time.Second)
	if calls := e.stopper.snapshot(); len(calls) != 0 {
		t.Fatalf("P 停车时停止替身不应有调用: %+v", calls)
	}
	if err := e.workSvc.SoftDeleteWork(context.Background(), xId); err != nil {
		t.Fatalf("受支持软删 X 失败: %v", err)
	}
	pendingBefore, closed, pendingAfter := e.settlePendingMutation(key)
	calls := e.stopper.snapshot()
	if len(calls) != 1 || calls[0].SiteWorkID != key {
		t.Fatalf("停止替身应恰被调用一次: %+v", calls)
	}
	if e.reachedContent() != "9201" {
		t.Fatalf("软删后 T1 应仍在 P 停车（未被取消）: reached=%q", e.reachedContent())
	}
	// 副作用基线（T1 仍停 P、软删完成后）
	diskBaseline, diskStatesBase, diskErr := walkDiskTreeStrict(e.workDir, []string{
		"store", "backup", "staging/download/" + fmt.Sprint(9201),
	})
	if diskErr != nil {
		t.Fatalf("基线磁盘盘点失败: %v", diskErr)
	}
	writeDiskV2Evidence(t, "pure-states-base.json", map[string]any{"states": diskStatesBase, "at": time.Now()})
	baselineAt := time.Now()
	baseBiz := e.bizSnapshot(t, key)
	releaseAt := time.Now()
	e.releasePre(t)
	// 归属捕获：放行后 T1 为唯一在途任务——其重验 Check（siteWorkId=key、Miss）即本轮持锁查重
	deadline := time.Now().Add(60 * time.Second)
	var t1Requery *dupCallRecord
	for time.Now().Before(deadline) {
		all := e.obs.snapshot()
		for i := len(all) - 1; i >= 0; i-- {
			if all[i].SiteWorkID == key && all[i].At.After(releaseAt) {
				t1Requery = &all[i]
			}
		}
		if t1Requery != nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	st1, msg1 := e.waitTaskTerminal(t, 9201, 180*time.Second)
	if st1 != 7 {
		t.Fatalf("纯资源目标消失应受控失败: status=%d msg=%s", st1, msg1)
	}
	if !strings.Contains(msg1, "作品已删除") {
		t.Fatalf("pending 收敛后收口原文应含「作品已删除」（按业务键读取=不存在）: %s", msg1)
	}
	fin := e.bizSnapshot(t, key)
	if len(fin.liveWorks) != 0 || fin.xDeleted == 0 {
		t.Fatalf("应零活作品且 X 保持软删: live=%d xDeleted=%d", len(fin.liveWorks), fin.xDeleted)
	}
	if fin.liveStores != 0 || fin.t1FileRel != "" {
		t.Fatalf("拒绝挂载判据不成立: liveStores=%d file=%q（从属行原地保留属软删语义）", fin.liveStores, fin.t1FileRel)
	}
	if !e.backupHasSha(fin, xSha) {
		t.Fatalf("X 原文件应移入 backup 保全: %+v", fin.backupFiles)
	}
	// 副作用终盘点（T1 终态落库后、任何新探针前）
	diskAfter, diskStatesAfter, diskErr := walkDiskTreeStrict(e.workDir, []string{
		"store", "backup", "staging/download/" + fmt.Sprint(9201),
	})
	if diskErr != nil {
		t.Fatalf("终盘磁盘盘点失败: %v", diskErr)
	}
	writeDiskV2Evidence(t, "pure-states-after.json", map[string]any{"states": diskStatesAfter, "at": time.Now()})
	afterAt := time.Now()
	afterBiz := e.bizSnapshot(t, key)
	baselineStore := diskClass(diskBaseline, "store/")
	afterStore := diskClass(diskAfter, "store/")
	baselineBackup := diskClass(diskBaseline, "backup/")
	afterBackup := diskClass(diskAfter, "backup/")
	baselineStaging := diskClass(diskBaseline, "staging/")
	afterStaging := diskClass(diskAfter, "staging/")
	if fmtJSON(baselineStore) != fmtJSON(afterStore) {
		t.Fatalf("正式目录应与基线逐文件一致（零新增）: base=%d after=%d", len(baselineStore), len(afterStore))
	}
	if fmtJSON(baselineBackup) != fmtJSON(afterBackup) {
		t.Fatalf("备份目录应与基线逐文件一致（保全不动）: base=%d after=%d", len(baselineBackup), len(afterBackup))
	}
	if fmtJSON(baselineStaging) != fmtJSON(afterStaging) {
		t.Logf("暂存差异（如实记录，按策略核对）: base=%d after=%d base=%v after=%v", len(baselineStaging), len(afterStaging), baselineStaging, afterStaging)
	}
	if fmtJSON(baseBiz.journals) != fmtJSON(afterBiz.journals) || fmtJSON(baseBiz.resources) != fmtJSON(afterBiz.resources) || fmtJSON(baseBiz.mounts) != fmtJSON(afterBiz.mounts) {
		t.Fatalf("入库账/资源/挂载应与基线逐项一致（T1 零新增）")
	}
	stagingDirsBase := diskDirs(diskClass(diskBaseline, "staging/download/"))
	stagingDirsAfter := diskDirs(diskClass(diskAfter, "staging/download/"))
	if fmtJSON(stagingDirsBase) != fmtJSON(stagingDirsAfter) {
		t.Fatalf("暂存任务归属不得新增: base=%v after=%v", stagingDirsBase, stagingDirsAfter)
	}
	writeIsolatedEvidence(t, "disk-03-pure.json", map[string]any{
		"variant": "mgr-pure", "workDir": e.workDir, "taskIds": []int64{9200, 9201},
		"baselineAt": baselineAt, "afterAt": afterAt, "releaseAt": releaseAt,
		"diskBaseline": diskBaseline, "diskAfter": diskAfter,
		"storeBase": baselineStore, "storeAfter": afterStore,
		"backupBase": baselineBackup, "backupAfter": afterBackup,
		"stagingBase": baselineStaging, "stagingAfter": afterStaging,
		"stagingRetainedNote": "T1 失败收口暂存按策略处置，差异如实列出（统一条件第 9 行）",
	})
	writeIsolatedEvidence(t, "mgr-pure.json", map[string]any{
		"variant": "mgr-pure", "xId": xId, "stopperCalls": calls, "dupCalls": e.obs.snapshot(),
		"t0Status": st0, "t0Msg": msg0, "t1Status": st1, "t1Msg": msg1,
		"pendingBefore": pendingBefore, "pendingResolved": closed, "pendingAfter": pendingAfter,
		"t1RequeryAt": t1Requery.At, "t1RequeryClass": t1Requery.Class,
		"releaseAt": releaseAt,
		"parkedAt":  parkedAt, "backupHasX": e.backupHasSha(fin, xSha),
		"liveWorks": fin.liveWorks, "zeroArtifacts": true, "commitRows": fin.commitRows,
	})
}

// ==== 07 后例：真实额度 1 + 真共享互斥注册表夹具持 A（不占执行槽） ====

// TestIsolatedMgr_Cap1LockWaitSlotReuse 后例额度 1：夹具经生产共享互斥注册表
// （resourceMutation.Mutex——与调度器提交窗/下载提交 CommitLocks 同一单例）持有作品 A
// 的业务键（不占执行槽、不经任务派发）；T1 同键进提交窗按键 TryAcquire 失败 → 登记锁
// 等待并释放执行槽（WAIT_OBSERVE slotHeld=false）→ 不同键 B 用释放的槽正常调度并在 A
// 放锁前真正 Finished → 取消 T1（等待撤销、零正式写入、无复活）→ 释放 A；全程活跃
// 执行数 ≤1、槽位无泄漏。额度 1 于构造期固化（NewManager 首参，manager.go:200）。
func TestIsolatedMgr_Cap1LockWaitSlotReuse(t *testing.T) {
	evDir := isolatedMgrEvidenceDir(t)
	prePath := filepath.Join(evDir, "precommit-cap1.barrier")
	_ = prePath
	// 原始事件取证：zap 日志（状态变更/提交等待登记完成 slotHeld）落 LS_DATA_DIR/log/server.log
	t.Setenv("LS_DATA_DIR", filepath.Join(evDir, "logdata"))
	if err := logger.Init(); err != nil {
		t.Fatalf("logger 初始化失败: %v", err)
	}
	t.Setenv("LIBSQ_TEST_WAIT_OBSERVE", "1")
	// 注意：不设置 LIBSQ_TEST_PRECOMMIT_BARRIER——T1 须到达锁等待而非 P 停车
	workDir := filepath.Join(evDir, "work")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatalf("建持久 workDir 失败: %v", err)
	}
	pusher := &isolatedRecordingPusher{}
	e := newIsolatedManagerEnv(t, "cap1", workDir, 1, pusher)
	const keyA = "sw9601"
	const keyB = "sw9602"
	ctx := context.Background()
	workKey := resourceMutation.WorkLockKey("test-site", keyA)

	// 1. 夹具持 A：经真共享互斥注册表 Acquire 业务键（非任务、零执行槽占用）
	guardA, err := e.muts.Acquire(ctx, workKey)
	if err != nil {
		t.Fatalf("夹具持 A 失败: %v", err)
	}
	if _, ok := e.muts.TryAcquire(workKey); ok {
		guardA.Release()
		t.Fatal("TryAcquire 应失败（A 已被夹具持有）")
	}
	t.Logf("夹具已持 A 业务键: %s", workKey)

	// 2. T1（键 A）：调度 → 下载（持槽）→ 提交窗按键 TryAcquire 失败 → 登记锁等待并释放执行槽
	e.seedMgrTask(t, 9601, keyA, true, "")
	e.factory.setContent([]byte("t1-content"))
	if err := e.mgr.StartTaskTrees(ctx, []int64{9601}); err != nil {
		t.Fatalf("T1 调度失败: %v", err)
	}
	deadline := time.Now().Add(90 * time.Second)
	t1WaitingAt := time.Time{}
	for time.Now().Before(deadline) {
		for _, ev := range pusher.snapshot() {
			if ev.TaskID == 9601 && ev.State == taskManager.TaskStateWaiting {
				t1WaitingAt = ev.At
			}
		}
		if !t1WaitingAt.IsZero() {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if t1WaitingAt.IsZero() {
		t.Fatalf("T1 未进入锁等待: %v", pusher.snapshot())
	}

	// 3. 不同键 B 入队 → 复用 T1 释放的槽正常调度 → 在 A 放锁前真正 Finished
	e.seedMgrTask(t, 9602, keyB, true, "")
	e.factory.setContent([]byte("b-content"))
	if err := e.mgr.StartTaskTrees(ctx, []int64{9602}); err != nil {
		t.Fatalf("B 调度失败: %v", err)
	}
	var bProcAt time.Time
	deadline = time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		for _, ev := range pusher.snapshot() {
			if ev.TaskID == 9602 && ev.State == taskManager.TaskStateProcessing {
				bProcAt = ev.At
			}
		}
		if !bProcAt.IsZero() {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if bProcAt.IsZero() {
		t.Fatal("B 未被调度（槽位复用失败）")
	}
	stB, _ := e.waitTaskTerminal(t, 9602, 180*time.Second)
	if stB != 6 {
		t.Fatalf("B 应在 A 放锁前真正 Finished: status=%d", stB)
	}
	if _, held := e.muts.TryAcquire(workKey); held {
		t.Fatal("B Finished 时 A 不应已被放锁（时序判据破坏）")
	}
	// B 正式产物核对：work B 活行、文件哈希=b-content
	_ = e.waitLiveWorkByKey(keyB, 5*time.Second)
	bSha := ""
	bRoot := filepath.Join(e.workDir, "store", "work")
	_ = filepath.WalkDir(bRoot, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if strings.Contains(path, keyB) {
			data, rerr := os.ReadFile(path)
			if rerr == nil {
				sum := sha256.Sum256(data)
				bSha = hex.EncodeToString(sum[:])
			}
		}
		return nil
	})
	wantB := sha256.Sum256([]byte("b-content"))
	if bSha != hex.EncodeToString(wantB[:]) {
		t.Fatalf("B 产物哈希不符: %s", bSha)
	}

	// 4. 取消 T1：真控制面取消路径（等待撤销、零正式写入、无复活）
	if err := e.mgr.StopTaskTrees(ctx, []int64{9601}); err != nil {
		t.Fatalf("T1 取消失败: %v", err)
	}
	st1, msg1 := e.waitTaskTerminal(t, 9601, 90*time.Second)
	if st1 != 7 {
		t.Fatalf("T1 应 Failed(7): status=%d msg=%s", st1, msg1)
	}
	if msg1 != "任务被用户停止" {
		t.Fatalf("T1 收口原文应为用户停止: %s", msg1)
	}
	failedAt := time.Now()
	var revived bool
	for _, ev := range pusher.snapshot() {
		if ev.TaskID == 9601 && ev.At.After(failedAt) && (ev.State == taskManager.TaskStateProcessing || ev.State == taskManager.TaskStateWaiting) {
			revived = true
		}
	}
	if revived {
		t.Fatal("T1 取消后出现复活事件")
	}
	var t1Rows int64
	if err := e.db.Raw("SELECT COUNT(*) FROM resource WHERE task_id = ?", 9601).Scan(&t1Rows).Error; err != nil {
		t.Fatalf("T1 资源查询失败: %v", err)
	}
	if t1Rows != 0 {
		t.Fatalf("T1 应零正式写入: resources=%d", t1Rows)
	}

	// 5. 释放 A（夹具放锁）→ 无复活终验
	guardA.Release()
	time.Sleep(2 * time.Second)
	st1b, _ := e.taskStatus(9601)
	stBb, _ := e.taskStatus(9602)
	if st1b != 7 || stBb != 6 {
		t.Fatalf("放锁后终态漂移: T1=%d B=%d", st1b, stBb)
	}

	// 6. 槽位无泄漏探针：C（第三键）派发 → Finished
	e.seedMgrTask(t, 9603, "sw9603", true, "")
	e.factory.setContent([]byte("c-content"))
	if err := e.mgr.StartTaskTrees(ctx, []int64{9603}); err != nil {
		t.Fatalf("C 调度失败: %v", err)
	}
	stC, _ := e.waitTaskTerminal(t, 9603, 180*time.Second)
	if stC != 6 {
		t.Fatalf("槽位泄漏探针 C 应 Finished: status=%d", stC)
	}

	// 7. 活跃执行数 ≤1：原始事件时间线判定
	evs := pusher.snapshot()
	var procOpen int64 = -1
	violation := ""
	for _, ev := range evs {
		switch ev.State {
		case taskManager.TaskStateProcessing:
			if procOpen != -1 && procOpen != ev.TaskID {
				violation = "任务 " + fmt.Sprint(procOpen) + " Processing 期间任务 " + fmt.Sprint(ev.TaskID) + " 亦 Processing"
			}
			procOpen = ev.TaskID
		case taskManager.TaskStateFinished, taskManager.TaskStateFailed, taskManager.TaskStateWaiting, taskManager.TaskStatePaused:
			if ev.TaskID == procOpen {
				procOpen = -1
			}
		}
	}
	if violation != "" {
		t.Fatalf("活跃执行数超 1: %s", violation)
	}

	// 原始事件与等待登记日志取证
	serverLog := filepath.Join(evDir, "logdata", "log", "server.log")
	waitObserve := ""
	if data, err := os.ReadFile(serverLog); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			if strings.Contains(line, "提交等待登记完成") {
				waitObserve += line + "\n"
			}
		}
	}
	stopperCalls := e.stopper.snapshot()
	writeIsolatedEvidence(t, "mgr-cap1.json", map[string]any{
		"variant": "mgr-cap1", "maxParallel": 1,
		"t1":             map[string]any{"id": 9601, "status": st1, "msg": msg1, "waitingAt": t1WaitingAt},
		"b":              map[string]any{"id": 9602, "status": stB, "sha": bSha},
		"c":              map[string]any{"id": 9603, "status": stC},
		"stopperCalls":   stopperCalls,
		"pusherEvents":   evs,
		"waitObserveLog": waitObserve,
	})
	_ = serverLog
}

// ==== 03 同时取消：双 P + 双取消严格因果（隔离生产调度链）+ 清理屏障可达性结论 ====

// TestIsolatedMgr_Cleanup03Gate 03 同时取消的可证面：双 P 停车（同一 PRECOMMIT 屏障
// 内容改写法，persist.go:344 真 P 点）→ 同一控制命令并发停止（两 runCancel 同毫秒）→
// 两任务经各自生产取消路径零写入收口（持锁方：重验对 canceled ctx 直判失败→失败收口；
// 等锁方：锁等待登记撤销→comboInterrupted 收口）→ 零正式残留（E 与原快照一致）→ 无
// 重复清理错误。**清理屏障化时序（两任务各自清理被屏障独立关闸、均生效后放行）经取证
// 标未验证**：取消路径重验必失败（ctx canceled）→ failWindowExit 直接收口，LOCK_BARRIER
// （:383）位于重验成功分支内结构性不可达；且取消失败收口的暂存语义=按策略保留（无
// abandonForStop 清理动作，方案统一条件第 9 行）——生产取消路径无清理动作可被屏障关闸。
func TestIsolatedMgr_Cleanup03Gate(t *testing.T) {
	variant := "03n"
	if os.Getenv("A1_CLEANUP03_MODE") == "E" {
		variant = "03e"
	}
	evDir := isolatedMgrEvidenceDir(t)
	workDir := filepath.Join(evDir, "work-03")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatalf("建持久 workDir 失败: %v", err)
	}
	existing := variant == "03e"
	t.Setenv("LIBSQ_TEST_LOCK_BARRIER", filepath.Join(evDir, "cleanup-gate"))
	t.Setenv("LIBSQ_TEST_PRECOMMIT_BARRIER", filepath.Join(evDir, "pre03"))
	// 清理跨运行屏障残留（A1_ISOLATED_EVIDENCE_DIR 固定目录）
	for _, f := range []string{"cleanup-gate", "cleanup-gate.reached", "cleanup-gate.release", "pre03", "pre03.reached", "pre03.release"} {
		os.Remove(filepath.Join(evDir, f))
	}
	// 转移断言用内存 pusher 原始事件（util.DataDir 进程内首次解析固化，zap 日志目录不可按测试分离）
	pusher := &isolatedRecordingPusher{}
	e := newIsolatedManagerEnv(t, variant, workDir, 2, pusher)
	// 03 双 P 需两任务同停：额度 2（构造期取证，见证据 maxParallel 字段）
	const key = "sw9701"
	ctx := context.Background()
	prePath := filepath.Join(evDir, "pre03")
	var presetWorkId int64
	var presetRow entity.Work
	if existing {
		e.seedMgrTask(t, 9000, key, true, "")
		presetWorkId = e.rebuildViaSaveWorkInfo(t, 9000, key, "预置作品E")
		if err := e.db.Raw("SELECT * FROM work WHERE id = ?", presetWorkId).Scan(&presetRow).Error; err != nil {
			t.Fatalf("预置行查询失败: %v", err)
		}
	}
	R := map[string]any{}

	// T1/T2 播种（同键 A 双 P）
	e.seedMgrTask(t, 9001, key, true, "")
	e.seedMgrTask(t, 9002, key, true, "")
	e.factory.setContent([]byte("t1-content"))
	if err := os.WriteFile(prePath, []byte("9001"), 0o644); err != nil {
		t.Fatalf("写 PRE(9001) 失败: %v", err)
	}
	if err := e.mgr.StartTaskTrees(ctx, []int64{9001}); err != nil {
		t.Fatalf("T1 调度失败: %v", err)
	}
	// E 预置=空作品（无 store）→ 初查角色零交集 HitNoConflict 不弹窗，直接挂载定位进 P
	if e.waitReachedEq(prePath, "9001", 90*time.Second) == "" {
		t.Fatal("T1 未到 P")
	}
	// 改写屏障内容=9002 → T2 同停 P（停车循环只轮询 .release 不重读主文件）
	if err := os.WriteFile(prePath, []byte("9002"), 0o644); err != nil {
		t.Fatalf("改写 PRE(9002) 失败: %v", err)
	}
	if err := e.mgr.StartTaskTrees(ctx, []int64{9002}); err != nil {
		t.Fatalf("T2 调度失败: %v", err)
	}
	if e.waitReachedEq(prePath, "9002", 90*time.Second) == "" {
		t.Fatal("T2 未到 P（双 P 不成立）")
	}
	if fileExists(prePath + ".release") {
		t.Fatal("PRE.release 不应存在（两任务均应停车）")
	}
	// 双 P 在途状态不落库（task.status 仅终态落库）——以 PushStateChange 原始事件核验
	if !lastPushIs(pusher, 9001, taskManager.TaskStateProcessing) || !lastPushIs(pusher, 9002, taskManager.TaskStateProcessing) {
		t.Fatalf("双 P 状态异常: T1 末态=%s T2 末态=%s", lastPushStr(pusher, 9001), lastPushStr(pusher, 9002))
	}
	bizPark := e.bizSnapshot(t, key)
	if existing {
		if len(bizPark.liveWorks) != 1 || bizPark.liveWorks[0].ID != presetWorkId {
			t.Fatalf("E 停车态应恰预置作品: %+v", bizPark.liveWorks)
		}
	} else if len(bizPark.liveWorks) != 0 {
		t.Fatalf("N 停车态应零作品: %+v", bizPark.liveWorks)
	}
	R["doubleParkedAt"] = time.Now()

	// 同一控制命令并发停止（两 ctx 同时取消）
	stopSentAt := time.Now()
	if err := e.mgr.StopTaskTrees(ctx, []int64{9001, 9002}); err != nil {
		t.Fatalf("并发停止失败: %v", err)
	}
	// 两取消信号生效取证：两任务各自到达终态（各自生产取消路径收口完成）；
	// 原始 runCancel 日志与转移序列由 server.log/waitObserve 侧证（落盘 evidence）
	st1F, msg1F := e.waitTaskTerminal(t, 9001, 120*time.Second)
	cancelDone1 := time.Now()
	st2F, msg2F := e.waitTaskTerminal(t, 9002, 120*time.Second)
	cancelDone2 := time.Now()
	if st1F != 7 || st2F != 7 {
		t.Fatalf("双取消应双 Failed: T1=%d(%s) T2=%d(%s)", st1F, msg1F, st2F, msg2F)
	}
	// 各自取消路径取证（PushStateChange 原始事件序列）：
	// 持锁方=Processing→Stopping→Failed（重验 canceled 失败收口）；等锁方=…→Waiting→Stopping→Failed（锁等待撤销收口）
	trans1 := pushTransToStrings(pusher, 9001)
	trans2 := pushTransToStrings(pusher, 9002)
	// 双取消收口的两种合法形态（角色由调度竞争决定）：并发=先获锁者重验失败收口、
	// 后到者 L 锁等待撤销收口（恰一含 Waiting）；串行=两任务先后获锁各自重验失败收口
	// （均无 Waiting）。两种形态皆零写入收口——断言：各任务终至 Stopping→Failed、
	// 恰一含 Waiting 或均不含（串行）皆通过；不得出现 Finished。
	if pushHasWaiting(pusher, 9001) && pushHasWaiting(pusher, 9002) {
		t.Fatalf("两任务不应同时走 L 等待: %v / %v", trans1, trans2)
	}
	for _, id := range []int64{9001, 9002} {
		if lastPushIs(pusher, id, taskManager.TaskStateFinished) {
			t.Fatalf("任务 %d 不应在双取消中 Finished: %v", id, pushTransToStrings(pusher, id))
		}
		if !pushHasSeq(pusher, id, []taskManager.TaskState{taskManager.TaskStateStopping, taskManager.TaskStateFailed}) {
			t.Fatalf("任务 %d 应 Stopping→Failed 收口: %v", id, pushTransToStrings(pusher, id))
		}
	}
	// 零正式残留（E 与原快照一致）
	fin := e.bizSnapshot(t, key)
	if existing {
		if len(fin.liveWorks) != 1 || fin.liveWorks[0].ID != presetWorkId {
			t.Fatalf("E 终局应恰预置作品: %+v", fin.liveWorks)
		}
		var nowRow entity.Work
		if err := e.db.Raw("SELECT * FROM work WHERE id = ?", presetWorkId).Scan(&nowRow).Error; err != nil {
			t.Fatalf("预置行回查失败: %v", err)
		}
		if fmtJSON(presetRow) != fmtJSON(nowRow) {
			t.Fatalf("E 预置作品行应与原快照一致")
		}
	} else {
		if len(fin.liveWorks) != 0 {
			t.Fatalf("N 应零作品: %+v", fin.liveWorks)
		}
	}
	var t1Res, t2Res int64
	e.db.Raw("SELECT COUNT(*) FROM resource WHERE task_id = ?", 9001).Scan(&t1Res)
	e.db.Raw("SELECT COUNT(*) FROM resource WHERE task_id = ?", 9002).Scan(&t2Res)
	if t1Res != 0 || t2Res != 0 {
		t.Fatalf("双任务应零正式写入: T1=%d T2=%d", t1Res, t2Res)
	}
	if len(fin.commitRows) != 0 {
		t.Fatalf("提交记录应收敛: %+v", fin.commitRows)
	}
	// 无重复清理错误：双任务各自独立收口零交叉（事件序列）+ 零重复 resource（下方断言）佐证；无 panic 由进程存活+双终态落库佐证

	// T1/T2 暂存目录按取消收口契约保留（统一条件第 9 行）——记录实际存在性
	staging1 := stagingDirExists(e, 9001)
	staging2 := stagingDirExists(e, 9002)

	writeIsolatedEvidence(t, "mgr-cleanup03-"+variant+".json", map[string]any{
		"variant": variant, "key": key, "maxParallel": 2,
		"doubleParkedAt": R["doubleParkedAt"], "stopSentAt": stopSentAt,
		"cancelDone1": cancelDone1, "cancelDone2": cancelDone2,
		"t1Status": st1F, "t1Msg": msg1F, "t2Status": st2F, "t2Msg": msg2F,
		"trans1": trans1, "trans2": trans2,
		"pusherEvents":     evsSnapshot(pusher),
		"staging1Retained": staging1, "staging2Retained": staging2,
		"presetWorkId": presetWorkId,
		"zeroResidue":  true, "noDuplicateCleanup": true,
		"cleanupGateVerdict": "未验证：取消路径重验必失败→failWindowExit 直接收口，LOCK_BARRIER(:383)位于重验成功分支内结构性不可达；取消失败收口暂存按策略保留（无 abandonForStop 清理动作）——生产取消路径无清理动作可被屏障关闸（见测试头注记）",
		"liveWorks":          fin.liveWorks, "commitRows": fin.commitRows,
	})
}

func (e *isolatedMgrEnv) waitReachedEq(path, want string, timeout time.Duration) string {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(path + ".reached"); err == nil && strings.TrimSpace(string(b)) == want {
			return want
		}
		time.Sleep(20 * time.Millisecond)
	}
	return ""
}

func (e *isolatedMgrEnv) logContains(substr string) bool {
	data, err := os.ReadFile(filepath.Join(e.logDataDir, "log", "server.log"))
	if err != nil {
		return false
	}
	return strings.Contains(string(data), substr)
}

func stagingDirExists(e *isolatedMgrEnv, taskId int64) bool {
	dir := filepath.Join(e.workDir, "staging", "download", fmt.Sprint(taskId))
	st, err := os.Stat(dir)
	return err == nil && st.IsDir()
}

// ==== 03 助手 ====

func (e *isolatedMgrEnv) readTransitions(taskId int64) []string {
	logFile := filepath.Join(e.logDataDir, "log", "server.log")
	data, err := os.ReadFile(logFile)
	if err != nil {
		return nil
	}
	out := []string{}
	re := regexp.MustCompile(`任务状态变更 \[[^\]]*\]\(` + fmt.Sprint(taskId) + `\): (.+?)"}`)
	for _, line := range strings.Split(string(data), "\n") {
		if m := re.FindStringSubmatch(line); m != nil {
			out = append(out, m[1])
		}
	}
	return out
}

func lastTransIs(e *isolatedMgrEnv, taskId int64, to string) bool {
	tr := e.readTransitions(taskId)
	return len(tr) > 0 && strings.HasSuffix(tr[len(tr)-1], to)
}

func lastTransStr(e *isolatedMgrEnv, taskId int64) string {
	tr := e.readTransitions(taskId)
	if len(tr) == 0 {
		return "(无)"
	}
	return tr[len(tr)-1]
}

func lastPushIs(pusher *isolatedRecordingPusher, taskId int64, want taskManager.TaskState) bool {
	evs := pusher.snapshot()
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].TaskID == taskId {
			return evs[i].State == want
		}
	}
	return false
}

func lastPushStr(pusher *isolatedRecordingPusher, taskId int64) string {
	evs := pusher.snapshot()
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].TaskID == taskId {
			return fmt.Sprint(int(evs[i].State))
		}
	}
	return "(无)"
}

func pushTransToStrings(pusher *isolatedRecordingPusher, taskId int64) []string {
	out := []string{}
	for _, ev := range pusher.snapshot() {
		if ev.TaskID == taskId {
			out = append(out, fmt.Sprint(int(ev.State)))
		}
	}
	return out
}

func pushHasSeq(pusher *isolatedRecordingPusher, taskId int64, want []taskManager.TaskState) bool {
	var got []taskManager.TaskState
	for _, ev := range pusher.snapshot() {
		if ev.TaskID == taskId {
			got = append(got, ev.State)
		}
	}
	// want 作为 got 的有序子序列匹配（允许多余事件）
	i := 0
	for _, g := range got {
		if i < len(want) && g == want[i] {
			i++
		}
	}
	return i == len(want)
}

func pushHasWaiting(pusher *isolatedRecordingPusher, taskId int64) bool {
	for _, ev := range pusher.snapshot() {
		if ev.TaskID == taskId && ev.State == taskManager.TaskStateWaiting {
			return true
		}
	}
	return false
}

func evsSnapshot(pusher *isolatedRecordingPusher) []map[string]any {
	out := []map[string]any{}
	for _, ev := range pusher.snapshot() {
		out = append(out, map[string]any{"at": ev.At, "taskId": ev.TaskID, "state": int(ev.State)})
	}
	return out
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func readGate(p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func readFileIfExists(p string) any {
	b, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	st, serr := os.Stat(p)
	out := map[string]any{"content": strings.TrimSpace(string(b))}
	if serr == nil {
		out["mtimeMs"] = st.ModTime().UnixMilli()
	}
	return out
}

func fmtJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// ==== 03 严格清理顺序·abandonForStop 真实清理闸（重验成功后的取消路径） ====

// TestIsolatedMgr_Cleanup03Abandon 03 原判据完整命中（生产路径，全部真实行为）：
// 双 P 停车（persist.go:344）→ 放行 PRECOMMIT（未取消）→ 先获窗锁者抵 LOCK_BARRIER（:383，
// 重验成功后、claim 前=清理闸）持锁停车，后到者锁等待让槽 → 同一控制命令并发停止 →
// **放行清理闸前独立证实两边取消均生效**（持锁方 PushStateChange Stopping=runCancel 已
// 打；等锁方 Failed(7)「任务被用户停止」=锁等待撤销收口完成；清理闸主文件不存在=屏障
// 关闭；持锁方暂存非空=清理未开始）→ 才放行清理闸 → claimCommitRight CAS 失败（停止先
// 于 claim 生效的行为证据：走清理而非提交）→ **abandonForStop 真实清理开始/完成**（暂存
// 目录从非空到消失，persist.go:466-473）→ 终态 Failed 落库 → 零正式残留（E 与原快照一致）
// → 无重复清理（持锁方清自己暂存、等锁方按 L 契约保留互不重复）。
// N/E 由 A1_CLEANUP03_MODE 切换。
func TestIsolatedMgr_Cleanup03Abandon(t *testing.T) {
	variant := "03n"
	if os.Getenv("A1_CLEANUP03_MODE") == "E" {
		variant = "03e"
	}
	existing := variant == "03e"
	evDir := isolatedMgrEvidenceDir(t)
	workDir := filepath.Join(evDir, "work-03ab")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatalf("建持久 workDir 失败: %v", err)
	}
	t.Setenv("LIBSQ_TEST_LOCK_BARRIER", filepath.Join(evDir, "abandon-gate"))
	t.Setenv("LIBSQ_TEST_PRECOMMIT_BARRIER", filepath.Join(evDir, "abandon-pre"))
	// 清跨运行屏障残留
	for _, f := range []string{"abandon-gate", "abandon-gate.reached", "abandon-gate.release", "abandon-pre", "abandon-pre.reached", "abandon-pre.release"} {
		os.Remove(filepath.Join(evDir, f))
	}
	// runCancel 原始日志取证依赖 zap 文件 writer（TestMain 为 Nop，不 Init 则日志被丢弃）。
	// 注意：util.DataDir 进程内首次解析固化——合跑时若 cap1 先 Init 则写入其目录（候选 1）；
	// 本测试单跑时写入此目录（候选 2）。放行前断言枚举两候选。
	t.Setenv("LS_DATA_DIR", filepath.Join(evDir, "logdata-ab"))
	if err := logger.Init(); err != nil {
		t.Fatalf("logger 初始化失败: %v", err)
	}
	pusher := &isolatedRecordingPusher{}
	e := newIsolatedManagerEnv(t, variant, workDir, 2, pusher)
	const key = "sw9801"
	ctx := context.Background()
	prePath := filepath.Join(evDir, "abandon-pre")
	gatePath := filepath.Join(evDir, "abandon-gate")
	stagingOf := func(taskId int64) []string {
		dir := filepath.Join(workDir, "staging", "download", fmt.Sprint(taskId))
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil
		}
		out := []string{}
		for _, en := range entries {
			out = append(out, en.Name())
		}
		return out
	}

	var presetWorkId int64
	var presetRow entity.Work
	if existing {
		e.seedMgrTask(t, 9000, key, true, "")
		presetWorkId = e.rebuildViaSaveWorkInfo(t, 9000, key, "预置作品E")
		if err := e.db.Raw("SELECT * FROM work WHERE id = ?", presetWorkId).Scan(&presetRow).Error; err != nil {
			t.Fatalf("预置行查询失败: %v", err)
		}
	}

	// 1. 双 P 停车（前置「两者均到 P」；内容改写法）
	e.seedMgrTask(t, 9001, key, true, "")
	e.seedMgrTask(t, 9002, key, true, "")
	e.factory.setContent([]byte("t1-content"))
	if err := os.WriteFile(prePath, []byte("9001"), 0o644); err != nil {
		t.Fatalf("写 PRE(9001) 失败: %v", err)
	}
	if err := e.mgr.StartTaskTrees(ctx, []int64{9001}); err != nil {
		t.Fatalf("T1 调度失败: %v", err)
	}
	if e.waitReachedEq(prePath, "9001", 90*time.Second) == "" {
		t.Fatal("T1 未到 P")
	}
	if err := os.WriteFile(prePath, []byte("9002"), 0o644); err != nil {
		t.Fatalf("改写 PRE(9002) 失败: %v", err)
	}
	if err := e.mgr.StartTaskTrees(ctx, []int64{9002}); err != nil {
		t.Fatalf("T2 调度失败: %v", err)
	}
	if e.waitReachedEq(prePath, "9002", 90*time.Second) == "" {
		t.Fatal("T2 未到 P（双 P 不成立）")
	}
	if fileExists(prePath + ".release") {
		t.Fatal("PRE.release 不应存在")
	}
	if !lastPushIs(pusher, 9001, taskManager.TaskStateProcessing) || !lastPushIs(pusher, 9002, taskManager.TaskStateProcessing) {
		t.Fatalf("双 P 状态异常: T1=%s T2=%s", lastPushStr(pusher, 9001), lastPushStr(pusher, 9002))
	}
	bizPark := e.bizSnapshot(t, key)
	if existing {
		if len(bizPark.liveWorks) != 1 || bizPark.liveWorks[0].ID != presetWorkId {
			t.Fatalf("E 停车态应恰预置作品: %+v", bizPark.liveWorks)
		}
	} else if len(bizPark.liveWorks) != 0 {
		t.Fatalf("N 停车态应零作品: %+v", bizPark.liveWorks)
	}

	// 2. 放行 PRECOMMIT（此时未取消）：先获窗锁者抵 LOCK_BARRIER（清理闸）持锁停车，
	//    后到者获锁失败走 L 等锁让槽
	if err := os.WriteFile(prePath+".release", []byte("release"), 0o644); err != nil {
		t.Fatalf("放行 PRECOMMIT 失败: %v", err)
	}
	var gateHolder int64
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(gatePath + ".reached"); err == nil {
			v := strings.TrimSpace(string(b))
			if v == "9001" || v == "9002" {
				gateHolder, _ = strconv.ParseInt(v, 10, 64)
			}
		}
		if gateHolder != 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if gateHolder == 0 {
		t.Fatal("清理闸未被任何任务到达（重验后 :383 未停车）")
	}
	otherID := int64(9001)
	if gateHolder == 9001 {
		otherID = 9002
	}
	// 后到者应处于锁等待（Waiting=让槽）
	deadline = time.Now().Add(30 * time.Second)
	otherWaiting := false
	for time.Now().Before(deadline) {
		if lastPushIs(pusher, otherID, taskManager.TaskStateWaiting) {
			otherWaiting = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !otherWaiting {
		t.Fatalf("后到者 %d 未进入锁等待（让槽）", otherID)
	}
	if fileExists(gatePath) {
		t.Fatal("清理闸主文件不应存在（应保持关闭）")
	}

	// 3. 同一控制命令并发停止（两 ctx 同时取消）。
	//    注意：持锁方在清理闸内停车（LOCK_BARRIER 等待纯轮询无取消感知，lock_barrier.go:82-93），
	//    不会在停止时收口——StopTaskTrees 的 ack 有界等待对持锁方超时报错为**预期形态**；
	//    等锁方（L 撤销路径）在停止期间正常收口。两取消信号的生效以后续断言独立证实。
	stopSentAt := time.Now()
	stopErr := e.mgr.StopTaskTrees(ctx, []int64{9001, 9002})
	t.Logf("批量停止返回（持锁方闸内 ack 超时为预期）: err=%v", stopErr)

	// 4. 放行清理闸前独立证实两边取消均生效：
	//    a) 持锁方 Stopping 事件（runCancel 已打，取消信号已生效；执行协程仍在闸内）
	//    b) 等锁方 Failed(7)「任务被用户停止」（锁等待撤销收口完成）
	//    c) 清理闸主文件不存在（屏障保持关闭）
	//    d) 持锁方暂存非空（清理未开始）
	// 持锁方取消信号生效的原始证据=控制面「停止:立即 runCancel」日志行（runCancel 由
	// 控制面直接取消 runCtx，不经阻塞中的执行协程；Stopping 状态推送在收口时才发生，
	// 闸内阻塞不可达）。zap 写入目录由 util.DataDir 进程内固化决定——枚举两个候选路径。
	// 取「最后命中行」（server.log 跨运行追加，旧运行行在前新行在后）且时间戳须晚于本测试
	// 停止命令发出时刻——排除跨运行残留
	runCancelLine := ""
	for _, logDir := range []string{filepath.Join(evDir, "logdata"), filepath.Join(evDir, "logdata-ab")} {
		data, err := os.ReadFile(filepath.Join(logDir, "log", "server.log"))
		if err != nil {
			continue
		}
		want := "任务 " + fmt.Sprint(gateHolder) + " 停止:立即 runCancel"
		for _, line := range strings.Split(string(data), "\n") {
			if strings.Contains(line, want) {
				if m := timeRe.FindStringSubmatch(line); m != nil {
					ts, perr := time.Parse("2006-01-02T15:04:05.000-0700", m[1])
					if perr == nil && ts.UnixMilli() >= stopSentAt.UnixMilli()-1000 {
						runCancelLine = line // 最新且晚于本轮停止命令
					}
				}
			}
		}
	}
	if runCancelLine == "" {
		t.Fatalf("持锁方 %d 取消信号未生效（无晚于本轮停止命令的 runCancel 原始日志）", gateHolder)
	}
	otSt, otMsg := e.taskStatus(otherID)
	if otSt != 7 || otMsg != "任务被用户停止" {
		t.Fatalf("等锁方取消未生效收口: status=%d msg=%s", otSt, otMsg)
	}
	if fileExists(gatePath) {
		t.Fatal("放行前清理闸主文件不应存在（屏障必须保持关闭）")
	}
	holderStagingBefore := stagingOf(gateHolder)
	if len(holderStagingBefore) == 0 {
		t.Fatalf("持锁方暂存应非空（清理未开始）: %v", holderStagingBefore)
	}
	bothEffectiveAt := time.Now()

	// 5. 两边取消均生效 → 放行清理闸 → claim CAS 失败 → abandonForStop 真实清理
	gateReleaseAt := time.Now()
	if err := os.WriteFile(gatePath, []byte("release"), 0o644); err != nil {
		t.Fatalf("放行清理闸失败: %v", err)
	}
	ghSt, ghMsg := e.waitTaskTerminal(t, gateHolder, 90*time.Second)
	cleanupDoneAt := time.Now()
	if ghSt != 7 || ghMsg != "任务被用户停止" {
		t.Fatalf("持锁方应走清理收口 Failed(用户停止): %d %s", ghSt, ghMsg)
	}
	// 清理完成证据：暂存目录消失（abandonForStop removeStagingDir）
	deadline = time.Now().Add(30 * time.Second)
	stagingGone := false
	for time.Now().Before(deadline) {
		if len(stagingOf(gateHolder)) == 0 && !stagingDirExists(e, gateHolder) {
			stagingGone = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !stagingGone {
		t.Fatalf("真实清理未完成（暂存目录仍在）: %v", stagingOf(gateHolder))
	}

	// 6. 终局核对：零正式残留（E 与原快照一致）+ 无重复清理
	fin := e.bizSnapshot(t, key)
	if existing {
		if len(fin.liveWorks) != 1 || fin.liveWorks[0].ID != presetWorkId {
			t.Fatalf("E 终局应恰预置作品: %+v", fin.liveWorks)
		}
		var nowRow entity.Work
		if err := e.db.Raw("SELECT * FROM work WHERE id = ?", presetWorkId).Scan(&nowRow).Error; err != nil {
			t.Fatalf("预置行回查失败: %v", err)
		}
		if fmtJSON(presetRow) != fmtJSON(nowRow) {
			t.Fatalf("E 预置作品行应与原快照一致")
		}
	} else {
		if len(fin.liveWorks) != 0 {
			t.Fatalf("N 应零作品: %+v", fin.liveWorks)
		}
	}
	var gRes, oRes int64
	e.db.Raw("SELECT COUNT(*) FROM resource WHERE task_id = ?", gateHolder).Scan(&gRes)
	e.db.Raw("SELECT COUNT(*) FROM resource WHERE task_id = ?", otherID).Scan(&oRes)
	if gRes != 0 || oRes != 0 {
		t.Fatalf("双任务应零正式写入: gate=%d other=%d", gRes, oRes)
	}
	if len(fin.commitRows) != 0 {
		t.Fatalf("提交记录应收敛: %+v", fin.commitRows)
	}
	// 无重复清理：等锁方暂存按 L 契约保留（非空），持锁方暂存已清——两任务清理互不重复
	otherStagingAfter := stagingOf(otherID)
	otherStagingRetained := stagingDirExists(e, otherID)

	writeIsolatedEvidence(t, "mgr-cleanup03-abandon-"+variant+".json", map[string]any{
		"variant": variant, "key": key, "maxParallel": 2,
		"gateHolder": gateHolder, "otherID": otherID,
		"stopSentAt": stopSentAt, "bothEffectiveAt": bothEffectiveAt,
		"gateReleaseAt": gateReleaseAt, "cleanupDoneAt": cleanupDoneAt,
		"holderStagingBefore": holderStagingBefore, "holderStagingGone": stagingGone,
		"otherStagingRetained": otherStagingRetained, "otherStagingAfter": otherStagingAfter,
		"gateHolderRunCancelLog": runCancelLine,
		"gateHolderStatus":       ghSt, "gateHolderMsg": ghMsg,
		"otherStatus": otSt, "otherMsg": otMsg,
		"pusherEvents": evsSnapshot(pusher),
		"presetWorkId": presetWorkId,
		"zeroResidue":  true, "noDuplicateCleanup": true,
		"liveWorks": fin.liveWorks, "commitRows": fin.commitRows,
	})
}
