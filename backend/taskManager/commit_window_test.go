package taskManager

// 阶段4 决策6/计划 §3.3 提交窗互斥协调定向测试：并发3确定性屏障（同作品任务等待不持槽、
// 独立作品取得槽位推进）、外部手工持有者唤醒、取消撤销登记与槽位不重复释放、高并发小样
// （上限、公平推进、每任务提交次数与有效轮次一致、取消后无遗留等待资格）。
// 真实 actor 管道（NewManagedTask + dispatch + 等待队列/在途唤醒）+ 真实互斥单例
// （resourceMutation.Mutex + 释放观察者回流协调器，与生产装配同构）。

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/resourceMutation"
)

// workLockKeyFor 测试作品锁键（与生产 resourceMutation.WorkLockKey 同构）
func workLockKeyFor(siteKey, siteWorkID string) string {
	return resourceMutation.WorkLockKey(siteKey, siteWorkID)
}

// newCommitWindowManager 构建带提交窗协调器的管理器（真实互斥单例 + 释放观察者回流，
// 生产装配同构）；返回协调器具体类型供登记表断言
func newCommitWindowManager(t *testing.T, maxParallel int) (*Manager, *commitLockCoordinator, *resourceMutation.Mutex) {
	t.Helper()
	mgr := NewManager(maxParallel, nil, nil, nil, nil, nil, nil)
	t.Cleanup(func() { close(mgr.closeCh); <-mgr.flushDone })
	mu := resourceMutation.NewMutex()
	coord := NewCommitLockCoordinator(mutationLockCoreStub{mu: mu})
	mu.SetReleaseObserver(coord.OnKeysReleased)
	mgr.deps = &TaskDeps{Pusher: NewNoopEventPusher(), CommitLocks: coord}
	return mgr, coord, mu
}

// mutationLockCoreStub 测试侧底层互斥原语（与生产 app.go 的 mutationLockCore 同构）
type mutationLockCoreStub struct {
	mu *resourceMutation.Mutex
}

func (s mutationLockCoreStub) TryLock(keys []string) (CommitLockCoreGuard, bool) {
	g, ok := s.mu.TryAcquire(keys...)
	if !ok {
		return nil, false
	}
	return g, true
}

// commitCounter 提交段并发观测（跨策略共享）：提交窗获锁后的实际提交段峰值
type commitCounter struct {
	live atomic.Int32
	peak atomic.Int32
}

func (c *commitCounter) enter() {
	live := c.live.Add(1)
	for {
		peak := c.peak.Load()
		if live <= peak || c.peak.CompareAndSwap(peak, live) {
			break
		}
	}
}

func (c *commitCounter) exit() { c.live.Add(-1) }

// commitWindowOnceStrategy 提交窗单次提交策略桩：等待互斥（成功后计提交段）→ 释放 →
// Finish。acquired 记录实际获锁次数（每任务提交次数与有效轮次一致的断言面）
type commitWindowOnceStrategy struct {
	keys    []string
	counter *commitCounter
	// start 启动闸门（非 nil：等闸门开启后才进入提交窗等待——确定性屏障用，竞争者不得
	// 先于驻留者获锁）
	start <-chan struct{}

	mu       sync.Mutex
	acquired int
	waitErr  error
}

func (s *commitWindowOnceStrategy) Execute(h StrategyHandle) {
	if s.start != nil {
		<-s.start
	}
	w, ok := h.(CommitWindowWaiter)
	if !ok {
		h.Fail("句柄未实现提交窗等待能力")
		return
	}
	g, err := w.WaitCommitWindow(s.keys)
	s.mu.Lock()
	s.waitErr = err
	s.mu.Unlock()
	if err != nil {
		h.Fail("提交互斥等待失败: " + err.Error())
		return
	}
	s.mu.Lock()
	s.acquired++
	s.mu.Unlock()
	s.counter.enter()
	s.counter.exit()
	g.Release()
	h.Finish()
}

func (s *commitWindowOnceStrategy) acquireCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.acquired
}

func (s *commitWindowOnceStrategy) waitErrorText() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.waitErr == nil {
		return ""
	}
	return s.waitErr.Error()
}

// commitWindowHoldStrategy 提交窗驻留策略桩：获锁后停驻（闸门控制）→ 释放 → Finish
type commitWindowHoldStrategy struct {
	keys    []string
	gate    chan struct{}
	counter *commitCounter

	started chan struct{}
	once    sync.Once
}

func (s *commitWindowHoldStrategy) Execute(h StrategyHandle) {
	w, ok := h.(CommitWindowWaiter)
	if !ok {
		h.Fail("句柄未实现提交窗等待能力")
		return
	}
	g, err := w.WaitCommitWindow(s.keys)
	if err != nil {
		h.Fail("提交互斥等待失败: " + err.Error())
		return
	}
	s.once.Do(func() { close(s.started) })
	<-s.gate
	s.counter.enter()
	s.counter.exit()
	g.Release()
	h.Finish()
}

// dispatchWindowTask 装配并派发一个提交窗测试任务（真实 actor 管道）
func dispatchWindowTask(t *testing.T, mgr *Manager, id int64, strategy ExecutionStrategy) *ManagedTask {
	t.Helper()
	mt := NewManagedTask(id, 0, entity.NewTask(), mgr.deps, mgr, mgr.semaphore)
	mt.strategy = strategy
	mgr.mu.Lock()
	mgr.taskMap[mt.taskId] = mt
	mgr.mu.Unlock()
	if !mgr.dispatch(mt) {
		t.Fatalf("任务 %d 派发失败", id)
	}
	return mt
}

// waitForCommitWaiters 轮询等待指定任务进入提交互斥等待（登记在身且槽位已释放）。
// 槽位释放先于置「等待中」（程序序），登记在身 + 状态=等待中 即证明该等待者已零槽位；
// 登记表读持协调器锁、状态经 atomic 读（race 安全，测试协程不直读 actor 侧 slotHeld）
func waitForCommitWaiters(t *testing.T, coord *commitLockCoordinator, taskIds []int64, tasks []*ManagedTask) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		coord.mu.Lock()
		registered := len(coord.byTask)
		member := make(map[int64]bool, len(taskIds))
		for _, id := range taskIds {
			member[id] = coord.byTask[id] != nil
		}
		coord.mu.Unlock()
		ok := registered >= len(taskIds)
		for i, id := range taskIds {
			if !member[id] || tasks[i].GetState() != TaskStateWaiting {
				ok = false
			}
		}
		if ok {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	states := make([]string, 0, len(tasks))
	for _, mt := range tasks {
		states = append(states, taskStateName(mt.GetState()))
	}
	coord.mu.Lock()
	registered := make([]int64, 0, len(coord.byTask))
	for id := range coord.byTask {
		registered = append(registered, id)
	}
	coord.mu.Unlock()
	t.Fatalf("同作品任务未按预期进入提交互斥等待: 状态=%v 已登记=%v 期望登记=%v",
		states, registered, taskIds)
}

// waitFinished 轮询等待任务终态
func waitFinished(t *testing.T, mt *ManagedTask, what string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if mt.GetState() == TaskStateFinished {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("%s 未按期完成（可能死锁），状态=%s", what, taskStateName(mt.GetState()))
}

// TestCommitWindowDeterministicBarrier 并发3确定性屏障（§3.3）：A 驻留提交窗（占1槽持锁），
// 两项同作品任务 C1/C2 等待而不持槽，独立作品 B 取得其余槽位并完成。断言：等待期间 C1/C2
// 槽位持有数为0、信号量有空余（不被等待者挤占）；A 释放后 C1/C2 依次获锁完成（每任务恰
// 一次提交）；提交段峰值≤3；零遗留等待登记、零在持窗口残留、槽位释放/重取计数平衡
func TestCommitWindowDeterministicBarrier(t *testing.T) {
	mgr, coord, _ := newCommitWindowManager(t, 3)
	counter := &commitCounter{}
	keysW := []string{workLockKeyFor("site-a", "sw-1")}
	keysV := []string{workLockKeyFor("site-b", "sw-9")}

	gate := make(chan struct{})
	hold := &commitWindowHoldStrategy{keys: keysW, gate: gate, counter: counter, started: make(chan struct{})}
	// 竞争者与独立作品在 A 驻留确认（hold.started 关闭）后才进入提交窗等待——dispatch 序
	// 不构成获锁序，race 调度下 C1/C2 可能先于 A 获锁跑完（确定性屏障的前置约束）
	startGate := make(chan struct{})
	c1 := &commitWindowOnceStrategy{keys: keysW, counter: counter, start: startGate}
	c2 := &commitWindowOnceStrategy{keys: keysW, counter: counter, start: startGate}
	b := &commitWindowOnceStrategy{keys: keysV, counter: counter, start: startGate}

	mtA := dispatchWindowTask(t, mgr, 1, hold)
	mtC1 := dispatchWindowTask(t, mgr, 2, c1)
	mtC2 := dispatchWindowTask(t, mgr, 3, c2)
	mtB := dispatchWindowTask(t, mgr, 4, b)

	// A 获锁驻留；C1/C2 进入提交等待且零槽位持有
	select {
	case <-hold.started:
	case <-time.After(3 * time.Second):
		t.Fatal("A 未按期获锁驻留")
	}
	close(startGate)
	waitForCommitWaiters(t, coord, []int64{2, 3}, []*ManagedTask{mtC1, mtC2})
	// 独立作品 B 不受同作品锁等待约束：取得槽位并完成
	waitFinished(t, mtB, "独立作品 B")
	// 等待期间槽位持有数为0：两等待者均处于提交等待状态（槽位释放先于置「等待中」）
	if mtC1.GetState() != TaskStateWaiting || mtC2.GetState() != TaskStateWaiting {
		t.Fatalf("提交等待者应处于等待状态: C1=%s C2=%s",
			taskStateName(mtC1.GetState()), taskStateName(mtC2.GetState()))
	}
	if free := cap(mgr.semaphore) - len(mgr.semaphore); free < 1 {
		t.Fatalf("提交等待期间应有空余槽位（等待不占并发额度），空闲=%d", free)
	}

	// A 提交完成（释放锁）→ 观察者按登记序唤醒 C1 → C1 完成后 C2
	close(gate)
	waitFinished(t, mtA, "A")
	waitFinished(t, mtC1, "C1")
	waitFinished(t, mtC2, "C2")

	// 每任务提交次数与有效轮次一致（各恰一次）、零重复唤醒无空转、无遗留等待资格
	if got := c1.acquireCount(); got != 1 {
		t.Fatalf("C1 应恰获锁提交一次，实际 %d 次", got)
	}
	if got := c2.acquireCount(); got != 1 {
		t.Fatalf("C2 应恰获锁提交一次，实际 %d 次", got)
	}
	if got := b.acquireCount(); got != 1 {
		t.Fatalf("B 应恰获锁提交一次，实际 %d 次", got)
	}
	coord.mu.Lock()
	leftRegistrations := len(coord.byTask)
	leftHeld := len(coord.held)
	coord.mu.Unlock()
	if leftRegistrations != 0 || leftHeld != 0 {
		t.Fatalf("收口后应无遗留等待登记与在持窗口: 登记=%d 在持=%d", leftRegistrations, leftHeld)
	}
	if len(mgr.semaphore) != 0 {
		t.Fatalf("收口后信号量应清空（释放/重取计数平衡），占用=%d", len(mgr.semaphore))
	}
	if got := counter.peak.Load(); got > 3 {
		t.Fatalf("实际提交段峰值应≤并发上限3，实际 %d", got)
	}
}

// TestCommitWindowManualHolderBarrier 外部手工操作暂持作品锁：三个同作品任务均等待而不持
// 槽，独立作品仍取得槽位推进；手工释放后按登记序逐个完成
func TestCommitWindowManualHolderBarrier(t *testing.T) {
	mgr, coord, _ := newCommitWindowManager(t, 3)
	counter := &commitCounter{}
	keysW := []string{workLockKeyFor("site-a", "sw-2")}
	keysV := []string{workLockKeyFor("site-b", "sw-8")}

	// 外部手工持有者（非任务：模拟手工删除/恢复入口暂持互斥）
	extGuard := coord.TryAcquire(0, keysW)
	if extGuard == nil {
		t.Fatal("手工持有者应直接获锁")
	}

	holders := make([]*commitWindowOnceStrategy, 0, 3)
	mts := make([]*ManagedTask, 0, 3)
	for i := int64(0); i < 3; i++ {
		s := &commitWindowOnceStrategy{keys: keysW, counter: counter}
		holders = append(holders, s)
		mts = append(mts, dispatchWindowTask(t, mgr, 10+i, s))
	}
	mtB := dispatchWindowTask(t, mgr, 20, &commitWindowOnceStrategy{keys: keysV, counter: counter})

	waitForCommitWaiters(t, coord, []int64{10, 11, 12}, mts)
	waitFinished(t, mtB, "独立作品 B")
	for i, mt := range mts {
		if mt.GetState() != TaskStateWaiting {
			t.Fatalf("等待中的同作品任务 %d 应处于等待状态，实际 %s", 10+i, taskStateName(mt.GetState()))
		}
	}

	// 手工释放 → 观察者按登记序唤醒最早者 → 链式释放逐个完成
	extGuard.Release()
	for i, mt := range mts {
		waitFinished(t, mt, "同作品等待任务")
		if got := holders[i].acquireCount(); got != 1 {
			t.Fatalf("任务 %d 应恰获锁提交一次，实际 %d 次", 10+i, got)
		}
	}
	coord.mu.Lock()
	left := len(coord.byTask)
	leftHeld := len(coord.held)
	coord.mu.Unlock()
	if left != 0 || leftHeld != 0 {
		t.Fatalf("收口后应无遗留登记与在持窗口: 登记=%d 在持=%d", left, leftHeld)
	}
	if got := counter.peak.Load(); got > 3 {
		t.Fatalf("实际提交段峰值应≤3，实际 %d", got)
	}
}

// TestCommitWindowWaitCancelCleanup 提交互斥等待取消（暂停/停止路径）：撤销同一轮登记、
// 槽位保持释放且不重复释放（slotHeld 守卫）、返回取消哨兵交控制面
func TestCommitWindowWaitCancelCleanup(t *testing.T) {
	mgr, coord, _ := newCommitWindowManager(t, 2)
	m := newTestManagedTask()
	m.task = newBuiltinTask(1, "demo")
	m.manager = mgr
	m.semaphore = mgr.semaphore
	m.confirmCh = make(chan replaceConfirmResult, 1)
	m.strategy = &stubStrategy{}
	m.deps = mgr.deps
	m.slotHeld = true
	m.semaphore <- struct{}{}
	h := newStrategyHandle(m)

	keysW := []string{workLockKeyFor("site-a", "sw-3")}
	extGuard := coord.TryAcquire(999, keysW)
	if extGuard == nil {
		t.Fatal("外部持有者应获锁")
	}

	done := make(chan error, 1)
	go func() {
		_, err := h.WaitCommitWindow(keysW)
		done <- err
	}()
	waitForCommitWaiters(t, coord, []int64{1}, []*ManagedTask{m})

	m.runCancel() // 暂停/停止经 RunCtx 取消
	select {
	case err := <-done:
		if !errors.Is(err, ErrCommitWaitCanceled) {
			t.Fatalf("取消应返回取消哨兵，实际 %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("取消后 WaitCommitWindow 未返回")
	}
	// 取消后无遗留等待资格；槽位已释放且不重复释放（信号量占用=外部预置的1）
	coord.mu.Lock()
	left := len(coord.byTask)
	coord.mu.Unlock()
	if left != 0 {
		t.Fatalf("取消后应无遗留等待登记，实际 %d", left)
	}
	if m.slotHeld {
		t.Fatal("取消返回时槽位应保持释放")
	}
	// 预置的1个占用被取消路径恰释放一次（重复释放会在空信号量上二次接收而悬挂——能到达
	// 此处且占用归零即证明恰一次）
	if len(m.semaphore) != 0 {
		t.Fatalf("取消应恰释放一次槽位，实际占用=%d", len(m.semaphore))
	}
	extGuard.Release()
}

// TestCommitWindowRegistrationRoundGeneration 有效等待轮身份（任务+执行轮）：同轮重复登记
// 保持原登记与唤醒通道；换轮替换旧登记（新资格新通道）
func TestCommitWindowRegistrationRoundGeneration(t *testing.T) {
	coord := NewCommitLockCoordinator(mutationLockCoreStub{mu: resourceMutation.NewMutex()})
	keysW := []string{workLockKeyFor("site-a", "sw-4")}

	wake1 := coord.RegisterWaiter(7, 1, keysW)
	wakeSame := coord.RegisterWaiter(7, 1, keysW)
	if wakeSame != wake1 {
		t.Fatal("同轮重复登记应返回同一唤醒通道")
	}
	coord.mu.Lock()
	if len(coord.byTask) != 1 || len(coord.order) != 1 {
		t.Fatalf("同轮重复登记不应产生新登记: byTask=%d order=%d", len(coord.byTask), len(coord.order))
	}
	coord.mu.Unlock()

	wake2 := coord.RegisterWaiter(7, 2, keysW)
	coord.mu.Lock()
	if len(coord.byTask) != 1 || len(coord.order) != 1 {
		t.Fatalf("换轮应替换旧登记: byTask=%d order=%d", len(coord.byTask), len(coord.order))
	}
	coord.mu.Unlock()
	if wake2 == wake1 {
		t.Fatal("换轮登记应返回新唤醒通道")
	}
	coord.UnregisterWaiter(7)
	coord.mu.Lock()
	left := len(coord.byTask)
	coord.mu.Unlock()
	if left != 0 {
		t.Fatalf("撤销后应无登记，实际 %d", left)
	}
}

// TestCommitWindowHighConcurrencySample 高并发小样（§3.3）：并发3下 9 任务跨 3 作品身份
// 混跑——上限与公平推进、每任务恰一次提交、零等待失败、取消面之外零遗留
func TestCommitWindowHighConcurrencySample(t *testing.T) {
	mgr, coord, _ := newCommitWindowManager(t, 3)
	counter := &commitCounter{}
	strategies := make([]*commitWindowOnceStrategy, 0, 9)
	mts := make([]*ManagedTask, 0, 9)
	for i := int64(0); i < 9; i++ {
		keys := []string{workLockKeyFor("site-s", "sw-"+string(rune('a'+i%3)))}
		s := &commitWindowOnceStrategy{keys: keys, counter: counter}
		strategies = append(strategies, s)
		mts = append(mts, dispatchWindowTask(t, mgr, 100+i, s))
	}
	for i, mt := range mts {
		waitFinished(t, mt, "并发小样任务")
		if got := strategies[i].acquireCount(); got != 1 {
			t.Fatalf("任务 %d 应恰获锁提交一次，实际 %d 次", 100+i, got)
		}
		if errText := strategies[i].waitErrorText(); errText != "" {
			t.Fatalf("任务 %d 提交窗等待不应失败: %s", 100+i, errText)
		}
	}
	coord.mu.Lock()
	left := len(coord.byTask)
	leftHeld := len(coord.held)
	coord.mu.Unlock()
	if left != 0 || leftHeld != 0 {
		t.Fatalf("收口后应无遗留登记与在持窗口: 登记=%d 在持=%d", left, leftHeld)
	}
	if len(mgr.semaphore) != 0 {
		t.Fatalf("收口后信号量应清空，占用=%d", len(mgr.semaphore))
	}
	if got := counter.peak.Load(); got > 3 {
		t.Fatalf("实际提交段峰值应≤并发上限3，实际 %d", got)
	}
}

// TestCommitWindowSlotPeakThree 定点观测真实调度器槽位峰值及释放。
func TestCommitWindowSlotPeakThree(t *testing.T) {
	mgr, _, _ := newCommitWindowManager(t, 3)
	gate := make(chan struct{})
	var release sync.Once
	defer release.Do(func() { close(gate) })
	tasks := make([]*ManagedTask, 0, 3)
	for i := int64(0); i < 3; i++ {
		s := &commitWindowHoldStrategy{
			keys: []string{workLockKeyFor("site-peak", string(rune('a'+i)))},
			gate: gate, counter: &commitCounter{}, started: make(chan struct{}),
		}
		tasks = append(tasks, dispatchWindowTask(t, mgr, 500+i, s))
		select {
		case <-s.started:
		case <-time.After(10 * time.Second):
			t.Fatal("独立任务未进入提交窗口")
		}
	}
	peak := len(mgr.semaphore)
	if peak != 3 || cap(mgr.semaphore) != 3 {
		t.Fatalf("槽位峰值=%d，容量=%d，预期均为3", peak, cap(mgr.semaphore))
	}
	t.Logf("实测槽位峰值=%d，容量=%d", peak, cap(mgr.semaphore))
	release.Do(func() { close(gate) })
	for _, task := range tasks {
		waitFinished(t, task, "峰值任务")
	}
	if n := len(mgr.semaphore); n != 0 {
		t.Fatalf("结束后槽位未释放：%d", n)
	}
}
