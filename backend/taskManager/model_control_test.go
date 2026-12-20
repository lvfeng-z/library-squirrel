package taskManager

// 控制面核心机制单测：actor 命令通道与首派守卫、批量控制命令投递、命令监听的阶段感知暂停
// 分流（可排空阶段标志/软暂停广播/drain 超时兜底）与执行期信号重置。

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/library-squirrel/backend/base/logger"
	"github.com/library-squirrel/backend/base/model/entity"

	"go.uber.org/zap"
)

// TestMain 全局初始化 no-op logger,使所有测试中 setState/命令处理等日志调用安全(logger.Log 默认 nil)
func TestMain(m *testing.M) {
	logger.Log = zap.NewNop().Sugar()
	os.Exit(m.Run())
}

// newTestManagedTask 构造最小可测 ManagedTask(ctx/cmdCh/state/done/task),不启动 actor
// (供命令监听/状态机单元测试)
func newTestManagedTask() *ManagedTask {
	ctx, cancel := context.WithCancel(context.Background())
	m := &ManagedTask{
		taskId:         1,
		ctx:            ctx,
		cancel:         cancel,
		runCtx:         ctx, // 单元测试用 runCtx(正式环境由 handleRunCmd 派生)
		runCancel:      cancel,
		cmdCh:          make(chan taskCmd, 8),
		actorDone:      make(chan struct{}),
		ackWaitTimeout: ackWaitTimeoutDefault,
		done:           make(chan struct{}),
		confirmCh:      make(chan replaceConfirmResult, 1),
		softPauseCh:    make(chan struct{}),
		task:           entity.NewTask(),
	}
	m.state.Store(int32(TaskStateProcessing))
	return m
}

// TestDispatch_Exclusive 回归:dispatch 的 actorStarted CAS 保证"一任务一 actor"。
// 首次 dispatch 成功(actorStarted false→true + 投 cmdStart);重复 dispatch 幂等返回 false。
func TestDispatch_Exclusive(t *testing.T) {
	mgr := NewManager(2, nil, nil, nil, nil, nil, nil)
	defer func() {
		close(mgr.closeCh)
		<-mgr.flushDone
	}()

	task := newTestManagedTask()
	// 不启动 actor:本测试只验证 actorStarted CAS 幂等,不实际消费 cmdCh

	if !mgr.dispatch(task) {
		t.Fatal("首次 dispatch 应 claim 成功")
	}
	if mgr.dispatch(task) {
		t.Fatal("已 dispatched(actorStarted=true 且非 Paused/Pausing),重复 dispatch 应返回 false(幂等)")
	}
}

// TestNewManagedTask_ActorStartedZero 回归:NewManagedTask 不得对 actorStarted 赋值。
// actorStarted 是 dispatch 的 CAS(false→true) 首派守卫(初值须为 false);创建期 Store(true)
// 会使守卫永远失败、cmdStart 不投递,新任务卡死在 Created 永不执行。
// 本测试经 NewManagedTask 构造(生产路径),区别于 newTestManagedTask 的字面量构造——
// 后者绕过 NewManagedTask,无法捕获创建期的错误赋值(正是此前 bug 的潜伏原因)。
func TestNewManagedTask_ActorStartedZero(t *testing.T) {
	mgr := NewManager(2, nil, nil, nil, nil, nil, nil)
	defer func() { close(mgr.closeCh); <-mgr.flushDone }()

	task := entity.NewTask()
	task.TaskName = sql.NullString{String: "t", Valid: true}

	mt := NewManagedTask(1, 0, task, nil, mgr, make(chan struct{}, 1))
	mt.cancel()
	<-mt.actorDone

	if mt.actorStarted.Load() {
		t.Fatal("NewManagedTask 后 actorStarted 必须为 false(零值):它是 dispatch 的 CAS 首派守卫,创建期赋 true 会令新任务永不启动")
	}
}

// TestPauseTaskTree_PostsCmdPause 回归:PauseTaskTree 对非终态子任务投 cmdPause(actor 命令队列保证 pause 覆盖陈旧 resume)。
// 本测试验证 cmdPause 被投递到子任务 cmdCh（带应答通道），且无 actor 应答时调用如实返回应答超时而非假成功。
func TestPauseTaskTree_PostsCmdPause(t *testing.T) {
	mgr := NewManager(2, nil, nil, nil, nil, nil, nil)
	defer func() {
		close(mgr.closeCh)
		<-mgr.flushDone
	}()

	child := newTestManagedTask()
	child.setState(TaskStatePaused)
	child.ackWaitTimeout = 100 * time.Millisecond // 字面量任务无 actor 应答，缩短应答等待上界

	parent := NewParentTask(254, "parent")
	parent.AddChild(child)
	mgr.mu.Lock()
	mgr.parentMap[254] = parent
	mgr.mu.Unlock()

	if err := mgr.PauseTaskTrees(context.Background(), []int64{254}); !errors.Is(err, ErrTaskAckTimeout) {
		t.Fatalf("无 actor 应答的暂停应返回应答超时, 实际 %v", err)
	}

	// cmdPause 应被投递到 child.cmdCh(不启动 actor,直接读 channel)
	select {
	case cmd := <-child.cmdCh:
		if cmd.kind != cmdPause {
			t.Fatalf("期望 cmdPause, 实际 %d", cmd.kind)
		}
		if cmd.ack == nil {
			t.Fatal("cmdPause 应携带应答通道（暂停应答等待语义）")
		}
	default:
		t.Fatal("PauseTaskTree 应投递 cmdPause 到子任务")
	}
}

// TestCmdWatcher_PauseStageAware 验证 cmdWatcher 对 cmdPause 的阶段感知分流:
// 可排空阶段(下载循环内,drainPhase=true)走优雅暂停(软暂停广播 + drainTimer,不取消 runCtx);
// 其余阶段立即 runCancel(无在途数据块,快速中断)。cmdStop 不论阶段都立即取消。
func TestCmdWatcher_PauseStageAware(t *testing.T) {
	// 可排空阶段:cmdPause 走优雅暂停——广播软暂停 + drainTimer,不取消 runCtx
	m := newTestManagedTask()
	m.drainPhase.Store(true) // 模拟执行面已上报进入下载循环
	stop := make(chan struct{})
	watcherDone := make(chan struct{})
	go func() { defer close(watcherDone); m.cmdWatcher(stop) }()

	m.cmdCh <- taskCmd{kind: cmdPause}
	<-watcherDone // 等 watcher 处理完命令退出（同步沿：后续 drainTimer 读取与 watcher 写入定序）

	if !m.softPauseBroadcast() {
		t.Fatal("可排空阶段 cmdPause 应广播软暂停")
	}
	if m.runCtx.Err() != nil {
		t.Fatal("可排空阶段 cmdPause(优雅暂停)不应立即取消 runCtx")
	}
	if m.drainTimer == nil {
		t.Fatal("可排空阶段 cmdPause 应启动 drainTimer")
	}
	m.drainTimer.Stop() // 防 2s 后触发干扰后续断言
	close(stop)

	// 其余阶段:cmdPause 立即 runCancel(无在途数据块,快速中断)
	m2 := newTestManagedTask() // drainPhase 保持 false
	stop2 := make(chan struct{})
	go m2.cmdWatcher(stop2)
	m2.cmdCh <- taskCmd{kind: cmdPause}
	time.Sleep(50 * time.Millisecond)
	if m2.runCtx.Err() == nil {
		t.Fatal("其余阶段 cmdPause 应立即取消 runCtx(快速中断)")
	}
	if m2.softPauseBroadcast() {
		t.Fatal("其余阶段 cmdPause 不应广播软暂停(走 runCancel,非 drain)")
	}
	close(stop2)

	// cmdStop:不论阶段都立即取消 runCtx
	m3 := newTestManagedTask()
	m3.drainPhase.Store(true) // 即使可排空阶段,cmdStop 也立即取消
	stop3 := make(chan struct{})
	go m3.cmdWatcher(stop3)
	m3.cmdCh <- taskCmd{kind: cmdStop}
	time.Sleep(50 * time.Millisecond)
	if m3.runCtx.Err() == nil {
		t.Fatal("cmdStop 应立即取消 runCtx(不论阶段)")
	}
	close(stop3)
}

// overrideDrainTimerStart 以捕获式实现替换 drainTimerStart(测试缝):兜底回调不随真实超时
// 自然触发,而是送入通道由测试手动释放(时序可控);返回回调通道与还原函数
func overrideDrainTimerStart() (<-chan func(), func()) {
	orig := drainTimerStart
	callbacks := make(chan func(), 8)
	drainTimerStart = func(d time.Duration, f func()) *time.Timer {
		callbacks <- f
		// 惰性定时器仅承袭 Stop 语义,不自然触发回调
		return time.AfterFunc(time.Hour, func() {})
	}
	return callbacks, func() { drainTimerStart = orig }
}

// TestForceCancelDrainStuck drain 超时兜底:可排空阶段暂停广播软暂停并创建兜底定时器(不立即
// 取消 runCtx,在途数据照常落盘);在途迟迟不落盘、兜底回调触发时强制取消本轮 runCtx(退化为
// 有损立即暂停)。回调经定时器创建缝捕获后手动触发验证
func TestForceCancelDrainStuck(t *testing.T) {
	callbacks, restore := overrideDrainTimerStart()
	defer restore()

	m := newTestManagedTask()
	m.drainPhase.Store(true) // 模拟执行面已上报进入下载循环
	stop := make(chan struct{})
	watcherDone := make(chan struct{})
	go func() { defer close(watcherDone); m.cmdWatcher(stop) }()

	m.cmdCh <- taskCmd{kind: cmdPause}
	<-watcherDone // 等 watcher 处理完命令退出（同步沿：后续 drainTimer 读取与 watcher 写入定序）

	if m.runCtx.Err() != nil {
		t.Fatal("可排空阶段 cmdPause(优雅暂停)不应立即取消 runCtx")
	}
	select {
	case callback := <-callbacks:
		callback() // 模拟超时触发
	default:
		t.Fatal("可排空阶段 cmdPause 应创建 drain 兜底定时器回调")
	}
	if m.runCtx.Err() == nil {
		t.Fatal("drain 超时兜底回调应强制取消本轮 runCtx")
	}
	close(stop)
}

// TestResetRunSignals 执行期信号重置:排空阶段标志清零、软暂停广播通道重建(已 close 的通道
// 重建后恢复可广播)、drain 兜底定时器停用——上一轮执行遗留的信号不得影响新一轮执行
func TestResetRunSignals(t *testing.T) {
	m := newTestManagedTask()
	m.drainPhase.Store(true)
	m.broadcastSoftPause()
	timerFired := &atomic.Bool{}
	m.drainTimer = time.AfterFunc(time.Hour, func() { timerFired.Store(true) })

	m.resetRunSignals()

	if m.drainPhase.Load() {
		t.Fatal("重置应清零可排空阶段标志")
	}
	if m.softPauseBroadcast() {
		t.Fatal("重置应重建软暂停广播通道(未广播态)")
	}
	if m.drainTimer != nil {
		t.Fatal("重置应清空 drainTimer")
	}
	if timerFired.Load() {
		t.Fatal("重置应停用旧 drainTimer")
	}
}

// TestCmdWatcher_PauseHandoverJoin 暂停命令交接的 join 时序:受控监听把「写入待处理命令」
// 按在本轮停止通知之后——即软暂停已广播、执行主体已返回、执行协程正等监听退出时,监听才
// 写入命令。交接完成前暂停应答不得送出;放行监听写入并退出后,执行协程接手命令处理:应答
// 成功、状态进入 Paused
func TestCmdWatcher_PauseHandoverJoin(t *testing.T) {
	mgr := NewManager(2, nil, nil, nil, nil, nil, nil)
	defer func() { close(mgr.closeCh); <-mgr.flushDone }()

	strat := &softPauseStrategy{entered: make(chan struct{}, 4)}
	mt := newTestManagedTask()
	mt.strategy = strat
	mt.manager = mgr
	mt.semaphore = make(chan struct{}, 1)

	stopNotified := make(chan struct{})
	releaseWatcher := make(chan struct{})
	// 受控监听:取走暂停命令 → 广播软暂停(执行面据此收尾返回)→ 等本轮停止通知 → 等放行 →
	// 才写入待处理命令。可排空阶段暂停不取消 runCtx,与真实监听的分流一致
	mt.watcherFn = func(stop <-chan struct{}) {
		c := <-mt.cmdCh
		mt.broadcastSoftPause()
		<-stop
		close(stopNotified)
		<-releaseWatcher
		mt.pendingCmds = append(mt.pendingCmds, c)
	}

	go mt.actorLoop()
	mt.postCmd(taskCmd{kind: cmdStart})
	<-strat.entered // 策略已进入执行,阻塞等待软暂停广播

	pauseAck := make(chan error, 1)
	mt.postCmd(taskCmd{kind: cmdPause, ack: pauseAck})

	<-stopNotified
	// 交接完成前:暂停命令未被接手,应答不得送出(状态仍为执行中)
	select {
	case err := <-pauseAck:
		t.Fatalf("交接完成前不应送出暂停应答: %v", err)
	default:
	}
	if mt.GetState() != TaskStateProcessing {
		t.Fatalf("交接完成前状态应为 Processing: %s", taskStateName(mt.GetState()))
	}

	// 放行:监听写入命令并退出 → 执行协程收到退出完成信号后接手处理
	close(releaseWatcher)
	select {
	case err := <-pauseAck:
		if err != nil {
			t.Fatalf("交接后的暂停应答应为成功: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("交接后暂停应答未到达")
	}
	if mt.GetState() != TaskStatePaused {
		t.Fatalf("交接后状态应进入 Paused: %s", taskStateName(mt.GetState()))
	}

	mt.cancel()
	<-mt.actorDone
}

// TestPauseNotifyPreservedForExecutedNonRunningStates 已执行任务在非运行态的暂停照发通知：
// 再次排队（Waiting）与执行进入确认等待（WaitingForInput）的暂停均走现行通知路径——
// 执行经历标记只允许「从未执行」跳过，暂停恢复再排队与确认等待中断不跳过
func TestPauseNotifyPreservedForExecutedNonRunningStates(t *testing.T) {
	cases := []struct {
		name  string
		state TaskState
	}{
		{"再次排队(Waiting)", TaskStateWaiting},
		{"确认等待(WaitingForInput)", TaskStateWaitingForInput},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mgr := NewManager(2, nil, NewNoopEventPusher(), &TaskDeps{Pusher: NewNoopEventPusher()}, nil, nil, nil)
			defer func() { close(mgr.closeCh); <-mgr.flushDone }()
			strat := newBlockNotifyStrategy()
			m := newTestManagedTask()
			m.taskId = 1
			m.manager = mgr
			m.deps = &TaskDeps{Pusher: NewNoopEventPusher(), InterruptContract: &fakeInterruptContract{allowed: true}}
			m.strategy = strat
			m.execHistory.Store(int32(execHistoryExecuted))
			m.pluginIdentity.Store(&PluginTaskIdentity{PluginPublicId: "com.example.a", PluginExtensionId: "main"})
			m.setState(tc.state)

			m.handlePauseCmd(taskCmd{kind: cmdPause})

			if m.GetState() != TaskStatePaused {
				t.Fatalf("暂停应置 Paused: %s", taskStateName(m.GetState()))
			}
			if strat.notifyCount() != 1 {
				t.Fatalf("已执行任务的 %s 态暂停应照发一次通知, 实际 %d 次", taskStateName(tc.state), strat.notifyCount())
			}
		})
	}
}
