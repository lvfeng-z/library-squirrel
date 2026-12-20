package taskManager

// 任务队列唤醒去重与终态保护：调度器对同一次排队只投一条在途唤醒（锁内按队列顺序选择
// 本次排队无在途登记的等待者，可用空槽数扣除在途登记），连续释放的空槽依次选中不同等待者；
// 消费侧核对等待状态与排队标识，抢槽失败保留资格并核销登记留待下次调度；控制命令拒投按
// 同一控制对象与同一排队身份恢复等待资格；首次完成后的旧启动命令由启动资格检查拒绝，
// 跳过收口与已退出的控制对象同样拒绝旧命令，未处理的带应答命令（暂存列表尾部与命令通道
// 缓冲中的）逐一获得确定性回执；暂停收尾先于恢复接受，恢复恰好进入一轮新执行；显式重试正常。

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	domain "github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/shareLock"
	"github.com/library-squirrel/backend/task"
)

// queueProbeStrategy 队列终态保护测试的受控执行面策略：全部任务共享同一实例（同一 task_type）。
// Execute 按任务 ID 记录执行次数并发进入信号；登记了闸门的任务在闸门处等待放行（测试控制
// 交错），未登记闸门的任务直接完成；放行后按该任务的模式队列上报（finish/fail/skip/silent，
// 队列为空默认 finish）。InterruptNotifier 在登记了停留点任务的暂停/停止通知处停留
// （测试借此把 actor 驻留在暂停收尾内部控制交错）
type queueProbeStrategy struct {
	mu         sync.Mutex
	execs      map[int64]int
	gates      map[int64]chan struct{} // 执行闸门（缓冲 1，投放放行信号）
	parks      map[int64]chan struct{} // 中断通知停留点（无缓冲，投放即与通知处理会合）
	modes      map[int64][]string      // 按执行次序消费的上报模式队列
	enteredIDs chan int64              // 每次 Execute 进入（缓冲累计）
	parkedIDs  chan int64              // 每次中断通知进入停留点（缓冲累计）
}

func newQueueProbeStrategy() *queueProbeStrategy {
	return &queueProbeStrategy{
		execs:      make(map[int64]int),
		gates:      make(map[int64]chan struct{}),
		parks:      make(map[int64]chan struct{}),
		modes:      make(map[int64][]string),
		enteredIDs: make(chan int64, 16),
		parkedIDs:  make(chan int64, 16),
	}
}

func (s *queueProbeStrategy) regGate(id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gates[id] = make(chan struct{}, 1)
}

// releaseGate 放行任务执行；缓冲 1 投放，重复投放不阻塞
func (s *queueProbeStrategy) releaseGate(id int64) {
	s.mu.Lock()
	gate := s.gates[id]
	s.mu.Unlock()
	select {
	case gate <- struct{}{}:
	default:
	}
}

func (s *queueProbeStrategy) regPark(id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.parks[id] = make(chan struct{})
}

// releasePark 放行中断通知处理（与停留中的 NotifyInterrupt 会合）
func (s *queueProbeStrategy) releasePark(id int64) {
	s.mu.Lock()
	park := s.parks[id]
	s.mu.Unlock()
	park <- struct{}{}
}

// pushMode 为任务追加一次执行的上报模式
func (s *queueProbeStrategy) pushMode(id int64, mode string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.modes[id] = append(s.modes[id], mode)
}

func (s *queueProbeStrategy) popMode(id int64) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	modes := s.modes[id]
	if len(modes) == 0 {
		return "finish"
	}
	s.modes[id] = modes[1:]
	return modes[0]
}

func (s *queueProbeStrategy) execCount(id int64) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.execs[id]
}

func (s *queueProbeStrategy) Execute(h StrategyHandle) {
	id := h.Task().GetID()
	s.mu.Lock()
	s.execs[id]++
	gate := s.gates[id]
	s.mu.Unlock()
	s.enteredIDs <- id
	if gate != nil {
		<-gate
	}
	switch s.popMode(id) {
	case "fail":
		h.Fail("执行失败样例")
	case "skip":
		h.Skip("")
	case "silent":
		// 中断路径：不上报终态，交控制面接管
	default:
		h.Finish()
	}
}

func (s *queueProbeStrategy) NotifyInterrupt(ctx context.Context, taskID int64, stop bool) {
	s.mu.Lock()
	park, parked := s.parks[taskID]
	s.mu.Unlock()
	if !parked {
		return
	}
	s.parkedIDs <- taskID
	<-park
}

// queueHead 读取等待队列队首与队列长度
func queueHead(mgr *Manager) (*ManagedTask, int) {
	mgr.mu.Lock()
	defer mgr.mu.Unlock()
	n := len(mgr.waitingQueue)
	if n == 0 {
		return nil, 0
	}
	return mgr.waitingQueue[0], n
}

// queueContains 等待队列是否仍含有指定任务
func queueContains(mgr *Manager, taskId int64) bool {
	mgr.mu.Lock()
	defer mgr.mu.Unlock()
	for _, t := range mgr.waitingQueue {
		if t.taskId == taskId {
			return true
		}
	}
	return false
}

// managedTaskOf 读取内存中的托管任务对象（终态清理后返回 nil）
func managedTaskOf(mgr *Manager, taskId int64) *ManagedTask {
	mgr.mu.Lock()
	defer mgr.mu.Unlock()
	return mgr.taskMap[taskId]
}

// waitCmdChLen 轮询等待任务命令通道缓冲达到期望长度；驻留中的 actor 不消费命令，
// 长度增长即对应该任务新收到的投递
func waitCmdChLen(t *testing.T, mt *ManagedTask, want int, msg string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if len(mt.cmdCh) >= want {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("%s: cmdCh len=%d, 期望 >=%d", msg, len(mt.cmdCh), want)
}

// waitTaskStatePtr 轮询等待任务对象到达指定状态（按对象指针观察，终态清理后仍可读）
func waitTaskStatePtr(t *testing.T, mt *ManagedTask, want TaskState, msg string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if mt.GetState() == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s: 当前 %s, 期望 %s", msg, taskStateName(mt.GetState()), taskStateName(want))
}

// waitActorDone 等待 actor goroutine 退出
func waitActorDone(t *testing.T, mt *ManagedTask, msg string) {
	t.Helper()
	select {
	case <-mt.actorDone:
	case <-time.After(3 * time.Second):
		t.Fatalf("%s: actor 未退出", msg)
	}
}

// waitRunCtxCancelPtr 轮询等待任务当前执行轮次的 runCtx 被取消（命令监听已处理中断命令）
func waitRunCtxCancelPtr(t *testing.T, mt *ManagedTask, msg string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if mt.runCtx.Err() != nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("%s: runCtx 未取消", msg)
}

// injectStagingWatcher 注入受控命令监听：与 cmdWatcher 同构——把命令写入 pendingCmds 并发
// 暂存信号；收到暂停/停止命令后暂存并返回（监听随本轮执行退出，其后命令停留通道缓冲）。
// 测试凭暂存信号确认命令已进入收尾重放路径
func injectStagingWatcher(mt *ManagedTask, staged chan cmdKind) {
	mt.watcherFn = func(stop <-chan struct{}) {
		for {
			select {
			case c := <-mt.cmdCh:
				mt.pendingCmds = append(mt.pendingCmds, c)
				staged <- c.kind
				if c.kind == cmdPause || c.kind == cmdStop {
					return
				}
			case <-stop:
				return
			}
		}
	}
}

// TestQueueDuplicateWakeRunsOnce 队列唤醒去重与终态保护：并发 3、六个子任务、只开始父任务
// 一次；队首在暂停收尾停留点驻留期间两个槽位先后释放——第 1 次释放唤醒队首（登记在途），
// 第 2 次释放跳过已有在途登记的队首、改选下一个等待者（同一次排队只投一条唤醒，连续释放
// 选不同等待者）；放行后暂停收尾完成（Pausing→Paused→应答），队首离开等待队列并核销在途
// 登记，其缓冲中的唤醒因状态已离开等待失效；经恢复入口进入恰好一轮执行，执行期间注入的
// 重复恢复命令被监听暂存——首次完成后收尾重放拒绝旧命令，目标任务只执行一次
func TestQueueDuplicateWakeRunsOnce(t *testing.T) {
	tasks := []*domain.Task{newBuiltinParent(100)}
	for i := int64(1); i <= 6; i++ {
		tasks = append(tasks, newBuiltinLeaf(i, 100, "queueProbe"))
	}
	repo := newFakeBuiltinRepo(tasks...)
	strat := newQueueProbeStrategy()
	for id := int64(1); id <= 6; id++ {
		strat.regGate(id)
	}
	mgr := NewManager(3, repo, NewNoopEventPusher(), &TaskDeps{Pusher: NewNoopEventPusher()},
		map[string]ExecutionStrategy{"queueProbe": strat}, nil, nil)
	defer func() { close(mgr.closeCh); <-mgr.flushDone }()

	// 只开始父任务一次
	if err := mgr.StartTaskTrees(context.Background(), []int64{100}); err != nil {
		t.Fatalf("启动失败: %v", err)
	}

	// 三个槽位被占满（进入执行并驻留闸门），其余三个进入等待队列
	holderIDs := make([]int64, 0, 3)
	for i := 0; i < 3; i++ {
		select {
		case id := <-strat.enteredIDs:
			holderIDs = append(holderIDs, id)
		case <-time.After(3 * time.Second):
			t.Fatalf("等待槽位占满超时, 已进入执行 %v", holderIDs)
		}
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, n := queueHead(mgr); n == 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待队列未收齐 3 个任务")
		}
		time.Sleep(10 * time.Millisecond)
	}
	head, _ := queueHead(mgr)

	// 队首登记中断通知停留点并注入受控监听（捕获执行期到达的重复唤醒命令）；直接向队首
	// 投递暂停命令（不经批量暂停入口的摘队，等待队列条目保留）：actor 在暂停收尾的通知
	// 停留点驻留，暂停尚未收尾
	strat.regPark(head.taskId)
	staged := make(chan cmdKind, 4)
	injectStagingWatcher(head, staged)
	pauseAck := make(chan error, 1)
	head.postCmd(taskCmd{kind: cmdPause, ack: pauseAck})
	select {
	case id := <-strat.parkedIDs:
		if id != head.taskId {
			t.Fatalf("停留点应属于队首 %d, 实际 %d", head.taskId, id)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("队首未进入暂停收尾停留点")
	}
	if head.GetState() == TaskStatePaused {
		t.Fatal("停留点内暂停不应已收尾")
	}
	headToken := head.queueToken.Load()

	// 释放第 1 个占槽任务 → 唤醒队首（唯一一条唤醒；登记在途）
	strat.releaseGate(holderIDs[0])
	waitCmdChLen(t, head, 1, "第 1 条唤醒未投递到队首")
	if token, ok := wakeRecordOf(mgr, head.taskId); !ok || token != headToken {
		t.Fatalf("队首唤醒应登记在途(排队标识 %d), 实际 ok=%v token=%d", headToken, ok, token)
	}
	if h, _ := queueHead(mgr); h != head {
		t.Fatal("第 1 次唤醒后队首应保持不变（未出队）")
	}

	// 释放第 2 个占槽任务 → 队首已有在途登记不再重复唤醒，改选下一个等待者进入执行
	strat.releaseGate(holderIDs[1])
	var nextID int64
	select {
	case nextID = <-strat.enteredIDs:
	case <-time.After(3 * time.Second):
		t.Fatal("第 2 次释放未唤醒下一个等待者进入执行")
	}
	if nextID == head.taskId {
		t.Fatal("第 2 次释放不应再次唤醒队首（同一次排队只投一条唤醒）")
	}
	if len(head.cmdCh) != 1 {
		t.Fatalf("同一次排队只应有一条唤醒, 队首命令通道长度 %d", len(head.cmdCh))
	}
	if managedTaskOf(mgr, nextID) == nil {
		t.Fatal("第 2 次唤醒的等待者应在内存中")
	}

	// 放行停留点：先完成暂停收尾（Pausing→Paused→应答），队首离开等待队列并核销在途登记；
	// 其缓冲中的唤醒因状态已离开等待失效，不触发执行
	strat.releasePark(head.taskId)
	select {
	case err := <-pauseAck:
		if err != nil {
			t.Fatalf("暂停收尾应成功: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("暂停应答未到达")
	}
	waitTaskStatePtr(t, head, TaskStatePaused, "队首应暂停收尾")
	deadline = time.Now().Add(3 * time.Second)
	for queueContains(mgr, head.taskId) {
		if time.Now().After(deadline) {
			t.Fatal("暂停收尾后队首应离开等待队列")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, ok := wakeRecordOf(mgr, head.taskId); ok {
		t.Fatal("暂停收尾后队首在途登记应已核销")
	}

	// 恢复队首（真实恢复入口）：接口返回成功，进入恰好一轮执行
	if err := mgr.ResumeTaskTrees(context.Background(), []int64{head.taskId}); err != nil {
		t.Fatalf("恢复应被接受: %v", err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for strat.execCount(head.taskId) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("恢复未进入执行")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 执行期间注入重复恢复命令（被监听暂存，进入收尾重放路径）
	head.postCmd(taskCmd{kind: cmdResume})
	select {
	case k := <-staged:
		if k != cmdResume {
			t.Fatalf("暂存命令应为 resume, 实际 %v", k)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("重复恢复命令未被监听暂存")
	}

	// 放行队首执行 → Finish 终态 → 收尾重放遇到旧恢复命令应拒绝
	strat.releaseGate(head.taskId)
	waitTaskStatePtr(t, head, TaskStateFinished, "队首应完成")

	if got := strat.execCount(head.taskId); got != 1 {
		t.Fatalf("目标任务应只执行一次, 实际 %d 次", got)
	}
	if st := head.GetState(); st != TaskStateFinished {
		t.Fatalf("终态应保持 Finished, 实际 %s", taskStateName(st))
	}
	if queueContains(mgr, head.taskId) {
		t.Fatal("目标任务不应滞留等待队列")
	}
	select {
	case k := <-staged:
		t.Fatalf("暂存命令应只有一条, 又收到 %v", k)
	default:
	}

	// 收尾：放行其余任务闸门，整树终态清理；队列、在途登记与槽位最终清零，全树各执行一次
	for id := int64(1); id <= 6; id++ {
		strat.releaseGate(id)
	}
	waitIdle(t, mgr, 5*time.Second)
	waitQueueClean(t, mgr, 3*time.Second)
	for id := int64(1); id <= 6; id++ {
		if got := strat.execCount(id); got != 1 {
			t.Fatalf("子任务 %d 应恰好执行一次, 实际 %d 次", id, got)
		}
	}
}

// TestTerminalFailedClosesStagedAndQueuedAcks 失败终态对残留带应答命令的应答收尾：执行期间
// 暂存一条恢复命令与一条带应答暂停命令（监听随后退出）、命令通道缓冲再留一条带应答暂停命令；
// 放行后策略上报失败终态，收尾重放在启动资格检查处停止——暂存尾部的暂停命令与通道缓冲中的
// 暂停命令各自得到确定性回执，不触发新一轮执行
func TestTerminalFailedClosesStagedAndQueuedAcks(t *testing.T) {
	repo := newFakeBuiltinRepo(newBuiltinTask(1, "queueProbe"))
	strat := newQueueProbeStrategy()
	strat.regGate(1)
	strat.pushMode(1, "fail")
	mgr := NewManager(1, repo, NewNoopEventPusher(), &TaskDeps{Pusher: NewNoopEventPusher()},
		map[string]ExecutionStrategy{"queueProbe": strat}, nil, nil)
	defer func() { close(mgr.closeCh); <-mgr.flushDone }()

	// 预占唯一槽位：首条启动命令取不到槽位进入等待队列，actor 驻留待唤醒，
	// 受控监听得以在首轮执行开始前注入
	mgr.semaphore <- struct{}{}
	if err := mgr.StartTaskTrees(context.Background(), []int64{1}); err != nil {
		t.Fatalf("启动失败: %v", err)
	}
	waitState(t, mgr, 1, TaskStateWaiting, 3*time.Second)
	mt := managedTaskOf(mgr, 1)
	if mt == nil {
		t.Fatal("任务应已载入内存")
	}
	staged := make(chan cmdKind, 4)
	injectStagingWatcher(mt, staged)

	// 释放预占槽位并经等待队列唤醒入口启动执行（与槽位释放后的唤醒投递同一入口）
	<-mgr.semaphore
	mgr.dispatchFromQueue()
	select {
	case <-strat.enteredIDs:
	case <-time.After(3 * time.Second):
		t.Fatal("策略未被调度")
	}

	// 执行期间暂存一条恢复命令（无应答）
	mt.postCmd(taskCmd{kind: cmdResume})
	select {
	case <-staged:
	case <-time.After(3 * time.Second):
		t.Fatal("恢复命令未被监听暂存")
	}
	// 暂存一条带应答暂停命令（监听按 cmdWatcher 语义暂存后退出）
	pauseAckStaged := make(chan error, 1)
	mt.postCmd(taskCmd{kind: cmdPause, ack: pauseAckStaged})
	select {
	case k := <-staged:
		if k != cmdPause {
			t.Fatalf("暂存命令应为 pause, 实际 %v", k)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("暂停命令未被监听暂存")
	}
	// 监听已退出：此后命令停留命令通道缓冲（不再进入 pendingCmds）
	pauseAckQueued := make(chan error, 1)
	mt.postCmd(taskCmd{kind: cmdPause, ack: pauseAckQueued})
	if len(mt.pendingCmds) != 2 {
		t.Fatalf("暂存列表应为 2 条, 实际 %d", len(mt.pendingCmds))
	}

	// 放行执行 → 失败终态 → 残留命令应答收尾
	strat.releaseGate(1)
	waitTaskStatePtr(t, mt, TaskStateFailed, "任务应失败收口")
	waitActorDone(t, mt, "失败收口后")
	select {
	case err := <-pauseAckStaged:
		if !errors.Is(err, ErrTaskNotProcessing) {
			t.Fatalf("暂存尾部暂停命令应回执不可暂停, 实际 %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("暂存尾部暂停命令未得到回执")
	}
	select {
	case err := <-pauseAckQueued:
		if !errors.Is(err, ErrTaskNotProcessing) {
			t.Fatalf("通道缓冲暂停命令应回执不可暂停, 实际 %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("通道缓冲暂停命令未得到回执")
	}
	if got := strat.execCount(1); got != 1 {
		t.Fatalf("失败后不得重入执行, 实际 %d 次", got)
	}
	waitIdle(t, mgr, 3*time.Second)
}

// TestSkipClosureRejectsRestartAndClosesAcks 跳过收口后已退出控制对象的旧命令拒绝：执行期间
// 暂存恢复命令与带应答暂停命令、通道缓冲再留一条带应答暂停命令；放行后策略上报跳过收口
// （状态回执行前快照、控制对象取消退出），暂存尾部与通道缓冲中的带应答命令逐一得到确定性
// 回执；此后向已退出对象投递旧启动命令，不触发新一轮执行
func TestSkipClosureRejectsRestartAndClosesAcks(t *testing.T) {
	repo := newFakeBuiltinRepo(newBuiltinTask(1, "queueProbe"))
	strat := newQueueProbeStrategy()
	strat.regGate(1)
	strat.pushMode(1, "skip")
	mgr := NewManager(1, repo, NewNoopEventPusher(), &TaskDeps{Pusher: NewNoopEventPusher()},
		map[string]ExecutionStrategy{"queueProbe": strat}, nil, nil)
	defer func() { close(mgr.closeCh); <-mgr.flushDone }()

	// 预占唯一槽位：首条启动命令取不到槽位进入等待队列，受控监听得以在首轮执行开始前注入
	mgr.semaphore <- struct{}{}
	if err := mgr.StartTaskTrees(context.Background(), []int64{1}); err != nil {
		t.Fatalf("启动失败: %v", err)
	}
	waitState(t, mgr, 1, TaskStateWaiting, 3*time.Second)
	mt := managedTaskOf(mgr, 1)
	if mt == nil {
		t.Fatal("任务应已载入内存")
	}
	staged := make(chan cmdKind, 4)
	injectStagingWatcher(mt, staged)

	// 释放预占槽位并经等待队列唤醒入口启动执行
	<-mgr.semaphore
	mgr.dispatchFromQueue()
	select {
	case <-strat.enteredIDs:
	case <-time.After(3 * time.Second):
		t.Fatal("策略未被调度")
	}

	// 执行期间暂存恢复命令与带应答暂停命令，通道缓冲再留一条带应答暂停命令
	mt.postCmd(taskCmd{kind: cmdResume})
	select {
	case <-staged:
	case <-time.After(3 * time.Second):
		t.Fatal("恢复命令未被监听暂存")
	}
	pauseAckStaged := make(chan error, 1)
	mt.postCmd(taskCmd{kind: cmdPause, ack: pauseAckStaged})
	select {
	case k := <-staged:
		if k != cmdPause {
			t.Fatalf("暂存命令应为 pause, 实际 %v", k)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("暂停命令未被监听暂存")
	}
	pauseAckQueued := make(chan error, 1)
	mt.postCmd(taskCmd{kind: cmdPause, ack: pauseAckQueued})

	// 放行执行 → 跳过收口：控制对象取消退出，残留命令应答收尾
	strat.releaseGate(1)
	waitActorDone(t, mt, "跳过收口后")
	select {
	case err := <-pauseAckStaged:
		if !errors.Is(err, ErrTaskNotProcessing) {
			t.Fatalf("暂存尾部暂停命令应回执不可暂停, 实际 %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("暂存尾部暂停命令未得到回执")
	}
	select {
	case err := <-pauseAckQueued:
		if !errors.Is(err, ErrTaskNotProcessing) {
			t.Fatalf("通道缓冲暂停命令应回执不可暂停, 实际 %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("通道缓冲暂停命令未得到回执")
	}
	if mt.ctx.Err() == nil {
		t.Fatal("跳过收口后控制对象应已退出（任务级 ctx 取消）")
	}
	if st := mt.GetState(); st != TaskStateCreated {
		t.Fatalf("跳过收口应回执行前状态 Created, 实际 %s", taskStateName(st))
	}

	// 向已退出对象投递旧启动命令：不触发新一轮执行
	mt.postCmd(taskCmd{kind: cmdStart})
	mt.postCmd(taskCmd{kind: cmdResume})
	time.Sleep(150 * time.Millisecond)
	if got := strat.execCount(1); got != 1 {
		t.Fatalf("已退出控制对象不得重入执行, 实际 %d 次", got)
	}
	if st := mt.GetState(); st != TaskStateCreated {
		t.Fatalf("旧命令不得改变状态, 实际 %s", taskStateName(st))
	}
	waitIdle(t, mgr, 3*time.Second)
}

// TestResumeDuringPauseClosureRunsOnce 暂停收尾期间收到的显式恢复：恢复入口在状态进入
// Pausing 时发起（先于暂停收尾完成），接口直接返回成功；放行后先完成暂停收尾（Pausing→
// Paused→应答），再消费恢复命令进入恰好一轮新执行，最终完成
func TestResumeDuringPauseClosureRunsOnce(t *testing.T) {
	repo := newFakeBuiltinRepo(newBuiltinTask(1, "queueProbe"))
	strat := newQueueProbeStrategy()
	strat.regGate(1)
	strat.regPark(1)
	strat.pushMode(1, "silent") // 第 1 轮被暂停中断，不上报终态
	mgr := NewManager(1, repo, NewNoopEventPusher(), &TaskDeps{Pusher: NewNoopEventPusher()},
		map[string]ExecutionStrategy{"queueProbe": strat}, nil, nil)
	defer func() { close(mgr.closeCh); <-mgr.flushDone }()

	if err := mgr.StartTaskTrees(context.Background(), []int64{1}); err != nil {
		t.Fatalf("启动失败: %v", err)
	}
	select {
	case <-strat.enteredIDs:
	case <-time.After(3 * time.Second):
		t.Fatal("策略未被调度")
	}
	mt := managedTaskOf(mgr, 1)
	if mt == nil {
		t.Fatal("任务应已载入内存")
	}

	// 发起暂停（命令监听取消本轮执行并暂存暂停命令，应答在暂停收尾完成时送出）；
	// 先确认本轮 runCtx 已取消，再放行执行返回
	pauseDone := make(chan error, 1)
	go func() { pauseDone <- mgr.PauseTaskTrees(context.Background(), []int64{1}) }()
	waitRunCtxCancelPtr(t, mt, "命令监听应取消本轮执行")
	strat.releaseGate(1)

	// 暂停收尾进入通知停留点（状态已进入 Pausing）时发起显式恢复
	select {
	case <-strat.parkedIDs:
	case <-time.After(3 * time.Second):
		t.Fatal("暂停收尾未进入通知停留点")
	}
	if err := mgr.ResumeTaskTrees(context.Background(), []int64{1}); err != nil {
		t.Fatalf("暂停收尾期间的显式恢复应被接受: %v", err)
	}

	// 放行停留点：先完成暂停收尾，再消费恢复命令进入新一轮
	strat.releasePark(1)
	select {
	case err := <-pauseDone:
		// 恢复命令在暂停收尾后立即接受：旧暂停尚未提交即被恢复取代（持久化从未落库），
		// 接口如实返回取代错误——恢复进入瞬态使尚未完成的旧暂停请求失效，不得报整批成功
		if !errors.Is(err, ErrPausePersistSuperseded) {
			t.Fatalf("暂停应如实返回被恢复取代错误, 实际 %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("暂停收尾未返回")
	}
	select {
	case <-strat.enteredIDs:
	case <-time.After(3 * time.Second):
		t.Fatal("恢复命令未进入新一轮执行")
	}

	// 恢复轮完成后整树收口
	strat.releaseGate(1)
	waitIdle(t, mgr, 5*time.Second)
	if got := strat.execCount(1); got != 2 {
		t.Fatalf("暂停收尾期间的恢复应恰好进入一轮新执行（首启+恢复）, 实际 %d 次", got)
	}
	if u, ok := repo.statusOf(1); !ok || u.Status != task.TaskStatusFinished {
		t.Fatalf("终态应即时落盘: %+v ok=%v", u, ok)
	}
}

// TestRetryAfterTerminalStartsNewRound 显式重试按既有入口创建新一轮执行：完成后的任务经
// 重试入口重新执行恰好一轮并再次完成
func TestRetryAfterTerminalStartsNewRound(t *testing.T) {
	repo := newFakeBuiltinRepo(newBuiltinTask(1, "queueProbe"))
	strat := newQueueProbeStrategy()
	strat.regGate(1)
	mgr := NewManager(1, repo, NewNoopEventPusher(), &TaskDeps{Pusher: NewNoopEventPusher()},
		map[string]ExecutionStrategy{"queueProbe": strat}, nil, nil)
	defer func() { close(mgr.closeCh); <-mgr.flushDone }()

	if err := mgr.StartTaskTrees(context.Background(), []int64{1}); err != nil {
		t.Fatalf("启动失败: %v", err)
	}
	<-strat.enteredIDs
	strat.releaseGate(1)
	waitIdle(t, mgr, 3*time.Second)
	if got := strat.execCount(1); got != 1 {
		t.Fatalf("首轮应执行一次, 实际 %d 次", got)
	}

	// 显式重试：终态任务重建执行对象进入新轮
	if err := mgr.RetryTaskTrees(context.Background(), []int64{1}); err != nil {
		t.Fatalf("重试失败: %v", err)
	}
	select {
	case <-strat.enteredIDs:
	case <-time.After(3 * time.Second):
		t.Fatal("重试未进入执行")
	}
	strat.releaseGate(1)
	waitIdle(t, mgr, 3*time.Second)
	if got := strat.execCount(1); got != 2 {
		t.Fatalf("重试应恰好再执行一轮, 实际累计 %d 次", got)
	}
}

// TestCanAcceptNewRunLifecycle 启动资格检查的生命周期判据：运行族状态可接受新一轮；
// 已执行过至少一轮的对象进入终态后拒绝旧启动命令；冷加载对象（尚未接受过启动命令，
// 终态行重试/重开）的首条启动命令照常放行；任务级 ctx 取消（跳过收口退出）即使状态
// 非终态也拒绝；执行轮次 runCtx 取消只结束本轮，已暂停任务仍可接受恢复
func TestCanAcceptNewRunLifecycle(t *testing.T) {
	m := newTestManagedTask()
	for _, s := range []TaskState{TaskStateCreated, TaskStateWaiting, TaskStateProcessing,
		TaskStatePausing, TaskStatePaused, TaskStateStopping, TaskStateWaitingForInput} {
		m.state.Store(int32(s))
		if !m.canAcceptNewRun() {
			t.Fatalf("状态 %s 应可接受新一轮", taskStateName(s))
		}
	}
	// 已接受过启动命令的对象进入终态后拒绝旧启动命令
	m.runAccepted.Store(true)
	for _, s := range []TaskState{TaskStateFinished, TaskStateFailed, TaskStatePartlyFinished} {
		m.state.Store(int32(s))
		if m.canAcceptNewRun() {
			t.Fatalf("终态 %s 应拒绝旧启动命令", taskStateName(s))
		}
	}

	// 冷加载对象（尚未接受过启动命令）：终态行的重试/重开派发照常放行
	m2 := newTestManagedTask()
	m2.state.Store(int32(TaskStateFinished))
	if !m2.canAcceptNewRun() {
		t.Fatal("冷加载对象的首条启动命令应放行（终态行重试/重开）")
	}

	// 跳过收口后已退出的控制对象：状态回执行前快照（非终态）也拒绝
	m.state.Store(int32(TaskStateCreated))
	m.cancel()
	if m.canAcceptNewRun() {
		t.Fatal("控制对象退出后应拒绝新一轮")
	}

	// 执行轮次的 runCtx 取消只结束本轮：任务级 ctx 存活、状态 Paused 仍可接受恢复
	m3 := newTestManagedTask()
	m3.state.Store(int32(TaskStatePaused))
	roundCtx, roundCancel := context.WithCancel(context.Background())
	m3.runCtx = roundCtx
	roundCancel()
	if !m3.canAcceptNewRun() {
		t.Fatal("执行轮次取消只结束本轮, 已暂停任务应可接受恢复")
	}
}

// ==== 唤醒去重测试的读取与注入辅助 ====

// wakeRecordOf 读取任务的在途唤醒登记（排队标识；未登记返回 ok=false）
func wakeRecordOf(mgr *Manager, taskId int64) (uint64, bool) {
	mgr.mu.Lock()
	defer mgr.mu.Unlock()
	token, ok := mgr.pendingWake[taskId]
	return token, ok
}

// waitQueueClean 轮询等待整树收口干净：等待队列与在途唤醒登记清零、信号量槽位全部归还
func waitQueueClean(t *testing.T, mgr *Manager, timeout time.Duration) {
	t.Helper()
	snapshot := func() (int, int, int) {
		mgr.mu.Lock()
		defer mgr.mu.Unlock()
		return len(mgr.waitingQueue), len(mgr.pendingWake), len(mgr.semaphore)
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if queued, inFlight, held := snapshot(); queued == 0 && inFlight == 0 && held == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	queued, inFlight, held := snapshot()
	t.Fatalf("收口不清零: 等待队列 %d, 在途登记 %d, 槽位占用 %d", queued, inFlight, held)
}

// fillCmdChWithStaleWakes 用失效排队标识（0 恒不匹配任何排队）的内部唤醒命令填满任务命令
// 通道：actor 驻留于暂停收尾停留点时不消费，借此构造后续投递的命令通道忙
func fillCmdChWithStaleWakes(t *testing.T, mt *ManagedTask) {
	t.Helper()
	for i := 0; i < cap(mt.cmdCh); i++ {
		if !mt.postCmd(taskCmd{kind: cmdWake, queueToken: 0}) {
			t.Fatalf("第 %d 条填充唤醒应投递成功", i+1)
		}
	}
	if len(mt.cmdCh) != cap(mt.cmdCh) {
		t.Fatalf("命令通道应已填满, 实际 %d/%d", len(mt.cmdCh), cap(mt.cmdCh))
	}
}

// parkQueuedTaskForPause 让等待队列中的任务在暂停收尾停留点驻留：直投暂停命令（不经批量
// 暂停入口的摘队，等待队列条目保留），actor 驻留通知停留点、暂停尚未收尾，返回暂停应答通道
func parkQueuedTaskForPause(t *testing.T, strat *queueProbeStrategy, mt *ManagedTask) chan error {
	t.Helper()
	strat.regPark(mt.taskId)
	pauseAck := make(chan error, 1)
	mt.postCmd(taskCmd{kind: cmdPause, ack: pauseAck})
	select {
	case id := <-strat.parkedIDs:
		if id != mt.taskId {
			t.Fatalf("停留点应属于任务 %d, 实际 %d", mt.taskId, id)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("任务 %d 未进入暂停收尾停留点", mt.taskId)
	}
	return pauseAck
}

// startProbeTask 启动单任务并等待其进入执行（受闸门驻留）
func startProbeTask(t *testing.T, mgr *Manager, strat *queueProbeStrategy, id int64) {
	t.Helper()
	if err := mgr.StartTaskTrees(context.Background(), []int64{id}); err != nil {
		t.Fatalf("启动任务 %d 失败: %v", id, err)
	}
	select {
	case got := <-strat.enteredIDs:
		if got != id {
			t.Fatalf("应轮到任务 %d 执行, 实际 %d", id, got)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("任务 %d 未进入执行", id)
	}
}

// TestQueueEnqueueRaceWindowsRescued 入队交界的两个漏唤醒窗口：最后一次槽位释放落在
// 抢槽失败与队列登记之间（登记前调度不可见，发布完成后触发的调度使任务仍被唤醒），
// 以及落在队列登记与等待状态置位之间（窗口内调度已登记在途并投递唤醒，发布完成后
// 触发的调度按在途登记不再重复唤醒）。两个窗口下任务都恰好执行一轮，收口登记清零
func TestQueueEnqueueRaceWindowsRescued(t *testing.T) {
	t.Run("抢槽失败到登记窗口", func(t *testing.T) {
		repo := newFakeBuiltinRepo(newBuiltinTask(1, "queueProbe"))
		strat := newQueueProbeStrategy()
		strat.regGate(1)
		mgr := NewManager(1, repo, NewNoopEventPusher(), &TaskDeps{Pusher: NewNoopEventPusher()},
			map[string]ExecutionStrategy{"queueProbe": strat}, nil, nil)
		defer func() { close(mgr.closeCh); <-mgr.flushDone }()

		// 预占唯一槽位：任务抢槽失败后停在队列登记前的注入点
		mgr.semaphore <- struct{}{}
		stage := make(chan int, 1)
		resume := make(chan struct{})
		enqueueStageHook = func(s int) {
			if s == enqueueStageBeforeRegister {
				stage <- s
				<-resume
			}
		}
		defer func() { enqueueStageHook = nil }()
		if err := mgr.StartTaskTrees(context.Background(), []int64{1}); err != nil {
			t.Fatalf("启动失败: %v", err)
		}
		select {
		case <-stage:
		case <-time.After(3 * time.Second):
			t.Fatal("任务未到达队列登记前停留点")
		}

		// 窗口内槽位释放+调度：任务未登记，调度不可见、不登记在途
		<-mgr.semaphore
		mgr.dispatchFromQueue()
		if _, ok := wakeRecordOf(mgr, 1); ok {
			t.Fatal("登记前的调度不应登记在途唤醒")
		}

		// 放行登记：发布完成后触发一次调度，任务被唤醒并抢槽执行恰好一轮
		close(resume)
		select {
		case <-strat.enteredIDs:
		case <-time.After(3 * time.Second):
			t.Fatal("发布完成后的调度未唤醒任务进入执行")
		}
		strat.releaseGate(1)
		waitIdle(t, mgr, 3*time.Second)
		waitQueueClean(t, mgr, 3*time.Second)
		if got := strat.execCount(1); got != 1 {
			t.Fatalf("窗口内释放的任务应恰好执行一轮, 实际 %d 次", got)
		}
	})
	t.Run("登记到资格可见窗口", func(t *testing.T) {
		repo := newFakeBuiltinRepo(newBuiltinTask(2, "queueProbe"))
		strat := newQueueProbeStrategy()
		strat.regGate(2)
		mgr := NewManager(1, repo, NewNoopEventPusher(), &TaskDeps{Pusher: NewNoopEventPusher()},
			map[string]ExecutionStrategy{"queueProbe": strat}, nil, nil)
		defer func() { close(mgr.closeCh); <-mgr.flushDone }()

		mgr.semaphore <- struct{}{}
		stage := make(chan int, 1)
		resume := make(chan struct{})
		enqueueStageHook = func(s int) {
			if s == enqueueStageAfterRegister {
				stage <- s
				<-resume
			}
		}
		defer func() { enqueueStageHook = nil }()
		if err := mgr.StartTaskTrees(context.Background(), []int64{2}); err != nil {
			t.Fatalf("启动失败: %v", err)
		}
		mt := managedTaskOf(mgr, 2)
		if mt == nil {
			t.Fatal("任务应已载入内存")
		}
		// 受控监听先注入：发布完成后若被重复唤醒，命令将在此轮执行期间被暂存
		staged := make(chan cmdKind, 4)
		injectStagingWatcher(mt, staged)
		select {
		case <-stage:
		case <-time.After(3 * time.Second):
			t.Fatal("任务未到达队列登记后停留点")
		}

		// 窗口内槽位释放+调度：排队资格已登记，调度登记在途并投递唤醒
		<-mgr.semaphore
		mgr.dispatchFromQueue()
		if _, ok := wakeRecordOf(mgr, 2); !ok {
			t.Fatal("窗口内调度应登记在途唤醒")
		}
		waitCmdChLen(t, mt, 1, "窗口内调度应投递内部唤醒")

		// 放行等待状态置位：发布完成后触发的调度按在途登记不再重复唤醒，任务抢槽执行一轮
		close(resume)
		select {
		case <-strat.enteredIDs:
		case <-time.After(3 * time.Second):
			t.Fatal("任务未进入执行")
		}
		select {
		case k := <-staged:
			t.Fatalf("同一次排队不应有第二条唤醒, 暂存到 %v", k)
		default:
		}
		strat.releaseGate(2)
		waitIdle(t, mgr, 3*time.Second)
		waitQueueClean(t, mgr, 3*time.Second)
		if got := strat.execCount(2); got != 1 {
			t.Fatalf("窗口内释放的任务应恰好执行一轮, 实际 %d 次", got)
		}
	})
}

// TestQueueWakeGrabFailureRetainsEligibility 内部唤醒消费时抢槽失败：保留等待资格（排队
// 标识不变、仍在队列、停留等待状态），核销本次在途登记并触发一次调度尝试（无自由槽不重投）；
// 下次槽位释放重新调度唤醒，任务恰好执行一轮
func TestQueueWakeGrabFailureRetainsEligibility(t *testing.T) {
	repo := newFakeBuiltinRepo(newBuiltinTask(1, "queueProbe"), newBuiltinTask(2, "queueProbe"))
	strat := newQueueProbeStrategy()
	strat.regGate(1)
	strat.regGate(2)
	mgr := NewManager(1, repo, NewNoopEventPusher(), &TaskDeps{Pusher: NewNoopEventPusher()},
		map[string]ExecutionStrategy{"queueProbe": strat}, nil, nil)
	defer func() { close(mgr.closeCh); <-mgr.flushDone }()

	startProbeTask(t, mgr, strat, 1)
	if err := mgr.StartTaskTrees(context.Background(), []int64{2}); err != nil {
		t.Fatalf("启动任务 2 失败: %v", err)
	}
	waitState(t, mgr, 2, TaskStateWaiting, 3*time.Second)
	mt2 := managedTaskOf(mgr, 2)
	if mt2 == nil {
		t.Fatal("任务 2 应已载入内存")
	}
	token := mt2.queueToken.Load()

	// 手工登记在途并投递内部唤醒（唯一槽位被任务 1 持有，构造消费时抢槽失败的交错）
	mgr.mu.Lock()
	mgr.pendingWake[2] = token
	mgr.mu.Unlock()
	mt2.postCmd(taskCmd{kind: cmdWake, queueToken: token})

	// 抢槽失败路径核销登记：保留等待资格（排队标识不变、仍在队列、停留等待状态）
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, ok := wakeRecordOf(mgr, 2); !ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("抢槽失败后本次在途登记应被核销")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if mt2.queueToken.Load() != token {
		t.Fatal("抢槽失败应保留原排队标识")
	}
	if !queueContains(mgr, 2) {
		t.Fatal("抢槽失败应保留等待队列资格")
	}
	if mt2.GetState() != TaskStateWaiting {
		t.Fatalf("抢槽失败后应停留等待状态, 实际 %s", taskStateName(mt2.GetState()))
	}

	// 任务 1 完成 → 槽位释放自动调度 → 任务 2 被重新唤醒执行一轮
	strat.releaseGate(1)
	select {
	case got := <-strat.enteredIDs:
		if got != 2 {
			t.Fatalf("应轮到任务 2 执行, 实际 %d", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("任务 2 未被重新唤醒进入执行")
	}
	strat.releaseGate(2)
	waitIdle(t, mgr, 3*time.Second)
	waitQueueClean(t, mgr, 3*time.Second)
	if got := strat.execCount(2); got != 1 {
		t.Fatalf("任务 2 应恰好执行一轮, 实际 %d 次", got)
	}
}

// TestQueueHeadPauseResumeRequeue 取消队首及重新排队：批量暂停队首（真实入口，应答成功、
// 摘队、在途登记核销），执行任务释放后队列推进到下一等待者；显式恢复队首（接口返回成功）
// 在槽位满时重新排队（新排队标识），下次释放唤醒后恰好执行一轮
func TestQueueHeadPauseResumeRequeue(t *testing.T) {
	repo := newFakeBuiltinRepo(newBuiltinTask(1, "queueProbe"), newBuiltinTask(2, "queueProbe"),
		newBuiltinTask(3, "queueProbe"))
	strat := newQueueProbeStrategy()
	strat.regGate(1)
	strat.regGate(2)
	strat.regGate(3)
	mgr := NewManager(1, repo, NewNoopEventPusher(), &TaskDeps{Pusher: NewNoopEventPusher()},
		map[string]ExecutionStrategy{"queueProbe": strat}, nil, nil)
	defer func() { close(mgr.closeCh); <-mgr.flushDone }()

	startProbeTask(t, mgr, strat, 1)
	// 依次入队保证 FIFO：队首=2，其后=3
	if err := mgr.StartTaskTrees(context.Background(), []int64{2}); err != nil {
		t.Fatalf("启动任务 2 失败: %v", err)
	}
	waitState(t, mgr, 2, TaskStateWaiting, 3*time.Second)
	if err := mgr.StartTaskTrees(context.Background(), []int64{3}); err != nil {
		t.Fatalf("启动任务 3 失败: %v", err)
	}
	waitState(t, mgr, 3, TaskStateWaiting, 3*time.Second)
	mt2 := managedTaskOf(mgr, 2)
	if mt2 == nil {
		t.Fatal("任务 2 应已载入内存")
	}
	headToken := mt2.queueToken.Load()

	// 暂停队首（真实入口）：应答成功、摘队、无在途登记残留
	if err := mgr.PauseTaskTrees(context.Background(), []int64{2}); err != nil {
		t.Fatalf("暂停队首应成功: %v", err)
	}
	waitTaskStatePtr(t, mt2, TaskStatePaused, "队首应暂停")
	if queueContains(mgr, 2) {
		t.Fatal("暂停后队首应已摘队")
	}
	if _, ok := wakeRecordOf(mgr, 2); ok {
		t.Fatal("暂停后队首不应有在途唤醒登记")
	}

	// 执行任务释放 → 队列推进到任务 3
	strat.releaseGate(1)
	select {
	case got := <-strat.enteredIDs:
		if got != 3 {
			t.Fatalf("应轮到任务 3 执行, 实际 %d", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("任务 3 未被唤醒进入执行")
	}

	// 显式恢复队首（真实入口，接口返回成功）：槽位满重新排队（新排队标识）
	if err := mgr.ResumeTaskTrees(context.Background(), []int64{2}); err != nil {
		t.Fatalf("恢复接口应返回成功: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for !queueContains(mgr, 2) {
		if time.Now().After(deadline) {
			t.Fatal("恢复后任务 2 应重新排队")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if mt2.queueToken.Load() == headToken {
		t.Fatal("重新排队应分配新排队标识")
	}
	if mt2.GetState() != TaskStateWaiting {
		t.Fatalf("重新排队后应停留等待状态, 实际 %s", taskStateName(mt2.GetState()))
	}

	// 任务 3 完成 → 下次释放唤醒任务 2 → 恰好执行一轮
	strat.releaseGate(3)
	select {
	case got := <-strat.enteredIDs:
		if got != 2 {
			t.Fatalf("应轮到任务 2 执行, 实际 %d", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("任务 2 未被重新唤醒进入执行")
	}
	strat.releaseGate(2)
	waitIdle(t, mgr, 3*time.Second)
	waitQueueClean(t, mgr, 3*time.Second)
	if got := strat.execCount(2); got != 1 {
		t.Fatalf("任务 2 应恰好执行一轮, 实际 %d 次", got)
	}
}

// TestPausePostRejectedRestoresQueueEligibility 批量暂停拒投的等待资格恢复：队首在暂停
// 收尾停留点驻留期间命令通道被填满，批量暂停摘队后拒投——接口如实返回拒投错误，同一控制
// 对象与同一排队身份仍有效时恢复等待资格；随后迟到的直投暂停完成收尾（应答成功），恢复的
// 资格随离开等待状态失效（出队）；执行任务释放后队列推进到后续等待者，恢复入口推进该任务
// 恰好执行一轮
func TestPausePostRejectedRestoresQueueEligibility(t *testing.T) {
	repo := newFakeBuiltinRepo(newBuiltinTask(1, "queueProbe"), newBuiltinTask(2, "queueProbe"),
		newBuiltinTask(3, "queueProbe"))
	strat := newQueueProbeStrategy()
	strat.regGate(1)
	strat.regGate(2)
	strat.regGate(3)
	mgr := NewManager(1, repo, NewNoopEventPusher(), &TaskDeps{Pusher: NewNoopEventPusher()},
		map[string]ExecutionStrategy{"queueProbe": strat}, nil, nil)
	defer func() { close(mgr.closeCh); <-mgr.flushDone }()

	startProbeTask(t, mgr, strat, 1)
	if err := mgr.StartTaskTrees(context.Background(), []int64{2}); err != nil {
		t.Fatalf("启动任务 2 失败: %v", err)
	}
	waitState(t, mgr, 2, TaskStateWaiting, 3*time.Second)
	if err := mgr.StartTaskTrees(context.Background(), []int64{3}); err != nil {
		t.Fatalf("启动任务 3 失败: %v", err)
	}
	waitState(t, mgr, 3, TaskStateWaiting, 3*time.Second)
	mt2 := managedTaskOf(mgr, 2)
	if mt2 == nil {
		t.Fatal("任务 2 应已载入内存")
	}
	token2 := mt2.queueToken.Load()

	// 队首直投暂停并驻留暂停收尾（等待队列条目保留），随后填满命令通道
	pauseAck := parkQueuedTaskForPause(t, strat, mt2)
	fillCmdChWithStaleWakes(t, mt2)

	// 批量暂停：摘队后拒投，如实上抛；同一排队身份仍有效，恢复等待资格
	err := mgr.PauseTaskTrees(context.Background(), []int64{2})
	if !errors.Is(err, ErrCmdQueueFull) {
		t.Fatalf("批量暂停应如实返回拒投错误, 实际 %v", err)
	}
	if !queueContains(mgr, 2) {
		t.Fatal("拒投后应恢复等待队列资格")
	}
	if mt2.queueToken.Load() != token2 {
		t.Fatal("恢复资格应续用同一排队标识")
	}
	if mt2.GetState() != TaskStateWaiting {
		t.Fatalf("恢复资格后应停留等待状态, 实际 %s", taskStateName(mt2.GetState()))
	}

	// 放行驻留：迟到的直投暂停收尾成功（应答 nil），离开等待状态使恢复的资格失效（出队）
	strat.releasePark(2)
	select {
	case err := <-pauseAck:
		if err != nil {
			t.Fatalf("迟到的暂停收尾应成功: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("迟到的暂停应答未到达")
	}
	waitTaskStatePtr(t, mt2, TaskStatePaused, "任务应暂停收尾")
	deadline := time.Now().Add(3 * time.Second)
	for queueContains(mgr, 2) {
		if time.Now().After(deadline) {
			t.Fatal("离开等待状态后应出队")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// 队列推进：执行任务释放后任务 3 抢槽执行
	strat.releaseGate(1)
	select {
	case got := <-strat.enteredIDs:
		if got != 3 {
			t.Fatalf("应轮到任务 3 执行, 实际 %d", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("任务 3 未被唤醒进入执行")
	}

	// 恢复任务 2 → 槽位满重新排队 → 任务 3 完成后唤醒执行恰好一轮
	if err := mgr.ResumeTaskTrees(context.Background(), []int64{2}); err != nil {
		t.Fatalf("恢复接口应返回成功: %v", err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for !queueContains(mgr, 2) {
		if time.Now().After(deadline) {
			t.Fatal("恢复后任务 2 应重新排队")
		}
		time.Sleep(5 * time.Millisecond)
	}
	strat.releaseGate(3)
	select {
	case got := <-strat.enteredIDs:
		if got != 2 {
			t.Fatalf("应轮到任务 2 执行, 实际 %d", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("任务 2 未被重新唤醒进入执行")
	}
	strat.releaseGate(2)
	waitIdle(t, mgr, 3*time.Second)
	waitQueueClean(t, mgr, 3*time.Second)
	if got := strat.execCount(2); got != 1 {
		t.Fatalf("任务 2 应恰好执行一轮, 实际 %d 次", got)
	}
}

// TestWakePostBusyRetriesThenConsistent 内部唤醒投递遇命令通道忙：调度登记在途后拒投，
// 转后台有界重试；迟到的直投暂停完成收尾使任务离开等待（出队并核销在途登记），后台重试
// 在登记核销后作废（迟到唤醒不触发执行）；任务经恢复入口推进恰好一轮，登记最终清零
func TestWakePostBusyRetriesThenConsistent(t *testing.T) {
	repo := newFakeBuiltinRepo(newBuiltinTask(1, "queueProbe"))
	strat := newQueueProbeStrategy()
	strat.regGate(1)
	mgr := NewManager(1, repo, NewNoopEventPusher(), &TaskDeps{Pusher: NewNoopEventPusher()},
		map[string]ExecutionStrategy{"queueProbe": strat}, nil, nil)
	defer func() { close(mgr.closeCh); <-mgr.flushDone }()

	// 预占唯一槽位：任务进入等待队列
	mgr.semaphore <- struct{}{}
	if err := mgr.StartTaskTrees(context.Background(), []int64{1}); err != nil {
		t.Fatalf("启动失败: %v", err)
	}
	waitState(t, mgr, 1, TaskStateWaiting, 3*time.Second)
	mt := managedTaskOf(mgr, 1)
	if mt == nil {
		t.Fatal("任务应已载入内存")
	}

	// 直投暂停驻留暂停收尾（等待队列条目保留），随后填满命令通道
	pauseAck := parkQueuedTaskForPause(t, strat, mt)
	fillCmdChWithStaleWakes(t, mt)

	// 释放槽位并触发调度：登记在途后唤醒拒投（命令通道忙，转后台有界重试）
	<-mgr.semaphore
	mgr.dispatchFromQueue()
	if _, ok := wakeRecordOf(mgr, 1); !ok {
		t.Fatal("调度应先登记在途唤醒")
	}

	// 放行驻留：迟到的直投暂停收尾（应答 nil）→ Paused → 出队并核销在途登记
	strat.releasePark(1)
	select {
	case err := <-pauseAck:
		if err != nil {
			t.Fatalf("迟到的暂停收尾应成功: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("迟到的暂停应答未到达")
	}
	waitTaskStatePtr(t, mt, TaskStatePaused, "任务应暂停收尾")
	deadline := time.Now().Add(3 * time.Second)
	for {
		_, inFlight := wakeRecordOf(mgr, 1)
		if !inFlight && !queueContains(mgr, 1) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("离开等待状态后应出队并核销在途登记")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// 迟到唤醒不触发执行；恢复入口推进恰好一轮
	if err := mgr.ResumeTaskTrees(context.Background(), []int64{1}); err != nil {
		t.Fatalf("恢复接口应返回成功: %v", err)
	}
	select {
	case <-strat.enteredIDs:
	case <-time.After(3 * time.Second):
		t.Fatal("恢复未进入执行")
	}
	strat.releaseGate(1)
	waitIdle(t, mgr, 3*time.Second)
	waitQueueClean(t, mgr, 3*time.Second)
	if got := strat.execCount(1); got != 1 {
		t.Fatalf("任务应恰好执行一轮, 实际 %d 次", got)
	}
}

// TestStopAndPluginStopPostRejectedKeepWaitingAdvancing 停止与按插件终止对等待任务的拒投：
// 命令通道忙时摘队后的停止/终止命令拒投，按同一控制对象与同一排队身份恢复等待资格；迟到
// 的直投暂停随后收尾（拒投的停止/终止命令已丢失，任务不被失败），任务经恢复入口推进恰好
// 执行一轮
func TestStopAndPluginStopPostRejectedKeepWaitingAdvancing(t *testing.T) {
	t.Run("批量停止拒投恢复等待资格", func(t *testing.T) {
		repo := newFakeBuiltinRepo(newBuiltinTask(1, "queueProbe"), newBuiltinTask(2, "queueProbe"))
		strat := newQueueProbeStrategy()
		strat.regGate(1)
		strat.regGate(2)
		mgr := NewManager(1, repo, NewNoopEventPusher(), &TaskDeps{Pusher: NewNoopEventPusher()},
			map[string]ExecutionStrategy{"queueProbe": strat}, nil, nil)
		defer func() { close(mgr.closeCh); <-mgr.flushDone }()

		startProbeTask(t, mgr, strat, 1)
		if err := mgr.StartTaskTrees(context.Background(), []int64{2}); err != nil {
			t.Fatalf("启动任务 2 失败: %v", err)
		}
		waitState(t, mgr, 2, TaskStateWaiting, 3*time.Second)
		mt2 := managedTaskOf(mgr, 2)
		if mt2 == nil {
			t.Fatal("任务 2 应已载入内存")
		}
		token2 := mt2.queueToken.Load()
		pauseAck := parkQueuedTaskForPause(t, strat, mt2)
		fillCmdChWithStaleWakes(t, mt2)

		// 批量停止：摘队后拒投 → 按同一控制对象与排队身份恢复等待资格。接口如实返回部分
		// 失败错误（拒投目标未被停止，不得报整批成功），恢复结果以队列与状态断言
		err := mgr.StopTaskTrees(context.Background(), []int64{2})
		if !errors.Is(err, ErrCmdQueueFull) {
			t.Fatalf("批量停止应如实返回拒投部分失败错误, 实际 %v", err)
		}
		if !queueContains(mgr, 2) {
			t.Fatal("停止拒投后应恢复等待队列资格")
		}
		if mt2.queueToken.Load() != token2 {
			t.Fatal("恢复资格应续用同一排队标识")
		}
		if mt2.GetState() != TaskStateWaiting {
			t.Fatalf("恢复资格后应停留等待状态, 实际 %s", taskStateName(mt2.GetState()))
		}

		// 放行驻留：迟到的直投暂停收尾 → Paused → 出队（拒投的停止命令已丢失,任务不被失败）
		strat.releasePark(2)
		select {
		case err := <-pauseAck:
			if err != nil {
				t.Fatalf("迟到的暂停收尾应成功: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("迟到的暂停应答未到达")
		}
		waitTaskStatePtr(t, mt2, TaskStatePaused, "任务应暂停收尾")
		deadline := time.Now().Add(3 * time.Second)
		for queueContains(mgr, 2) {
			if time.Now().After(deadline) {
				t.Fatal("离开等待状态后应出队")
			}
			time.Sleep(5 * time.Millisecond)
		}
		if mt2.GetState() == TaskStateFailed {
			t.Fatal("拒投的停止命令不应使任务失败")
		}

		// 推进：释放执行任务归还槽位，恢复入口进入恰好一轮执行
		strat.releaseGate(1)
		deadline = time.Now().Add(3 * time.Second)
		for managedTaskOf(mgr, 1) != nil {
			if time.Now().After(deadline) {
				t.Fatal("执行任务完成后应清理内存")
			}
			time.Sleep(5 * time.Millisecond)
		}
		if err := mgr.ResumeTaskTrees(context.Background(), []int64{2}); err != nil {
			t.Fatalf("恢复接口应返回成功: %v", err)
		}
		select {
		case <-strat.enteredIDs:
		case <-time.After(3 * time.Second):
			t.Fatal("恢复未进入执行")
		}
		strat.releaseGate(2)
		waitIdle(t, mgr, 3*time.Second)
		waitQueueClean(t, mgr, 3*time.Second)
		if got := strat.execCount(2); got != 1 {
			t.Fatalf("任务 2 应恰好执行一轮, 实际 %d 次", got)
		}
	})
	t.Run("按插件终止拒投恢复等待资格", func(t *testing.T) {
		const pluginA = "com.example.plugin"
		repo := newFakeBuiltinRepo(newBuiltinTask(1, "queueProbe"), newBuiltinTask(2, "queueProbe"))
		strat := newQueueProbeStrategy()
		strat.regGate(1)
		strat.regGate(2)
		wt := domain.NewWorkTask(2)
		wt.PluginPublicID = sql.NullString{String: pluginA, Valid: true}
		mgr := NewManager(1, repo, NewNoopEventPusher(), &TaskDeps{Pusher: NewNoopEventPusher()},
			map[string]ExecutionStrategy{"queueProbe": strat}, &fakeWorkTaskProjector{rows: map[int64]*domain.WorkTask{2: wt}}, nil)
		defer func() { close(mgr.closeCh); <-mgr.flushDone }()

		startProbeTask(t, mgr, strat, 1)
		if err := mgr.StartTaskTrees(context.Background(), []int64{2}); err != nil {
			t.Fatalf("启动任务 2 失败: %v", err)
		}
		waitState(t, mgr, 2, TaskStateWaiting, 3*time.Second)
		mt2 := managedTaskOf(mgr, 2)
		if mt2 == nil {
			t.Fatal("任务 2 应已载入内存")
		}
		token2 := mt2.queueToken.Load()
		pauseAck := parkQueuedTaskForPause(t, strat, mt2)
		fillCmdChWithStaleWakes(t, mt2)

		// 按插件终止：摘队后拒投 → 按同一控制对象与排队身份恢复等待资格（调用同步完成）
		if err := mgr.StopTasksByPlugin(context.Background(), pluginA, "所属插件已停用"); err != nil {
			t.Fatalf("按插件终止调用不应失败: %v", err)
		}
		if !queueContains(mgr, 2) {
			t.Fatal("终止拒投后应恢复等待队列资格")
		}
		if mt2.queueToken.Load() != token2 {
			t.Fatal("恢复资格应续用同一排队标识")
		}
		if mt2.GetState() != TaskStateWaiting {
			t.Fatalf("恢复资格后应停留等待状态, 实际 %s", taskStateName(mt2.GetState()))
		}

		// 放行驻留：迟到的直投暂停收尾 → Paused → 出队（拒投的终止命令已丢失,任务不被失败）
		strat.releasePark(2)
		select {
		case err := <-pauseAck:
			if err != nil {
				t.Fatalf("迟到的暂停收尾应成功: %v", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("迟到的暂停应答未到达")
		}
		waitTaskStatePtr(t, mt2, TaskStatePaused, "任务应暂停收尾")
		deadline := time.Now().Add(3 * time.Second)
		for queueContains(mgr, 2) {
			if time.Now().After(deadline) {
				t.Fatal("离开等待状态后应出队")
			}
			time.Sleep(5 * time.Millisecond)
		}
		if mt2.GetState() == TaskStateFailed {
			t.Fatal("拒投的终止命令不应使任务失败")
		}

		// 推进：释放执行任务归还槽位，恢复入口进入恰好一轮执行
		strat.releaseGate(1)
		deadline = time.Now().Add(3 * time.Second)
		for managedTaskOf(mgr, 1) != nil {
			if time.Now().After(deadline) {
				t.Fatal("执行任务完成后应清理内存")
			}
			time.Sleep(5 * time.Millisecond)
		}
		if err := mgr.ResumeTaskTrees(context.Background(), []int64{2}); err != nil {
			t.Fatalf("恢复接口应返回成功: %v", err)
		}
		select {
		case <-strat.enteredIDs:
		case <-time.After(3 * time.Second):
			t.Fatal("恢复未进入执行")
		}
		strat.releaseGate(2)
		waitIdle(t, mgr, 3*time.Second)
		waitQueueClean(t, mgr, 3*time.Second)
		if got := strat.execCount(2); got != 1 {
			t.Fatalf("任务 2 应恰好执行一轮, 实际 %d 次", got)
		}
	})
}

// ==== 阶段3 批量队列移除测试：同步登记、批量摘队、拒投凭据与确认登记协调 ====

// queueSnapshot 读取等待队列的任务 ID 快照（锁内一致性视图，供顺序断言）
func queueSnapshot(mgr *Manager) []int64 {
	mgr.mu.Lock()
	defer mgr.mu.Unlock()
	ids := make([]int64, 0, len(mgr.waitingQueue))
	for _, t := range mgr.waitingQueue {
		ids = append(ids, t.taskId)
	}
	return ids
}

// queuedSetOf 读取成员登记快照（taskId → 排队对象指针是否为本对象）
func queuedSetOf(mgr *Manager, taskId int64) (*ManagedTask, bool) {
	mgr.mu.Lock()
	defer mgr.mu.Unlock()
	t, ok := mgr.queuedSet[taskId]
	return t, ok
}

// newRegistryTask 构造挂接到 mgr 的最小托管任务（不启动 actor），指定排队标识与状态
func newRegistryTask(mgr *Manager, id int64, token uint64, state TaskState) *ManagedTask {
	mt := newTestManagedTask()
	mt.taskId = id
	mt.manager = mgr
	mt.queueToken.Store(token)
	mt.state.Store(int32(state))
	return mt
}

// registerQueued 把任务登记进等待队列与成员登记（模拟已发布的排队资格）
func registerQueued(mgr *Manager, mt *ManagedTask) {
	mgr.mu.Lock()
	mgr.waitingQueue = append(mgr.waitingQueue, mt)
	mgr.queuedSet[mt.taskId] = mt
	mgr.mu.Unlock()
}

// TestResumeSignalSurvivesQueueRequeue 疑点1 修复回归：恢复经等待队列重新排队后进入执行
// 必须保住明确恢复信号（续传分叉）。任务占满槽位→恢复重排队（新排队标识）→槽位释放唤醒
// 进入执行：恢复信号为真；对照的全新排队任务（从未暂停/恢复）恢复信号为假
func TestResumeSignalSurvivesQueueRequeue(t *testing.T) {
	repo := newFakeBuiltinRepo(newBuiltinTask(1, "demo"), newBuiltinTask(2, "demo"), newBuiltinTask(3, "demo"))
	strat := newScriptedStrategy("finish")
	mgr := NewManager(1, repo, NewNoopEventPusher(), &TaskDeps{Pusher: NewNoopEventPusher()},
		map[string]ExecutionStrategy{"demo": strat}, nil, nil)
	defer func() { close(mgr.closeCh); <-mgr.flushDone }()

	// 任务 1 占住唯一槽位（阻塞在 release）
	if err := mgr.StartTaskTrees(context.Background(), []int64{1}); err != nil {
		t.Fatalf("启动任务 1 失败: %v", err)
	}
	<-strat.entered
	// 任务 2 抢槽失败入等待队列
	if err := mgr.StartTaskTrees(context.Background(), []int64{2}); err != nil {
		t.Fatalf("启动任务 2 失败: %v", err)
	}
	waitState(t, mgr, 2, TaskStateWaiting, 3*time.Second)

	// 批量暂停任务 2（真实入口：整批摘队）→ Paused
	if err := mgr.PauseTaskTrees(context.Background(), []int64{2}); err != nil {
		t.Fatalf("暂停任务 2 应成功: %v", err)
	}
	waitState(t, mgr, 2, TaskStatePaused, 3*time.Second)

	// 恢复任务 2：显式恢复命令接受 → 槽位满重新排队（经等待队列中转，新排队标识）
	if err := mgr.ResumeTaskTrees(context.Background(), []int64{2}); err != nil {
		t.Fatalf("恢复任务 2 应成功: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for !queueContains(mgr, 2) {
		if time.Now().After(deadline) {
			t.Fatal("恢复后任务 2 应重新排队")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// 任务 1 完成 → 槽位释放 → 唤醒任务 2 经队列进入执行
	strat.release <- struct{}{}
	select {
	case <-strat.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("任务 2 未被唤醒进入执行")
	}
	var h2 StrategyHandle
	for _, h := range strat.allHandles() {
		if h.Task().GetID() == 2 {
			h2 = h
		}
	}
	if h2 == nil {
		t.Fatal("任务 2 应有执行句柄")
	}
	// 疑点1 断言：经等待队列中转的恢复不得丢失续传意图（修复前 state_seen=Waiting → false）
	if !h2.ResumeRequested() {
		t.Fatal("经等待队列重新排队的恢复应置恢复信号（续传分叉不得丢失）")
	}

	// 对照：任务 3 全新排队（从未暂停/恢复）→ 恢复信号为假（全新执行）
	if err := mgr.StartTaskTrees(context.Background(), []int64{3}); err != nil {
		t.Fatalf("启动任务 3 失败: %v", err)
	}
	waitState(t, mgr, 3, TaskStateWaiting, 3*time.Second)
	strat.release <- struct{}{} // 任务 2 完成 → 唤醒任务 3
	select {
	case <-strat.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("任务 3 未被唤醒进入执行")
	}
	var h3 StrategyHandle
	for _, h := range strat.allHandles() {
		if h.Task().GetID() == 3 {
			h3 = h
		}
	}
	if h3 == nil {
		t.Fatal("任务 3 应有执行句柄")
	}
	if h3.ResumeRequested() {
		t.Fatal("全新排队任务进入执行应为全新执行（恢复信号假）")
	}

	strat.release <- struct{}{}
	waitIdle(t, mgr, 3*time.Second)
	waitQueueClean(t, mgr, 3*time.Second)
}

// TestBatchDequeueKeepsOrderClearsWakes 批量摘队整批语义：一次批量暂停摘除多个等待目标，
// 未移除项保持先进先出相对顺序，在途唤醒登记按对象核销，队列与成员登记一致；其余树顺序
// 推进正确（队首先于队尾）
func TestBatchDequeueKeepsOrderClearsWakes(t *testing.T) {
	repo := newFakeBuiltinRepo(newBuiltinTask(1, "queueProbe"), newBuiltinTask(2, "queueProbe"),
		newBuiltinTask(3, "queueProbe"), newBuiltinTask(4, "queueProbe"))
	strat := newQueueProbeStrategy()
	for id := int64(1); id <= 4; id++ {
		strat.regGate(id)
	}
	mgr := NewManager(1, repo, NewNoopEventPusher(), &TaskDeps{Pusher: NewNoopEventPusher()},
		map[string]ExecutionStrategy{"queueProbe": strat}, nil, nil)
	defer func() { close(mgr.closeCh); <-mgr.flushDone }()

	// 任务 1 占住唯一槽位；任务 2/3/4 依次入队保证 FIFO
	startProbeTask(t, mgr, strat, 1)
	for _, id := range []int64{2, 3, 4} {
		if err := mgr.StartTaskTrees(context.Background(), []int64{id}); err != nil {
			t.Fatalf("启动任务 %d 失败: %v", id, err)
		}
		waitState(t, mgr, id, TaskStateWaiting, 3*time.Second)
	}
	if got := queueSnapshot(mgr); len(got) != 3 || got[0] != 2 || got[1] != 3 || got[2] != 4 {
		t.Fatalf("入队顺序应为 [2 3 4], 实际 %v", got)
	}
	mt3 := managedTaskOf(mgr, 3)
	mt4 := managedTaskOf(mgr, 4)
	// 预置在途唤醒登记（模拟调度已登记）：批量摘队应按对象核销
	mgr.mu.Lock()
	mgr.pendingWake[3] = mt3.queueToken.Load()
	mgr.pendingWake[4] = mt4.queueToken.Load()
	mgr.mu.Unlock()

	// 一次批量暂停摘除 3/4：队列只剩队首 2（相对顺序保持），登记与在途清零，目标 Paused
	if err := mgr.PauseTaskTrees(context.Background(), []int64{3, 4}); err != nil {
		t.Fatalf("批量暂停应成功: %v", err)
	}
	waitTaskStatePtr(t, mt3, TaskStatePaused, "任务 3 应暂停")
	waitTaskStatePtr(t, mt4, TaskStatePaused, "任务 4 应暂停")
	if got := queueSnapshot(mgr); len(got) != 1 || got[0] != 2 {
		t.Fatalf("批量摘队后队列应为 [2], 实际 %v", got)
	}
	if _, ok := queuedSetOf(mgr, 3); ok {
		t.Fatal("任务 3 成员登记应已摘除")
	}
	if _, ok := queuedSetOf(mgr, 4); ok {
		t.Fatal("任务 4 成员登记应已摘除")
	}
	if _, ok := wakeRecordOf(mgr, 3); ok {
		t.Fatal("任务 3 在途唤醒应已核销")
	}
	if _, ok := wakeRecordOf(mgr, 4); ok {
		t.Fatal("任务 4 在途唤醒应已核销")
	}

	// 推进：任务 1 完成后队首 2 先被唤醒；恢复暂停的 3/4（槽位已释放）并放行收口
	strat.releaseGate(1)
	select {
	case got := <-strat.enteredIDs:
		if got != 2 {
			t.Fatalf("应轮到队首任务 2 执行, 实际 %d", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("队首任务 2 未被唤醒进入执行")
	}
	strat.releaseGate(2)
	if err := mgr.ResumeTaskTrees(context.Background(), []int64{3, 4}); err != nil {
		t.Fatalf("恢复暂停任务应成功: %v", err)
	}
	// 放行两任务闸门：争得槽位者先执行收尾，另一任务随后获得释放的槽位进入
	strat.releaseGate(3)
	strat.releaseGate(4)
	entered := make(map[int64]bool, 2)
	for len(entered) < 2 {
		select {
		case got := <-strat.enteredIDs:
			entered[got] = true
		case <-time.After(3 * time.Second):
			t.Fatalf("恢复任务未全部进入执行, 已进入 %v", entered)
		}
	}
	waitIdle(t, mgr, 3*time.Second)
	waitQueueClean(t, mgr, 3*time.Second)
}

// TestRemoveFromQueueBatchRoundGuard 批量摘队锁内核对：排队标识与本轮摘队记录不一致的目标
// （已重新排队换轮）登记与在途唤醒均保留不触及；无登记目标按空操作计量；token 匹配目标
// 真实移除并核销在途唤醒
func TestRemoveFromQueueBatchRoundGuard(t *testing.T) {
	mgr := NewManager(2, nil, NewNoopEventPusher(), &TaskDeps{Pusher: NewNoopEventPusher()}, nil, nil, nil)
	defer func() { close(mgr.closeCh); <-mgr.flushDone }()
	t1 := newRegistryTask(mgr, 1, 11, TaskStateWaiting)
	t2 := newRegistryTask(mgr, 2, 12, TaskStateWaiting)
	t3 := newRegistryTask(mgr, 3, 13, TaskStateWaiting)
	registerQueued(mgr, t1)
	registerQueued(mgr, t2)
	registerQueued(mgr, t3)
	mgr.mu.Lock()
	mgr.pendingWake[2] = 12
	mgr.mu.Unlock()

	// 换轮目标（凭据 token=99 ≠ 当前 12）：登记与在途唤醒保留
	report := mgr.removeFromQueueBatch([]*ManagedTask{t2}, []uint64{99})
	if report.removedCount != 0 || report.scanLen != 3 || len(report.noopTargets) != 0 {
		t.Fatalf("换轮目标不应被移除, removed=%d scanLen=%d noop=%d", report.removedCount, report.scanLen, len(report.noopTargets))
	}
	if got := queueSnapshot(mgr); len(got) != 3 {
		t.Fatalf("换轮目标登记应保留, 队列 %v", got)
	}
	if token, ok := wakeRecordOf(mgr, 2); !ok || token != 12 {
		t.Fatal("换轮目标的新轮在途唤醒应保留")
	}

	// 正常摘除 t1/t3 + 无登记空操作目标 ghost：真实移除 2、空操作目标单列返回
	ghost := newRegistryTask(mgr, 9, 19, TaskStateWaiting)
	report = mgr.removeFromQueueBatch([]*ManagedTask{t1, t3, ghost}, []uint64{11, 13, 19})
	if report.removedCount != 2 || len(report.noopTargets) != 1 || report.noopTargets[0].taskId != 9 {
		t.Fatalf("真实移除数应为 2 且无登记目标单列, 实际 removed=%d noop=%v", report.removedCount, report.noopTargets)
	}
	if got := queueSnapshot(mgr); len(got) != 1 || got[0] != 2 {
		t.Fatalf("摘除后队列应为 [2], 实际 %v", got)
	}
	if token, ok := wakeRecordOf(mgr, 2); !ok || token != 12 {
		t.Fatal("未摘除目标的在途唤醒应保留")
	}

	// token 匹配摘除 t2：登记与在途唤醒一并核销
	report = mgr.removeFromQueueBatch([]*ManagedTask{t2}, []uint64{12})
	if report.removedCount != 1 {
		t.Fatalf("token 匹配目标应真实移除, 实际 %d", report.removedCount)
	}
	if got := queueSnapshot(mgr); len(got) != 0 {
		t.Fatalf("队列应清空, 实际 %v", got)
	}
	if _, ok := queuedSetOf(mgr, 2); ok {
		t.Fatal("成员登记应已摘除")
	}
	if _, ok := wakeRecordOf(mgr, 2); ok {
		t.Fatal("在途唤醒应已核销")
	}
}

// TestRestoreQueueEligibilityRoundGuardNoDup 拒投恢复凭据核对：同一对象与同一排队轮次
// （token 一致）才恢复登记；已登记（含换轮新登记）不重复登记；token=0 或状态已推进不恢复
func TestRestoreQueueEligibilityRoundGuardNoDup(t *testing.T) {
	mgr := NewManager(2, nil, NewNoopEventPusher(), &TaskDeps{Pusher: NewNoopEventPusher()}, nil, nil, nil)
	defer func() { close(mgr.closeCh); <-mgr.flushDone }()
	mt := newRegistryTask(mgr, 1, 7, TaskStateWaiting)
	mgr.mu.Lock()
	mgr.taskMap[1] = mt
	mgr.mu.Unlock()
	registerQueued(mgr, mt)

	// 已登记：不重复登记
	if mgr.restoreQueueEligibility(mt, 7) {
		t.Fatal("已登记任务不应重复恢复登记")
	}
	if got := queueSnapshot(mgr); len(got) != 1 {
		t.Fatalf("队列不应出现重复条目, 实际 %v", got)
	}

	// 摘除后按同一凭据恢复：恢复登记并保持原排队标识
	if report := mgr.removeFromQueueBatch([]*ManagedTask{mt}, []uint64{7}); report.removedCount != 1 {
		t.Fatal("token 匹配目标应真实移除")
	}
	if !mgr.restoreQueueEligibility(mt, 7) {
		t.Fatal("同一对象同一排队轮次应恢复等待资格")
	}
	if got := queueSnapshot(mgr); len(got) != 1 || got[0] != 1 {
		t.Fatalf("恢复后队列应为 [1], 实际 %v", got)
	}
	if cur, ok := queuedSetOf(mgr, 1); !ok || cur != mt {
		t.Fatal("恢复后成员登记应指回本对象")
	}

	// 换轮后按旧凭据恢复：拒绝（排队轮次已推进，旧凭据不恢复；新轮登记保持唯一）
	if report := mgr.removeFromQueueBatch([]*ManagedTask{mt}, []uint64{7}); report.removedCount != 1 {
		t.Fatal("token 匹配目标应真实移除")
	}
	mt.queueToken.Store(8)
	registerQueued(mgr, mt) // 模拟新一轮自行排队（token=8）
	if mgr.restoreQueueEligibility(mt, 7) {
		t.Fatal("排队轮次已换轮时旧凭据不应恢复登记")
	}
	if got := queueSnapshot(mgr); len(got) != 1 {
		t.Fatalf("换轮新登记应保持唯一, 实际 %v", got)
	}

	// token=0（无凭据）不恢复
	if report := mgr.removeFromQueueBatch([]*ManagedTask{mt}, []uint64{8}); report.removedCount != 1 {
		t.Fatal("token 匹配目标应真实移除")
	}
	if mgr.restoreQueueEligibility(mt, 0) {
		t.Fatal("零凭据不应恢复登记")
	}

	// 状态已推进（actor 已离开等待）不恢复
	mt.state.Store(int32(TaskStateProcessing))
	if mgr.restoreQueueEligibility(mt, 8) {
		t.Fatal("状态非 Waiting 不应恢复登记")
	}
}

// TestConfirmRegistrationDetachRestoreRound 确认登记协调：核对登记身份摘除并锁定登记代次；
// 同一代次且未被消费/未换轮时原子恢复；换轮（新一轮确认代次）与状态推进均不恢复——
// 迟到命令不开启新一轮
func TestConfirmRegistrationDetachRestoreRound(t *testing.T) {
	mgr := NewManager(2, nil, NewNoopEventPusher(), &TaskDeps{Pusher: NewNoopEventPusher()}, nil, nil, nil)
	defer func() { close(mgr.closeCh); <-mgr.flushDone }()
	mt := newRegistryTask(mgr, 5, 0, TaskStateWaitingForInput)
	mt.confirmRequestID = "confirm-3"
	mt.confirmGen.Store(3)

	// 未登记：detach 空操作
	if _, _, ok := mgr.detachWaitingForInput(mt); ok {
		t.Fatal("未登记任务的摘除应为空操作")
	}
	// 登记身份核对：同 taskId 登记的不是本对象 → 不触及
	other := newRegistryTask(mgr, 5, 0, TaskStateWaitingForInput)
	mgr.waitingForInputMu.Lock()
	mgr.waitingForInputMap[5] = other
	mgr.waitingForInputMu.Unlock()
	if _, _, ok := mgr.detachWaitingForInput(mt); ok {
		t.Fatal("登记身份不一致时不应摘除他人登记")
	}
	mgr.waitingForInputMu.Lock()
	mgr.waitingForInputMap[5] = mt
	mgr.waitingForInputMu.Unlock()

	// 摘除并锁定登记身份（确认请求标识+代次）
	id, gen, ok := mgr.detachWaitingForInput(mt)
	if !ok || id != "confirm-3" || gen != 3 {
		t.Fatalf("摘除应返回登记身份, ok=%v id=%q gen=%d", ok, id, gen)
	}
	mgr.waitingForInputMu.Lock()
	_, exists := mgr.waitingForInputMap[5]
	mgr.waitingForInputMu.Unlock()
	if exists {
		t.Fatal("登记应已摘除")
	}

	// 同一代次原子恢复（答复未被消费）
	mgr.restoreWaitingForInput(mt, id, gen)
	mgr.waitingForInputMu.Lock()
	cur, restored := mgr.waitingForInputMap[5]
	mgr.waitingForInputMu.Unlock()
	if !restored || cur != mt {
		t.Fatal("同一登记代次应原子恢复答复资格")
	}

	// 换轮（新一轮确认代次已递增、登记已摘除）：旧凭据不恢复
	if _, _, ok := mgr.detachWaitingForInput(mt); !ok {
		t.Fatal("二次摘除应成功")
	}
	mt.confirmGen.Store(4)
	mgr.restoreWaitingForInput(mt, id, gen)
	mgr.waitingForInputMu.Lock()
	_, exists = mgr.waitingForInputMap[5]
	mgr.waitingForInputMu.Unlock()
	if exists {
		t.Fatal("已换轮（新一轮确认）的登记不得恢复")
	}

	// 状态推进：不恢复
	mt.state.Store(int32(TaskStatePaused))
	mgr.restoreWaitingForInput(mt, id, 4)
	mgr.waitingForInputMu.Lock()
	_, exists = mgr.waitingForInputMap[5]
	mgr.waitingForInputMu.Unlock()
	if exists {
		t.Fatal("状态已推进的登记不得恢复")
	}
}

// TestConfirmCoordinationWithBatchPause 确认等待与批量暂停的协调时序：控制先接受则迟到
// 答复不得触发替换（登记已撤销，答复被拒）；用户答复先取得资格则正常提交一次，暂停依
// actor 顺序随后收口
func TestConfirmCoordinationWithBatchPause(t *testing.T) {
	t.Run("控制先接受_迟到答复被拒", func(t *testing.T) {
		repo := newFakeBuiltinRepo(newBuiltinTask(1, "demo"))
		strategy := newConfirmStrategy([]ConflictInfo{{WorkID: 100}})
		mgr := NewManager(2, repo, NewNoopEventPusher(), &TaskDeps{Pusher: NewNoopEventPusher(), WorkLockChecker: shareLock.NewShareLockRegistry()},
			map[string]ExecutionStrategy{"demo": strategy}, nil, nil)
		defer func() { close(mgr.closeCh); <-mgr.flushDone }()
		if err := mgr.StartTaskTrees(context.Background(), []int64{1}); err != nil {
			t.Fatalf("启动失败: %v", err)
		}
		waitState(t, mgr, 1, TaskStateWaitingForInput, 3*time.Second)
		if err := mgr.PauseTaskTrees(context.Background(), []int64{1}); err != nil {
			t.Fatalf("批量暂停确认等待任务应成功: %v", err)
		}
		// 控制先接受：确认登记已撤销，迟到的答复不得触发替换
		if err := mgr.ConfirmReplace(1, "replace"); !errors.Is(err, ErrTaskTreeNotFound) {
			t.Fatalf("控制接受后迟到答复应被拒, 实际 %v", err)
		}
		waitState(t, mgr, 1, TaskStatePaused, 3*time.Second)
		if _, ok := waitingForInputEntry(mgr, 1); ok {
			t.Fatal("暂停接受后确认登记应保持摘除")
		}
	})
	t.Run("答复先取得资格_恰一次提交", func(t *testing.T) {
		repo := newFakeBuiltinRepo(newBuiltinTask(1, "demo"))
		strategy := newConfirmStrategy([]ConflictInfo{{WorkID: 100}})
		mgr := NewManager(2, repo, NewNoopEventPusher(), &TaskDeps{Pusher: NewNoopEventPusher(), WorkLockChecker: shareLock.NewShareLockRegistry()},
			map[string]ExecutionStrategy{"demo": strategy}, nil, nil)
		defer func() { close(mgr.closeCh); <-mgr.flushDone }()
		if err := mgr.StartTaskTrees(context.Background(), []int64{1}); err != nil {
			t.Fatalf("启动失败: %v", err)
		}
		waitState(t, mgr, 1, TaskStateWaitingForInput, 3*time.Second)
		// 用户答复先取得资格：正常提交一次（策略收到决策后收口终态，Processing 窗口过窄
		// 不作轮询断言，以策略结果与终态落盘为准）
		if err := mgr.ConfirmReplace(1, "replace"); err != nil {
			t.Fatalf("先到的答复应正常提交: %v", err)
		}
		waitIdle(t, mgr, 3*time.Second)
		if d, c := strategy.outcome(); d != ReplaceDecisionReplace || c {
			t.Fatalf("先到的答复应恰好提交一次, 实际 decision=%v canceled=%v", d, c)
		}
		if u, ok := repo.statusOf(1); !ok || u.Status != task.TaskStatusFinished {
			t.Fatalf("答复后的任务应正常完成落盘: %+v ok=%v", u, ok)
		}
	})
}

// TestStopTreeRejectedKeepsQueuedTargetAlive 故障注入：整树停止部分拒投（疑点2——修复前
// cleanupStoppedTree 无条件按整树收口，把命令未接受的存活目标从 taskMap/parentMap 移出，
// 目标变成登记之外的幽灵任务：仍在队列、唤醒后照常抢槽执行）。修复后拒投目标等待资格
// 恢复、整树不收口（登记完好、目标继续存活并可被再次停止收口），接口如实返回部分失败
// 错误——停止成功语义与暂停一致：有拒投不得报整批成功
func TestStopTreeRejectedKeepsQueuedTargetAlive(t *testing.T) {
	parent := newBuiltinTask(10, "queueProbe")
	parent.HasChild = sql.NullBool{Bool: true, Valid: true}
	leaf1 := newBuiltinTask(1, "queueProbe")
	leaf1.Pid = sql.NullInt64{Int64: 10, Valid: true}
	leaf2 := newBuiltinTask(2, "queueProbe")
	leaf2.Pid = sql.NullInt64{Int64: 10, Valid: true}
	repo := newFakeBuiltinRepo(parent, leaf1, leaf2)
	strat := newQueueProbeStrategy()
	strat.regGate(1)
	strat.regGate(2)
	strat.regPark(2)
	mgr := NewManager(1, repo, NewNoopEventPusher(), &TaskDeps{Pusher: NewNoopEventPusher()},
		map[string]ExecutionStrategy{"queueProbe": strat}, nil, nil)
	defer func() { close(mgr.closeCh); <-mgr.flushDone }()

	// 整树启动：并发 1——先派发的叶子占槽执行（闸门驻留），后派发的排队等待（两个叶子的
	// 派发竞速顺序不定，按实际进入执行者自适应区分执行者与排队者）
	if err := mgr.StartTaskTrees(context.Background(), []int64{10}); err != nil {
		t.Fatalf("整树启动失败: %v", err)
	}
	var runnerID int64
	select {
	case runnerID = <-strat.enteredIDs:
	case <-time.After(3 * time.Second):
		t.Fatal("未有叶子进入执行")
	}
	var queuedID int64
	if runnerID == 1 {
		queuedID = 2
	} else {
		queuedID = 1
	}
	waitState(t, mgr, queuedID, TaskStateWaiting, 3*time.Second)
	mt1 := managedTaskOf(mgr, 1)
	mt2 := managedTaskOf(mgr, 2)
	if mt1 == nil || mt2 == nil {
		t.Fatal("两个叶子应已载入内存")
	}
	// 执行者的应答等待上界注入缩短（整树停止对其应答超时构成部分失败之一）
	runner := mt2
	if runnerID == 1 {
		runner = mt1
	}
	runner.ackWaitTimeout = 250 * time.Millisecond
	queued := mt2
	if queuedID == 1 {
		queued = mt1
	}

	// 排队叶子驻留暂停收尾停留点（不消费命令），填满命令通道构造拒投
	pauseAck := parkQueuedTaskForPause(t, strat, queued)
	fillCmdChWithStaleWakes(t, queued)

	// 整树停止：执行者应答超时、排队者拒投——接口返回部分失败错误，整树不收口
	err := mgr.StopTaskTrees(context.Background(), []int64{10})
	if !errors.Is(err, ErrCmdQueueFull) || !errors.Is(err, ErrTaskAckTimeout) {
		t.Fatalf("整树停止部分拒投应返回可识别部分失败错误, 实际 %v", err)
	}
	mgr.mu.RLock()
	_, parentKept := mgr.parentMap[10]
	_, queuedKept := mgr.taskMap[queuedID]
	mgr.mu.RUnlock()
	if !parentKept {
		t.Fatal("存在拒投目标时父树不应被整树收口（parentMap 应保留）")
	}
	if !queuedKept {
		t.Fatal("拒投目标应保留内存登记（taskMap 不移除——移除即幽灵任务）")
	}

	// 放行停留点：排队叶子暂停收尾达 Paused（对象存活、登记完好，未成幽灵）
	strat.releasePark(queuedID)
	select {
	case ackErr := <-pauseAck:
		if ackErr != nil {
			t.Fatalf("排队叶子的暂停收尾应答应成功: %v", ackErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("排队叶子暂停收尾未返回")
	}
	waitTaskStatePtr(t, queued, TaskStatePaused, "排队叶子应暂停收尾")
	// 收场执行者：释放闸门后经停止收口 Failed
	strat.releaseGate(runnerID)

	// 再次整树停止：命令通道已被 actor 消费腾空，排队叶子（Paused）停止命令被接受并应答——
	// 全部目标收口后整树清理完成。停止的中断通知经停留点会合（注册停留点后进入即放行）
	deadline := time.Now().Add(3 * time.Second)
	for len(queued.cmdCh) > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("填充命令未被 actor 消费腾空, 仍 %d 条", len(queued.cmdCh))
		}
		time.Sleep(5 * time.Millisecond)
	}
	strat.regPark(queuedID)
	stopDone := make(chan error, 1)
	go func() { stopDone <- mgr.StopTaskTrees(context.Background(), []int64{10}) }()
	select {
	case id := <-strat.parkedIDs:
		if id != queuedID {
			t.Fatalf("停留点应属于排队叶子 %d, 实际 %d", queuedID, id)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("排队叶子停止通知未进入停留点")
	}
	strat.releasePark(queuedID)
	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatalf("再次整树停止应全部收口成功: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("再次整树停止未返回")
	}
	waitTaskStatePtr(t, queued, TaskStateFailed, "排队叶子应被停止收口为 Failed")
	mgr.mu.RLock()
	_, parentLeft := mgr.parentMap[10]
	mgr.mu.RUnlock()
	if parentLeft {
		t.Fatal("全部目标收口后父树应完成清理（parentMap 摘除）")
	}
}

// coldLoadRepo 冷加载判定测试仓储：按行表返回（ListTaskTreeCore 忽略请求 id，行表即全量）
type coldLoadRepo struct {
	tasks []*domain.Task
}

func (r *coldLoadRepo) ListTaskTreeCore(ctx context.Context, taskIds []int64, includeStatus ...task.TaskStatusEnum) ([]*domain.Task, error) {
	return r.tasks, nil
}

func (r *coldLoadRepo) SetTaskTreeStatus(ctx context.Context, taskIds []int64, status task.TaskStatusEnum, includeStatus ...task.TaskStatusEnum) (int64, error) {
	return 0, nil
}

func (r *coldLoadRepo) BatchSetStatus(ctx context.Context, statuses map[int64]task.StatusUpdate) error {
	return nil
}

func (r *coldLoadRepo) ListBySiteAndSiteWorkID(ctx context.Context, siteId int64, siteWorkId string) ([]*domain.Task, error) {
	return nil, nil
}

// newColdLoadRow 构造指定状态的任务行
func newColdLoadRow(id int64, status TaskState) *domain.Task {
	t := newBuiltinTask(id, "queueProbe")
	t.Status = int(status)
	return t
}

// TestResolveColdPauseTargetsClassifications 冷加载判定分类：已持久化 Paused（幂等成功，
// 禁止重建 actor——判定后内存无对象）、未派发 Created（显式不可暂停）、全部终态（既有
// 不可处理错误）、不存在（显式错误）、混合树部分 Paused（幂等成功，终态兄弟合法跳过）
func TestResolveColdPauseTargetsClassifications(t *testing.T) {
	parent := newBuiltinTask(20, "queueProbe")
	parent.HasChild = sql.NullBool{Bool: true, Valid: true}
	mixedPaused := newColdLoadRow(21, TaskStatePaused)
	mixedPaused.Pid = sql.NullInt64{Int64: 20, Valid: true}
	mixedDone := newColdLoadRow(22, TaskStateFinished)
	mixedDone.Pid = sql.NullInt64{Int64: 20, Valid: true}
	allCreatedParent := newBuiltinTask(30, "queueProbe")
	allCreatedParent.HasChild = sql.NullBool{Bool: true, Valid: true}
	createdChild := newBuiltinTask(31, "queueProbe")
	createdChild.Pid = sql.NullInt64{Int64: 30, Valid: true}
	repo := &coldLoadRepo{tasks: []*domain.Task{
		newColdLoadRow(1, TaskStatePaused),   // 已持久化 Paused
		newColdLoadRow(2, TaskStateCreated),  // 未派发
		newColdLoadRow(3, TaskStateFinished), // 终态
		parent, mixedPaused, mixedDone,       // 混合树（Paused+终态）
		allCreatedParent, createdChild, // 全 Created 父树
	}}
	mgr := NewManager(2, repo, NewNoopEventPusher(), &TaskDeps{Pusher: NewNoopEventPusher()}, nil, nil, nil)
	defer func() { close(mgr.closeCh); <-mgr.flushDone }()

	settled, retry, failures, err := mgr.resolveColdPauseTargets(context.Background(), []int64{1, 2, 3, 4, 20, 30})
	if err != nil {
		t.Fatalf("冷加载判定不应报查询错误: %v", err)
	}
	if len(retry) != 0 {
		t.Fatalf("无内存对象时不应有转活动路径目标, 实际 %v", retry)
	}
	if _, ok := settled[1]; !ok {
		t.Fatal("已持久化 Paused 应幂等成功")
	}
	if _, ok := settled[20]; !ok {
		t.Fatal("混合树含 Paused 子应幂等成功（终态兄弟合法跳过）")
	}
	if len(settled) != 2 {
		t.Fatalf("幂等成功集合应恰为 2 项, 实际 %v", settled)
	}
	if failures[2] != ErrPauseNotPausable {
		t.Fatalf("未派发 Created 应显式不可暂停, 实际 %v", failures[2])
	}
	if failures[3] != ErrTaskNotProcessing {
		t.Fatalf("终态行应按既有不可处理错误, 实际 %v", failures[3])
	}
	if failures[4] != ErrPauseTargetNotFound {
		t.Fatalf("不存在应显式报错, 实际 %v", failures[4])
	}
	if failures[30] != ErrPauseNotPausable {
		t.Fatalf("全 Created 父树应显式不可暂停, 实际 %v", failures[30])
	}
	if len(failures) != 4 {
		t.Fatalf("失败集合应恰为 4 项, 实际 %v", failures)
	}
	// 禁止重建 actor：判定路径零对象创建
	mgr.mu.RLock()
	empty := len(mgr.taskMap) == 0 && len(mgr.parentMap) == 0
	mgr.mu.RUnlock()
	if !empty {
		t.Fatal("冷加载判定不得构建内存对象（幂等成功不重建 actor）")
	}
}

// TestResolveColdPauseTargetsReroutesPublishedObjects 冷加载线性化：批查期间对象已发布
// 到内存（开始/恢复/重试的树装载）即转活动对象路径重取状态——Waiting 实际瞬态不得凭
// DB 最近稳定 Paused 判为已暂停
func TestResolveColdPauseTargetsReroutesPublishedObjects(t *testing.T) {
	repo := &coldLoadRepo{tasks: []*domain.Task{newColdLoadRow(1, TaskStatePaused)}}
	mgr := NewManager(2, repo, NewNoopEventPusher(), &TaskDeps{Pusher: NewNoopEventPusher()}, nil, nil, nil)
	defer func() { close(mgr.closeCh); <-mgr.flushDone }()

	// 发布前：按 DB 行判定幂等成功
	settled, retry, _, err := mgr.resolveColdPauseTargets(context.Background(), []int64{1})
	if err != nil || len(settled) != 1 || len(retry) != 0 {
		t.Fatalf("发布前应按 DB Paused 判定成功: settled=%v retry=%v err=%v", settled, retry, err)
	}

	// 批查后对象发布（等待队列实际瞬态，actor 已派发）——锁内复核转活动路径
	mt := newTestManagedTask()
	mt.taskId = 1
	mt.manager = mgr
	mt.setState(TaskStateWaiting)
	mt.actorStarted.Store(true)
	mgr.mu.Lock()
	mgr.taskMap[1] = mt
	mgr.mu.Unlock()
	settled, retry, _, err = mgr.resolveColdPauseTargets(context.Background(), []int64{1})
	if err != nil {
		t.Fatalf("复核判定不应报错: %v", err)
	}
	if len(settled) != 0 || len(retry) != 1 || retry[0] != 1 {
		t.Fatalf("已发布对象应转活动路径（不得沿用 DB Paused 判已暂停）: settled=%v retry=%v", settled, retry)
	}
}

// TestPauseSupersededByTerminalWrite 停止/删除协调：暂停稳定态写入在途（未提交）时任务
// 被停止——终态即时写覆盖通道行，在途暂停等待者被取代（旧暂停失效），终态落库为权威状态；
// 迟到确认不得覆盖新状态
func TestPauseSupersededByTerminalWrite(t *testing.T) {
	db, repo, _ := newBatchStatusTestDB(t)
	mgr := NewManager(2, repo, NewNoopEventPusher(), &TaskDeps{Pusher: NewNoopEventPusher()}, nil, nil, nil)
	defer func() { close(mgr.closeCh); <-mgr.flushDone }()

	const id = int64(90_000_001)
	seedTaskRows(t, repo, id, 1)
	mgr.addToPending(id, task.TaskStatusEnum(TaskStatePaused), "")
	waiter, ok := mgr.registerPersistWait(id, false)
	if !ok || waiter == nil {
		t.Fatalf("通道行在位应登记等待, ok=%v waiter=%v", ok, waiter)
	}

	// 停止（setFailed 终态即时写）：通道 Paused 行被移除并即时落库 Failed
	mgr.addToPending(id, task.TaskStatusFailed, "任务被用户停止")

	select {
	case o := <-waiter.ch:
		if !o.superseded {
			t.Fatalf("在途暂停等待者应被终态取代, 实际 %+v", o)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("在途暂停等待者未收到取代结果")
	}
	mgr.pendingMu.Lock()
	_, hasRow := mgr.pendingStatusUpdates[id]
	gen := mgr.committedGen[id]
	mgr.pendingMu.Unlock()
	if hasRow {
		t.Fatal("终态覆盖后通道不应残留 Paused 行（过时快照不落库）")
	}
	if gen == 0 {
		t.Fatal("终态提交应推进提交版本")
	}
	got := readTaskStatuses(t, db, id, 1)
	if g := got[id]; g.Status != task.TaskStatusFailed {
		t.Fatalf("终态应即时落库 Failed, 实际 %+v", g)
	}
}
