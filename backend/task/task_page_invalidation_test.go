package task

import (
	"context"
	"database/sql"
	"sort"
	"testing"

	"github.com/library-squirrel/backend/base/model"
	"github.com/library-squirrel/backend/base/model/dto"
	"github.com/library-squirrel/backend/base/model/entity"
)

// recordingPageInvalidator 记录页面失效声明的顺序，供断言范围与合并行为。
type recordingPageInvalidator struct {
	parentPages  int
	childrenPage []int64
}

func (r *recordingPageInvalidator) InvalidateChildrenPage(parentID int64) {
	r.childrenPage = append(r.childrenPage, parentID)
}

func (r *recordingPageInvalidator) InvalidateParentSummaries() {
	r.parentPages++
}

// TestCreateTaskNotifiesPageMembership 根任务创建影响根任务页，子任务创建影响所属父任务的子页。
func TestCreateTaskNotifiesPageMembership(t *testing.T) {
	svc, _ := newTestService(t)
	invalidator := &recordingPageInvalidator{}

	ctx := context.Background()
	// 未接入订阅失效端口时创建路径保持正常（空操作）
	if _, err := svc.CreateTask(ctx, &dto.CreateTaskRequest{TaskName: "无订阅使命"}); err != nil {
		t.Fatalf("未接入失效端口时创建独立任务失败: %v", err)
	}

	svc.SetPageSubscriptionInvalidator(invalidator)
	if _, err := svc.CreateTask(ctx, &dto.CreateTaskRequest{TaskName: "独立任务"}); err != nil {
		t.Fatalf("创建独立任务失败: %v", err)
	}
	if invalidator.parentPages != 1 || len(invalidator.childrenPage) != 0 {
		t.Fatalf("根任务创建应只失效根任务页: %+v", invalidator)
	}

	invalidator.parentPages = 0
	invalidator.childrenPage = nil
	if _, err := svc.CreateTask(ctx, &dto.CreateTaskRequest{Pid: 42, TaskName: "子任务"}); err != nil {
		t.Fatalf("创建子任务失败: %v", err)
	}
	if invalidator.parentPages != 0 || len(invalidator.childrenPage) != 1 || invalidator.childrenPage[0] != 42 {
		t.Fatalf("子任务创建应只失效父任务 42 的子页: %+v", invalidator)
	}
}

// TestCreateBuiltinTaskTreeNotifiesParentAndChildPage 建树同时声明根任务页与其子页失效，
// 同一父任务的多个子行合并为一次子页失效。
func TestCreateBuiltinTaskTreeNotifiesParentAndChildPage(t *testing.T) {
	svc, _ := newTestService(t)
	invalidator := &recordingPageInvalidator{}
	svc.SetPageSubscriptionInvalidator(invalidator)

	parent, err := svc.CreateBuiltinTaskTree(context.Background(), "import", "导入任务", []BuiltinTaskChild{
		{TaskName: "子任务 A"},
		{TaskName: "子任务 B"},
	})
	if err != nil {
		t.Fatalf("创建内置任务树失败: %v", err)
	}
	if invalidator.parentPages != 1 {
		t.Fatalf("父容器创建应失效根任务页一次, 实际 %d", invalidator.parentPages)
	}
	if len(invalidator.childrenPage) != 1 || invalidator.childrenPage[0] != parent.GetID() {
		t.Fatalf("两个子任务应合并为父任务 %d 的一次子页失效, 实际 %+v", parent.GetID(), invalidator.childrenPage)
	}
}

// TestNotifyPageMembershipMergesScopes 同一批任务的同范围声明去重，根页与子页分别声明。
func TestNotifyPageMembershipMergesScopes(t *testing.T) {
	svc := &Service{pageInvalidator: &recordingPageInvalidator{}}
	invalidator := svc.pageInvalidator.(*recordingPageInvalidator)

	parent := &entity.Task{BaseEntity: &model.BaseEntity{ID: 10}, HasChild: sql.NullBool{Bool: true, Valid: true}}
	childA := &entity.Task{BaseEntity: &model.BaseEntity{ID: 11}, Pid: sql.NullInt64{Int64: 10, Valid: true}}
	childB := &entity.Task{BaseEntity: &model.BaseEntity{ID: 12}, Pid: sql.NullInt64{Int64: 10, Valid: true}}
	svc.notifyPageMembershipChanged(parent, childA, childB)

	if invalidator.parentPages != 1 {
		t.Fatalf("根任务页应声明一次, 实际 %d", invalidator.parentPages)
	}
	sort.Slice(invalidator.childrenPage, func(i, j int) bool { return invalidator.childrenPage[i] < invalidator.childrenPage[j] })
	if len(invalidator.childrenPage) != 1 || invalidator.childrenPage[0] != 10 {
		t.Fatalf("父任务 10 的子页应只声明一次, 实际 %+v", invalidator.childrenPage)
	}

	svcNil := &Service{}
	svcNil.notifyPageMembershipChanged(parent, childA)
}
