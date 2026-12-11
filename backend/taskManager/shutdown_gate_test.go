package taskManager

// 程序退出阻断点（ShutdownGate）测试：注册项按序等待、单项失败不中断、ctx 超时传导；
// 按项预算（前一项耗尽自己的预算不挤占后一项）与未带上限登记的原行为保持；
// 任务模块自注册的优雅关闭阻断项——WaitAll 等待全部 Processing 任务暂停完成且 Paused
// 终刷落盘后返回。

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/library-squirrel/backend/task"
)

// TestShutdownGateWaitAllRunsAllRegistered 阻断点注册与等待：全部注册项按序执行，单项错误
// 不中断其余项并聚合返回；无注册项直通
func TestShutdownGateWaitAllRunsAllRegistered(t *testing.T) {
	g := NewShutdownGate()
	if err := g.WaitAll(context.Background()); err != nil {
		t.Fatalf("无注册项应直通返回 nil, 实际 %v", err)
	}

	var order []string
	g.Register("first", func(ctx context.Context) error {
		order = append(order, "first")
		return nil
	})
	g.Register("second", func(ctx context.Context) error {
		order = append(order, "second")
		return errors.New("样例失败")
	})
	g.Register("third", func(ctx context.Context) error {
		order = append(order, "third")
		return nil
	})

	err := g.WaitAll(context.Background())
	if err == nil {
		t.Fatal("含失败项应返回聚合错误")
	}
	if len(order) != 3 || order[0] != "first" || order[1] != "second" || order[2] != "third" {
		t.Fatalf("全部注册项应按序执行且失败不中断, 实际 %v", order)
	}
}

// TestShutdownGateWaitAllTimeoutPropagates 整体等待有界：ctx 到期传导给等待中的注册项，
// 注册项按取消返回、WaitAll 聚合上报
func TestShutdownGateWaitAllTimeoutPropagates(t *testing.T) {
	g := NewShutdownGate()
	g.Register("blocked", func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := g.WaitAll(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("应聚合上报 ctx 超时, 实际 %v", err)
	}
}

// TestShutdownGatePerItemBudgetIsolated 闸门按项预算：前一带预算项耗尽自己的预算（按自己的
// ctx 到期返回超时），后一带预算项仍按自己的预算起算等待——不被前项挤占（等待时长落在本项
// 预算窗口内，既非被挤到接近零、也非沿用调用方整体时限）
func TestShutdownGatePerItemBudgetIsolated(t *testing.T) {
	g := NewShutdownGate()
	// first：80ms 预算，阻塞到自己的 ctx 结束（模拟任务暂停用满自己的预算）
	firstDone := make(chan time.Duration, 1)
	g.RegisterWithBudget("first", 80*time.Millisecond, func(ctx context.Context) error {
		start := time.Now()
		<-ctx.Done()
		firstDone <- time.Since(start)
		return ctx.Err()
	})
	// second：150ms 预算，同样阻塞到自己的 ctx 结束（若被 first 挤占只能等到调用方余量，
	// 若预算不生效则等到调用方整体时限）
	secondDone := make(chan time.Duration, 1)
	g.RegisterWithBudget("second", 150*time.Millisecond, func(ctx context.Context) error {
		start := time.Now()
		<-ctx.Done()
		secondDone <- time.Since(start)
		return ctx.Err()
	})

	// 调用方时限宽裕（大于两项预算之和）：各项只受自己的预算约束
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := g.WaitAll(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("两项均按自己的预算超时, 应聚合上报 DeadlineExceeded, 实际 %v", err)
	}

	firstDur := <-firstDone
	if firstDur < 50*time.Millisecond || firstDur > 130*time.Millisecond {
		t.Fatalf("前一项应按自己的 80ms 预算到期, 实际 %v", firstDur)
	}
	secondDur := <-secondDone
	if secondDur < 100*time.Millisecond || secondDur > 250*time.Millisecond {
		t.Fatalf("前一项耗尽自己的预算后, 后一项应仍按自己的 150ms 预算等待, 实际 %v", secondDur)
	}
}

// TestShutdownGateUnbudgetedKeepsCallerContext 未带上限的登记保持原行为：等待拿到的是
// 调用方的原始上下文（deadline 即调用方 ctx 的 deadline），不因其它项带预算而改变
func TestShutdownGateUnbudgetedKeepsCallerContext(t *testing.T) {
	g := NewShutdownGate()
	gotCtx := make(chan context.Context, 1)
	g.Register("unbudgeted", func(ctx context.Context) error {
		gotCtx <- ctx
		return nil
	})
	// 混入一个带预算项：无预算项仍拿调用方原始 ctx（不受按项派生影响）
	g.RegisterWithBudget("budgeted", 10*time.Millisecond, func(ctx context.Context) error {
		return nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	if err := g.WaitAll(ctx); err != nil {
		t.Fatalf("两项均应成功完成: %v", err)
	}
	select {
	case received := <-gotCtx:
		want, wantOK := ctx.Deadline()
		got, gotOK := received.Deadline()
		if !wantOK || !gotOK || !got.Equal(want) {
			t.Fatalf("无预算项应沿用调用方原始上下文, 调用方 deadline=%v 实收 deadline=%v", want, got)
		}
	default:
		t.Fatal("无预算项应被等待执行")
	}
}

// TestManagerShutdownGateWaitsTasksPaused 任务模块自注册的退出阻断项：WaitAll 等待全部
// Processing 任务暂停完成且 Paused 终刷落盘（终刷先于返回）。经 newManagedTask 生产构造
// 接线状态回调（Paused 进批量通道，由关闭终刷落盘）
func TestManagerShutdownGateWaitsTasksPaused(t *testing.T) {
	repo := newFakeBuiltinRepo()
	strat := &slowNotifyStrategy{notifyDelay: 100 * time.Millisecond}
	mgr := NewManager(2, repo, NewNoopEventPusher(), &TaskDeps{Pusher: NewNoopEventPusher()},
		map[string]ExecutionStrategy{"demo": strat}, nil, nil)
	// 优雅关闭经 gate 触发，closeCh 由其内部收口关闭，测试不再补 close

	tasks := make([]*ManagedTask, 0, 2)
	for i := int64(1); i <= 2; i++ {
		mt := mgr.newManagedTask(newBuiltinTask(i, "demo"))
		if mt == nil {
			t.Fatalf("任务 %d 构建失败", i)
		}
		mt.setState(TaskStateProcessing)
		mgr.mu.Lock()
		mgr.taskMap[i] = mt
		mgr.mu.Unlock()
		tasks = append(tasks, mt)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := mgr.ShutdownGate().WaitAll(ctx); err != nil {
		t.Fatalf("退出阻断等待失败: %v", err)
	}
	for i, mt := range tasks {
		if mt.GetState() != TaskStatePaused {
			t.Fatalf("任务 %d 应暂停, 实际 %s", i+1, taskStateName(mt.GetState()))
		}
		u, ok := repo.statusOf(mt.taskId)
		if !ok || u.Status != task.TaskStatusPaused {
			t.Fatalf("任务 %d 暂停应终刷落盘, 实际 %+v ok=%v", mt.taskId, u, ok)
		}
	}
	// 收尾测试对象：退出驻留 actor
	for _, mt := range tasks {
		mt.cancel()
	}
}

// TestGracefulShutdownSettlesParkedTasks 关闭收口判定含无在途执行的驻留态：等待队列的
// Waiting（关闭起始已取消）与未派发的 Created 不阻塞收口——按稳定态等待会耗尽全部
// 等待预算（进程滞留到超时），有界 ctx 内应即刻收口返回
func TestGracefulShutdownSettlesParkedTasks(t *testing.T) {
	repo := newFakeBuiltinRepo()
	strat := &slowNotifyStrategy{notifyDelay: 50 * time.Millisecond}
	mgr := NewManager(2, repo, NewNoopEventPusher(), &TaskDeps{Pusher: NewNoopEventPusher()},
		map[string]ExecutionStrategy{"demo": strat}, nil, nil)

	// running：Processing 任务（被暂停收口）
	running := mgr.newManagedTask(newBuiltinTask(1, "demo"))
	running.setState(TaskStateProcessing)
	// queued：等待队列中的 Waiting 任务（关闭起始被取消，状态停留 Waiting）
	queued := mgr.newManagedTask(newBuiltinTask(2, "demo"))
	queued.setState(TaskStateWaiting)
	// idle：整树加载未派发的 Created 兄弟
	idle := mgr.newManagedTask(newBuiltinTask(3, "demo"))
	mgr.mu.Lock()
	mgr.taskMap[1] = running
	mgr.taskMap[2] = queued
	mgr.taskMap[3] = idle
	mgr.waitingQueue = []*ManagedTask{queued}
	mgr.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := mgr.GracefulShutdown(ctx); err != nil {
		t.Fatalf("优雅关闭应在有界预算内收口: %v", err)
	}
	if running.GetState() != TaskStatePaused {
		t.Fatalf("Processing 任务应暂停, 实际 %s", taskStateName(running.GetState()))
	}
	if queued.GetState() != TaskStateWaiting || idle.GetState() != TaskStateCreated {
		t.Fatalf("驻留任务状态不应被改写, 实际 queued=%s idle=%s",
			taskStateName(queued.GetState()), taskStateName(idle.GetState()))
	}
	for _, mt := range []*ManagedTask{running, queued, idle} {
		mt.cancel()
	}
}
