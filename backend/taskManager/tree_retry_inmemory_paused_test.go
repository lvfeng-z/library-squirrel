package taskManager

// 树重试派发范围回归测试（tree-mixed2 缺口）：整树重试命中已加载父单元（父/叶仍驻留内存，
// 如成功/失败/暂停混合树的暂停叶等恢复）时，暂停成员必须随重派进入恢复（dispatch 对
// Paused/Pausing 投 cmdResume）、终态成员按重试语义重建重跑——不得静默零派发。
// 锚定缺陷形态：repair 前输者路径整树请求仅补派从未派发的 Created 兄弟，驻留 Paused 成员
// 被跳过，重试调用返回 success 但零状态变更。

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/library-squirrel/backend/task"
)

// roundScriptStrategy 两轮脚本策略：每次 Execute 通知 entered 并阻塞至 release；release 后
// 按 mode 决定是否上报（finish → Finish / 其他 → 不上报，供暂停中断收口）。mode 可在轮间
// 安全切换（读经 mu）
type roundScriptStrategy struct {
	mu      sync.Mutex
	mode    string
	execs   int
	handles []StrategyHandle
	entered chan struct{}
	release chan struct{}
}

func newRoundScriptStrategy(mode string) *roundScriptStrategy {
	return &roundScriptStrategy{mode: mode, entered: make(chan struct{}, 4), release: make(chan struct{}, 4)}
}

func (s *roundScriptStrategy) Execute(h StrategyHandle) {
	s.mu.Lock()
	s.execs++
	s.handles = append(s.handles, h)
	s.mu.Unlock()
	s.entered <- struct{}{}
	<-s.release
	s.mu.Lock()
	mode := s.mode
	s.mu.Unlock()
	if mode == "finish" {
		h.Finish()
	}
}

func (s *roundScriptStrategy) lastHandle() StrategyHandle {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.handles) == 0 {
		return nil
	}
	return s.handles[len(s.handles)-1]
}

func (s *roundScriptStrategy) setMode(mode string) {
	s.mu.Lock()
	s.mode = mode
	s.mu.Unlock()
}

func (s *roundScriptStrategy) execCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.execs
}

// waitTaskGone 轮询等待任务对象从内存清理（终态兄弟重建重跑的前提：claimTask 不复用滞留对象）
func waitTaskGone(t *testing.T, mgr *Manager, taskId int64, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := mgr.GetTaskState(taskId); err != nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("任务 %d 未从内存清理（终态对象滞留 taskMap）", taskId)
}

// TestRetryTreeWithInMemoryPausedLeafDispatchesResume 整树重试命中已加载父单元：驻留
// Paused 叶子被恢复重跑（第二轮进入执行）、已终态叶子按重试语义重建重跑——两叶均再执行，
// 整树重试不再零派发
func TestRetryTreeWithInMemoryPausedLeafDispatchesResume(t *testing.T) {
	stratA := newRoundScriptStrategy("interrupt") // 叶 1：首轮暂停、次轮完成
	stratB := newScriptedStrategy("finish")       // 叶 2：完成
	repo := newFakeBuiltinRepo(
		newParentTaskRow(10, "demoA"),
		newLeafTaskRow(1, 10, "demoA"),
		newLeafTaskRow(2, 10, "demoB"),
	)
	mgr := NewManager(2, repo, NewNoopEventPusher(), &TaskDeps{Pusher: NewNoopEventPusher()},
		map[string]ExecutionStrategy{"demoA": stratA, "demoB": stratB}, nil, nil)
	defer func() { close(mgr.closeCh); <-mgr.flushDone }()

	// 第一轮整树启动：两叶都进入执行
	if err := mgr.StartTaskTrees(context.Background(), []int64{10}); err != nil {
		t.Fatalf("启动失败: %v", err)
	}
	<-stratA.entered
	<-stratB.entered
	h1 := stratA.lastHandle()
	if h1 == nil {
		t.Fatal("叶 1 执行句柄缺失")
	}
	// 叶 2 完成（终态落盘），同步 DB 行真值（真实库中该叶已是 Finished）
	stratB.release <- struct{}{}
	waitRepoStatus(t, repo, 2, task.TaskStatusFinished, 3*time.Second)
	for _, tr := range repo.tasks {
		if tr.GetID() == 2 {
			tr.Status = int(TaskStateFinished)
		}
	}
	// 叶 1 暂停：runCtx 取消后释放（interrupt 不上报）→ Paused，父/叶驻留内存
	pauseDone := make(chan error, 1)
	go func() { pauseDone <- mgr.PauseTaskTrees(context.Background(), []int64{1}) }()
	waitRunCtxCanceled(t, h1)
	stratA.release <- struct{}{}
	if err := <-pauseDone; err != nil {
		t.Fatalf("暂停失败: %v", err)
	}
	waitState(t, mgr, 1, TaskStatePaused, 3*time.Second)
	waitTaskGone(t, mgr, 2, 3*time.Second)

	// 整树重试（父单元已加载——修复前输者路径跳过 Paused 成员零派发）
	if err := mgr.RetryTaskTrees(context.Background(), []int64{10}); err != nil {
		t.Fatalf("重试失败: %v", err)
	}
	// 暂停叶被恢复（第二轮进入执行）、终态叶被重建重跑
	stratA.setMode("finish")
	<-stratA.entered
	<-stratB.entered
	stratA.release <- struct{}{}
	stratB.release <- struct{}{}
	waitIdle(t, mgr, 5*time.Second)
	if stratA.execCount() != 2 || stratB.execCount() != 2 {
		t.Fatalf("两叶均应再执行一轮: A=%d B=%d", stratA.execCount(), stratB.execCount())
	}
	for _, id := range []int64{1, 2} {
		if u, ok := repo.statusOf(id); !ok || u.Status != task.TaskStatusFinished {
			t.Fatalf("子任务 %d 重试后应完成落盘: %+v ok=%v", id, u, ok)
		}
	}
}

// TestRetryLeafTargetWithInMemoryPausedLeafResume 单独重试驻留 Paused 叶子（leafSet 非空
// 输者路径）：请求叶子被恢复重跑，不按「运行中任务」静默跳过
func TestRetryLeafTargetWithInMemoryPausedLeafResume(t *testing.T) {
	stratA := newRoundScriptStrategy("interrupt")
	repo := newFakeBuiltinRepo(
		newParentTaskRow(20, "demoA"),
		newLeafTaskRow(3, 20, "demoA"),
	)
	mgr := NewManager(1, repo, NewNoopEventPusher(), &TaskDeps{Pusher: NewNoopEventPusher()},
		map[string]ExecutionStrategy{"demoA": stratA}, nil, nil)
	defer func() { close(mgr.closeCh); <-mgr.flushDone }()

	if err := mgr.StartTaskTrees(context.Background(), []int64{3}); err != nil {
		t.Fatalf("启动失败: %v", err)
	}
	<-stratA.entered
	h := stratA.lastHandle()
	pauseDone := make(chan error, 1)
	go func() { pauseDone <- mgr.PauseTaskTrees(context.Background(), []int64{3}) }()
	waitRunCtxCanceled(t, h)
	stratA.release <- struct{}{}
	if err := <-pauseDone; err != nil {
		t.Fatalf("暂停失败: %v", err)
	}
	waitState(t, mgr, 3, TaskStatePaused, 3*time.Second)

	stratA.setMode("finish")
	if err := mgr.RetryTaskTrees(context.Background(), []int64{3}); err != nil {
		t.Fatalf("重试失败: %v", err)
	}
	<-stratA.entered
	stratA.release <- struct{}{}
	waitIdle(t, mgr, 5*time.Second)
	if stratA.execCount() != 2 {
		t.Fatalf("驻留 Paused 叶子重试应被恢复重跑: execs=%d", stratA.execCount())
	}
	if u, ok := repo.statusOf(3); !ok || u.Status != task.TaskStatusFinished {
		t.Fatalf("叶子 3 重试后应完成落盘: %+v ok=%v", u, ok)
	}
}
