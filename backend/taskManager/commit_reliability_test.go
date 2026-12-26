package taskManager

// 阶段3补全：旧轮迟到状态写阻断（对象/轮次身份守卫）与失败收口替换复原结果上报（下载
// 执行面据此决定是否销记 pending 提交记录）。

import (
	"context"
	"errors"
	"testing"

	"github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/resource"
	"github.com/library-squirrel/backend/task"
)

// TestStaleOwnerStateWriteBlocked 同 taskId 的执行对象已被新一轮对象取代：旧对象的即时
// 终态写与批量非终态写均被阻断；当前对象正常写入（旧轮迟到写回不覆盖新一轮状态）。
func TestStaleOwnerStateWriteBlocked(t *testing.T) {
	mgr := newGateTestManager(t, 2)
	oldObj := &ManagedTask{taskId: 771}
	newObj := &ManagedTask{taskId: 771}
	mgr.taskOwners.Store(int64(771), newObj)

	// 旧对象批量写：阻断
	mgr.addToPendingOwned(771, task.TaskStatusEnum(TaskStatePaused), "", "", oldObj)
	if _, ok := mgr.pendingStatusUpdates[771]; ok {
		t.Fatal("已被新对象取代的旧对象非终态写应被阻断")
	}
	// 旧对象即时终态写：阻断（不得删除/覆盖新一轮待写状态）
	mgr.addToPendingOwned(771, task.TaskStatusFailed, "旧轮失败", "old-exec", oldObj)
	if _, ok := mgr.pendingStatusUpdates[771]; ok {
		t.Fatal("旧对象终态写应被阻断")
	}

	// 当前对象写：允许
	mgr.addToPendingOwned(771, task.TaskStatusEnum(TaskStatePaused), "", "", newObj)
	entry, ok := mgr.pendingStatusUpdates[771]
	if !ok || entry.owner != newObj {
		t.Fatalf("当前对象非终态写应入批量通道并绑定 owner: ok=%v", ok)
	}
	// 旧对象迟到的终态写不会覆盖当前对象已登记的旧轮后状态
	mgr.addToPendingOwned(771, task.TaskStatusFailed, "旧轮失败", "old-exec", oldObj)
	if e, ok := mgr.pendingStatusUpdates[771]; !ok || e.owner != newObj || e.update.Status != task.TaskStatusEnum(TaskStatePaused) {
		t.Fatalf("旧对象写不得覆盖当前对象状态: %+v", e)
	}
}

// failingRestoreOps 替换复原失败的 ReplaceStoreOps 桩
type failingRestoreOps struct{ err error }

func (f failingRestoreOps) PlanReplaceVictims(ctx context.Context, workId int64, roles []string) ([]resource.StoreRef, error) {
	return nil, nil
}
func (f failingRestoreOps) SoftDeleteWorkStoreRoles(ctx context.Context, workId int64, roles []string) ([]resource.StoreRef, error) {
	return nil, nil
}
func (f failingRestoreOps) SoftDeleteWorkStoreRolesLocked(ctx context.Context, workId int64, roles []string, lockedRelPaths []string) ([]resource.StoreRef, error) {
	return nil, nil
}
func (f failingRestoreOps) RestoreReplacedStores(ctx context.Context, scope resource.RestoreScope) error {
	return f.err
}

// TestTerminalRollbackErrorReported 失败收口同步替换复原失败：句柄可读回错误（下载执行面
// 据此保留 pending 提交记录）；复原成功/无受害者时为零。
func TestTerminalRollbackErrorReported(t *testing.T) {
	mgr := newGateTestManager(t, 2)
	restoreErr := errors.New("injected restore failure")
	mgr.deps.ReplaceStoreOps = failingRestoreOps{err: restoreErr}
	mt := NewManagedTask(881, 0, entity.NewTask(), mgr.deps, mgr, mgr.semaphore)
	defer mt.cancel()
	mt.terminalRollback = &TerminalRollback{Victims: []resource.StoreRef{{StoreID: 1, ResourceID: 2, FilePath: "store/work/x.png"}}}

	mt.setFailed("失败")
	if mt.terminalRollbackErr == nil || !errors.Is(mt.terminalRollbackErr, restoreErr) {
		t.Fatalf("替换复原失败应记录错误: %v", mt.terminalRollbackErr)
	}
	h := newStrategyHandle(mt)
	if err := h.TerminalRollbackError(); !errors.Is(err, restoreErr) {
		t.Fatalf("句柄应读回同一复原错误: %v", err)
	}

	// 无受害者（非替换失败）时替换复原结果为成功（nil）
	mt2 := NewManagedTask(882, 0, entity.NewTask(), mgr.deps, mgr, mgr.semaphore)
	defer mt2.cancel()
	mt2.setFailed("普通失败")
	if err := newStrategyHandle(mt2).TerminalRollbackError(); err != nil {
		t.Fatalf("无受害者时不应报告复原失败: %v", err)
	}
}
