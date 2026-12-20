package taskManager

// 按插件终止测试：插件取消信任/强制停用链路的任务处置——口径圈定（只处置该插件的运行中
// 与排队中任务，别的插件与无插件领域行的任务不受影响）、等待中的移出等待队列并失败且
// 之后名额释放不再唤醒、等待确认的摘掉确认条目并失败、处理中的以给定原因失败且不发
// 插件停止通知、窄投影读库失败返回错误。

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	domain "github.com/library-squirrel/backend/base/model/entity"
)

// blockNotifyStrategy 阻塞执行策略桩：Execute 进入后阻塞至本次执行 RunCtx 取消（停止链路
// 的中断信号）。实现 InterruptNotifier 记录停止通知调用次数，供断言按插件终止跳过通知
type blockNotifyStrategy struct {
	mu       sync.Mutex
	entered  chan struct{} // Execute 进入通知（缓冲 1；每实例绑定一个任务）
	notified int           // NotifyInterrupt 调用次数
}

func newBlockNotifyStrategy() *blockNotifyStrategy {
	return &blockNotifyStrategy{entered: make(chan struct{}, 1)}
}

func (s *blockNotifyStrategy) Execute(h StrategyHandle) {
	s.mu.Lock()
	s.entered <- struct{}{}
	s.mu.Unlock()
	<-h.RunCtx().Done()
}

func (s *blockNotifyStrategy) NotifyInterrupt(ctx context.Context, taskID int64, stop bool) {
	s.mu.Lock()
	s.notified++
	s.mu.Unlock()
}

func (s *blockNotifyStrategy) notifyCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.notified
}

// confirmWaitStrategy 确认等待策略桩：Execute 进入覆盖确认等待（挂起释放槽位，等待用户
// 答复或 RunCtx 取消），取消返回不上报终态（终态由停止命令收口）。通知记录同上
type confirmWaitStrategy struct {
	mu       sync.Mutex
	notified int
}

func (s *confirmWaitStrategy) Execute(h StrategyHandle) {
	h.WaitReplaceConfirm([]ConflictInfo{
		{WorkID: 501, WorkName: "冲突作品样例", ConflictRoles: []string{domain.StoreTypeThumbnail}},
	})
}

func (s *confirmWaitStrategy) NotifyInterrupt(ctx context.Context, taskID int64, stop bool) {
	s.mu.Lock()
	s.notified++
	s.mu.Unlock()
}

func (s *confirmWaitStrategy) notifyCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.notified
}

// mustResolveTarget 取内存中的任务对象（resolveTargets 的测试封装，目标须为叶子/独立任务）
func mustResolveTarget(t *testing.T, mgr *Manager, taskId int64) *ManagedTask {
	t.Helper()
	targets, _, ok := mgr.resolveTargets(taskId)
	if !ok || len(targets) != 1 {
		t.Fatalf("任务 %d 应在内存中可解析为单目标", taskId)
	}
	return targets[0]
}

// waitingForInputEntry 等待确认表中的条目
func waitingForInputEntry(mgr *Manager, taskId int64) (*ManagedTask, bool) {
	mgr.waitingForInputMu.Lock()
	defer mgr.waitingForInputMu.Unlock()
	mt, ok := mgr.waitingForInputMap[taskId]
	return mt, ok
}

// waitingQueueContains 等待队列是否包含指定任务
func waitingQueueContains(mgr *Manager, taskId int64) bool {
	mgr.mu.RLock()
	defer mgr.mu.RUnlock()
	for _, t := range mgr.waitingQueue {
		if t.taskId == taskId {
			return true
		}
	}
	return false
}

// TestHandleStopCmdFailReasonAndNoInterruptNotify 停止命令载荷：携带失败原因与跳过插件停止
// 通知的停止命令以给定原因置 Failed 且不通知；不携带两项时保持用户主动停止的默认文案并
// 照常通知
func TestHandleStopCmdFailReasonAndNoInterruptNotify(t *testing.T) {
	// 停止收口含内存清理（cleanupFinishedTask 推送前端移除），manager 须带推送器依赖
	mgr := NewManager(1, nil, NewNoopEventPusher(), &TaskDeps{Pusher: NewNoopEventPusher()}, nil, nil, nil)
	defer func() { close(mgr.closeCh); <-mgr.flushDone }()

	// 按插件终止形态：给定原因 + 跳过通知
	strat := newBlockNotifyStrategy()
	m := newTestManagedTask()
	m.taskId = 1
	m.manager = mgr
	m.strategy = strat
	mgr.mu.Lock()
	mgr.taskMap[1] = m
	mgr.mu.Unlock()

	m.handleStopCmd(taskCmd{kind: cmdStop, failReason: "所属插件已取消信任", noInterruptNotify: true})

	if m.GetState() != TaskStateFailed {
		t.Fatalf("停止应置 Failed 终态: %s", taskStateName(m.GetState()))
	}
	if m.errorMessage != "所属插件已取消信任" {
		t.Fatalf("失败原因应为给定文案, 实际 %q", m.errorMessage)
	}
	if strat.notifyCount() != 0 {
		t.Fatalf("按插件终止不应向插件发停止通知, 实际 %d 次", strat.notifyCount())
	}
	mgr.mu.RLock()
	_, inMap := mgr.taskMap[1]
	mgr.mu.RUnlock()
	if inMap {
		t.Fatal("停止收口应已清理内存中的任务")
	}

	// 用户主动停止形态：默认文案 + 照常通知
	strat2 := newBlockNotifyStrategy()
	m2 := newTestManagedTask()
	m2.taskId = 2
	m2.manager = mgr
	m2.strategy = strat2
	mgr.mu.Lock()
	mgr.taskMap[2] = m2
	mgr.mu.Unlock()

	m2.handleStopCmd(taskCmd{kind: cmdStop})

	if m2.GetState() != TaskStateFailed {
		t.Fatalf("停止应置 Failed 终态: %s", taskStateName(m2.GetState()))
	}
	if m2.errorMessage != "任务被用户停止" {
		t.Fatalf("未携带原因时应用用户主动停止默认文案, 实际 %q", m2.errorMessage)
	}
	if strat2.notifyCount() != 1 {
		t.Fatalf("用户主动停止应照常发插件停止通知, 实际 %d 次", strat2.notifyCount())
	}
}

// TestStopTasksByPluginDisposesRunningAndWaiting 按插件终止运行中与等待中任务：处理中的
// 以给定原因失败且不发插件停止通知；等待中的移出等待队列并失败、之后释放的并发名额不再
// 唤醒它（名额转给队首的别的插件任务）；无插件领域行与别的插件的任务不受影响
func TestStopTasksByPluginDisposesRunningAndWaiting(t *testing.T) {
	const pluginA = "com.example.plugin"
	const pluginB = "com.other.plugin"
	const reason = "所属插件已停用"
	mkWorkTask := func(id int64, plugin string) *domain.WorkTask {
		wt := domain.NewWorkTask(id)
		wt.PluginPublicID = sql.NullString{String: plugin, Valid: true}
		return wt
	}
	// 任务 4 无领域行投影（其他任务类型），不属任何插件
	rows := map[int64]*domain.WorkTask{
		1: mkWorkTask(1, pluginA),
		2: mkWorkTask(2, pluginA),
		3: mkWorkTask(3, pluginB),
	}
	repo := newFakeBuiltinRepo(
		newBuiltinTask(1, "a1"), newBuiltinTask(2, "a2"), newBuiltinTask(3, "b1"), newBuiltinTask(4, "n1"))
	stratA1, stratA2 := newBlockNotifyStrategy(), newBlockNotifyStrategy()
	stratB1, stratN1 := newBlockNotifyStrategy(), newBlockNotifyStrategy()
	mgr := NewManager(1, repo, NewNoopEventPusher(), &TaskDeps{Pusher: NewNoopEventPusher()},
		map[string]ExecutionStrategy{"a1": stratA1, "a2": stratA2, "b1": stratB1, "n1": stratN1},
		&fakeWorkTaskProjector{rows: rows}, nil)
	defer func() { close(mgr.closeCh); <-mgr.flushDone }()

	// 任务 1 独占并发名额进入处理中；任务 2/3/4 依次启动进等待队列（依次等待保证 FIFO 次序）
	if err := mgr.StartTaskTrees(context.Background(), []int64{1}); err != nil {
		t.Fatalf("启动任务 1 失败: %v", err)
	}
	waitState(t, mgr, 1, TaskStateProcessing, 3*time.Second)
	for _, id := range []int64{2, 3, 4} {
		if err := mgr.StartTaskTrees(context.Background(), []int64{id}); err != nil {
			t.Fatalf("启动任务 %d 失败: %v", id, err)
		}
		waitState(t, mgr, id, TaskStateWaiting, 3*time.Second)
	}
	mt1 := mustResolveTarget(t, mgr, 1)
	mt2 := mustResolveTarget(t, mgr, 2)

	if err := mgr.StopTasksByPlugin(context.Background(), pluginA, reason); err != nil {
		t.Fatalf("按插件终止失败: %v", err)
	}
	// 队列条目摘除与调用同步完成：等待中的任务 2 不再在等待队列里
	if waitingQueueContains(mgr, 2) {
		t.Fatal("终止调用返回时任务 2 应已移出等待队列")
	}

	// 任务 1（处理中）：执行被取消后以给定原因失败，且不发插件停止通知
	<-mt1.Done()
	if mt1.GetState() != TaskStateFailed {
		t.Fatalf("任务 1 应以 Failed 终态终止: %s", taskStateName(mt1.GetState()))
	}
	if mt1.errorMessage != reason {
		t.Fatalf("任务 1 失败原因应为 %q, 实际 %q", reason, mt1.errorMessage)
	}
	if stratA1.notifyCount() != 0 {
		t.Fatalf("按插件终止不应向插件发停止通知, 实际 %d 次", stratA1.notifyCount())
	}

	// 任务 2（等待中）：失败且不再被唤醒（策略从未进入执行）
	<-mt2.Done()
	if mt2.GetState() != TaskStateFailed {
		t.Fatalf("任务 2 应以 Failed 终态终止: %s", taskStateName(mt2.GetState()))
	}
	if mt2.errorMessage != reason {
		t.Fatalf("任务 2 失败原因应为 %q, 实际 %q", reason, mt2.errorMessage)
	}
	select {
	case <-stratA2.entered:
		t.Fatal("已终止的等待中任务不应被唤醒执行")
	default:
	}

	// 任务 3（别的插件）：获得释放的名额照常执行；任务 4（无插件领域行）：留在等待队列
	waitState(t, mgr, 3, TaskStateProcessing, 3*time.Second)
	if st, err := mgr.GetTaskState(4); err != nil || st != TaskStateWaiting {
		t.Fatalf("无插件领域行的任务应留在等待队列, 实际 (%d,%v)", st, err)
	}
	if stratB1.notifyCount() != 0 {
		t.Fatalf("别的插件任务不应被按插件终止触碰, 停止通知 %d 次", stratB1.notifyCount())
	}

	// 收场：剩余任务走用户主动停止链路（照常发通知），验证不受影响的任务可正常收口
	if err := mgr.StopTaskTrees(context.Background(), []int64{3, 4}); err != nil {
		t.Fatalf("收场停止失败: %v", err)
	}
	waitIdle(t, mgr, 3*time.Second)
	if stratB1.notifyCount() != 1 {
		t.Fatalf("收场停止应照常发插件停止通知, 实际 %d 次", stratB1.notifyCount())
	}
}

// TestStopTasksByPluginDisposesWaitingForInput 按插件终止等待确认任务：确认条目随终止调用
// 同步摘除，任务以给定原因失败；等待挂起释放的并发名额上别的插件任务不受影响
func TestStopTasksByPluginDisposesWaitingForInput(t *testing.T) {
	const pluginA = "com.example.plugin"
	const pluginB = "com.other.plugin"
	const reason = "所属插件已取消信任"
	mkWorkTask := func(id int64, plugin string) *domain.WorkTask {
		wt := domain.NewWorkTask(id)
		wt.PluginPublicID = sql.NullString{String: plugin, Valid: true}
		return wt
	}
	rows := map[int64]*domain.WorkTask{
		1: mkWorkTask(1, pluginA),
		2: mkWorkTask(2, pluginB),
	}
	repo := newFakeBuiltinRepo(newBuiltinTask(1, "a1"), newBuiltinTask(2, "b1"))
	stratA1 := &confirmWaitStrategy{}
	stratB1 := newBlockNotifyStrategy()
	mgr := NewManager(1, repo, NewNoopEventPusher(), &TaskDeps{Pusher: NewNoopEventPusher()},
		map[string]ExecutionStrategy{"a1": stratA1, "b1": stratB1},
		&fakeWorkTaskProjector{rows: rows}, nil)
	defer func() { close(mgr.closeCh); <-mgr.flushDone }()

	// 任务 1 进入等待确认（挂起期间释放并发名额）
	if err := mgr.StartTaskTrees(context.Background(), []int64{1}); err != nil {
		t.Fatalf("启动任务 1 失败: %v", err)
	}
	waitState(t, mgr, 1, TaskStateWaitingForInput, 3*time.Second)
	if _, ok := waitingForInputEntry(mgr, 1); !ok {
		t.Fatal("任务 1 应在等待确认表中")
	}
	// 名额已释放：别的插件任务可进入处理中
	if err := mgr.StartTaskTrees(context.Background(), []int64{2}); err != nil {
		t.Fatalf("启动任务 2 失败: %v", err)
	}
	waitState(t, mgr, 2, TaskStateProcessing, 3*time.Second)
	mt1 := mustResolveTarget(t, mgr, 1)

	if err := mgr.StopTasksByPlugin(context.Background(), pluginA, reason); err != nil {
		t.Fatalf("按插件终止失败: %v", err)
	}
	// 确认条目摘除与调用同步完成
	if _, ok := waitingForInputEntry(mgr, 1); ok {
		t.Fatal("终止调用返回时任务 1 应已摘出等待确认表")
	}

	// 任务 1：等待被取消后以给定原因失败，且不发插件停止通知
	<-mt1.Done()
	if mt1.GetState() != TaskStateFailed {
		t.Fatalf("任务 1 应以 Failed 终态终止: %s", taskStateName(mt1.GetState()))
	}
	if mt1.errorMessage != reason {
		t.Fatalf("任务 1 失败原因应为 %q, 实际 %q", reason, mt1.errorMessage)
	}
	if stratA1.notifyCount() != 0 {
		t.Fatalf("按插件终止不应向插件发停止通知, 实际 %d 次", stratA1.notifyCount())
	}

	// 任务 2（别的插件）：仍在处理中不受影响；收场走用户主动停止链路
	if st, err := mgr.GetTaskState(2); err != nil || st != TaskStateProcessing {
		t.Fatalf("别的插件任务应仍在处理中, 实际 (%d,%v)", st, err)
	}
	if err := mgr.StopTaskTrees(context.Background(), []int64{2}); err != nil {
		t.Fatalf("收场停止失败: %v", err)
	}
	waitIdle(t, mgr, 3*time.Second)
}

// TestStopTasksByPluginProjectorReadError 窄投影读库失败：按插件终止返回错误（无法圈定
// 该插件的任务，不部分终止），哨兵与读库原因均可经 errors.Is 判定
func TestStopTasksByPluginProjectorReadError(t *testing.T) {
	cause := errors.New("数据库不可用")
	mgr := NewManager(2, nil, nil, nil, nil, &fakeWorkTaskProjector{err: cause}, nil)
	defer func() { close(mgr.closeCh); <-mgr.flushDone }()

	mgr.mu.Lock()
	mt := newTestManagedTask()
	mt.taskId = 1
	mt.setState(TaskStateProcessing)
	mgr.taskMap[1] = mt
	mgr.mu.Unlock()

	err := mgr.StopTasksByPlugin(context.Background(), "com.example.plugin", "所属插件已停用")
	if err == nil {
		t.Fatal("读库失败时按插件终止应返回错误")
	}
	if !errors.Is(err, ErrPluginTaskStateUnknown) {
		t.Fatalf("应为任务状态未知哨兵错误, 实际 %v", err)
	}
	if !errors.Is(err, cause) {
		t.Fatalf("应保留读库原因供日志排查, 实际 %v", err)
	}
	// 圈定失败时不投任何停止命令：任务保持原状态
	if st, err2 := mgr.GetTaskState(1); err2 != nil || st != TaskStateProcessing {
		t.Fatalf("读库失败时任务不应被终止, 实际 (%d,%v)", st, err2)
	}
}

// TestHandleStopCmdNotifySkipForNeverExecuted 停止通知的执行经历跳过：从未执行且契约允许的
// 停止不发插件停止 RPC，但 Failed 终态、失败原因与内存收口完整执行；已执行任务与契约源
// 未装配时不跳过；按插件终止的 noInterruptNotify 仍优先（两种跳过并存时只看既有标记）
func TestHandleStopCmdNotifySkipForNeverExecuted(t *testing.T) {
	const (
		pid = "com.example.a"
		ext = "main"
	)
	mgr := NewManager(1, nil, NewNoopEventPusher(), &TaskDeps{Pusher: NewNoopEventPusher()}, nil, nil, nil)
	defer func() { close(mgr.closeCh); <-mgr.flushDone }()

	mkTask := func(id int64, strat ExecutionStrategy, deps *TaskDeps, history execHistory) *ManagedTask {
		m := newTestManagedTask()
		m.taskId = id
		m.manager = mgr
		m.deps = deps
		m.strategy = strat
		m.execHistory.Store(int32(history))
		m.pluginIdentity.Store(&PluginTaskIdentity{PluginPublicId: pid, PluginExtensionId: ext})
		mgr.mu.Lock()
		mgr.taskMap[id] = m
		mgr.mu.Unlock()
		return m
	}
	assertCleanedUp := func(t *testing.T, m *ManagedTask, id int64, reason string) {
		t.Helper()
		if m.GetState() != TaskStateFailed {
			t.Fatalf("停止应置 Failed 终态: %s", taskStateName(m.GetState()))
		}
		if m.errorMessage != reason {
			t.Fatalf("失败原因应为 %q, 实际 %q", reason, m.errorMessage)
		}
		mgr.mu.RLock()
		_, inMap := mgr.taskMap[id]
		mgr.mu.RUnlock()
		if inMap {
			t.Fatal("停止收口应已清理内存中的任务")
		}
	}

	// 从未执行 + 契约允许：跳过停止通知，Failed 与收口完整
	strat1 := newNotifProbeStrategy()
	m1 := mkTask(1, strat1, &TaskDeps{Pusher: NewNoopEventPusher(), InterruptContract: &fakeInterruptContract{allowed: true}}, execHistoryNever)
	m1.handleStopCmd(taskCmd{kind: cmdStop, failReason: "任务被用户停止"})
	assertCleanedUp(t, m1, 1, "任务被用户停止")
	if stops := strat1.notifyStops(); len(stops) != 0 {
		t.Fatalf("从未执行+契约允许的停止应跳过通知, 实际 %v", stops)
	}

	// 已执行 + 契约允许：照发
	strat2 := newNotifProbeStrategy()
	m2 := mkTask(2, strat2, &TaskDeps{Pusher: NewNoopEventPusher(), InterruptContract: &fakeInterruptContract{allowed: true}}, execHistoryExecuted)
	m2.handleStopCmd(taskCmd{kind: cmdStop, failReason: "任务被用户停止"})
	assertCleanedUp(t, m2, 2, "任务被用户停止")
	if stops := strat2.notifyStops(); len(stops) != 1 || !stops[0] {
		t.Fatalf("已执行任务的停止应照发一次停止通知, 实际 %v", stops)
	}

	// 契约源未装配：从未执行也照发（保守通知）
	strat3 := newNotifProbeStrategy()
	m3 := mkTask(3, strat3, &TaskDeps{Pusher: NewNoopEventPusher()}, execHistoryNever)
	m3.handleStopCmd(taskCmd{kind: cmdStop, failReason: "任务被用户停止"})
	assertCleanedUp(t, m3, 3, "任务被用户停止")
	if stops := strat3.notifyStops(); len(stops) != 1 {
		t.Fatalf("契约源未装配应保守照发, 实际 %v", stops)
	}

	// noInterruptNotify 优先：按插件终止不发通知, 契约源不被查询（既有特殊理由不受影响）
	strat4 := newNotifProbeStrategy()
	contract4 := &fakeInterruptContract{allowed: true}
	m4 := mkTask(4, strat4, &TaskDeps{Pusher: NewNoopEventPusher(), InterruptContract: contract4}, execHistoryNever)
	m4.handleStopCmd(taskCmd{kind: cmdStop, failReason: "所属插件已取消信任", noInterruptNotify: true})
	assertCleanedUp(t, m4, 4, "所属插件已取消信任")
	if stops := strat4.notifyStops(); len(stops) != 0 {
		t.Fatalf("noInterruptNotify 应跳过停止通知, 实际 %v", stops)
	}
	if lookups := contract4.lookupKeys(); len(lookups) != 0 {
		t.Fatalf("noInterruptNotify 命中时不应查询契约, 实际 %v", lookups)
	}
}
