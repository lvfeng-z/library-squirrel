package taskManager

// 阶段3 停止与提交权原子边界：提交权取得后到达的停止经既有应答通道原文回报且任务继续
// 提交；停止先取得执行权时执行面不再取得提交权并交控制面收口；整树逐叶判定，已提交权
// 叶继续运行、其余仍可停止，全部可执行叶均被拒时沿用单项失败应答。

import (
	"context"
	"errors"
	"testing"
	"time"

	domain "github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/task"
)

// noopGateRepo 最小 Repository 桩（父状态持久化调用落入空实现）
type noopGateRepo struct{}

func (noopGateRepo) ListTaskTreeCore(ctx context.Context, taskIds []int64, includeStatus ...task.TaskStatusEnum) ([]*domain.Task, error) {
	return nil, nil
}
func (noopGateRepo) SetTaskTreeStatus(ctx context.Context, taskIds []int64, status task.TaskStatusEnum, includeStatus ...task.TaskStatusEnum) (int64, error) {
	return 0, nil
}
func (noopGateRepo) BatchSetStatus(ctx context.Context, statuses map[int64]task.StatusUpdate) error {
	return nil
}
func (noopGateRepo) ListBySiteAndSiteWorkID(ctx context.Context, siteId int64, siteWorkId string) ([]*domain.Task, error) {
	return nil, nil
}

// commitRightStrategy 可观察的提交权取得策略：attempt 关闭时尝试取得提交权；取得则等 gate
// 关闭后 Finish，未取得（停止先行）直接返回不上报终态（交控制面）。
type commitRightStrategy struct {
	started chan struct{}
	attempt chan struct{}
	gate    chan struct{}
	result  chan bool
}

func (s *commitRightStrategy) Execute(h StrategyHandle) {
	g, ok := h.(CommitGateHandle)
	if !ok {
		h.Fail("句柄未实现提交权判定能力")
		return
	}
	close(s.started)
	<-s.attempt
	got := g.TryAcquireCommitRight()
	s.result <- got
	if !got {
		return
	}
	<-s.gate
	h.Finish()
}

// stopThenReturnStrategy 可停止叶：收到运行取消即返回（由控制面 handleStopCmd 收口）
type stopThenReturnStrategy struct {
	started chan struct{}
}

func (s *stopThenReturnStrategy) Execute(h StrategyHandle) {
	if s.started != nil {
		close(s.started)
	}
	<-h.RunCtx().Done()
}

// newGateTestManager 复用提交窗测试管理器（noop pusher/真实信号量/无提交锁依赖）
func newGateTestManager(t *testing.T, maxParallel int) *Manager {
	t.Helper()
	mgr, _, _ := newCommitWindowManager(t, maxParallel)
	mgr.repo = noopGateRepo{}
	return mgr
}

// TestStopAfterCommitRightRejectedTaskContinues 提交权取得后单项停止：返回既有错误原文,
// 任务继续提交并成功 Finished。
func TestStopAfterCommitRightRejectedTaskContinues(t *testing.T) {
	mgr := newGateTestManager(t, 2)
	strategy := &commitRightStrategy{started: make(chan struct{}), attempt: make(chan struct{}),
		gate: make(chan struct{}), result: make(chan bool, 1)}
	mt := dispatchWindowTask(t, mgr, 201, strategy)
	<-strategy.started
	close(strategy.attempt)
	if !<-strategy.result {
		t.Fatal("无停止请求时执行面应取得提交权")
	}
	if mt.GetState() != TaskStateProcessing {
		t.Fatalf("取得提交权时应处于处理中，实际 %s", taskStateName(mt.GetState()))
	}

	err := mgr.StopTaskTrees(context.Background(), []int64{201})

	if !errors.Is(err, ErrStopInCommitPhase) || err.Error() != "任务已进入提交阶段，停止未生效" {
		t.Fatalf("提交阶段停止应原文返回「任务已进入提交阶段，停止未生效」，实际 %v", err)
	}
	if got := mt.GetState(); got != TaskStateProcessing {
		t.Fatalf("停止未生效后任务应继续提交（Processing），实际 %s", taskStateName(got))
	}
	close(strategy.gate)
	waitFinished(t, mt, "提交中任务")

	// 重复停止在终态后沿用幂等逻辑（不报提交阶段错误）
	if err := mgr.StopTaskTrees(context.Background(), []int64{201}); err != nil {
		t.Fatalf("已终态任务的重复停止应幂等成功，实际 %v", err)
	}
}

// TestStopBeforeCommitRightWins 停止先取得执行权：执行面提交权取得失败，不再写正式结果，
// 任务按既有停止路径失败收口。
func TestStopBeforeCommitRightWins(t *testing.T) {
	mgr := newGateTestManager(t, 2)
	strategy := &commitRightStrategy{started: make(chan struct{}), attempt: make(chan struct{}),
		gate: make(chan struct{}), result: make(chan bool, 1)}
	mt := dispatchWindowTask(t, mgr, 202, strategy)
	<-strategy.started

	stopDone := make(chan error, 1)
	go func() { stopDone <- mgr.StopTaskTrees(context.Background(), []int64{202}) }()
	// 等 cmdWatcher 已以原子 CAS 取得停止权再让执行面尝试提交权
	deadline := time.Now().Add(3 * time.Second)
	for mt.commitGate.Load() != commitGateStopped {
		if time.Now().After(deadline) {
			t.Fatal("停止未按期取得执行权")
		}
		time.Sleep(time.Millisecond)
	}
	close(strategy.attempt)
	if got := <-strategy.result; got {
		t.Fatal("停止先行取得执行权后执行面不得再取得提交权")
	}
	if err := <-stopDone; err != nil {
		t.Fatalf("停止应收口成功，实际 %v", err)
	}
	if got := mt.GetState(); got != TaskStateFailed {
		t.Fatalf("停止后应为 Failed，实际 %s", taskStateName(got))
	}
}

// TestTreeStopPartial_CommitLeafContinuesOthersStop 整树逐叶判定：一个叶已取得提交权（停止
// 被拒、继续运行），另一个叶仍可停止；返回成功不使用户看到新增提示，树不被整树清理。
func TestTreeStopPartial_CommitLeafContinuesOthersStop(t *testing.T) {
	mgr := newGateTestManager(t, 3)
	parent := NewParentTask(210, "父任务")
	hold := &commitRightStrategy{started: make(chan struct{}), attempt: make(chan struct{}),
		gate: make(chan struct{}), result: make(chan bool, 1)}
	stopper := &stopThenReturnStrategy{started: make(chan struct{})}
	mtHold := dispatchWindowTask(t, mgr, 211, hold)
	mtStop := dispatchWindowTask(t, mgr, 212, stopper)
	mgr.mu.Lock()
	mtHold.parentId = 210
	mtStop.parentId = 210
	mgr.parentMap[210] = parent
	mgr.taskMap[211] = mtHold
	mgr.taskMap[212] = mtStop
	mgr.mu.Unlock()
	parent.AddChild(mtHold)
	parent.AddChild(mtStop)
	<-hold.started
	close(hold.attempt)
	if !<-hold.result {
		t.Fatal("持权叶应取得提交权")
	}
	<-stopper.started

	if err := mgr.StopTaskTrees(context.Background(), []int64{210}); err != nil {
		t.Fatalf("整树部分停止不应新增失败提示，实际 %v", err)
	}
	if got := mtStop.GetState(); got != TaskStateFailed {
		t.Fatalf("可停止叶应停止为 Failed，实际 %s", taskStateName(got))
	}
	if got := mtHold.GetState(); got != TaskStateProcessing {
		t.Fatalf("已取得提交权的叶应继续提交，实际 %s", taskStateName(got))
	}
	if _, ok := mgr.parentMap[210]; !ok {
		t.Fatal("存在提交中任务时不得清理父树")
	}
	close(hold.gate)
	waitFinished(t, mtHold, "持权叶")
}

// TestTreeStopAllLeavesInCommitReturnsSingleFailure 单父任务下全部活动子叶均已取得提交权：
// 沿用单项失败应答原文；已终态叶幂等且不计入分母。
func TestTreeStopAllLeavesInCommitReturnsSingleFailure(t *testing.T) {
	mgr := newGateTestManager(t, 3)
	parent := NewParentTask(220, "父任务")
	hold := &commitRightStrategy{started: make(chan struct{}), attempt: make(chan struct{}),
		gate: make(chan struct{}), result: make(chan bool, 1)}
	mtHold := dispatchWindowTask(t, mgr, 221, hold)
	// 已终态叶（直接构造并放入父树，不计入可执行叶分母）
	done := NewManagedTask(222, 220, domain.NewTask(), mgr.deps, mgr, mgr.semaphore)
	done.state.Store(int32(TaskStateFinished))
	mgr.mu.Lock()
	mtHold.parentId = 220
	mgr.parentMap[220] = parent
	mgr.taskMap[221] = mtHold
	mgr.mu.Unlock()
	parent.AddChild(mtHold)
	parent.AddChild(done)
	done.parentRef.Store(parent)
	<-hold.started
	close(hold.attempt)
	if !<-hold.result {
		t.Fatal("持权叶应取得提交权")
	}

	err := mgr.StopTaskTrees(context.Background(), []int64{220})

	if !errors.Is(err, ErrStopInCommitPhase) || err.Error() != "任务已进入提交阶段，停止未生效" {
		t.Fatalf("全部活动叶已取得提交权应返回原文单项失败，实际 %v", err)
	}
	if got := mtHold.GetState(); got != TaskStateProcessing {
		t.Fatalf("持权叶应继续运行，实际 %s", taskStateName(got))
	}
	close(hold.gate)
	waitFinished(t, mtHold, "持权叶")
}
