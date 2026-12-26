package taskManager

// 下载提交记录在任务控制面的接入：未收口记录阻断关联叶任务派发（无关任务继续）、
// 每个任务对象生成执行编号并经 StrategyHandle 暴露、叶终态写库携带执行编号。

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	domain "github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/downloadCommit"
	"github.com/library-squirrel/backend/task"
)

// filteredTaskRepo 按请求 ID 返回任务（真实仓储的树装载形态）；其余方法沿用 fakeBuiltinRepo。
type filteredTaskRepo struct {
	*fakeBuiltinRepo
	byID map[int64]*domain.Task
}

func newFilteredTaskRepo(tasks ...*domain.Task) *filteredTaskRepo {
	byID := make(map[int64]*domain.Task, len(tasks))
	for _, t := range tasks {
		byID[t.GetID()] = t
	}
	return &filteredTaskRepo{fakeBuiltinRepo: newFakeBuiltinRepo(tasks...), byID: byID}
}

func (r *filteredTaskRepo) ListTaskTreeCore(_ context.Context, taskIds []int64, _ ...task.TaskStatusEnum) ([]*domain.Task, error) {
	out := make([]*domain.Task, 0, len(taskIds))
	for _, id := range taskIds {
		if t, ok := r.byID[id]; ok {
			out = append(out, t)
		}
	}
	return out, nil
}

// fakeDownloadCommits 保护判定桩 + 叶终态写入记录桩
type fakeDownloadCommits struct {
	mu      sync.Mutex
	blocked map[int64]error
	calls   []downloadCommit.TerminalParams
}

func (f *fakeDownloadCommits) CheckExecutionAllowed(_ context.Context, taskID int64) error {
	if err, ok := f.blocked[taskID]; ok {
		return err
	}
	return nil
}

func (f *fakeDownloadCommits) CommitTaskTerminal(_ context.Context, p downloadCommit.TerminalParams) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, p)
	return nil
}

func (f *fakeDownloadCommits) callsSnapshot() []downloadCommit.TerminalParams {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]downloadCommit.TerminalParams(nil), f.calls...)
}

// TestDownloadCommitProtectionBlocksDispatchAndUnrelatedProceeds 未收口提交记录阻断关联
// 叶任务派发；不同任务的请求不受牵连（无关任务照常执行）。
func TestDownloadCommitProtectionBlocksDispatchAndUnrelatedProceeds(t *testing.T) {
	repo := newFilteredTaskRepo(newBuiltinTask(1, "demo"), newBuiltinTask(2, "demo"))
	strat := newScriptedStrategy("finish")
	guard := &fakeDownloadCommits{blocked: map[int64]error{1: downloadCommit.ErrTaskProtected}}
	mgr := NewManager(2, repo, NewNoopEventPusher(), &TaskDeps{Pusher: NewNoopEventPusher(), DownloadCommits: guard},
		map[string]ExecutionStrategy{"demo": strat}, nil, nil)
	defer func() { close(mgr.closeCh); <-mgr.flushDone }()

	err := mgr.StartTaskTrees(context.Background(), []int64{1})
	if !errors.Is(err, downloadCommit.ErrTaskProtected) {
		t.Fatalf("受保护任务派发应返回 ErrTaskProtected，实际 %v", err)
	}
	select {
	case <-strat.entered:
		t.Fatal("受保护任务不得被派发到执行面")
	case <-time.After(300 * time.Millisecond):
	}

	if err := mgr.StartTaskTrees(context.Background(), []int64{2}); err != nil {
		t.Fatalf("无关任务应可继续执行，实际 %v", err)
	}
	select {
	case <-strat.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("无关任务未被调度")
	}
	strat.release <- struct{}{}
	waitIdle(t, mgr, 3*time.Second)
}

// TestManagerCarriesExecutionIDToTerminalCommit 执行编号经 StrategyHandle 交给执行面，
// 叶终态写库携带同一编号；新执行轮（重建任务对象）换新编号。
func TestManagerCarriesExecutionIDToTerminalCommit(t *testing.T) {
	repo := newFilteredTaskRepo(newBuiltinTask(1, "demo"))
	strat := newScriptedStrategy("finish")
	guard := &fakeDownloadCommits{}
	mgr := NewManager(2, repo, NewNoopEventPusher(), &TaskDeps{Pusher: NewNoopEventPusher(), DownloadCommits: guard},
		map[string]ExecutionStrategy{"demo": strat}, nil, nil)
	defer func() { close(mgr.closeCh); <-mgr.flushDone }()

	runRound := func() (string, downloadCommit.TerminalParams) {
		t.Helper()
		before := len(guard.callsSnapshot())
		if err := mgr.StartTaskTrees(context.Background(), []int64{1}); err != nil {
			t.Fatalf("启动失败: %v", err)
		}
		select {
		case <-strat.entered:
		case <-time.After(3 * time.Second):
			t.Fatal("策略未被调度")
		}
		h := strat.lastHandle()
		execID := h.ExecutionID()
		if execID == "" {
			t.Fatal("执行句柄应携带本轮执行编号")
		}
		if err := downloadCommit.ValidateExecutionID(execID); err != nil {
			t.Fatalf("执行编号形态非法: %v", err)
		}
		strat.release <- struct{}{}
		waitIdle(t, mgr, 3*time.Second)
		calls := guard.callsSnapshot()
		if len(calls) != before+1 {
			t.Fatalf("叶终态写入应恰好一次，实际 %d（此前 %d）", len(calls), before)
		}
		call := calls[len(calls)-1]
		if call.TaskID != 1 || call.ExecutionID != execID || call.Status != int(task.TaskStatusFinished) {
			t.Fatalf("叶终态写入应携带本轮执行编号与终态，实际 %+v（期望执行编号 %s）", call, execID)
		}
		return execID, call
	}

	firstID, _ := runRound()
	secondID, _ := runRound()
	if firstID == secondID {
		t.Fatalf("新执行轮应生成新执行编号，两轮同为 %s", firstID)
	}
}
