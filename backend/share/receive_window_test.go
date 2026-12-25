package share

// 阶段5 实际分享接收路径 × 受保护提交窗口定向测试（计划 §3.4 导入行、§7.1 交叉业务入口
// 「实际分享接收」）：真实 ReceiveExecution.Execute 全链（发布→子任务执行→回灌导入）中，
// 替换导入在 Ingest 提交相位前经 importer.OpenCommitWindow 建立作品+受害者+目标文件互斥、
// 锁内重新核对并软删（持锁原语）；重验判定目标已删除时可判定失败且互斥释放。互斥为真实
// resourceMutation.Mutex。两态由阶段验证命令重复运行覆盖。

import (
	"context"
	"sync"
	"testing"

	"github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/duplicate"
	"github.com/library-squirrel/backend/export"
	importer "github.com/library-squirrel/backend/import"
	"github.com/library-squirrel/backend/resourceMutation"
	"github.com/library-squirrel/backend/taskManager"
)

// windowedIngestor 回灌导入桩（窗口通路）：把 opts.CommitWindow 真实调用起来（生产 Ingestor
// 在相位二后调用的同一契约），记录钩子产物
type windowedIngestor struct {
	mu          sync.Mutex
	called      int
	hookRan     bool
	hookErr     error
	hookTargets []string
	optsNil     bool
}

func (f *windowedIngestor) Ingest(ctx context.Context, manifest *export.Manifest, fileSource importer.FileSource,
	staging importer.IngestStaging, opts *importer.IngestOptions) (*importer.ImportResult, error) {
	f.mu.Lock()
	f.called++
	f.mu.Unlock()
	if opts == nil {
		f.mu.Lock()
		f.optsNil = true
		f.mu.Unlock()
		return &importer.ImportResult{}, nil
	}
	if opts.CommitWindow != nil {
		if err := opts.CommitWindow(ctx, []string{"store/work/x/new.png"}); err != nil {
			f.mu.Lock()
			f.hookErr = err
			f.mu.Unlock()
			return nil, err
		}
		f.mu.Lock()
		f.hookRan = true
		f.mu.Unlock()
	}
	return &importer.ImportResult{}, nil
}

func (f *windowedIngestor) snapshot() (called int, hookRan bool, hookErr error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.called, f.hookRan, f.hookErr
}

// TestReceiveExecutionImportRunsProtectedCommitWindow 实际分享接收替换流：受保护提交窗口在
// 导入提交相位前建立（真实互斥），锁内重验放行（授权冲突仍在），窗口内软删经持锁原语并
// 登记回滚清单；收口后互斥无泄漏持有
func TestReceiveExecutionImportRunsProtectedCommitWindow(t *testing.T) {
	env := startReceiveEnv(t, SharePublishOptions{})
	checker := &fakeDuplicateChecker{results: [][]duplicate.DuplicateCheckResult{
		{hitConflict(500, "已存在作品", []string{entity.StoreTypeImage})}, // PlanReplace 查重
		{hitConflict(500, "已存在作品", []string{entity.StoreTypeImage})}, // 窗口锁内重验（冲突仍在→授权覆盖）
	}}
	ops := &fakeReplaceOps{victimBase: 900}
	h, cancel, _ := env.buildReceiveHandle(t, "")
	defer cancel()
	// 导入桩预置新建行清单（对齐真实 ingest 建行后透出形态）
	h.confirmDecision = taskManager.ReplaceDecisionReplace

	muts := resourceMutation.NewMutex()
	wi := &windowedIngestor{}
	exec := NewReceiveExecution(env.recvSvc, env.shareTasks, wi, checker, ops, muts, nil)

	finished, failed := waitExecuteDone(t, h, exec)
	if !finished {
		t.Fatalf("替换流应成功收口，实际 failed: %s", failed)
	}
	if called, hookRan, hookErr := wi.snapshot(); called != 1 || !hookRan || hookErr != nil {
		t.Fatalf("提交窗钩子应在导入提交相位前真实执行: called=%d hookRan=%v hookErr=%v", called, hookRan, hookErr)
	}
	ops.mu.Lock()
	if len(ops.softCalls) != 1 || ops.softCalls[0].workID != 500 {
		ops.mu.Unlock()
		t.Fatalf("窗口内软删应走替换链(本库作品 500)，实际 %+v", ops.softCalls)
	}
	ops.mu.Unlock()
	h.mu.Lock()
	if h.rollback == nil || len(h.rollback.Victims) != 1 || h.rollback.Victims[0].StoreID != 900 {
		h.mu.Unlock()
		t.Fatalf("窗口内软删应登记回滚清单，实际 %+v", h.rollback)
	}
	h.mu.Unlock()
	// 收口后互斥释放：受害者键可即时取得（无泄漏持有）
	if g, ok := muts.TryAcquire(resourceMutation.FileLockKey(env.recvDir, "store/work/x.png")); !ok {
		t.Fatal("收口后互斥应释放（无泄漏持有）")
	} else {
		g.Release()
	}
}

// TestReceiveExecutionImportWindowRejectsDeletedWork 窗口锁内重验可判定失败（目标作品已被
// 删除）：导入显式失败、零软删零登记、互斥释放（不静默继续、不以已删 ID 挂载）
func TestReceiveExecutionImportWindowRejectsDeletedWork(t *testing.T) {
	env := startReceiveEnv(t, SharePublishOptions{})
	checker := &fakeDuplicateChecker{results: [][]duplicate.DuplicateCheckResult{
		{hitConflict(500, "已存在作品", []string{entity.StoreTypeImage})},
		{{Class: duplicate.DuplicateMiss}}, // 窗口重验：目标已被删除
	}}
	ops := &fakeReplaceOps{victimBase: 900}
	h, cancel, _ := env.buildReceiveHandle(t, "")
	defer cancel()
	h.confirmDecision = taskManager.ReplaceDecisionReplace

	muts := resourceMutation.NewMutex()
	wi := &windowedIngestor{}
	exec := NewReceiveExecution(env.recvSvc, env.shareTasks, wi, checker, ops, muts, nil)

	finished, failed := waitExecuteDone(t, h, exec)
	if finished {
		t.Fatal("目标已删除应可判定失败收口")
	}
	if failed == "" {
		t.Fatal("失败应上报用户可读文案")
	}
	if _, hookRan, hookErr := wi.snapshot(); hookRan || hookErr == nil {
		t.Fatalf("窗口钩子应失败返回: hookRan=%v hookErr=%v", hookRan, hookErr)
	}
	ops.mu.Lock()
	if len(ops.softCalls) != 0 {
		ops.mu.Unlock()
		t.Fatalf("重验拒绝不应软删，实际 %+v", ops.softCalls)
	}
	ops.mu.Unlock()
	h.mu.Lock()
	if h.rollback != nil {
		h.mu.Unlock()
		t.Fatalf("重验拒绝不应登记回滚，实际 %+v", h.rollback)
	}
	h.mu.Unlock()
	if g, ok := muts.TryAcquire(resourceMutation.FileLockKey(env.recvDir, "store/work/x.png")); !ok {
		t.Fatal("拒绝后互斥应释放（无泄漏持有）")
	} else {
		g.Release()
	}
}
