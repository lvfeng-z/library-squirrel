package taskManager

import (
	"testing"
	"time"
)

// findSubscriptionPart 从已发送批次中找指定订阅最近一次的分片
func findSubscriptionPart(batches []*TaskSubscriptionBatch, subscriptionID string) *TaskSubscriptionPart {
	var found *TaskSubscriptionPart
	for _, batch := range batches {
		for i := range batch.Parts {
			if batch.Parts[i].SubscriptionID == subscriptionID {
				found = &batch.Parts[i]
			}
		}
	}
	return found
}

// TestTaskSubscriptionStatusFilteredPageInvalidatedOnStateTransition 状态筛选页在任务运行态
// 状态迁移时收到页面失效通知并重新读取；未筛状态的页继续按任务 ID 收到状态记录。
func TestTaskSubscriptionStatusFilteredPageInvalidatedOnStateTransition(t *testing.T) {
	source := newFakeTaskRuntimeSource()
	source.set(TaskRuntime{ID: 1, ParentID: 100, State: TaskStateProcessing, Total: 10, Finished: 2, Version: 1, Round: 1})
	now := time.Unix(12000, 0)
	budget := DefaultTaskSubscriptionBudget()
	budget.NormalDebounce = 10 * time.Millisecond
	hub := newTaskSubscriptionHub(&subscriptionRecordingEmitter{}, source, budget, false)
	defer hub.Close()
	emitter := hub.emitter.(*subscriptionRecordingEmitter)
	hub.now = func() time.Time { return now }

	scope := TaskSubscriptionScope{Kind: TaskSubscriptionScopeChildrenPage, ParentID: 100}
	filteredScope := scope
	filteredScope.StatusFiltered = true
	mustRegister(t, hub, &TaskSubscriptionRegisterRequest{
		WindowID: "win", SessionGeneration: 1, SubscriptionID: "filtered", Scope: filteredScope,
	})
	mustNarrow(t, hub, "win", 1, "filtered", []int64{1})
	mustRegister(t, hub, &TaskSubscriptionRegisterRequest{
		WindowID: "win", SessionGeneration: 1, SubscriptionID: "plain", Scope: scope,
	})
	mustNarrow(t, hub, "win", 1, "plain", []int64{1})

	// 任务从进行中进入完成态（状态迁移发布点同时递增 TaskRuntime.Version）
	source.set(TaskRuntime{ID: 1, ParentID: 100, State: TaskStateFinished, Total: 10, Finished: 10, Version: 2, Round: 1})
	hub.PublishState(1, false, "任务", TaskStateFinished)
	flushSubscriptionHub(hub, now)

	batches := emitter.batchesSnapshot()
	filteredPart := findSubscriptionPart(batches, "filtered")
	if filteredPart == nil || !filteredPart.PageInvalidated {
		t.Fatalf("状态筛选页应收到页面失效通知, 实际 %+v", filteredPart)
	}
	plainPart := findSubscriptionPart(batches, "plain")
	if plainPart == nil || plainPart.PageInvalidated {
		t.Fatalf("未筛选状态的页不应收到页面失效通知, 实际 %+v", plainPart)
	}
	if len(plainPart.Records) != 1 || plainPart.Records[0].ID != 1 || plainPart.Records[0].Status != int(TaskStateFinished) {
		t.Fatalf("未筛选状态的页应继续按任务 ID 收到终态记录, 实际 %+v", plainPart.Records)
	}

	// 失效后重新读取当前页并按新成员收窄：刷新前被清掉的跟踪由收窄重新建立
	recovered := mustNarrow(t, hub, "win", 1, "filtered", []int64{1})
	if recovered.PageInvalidated || len(recovered.TrackedIDs) != 1 {
		t.Fatalf("刷新后重新收窄应成功, 实际 %+v", recovered)
	}
}

// TestTaskSubscriptionStatusFilteredRootPageInvalidatedOnStateTransition 根任务页（父任务与
// 独立任务）的状态筛选订阅同样在运行态状态迁移时收到页面失效通知。
func TestTaskSubscriptionStatusFilteredRootPageInvalidatedOnStateTransition(t *testing.T) {
	source := newFakeTaskRuntimeSource()
	source.set(TaskRuntime{ID: 20, ParentID: 0, State: TaskStateProcessing, Total: 3, Finished: 0, Version: 1, Round: 1})
	now := time.Unix(13000, 0)
	budget := DefaultTaskSubscriptionBudget()
	hub := newTaskSubscriptionHub(&subscriptionRecordingEmitter{}, source, budget, false)
	defer hub.Close()
	emitter := hub.emitter.(*subscriptionRecordingEmitter)
	hub.now = func() time.Time { return now }

	mustRegister(t, hub, &TaskSubscriptionRegisterRequest{
		WindowID: "win", SessionGeneration: 1, SubscriptionID: "root-filtered",
		Scope: TaskSubscriptionScope{Kind: TaskSubscriptionScopeParentSummaries, StatusFiltered: true},
	})
	mustNarrow(t, hub, "win", 1, "root-filtered", []int64{20})
	mustRegister(t, hub, &TaskSubscriptionRegisterRequest{
		WindowID: "win", SessionGeneration: 1, SubscriptionID: "child-filtered",
		Scope: TaskSubscriptionScope{Kind: TaskSubscriptionScopeChildrenPage, ParentID: 99, StatusFiltered: true},
	})
	mustNarrow(t, hub, "win", 1, "child-filtered", []int64{20})

	source.set(TaskRuntime{ID: 20, ParentID: 0, State: TaskStateFinished, Total: 3, Finished: 3, Version: 2, Round: 1})
	hub.PublishState(20, false, "独立任务", TaskStateFinished)
	flushSubscriptionHub(hub, now)

	batches := emitter.batchesSnapshot()
	rootPart := findSubscriptionPart(batches, "root-filtered")
	if rootPart == nil || !rootPart.PageInvalidated {
		t.Fatalf("根任务页状态筛选订阅应收到页面失效通知, 实际 %+v", rootPart)
	}
	if childPart := findSubscriptionPart(batches, "child-filtered"); childPart != nil && childPart.PageInvalidated {
		t.Fatalf("不相干的子页范围不应被失效, 实际 %+v", childPart)
	}
}
