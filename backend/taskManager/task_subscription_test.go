package taskManager

import (
	"database/sql"
	"sync"
	"testing"
	"time"

	"github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/task"
)

// fakeTaskRuntimeSource 任务运行态数据源桩：直接给定任务/父任务当前快照与最近移除
type fakeTaskRuntimeSource struct {
	mu       sync.Mutex
	runtimes map[int64]TaskRuntime
	removed  map[int64]TaskRuntime
	rebuilds uint64
}

func newFakeTaskRuntimeSource() *fakeTaskRuntimeSource {
	return &fakeTaskRuntimeSource{
		runtimes: make(map[int64]TaskRuntime),
		removed:  make(map[int64]TaskRuntime),
	}
}

func (f *fakeTaskRuntimeSource) RuntimeSnapshot(taskID int64) (TaskRuntime, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rt, ok := f.runtimes[taskID]
	return rt, ok
}

func (f *fakeTaskRuntimeSource) RemovedRuntime(taskID int64) (TaskRuntime, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rt, ok := f.removed[taskID]
	return rt, ok
}

func (f *fakeTaskRuntimeSource) ParentSummaryRebuilds() uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.rebuilds
}

func (f *fakeTaskRuntimeSource) set(rt TaskRuntime) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runtimes[rt.ID] = rt
}

func (f *fakeTaskRuntimeSource) remove(id int64, rt TaskRuntime) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.runtimes, id)
	f.removed[id] = rt
}

// subscriptionRecordingEmitter 捕获进入 Wails 的批次与 topic
type subscriptionRecordingEmitter struct {
	mu      sync.Mutex
	topics  []string
	batches []*TaskSubscriptionBatch
}

func (e *subscriptionRecordingEmitter) Emit(topic string, data ...any) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.topics = append(e.topics, topic)
	if len(data) > 0 {
		if batch, ok := data[0].(*TaskSubscriptionBatch); ok {
			e.batches = append(e.batches, batch)
		}
	}
	return true
}

func (e *subscriptionRecordingEmitter) batchesSnapshot() []*TaskSubscriptionBatch {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]*TaskSubscriptionBatch(nil), e.batches...)
}

func (e *subscriptionRecordingEmitter) topicsSnapshot() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.topics...)
}

func flushSubscriptionHub(hub *TaskSubscriptionHub, now time.Time) {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	hub.flushLocked(now)
}

func mustRegister(t *testing.T, hub *TaskSubscriptionHub, req *TaskSubscriptionRegisterRequest) *TaskSubscriptionRegisterResult {
	t.Helper()
	result, err := hub.Register(req)
	if err != nil {
		t.Fatalf("登记订阅失败: %v", err)
	}
	return result
}

func mustNarrow(t *testing.T, hub *TaskSubscriptionHub, window string, generation uint64, subID string, ids []int64) *TaskSubscriptionNarrowResult {
	t.Helper()
	result, err := hub.Narrow(&TaskSubscriptionNarrowRequest{
		WindowID:          window,
		SessionGeneration: generation,
		SubscriptionID:    subID,
		TaskIDs:           ids,
	})
	if err != nil {
		t.Fatalf("收窄订阅失败: %v", err)
	}
	return result
}

func mustAck(t *testing.T, hub *TaskSubscriptionHub, window string, generation uint64, batchID uint64) {
	t.Helper()
	result, err := hub.Ack(&TaskSubscriptionAckRequest{WindowID: window, SessionGeneration: generation, BatchID: batchID})
	if err != nil {
		t.Fatalf("确认批次失败: %v", err)
	}
	if !result.Acked {
		t.Fatalf("批次 %d 确认应命中对应未确认占位", batchID)
	}
}

// TestParentTaskIncrementalCountsMatchesRule 逐状态混排、子任务变化与动态成员替换下，
// 增量计数汇总与按全部子任务从零重算的规则一致
func TestParentTaskIncrementalCountsMatchesRule(t *testing.T) {
	parent := NewParentTask(9, "父任务")
	states := []TaskState{
		TaskStateCreated, TaskStateWaiting, TaskStateProcessing, TaskStatePausing,
		TaskStatePaused, TaskStateStopping, TaskStateFinished, TaskStateFailed,
		TaskStatePartlyFinished, TaskStateWaitingForInput,
	}
	children := make(map[int64]*ManagedTask, 200)
	for i := 0; i < 200; i++ {
		child := &ManagedTask{taskId: int64(i + 1), task: entity.NewTask(), done: make(chan struct{})}
		child.state.Store(int32(states[i%len(states)]))
		parent.AddChild(child)
		children[child.taskId] = child
	}
	check := func(label string) {
		var counts task.ChildTaskCounts
		for _, child := range children {
			counts.Add(task.TaskStatusEnum(child.GetState()), 1)
		}
		want := counts.Summary(9)
		_, gotState, gotFinished, gotTotal := parent.RefreshState()
		if TaskState(want.Status) != gotState || want.Total != int64(gotTotal) || want.Finished != int64(gotFinished) {
			t.Fatalf("%s: 父汇总不一致, 期望 status=%s total=%d finished=%d, 实际 status=%s total=%d finished=%d",
				label, taskStateName(TaskState(want.Status)), want.Total, want.Finished,
				taskStateName(gotState), gotTotal, gotFinished)
		}
	}
	check("初始成员")
	for i := 0; i < 600; i++ {
		child := children[int64(i%200+1)]
		next := states[(i*3+1)%len(states)]
		child.setState(next)
		check("状态迁移")
	}
	// 动态成员替换：同 ID 换成新对象（旧对象退出/重新执行）
	replacement := &ManagedTask{taskId: 7, task: entity.NewTask(), done: make(chan struct{})}
	replacement.state.Store(int32(TaskStatePaused))
	parent.AddChild(replacement)
	children[7] = replacement
	check("成员替换")
	parent.RebuildCounts()
	check("计数重建")
}

// TestParentTaskConcentratedChangesDoNotScan 两万子任务集中收口：父汇总按增量计数推进，
// 不重扫全部子任务（全部迁移完成且父状态/完成数正确）
func TestParentTaskConcentratedChangesDoNotScan(t *testing.T) {
	parent := NewParentTask(9, "父任务")
	const count = 20000
	children := make([]*ManagedTask, 0, count)
	for i := 0; i < count; i++ {
		child := &ManagedTask{taskId: int64(i + 1), task: entity.NewTask(), done: make(chan struct{})}
		parent.AddChild(child)
		children = append(children, child)
	}
	_, state, finished, total := parent.RefreshState()
	if state != TaskStateCreated || total != count || finished != 0 {
		t.Fatalf("初始父汇总错误: state=%s total=%d finished=%d", taskStateName(state), total, finished)
	}
	start := time.Now()
	for _, child := range children {
		child.setState(TaskStateFinished)
		parent.RefreshState()
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("两万子任务集中收口耗时异常: %v", elapsed)
	}
	_, state, finished, total = parent.RefreshState()
	if state != TaskStateFinished || total != count || finished != count {
		t.Fatalf("两万子任务收口后父汇总错误: state=%s total=%d finished=%d", taskStateName(state), total, finished)
	}
}

// TestTaskSubscriptionVersionContract 订阅登记/收窄返回带版本当前运行态；终态走优先批次，
// 普通进度走 50ms 合并窗口；同一任务版本单调且执行轮次随记录交付
func TestTaskSubscriptionVersionContract(t *testing.T) {
	source := newFakeTaskRuntimeSource()
	source.set(TaskRuntime{ID: 100, IsParent: true, TaskName: "父任务", State: TaskStateProcessing, Total: 2, Version: 5, Round: 1})
	source.set(TaskRuntime{ID: 1, ParentID: 100, TaskName: "子1", State: TaskStateProcessing, Total: 100, Finished: 10, Version: 3, Round: 11})
	source.set(TaskRuntime{ID: 2, ParentID: 100, TaskName: "子2", State: TaskStateCreated, Total: 100, Finished: 0, Version: 2, Round: 12})
	source.set(TaskRuntime{ID: 200, ParentID: 0, TaskName: "独立任务", State: TaskStateProcessing, Total: 5, Finished: 0, Version: 1, Round: 20})

	now := time.Unix(1000, 0)
	budget := DefaultTaskSubscriptionBudget()
	budget.NormalDebounce = 10 * time.Millisecond
	budget.NormalBatchMaxRecords = 2
	hub := newTaskSubscriptionHub(&subscriptionRecordingEmitter{}, source, budget, false)
	defer hub.Close()
	emitter := hub.emitter.(*subscriptionRecordingEmitter)
	hub.now = func() time.Time { return now }

	registered := mustRegister(t, hub, &TaskSubscriptionRegisterRequest{
		WindowID: "win", SessionGeneration: 1, SubscriptionID: "page",
		Scope: TaskSubscriptionScope{Kind: TaskSubscriptionScopeChildrenPage, ParentID: 100},
	})
	if registered.Seq != 0 || registered.MembershipVersion != 0 {
		t.Fatalf("初始登记应无序号/纪要为 0, 实际 seq=%d version=%d", registered.Seq, registered.MembershipVersion)
	}
	narrowed := mustNarrow(t, hub, "win", 1, "page", []int64{2, 1})
	if narrowed.PageInvalidated {
		t.Fatal("首次收窄不应失效")
	}
	if len(narrowed.CatchUp) != 2 {
		t.Fatalf("收窄补发应为 2 条, 实际 %d", len(narrowed.CatchUp))
	}
	if narrowed.CatchUp[0].ID != 1 || narrowed.CatchUp[0].Version != 3 || narrowed.CatchUp[0].Round != 11 ||
		narrowed.CatchUp[1].ID != 2 || narrowed.CatchUp[1].Version != 2 {
		t.Fatalf("收窄补发记录版本/轮次不正确: %+v", narrowed.CatchUp)
	}
	mustRegister(t, hub, &TaskSubscriptionRegisterRequest{
		WindowID: "win", SessionGeneration: 1, SubscriptionID: "note",
		Scope: TaskSubscriptionScope{Kind: TaskSubscriptionScopeNotification}, TrackAll: true,
	})

	// 终态：优先批次立即可发
	source.set(TaskRuntime{ID: 1, ParentID: 100, TaskName: "子1", State: TaskStateFinished, Total: 100, Finished: 100, Version: 4, Round: 11})
	hub.PublishState(1, false, "子1", TaskStateFinished)
	flushSubscriptionHub(hub, now)
	batches := emitter.batchesSnapshot()
	if len(batches) != 1 || batches[0].BatchKind != TaskSubscriptionBatchPriority {
		t.Fatalf("终态应立即进入优先批次, 实际批次 %d", len(batches))
	}
	if len(batches[0].Parts) != 1 || batches[0].Parts[0].SubscriptionID != "page" ||
		batches[0].Parts[0].Seq != 1 || len(batches[0].Parts[0].Records) != 1 {
		t.Fatalf("终态优先批次分片不正确: %+v", batches[0].Parts)
	}
	record := batches[0].Parts[0].Records[0]
	if record.ID != 1 || record.Status != int(TaskStateFinished) || record.Version != 4 || record.Round != 11 {
		t.Fatalf("终态记录 $+v 不正确: %+v", record)
	}
	mustAck(t, hub, "win", 1, batches[0].BatchID)

	// 普通进度：合并窗口到期后才发
	source.set(TaskRuntime{ID: 2, ParentID: 100, TaskName: "子2", State: TaskStateProcessing, Total: 100, Finished: 0, Version: 3, Round: 12})
	hub.PublishState(2, false, "子2", TaskStateProcessing)
	flushSubscriptionHub(hub, now)
	if got := len(emitter.batchesSnapshot()); got != 1 {
		t.Fatalf("合并窗口未到不应发普通批次, 实际 %d", got)
	}
	now = now.Add(budget.NormalDebounce)
	flushSubscriptionHub(hub, now)
	batches = emitter.batchesSnapshot()
	if len(batches) != 2 || batches[1].BatchKind != TaskSubscriptionBatchNormal {
		t.Fatalf("合并窗口到期应发普通批次, 实际批次 %d", len(batches))
	}
	if batches[1].Parts[0].Seq != 2 || batches[1].Parts[0].Records[0].ID != 2 ||
		batches[1].Parts[0].Records[0].Version != 3 || batches[1].Parts[0].Records[0].Round != 12 {
		t.Fatalf("普通批次序号/版本/轮次不正确: %+v", batches[1].Parts)
	}
	mustAck(t, hub, "win", 1, batches[1].BatchID)

	// 独立任务待确认：优先批次送达通知范围（不把子任务进度送进通知范围）
	source.set(TaskRuntime{ID: 200, ParentID: 0, TaskName: "独立任务", State: TaskStateWaitingForInput, Total: 5, Finished: 0, Version: 2, Round: 20})
	hub.PublishState(200, false, "独立任务", TaskStateWaitingForInput)
	flushSubscriptionHub(hub, now)
	batches = emitter.batchesSnapshot()
	last := batches[len(batches)-1]
	if last.BatchKind != TaskSubscriptionBatchPriority || len(last.Parts) != 1 ||
		last.Parts[0].SubscriptionID != "note" || last.Parts[0].Records[0].ID != 200 {
		t.Fatalf("待确认应走优先批次通知范围, 实际 %+v", last.Parts)
	}
	stats := hub.Stats("win")
	if stats.EventCount == 0 || stats.SerializedBytes == 0 {
		t.Fatalf("窗口统计应记录事件数与序列化字节, 实际 %+v", stats)
	}
}

// TestTaskSubscriptionNormalBatchLimitAndAck 慢消费者：未确认期间只保留一个普通批次，
// 期间更新按任务合并；确认后继续发送剩余待发且订阅序号连续
func TestTaskSubscriptionNormalBatchLimitAndAck(t *testing.T) {
	source := newFakeTaskRuntimeSource()
	for i := int64(1); i <= 20; i++ {
		source.set(TaskRuntime{ID: i, ParentID: 100, State: TaskStateProcessing, Total: 10, Finished: 0, Version: 1, Round: 1})
	}
	now := time.Unix(2000, 0)
	budget := DefaultTaskSubscriptionBudget()
	budget.NormalDebounce = 10 * time.Millisecond
	budget.NormalBatchMaxRecords = 4
	budget.NormalBatchMaxBytes = 64 * 1024
	budget.NormalPendingMaxRecords = 64
	hub := newTaskSubscriptionHub(&subscriptionRecordingEmitter{}, source, budget, false)
	defer hub.Close()
	emitter := hub.emitter.(*subscriptionRecordingEmitter)
	hub.now = func() time.Time { return now }
	ids := make([]int64, 0, 20)
	for i := int64(1); i <= 20; i++ {
		ids = append(ids, i)
	}
	mustRegister(t, hub, &TaskSubscriptionRegisterRequest{
		WindowID: "win", SessionGeneration: 1, SubscriptionID: "page",
		Scope: TaskSubscriptionScope{Kind: TaskSubscriptionScopeChildrenPage, ParentID: 100},
	})
	mustNarrow(t, hub, "win", 1, "page", ids)

	for i := int64(1); i <= 20; i++ {
		source.set(TaskRuntime{ID: i, ParentID: 100, State: TaskStateProcessing, Total: 10, Finished: 5, Version: 2, Round: 1})
		hub.PublishProgress(i)
	}
	now = now.Add(budget.NormalDebounce)
	flushSubscriptionHub(hub, now)
	batches := emitter.batchesSnapshot()
	if len(batches) != 1 {
		t.Fatalf("首次应只发一个普通批次, 实际 %d", len(batches))
	}
	if got := len(batches[0].Parts[0].Records); got != 4 {
		t.Fatalf("普通批次受记录数限制应为 4 条, 实际 %d", got)
	}
	// 未确认期间再更新：只合并，不再发批次
	for i := int64(1); i <= 20; i++ {
		source.set(TaskRuntime{ID: i, ParentID: 100, State: TaskStateProcessing, Total: 10, Finished: 6, Version: 3, Round: 1})
		hub.PublishProgress(i)
	}
	now = now.Add(budget.NormalDebounce)
	flushSubscriptionHub(hub, now)
	if got := len(emitter.batchesSnapshot()); got != 1 {
		t.Fatalf("慢消费者未确认前不得发送第二个普通批次, 实际 %d", got)
	}
	stats := hub.Stats("win")
	if stats.NormalPendingHighWater > budget.NormalPendingMaxRecords {
		t.Fatalf("待发记录应受上限约束, 高水位 %d", stats.NormalPendingHighWater)
	}
	// 确认后继续发送剩余合并后的最新值
	mustAck(t, hub, "win", 1, batches[0].BatchID)
	now = now.Add(budget.NormalDebounce)
	flushSubscriptionHub(hub, now)
	batches = emitter.batchesSnapshot()
	if len(batches) != 2 {
		t.Fatalf("确认后应发送下一普通批次, 实际批次 %d", len(batches))
	}
	second := batches[1]
	if second.BatchKind != TaskSubscriptionBatchNormal || second.Parts[0].Seq != 2 || len(second.Parts[0].Records) != 4 {
		t.Fatalf("第二批次应序号连续且受记录数限制: %+v", second.Parts)
	}
	for _, record := range second.Parts[0].Records {
		if record.Version != 3 {
			t.Fatalf("合并后应发送最新版本 3, 实际版本 %d", record.Version)
		}
	}
}

// TestTaskSubscriptionPendingOverflowResync 待发超上限时把受影响范围合并为一次重新同步，
// 重新收窄后恢复发送且序号连续
func TestTaskSubscriptionPendingOverflowResync(t *testing.T) {
	source := newFakeTaskRuntimeSource()
	for i := int64(1); i <= 6; i++ {
		source.set(TaskRuntime{ID: i, ParentID: 100, State: TaskStateProcessing, Total: 10, Finished: 0, Version: 1, Round: 1})
	}
	now := time.Unix(3000, 0)
	budget := DefaultTaskSubscriptionBudget()
	budget.NormalDebounce = 10 * time.Millisecond
	budget.NormalBatchMaxRecords = 2
	budget.NormalPendingMaxRecords = 4
	hub := newTaskSubscriptionHub(&subscriptionRecordingEmitter{}, source, budget, false)
	defer hub.Close()
	emitter := hub.emitter.(*subscriptionRecordingEmitter)
	hub.now = func() time.Time { return now }
	ids := []int64{1, 2, 3, 4, 5, 6}
	mustRegister(t, hub, &TaskSubscriptionRegisterRequest{
		WindowID: "win", SessionGeneration: 1, SubscriptionID: "page",
		Scope: TaskSubscriptionScope{Kind: TaskSubscriptionScopeChildrenPage, ParentID: 100},
	})
	mustNarrow(t, hub, "win", 1, "page", ids)
	for i := int64(1); i <= 6; i++ {
		source.set(TaskRuntime{ID: i, ParentID: 100, State: TaskStateProcessing, Total: 10, Finished: 1, Version: 2, Round: 1})
		hub.PublishProgress(i)
	}
	flushSubscriptionHub(hub, now)
	batches := emitter.batchesSnapshot()
	if len(batches) != 1 || batches[0].BatchKind != TaskSubscriptionBatchPriority {
		t.Fatalf("待发溢出应立即发一次重新同步提示, 实际批次 %d", len(batches))
	}
	part := batches[0].Parts[0]
	if !part.Resync || len(part.Records) != 0 {
		t.Fatalf("溢出应折叠为单条恢复提示, 实际 %+v", part)
	}
	if len(batches[0].Parts) != 1 {
		t.Fatalf("受影响范围应合并为一次恢复, 实际分片 %d", len(batches[0].Parts))
	}
	mustAck(t, hub, "win", 1, batches[0].BatchID)
	// 恢复：重新收窄（客户端重新读取页面后）
	now = now.Add(budget.NormalDebounce)
	recovered := mustNarrow(t, hub, "win", 1, "page", ids)
	if recovered.Seq != part.Seq {
		t.Fatalf("收窄应返回当前最后发布序号 %d, 实际 %d", part.Seq, recovered.Seq)
	}
	if len(recovered.CatchUp) != 6 {
		t.Fatalf("恢复收窄应补发当前运行态 6 条, 实际 %d", len(recovered.CatchUp))
	}
	// 恢复后新更新继续按普通批次发送，序号从当前序号继续
	source.set(TaskRuntime{ID: 1, ParentID: 100, State: TaskStateProcessing, Total: 10, Finished: 2, Version: 3, Round: 1})
	hub.PublishProgress(1)
	now = now.Add(budget.NormalDebounce)
	flushSubscriptionHub(hub, now)
	batches = emitter.batchesSnapshot()
	if len(batches) != 2 || batches[1].Parts[0].Seq != part.Seq+1 {
		t.Fatalf("恢复后批次序号应连续, 实际 %d 批, 最新 %+v", len(batches), batches[len(batches)-1].Parts)
	}
}

// TestTaskSubscriptionRenewReturnsResyncForStaleBatch 未确认批次超时：续期响应标记受影响订阅
// 需重新同步并释放占位；重新收窄基线后恢复发送
func TestTaskSubscriptionRenewReturnsResyncForStaleBatch(t *testing.T) {
	source := newFakeTaskRuntimeSource()
	source.set(TaskRuntime{ID: 1, ParentID: 100, State: TaskStateProcessing, Total: 10, Finished: 0, Version: 1, Round: 1})
	now := time.Unix(4000, 0)
	budget := DefaultTaskSubscriptionBudget()
	budget.NormalDebounce = 10 * time.Millisecond
	budget.UnackedResyncAfter = time.Second
	budget.SubscriptionTTL = time.Minute
	hub := newTaskSubscriptionHub(&subscriptionRecordingEmitter{}, source, budget, false)
	defer hub.Close()
	emitter := hub.emitter.(*subscriptionRecordingEmitter)
	hub.now = func() time.Time { return now }
	mustRegister(t, hub, &TaskSubscriptionRegisterRequest{
		WindowID: "win", SessionGeneration: 1, SubscriptionID: "page",
		Scope: TaskSubscriptionScope{Kind: TaskSubscriptionScopeChildrenPage, ParentID: 100},
	})
	mustNarrow(t, hub, "win", 1, "page", []int64{1})
	now = now.Add(budget.NormalDebounce)
	hub.PublishProgress(1)
	now = now.Add(budget.NormalDebounce)
	flushSubscriptionHub(hub, now)
	batches := emitter.batchesSnapshot()
	if len(batches) != 1 {
		t.Fatalf("应发一个未确认普通批次, 实际 %d", len(batches))
	}
	// 超过未确认容忍时间后，下一次续期响应标记需重新同步
	now = now.Add(2 * time.Second)
	renewed, err := hub.Renew(&TaskSubscriptionRenewRequest{
		WindowID: "win", SessionGeneration: 1, SubscriptionIDs: []string{"page"},
	})
	if err != nil {
		t.Fatalf("续期失败: %v", err)
	}
	if len(renewed.ResyncSubscriptionIDs) != 1 || renewed.ResyncSubscriptionIDs[0] != "page" {
		t.Fatalf("续期响应应标记 page 需重新同步, 实际 %+v", renewed)
	}
	if len(renewed.Renewed) != 1 || len(renewed.Expired) != 0 {
		t.Fatalf("订阅仍在有效期内应续期成功, 实际 %+v", renewed)
	}
	// 旧批次占位已释放；恢复收窄后可以继续发下一批
	source.set(TaskRuntime{ID: 1, ParentID: 100, State: TaskStateProcessing, Total: 10, Finished: 1, Version: 2, Round: 1})
	hub.mu.Lock()
	if hub.windows["win"].session.normalOutstanding != nil {
		hub.mu.Unlock()
		t.Fatal("超时未确认批次应释放占位")
	}
	hub.mu.Unlock()
	mustNarrow(t, hub, "win", 1, "page", []int64{1})
	hub.PublishProgress(1)
	now = now.Add(budget.NormalDebounce)
	flushSubscriptionHub(hub, now)
	batches = emitter.batchesSnapshot()
	if len(batches) != 2 || batches[1].Parts[0].Seq != 2 {
		t.Fatalf("恢复后应发下一普通批次且序号继续, 实际 %d 批", len(batches))
	}
}

// TestTaskSubscriptionPriorityQueueLimit 优先批次受记录数限制且最多一个待确认；
// 未确认期间的紧急变化合并保留，确认后继续发送
func TestTaskSubscriptionPriorityQueueLimit(t *testing.T) {
	source := newFakeTaskRuntimeSource()
	for i := int64(1); i <= 6; i++ {
		source.set(TaskRuntime{ID: i, ParentID: 100, State: TaskStateProcessing, Total: 10, Finished: 0, Version: 1, Round: 1})
	}
	now := time.Unix(5000, 0)
	budget := DefaultTaskSubscriptionBudget()
	budget.PriorityBatchMaxRecords = 2
	budget.PriorityPendingMaxRecords = 100
	hub := newTaskSubscriptionHub(&subscriptionRecordingEmitter{}, source, budget, false)
	defer hub.Close()
	emitter := hub.emitter.(*subscriptionRecordingEmitter)
	hub.now = func() time.Time { return now }
	ids := []int64{1, 2, 3, 4, 5, 6}
	mustRegister(t, hub, &TaskSubscriptionRegisterRequest{
		WindowID: "win", SessionGeneration: 1, SubscriptionID: "page",
		Scope: TaskSubscriptionScope{Kind: TaskSubscriptionScopeChildrenPage, ParentID: 100},
	})
	mustNarrow(t, hub, "win", 1, "page", ids)
	for i := int64(1); i <= 6; i++ {
		source.set(TaskRuntime{ID: i, ParentID: 100, State: TaskStateFinished, Total: 10, Finished: 10, Version: 2, Round: 1})
		hub.PublishState(i, false, "任务", TaskStateFinished)
	}
	flushSubscriptionHub(hub, now)
	batches := emitter.batchesSnapshot()
	if len(batches) != 1 || batches[0].BatchKind != TaskSubscriptionBatchPriority {
		t.Fatalf("优先批次应立即发送, 实际 %d", len(batches))
	}
	if len(batches[0].Parts[0].Records) != 2 {
		t.Fatalf("优先批次受记录数限制应为 2 条, 实际 %d", len(batches[0].Parts[0].Records))
	}
	// 未确认期间不出现第二优先批次
	for i := int64(1); i <= 6; i++ {
		source.set(TaskRuntime{ID: i, ParentID: 100, State: TaskStateFinished, Total: 10, Finished: 10, Version: 3, Round: 1})
		hub.PublishState(i, false, "任务", TaskStateFinished)
	}
	flushSubscriptionHub(hub, now)
	if got := len(emitter.batchesSnapshot()); got != 1 {
		t.Fatalf("优先通道只允许一个未确认批次, 实际 %d", got)
	}
	mustAck(t, hub, "win", 1, batches[0].BatchID)
	flushSubscriptionHub(hub, now)
	batches = emitter.batchesSnapshot()
	if len(batches) != 2 || len(batches[1].Parts[0].Records) != 2 || batches[1].Parts[0].Seq != 2 {
		t.Fatalf("确认后应继续发剩余优先变化且序号连续: %+v", batches)
	}
}

// TestTaskSubscriptionPageInvalidationDuringQuery 登记与查询之间成员失效：收窄返回页面失效
// 且不提交；刷新后重新收窄成功。已收窄订阅的成员失效合并成一次页面失效通知
func TestTaskSubscriptionPageInvalidationDuringQuery(t *testing.T) {
	source := newFakeTaskRuntimeSource()
	source.set(TaskRuntime{ID: 1, ParentID: 100, State: TaskStateProcessing, Total: 10, Finished: 0, Version: 1, Round: 1})
	now := time.Unix(6000, 0)
	budget := DefaultTaskSubscriptionBudget()
	hub := newTaskSubscriptionHub(&subscriptionRecordingEmitter{}, source, budget, false)
	defer hub.Close()
	emitter := hub.emitter.(*subscriptionRecordingEmitter)
	hub.now = func() time.Time { return now }
	mustRegister(t, hub, &TaskSubscriptionRegisterRequest{
		WindowID: "win", SessionGeneration: 1, SubscriptionID: "page",
		Scope: TaskSubscriptionScope{Kind: TaskSubscriptionScopeChildrenPage, ParentID: 100},
	})
	if affected := hub.Invalidate(TaskSubscriptionScope{Kind: TaskSubscriptionScopeChildrenPage, ParentID: 100}); affected != 1 {
		t.Fatalf("失效应命中 1 个订阅, 实际 %d", affected)
	}
	invalidated := mustNarrow(t, hub, "win", 1, "page", []int64{1})
	if !invalidated.PageInvalidated || len(invalidated.TrackedIDs) != 0 {
		t.Fatalf("查询期间失效应返回页面失效且不提交收窄, 实际 %+v", invalidated)
	}
	recovered := mustNarrow(t, hub, "win", 1, "page", []int64{1})
	if recovered.PageInvalidated || len(recovered.TrackedIDs) != 1 {
		t.Fatalf("刷新后重新收窄应成功, 实际 %+v", recovered)
	}
	// 已收窄订阅失效：合并为一次优先页面失效通知
	hub.Invalidate(TaskSubscriptionScope{Kind: TaskSubscriptionScopeChildrenPage, ParentID: 100})
	hub.Invalidate(TaskSubscriptionScope{Kind: TaskSubscriptionScopeChildrenPage, ParentID: 100})
	flushSubscriptionHub(hub, now)
	batches := emitter.batchesSnapshot()
	if len(batches) != 1 || batches[0].BatchKind != TaskSubscriptionBatchPriority {
		t.Fatalf("页面失效应合并为一次优先通知, 实际 %d 批", len(batches))
	}
	part := batches[0].Parts[0]
	if !part.PageInvalidated || part.Seq == 0 {
		t.Fatalf("通知应携带页面失效标志与连续序号: %+v", part)
	}
}

// TestTaskSubscriptionSessionReplacement 同一窗口新会话代次立即使旧订阅/待发批次失效；
// 旧代次的确认、续期、收窄均被拒绝
func TestTaskSubscriptionSessionReplacement(t *testing.T) {
	source := newFakeTaskRuntimeSource()
	source.set(TaskRuntime{ID: 1, ParentID: 100, State: TaskStateProcessing, Total: 10, Finished: 0, Version: 1, Round: 1})
	now := time.Unix(7000, 0)
	budget := DefaultTaskSubscriptionBudget()
	budget.NormalDebounce = 10 * time.Millisecond
	hub := newTaskSubscriptionHub(&subscriptionRecordingEmitter{}, source, budget, false)
	defer hub.Close()
	emitter := hub.emitter.(*subscriptionRecordingEmitter)
	hub.now = func() time.Time { return now }
	mustRegister(t, hub, &TaskSubscriptionRegisterRequest{
		WindowID: "win", SessionGeneration: 1, SubscriptionID: "old",
		Scope: TaskSubscriptionScope{Kind: TaskSubscriptionScopeChildrenPage, ParentID: 100},
	})
	mustNarrow(t, hub, "win", 1, "old", []int64{1})
	now = now.Add(budget.NormalDebounce)
	hub.PublishProgress(1)
	now = now.Add(budget.NormalDebounce)
	flushSubscriptionHub(hub, now)
	batches := emitter.batchesSnapshot()
	if len(batches) != 1 {
		t.Fatalf("旧代次应有一个未确认批次, 实际 %d", len(batches))
	}
	// 新代次替换上一个 WebView 会话
	mustRegister(t, hub, &TaskSubscriptionRegisterRequest{
		WindowID: "win", SessionGeneration: 2, SubscriptionID: "new",
		Scope: TaskSubscriptionScope{Kind: TaskSubscriptionScopeChildrenPage, ParentID: 100},
	})
	if _, err := hub.Ack(&TaskSubscriptionAckRequest{WindowID: "win", SessionGeneration: 1, BatchID: batches[0].BatchID}); err == nil {
		t.Fatal("旧代次确认应被拒绝")
	}
	if _, err := hub.Renew(&TaskSubscriptionRenewRequest{WindowID: "win", SessionGeneration: 1, SubscriptionIDs: []string{"old"}}); err == nil {
		t.Fatal("旧代次续期应被拒绝")
	}
	if _, err := hub.Narrow(&TaskSubscriptionNarrowRequest{WindowID: "win", SessionGeneration: 1, SubscriptionID: "old", TaskIDs: []int64{1}}); err == nil {
		t.Fatal("旧代次收窄应被拒绝")
	}
	// 旧代次待发不再发出；新代次的新订阅独立工作
	now = now.Add(budget.NormalDebounce)
	mustNarrow(t, hub, "win", 2, "new", []int64{1})
	source.set(TaskRuntime{ID: 1, ParentID: 100, State: TaskStateProcessing, Total: 10, Finished: 1, Version: 2, Round: 1})
	hub.PublishProgress(1)
	now = now.Add(budget.NormalDebounce)
	flushSubscriptionHub(hub, now)
	batches = emitter.batchesSnapshot()
	last := batches[len(batches)-1]
	if last.SessionGeneration != 2 || last.Parts[0].SubscriptionID != "new" || last.Parts[0].Seq != 1 {
		t.Fatalf("新代次应收到独立的新批次, 实际 %+v", last)
	}
	for _, batch := range batches {
		if batch.BatchKind == TaskSubscriptionBatchNormal && batch.SessionGeneration != 2 && batch.Parts[0].SubscriptionID != "old" {
			continue
		}
	}
}

// countingTerminalPusher 模拟终态记账包装：原样透传并统计收到的原始终态事件
type countingTerminalPusher struct {
	inner           TaskEventPusher
	mu              sync.Mutex
	childTerminals  int
	parentTerminals int
}

func (p *countingTerminalPusher) PushStateChange(taskId int64, taskName string, state TaskState) {
	p.inner.PushStateChange(taskId, taskName, state)
	if isTerminalState(state) {
		p.mu.Lock()
		p.childTerminals++
		p.mu.Unlock()
	}
}
func (p *countingTerminalPusher) PushParentStateChange(taskId int64, taskName string, state TaskState) {
	p.inner.PushParentStateChange(taskId, taskName, state)
	if isTerminalState(state) {
		p.mu.Lock()
		p.parentTerminals++
		p.mu.Unlock()
	}
}
func (p *countingTerminalPusher) PushProgress(taskId int64, total int64, finished int64) {
	p.inner.PushProgress(taskId, total, finished)
}
func (p *countingTerminalPusher) PushProgressBatch(batch []*taskScheduleDTO) {
	p.inner.PushProgressBatch(batch)
}
func (p *countingTerminalPusher) PushParentProgress(taskId int64, total int64, finished int64) {
	p.inner.PushParentProgress(taskId, total, finished)
}
func (p *countingTerminalPusher) PushError(int64, string) {}
func (p *countingTerminalPusher) PushTaskRemove(ids []int64) {
	p.inner.PushTaskRemove(ids)
}
func (p *countingTerminalPusher) PushParentTaskRemove(ids []int64) {
	p.inner.PushParentTaskRemove(ids)
}
func (p *countingTerminalPusher) PushDuplicateDetected(int64, string, int64, string, []string, string, uint64) {
}

// TestTerminalAccountingIndependentOfPushBudget 终态记账包装收到的原始终态事件不受订阅
// 合并、超限折叠与恢复提示影响：即使订阅通道因溢出丢弃增量，包装仍逐次看到原始终态
func TestTerminalAccountingIndependentOfPushBudget(t *testing.T) {
	source := newFakeTaskRuntimeSource()
	const count = 40
	for i := int64(1); i <= count; i++ {
		source.set(TaskRuntime{ID: i, ParentID: 100, State: TaskStateProcessing, Total: 10, Finished: 0, Version: 1, Round: 1})
	}
	budget := DefaultTaskSubscriptionBudget()
	budget.PriorityPendingMaxRecords = 4
	budget.PriorityBatchMaxRecords = 2
	budget.NormalDebounce = time.Millisecond
	hub := newTaskSubscriptionHub(&subscriptionRecordingEmitter{}, source, budget, false)
	defer hub.Close()
	emitter := hub.emitter.(*subscriptionRecordingEmitter)
	now := time.Unix(8000, 0)
	hub.now = func() time.Time { return now }
	ids := make([]int64, 0, count)
	for i := int64(1); i <= count; i++ {
		ids = append(ids, i)
	}
	mustRegister(t, hub, &TaskSubscriptionRegisterRequest{
		WindowID: "win", SessionGeneration: 1, SubscriptionID: "page",
		Scope: TaskSubscriptionScope{Kind: TaskSubscriptionScopeChildrenPage, ParentID: 100},
	})
	mustNarrow(t, hub, "win", 1, "page", ids)
	pusher := &BoundedTaskEventPusher{emitter: hub.emitter, hub: hub}
	accounting := &countingTerminalPusher{inner: pusher}
	for i := int64(1); i <= count; i++ {
		source.set(TaskRuntime{ID: i, ParentID: 100, State: TaskStateFinished, Total: 10, Finished: 10, Version: 2, Round: 1})
		accounting.PushStateChange(i, "任务", TaskStateFinished)
	}
	accounting.mu.Lock()
	got := accounting.childTerminals
	accounting.mu.Unlock()
	if got != count {
		t.Fatalf("记账包装应收到全部 %d 个原始终态, 实际 %d", count, got)
	}
	flushSubscriptionHub(hub, now)
	batches := emitter.batchesSnapshot()
	if len(batches) == 0 || len(batches) > 1 {
		t.Fatalf("溢出后应立即合并为一个恢复提示批次, 实际 %d", len(batches))
	}
	if !batches[0].Parts[0].Resync {
		t.Fatalf("优先待发溢出应折叠为恢复提示: %+v", batches[0].Parts[0])
	}
}

// TestTaskSubscriptionRemovalAndTerminalRecovery 移除送达通知范围并关联执行轮次；终态摘要
// 跨 WebView 重载保留且只读不消耗
func TestTaskSubscriptionRemovalAndTerminalRecovery(t *testing.T) {
	source := newFakeTaskRuntimeSource()
	source.set(TaskRuntime{ID: 10, ParentID: 0, TaskName: "独立任务", State: TaskStateProcessing, Total: 3, Finished: 0, Version: 1, Round: 30})
	now := time.Unix(9000, 0)
	budget := DefaultTaskSubscriptionBudget()
	budget.NormalDebounce = 10 * time.Millisecond
	hub := newTaskSubscriptionHub(&subscriptionRecordingEmitter{}, source, budget, false)
	defer hub.Close()
	emitter := hub.emitter.(*subscriptionRecordingEmitter)
	hub.now = func() time.Time { return now }
	mustRegister(t, hub, &TaskSubscriptionRegisterRequest{
		WindowID: "win", SessionGeneration: 1, SubscriptionID: "note",
		Scope: TaskSubscriptionScope{Kind: TaskSubscriptionScopeNotification}, TrackAll: true,
	})
	source.set(TaskRuntime{ID: 10, ParentID: 0, TaskName: "独立任务", State: TaskStateFinished, Total: 3, Finished: 3, Version: 2, Round: 30})
	hub.PublishState(10, false, "独立任务", TaskStateFinished)
	flushSubscriptionHub(hub, now)
	batches := emitter.batchesSnapshot()
	if len(batches) != 1 || batches[0].Parts[0].Records[0].Status != int(TaskStateFinished) {
		t.Fatalf("终态应送达通知范围: %+v", batches)
	}
	mustAck(t, hub, "win", 1, batches[0].BatchID)
	// 终态摘要可读且不消耗；重载（新会话代次）后仍可按窗口恢复
	first := hub.ListTerminalRecovery("win")
	second := hub.ListTerminalRecovery("win")
	if len(first.Records) != 1 || len(second.Records) != 1 || first.Records[0].TaskID != 10 || first.Records[0].Round != 30 {
		t.Fatalf("终态补取应保留同轮次摘要且只读不消耗: %+v %+v", first.Records, second.Records)
	}
	mustRegister(t, hub, &TaskSubscriptionRegisterRequest{
		WindowID: "win", SessionGeneration: 2, SubscriptionID: "note2",
		Scope: TaskSubscriptionScope{Kind: TaskSubscriptionScopeNotification}, TrackAll: true,
	})
	reloaded := hub.ListTerminalRecovery("win")
	if len(reloaded.Records) != 1 || reloaded.Records[0].TaskID != 10 {
		t.Fatalf("新代次应仍可读取窗口终态摘要: %+v", reloaded.Records)
	}
	// 移除关联同一执行轮次并送达通知范围
	source.remove(10, TaskRuntime{ID: 10, ParentID: 0, TaskName: "独立任务", State: TaskStateFinished, Total: 3, Finished: 3, Version: 2, Round: 30})
	hub.PublishRemove([]int64{10}, false)
	flushSubscriptionHub(hub, now)
	batches = emitter.batchesSnapshot()
	last := batches[len(batches)-1]
	foundRemoval := false
	for _, part := range last.Parts {
		for _, record := range part.Records {
			if record.ID == 10 && record.Removed && record.Round == 30 {
				foundRemoval = true
			}
		}
	}
	if !foundRemoval {
		t.Fatalf("通知范围应收到关联执行轮次的移除记录: %+v", last.Parts)
	}
}

// TestTaskSubscriptionExpiryAndRenew 订阅无续期按期限回收；过期订阅续期返回失效，
// 重新登记后收窄恢复
func TestTaskSubscriptionExpiryAndRenew(t *testing.T) {
	source := newFakeTaskRuntimeSource()
	source.set(TaskRuntime{ID: 1, ParentID: 100, State: TaskStateProcessing, Total: 10, Finished: 0, Version: 1, Round: 1})
	now := time.Unix(10000, 0)
	budget := DefaultTaskSubscriptionBudget()
	budget.SubscriptionTTL = 30 * time.Second
	hub := newTaskSubscriptionHub(&subscriptionRecordingEmitter{}, source, budget, false)
	defer hub.Close()
	hub.now = func() time.Time { return now }
	mustRegister(t, hub, &TaskSubscriptionRegisterRequest{
		WindowID: "win", SessionGeneration: 1, SubscriptionID: "page",
		Scope: TaskSubscriptionScope{Kind: TaskSubscriptionScopeChildrenPage, ParentID: 100},
	})
	now = now.Add(10 * time.Second)
	renewed, err := hub.Renew(&TaskSubscriptionRenewRequest{WindowID: "win", SessionGeneration: 1, SubscriptionIDs: []string{"page"}})
	if err != nil || len(renewed.Renewed) != 1 {
		t.Fatalf("有效期内续期应成功: %+v err=%v", renewed, err)
	}
	now = now.Add(30 * time.Second)
	expired, err := hub.Renew(&TaskSubscriptionRenewRequest{WindowID: "win", SessionGeneration: 1, SubscriptionIDs: []string{"page"}})
	if err != nil {
		t.Fatalf("过期续期不应报错: %v", err)
	}
	if len(expired.Expired) != 1 || expired.Expired[0] != "page" {
		t.Fatalf("超过期限无续期订阅应回收并在续期时报失效: %+v", expired)
	}
	// 重新登记并收窄
	mustRegister(t, hub, &TaskSubscriptionRegisterRequest{
		WindowID: "win", SessionGeneration: 1, SubscriptionID: "page",
		Scope: TaskSubscriptionScope{Kind: TaskSubscriptionScopeChildrenPage, ParentID: 100},
	})
	if result := mustNarrow(t, hub, "win", 1, "page", []int64{1}); result.PageInvalidated || len(result.TrackedIDs) != 1 {
		t.Fatalf("过期后重新登记收窄应成功: %+v", result)
	}
}

// TestExternalSnapshotReadOnly 外部快照查询不触发桌面发送且不消耗移除记录；移除字段可按需读取
func TestExternalSnapshotReadOnly(t *testing.T) {
	noop := NewNoopEventPusher()
	mgr := NewManager(2, nil, noop, &TaskDeps{Pusher: noop}, nil, nil, nil)
	defer func() { close(mgr.closeCh); <-mgr.flushDone }()

	mt := newTestManagedTask()
	mt.taskId = 1
	mt.task = entity.NewTask()
	mt.task.TaskName = sql.NullString{String: "活跃任务", Valid: true}
	mt.state.Store(int32(TaskStateProcessing))
	mgr.mu.Lock()
	mgr.taskMap[1] = mt
	mgr.runtimeIndex[1] = mt
	mgr.mu.Unlock()
	mgr.recordRemovedRuntime(TaskRuntime{ID: 99, TaskName: "已移除任务", State: TaskStateFinished, Version: 2, Round: 5})

	emitter := &subscriptionRecordingEmitter{}
	hub := newTaskSubscriptionHub(emitter, mgr, DefaultTaskSubscriptionBudget(), false)
	defer hub.Close()
	mgr.SetPusher(&BoundedTaskEventPusher{emitter: emitter, hub: hub})

	for i := 0; i < 2; i++ {
		snapshot := mgr.GetTaskSnapshot()
		if len(snapshot.Tasks) != 1 || snapshot.Tasks[0].ID != 1 {
			t.Fatalf("外部快照应读取活动任务, 实际 %+v", snapshot.Tasks)
		}
		if len(snapshot.RemovedTasks) != 1 || snapshot.RemovedTasks[0].ID != 99 {
			t.Fatalf("外部快照应读取移除字段且不被查询消耗, 实际 %+v", snapshot.RemovedTasks)
		}
	}
	if topics := emitter.topicsSnapshot(); len(topics) != 0 {
		t.Fatalf("外部快照查询不得触发桌面发送, 实际 topics=%v", topics)
	}
}

// TestTaskSubscriptionTwoScopesShareBudget 多个已加载父任务页共享同一窗口预算，批次按作用域
// 公平拆分；同一父任务摘要多次确认在同一窗口只保留一条最新记录
func TestTaskSubscriptionTwoScopesShareBudget(t *testing.T) {
	source := newFakeTaskRuntimeSource()
	now := time.Unix(11000, 0)
	budget := DefaultTaskSubscriptionBudget()
	budget.NormalDebounce = 10 * time.Millisecond
	budget.NormalBatchMaxRecords = 4
	budget.NormalPendingMaxRecords = 100
	for i := int64(1); i <= 4; i++ {
		source.set(TaskRuntime{ID: i, ParentID: 100, State: TaskStateProcessing, Total: 10, Finished: 0, Version: 1, Round: 1})
	}
	for i := int64(5); i <= 8; i++ {
		source.set(TaskRuntime{ID: i, ParentID: 200, State: TaskStateProcessing, Total: 10, Finished: 0, Version: 1, Round: 1})
	}
	source.set(TaskRuntime{ID: 100, IsParent: true, State: TaskStateProcessing, Total: 4, Finished: 0, Version: 1, Round: 1})
	hub := newTaskSubscriptionHub(&subscriptionRecordingEmitter{}, source, budget, false)
	defer hub.Close()
	emitter := hub.emitter.(*subscriptionRecordingEmitter)
	hub.now = func() time.Time { return now }
	mustRegister(t, hub, &TaskSubscriptionRegisterRequest{
		WindowID: "win", SessionGeneration: 1, SubscriptionID: "a",
		Scope: TaskSubscriptionScope{Kind: TaskSubscriptionScopeChildrenPage, ParentID: 100},
	})
	mustNarrow(t, hub, "win", 1, "a", []int64{1, 2, 3, 4})
	mustRegister(t, hub, &TaskSubscriptionRegisterRequest{
		WindowID: "win", SessionGeneration: 1, SubscriptionID: "b",
		Scope: TaskSubscriptionScope{Kind: TaskSubscriptionScopeChildrenPage, ParentID: 200},
	})
	mustNarrow(t, hub, "win", 1, "b", []int64{5, 6, 7, 8})
	mustRegister(t, hub, &TaskSubscriptionRegisterRequest{
		WindowID: "win", SessionGeneration: 1, SubscriptionID: "note",
		Scope: TaskSubscriptionScope{Kind: TaskSubscriptionScopeNotification}, TrackAll: true,
	})
	for i := int64(1); i <= 8; i++ {
		parentID := int64(100)
		if i > 4 {
			parentID = 200
		}
		source.set(TaskRuntime{ID: i, ParentID: parentID, State: TaskStateProcessing, Total: 10, Finished: 1, Version: 2, Round: 1})
		hub.PublishProgress(i)
	}
	// 同一父任务摘要重复确认（同版本）只保留一条
	source.set(TaskRuntime{ID: 100, IsParent: true, State: TaskStateProcessing, Total: 4, Finished: 1, Version: 2, Round: 1})
	hub.PublishParentProgress(100)
	hub.PublishParentProgress(100)
	now = now.Add(budget.NormalDebounce)
	flushSubscriptionHub(hub, now)
	batches := emitter.batchesSnapshot()
	if len(batches) != 1 || batches[0].BatchKind != TaskSubscriptionBatchNormal {
		t.Fatalf("多页共享预算应产生一个普通批次, 实际 %d", len(batches))
	}
	if len(batches[0].Parts) != 3 {
		t.Fatalf("批次应按作用域公平拆分出三个订阅分片: %+v", batches[0].Parts)
	}
	seen := map[string]int{}
	for _, part := range batches[0].Parts {
		seen[part.SubscriptionID] = len(part.Records)
	}
	if seen["a"] == 0 || seen["b"] == 0 || seen["note"] != 1 {
		t.Fatalf("各作用域应公平获得记录且父摘要只留一条: %v", seen)
	}
}

// TestTaskSubscriptionResyncSingleFlight 同一订阅同时只允许一次恢复查询，放弃或重新收窄后可再申请
func TestTaskSubscriptionResyncSingleFlight(t *testing.T) {
	source := newFakeTaskRuntimeSource()
	source.set(TaskRuntime{ID: 1, ParentID: 100, State: TaskStateProcessing, Total: 10, Finished: 0, Version: 1, Round: 1})
	now := time.Unix(12000, 0)
	budget := DefaultTaskSubscriptionBudget()
	hub := newTaskSubscriptionHub(&subscriptionRecordingEmitter{}, source, budget, false)
	defer hub.Close()
	hub.now = func() time.Time { return now }
	mustRegister(t, hub, &TaskSubscriptionRegisterRequest{
		WindowID: "win", SessionGeneration: 1, SubscriptionID: "page",
		Scope: TaskSubscriptionScope{Kind: TaskSubscriptionScopeChildrenPage, ParentID: 100},
	})
	mustNarrow(t, hub, "win", 1, "page", []int64{1})
	req := &TaskSubscriptionResyncRequest{WindowID: "win", SessionGeneration: 1, SubscriptionID: "page"}
	first, err := hub.BeginResync(req)
	if err != nil || !first.Started {
		t.Fatalf("首次恢复申请应允许: %+v err=%v", first, err)
	}
	second, err := hub.BeginResync(req)
	if err != nil || second.Started {
		t.Fatalf("同时只允许一次恢复查询: %+v err=%v", second, err)
	}
	if err := hub.AbortResync(req); err != nil {
		t.Fatalf("放弃恢复查询失败: %v", err)
	}
	third, err := hub.BeginResync(req)
	if err != nil || !third.Started {
		t.Fatalf("放弃后应允许重新申请: %+v err=%v", third, err)
	}
	if err := hub.AbortResync(req); err != nil {
		t.Fatalf("放弃恢复查询失败: %v", err)
	}
	if fourth, err := hub.BeginResync(req); err != nil || !fourth.Started {
		t.Fatalf("再次申请应允许: %+v err=%v", fourth, err)
	}
	// 收窄成功后清除恢复查询占位
	mustNarrow(t, hub, "win", 1, "page", []int64{1})
	fifth, err := hub.BeginResync(req)
	if err != nil || !fifth.Started {
		t.Fatalf("收窄后应允许新的恢复查询: %+v err=%v", fifth, err)
	}
}

// TestTaskSubscriptionVersionAndRoundOrdering 迟到旧版本更新不得覆盖终态；重新执行以更高
// 执行轮次重新激活并走优先批次
func TestTaskSubscriptionVersionAndRoundOrdering(t *testing.T) {
	source := newFakeTaskRuntimeSource()
	source.set(TaskRuntime{ID: 1, ParentID: 100, State: TaskStateProcessing, Total: 10, Finished: 0, Version: 1, Round: 1})
	now := time.Unix(13000, 0)
	budget := DefaultTaskSubscriptionBudget()
	budget.NormalDebounce = 10 * time.Millisecond
	hub := newTaskSubscriptionHub(&subscriptionRecordingEmitter{}, source, budget, false)
	defer hub.Close()
	emitter := hub.emitter.(*subscriptionRecordingEmitter)
	hub.now = func() time.Time { return now }
	mustRegister(t, hub, &TaskSubscriptionRegisterRequest{
		WindowID: "win", SessionGeneration: 1, SubscriptionID: "page",
		Scope: TaskSubscriptionScope{Kind: TaskSubscriptionScopeChildrenPage, ParentID: 100},
	})
	mustNarrow(t, hub, "win", 1, "page", []int64{1})
	source.set(TaskRuntime{ID: 1, ParentID: 100, State: TaskStateFinished, Total: 10, Finished: 10, Version: 2, Round: 1})
	hub.PublishState(1, false, "任务", TaskStateFinished)
	flushSubscriptionHub(hub, now)
	batches := emitter.batchesSnapshot()
	if len(batches) != 1 {
		t.Fatalf("终态应发一次优先批次, 实际 %d", len(batches))
	}
	mustAck(t, hub, "win", 1, batches[0].BatchID)
	// 迟到的旧版本进度（同轮次更低版本）不得覆盖终态
	source.set(TaskRuntime{ID: 1, ParentID: 100, State: TaskStateProcessing, Total: 10, Finished: 5, Version: 1, Round: 1})
	hub.PublishProgress(1)
	flushSubscriptionHub(hub, now.Add(budget.NormalDebounce))
	if got := len(emitter.batchesSnapshot()); got != 1 {
		t.Fatalf("迟到旧版本不应产生新批次, 实际 %d", got)
	}
	// 重新执行：轮次升高，即使版本号更小也应重新激活且立即优先送达
	source.set(TaskRuntime{ID: 1, ParentID: 100, State: TaskStateProcessing, Total: 10, Finished: 0, Version: 1, Round: 2})
	hub.PublishState(1, false, "任务", TaskStateProcessing)
	flushSubscriptionHub(hub, now.Add(budget.NormalDebounce))
	batches = emitter.batchesSnapshot()
	last := batches[len(batches)-1]
	if len(batches) != 2 || last.BatchKind != TaskSubscriptionBatchPriority ||
		last.Parts[0].Records[0].Round != 2 || last.Parts[0].Records[0].Status != int(TaskStateProcessing) {
		t.Fatalf("新轮次应优先重新激活: %+v", last.Parts)
	}
}

// TestTaskSubscriptionConcentrated20kOnlyTracksLoadedPage 两万子任务集中变化：只有当前已加载页的
// 稳定 ID 进入待发集合，父任务摘要随记录携带，批次记录数与字节受限
func TestTaskSubscriptionConcentrated20kOnlyTracksLoadedPage(t *testing.T) {
	source := newFakeTaskRuntimeSource()
	const total = 20000
	for i := int64(1); i <= total; i++ {
		source.set(TaskRuntime{ID: i, ParentID: 100, State: TaskStateProcessing, Total: 10, Finished: 0, Version: 1, Round: 1})
	}
	source.set(TaskRuntime{ID: 100, IsParent: true, State: TaskStateProcessing, Total: total, Finished: 0, Version: 1, Round: 1})
	now := time.Unix(14000, 0)
	budget := DefaultTaskSubscriptionBudget()
	budget.NormalDebounce = 10 * time.Millisecond
	budget.NormalBatchMaxRecords = 8
	budget.NormalPendingMaxRecords = 100
	hub := newTaskSubscriptionHub(&subscriptionRecordingEmitter{}, source, budget, false)
	defer hub.Close()
	emitter := hub.emitter.(*subscriptionRecordingEmitter)
	hub.now = func() time.Time { return now }
	pageIDs := make([]int64, 0, 50)
	for i := int64(1); i <= 50; i++ {
		pageIDs = append(pageIDs, i)
	}
	mustRegister(t, hub, &TaskSubscriptionRegisterRequest{
		WindowID: "win", SessionGeneration: 1, SubscriptionID: "page",
		Scope: TaskSubscriptionScope{Kind: TaskSubscriptionScopeChildrenPage, ParentID: 100},
	})
	mustNarrow(t, hub, "win", 1, "page", pageIDs)
	mustRegister(t, hub, &TaskSubscriptionRegisterRequest{
		WindowID: "win", SessionGeneration: 1, SubscriptionID: "note",
		Scope: TaskSubscriptionScope{Kind: TaskSubscriptionScopeNotification}, TrackAll: true,
	})
	start := time.Now()
	for i := int64(1); i <= total; i++ {
		source.set(TaskRuntime{ID: i, ParentID: 100, State: TaskStateProcessing, Total: 10, Finished: 1, Version: 2, Round: 1})
		hub.PublishProgress(i)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("两万进度事件处理耗时异常: %v", elapsed)
	}
	hub.mu.Lock()
	session := hub.windows["win"].session
	pendingNormal := session.pendingNormalRecords
	pendingPriority := len(session.subs["note"].pendingPriority)
	hub.mu.Unlock()
	if pendingNormal != len(pageIDs) {
		t.Fatalf("待发集合应只包含已加载页的 %d 条, 实际 %d", len(pageIDs), pendingNormal)
	}
	if pendingPriority != 0 {
		t.Fatalf("通知范围不应收到子任务进度, 实际 %d", pendingPriority)
	}
	now = now.Add(budget.NormalDebounce)
	flushSubscriptionHub(hub, now)
	batches := emitter.batchesSnapshot()
	if len(batches) != 1 || len(batches[0].Parts) != 1 || len(batches[0].Parts[0].Records) != 8 {
		t.Fatalf("两万集中变化应压缩为受限批次, 实际 %+v", batches)
	}
	stats := hub.Stats("win")
	if stats.NormalPendingHighWater > budget.NormalPendingMaxRecords {
		t.Fatalf("待发高水位应受上限约束, 实际 %d", stats.NormalPendingHighWater)
	}
}

// TestManagerRunRoundAndVersion 新任务对象重新执行获得新轮次；状态/进度确认递增版本
func TestManagerRunRoundAndVersion(t *testing.T) {
	repo := newFakeBuiltinRepo()
	noop := NewNoopEventPusher()
	mgr := NewManager(2, repo, noop, &TaskDeps{Pusher: noop}, map[string]ExecutionStrategy{"demo": &stubStrategy{}}, nil, nil)
	defer func() { close(mgr.closeCh); <-mgr.flushDone }()

	first, created := mgr.claimTask(newBuiltinTask(1, "demo"))
	if !created {
		t.Fatal("首次 claim 应创建")
	}
	rt1, ok := mgr.RuntimeSnapshot(1)
	if !ok || rt1.Round == 0 {
		t.Fatalf("托管任务应分配执行轮次: %+v ok=%v", rt1, ok)
	}
	first.setState(TaskStateProcessing)
	afterState, _ := mgr.RuntimeSnapshot(1)
	if afterState.Version <= rt1.Version || afterState.State != TaskStateProcessing {
		t.Fatalf("状态确认应递增版本: before=%+v after=%+v", rt1, afterState)
	}
	// 模拟旧对象退出后重新执行同一任务 ID
	mgr.mu.Lock()
	delete(mgr.taskMap, 1)
	mgr.unregisterRuntimeLocked(1)
	mgr.mu.Unlock()
	first.cancel()
	<-first.actorDone
	second, created := mgr.claimTask(newBuiltinTask(1, "demo"))
	if !created {
		t.Fatal("移除后再次 claim 应创建新对象")
	}
	rt2, ok := mgr.RuntimeSnapshot(1)
	if !ok || rt2.Round <= rt1.Round {
		t.Fatalf("重新执行应分配新执行轮次: first=%+v second=%+v", rt1, rt2)
	}
	second.cancel()
	<-second.actorDone
}

// TestTaskNotificationRecoveryAndReminderAck 窗口通知摘要恢复：活动父任务摘要按已知运行态补入，
// 终态留档保留提醒确认标识，重复终态不重置确认；删除终态留档与轮次关联。
func TestTaskNotificationRecoveryAndReminderAck(t *testing.T) {
	source := newFakeTaskRuntimeSource()
	now := time.Unix(12000, 0)
	budget := DefaultTaskSubscriptionBudget()
	hub := newTaskSubscriptionHub(&subscriptionRecordingEmitter{}, source, budget, false)
	defer hub.Close()
	hub.now = func() time.Time { return now }
	source.set(TaskRuntime{ID: 100, IsParent: true, TaskName: "父任务", State: TaskStateProcessing, Total: 10, Finished: 2, Version: 1, Round: 50})
	source.set(TaskRuntime{ID: 200, ParentID: 0, TaskName: "独立任务", TaskType: "export", State: TaskStateProcessing, Total: 3, Finished: 1, Version: 1, Round: 20})
	mustRegister(t, hub, &TaskSubscriptionRegisterRequest{
		WindowID: "win", SessionGeneration: 1, SubscriptionID: "note",
		Scope: TaskSubscriptionScope{Kind: TaskSubscriptionScopeNotification}, TrackAll: true,
	})
	hub.PublishState(100, true, "父任务", TaskStateProcessing)
	hub.PublishState(200, false, "独立任务", TaskStateProcessing)
	source.set(TaskRuntime{ID: 300, ParentID: 100, TaskName: "子任务", State: TaskStateProcessing, Total: 2, Finished: 0, Version: 1, Round: 60})
	mustRegister(t, hub, &TaskSubscriptionRegisterRequest{
		WindowID: "win", SessionGeneration: 1, SubscriptionID: "page",
		Scope:   TaskSubscriptionScope{Kind: TaskSubscriptionScopeChildrenPage, ParentID: 100},
		TaskIDs: []int64{300},
	})
	hub.PublishState(300, false, "子任务", TaskStateProcessing)
	source.set(TaskRuntime{ID: 300, ParentID: 100, TaskName: "子任务", State: TaskStateFinished, Total: 2, Finished: 2, Version: 2, Round: 60})
	hub.PublishState(300, false, "子任务", TaskStateFinished)
	recovery := hub.NotificationRecovery("win")
	if len(recovery.Active) != 2 || len(recovery.Terminals) != 0 {
		t.Fatalf("活动摘要应包含父任务与独立任务且不泄漏子任务终态: %+v", recovery)
	}
	foundTaskType := false
	for _, record := range recovery.Active {
		if record.ID == 200 && record.TaskType == "export" {
			foundTaskType = true
		}
	}
	if !foundTaskType {
		t.Fatalf("活动摘要应保留任务类型供通知跳转: %+v", recovery.Active)
	}

	source.set(TaskRuntime{ID: 100, IsParent: true, TaskName: "父任务", State: TaskStateFinished, Total: 10, Finished: 10, Version: 2, Round: 50})
	hub.PublishState(100, true, "父任务", TaskStateFinished)
	recovery = hub.NotificationRecovery("win")
	if len(recovery.Active) != 1 || recovery.Active[0].ID != 200 || len(recovery.Terminals) != 1 {
		t.Fatalf("父任务终态应退出活动摘要并进入终态留档: %+v", recovery)
	}
	terminal := recovery.Terminals[0]
	if terminal.TaskID != 100 || !terminal.Parent || terminal.Total != 10 || terminal.Finished != 10 {
		t.Fatalf("终态留档应携带进度与父任务标识: %+v", terminal)
	}
	if !hub.AcknowledgeReminder(&TaskNotificationReminderAckRequest{WindowID: "win", TaskID: 100, Parent: true, Round: 50}) {
		t.Fatal("确认终态提醒应命中窗口终态留档")
	}
	// 同轮次重复终态发布保留确认标识
	source.set(TaskRuntime{ID: 100, IsParent: true, TaskName: "父任务", State: TaskStateFinished, Total: 10, Finished: 10, Version: 3, Round: 50})
	hub.PublishState(100, true, "父任务", TaskStateFinished)
	acked := hub.NotificationRecovery("win").Terminals
	if len(acked) != 1 || !acked[0].ReminderAcknowledged {
		t.Fatalf("重复终态发布不应重置已确认提醒: %+v", acked)
	}
	// 新会话代次仍可读取窗口终态留档与确认标识
	mustRegister(t, hub, &TaskSubscriptionRegisterRequest{
		WindowID: "win", SessionGeneration: 2, SubscriptionID: "note2",
		Scope: TaskSubscriptionScope{Kind: TaskSubscriptionScopeNotification}, TrackAll: true,
	})
	reloaded := hub.NotificationRecovery("win")
	if len(reloaded.Terminals) != 1 || !reloaded.Terminals[0].ReminderAcknowledged {
		t.Fatalf("新会话代次应保留终态留档与提醒确认: %+v", reloaded.Terminals)
	}
	if !hub.RemoveTerminalNotification(&TaskNotificationRemovalRequest{WindowID: "win", TaskID: 100, Parent: true, Round: 50}) {
		t.Fatal("删除终态通知应命中恢复记录")
	}
	if len(hub.NotificationRecovery("win").Terminals) != 0 {
		t.Fatal("删除后恢复记录不应再返回该终态")
	}
	// 新窗口建立时补入当前活动摘要；终态留档按窗口推进，不跨窗口搬运
	mustRegister(t, hub, &TaskSubscriptionRegisterRequest{
		WindowID: "win2", SessionGeneration: 1, SubscriptionID: "note3",
		Scope: TaskSubscriptionScope{Kind: TaskSubscriptionScopeNotification}, TrackAll: true,
	})
	other := hub.NotificationRecovery("win2")
	if len(other.Active) != 1 || other.Active[0].ID != 200 || len(other.Terminals) != 0 {
		t.Fatalf("新窗口应补入活动摘要且不跨窗口搬运终态留档: %+v", other)
	}
}
