package taskManager

import (
	"testing"
	"time"
)

// TestTaskSubscriptionTaskDialogChildrenPageReceivesChildRecords 任务集弹窗的子任务页按
// children-page（父任务 ID 收窄）订阅：基线后启动、结束、结束后再启动，子任务记录都应送达；
// 同一任务 ID 放在 parent-summaries 范围时应被拒绝（父任务页只收父行与独立任务）。
func TestTaskSubscriptionTaskDialogChildrenPageReceivesChildRecords(t *testing.T) {
	source := newFakeTaskRuntimeSource()
	source.set(TaskRuntime{ID: 37, ParentID: 36, State: TaskStateProcessing, Total: 1, Finished: 0, Version: 1, Round: 1})
	now := time.Unix(14000, 0)
	budget := DefaultTaskSubscriptionBudget()
	hub := newTaskSubscriptionHub(&subscriptionRecordingEmitter{}, source, budget, false)
	defer hub.Close()
	emitter := hub.emitter.(*subscriptionRecordingEmitter)
	hub.now = func() time.Time { return now }

	mustRegister(t, hub, &TaskSubscriptionRegisterRequest{
		WindowID: "win", SessionGeneration: 1, SubscriptionID: "children",
		Scope: TaskSubscriptionScope{Kind: TaskSubscriptionScopeChildrenPage, ParentID: 36},
	})
	baseline := mustNarrow(t, hub, "win", 1, "children", []int64{37})
	if len(baseline.CatchUp) != 1 || baseline.CatchUp[0].ID != 37 || baseline.CatchUp[0].Status != int(TaskStateProcessing) {
		t.Fatalf("children-page 收窄基线应补发子任务当前运行态, 实际 %+v", baseline.CatchUp)
	}
	mustRegister(t, hub, &TaskSubscriptionRegisterRequest{
		WindowID: "win", SessionGeneration: 1, SubscriptionID: "root",
		Scope: TaskSubscriptionScope{Kind: TaskSubscriptionScopeParentSummaries},
	})
	if rootCatchUp := mustNarrow(t, hub, "win", 1, "root", []int64{37}); len(rootCatchUp.CatchUp) != 0 {
		t.Fatalf("parent-summaries 不应接收子任务基线, 实际 %+v", rootCatchUp.CatchUp)
	}

	states := []struct {
		label string
		rt    TaskRuntime
	}{
		{"基线后启动", TaskRuntime{ID: 37, ParentID: 36, State: TaskStateWaitingForInput, Total: 1, Finished: 0, Version: 2, Round: 1}},
		{"执行结束", TaskRuntime{ID: 37, ParentID: 36, State: TaskStateFinished, Total: 1, Finished: 1, Version: 3, Round: 1}},
		{"结束后再启动", TaskRuntime{ID: 37, ParentID: 36, State: TaskStateWaitingForInput, Total: 1, Finished: 0, Version: 1, Round: 2}},
	}
	for _, step := range states {
		source.set(step.rt)
		hub.PublishState(37, false, "子任务 37", step.rt.State)
		flushSubscriptionHub(hub, now)
		batches := emitter.batchesSnapshot()
		childPart := findSubscriptionPart(batches, "children")
		if childPart == nil || len(childPart.Records) != 1 {
			t.Fatalf("%s: children-page 订阅应收到子任务记录, 实际 %+v", step.label, childPart)
		}
		record := childPart.Records[0]
		if record.ID != 37 || record.Status != int(step.rt.State) || record.Round != step.rt.Round || record.Version != step.rt.Version {
			t.Fatalf("%s: 记录应与当前运行态一致, 实际 %+v", step.label, record)
		}
		if rootPart := findSubscriptionPart(batches, "root"); rootPart != nil && len(rootPart.Records) != 0 {
			t.Fatalf("%s: parent-summaries 不应收到子任务记录, 实际 %+v", step.label, rootPart)
		}
		mustAck(t, hub, "win", 1, batches[len(batches)-1].BatchID)
	}
}
