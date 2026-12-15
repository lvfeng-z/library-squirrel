package taskManager

import (
	"context"
	"errors"
	"testing"
	"time"

	domain "github.com/library-squirrel/backend/base/model/entity"
)

// 本文件为执行入口创建状态守卫测试：请求任务所属树尚未创建完成（创建中）或已放弃
//（待清理）时，开始/重试/恢复/重下载入口在派发（及修改执行设置）前拒绝；直接请求
// 子任务按所属父任务判定；创建状态可执行（默认值）的树不受影响。

// newCreationBlockedRepo 组装守卫测试仓储：父任务 + 两子任务，父行创建状态由用例给定
func newCreationBlockedRepo(creationStatus int) (*fakeBuiltinRepo, *domain.Task, *domain.Task, *domain.Task) {
	parent := newParentTaskRow(10, "demo")
	parent.CreationStatus = creationStatus
	child1 := newLeafTaskRow(1, 10, "demo")
	child2 := newLeafTaskRow(2, 10, "demo")
	repo := newFakeBuiltinRepo(parent, child1, child2)
	return repo, parent, child1, child2
}

// TestStartTaskTreesRefusesUnfinishedTree 开始入口守卫：父任务创建中/待清理时整批启动
// 在派发前报错，子任务不进入执行面；请求子任务 ID 同样按所属父任务拒绝。
func TestStartTaskTreesRefusesUnfinishedTree(t *testing.T) {
	for _, tc := range []struct {
		name           string
		creationStatus int
		requestIds     []int64 // 请求面：父整树 / 直接请求子任务
	}{
		{"父任务创建中-整树请求", domain.TaskCreationInProgress, []int64{10}},
		{"父任务创建中-直接请求子任务", domain.TaskCreationInProgress, []int64{1}},
		{"父任务待清理-整树请求", domain.TaskCreationPendingCleanup, []int64{10}},
		{"父任务待清理-直接请求子任务", domain.TaskCreationPendingCleanup, []int64{2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, _, _, _ := newCreationBlockedRepo(tc.creationStatus)
			strat := newScriptedStrategy("finish")
			mgr := NewManager(3, repo, NewNoopEventPusher(), &TaskDeps{Pusher: NewNoopEventPusher()},
				map[string]ExecutionStrategy{"demo": strat}, nil, nil)
			defer func() { close(mgr.closeCh); <-mgr.flushDone }()

			err := mgr.StartTaskTrees(context.Background(), tc.requestIds)
			if !errors.Is(err, ErrTreeCreationUnfinished) {
				t.Fatalf("未完成树的启动应被拒绝，得到 %v", err)
			}
			select {
			case <-strat.entered:
				t.Fatal("未完成树的子任务不得进入执行面")
			case <-time.After(200 * time.Millisecond):
			}
		})
	}
}

// TestStartTaskTreesAllowsExecutableTree 创建状态可执行（默认值）的树照常启动：
// 升级数据库后已有正常任务仍可执行（守卫对存量行零影响）。
func TestStartTaskTreesAllowsExecutableTree(t *testing.T) {
	repo, _, _, _ := newCreationBlockedRepo(domain.TaskCreationExecutable)
	strat := newScriptedStrategy("finish")
	mgr := NewManager(3, repo, NewNoopEventPusher(), &TaskDeps{Pusher: NewNoopEventPusher()},
		map[string]ExecutionStrategy{"demo": strat}, nil, nil)
	defer func() { close(mgr.closeCh); <-mgr.flushDone }()

	if err := mgr.StartTaskTrees(context.Background(), []int64{10}); err != nil {
		t.Fatalf("可执行树启动失败: %v", err)
	}
	for i := 0; i < 2; i++ {
		select {
		case <-strat.entered:
		case <-time.After(3 * time.Second):
			t.Fatalf("仅 %d 个子任务进入执行（应有 2 个）", i)
		}
	}
	for i := 0; i < 2; i++ {
		strat.release <- struct{}{}
	}
	waitIdle(t, mgr, 3*time.Second)
}

// TestRetryTaskTreesRefusesUnfinishedTree 重试入口同守卫：重试未完成树在派发前报错。
func TestRetryTaskTreesRefusesUnfinishedTree(t *testing.T) {
	repo, _, _, _ := newCreationBlockedRepo(domain.TaskCreationInProgress)
	strat := newScriptedStrategy("finish")
	mgr := NewManager(3, repo, NewNoopEventPusher(), &TaskDeps{Pusher: NewNoopEventPusher()},
		map[string]ExecutionStrategy{"demo": strat}, nil, nil)
	defer func() { close(mgr.closeCh); <-mgr.flushDone }()

	if err := mgr.RetryTaskTrees(context.Background(), []int64{10}); !errors.Is(err, ErrTreeCreationUnfinished) {
		t.Fatalf("未完成树的重试应被拒绝，得到 %v", err)
	}
	select {
	case <-strat.entered:
		t.Fatal("未完成树的重试不得派发执行")
	case <-time.After(200 * time.Millisecond):
	}
}

// TestResumeTaskTreesRefusesUnfinishedTree 恢复入口（DB 加载路径）同守卫：恢复未完成树
// 不派发执行（恢复路径错误静默——尽力恢复语义，断言面为无派发）。
func TestResumeTaskTreesRefusesUnfinishedTree(t *testing.T) {
	repo, _, _, _ := newCreationBlockedRepo(domain.TaskCreationInProgress)
	strat := newScriptedStrategy("finish")
	mgr := NewManager(3, repo, NewNoopEventPusher(), &TaskDeps{Pusher: NewNoopEventPusher()},
		map[string]ExecutionStrategy{"demo": strat}, nil, nil)
	defer func() { close(mgr.closeCh); <-mgr.flushDone }()

	// 任务不在内存中 → 收集走 resumeTaskTrees（DB 加载）→ 创建状态守卫拦截
	_ = mgr.ResumeTaskTrees(context.Background(), []int64{10})
	select {
	case <-strat.entered:
		t.Fatal("未完成树的恢复不得派发执行")
	case <-time.After(200 * time.Millisecond):
	}
}

// TestHandlerDispatchGuardBeforeRecordSections Handler 两步编排守卫位置：开始/重下载入口
// 在写板块选择（修改执行设置）之前拒绝未完成树——记录器零调用、响应失败。
func TestHandlerDispatchGuardBeforeRecordSections(t *testing.T) {
	repo, _, _, _ := newCreationBlockedRepo(domain.TaskCreationPendingCleanup)
	strat := newScriptedStrategy("finish")
	mgr := NewManager(3, repo, NewNoopEventPusher(), &TaskDeps{Pusher: NewNoopEventPusher()},
		map[string]ExecutionStrategy{"demo": strat}, nil, nil)
	defer func() { close(mgr.closeCh); <-mgr.flushDone }()
	recorder := &recordSectionRecorder{}
	handler := NewHandler(mgr, recorder)

	if resp := handler.StartTaskTrees(context.Background(), []int64{10}); resp.Success {
		t.Fatal("未完成树的开始入口应返回失败响应")
	}
	if resp := handler.Redownload(context.Background(), []int64{10}, []string{domain.StoreTypeImage}, true); resp.Success {
		t.Fatal("未完成树的重下载入口应返回失败响应")
	}
	if len(recorder.taskIds) != 0 {
		t.Fatalf("守卫拒绝后不得触碰执行设置（板块选择写行零调用），得到 %v", recorder.taskIds)
	}

	// 可执行树照常走两步编排（守卫放行 → 写行 → 启动）
	openRepo, _, _, _ := newCreationBlockedRepo(domain.TaskCreationExecutable)
	openStrat := newScriptedStrategy("finish")
	openMgr := NewManager(3, openRepo, NewNoopEventPusher(), &TaskDeps{Pusher: NewNoopEventPusher()},
		map[string]ExecutionStrategy{"demo": openStrat}, nil, nil)
	defer func() { close(openMgr.closeCh); <-openMgr.flushDone }()
	openRecorder := &recordSectionRecorder{}
	openHandler := NewHandler(openMgr, openRecorder)

	if resp := openHandler.StartTaskTrees(context.Background(), []int64{10}); !resp.Success {
		t.Fatalf("可执行树的开始入口应成功，得到 %v", resp.Msg)
	}
	if len(openRecorder.taskIds) != 1 {
		t.Fatalf("守卫放行后应写入板块选择，得到 %v", openRecorder.taskIds)
	}
	for i := 0; i < 2; i++ {
		select {
		case <-openStrat.entered:
		case <-time.After(3 * time.Second):
			t.Fatalf("仅 %d 个子任务进入执行（应有 2 个）", i)
		}
	}
	for i := 0; i < 2; i++ {
		openStrat.release <- struct{}{}
	}
	waitIdle(t, openMgr, 3*time.Second)
}
