package downloadCommit

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/database"

	"gorm.io/gorm"
)

// recordingOutboxPublisher 记录投递次数并可在前 N 次失败
type recordingOutboxPublisher struct {
	mu        sync.Mutex
	calls     int
	failFirst int
	delivered map[string]int
}

func (p *recordingOutboxPublisher) DeliverOnce(ctx context.Context, eventKey, eventType string, subjectID int64, payload string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	if p.failFirst > 0 {
		p.failFirst--
		return errors.New("injected publish failure")
	}
	if p.delivered == nil {
		p.delivered = make(map[string]int)
	}
	p.delivered[eventKey]++
	return nil
}

// TestOutboxEnqueuePublishRetryAndReplay 待发事件在业务事务内登记（事务外拒绝），投递失败
// 保留待发行待启动重放，成功后删除；稳定事件键唯一，重复登记幂等。
func TestOutboxEnqueuePublishRetryAndReplay(t *testing.T) {
	svc, db, _ := newCommitTestService(t)
	ctx := context.Background()
	publisher := &recordingOutboxPublisher{failFirst: 1}
	svc.SetOutboxPublisher(publisher)

	params := OutboxParams{EventKey: "exec-ob-1:work_ingested:88", ExecutionID: "exec-ob-1",
		TaskID: 881, EventType: "work_ingested", SubjectID: 88, Payload: `{"workId":88}`}
	// 事务外登记必须拒绝
	if err := svc.EnqueueOutbox(ctx, params); err == nil {
		t.Fatal("EnqueueOutbox 应在调用方事务内调用，事务外必须拒绝")
	}
	err := database.WithTransaction(db, func(tx *gorm.DB) error {
		return svc.EnqueueOutbox(withTx(ctx, tx), params)
	})
	if err != nil {
		t.Fatalf("事务内登记待发事件失败: %v", err)
	}
	// 同事件键重复登记幂等忽略
	err = database.WithTransaction(db, func(tx *gorm.DB) error {
		return svc.EnqueueOutbox(withTx(ctx, tx), params)
	})
	if err != nil {
		t.Fatalf("重复登记应幂等: %v", err)
	}
	var count int64
	if err := db.Model(entity.NewDownloadCommitOutbox()).Where("event_key = ?", params.EventKey).Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("稳定事件键应只登记一条: count=%d err=%v", count, err)
	}

	// 第一次投递失败：待发行保留（attempts 递增），不得丢事件
	if rep := svc.PublishOutbox(ctx); rep.Failed != 1 || rep.Delivered != 0 {
		t.Fatalf("首次投递应失败并保留待发行: %+v", rep)
	}
	var row entity.DownloadCommitOutbox
	if err := db.Where("event_key = ?", params.EventKey).Take(&row).Error; err != nil {
		t.Fatalf("投递失败后待发行应保留: %v", err)
	}
	if row.Attempts != 1 || row.LastError == "" {
		t.Fatalf("待发行应记录失败尝试: attempts=%d err=%q", row.Attempts, row.LastError)
	}
	// 重放成功：投递并删除待发行
	if rep := svc.PublishOutbox(ctx); rep.Delivered != 1 || rep.Failed != 0 {
		t.Fatalf("重放应成功投递一条: %+v", rep)
	}
	if err := db.Model(entity.NewDownloadCommitOutbox()).Where("event_key = ?", params.EventKey).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("投递成功后待发行应删除: count=%d err=%v", count, err)
	}
	if publisher.delivered[params.EventKey] != 1 {
		t.Fatalf("接收端应收到一次投递: %v", publisher.delivered)
	}
}

// TestStagingCleanupCredentialRetriesAcrossRestarts 暂存清理失败凭据：连续两次重启重试仍
// 失败时保留并累计 attempts，第三次成功后删除凭据；其他任务暂存文件保持完整。
func TestStagingCleanupCredentialRetriesAcrossRestarts(t *testing.T) {
	svc, db, workDir := newCommitTestService(t)
	ctx := context.Background()
	stagingRel := "staging/download/501"
	dir := filepath.Join(workDir, filepath.FromSlash(stagingRel))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "image_000.png"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	otherDir := filepath.Join(workDir, "staging", "download", "502")
	if err := os.MkdirAll(otherDir, 0o755); err != nil {
		t.Fatal(err)
	}
	otherFile := filepath.Join(otherDir, "image_000.png")
	if err := os.WriteFile(otherFile, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := svc.EnqueueStagingCleanup(ctx, 501, stagingRel, "injected cleanup failure"); err != nil {
		t.Fatalf("登记清理凭据失败: %v", err)
	}
	orig := removeStagingPath
	defer func() { removeStagingPath = orig }()
	removeStagingPath = func(string) error { return errors.New("injected remove failure") }

	// 连续两次重启重试失败：凭据保留、attempts 累计
	for i := 1; i <= 2; i++ {
		rep := svc.RetryStagingCleanups(ctx)
		if rep.Scanned != 1 || rep.Failed != 1 || rep.Cleaned != 0 {
			t.Fatalf("第 %d 次重试失败应保留凭据: %+v", i, rep)
		}
	}
	var cred entity.DownloadCommitCleanup
	if err := db.Where("task_id = ?", 501).Take(&cred).Error; err != nil {
		t.Fatalf("失败两次后凭据应保留: %v", err)
	}
	if cred.Attempts != 2 || cred.LastError == "" {
		t.Fatalf("凭据应累计尝试与失败原因: attempts=%d err=%q", cred.Attempts, cred.LastError)
	}

	// 第三次重启：清理成功 → 删除凭据；其他任务文件完整
	removeStagingPath = orig
	rep := svc.RetryStagingCleanups(ctx)
	if rep.Scanned != 1 || rep.Cleaned != 1 || rep.Failed != 0 {
		t.Fatalf("清理成功应收口凭据: %+v", rep)
	}
	var cnt int64
	if err := db.Model(entity.NewDownloadCommitCleanup()).Count(&cnt).Error; err != nil || cnt != 0 {
		t.Fatalf("成功后凭据应删除: count=%d err=%v", cnt, err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("成功清理后任务暂存目录应不存在: %v", err)
	}
	if data, err := os.ReadFile(otherFile); err != nil || string(data) != "keep" {
		t.Fatalf("其他任务暂存文件应完整: data=%q err=%v", data, err)
	}
	if rep2 := svc.RetryStagingCleanups(ctx); rep2.Scanned != 0 {
		t.Fatalf("凭据删除后重复重试应无操作: %+v", rep2)
	}
}

// TestPendingCommitMissingBackupOpRecovers Attach 之后、persistentStore 创建替换操作记录
// 之前崩溃：关联操作记录缺失表示旧文件移动从未开始，按已补偿处理并自动收口（写中断失败
// 终态 + 销记），记录不永久滞留。
func TestPendingCommitMissingBackupOpRecovers(t *testing.T) {
	svc, db, _ := newCommitTestService(t)
	ctx := context.Background()
	seedTaskRow(t, db, 711, 0)
	fake := &fakeMutationRecovery{stages: map[string]string{}}
	svc.SetMutationRecovery(fake)
	execID := "exec-missing-op-1"
	if _, err := svc.Register(ctx, RegisterParams{ExecutionID: execID, TaskID: 711,
		SiteKey: "pixiv", SiteWorkID: "7111", Mode: entity.DownloadCommitModeMixed}); err != nil {
		t.Fatalf("登记失败: %v", err)
	}
	if err := svc.AttachBackupOperations(ctx, 711, execID, []string{"op-never-created"}, nil); err != nil {
		t.Fatalf("关联尚未创建的操作记录失败: %v", err)
	}
	report, err := svc.RecoverStartup(ctx)
	if err != nil {
		t.Fatalf("RecoverStartup: %v", err)
	}
	if report.Failed != 0 || report.Closed != 1 {
		t.Fatalf("缺失操作记录应按未开始移动自动收口: %+v", report)
	}
	if _, err := svc.Inspect(ctx, 711, execID); err == nil {
		t.Fatal("收口后提交记录应已删除")
	}
	status, msg := taskStatusOf(t, db, 711)
	if status != 7 || !strings.Contains(msg.String, InterruptedBeforeCommitMessage) {
		t.Fatalf("应写中断失败终态: status=%d msg=%q", status, msg.String)
	}
}

// seedParentChildRow 播种带 pid/has_child 的任务行
func seedParentChildRow(t *testing.T, db *gorm.DB, id, pid int64, hasChild bool, status int) {
	t.Helper()
	row := entity.NewTask()
	row.SetID(id)
	row.TaskName = sql.NullString{String: "父状态重算样例", Valid: true}
	row.Status = status
	row.HasChild = sql.NullBool{Bool: hasChild, Valid: true}
	if pid > 0 {
		row.Pid = sql.NullInt64{Int64: pid, Valid: true}
	}
	if err := db.Create(row).Error; err != nil {
		t.Fatalf("播种任务行 %d 失败: %v", id, err)
	}
}

// TestCommitTaskTerminalRecomputesParentFromLeaves 叶终态同事务按兄弟叶状态重算父状态；
// 仍有非终态兄弟时不动父行。父状态从叶重算（事务内可见兄弟），启动重算为中断补齐。
func TestCommitTaskTerminalRecomputesParentFromLeaves(t *testing.T) {
	svc, db, _ := newCommitTestService(t)
	ctx := context.Background()
	seedParentChildRow(t, db, 801, 0, true, 2)
	seedParentChildRow(t, db, 802, 801, false, 0)
	seedParentChildRow(t, db, 803, 801, false, 0)

	// 第一个叶终态：仍有非终态兄弟 → 父状态不动
	if err := svc.CommitTaskTerminal(ctx, TerminalParams{TaskID: 802, Status: 6}); err != nil {
		t.Fatalf("CommitTaskTerminal 802: %v", err)
	}
	if status, _ := taskStatusOf(t, db, 801); status != 2 {
		t.Fatalf("仍有非终态兄弟时父行不应被改动，实际 %d", status)
	}
	// 第二个叶终态：全部完成 → 父状态重算为 Finished
	if err := svc.CommitTaskTerminal(ctx, TerminalParams{TaskID: 803, Status: 6}); err != nil {
		t.Fatalf("CommitTaskTerminal 803: %v", err)
	}
	if status, _ := taskStatusOf(t, db, 801); status != 6 {
		t.Fatalf("叶终态事务提交后父状态应从叶重算为 Finished(6)，实际 %d", status)
	}
}
