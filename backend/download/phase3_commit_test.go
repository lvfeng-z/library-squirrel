package download

// 阶段 3 提交期自动化证据：两阶段入库（先取流写满关流、再取信息）、作品/资源/挂载与
// 下载提交记录同事务（条件失效整体回滚）、取消零业务残留、纯信息/纯资源/混合三类收口、
// 已有作品在取消时保持原状、提交后副作用顺序。

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/downloadCommit"
	"github.com/library-squirrel/backend/duplicate"
	"github.com/library-squirrel/backend/taskManager"

	"bytes"

	sdkdto "github.com/lvfeng-z/library-squirrel-sdk/dto"
)

// ==== 提交记录/作品事务桩 ====

type fakeCommitRecorder struct {
	registered        bool
	reg               *downloadCommit.RegisterParams
	record            *entity.DownloadCommitJournal
	state             string
	actualWorkID      int64
	markErr           error
	markErrAfterApply error
	inspectErr        error
	registerErr       error
	attachErr         error
	commitCalls       []downloadCommit.CommitParams
	backupOps         []string
	backupPaths       []string
	intents           []int64
	intentPaths       []string
	discardCalls      int
	closeCalls        int
	order             *[]string
	outbox            []downloadCommit.OutboxParams
	outboxInTx        bool
	published         int
	cleanupCreds      []string
}

func (f *fakeCommitRecorder) note(s string) {
	if f.order != nil {
		*f.order = append(*f.order, s)
	}
}

func (f *fakeCommitRecorder) Register(ctx context.Context, p downloadCommit.RegisterParams) (*entity.DownloadCommitJournal, error) {
	if f.registerErr != nil {
		return nil, f.registerErr
	}
	cp := p
	f.reg = &cp
	f.registered = true
	f.state = string(entity.DownloadCommitPending)
	f.record = &entity.DownloadCommitJournal{TaskID: p.TaskID, ExecutionID: p.ExecutionID,
		Mode: string(p.Mode), State: string(entity.DownloadCommitPending)}
	f.note("register")
	return f.record, nil
}

func (f *fakeCommitRecorder) AttachBackupOperations(ctx context.Context, taskID int64, executionID string, opIDs []string, protectPaths []string) error {
	if f.attachErr != nil {
		return f.attachErr
	}
	f.backupOps = append(f.backupOps, opIDs...)
	f.backupPaths = append(f.backupPaths, protectPaths...)
	f.note("attachBackup")
	return nil
}

func (f *fakeCommitRecorder) AttachIngestIntents(ctx context.Context, taskID int64, executionID string, intentIDs []int64, protectPaths []string) error {
	if f.attachErr != nil {
		return f.attachErr
	}
	f.intents = append(f.intents, intentIDs...)
	f.intentPaths = append(f.intentPaths, protectPaths...)
	f.note("attachIntents")
	return nil
}

func (f *fakeCommitRecorder) MarkCommitted(ctx context.Context, p downloadCommit.CommitParams) error {
	if f.markErr != nil {
		return f.markErr
	}
	f.commitCalls = append(f.commitCalls, p)
	f.actualWorkID = p.ActualWorkID
	if p.ResourceID != nil {
		f.record.ResourceID = sql.NullInt64{Int64: *p.ResourceID, Valid: true}
	}
	f.record.ActualWorkID = p.ActualWorkID
	f.record.TargetStatus = p.TargetStatus
	f.state = string(entity.DownloadCommitCommitted)
	f.record.State = f.state
	f.note("markCommitted")
	if f.markErrAfterApply != nil {
		return f.markErrAfterApply
	}
	return nil
}

func (f *fakeCommitRecorder) CheckExecutionAllowed(ctx context.Context, taskID int64) error {
	return nil
}

func (f *fakeCommitRecorder) CheckPathsAllowed(ctx context.Context, relPaths ...string) error {
	return nil
}

func (f *fakeCommitRecorder) Inspect(ctx context.Context, taskID int64, executionID string) (*entity.DownloadCommitJournal, error) {
	if f.inspectErr != nil {
		return nil, f.inspectErr
	}
	if f.record == nil || f.state == "" {
		return nil, downloadCommit.ErrRecordNotFound
	}
	cp := *f.record
	return &cp, nil
}

func (f *fakeCommitRecorder) DiscardPendingAfterCompensation(ctx context.Context, taskID int64, executionID string) error {
	f.discardCalls++
	if f.state != string(entity.DownloadCommitPending) {
		return downloadCommit.ErrInvalidStateTransition
	}
	f.state = ""
	return nil
}

func (f *fakeCommitRecorder) CloseCommittedWithoutTerminal(ctx context.Context, taskID int64, executionID string) error {
	f.closeCalls++
	f.state = ""
	return nil
}

func (f *fakeCommitRecorder) EnqueueOutbox(ctx context.Context, p downloadCommit.OutboxParams) error {
	f.outbox = append(f.outbox, p)
	if ctx.Value(txMarkerKey{}) != nil {
		f.outboxInTx = true
	}
	return nil
}

func (f *fakeCommitRecorder) PublishOutbox(ctx context.Context) downloadCommit.OutboxReport {
	f.published++
	return downloadCommit.OutboxReport{}
}

func (f *fakeCommitRecorder) EnqueueStagingCleanup(ctx context.Context, taskID int64, stagingRel, cause string) error {
	f.cleanupCreds = append(f.cleanupCreds, stagingRel)
	return nil
}

// fakeWorkInfoTx 事务内作品保存 + 提交后副作用桩（记录是否在事务标记内调用与调用顺序）
type fakeWorkInfoTx struct {
	saver       *stubWorkInfoSaver
	txCalls     int
	afterCalls  int
	sawTxMarker bool
	afterWorkID int64
	order       *[]string
}

func (f *fakeWorkInfoTx) SaveWorkInfoTx(ctx context.Context, task *entity.Task, workTask *entity.WorkTask, workResp *sdkdto.WorkResponse) (int64, error) {
	f.txCalls++
	f.sawTxMarker = ctx.Value(txMarkerKey{}) != nil
	if f.order != nil {
		*f.order = append(*f.order, "saveWorkInfoInTx")
	}
	return f.saver.SaveWorkInfo(ctx, task, workTask, workResp)
}

func (f *fakeWorkInfoTx) AfterWorkInfoCommit(workTask *entity.WorkTask, workResp *sdkdto.WorkResponse, workID int64) {
	f.afterCalls++
	f.afterWorkID = workID
	if f.order != nil {
		*f.order = append(*f.order, "afterWorkInfoCommit")
	}
}

// txMarkerKey 事务标记（marksTransactor 注入，验证作品保存在事务内）
type txMarkerKey struct{}

// marksTransactor 在业务事务回调的 ctx 上打标记，并记录事务进入/提交顺序（回滚仍复用
// stubTransactor 的入库快照恢复）。
type marksTransactor struct {
	stubTransactor
	order *[]string
}

// rollbackTransactor 事务桩：错误时同时回滚入库快照与挂载关联记录（模拟业务事务整体回滚）
type rollbackTransactor struct {
	ingestor *stubStoreIngestor
	assoc    *stubResourceStoreWriter
}

func (t rollbackTransactor) ExecInTransaction(ctx context.Context, fn func(ctx context.Context) error) error {
	snap := t.ingestor.snapshot()
	assocLen := len(t.assoc.created)
	err := fn(context.WithValue(ctx, txMarkerKey{}, true))
	if err != nil {
		t.ingestor.restore(snap)
		t.assoc.created = t.assoc.created[:assocLen]
	}
	return err
}

func (t marksTransactor) ExecInTransaction(ctx context.Context, fn func(ctx context.Context) error) error {
	if t.order != nil {
		*t.order = append(*t.order, "beginTx")
	}
	err := t.stubTransactor.ExecInTransaction(context.WithValue(ctx, txMarkerKey{}, true), fn)
	if err == nil && t.order != nil {
		*t.order = append(*t.order, "commitTx")
	}
	return err
}

// cancelOnRead 首读即取消任务上下文并返回取消错误（模拟下载窗口用户停止）
type cancelOnRead struct{ cancel context.CancelFunc }

func (r *cancelOnRead) Read(p []byte) (int, error) {
	r.cancel()
	return 0, context.Canceled
}
func (r *cancelOnRead) Close() error { return nil }

// TestMixedCommit_WorkAndResourceInOneTx 混合任务目标态：先 Start 取流写满关流 → 再
// CreateWorkInfo → 提交期同一事务内保存作品信息（仅本次解析 ID）+ 建资源/挂载 + 条件提交
// 标记；提交后副作用（入库事件/异步同步）只在事务提交后触发。
func TestMixedCommit_WorkAndResourceInOneTx(t *testing.T) {
	exec := &fakePluginExec{startSpecs: []*sdkdto.StoreSpec{downloadableImageSpec()}}
	sess, h, cancel, env, saver := newPostDownloadInfoSession(t, exec)
	defer cancel()
	var order []string
	rec := &fakeCommitRecorder{order: &order}
	ft := &fakeWorkInfoTx{saver: saver, order: &order}
	sess.deps.DownloadCommits = rec
	sess.deps.WorkInfoTx = ft
	sess.deps.Transactor = marksTransactor{stubTransactor: stubTransactor{ingestor: env.streamer}, order: &order}

	res := sess.runSectionCombo()

	if res != comboFinished || !h.finished || h.failed {
		t.Fatalf("混合任务应成功收口: res=%v finished=%v failed=%v(%s)", res, h.finished, h.failed, h.failMsg)
	}
	if len(exec.calls) != 2 || exec.calls[0] != "Start" || exec.calls[1] != "CreateWorkInfo" {
		t.Fatalf("目标态顺序应为 [Start CreateWorkInfo]，实际 %v", exec.calls)
	}
	if !rec.registered || rec.reg.Mode != entity.DownloadCommitModeMixed || rec.reg.TaskID != sess.taskId ||
		rec.reg.ExecutionID != "test-execution" {
		t.Fatalf("提交记录登记参数不符: %+v", rec.reg)
	}
	if ft.txCalls != 1 || !ft.sawTxMarker {
		t.Fatalf("作品信息保存应在业务事务内调用一次（txCalls=%d sawMarker=%v）", ft.txCalls, ft.sawTxMarker)
	}
	if len(rec.commitCalls) != 1 {
		t.Fatalf("条件提交标记应命中一次，实际 %d", len(rec.commitCalls))
	}
	cp := rec.commitCalls[0]
	if cp.ActualWorkID != 100 || cp.ResourceID == nil || *cp.ResourceID <= 0 || cp.TargetStatus != int(taskManager.TaskStateFinished) {
		t.Fatalf("提交标记应记录实际作品 100/实际资源/目标终态 Finished: %+v", cp)
	}
	if len(env.streamer.commits) != 1 || len(env.assocWrite.created) != 1 {
		t.Fatalf("资源行与挂载应同事务落定: commits=%d mounts=%d", len(env.streamer.commits), len(env.assocWrite.created))
	}
	if len(rec.intents) != 1 || len(env.streamer.preps) != 1 {
		t.Fatalf("入库意图应先登记并关联提交记录: intents=%v preps=%d", rec.intents, len(env.streamer.preps))
	}
	if len(rec.backupOps) != 0 {
		t.Fatalf("新作品不应关联替换备份操作: %v", rec.backupOps)
	}
	if ft.afterCalls != 1 || ft.afterWorkID != 100 {
		t.Fatalf("提交后副作用应恰在事务提交后调用一次(workId=100): calls=%d id=%d", ft.afterCalls, ft.afterWorkID)
	}
	// 顺序：事务内保存作品 → 条件提交标记 → 提交成功 → 提交后副作用
	want := []string{"beginTx", "saveWorkInfoInTx", "markCommitted", "commitTx", "afterWorkInfoCommit"}
	seq := filterOrder(order, want)
	if strings.Join(seq, ",") != strings.Join(want, ",") {
		t.Fatalf("提交顺序不符:\n实际 %v\n期望子序列 %v", order, want)
	}
	if sess.workId != 100 || sess.currentResourceId == 0 {
		t.Fatalf("提交后会话应持有实际作品/资源 ID: workId=%d resourceId=%d", sess.workId, sess.currentResourceId)
	}
	if len(h.rollbacks) != 0 {
		t.Fatalf("新建成功不应登记回滚: %+v", h.rollbacks)
	}
	// 可靠事件 outbox：业务事务内登记稳定事件键，提交后才投递
	if len(rec.outbox) != 1 || !rec.outboxInTx {
		t.Fatalf("作品入库事件应在业务事务内登记 outbox 一条: n=%d inTx=%v", len(rec.outbox), rec.outboxInTx)
	}
	ev := rec.outbox[0]
	if ev.EventKey != "test-execution:work_ingested:100" || ev.EventType != "work_ingested" || ev.SubjectID != 100 {
		t.Fatalf("待发事件稳定键应为 executionID:eventType:subjectID: %+v", ev)
	}
	if rec.published == 0 {
		t.Fatal("事务提交成功后应触发达发事件投递")
	}
}

// filterOrder 取 order 中候选集合构成的子序列（忽略其它事件）
func filterOrder(order []string, candidates []string) []string {
	set := make(map[string]struct{}, len(candidates))
	for _, c := range candidates {
		set[c] = struct{}{}
	}
	out := make([]string, 0, len(order))
	for _, o := range order {
		if _, ok := set[o]; ok {
			out = append(out, o)
		}
	}
	return out
}

// TestMixedCommit_MarkConditionFailRollsBackWholeTx 条件提交标记未命中（条件失效）时业务
// 事务整体回滚：作品信息未提交（提交后副作用零调用）、建行/挂载零残留、文件撤回暂存，
// 本轮 pending 记录在补偿后销记，任务按实际错误失败。
func TestMixedCommit_MarkConditionFailRollsBackWholeTx(t *testing.T) {
	exec := &fakePluginExec{startSpecs: []*sdkdto.StoreSpec{downloadableImageSpec()}}
	sess, h, cancel, env, saver := newPostDownloadInfoSession(t, exec)
	defer cancel()
	var order []string
	rec := &fakeCommitRecorder{markErr: errors.New("条件更新未命中（执行编号不符）"), order: &order}
	ft := &fakeWorkInfoTx{saver: saver, order: &order}
	sess.deps.DownloadCommits = rec
	sess.deps.WorkInfoTx = ft
	sess.deps.Transactor = rollbackTransactor{ingestor: env.streamer, assoc: env.assocWrite}

	res := sess.runSectionCombo()

	if res != comboFinished || !h.failed || h.finished {
		t.Fatalf("条件失效应按失败收口: res=%v failed=%v finished=%v", res, h.failed, h.finished)
	}
	if !strings.Contains(h.failMsg, "提交资源失败") || !strings.Contains(h.failMsg, "条件更新未命中") {
		t.Fatalf("失败应按实际错误报告: %q", h.failMsg)
	}
	if ft.txCalls != 1 || ft.afterCalls != 0 {
		t.Fatalf("事务内保存被调用但回滚；提交后副作用不得触发(txCalls=%d afterCalls=%d)", ft.txCalls, ft.afterCalls)
	}
	if len(env.streamer.commits) != 0 || len(env.assocWrite.created) != 0 {
		t.Fatalf("条件失效应整体回滚: commits=%d mounts=%d", len(env.streamer.commits), len(env.assocWrite.created))
	}
	if _, err := os.Stat(finalAbsPath(env, "image_000.png")); !os.IsNotExist(err) {
		t.Fatalf("失败补偿后正式路径应无残留: %v", err)
	}
	if got, err := os.ReadFile(env.stagingDir + string(os.PathSeparator) + "image_000.png"); err != nil || string(got) != "abc" {
		t.Fatalf("可续传轨应撤回暂存并保住内容: err=%v got=%q", err, got)
	}
	if rec.state != "" || rec.discardCalls != 1 {
		t.Fatalf("确认未提交并完成补偿后应销记 pending 记录: state=%q discard=%d", rec.state, rec.discardCalls)
	}
	if sess.workId == 100 {
		t.Fatalf("回滚后不得采用未提交的作品 ID")
	}
}

// TestCancelDuringDownload_ZeroBusinessResidue 混合任务下载窗口取消：零作品保存、零提交
// 记录登记、零资源/挂载/正式文件残留，交控制面中断收口。
func TestCancelDuringDownload_ZeroBusinessResidue(t *testing.T) {
	exec := &fakePluginExec{}
	sess, h, cancel, env, saver := newPostDownloadInfoSession(t, exec)
	defer cancel()
	rec := &fakeCommitRecorder{}
	ft := &fakeWorkInfoTx{saver: saver}
	sess.deps.DownloadCommits = rec
	sess.deps.WorkInfoTx = ft
	exec.startSpecs = []*sdkdto.StoreSpec{{
		Role: entity.StoreTypeImage, Generation: entity.GenerationDownloaded, Format: "png", Size: 3,
		Continuable: new(true), ReadCloser: &cancelOnRead{cancel: cancel},
	}}

	res := sess.runSectionCombo()

	if res != comboInterrupted {
		t.Fatalf("下载窗口取消应返回中断交控制面: %d", res)
	}
	if h.failed || h.finished || h.skipped() {
		t.Fatalf("取消不应自行上报终态/跳过: failed=%v finished=%v skipped=%v", h.failed, h.finished, h.skipped())
	}
	if saver.calls != 0 || ft.txCalls != 0 || rec.registered {
		t.Fatalf("取消零业务残留: saver=%d tx=%d registered=%v", saver.calls, ft.txCalls, rec.registered)
	}
	if len(env.streamer.commits) != 0 || len(env.assocWrite.created) != 0 {
		t.Fatalf("取消不得建资源/挂载: commits=%d mounts=%d", len(env.streamer.commits), len(env.assocWrite.created))
	}
	if _, err := os.Stat(finalAbsPath(env, "image_000.png")); !os.IsNotExist(err) {
		t.Fatalf("取消后正式路径不应有文件: %v", err)
	}
	if exec.createdWork {
		t.Fatalf("下载未完成不得提前调用 CreateWorkInfo")
	}
}

// TestCancelDownload_ExistingWorkUnchanged 已有作品上的混合替换在下载窗口取消：旧作品
// 数据零触碰（不软删、不备移、不复活登记），不保存新元数据、不登记提交记录。
func TestCancelDownload_ExistingWorkUnchanged(t *testing.T) {
	env := newStagingTestEnv(t)
	stubs := newReplaceStubs()
	seedReplaceVictims(stubs)
	h, cancel := newConfirmHandle()
	defer cancel()
	wt := makeResumeWorkTask(1)
	saver := &stubWorkInfoSaver{savedWorkId: 500}
	deps := &Deps{
		WorkDirProvider:     stubWorkDirProvider{dir: env.workDir},
		SiteKeyResolver:     &fakeSiteKeyResolver{keys: map[int64]string{1: "test-site"}},
		DuplicateChecker:    &fakeDupChecker{result: duplicate.DuplicateCheckResult{Class: duplicate.DuplicateHitNoConflict, WorkID: 500, WorkName: "已存在作品"}},
		WorkInfoSaver:       saver,
		ResourceReader:      stubs.res,
		ReplaceStoreOps:     newRealReplacementService(stubs, nil),
		ResourceSaver:       &stubResourceSaver{},
		ResourceUpdater:     &stubResourceSaver{},
		StoreIngestor:       env.streamer,
		ResourceStoreWriter: env.assocWrite,
		ResourceRecomputer:  env.recompute,
		Transactor:          stubTransactor{ingestor: env.streamer},
		StagingPaths:        stubStagingPaths{},
	}
	rec := &fakeCommitRecorder{}
	deps.DownloadCommits = rec
	sess := newExecSession(deps, h, wt)
	sess.mode = runMode{workInfo: true, storeScope: storeScope{kind: scopeAll}}
	exec := &fakePluginExec{startSpecs: []*sdkdto.StoreSpec{{
		Role: entity.StoreTypeImage, Generation: entity.GenerationDownloaded, Format: "png", Size: 3,
		Continuable: new(true), ReadCloser: &cancelOnRead{cancel: cancel},
	}}}
	sess.pluginExec = exec

	res := sess.runSectionCombo()

	if res != comboInterrupted || h.failed || h.skipped() {
		t.Fatalf("下载窗口取消应交中断（res=%v failed=%v skipped=%v）", res, h.failed, h.skipped())
	}
	if va := sess.isReplace; !va || sess.workId != 500 {
		t.Fatalf("初始查重应定位已有作品为替换目标: isReplace=%v workId=%d", sess.isReplace, sess.workId)
	}
	if len(stubs.replacer.backupIds) != 0 || len(stubs.replacer.discardedIds) != 0 {
		t.Fatalf("取消不得触碰旧作品 store: backup=%v discarded=%v", stubs.replacer.backupIds, stubs.replacer.discardedIds)
	}
	if len(stubs.rows.restoredIds) != 0 || len(h.rollbacks) != 0 {
		t.Fatalf("取消不应有回滚登记: restored=%v rollbacks=%v", stubs.rows.restoredIds, h.rollbacks)
	}
	if saver.calls != 0 || rec.registered || len(env.streamer.commits) != 0 || len(env.assocWrite.created) != 0 {
		t.Fatalf("取消应零业务残留: saver=%d registered=%v commits=%d mounts=%d", saver.calls, rec.registered, len(env.streamer.commits), len(env.assocWrite.created))
	}
	if exec.createdWork {
		t.Fatalf("下载未完成不得调用 CreateWorkInfo")
	}
}

// TestPureInfoCommit_IndependentShortTx 纯作品信息：取信息后经独立短事务保存 + 条件提交
// 标记（目标终态 0 不写任务行）；沿用 Skip 空说明收口并在提交后销记已提交记录。
func TestPureInfoCommit_IndependentShortTx(t *testing.T) {
	saver := &stubWorkInfoSaver{savedWorkId: 100}
	sess, h, cancel := newComboSession(300,
		runMode{workInfo: true, storeScope: storeScope{kind: scopeNone}},
		&fakeDupChecker{}, &fakeSiteKeyResolver{keys: map[int64]string{1: "test-site"}}, &fakePluginExec{}, saver, nil)
	defer cancel()
	var order []string
	rec := &fakeCommitRecorder{order: &order}
	ft := &fakeWorkInfoTx{saver: saver, order: &order}
	sess.deps.DownloadCommits = rec
	sess.deps.WorkInfoTx = ft
	sess.deps.Transactor = marksTransactor{stubTransactor: stubTransactor{}, order: &order}
	res := sess.runSectionCombo()

	if res != comboFinished || h.failed || h.finished {
		t.Fatalf("纯信息成功应沿用 Skip 非终态收口: res=%v failed=%v finished=%v", res, h.failed, h.finished)
	}
	if !h.skipped() || h.lastSkipMsg() != "" {
		t.Fatalf("纯信息应收口 Skip(\"\")，实际 skipped=%v msg=%q", h.skipped(), h.lastSkipMsg())
	}
	if rec.reg == nil || rec.reg.Mode != entity.DownloadCommitModeWorkInfoOnly {
		t.Fatalf("纯信息应登记 work_info_only: %+v", rec.reg)
	}
	if len(rec.commitCalls) != 1 || rec.commitCalls[0].TargetStatus != 0 || rec.commitCalls[0].ActualWorkID != 100 || rec.commitCalls[0].ResourceID != nil {
		t.Fatalf("纯信息提交标记应为实际作品/空资源/目标终态 0: %+v", rec.commitCalls)
	}
	if ft.txCalls != 1 || !ft.sawTxMarker || ft.afterCalls != 1 {
		t.Fatalf("纯信息也应在短事务内保存且提交后副作用: tx=%d marker=%v after=%d", ft.txCalls, ft.sawTxMarker, ft.afterCalls)
	}
	if rec.closeCalls != 1 || rec.state != "" {
		t.Fatalf("Skip 收口后应销记已提交的纯信息记录: close=%d state=%q", rec.closeCalls, rec.state)
	}
}

// TestPureResourceCommit_RecordsActuallyUsedIDs 纯资源：不取作品信息，提交期登记
// resource_only 并记录实际作品 ID / 可空资源 ID / 目标终态 Finished。
func TestPureResourceCommit_RecordsActuallyUsedIDs(t *testing.T) {
	sess, h, cancel, env := newCommitTestSession(t)
	defer cancel()
	rec := &fakeCommitRecorder{}
	sess.deps.DownloadCommits = rec
	specs := []*sdkdto.StoreSpec{{
		Role: entity.StoreTypeImage, Generation: entity.GenerationDownloaded, Format: "png", Size: 3,
		Continuable: new(true), ReadCloser: io.NopCloser(bytes.NewReader([]byte("abc"))),
	}}

	res := sess.startDownload(specs)

	if res != comboFinished || !h.finished || h.failed {
		t.Fatalf("纯资源应成功收口: res=%v finished=%v failed=%v(%s)", res, h.finished, h.failed, h.failMsg)
	}
	if rec.reg == nil || rec.reg.Mode != entity.DownloadCommitModeResourceOnly {
		t.Fatalf("纯资源应登记 resource_only: %+v", rec.reg)
	}
	if len(rec.commitCalls) != 1 {
		t.Fatalf("应写入一次条件提交标记: %d", len(rec.commitCalls))
	}
	cp := rec.commitCalls[0]
	if cp.ActualWorkID != 500 || cp.ResourceID == nil || *cp.ResourceID == 0 || cp.TargetStatus != int(taskManager.TaskStateFinished) {
		t.Fatalf("提交标记应记录实际作品 500/资源/Finished: %+v", cp)
	}
	if len(env.streamer.commits) != 1 {
		t.Fatalf("纯资源应建一行: %d", len(env.streamer.commits))
	}
}

// TestFreshRetryStagingCleanupFailureBlocksWrite 失败重试（全新执行）清空上一轮暂存失败：
// 阻止写入（不取流、不打开写入器、不保存作品），并按实际错误失败收口。
func TestFreshRetryStagingCleanupFailureBlocksWrite(t *testing.T) {
	exec := &fakePluginExec{}
	sess, h, cancel, env, saver := newPostDownloadInfoSession(t, exec)
	defer cancel()
	if err := os.MkdirAll(env.stagingDir, 0o755); err != nil {
		t.Fatalf("seed staging dir: %v", err)
	}
	oldFile := env.stagingDir + string(os.PathSeparator) + "image_000.png"
	if err := os.WriteFile(oldFile, []byte("old"), 0o644); err != nil {
		t.Fatalf("seed old staging: %v", err)
	}
	rec := &fakeCommitRecorder{}
	sess.deps.DownloadCommits = rec
	orig := removeStagingDir
	removeStagingDir = func(string) error { return errors.New("injected cleanup failure") }
	defer func() { removeStagingDir = orig }()

	if ok := sess.prepareFreshExecution(); ok {
		t.Fatal("清理失败必须阻止写入")
	}
	if !h.failed || h.finished {
		t.Fatalf("清理失败应按失败收口: failed=%v finished=%v", h.failed, h.finished)
	}
	if !strings.Contains(h.failMsg, "清理任务上一轮暂存失败") {
		t.Fatalf("失败应按实际原因报告: %q", h.failMsg)
	}
	if exec.startCalls != 0 || exec.createdWork || saver.calls != 0 || rec.registered {
		t.Fatalf("清理失败不得取流/取信息/保存/登记: start=%d created=%v saver=%d registered=%v",
			exec.startCalls, exec.createdWork, saver.calls, rec.registered)
	}
	if len(env.streamer.commits) != 0 || len(env.assocWrite.created) != 0 {
		t.Fatalf("清理失败不得有正式写入: commits=%d mounts=%d", len(env.streamer.commits), len(env.assocWrite.created))
	}
	if _, err := os.Stat(oldFile); err != nil {
		t.Fatalf("清理失败时旧暂存应保持未写入状态: %v", err)
	}
	if _, err := os.Stat(finalAbsPath(env, "image_000.png")); !os.IsNotExist(err) {
		t.Fatalf("清理失败不得有正式文件: %v", err)
	}
}

// abortFailIngestor 撤回入库失败的桩（模拟补偿失败）
type abortFailIngestor struct {
	*stubStoreIngestor
	err error
}

func (f *abortFailIngestor) AbortIngest(ctx context.Context, ids []int64) error { return f.err }

// TestCommitCompensationFailureKeepsPendingRecord 替换复原失败（业务挂载/旧文件补偿未完成）：
// 不得销记 pending 记录，保留保护范围供启动恢复重试补偿；任务按实际错误失败。
func TestCommitCompensationFailureKeepsPendingRecord(t *testing.T) {
	exec := &fakePluginExec{startSpecs: []*sdkdto.StoreSpec{downloadableImageSpec()}}
	sess, h, cancel, env, saver := newPostDownloadInfoSession(t, exec)
	defer cancel()
	rec := &fakeCommitRecorder{markErr: errors.New("条件更新未命中")}
	ft := &fakeWorkInfoTx{saver: saver}
	h.rollbackErr = errors.New("injected restore failure")
	sess.deps.DownloadCommits = rec
	sess.deps.WorkInfoTx = ft
	sess.deps.Transactor = rollbackTransactor{ingestor: env.streamer, assoc: env.assocWrite}

	res := sess.runSectionCombo()

	if res != comboFinished || !h.failed {
		t.Fatalf("补偿失败仍应按实际错误失败收口: res=%v failed=%v", res, h.failed)
	}
	if rec.discardCalls != 0 || rec.state != string(entity.DownloadCommitPending) {
		t.Fatalf("补偿失败不得销记待提交记录: discard=%d state=%q", rec.discardCalls, rec.state)
	}
}

// TestCommitAbortFailureKeepsPendingRecord 入库撤回失败：不得销记 pending 记录，登记行与
// 文件保留待启动恢复再次 AbortIngest。
func TestCommitAbortFailureKeepsPendingRecord(t *testing.T) {
	exec := &fakePluginExec{startSpecs: []*sdkdto.StoreSpec{downloadableImageSpec()}}
	sess, h, cancel, env, saver := newPostDownloadInfoSession(t, exec)
	defer cancel()
	rec := &fakeCommitRecorder{markErr: errors.New("条件更新未命中")}
	ft := &fakeWorkInfoTx{saver: saver}
	sess.deps.DownloadCommits = rec
	sess.deps.WorkInfoTx = ft
	sess.deps.StoreIngestor = &abortFailIngestor{stubStoreIngestor: env.streamer, err: errors.New("injected abort failure")}
	sess.deps.Transactor = rollbackTransactor{ingestor: env.streamer, assoc: env.assocWrite}
	h.rollbackErr = nil

	res := sess.runSectionCombo()

	if res != comboFinished || !h.failed {
		t.Fatalf("撤回失败应按实际错误失败收口: res=%v failed=%v", res, h.failed)
	}
	if rec.discardCalls != 0 || rec.state != string(entity.DownloadCommitPending) {
		t.Fatalf("撤回失败不得销记待提交记录: discard=%d state=%q", rec.discardCalls, rec.state)
	}
	if sess.ingestAbortErr == nil {
		t.Fatal("失败会话应记住撤回失败结果")
	}
}

// TestUnknownCommitOutcomeSkipsRollbackAndKeepsRecord 事务返回错误后按新查询复核仍失败（结果
// 未知）：不得撤回文件、不得销记记录（交启动恢复按持久状态核实），任务非终态交回（Skip）。
func TestUnknownCommitOutcomeSkipsRollbackAndKeepsRecord(t *testing.T) {
	exec := &fakePluginExec{startSpecs: []*sdkdto.StoreSpec{downloadableImageSpec()}}
	sess, h, cancel, env, saver := newPostDownloadInfoSession(t, exec)
	defer cancel()
	rec := &fakeCommitRecorder{markErr: errors.New("事务提交错误"), inspectErr: errors.New("复核连接失败")}
	ft := &fakeWorkInfoTx{saver: saver}
	sess.deps.DownloadCommits = rec
	sess.deps.WorkInfoTx = ft
	sess.deps.Transactor = rollbackTransactor{ingestor: env.streamer, assoc: env.assocWrite}

	res := sess.runSectionCombo()

	if res != comboFinished {
		t.Fatalf("未知结果应收口返回: %d", res)
	}
	if h.failed || h.finished || !h.skipped() || !strings.Contains(h.lastSkipMsg(), "提交结果待恢复核实") {
		t.Fatalf("结果未知不得上报终态/不得回滚，应留待恢复核实: failed=%v finished=%v skipped=%v msg=%q",
			h.failed, h.finished, h.skipped(), h.lastSkipMsg())
	}
	if rec.discardCalls != 0 {
		t.Fatalf("结果未知不得销记记录: discard=%d", rec.discardCalls)
	}
	if _, err := os.Stat(finalAbsPath(env, "image_000.png")); err != nil {
		t.Fatalf("结果未知不得撤回已落位文件: %v", err)
	}
	if n := len(env.streamer.commits); n != 0 {
		t.Fatalf("测试桩事务错误应回滚建行（记录保留）：commits=%d", n)
	}
}

// TestTxErrorThenInspectCommittedContinuesSuccess 事务返回错误但按编号新查询确认记录已
// committed：按记录实际 ID 继续成功收口，不撤回文件、不重复标记失败。
func TestTxErrorThenInspectCommittedContinuesSuccess(t *testing.T) {
	exec := &fakePluginExec{startSpecs: []*sdkdto.StoreSpec{downloadableImageSpec()}}
	sess, h, cancel, env, saver := newPostDownloadInfoSession(t, exec)
	defer cancel()
	rec := &fakeCommitRecorder{markErrAfterApply: errors.New("提交确认丢失")}
	ft := &fakeWorkInfoTx{saver: saver}
	sess.deps.DownloadCommits = rec
	sess.deps.WorkInfoTx = ft
	sess.deps.Transactor = rollbackTransactor{ingestor: env.streamer, assoc: env.assocWrite}

	res := sess.runSectionCombo()

	if res != comboFinished || !h.finished || h.failed {
		t.Fatalf("复核已提交应按成功收口: res=%v finished=%v failed=%v msg=%q", res, h.finished, h.failed, h.failMsg)
	}
	if rec.state != string(entity.DownloadCommitCommitted) || rec.discardCalls != 0 {
		t.Fatalf("已提交记录不得被销记: state=%q discard=%d", rec.state, rec.discardCalls)
	}
	if sess.workId != 100 || sess.currentResourceId == 0 {
		t.Fatalf("应按记录实际 ID 收口: workId=%d resourceId=%d", sess.workId, sess.currentResourceId)
	}
}

// TestCommitSuccessStagingCleanupFailureRegistersCredential 提交成功后暂存清理失败：业务仍成功，
// 持久登记清理凭据（独立于提交记录/任务行保留，待启动幂等重试）。
func TestCommitSuccessStagingCleanupFailureRegistersCredential(t *testing.T) {
	exec := &fakePluginExec{startSpecs: []*sdkdto.StoreSpec{downloadableImageSpec()}}
	sess, h, cancel, env, saver := newPostDownloadInfoSession(t, exec)
	defer cancel()
	rec := &fakeCommitRecorder{}
	ft := &fakeWorkInfoTx{saver: saver}
	sess.deps.DownloadCommits = rec
	sess.deps.WorkInfoTx = ft
	sess.deps.Transactor = marksTransactor{stubTransactor: stubTransactor{ingestor: env.streamer}}
	orig := removeStagingDir
	removeStagingDir = func(string) error { return errors.New("injected staging cleanup failure") }
	defer func() { removeStagingDir = orig }()

	res := sess.runSectionCombo()

	if res != comboFinished || !h.finished || h.failed {
		t.Fatalf("暂存清理失败不影响已提交业务成功: res=%v finished=%v failed=%v", res, h.finished, h.failed)
	}
	wantRel, rerr := stagingRelPath(env.workDir, env.stagingDir)
	if rerr != nil {
		t.Fatalf("stagingRelPath: %v", rerr)
	}
	if len(rec.cleanupCreds) != 1 || rec.cleanupCreds[0] != wantRel {
		t.Fatalf("应登记一条暂存清理凭据 %q，实际 %v", wantRel, rec.cleanupCreds)
	}
	if _, err := os.Stat(finalAbsPath(env, "image_000.png")); err != nil {
		t.Fatalf("正式文件应已落位: %v", err)
	}
}
