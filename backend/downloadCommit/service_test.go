package downloadCommit

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/library-squirrel/backend/base/logger"
	"github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/database"
	"github.com/library-squirrel/backend/migration"
	"github.com/library-squirrel/backend/resourceMutation"

	"go.uber.org/zap"
	"gorm.io/gorm"
)

func newCommitTestService(t *testing.T) (*Service, *gorm.DB, string) {
	t.Helper()
	logger.Log = zap.NewNop().Sugar()
	db, err := migration.OpenTestDB()
	if err != nil {
		t.Skipf("环境无 CGO SQLite，跳过: %v", err)
	}
	workDir := t.TempDir()
	svc := NewService(NewRepository(db), func() string { return workDir })
	return svc, db, workDir
}

func seedTaskRow(t *testing.T, db *gorm.DB, id int64, status int) {
	t.Helper()
	task := entity.NewTask()
	task.SetID(id)
	task.TaskName = sql.NullString{String: "提交保护样例", Valid: true}
	task.Status = status
	if err := db.Create(task).Error; err != nil {
		t.Fatalf("播种任务行 %d 失败: %v", id, err)
	}
}

func taskStatusOf(t *testing.T, db *gorm.DB, id int64) (int, sql.NullString) {
	t.Helper()
	var row struct {
		Status       int
		ErrorMessage sql.NullString
	}
	if err := db.Raw("SELECT status, error_message FROM task WHERE id = ?", id).Scan(&row).Error; err != nil {
		t.Fatalf("查询任务行 %d 失败: %v", id, err)
	}
	return row.Status, row.ErrorMessage
}

// TestRegisterExecutionIsolationAndCommitTerminal 执行编号隔离：同叶任务唯一记录、禁止覆盖；
// 同执行编号不得跨任务复用；旧执行编号的条件写/终态写全部命中零行被拒绝；终态与销记同事务。
func TestRegisterExecutionIsolationAndCommitTerminal(t *testing.T) {
	svc, db, _ := newCommitTestService(t)
	ctx := context.Background()
	seedTaskRow(t, db, 101, 0)
	seedTaskRow(t, db, 102, 0)

	rec, err := svc.Register(ctx, RegisterParams{
		ExecutionID: "exec-a", TaskID: 101, SiteKey: "pixiv", SiteWorkID: "1001",
		Mode: entity.DownloadCommitModeMixed, ProtectPaths: []string{"store/work/a/new.jpg"},
	})
	if err != nil {
		t.Fatalf("登记失败: %v", err)
	}
	if rec.State != string(entity.DownloadCommitPending) || rec.Phase != string(entity.DownloadCommitPhaseRegistered) {
		t.Fatalf("新登记记录应为 pending/registered，实际 %s/%s", rec.State, rec.Phase)
	}
	if !svc.TaskProtected(101) || !svc.PathProtected("store/work/a/new.jpg") {
		t.Fatal("登记后保护范围应包含任务与路径")
	}

	// 禁止覆盖未处理记录：同任务换执行编号被拒绝，旧记录保持原样
	if _, err := svc.Register(ctx, RegisterParams{
		ExecutionID: "exec-b", TaskID: 101, SiteKey: "pixiv", SiteWorkID: "1001",
		Mode: entity.DownloadCommitModeMixed,
	}); !errors.Is(err, ErrRecordExists) {
		t.Fatalf("同叶任务重复登记应 ErrRecordExists，实际 %v", err)
	}
	got, err := svc.repo.GetByTaskID(ctx, 101)
	if err != nil || got.ExecutionID != "exec-a" {
		t.Fatalf("旧记录不得被覆盖，实际 %+v err=%v", got, err)
	}
	// 执行编号全局唯一：不得跨任务复用
	if _, err := svc.Register(ctx, RegisterParams{
		ExecutionID: "exec-a", TaskID: 102, SiteKey: "pixiv", SiteWorkID: "1002",
		Mode: entity.DownloadCommitModeMixed,
	}); err == nil {
		t.Fatal("同执行编号跨任务登记应被唯一约束拒绝")
	}

	// 旧执行编号的关联写全部被拒绝
	if err := svc.AttachBackupOperations(ctx, 101, "exec-b", []string{"op-1"}, nil); !errors.Is(err, ErrExecutionMismatch) {
		t.Fatalf("执行编号不符的备份操作关联应拒绝，实际 %v", err)
	}
	if err := svc.AttachBackupOperations(ctx, 101, "exec-a", []string{"op-1"}, []string{"store/work/a/old.jpg"}); err != nil {
		t.Fatalf("关联备份操作失败: %v", err)
	}
	if err := svc.AttachIngestIntents(ctx, 101, "exec-a", []int64{7, 8}, []string{"store/work/a/new.jpg"}); err != nil {
		t.Fatalf("关联入库意图失败: %v", err)
	}
	got, _ = svc.repo.GetByTaskID(ctx, 101)
	if !strings.Contains(got.BackupOperationIDs, "op-1") || !strings.Contains(got.IngestIntentIDs, "7") ||
		!svc.PathProtected("store/work/a/old.jpg") || !svc.PathProtected("store/work/a/new.jpg") {
		t.Fatalf("关联集合与保护路径应并集落库: %+v", got)
	}

	// 提交标记必须在调用方事务内，脱离事务拒绝
	workID, resID := int64(500), int64(600)
	commit := CommitParams{TaskID: 101, ExecutionID: "exec-a", ActualWorkID: workID, ResourceID: &resID, TargetStatus: 6}
	if err := svc.MarkCommitted(ctx, commit); !errors.Is(err, ErrCommitOutsideTransaction) {
		t.Fatalf("事务外提交标记应拒绝，实际 %v", err)
	}
	// 旧执行编号在事务内提交也被拒绝（零行，整体回滚）
	wrong := commit
	wrong.ExecutionID = "exec-b"
	if err := database.WithTransaction(db, func(tx *gorm.DB) error { return svc.MarkCommitted(withTx(ctx, tx), wrong) }); !errors.Is(err, ErrExecutionMismatch) {
		t.Fatalf("执行编号不符的提交标记应拒绝，实际 %v", err)
	}
	got, _ = svc.repo.GetByTaskID(ctx, 101)
	if got.State != string(entity.DownloadCommitPending) || got.CommittedAt != 0 {
		t.Fatalf("被拒绝的提交标记不得改变记录，实际 state=%s committedAt=%d", got.State, got.CommittedAt)
	}

	// 正确执行编号：事务内条件更新为已提交并记录结果
	if err := database.WithTransaction(db, func(tx *gorm.DB) error {
		return svc.MarkCommitted(withTx(ctx, tx), commit)
	}); err != nil {
		t.Fatalf("提交标记失败: %v", err)
	}
	got, _ = svc.repo.GetByTaskID(ctx, 101)
	if got.State != string(entity.DownloadCommitCommitted) || got.CommittedAt <= 0 ||
		got.ActualWorkID != workID || !got.ResourceID.Valid || got.ResourceID.Int64 != resID || got.TargetStatus != 6 {
		t.Fatalf("已提交记录结果不符: %+v", got)
	}

	// 未确认提交前状态不是 committed 时拒绝写叶终态（用尚未提交的 102 另造一条）
	if _, err := svc.Register(ctx, RegisterParams{
		ExecutionID: "exec-pending", TaskID: 102, SiteKey: "pixiv", SiteWorkID: "1002",
		Mode: entity.DownloadCommitModeMixed,
	}); err != nil {
		t.Fatalf("任务 102 登记失败: %v", err)
	}
	if err := svc.CommitTaskTerminal(ctx, TerminalParams{TaskID: 102, ExecutionID: "exec-pending", Status: 6}); !errors.Is(err, ErrCommitNotCommitted) {
		t.Fatalf("pending 记录写终态应 ErrCommitNotCommitted，实际 %v", err)
	}

	// 旧执行编号写叶终态：拒绝，任务状态与记录不变
	if err := svc.CommitTaskTerminal(ctx, TerminalParams{TaskID: 101, ExecutionID: "exec-b", Status: 6}); !errors.Is(err, ErrExecutionMismatch) {
		t.Fatalf("旧执行编号写终态应拒绝，实际 %v", err)
	}
	if st, _ := taskStatusOf(t, db, 101); st != 0 {
		t.Fatalf("被拒绝的终态写不得改变任务行，实际状态 %d", st)
	}
	if _, err := svc.repo.GetByTaskID(ctx, 101); err != nil {
		t.Fatalf("被拒绝的终态写不得删除记录: %v", err)
	}

	// 正确执行编号：写叶终态并同事务销记
	if err := svc.CommitTaskTerminal(ctx, TerminalParams{TaskID: 101, ExecutionID: "exec-a", Status: 6}); err != nil {
		t.Fatalf("叶终态落库失败: %v", err)
	}
	if st, _ := taskStatusOf(t, db, 101); st != 6 {
		t.Fatalf("叶终态应为 Finished(6)，实际 %d", st)
	}
	if _, err := svc.repo.GetByTaskID(ctx, 101); !errors.Is(err, ErrRecordNotFound) {
		t.Fatalf("叶终态落库后记录应已删除，实际 %v", err)
	}
	if svc.TaskProtected(101) {
		t.Fatal("销记后任务不应再受保护")
	}

	// 新执行轮以新编号登记成功；旧轮的任何写都不能触及新轮
	if _, err := svc.Register(ctx, RegisterParams{
		ExecutionID: "exec-c", TaskID: 101, SiteKey: "pixiv", SiteWorkID: "1001",
		Mode: entity.DownloadCommitModeMixed,
	}); err != nil {
		t.Fatalf("销记后新执行轮登记失败: %v", err)
	}
	if err := database.WithTransaction(db, func(tx *gorm.DB) error {
		return svc.MarkCommitted(withTx(ctx, tx), commit) // commit.ExecutionID 仍是 exec-a
	}); !errors.Is(err, ErrExecutionMismatch) {
		t.Fatalf("旧轮提交标记不得触及新轮记录，实际 %v", err)
	}
	if err := svc.CommitTaskTerminal(ctx, TerminalParams{TaskID: 101, ExecutionID: "exec-a", Status: 7}); !errors.Is(err, ErrExecutionMismatch) {
		t.Fatalf("旧轮终态写不得删除新轮记录，实际 %v", err)
	}
	got, _ = svc.repo.GetByTaskID(ctx, 101)
	if got.ExecutionID != "exec-c" || got.State != string(entity.DownloadCommitPending) {
		t.Fatalf("新轮记录应完好: %+v", got)
	}
}

// withTx 把 tx 放入 context（与 database.WithTransactionContext 内部同键），供服务层
// dbFromCtx 走同一事务。
func withTx(ctx context.Context, tx *gorm.DB) context.Context {
	return context.WithValue(ctx, database.TxKey, tx)
}

// TestMissingTaskRowRollsBackTerminalWrite 终态写入时任务行不存在：整事务回滚，记录保留。
func TestMissingTaskRowRollsBackTerminalWrite(t *testing.T) {
	svc, db, _ := newCommitTestService(t)
	ctx := context.Background()
	seedTaskRow(t, db, 301, 0)
	if _, err := svc.Register(ctx, RegisterParams{
		ExecutionID: "exec-no-row", TaskID: 301, SiteKey: "pixiv", SiteWorkID: "3001",
		Mode: entity.DownloadCommitModeMixed,
	}); err != nil {
		t.Fatalf("登记失败: %v", err)
	}
	commit := CommitParams{TaskID: 301, ExecutionID: "exec-no-row", ActualWorkID: 1, TargetStatus: 6}
	if err := database.WithTransaction(db, func(tx *gorm.DB) error { return svc.MarkCommitted(withTx(ctx, tx), commit) }); err != nil {
		t.Fatalf("提交标记失败: %v", err)
	}
	if err := db.Exec("DELETE FROM task WHERE id = ?", 301).Error; err != nil {
		t.Fatalf("删除任务行失败: %v", err)
	}
	if err := svc.CommitTaskTerminal(ctx, TerminalParams{TaskID: 301, ExecutionID: "exec-no-row", Status: 6}); !errors.Is(err, ErrTaskRowMissing) {
		t.Fatalf("任务行缺失应 ErrTaskRowMissing，实际 %v", err)
	}
	if _, err := svc.repo.GetByTaskID(ctx, 301); err != nil {
		t.Fatalf("失败事务应回滚、记录保留: %v", err)
	}
}

// TestProtectionGlobalOnUnreadableRecord 记录不可读：保护范围转全局（宁停勿写），修复后可恢复。
func TestProtectionGlobalOnUnreadableRecord(t *testing.T) {
	svc, db, workDir := newCommitTestService(t)
	ctx := context.Background()
	rec := entity.NewDownloadCommitJournal()
	rec.ExecutionID = "exec-broken"
	rec.TaskID = 401
	rec.Workdir = workDir
	rec.SiteKey = "pixiv"
	rec.SiteWorkID = "4001"
	rec.Mode = string(entity.DownloadCommitModeMixed)
	rec.Phase = string(entity.DownloadCommitPhaseRegistered)
	rec.State = string(entity.DownloadCommitPending)
	rec.ProtectPaths = "not-json"
	if err := svc.repo.Create(ctx, rec); err != nil {
		t.Fatalf("播种损坏记录失败: %v", err)
	}
	if _, err := svc.LoadProtection(ctx); err == nil {
		t.Fatal("不可读记录应使 LoadProtection 返回错误")
	}
	if !svc.GloballyBlocked() || !svc.TaskProtected(999) {
		t.Fatal("不可读记录应转全局保护（任意任务均阻断）")
	}
	if err := svc.CheckExecutionAllowed(ctx, 999); !errors.Is(err, ErrProtectionUncertain) {
		t.Fatalf("全局保护下任意任务应 ErrProtectionUncertain，实际 %v", err)
	}
	if _, complete := svc.ProtectedIngestIntentIDs(); complete {
		t.Fatal("全局保护下入库恢复保护投影应报告不完整（整轮跳过）")
	}
	// 修复记录后可重新加载恢复
	if err := db.Exec("UPDATE download_commit_journal SET protect_paths = '[]' WHERE task_id = ?", 401).Error; err != nil {
		t.Fatalf("修复记录失败: %v", err)
	}
	if p, err := svc.LoadProtection(ctx); err != nil || p.Global {
		t.Fatalf("修复后应正常加载: p=%+v err=%v", p, err)
	}
	if svc.TaskProtected(999) || !svc.TaskProtected(401) {
		t.Fatal("修复后仅关联任务受保护")
	}
}

// TestExecutionScopeSharesMutexOrder 恢复与执行共用同一互斥凭据顺序（作品复合键 + 文件键）。
func TestExecutionScopeSharesMutexOrder(t *testing.T) {
	svc, db, _ := newCommitTestService(t)
	ctx := context.Background()
	seedTaskRow(t, db, 501, 0)
	svc.SetMutex(resourceMutation.NewMutex())
	if _, err := svc.Register(ctx, RegisterParams{
		ExecutionID: "exec-guard", TaskID: 501, SiteKey: "pixiv", SiteWorkID: "5001",
		Mode: entity.DownloadCommitModeMixed, ProtectPaths: []string{"store/work/g/new.jpg"},
	}); err != nil {
		t.Fatalf("登记失败: %v", err)
	}
	if _, err := svc.AcquireExecutionScope(ctx, 501, "store/work/g/new.jpg"); !errors.Is(err, ErrTaskProtected) {
		t.Fatalf("受保护任务执行入口应被拒绝，实际 %v", err)
	}
	guard, err := svc.AcquireRecoveryScope(ctx, 501, "store/work/g/new.jpg")
	if err != nil {
		t.Fatalf("恢复入口应允许取得同一范围锁: %v", err)
	}
	if guard == nil {
		t.Fatal("注入互斥后恢复入口应返回锁凭据")
	}
	keys := guard.Keys()
	if len(keys) != 2 {
		t.Fatalf("应一次取得作品复合键 + 文件键，实际 %v", keys)
	}
	guard.Release()
	// 无关任务同一路径：保护判定不拦任务本身（路径仍受保护）
	if err := svc.CheckExecutionAllowed(ctx, 502); err != nil {
		t.Fatalf("无关任务不应被任务级保护拦截: %v", err)
	}
	if err := svc.CheckPathsAllowed(ctx, "store/work/g/new.jpg"); !errors.Is(err, ErrPathProtected) {
		t.Fatalf("受保护路径应被拦截，实际 %v", err)
	}
}

func TestNewExecutionIDUniqueAndValid(t *testing.T) {
	seen := make(map[string]struct{}, 100)
	for i := 0; i < 100; i++ {
		id := NewExecutionID()
		if err := ValidateExecutionID(id); err != nil {
			t.Fatalf("生成的执行编号不合法: %v", err)
		}
		if _, dup := seen[id]; dup {
			t.Fatalf("执行编号重复: %q", id)
		}
		seen[id] = struct{}{}
	}
	if ValidateExecutionID("../escape") == nil {
		t.Fatal("含路径片段的执行编号应被拒绝")
	}
}

// TestMarkCommittedConditionFailureRollsBackBusinessWrite 条件提交标记未命中（执行编号不符）：
// 调用方业务事务整体回滚——同事务的业务更新不落库，提交记录保持 pending 且未写实际 ID。
func TestMarkCommittedConditionFailureRollsBackBusinessWrite(t *testing.T) {
	svc, db, _ := newCommitTestService(t)
	ctx := context.Background()
	seedTaskRow(t, db, 601, 0)
	execID := NewExecutionID()
	if _, err := svc.Register(ctx, RegisterParams{ExecutionID: execID, TaskID: 601,
		SiteKey: "pixiv", SiteWorkID: "w1", Mode: entity.DownloadCommitModeWorkInfoOnly}); err != nil {
		t.Fatalf("登记失败: %v", err)
	}
	err := database.WithTransaction(db, func(tx *gorm.DB) error {
		tx = tx.WithContext(ctx)
		if e := tx.Exec("UPDATE task SET status = ? WHERE id = ?", 6, 601).Error; e != nil {
			return e
		}
		return svc.MarkCommitted(withTx(ctx, tx), CommitParams{TaskID: 601, ExecutionID: "stale-exec",
			ActualWorkID: 44, TargetStatus: 6})
	})
	if err == nil {
		t.Fatal("旧执行编号的条件提交标记必须失败")
	}
	if status, _ := taskStatusOf(t, db, 601); status != 0 {
		t.Fatalf("条件失效应整体回滚同事务业务更新，任务状态应为 0，实际 %d", status)
	}
	rec, ierr := svc.Inspect(ctx, 601, execID)
	if ierr != nil {
		t.Fatalf("记录应保留: %v", ierr)
	}
	if rec.State != string(entity.DownloadCommitPending) || rec.ActualWorkID != 0 || rec.CommittedAt != 0 {
		t.Fatalf("回滚后记录应保持 pending 且无实际 ID/提交标记: state=%s work=%d committedAt=%d",
			rec.State, rec.ActualWorkID, rec.CommittedAt)
	}
}
