package downloadCommit

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/database"

	"gorm.io/gorm"
)

// fakeIngestAborter 记录撤回调用并可按次注入失败
type fakeIngestAborter struct {
	calls     [][]int64
	failFirst bool
	failed    bool
}

func (f *fakeIngestAborter) AbortIngest(_ context.Context, intentIDs []int64) error {
	f.calls = append(f.calls, append([]int64(nil), intentIDs...))
	if f.failFirst && !f.failed {
		f.failed = true
		return errors.New("模拟撤回入库意图失败")
	}
	return nil
}

// fakeMutationRecovery 模拟替换备份操作记录：记录转入补偿与各操作当前阶段
type fakeMutationRecovery struct {
	stages       map[string]string
	prepareCalls int
	prepareErr   error
}

func (f *fakeMutationRecovery) PrepareCommitCompensation(_ context.Context, opIDs []string) error {
	f.prepareCalls++
	if f.prepareErr != nil {
		return f.prepareErr
	}
	for _, op := range opIDs {
		f.stages[op] = string(entity.StageMutationCompensating)
	}
	return nil
}

func (f *fakeMutationRecovery) OperationStage(_ context.Context, opID string) (string, bool, error) {
	stage, ok := f.stages[opID]
	return stage, ok, nil
}

func (f *fakeMutationRecovery) PrepareCommitCompensationForPendingRecord(_ context.Context, opIDs []string) error {
	f.prepareCalls++
	if f.prepareErr != nil {
		return f.prepareErr
	}
	for _, op := range opIDs {
		f.stages[op] = string(entity.StageMutationCompensating)
	}
	return nil
}

// TestPendingRecoveryFailureProtectsThenRepeats 待提交记录补偿失败时保留记录/文件并继续
// 保护关联任务与路径；再次启动重复恢复成功后才写中断失败终态并销记。
func TestPendingRecoveryFailureProtectsThenRepeats(t *testing.T) {
	svc, db, _ := newCommitTestService(t)
	ctx := context.Background()
	seedTaskRow(t, db, 601, 0)
	aborter := &fakeIngestAborter{failFirst: true}
	svc.SetIngestAborter(aborter)

	const execID = "exec-pending-fail-1"
	if _, err := svc.Register(ctx, RegisterParams{
		ExecutionID: execID, TaskID: 601, SiteKey: "pixiv", SiteWorkID: "6001",
		Mode: entity.DownloadCommitModeResourceOnly, ProtectPaths: []string{"store/work/r/old.jpg"},
	}); err != nil {
		t.Fatalf("登记失败: %v", err)
	}
	if err := svc.AttachIngestIntents(ctx, 601, execID, []int64{901}, []string{"store/work/r/new.jpg"}); err != nil {
		t.Fatalf("关联入库意图失败: %v", err)
	}

	// 第一轮：撤回失败 → 记录转 failed，任务/路径继续受保护
	report, err := svc.RecoverStartup(ctx)
	if err != nil {
		t.Fatalf("恢复扫描失败: %v", err)
	}
	if report.Scanned != 1 || report.Failed != 1 || report.Closed != 0 {
		t.Fatalf("首轮应失败 1 条，实际 %+v", report)
	}
	rec, err := svc.repo.GetByTaskID(ctx, 601)
	if err != nil {
		t.Fatalf("失败后记录必须保留: %v", err)
	}
	if rec.State != string(entity.DownloadCommitFailed) || !strings.Contains(rec.FailReason, "模拟撤回入库意图失败") || rec.RecoveryAttempts != 1 {
		t.Fatalf("失败记录应保留原因与次数，实际 state=%s reason=%q attempts=%d", rec.State, rec.FailReason, rec.RecoveryAttempts)
	}
	if st, _ := taskStatusOf(t, db, 601); st != 0 {
		t.Fatalf("补偿未完成不得写任务终态，实际状态 %d", st)
	}
	if !svc.TaskProtected(601) || !svc.PathProtected("store/work/r/old.jpg") || !svc.PathProtected("store/work/r/new.jpg") {
		t.Fatal("恢复失败后任务与两代路径应继续受保护")
	}
	if err := svc.CheckExecutionAllowed(ctx, 601); !errors.Is(err, ErrTaskProtected) {
		t.Fatalf("恢复失败后关联任务应被阻止执行，实际 %v", err)
	}
	if err := svc.CheckExecutionAllowed(ctx, 602); err != nil {
		t.Fatalf("无关任务不应被拦截: %v", err)
	}
	if _, complete := svc.ProtectedIngestIntentIDs(); !complete {
		t.Fatal("保护范围应仍可确定")
	}
	if ids, _ := svc.ProtectedIngestIntentIDs(); len(ids) != 1 || ids[0] != 901 {
		t.Fatalf("受保护入库登记行应为 901，实际 %v", ids)
	}

	// 第二轮：撤回成功 → 写中断失败终态并销记，保护释放
	report, err = svc.RecoverStartup(ctx)
	if err != nil {
		t.Fatalf("重试恢复失败: %v", err)
	}
	if report.Scanned != 1 || report.Closed != 1 || report.Failed != 0 {
		t.Fatalf("第二轮应成功收口，实际 %+v", report)
	}
	if _, err := svc.repo.GetByTaskID(ctx, 601); !errors.Is(err, ErrRecordNotFound) {
		t.Fatalf("收口后记录应删除，实际 %v", err)
	}
	if st, msg := taskStatusOf(t, db, 601); st != 7 || !msg.Valid || msg.String != InterruptedBeforeCommitMessage {
		t.Fatalf("待提交轮次应以中断失败终态收口，实际 status=%d msg=%+v", st, msg)
	}
	if svc.TaskProtected(601) || svc.PathProtected("store/work/r/new.jpg") || svc.PathProtected("store/work/r/old.jpg") {
		t.Fatal("销记后保护范围应释放")
	}
	if len(aborter.calls) != 2 || len(aborter.calls[0]) != 1 || aborter.calls[0][0] != 901 {
		t.Fatalf("两次恢复都应撤回同一入库登记行，实际 %v", aborter.calls)
	}
	if err := svc.CheckExecutionAllowed(ctx, 601); err != nil {
		t.Fatalf("销记后任务应放行: %v", err)
	}

	// 第三轮重复恢复：无记录即无操作（幂等）
	report, err = svc.RecoverStartup(ctx)
	if err != nil || report.Scanned != 0 || report.Closed != 0 || report.Failed != 0 {
		t.Fatalf("重复恢复应幂等无操作，实际 %+v err=%v", report, err)
	}
}

// TestPendingWithoutFormalChangesEndsRound 登记后尚无正式改动：直接结束本轮（写中断失败终态并销记）。
func TestPendingWithoutFormalChangesEndsRound(t *testing.T) {
	svc, db, _ := newCommitTestService(t)
	ctx := context.Background()
	seedTaskRow(t, db, 604, 0)
	if _, err := svc.Register(ctx, RegisterParams{
		ExecutionID: "exec-no-change", TaskID: 604, SiteKey: "pixiv", SiteWorkID: "6004",
		Mode: entity.DownloadCommitModeWorkInfoOnly, ProtectPaths: []string{"store/work/r/none.jpg"},
	}); err != nil {
		t.Fatalf("登记失败: %v", err)
	}
	report, err := svc.RecoverStartup(ctx)
	if err != nil || report.Closed != 1 || report.Failed != 0 {
		t.Fatalf("无正式改动应直接收口，实际 %+v err=%v", report, err)
	}
	if st, msg := taskStatusOf(t, db, 604); st != 7 || !msg.Valid || msg.String != InterruptedBeforeCommitMessage {
		t.Fatalf("应写中断失败终态，实际 status=%d msg=%+v", st, msg)
	}
	if _, err := svc.repo.GetByTaskID(ctx, 604); !errors.Is(err, ErrRecordNotFound) {
		t.Fatalf("记录应已删除: %v", err)
	}
	if svc.TaskProtected(604) {
		t.Fatal("收口后保护应释放")
	}
}

// TestCommittedRecoveryFailureProtectsThenReplaysTerminal 已提交记录：写终态失败保留记录与
// 新文件保护（禁止回滚/重新下载，不调用撤回），修复后重复恢复只补写遗漏终态并销记。
func TestCommittedRecoveryFailureProtectsThenReplaysTerminal(t *testing.T) {
	svc, db, _ := newCommitTestService(t)
	ctx := context.Background()
	seedTaskRow(t, db, 602, 0)
	aborter := &fakeIngestAborter{}
	svc.SetIngestAborter(aborter)

	const execID = "exec-committed-fail-1"
	if _, err := svc.Register(ctx, RegisterParams{
		ExecutionID: execID, TaskID: 602, SiteKey: "pixiv", SiteWorkID: "6002",
		Mode: entity.DownloadCommitModeMixed, ProtectPaths: []string{"store/work/c/new.jpg"},
	}); err != nil {
		t.Fatalf("登记失败: %v", err)
	}
	// 已提交记录即使残留入库意图关联，也不得被撤回（新文件须保护）
	if err := svc.AttachIngestIntents(ctx, 602, execID, []int64{777}, []string{"store/work/c/new.jpg"}); err != nil {
		t.Fatalf("关联入库意图失败: %v", err)
	}
	commit := CommitParams{TaskID: 602, ExecutionID: execID, ActualWorkID: 88, TargetStatus: 6}
	if err := database.WithTransaction(db, func(tx *gorm.DB) error { return svc.MarkCommitted(withTx(ctx, tx), commit) }); err != nil {
		t.Fatalf("提交标记失败: %v", err)
	}

	// 注入终态写入失败（SQLite 触发器令任务行更新中止）
	if err := db.Exec(`CREATE TRIGGER fail_task_602 BEFORE UPDATE ON task WHEN NEW.id = 602 BEGIN SELECT RAISE(ABORT, 'injected terminal failure'); END`).Error; err != nil {
		t.Fatalf("建故障触发器失败: %v", err)
	}
	report, err := svc.RecoverStartup(ctx)
	if err != nil {
		t.Fatalf("恢复扫描失败: %v", err)
	}
	if report.Scanned != 1 || report.Failed != 1 || report.Closed != 0 {
		t.Fatalf("终态写入失败应保留记录，实际 %+v", report)
	}
	rec, err := svc.repo.GetByTaskID(ctx, 602)
	if err != nil {
		t.Fatalf("失败后记录必须保留: %v", err)
	}
	if rec.State != string(entity.DownloadCommitFailed) || rec.CommittedAt <= 0 || rec.RecoveryAttempts != 1 {
		t.Fatalf("失败记录应保留已提交标记与次数，实际 %+v", rec)
	}
	if st, _ := taskStatusOf(t, db, 602); st != 0 {
		t.Fatalf("终态写入失败应整体回滚任务行，实际状态 %d", st)
	}
	if !svc.TaskProtected(602) || !svc.PathProtected("store/work/c/new.jpg") {
		t.Fatal("已提交记录收口失败时新文件应继续受保护")
	}
	if err := svc.CheckExecutionAllowed(ctx, 602); !errors.Is(err, ErrTaskProtected) {
		t.Fatalf("已提交未收尾时关联任务不得重新执行，实际 %v", err)
	}
	if len(aborter.calls) != 0 {
		t.Fatalf("已提交记录不得撤回入库意图，实际调用 %v", aborter.calls)
	}

	// 修复后重复恢复：只补写目标终态并销记
	if err := db.Exec("DROP TRIGGER fail_task_602").Error; err != nil {
		t.Fatalf("移除故障触发器失败: %v", err)
	}
	report, err = svc.RecoverStartup(ctx)
	if err != nil || report.Closed != 1 || report.Failed != 0 {
		t.Fatalf("修复后应补写终态收口，实际 %+v err=%v", report, err)
	}
	if st, _ := taskStatusOf(t, db, 602); st != 6 {
		t.Fatalf("应按本轮目标写 Finished(6)，实际状态 %d", st)
	}
	if _, err := svc.repo.GetByTaskID(ctx, 602); !errors.Is(err, ErrRecordNotFound) {
		t.Fatalf("收口后记录应删除: %v", err)
	}
	if svc.TaskProtected(602) {
		t.Fatal("收口后保护应释放")
	}
	if len(aborter.calls) != 0 {
		t.Fatalf("已提交记录恢复全程不得撤回入库意图，实际调用 %v", aborter.calls)
	}
	// 再次恢复幂等
	report, err = svc.RecoverStartup(ctx)
	if err != nil || report.Scanned != 0 {
		t.Fatalf("重复恢复应幂等无操作，实际 %+v err=%v", report, err)
	}
}

// TestPendingRecoveryWaitsForBackupOperationCompensation 待提交记录关联的替换备份操作：
// 转补偿时尚未复原收口则保留记录继续保护；既有复原协议收口为 done 后才可写终态销记。
func TestPendingRecoveryWaitsForBackupOperationCompensation(t *testing.T) {
	svc, db, _ := newCommitTestService(t)
	ctx := context.Background()
	seedTaskRow(t, db, 603, 0)
	fake := &fakeMutationRecovery{stages: map[string]string{"op-keep": string(entity.StageMutationPlaced)}}
	svc.SetMutationRecovery(fake)

	const execID = "exec-op-1"
	if _, err := svc.Register(ctx, RegisterParams{
		ExecutionID: execID, TaskID: 603, SiteKey: "pixiv", SiteWorkID: "6003",
		Mode: entity.DownloadCommitModeMixed, ProtectPaths: []string{"store/work/r/new.jpg"},
	}); err != nil {
		t.Fatalf("登记失败: %v", err)
	}
	if err := svc.AttachBackupOperations(ctx, 603, execID, []string{"op-keep"}, []string{"store/work/r/old.jpg"}); err != nil {
		t.Fatalf("关联备份操作失败: %v", err)
	}
	prepared, err := svc.PreparePendingCompensation(ctx)
	if err != nil || prepared != 1 {
		t.Fatalf("应转入补偿 1 条，实际 prepared=%d err=%v", prepared, err)
	}
	if fake.prepareCalls != 1 || fake.stages["op-keep"] != string(entity.StageMutationCompensating) {
		t.Fatalf("关联操作应转入 compensating，实际 calls=%d stage=%s", fake.prepareCalls, fake.stages["op-keep"])
	}

	// 既有复原协议尚未收口：不得写终态、不得销记，继续保护旧/新路径
	report, err := svc.RecoverStartup(ctx)
	if err != nil || report.Failed != 1 || report.Closed != 0 {
		t.Fatalf("关联操作未收口应保留记录，实际 %+v err=%v", report, err)
	}
	rec, _ := svc.repo.GetByTaskID(ctx, 603)
	if rec.State != string(entity.DownloadCommitFailed) || !strings.Contains(rec.FailReason, "尚未收口") {
		t.Fatalf("失败原因应说明关联操作未收口，实际 %+v", rec)
	}
	if !svc.TaskProtected(603) || !svc.PathProtected("store/work/r/old.jpg") || !svc.PathProtected("store/work/r/new.jpg") {
		t.Fatal("关联备份尚未复原时任务与旧新路径均须保护")
	}
	if st, _ := taskStatusOf(t, db, 603); st != 0 {
		t.Fatalf("未收口时不得写任务终态，实际 %d", st)
	}

	// 既有复原协议完成（stage=done）后重复恢复成功
	fake.stages["op-keep"] = string(entity.StageMutationDone)
	report, err = svc.RecoverStartup(ctx)
	if err != nil || report.Closed != 1 || report.Failed != 0 {
		t.Fatalf("关联操作收口后应完成本轮恢复，实际 %+v err=%v", report, err)
	}
	if st, msg := taskStatusOf(t, db, 603); st != 7 || !msg.Valid || msg.String != InterruptedBeforeCommitMessage {
		t.Fatalf("应写中断失败终态，实际 status=%d msg=%+v", st, msg)
	}
	if _, err := svc.repo.GetByTaskID(ctx, 603); !errors.Is(err, ErrRecordNotFound) {
		t.Fatalf("恢复成功后记录应删除: %v", err)
	}
	if svc.TaskProtected(603) {
		t.Fatal("收口后保护应释放")
	}
}

// fakeResourceCompleter 记录恢复后补做的资源完整度重算调用
type fakeResourceCompleter struct{ calls []int64 }

func (f *fakeResourceCompleter) RecomputeResourceComplete(_ context.Context, resourceID int64) {
	f.calls = append(f.calls, resourceID)
}

// TestCommittedRecoveryRecomputesResourceCompleteness 已提交记录在终态落库前崩溃时，恢复除
// 补写叶终态与销记外还须补做提交后的资源完整度重算（实机 crash_after_commit 复现：缺失时
// resource_complete 停留 0）。重复恢复幂等不再触发重算。
func TestCommittedRecoveryRecomputesResourceCompleteness(t *testing.T) {
	svc, db, _ := newCommitTestService(t)
	ctx := context.Background()
	seedTaskRow(t, db, 610, 0)
	completer := &fakeResourceCompleter{}
	svc.SetResourceCompleter(completer)

	const execID = "exec-committed-completeness-1"
	if _, err := svc.Register(ctx, RegisterParams{
		ExecutionID: execID, TaskID: 610, SiteKey: "pixiv", SiteWorkID: "6010",
		Mode: entity.DownloadCommitModeMixed, ProtectPaths: []string{"store/work/c/new.jpg"},
	}); err != nil {
		t.Fatalf("登记失败: %v", err)
	}
	resourceID := int64(9901)
	commit := CommitParams{TaskID: 610, ExecutionID: execID, ActualWorkID: 88, ResourceID: &resourceID, TargetStatus: 6}
	if err := database.WithTransaction(db, func(tx *gorm.DB) error { return svc.MarkCommitted(withTx(ctx, tx), commit) }); err != nil {
		t.Fatalf("提交标记失败: %v", err)
	}
	report, err := svc.RecoverStartup(ctx)
	if err != nil || report.Closed != 1 || report.Failed != 0 {
		t.Fatalf("已提交记录应恢复收口，实际 %+v err=%v", report, err)
	}
	if len(completer.calls) != 1 || completer.calls[0] != resourceID {
		t.Fatalf("恢复后应补做一次资源完整度重算 resource=%d，实际 %v", resourceID, completer.calls)
	}
	if st, _ := taskStatusOf(t, db, 610); st != 6 {
		t.Fatalf("应按本轮目标写 Finished(6)，实际状态 %d", st)
	}
	// 再次恢复幂等：记录已销记，不再触发重算
	report, err = svc.RecoverStartup(ctx)
	if err != nil || report.Scanned != 0 {
		t.Fatalf("重复恢复应幂等无操作，实际 %+v err=%v", report, err)
	}
	if len(completer.calls) != 1 {
		t.Fatalf("重复恢复不应再次重算，实际 %v", completer.calls)
	}
}
