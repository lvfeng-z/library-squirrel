package taskManager

// 暂停持久化统一代理态定向测试（统一数据库访问代理层方案 阶段5 业务链C）：
// F 暂停正确性历史证据（VERIFY-F-核心验收：立即强杀协议 ackToKill=0ms、冷重启逐 ID
// 持久化全 true）在单元级的对应面，在 LIBSQ_ACCESS_ROUTER=1 统一入口下复验——
// 暂停窗的状态写入走 UPDATE...RETURNING 批写（分类写 → 写池），提交证明与应答等待
// 语义不因路由改变：
//  ① 暂停窗写入：批刷提交即持久化应答证明（waitForPersistCommit 零失败），统一入口
//     读（无事务 → 读池）跨池读到已提交 Paused；
//  ② 缺行：语句已提交但目标行已删除 → 缺行发射不可确认（ErrPausePersistMissing）、
//     不登记 committedGen、不回灌（F 保底：RETURNING 返回 ID = 持久化应答证明，
//     缺行标记不可确认）；
//  ③ 恢复摘队：恢复接受即撤销在途暂停落库（cancelPendingPause）——等待者被取代
//     （superseded 发射）、批量通道摘行、DB 行保持执行前稳态，摘队后无版本证据
//     不可确认（ErrPausePersistUnconfirmed 面）；
//  ④ 终态即时写（立即强杀后进程内终态必已持久化的对应面）：同步落库、立即可读。
//
// 两态差异面注记：同语义的路由关态覆盖见 batch_status_flush_test.go（切块边界/单块
// 失败原子性/失败回灌重试/缺行不确认）——其断言面为控制面+仓储，不经统一入口；本文件
// 把同一批写路径置于统一代理下复验。

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/library-squirrel/backend/database"
	"github.com/library-squirrel/backend/migration"
	"github.com/library-squirrel/backend/task"
)

// TestPausePersistRouterOn 统一代理态下的暂停持久化四断言（见文件头注释）
func TestPausePersistRouterOn(t *testing.T) {
	if testing.Short() {
		t.Skip("SQLite 驱动依赖 CGO")
	}
	t.Setenv(database.EnvAccessRouter, "1")

	dbPath := filepath.Join(t.TempDir(), "task-pause-persist-router.db")
	if err := database.Init(dbPath); err != nil {
		t.Fatalf("初始化统一入口底层库失败: %v", err)
	}
	if err := migration.AutoMigrate(database.GetDB()); err != nil {
		t.Fatalf("测试库迁移失败: %v", err)
	}
	if err := database.ActivateAccessRouter(); err != nil {
		t.Fatalf("激活统一访问代理失败: %v", err)
	}
	defer func() { _ = database.Close() }()

	entry := database.GetDB()
	repo := task.NewRepository(entry, nil, nil)
	seedTaskRows(t, repo, 1001, 4) // 1001..1004 全 Created

	mgr := NewManager(2, repo, NewNoopEventPusher(), &TaskDeps{Pusher: NewNoopEventPusher()}, nil, nil, nil)
	defer func() { close(mgr.closeCh); <-mgr.flushDone }()

	// ① 暂停窗状态写入（RETURNING 批写路径）：提交证明 + 跨池可见
	mgr.addToPending(1001, task.TaskStatusEnum(TaskStatePaused), "")
	waiter, ok := mgr.registerPersistWait(1001, false)
	if !ok || waiter == nil {
		t.Fatalf("在途暂停应登记持久化等待, ok=%v waiter=%v", ok, waiter)
	}
	mgr.doFlush()
	failures := mgr.waitForPersistCommit(context.Background(), map[int64]*pauseAckEntry{
		1001: {waiter: waiter, ok: true},
	})
	if len(failures) != 0 {
		t.Fatalf("暂停写入应获持久化提交证明（接口收口确认依据），实际: %v", failures)
	}
	if mgr.committedGen[1001] == 0 {
		t.Fatal("提交证明版本未登记（committedGen）")
	}
	var pausedRow struct {
		Status       int
		ErrorMessage string
	}
	if err := entry.Raw("SELECT status, IFNULL(error_message, '') AS error_message FROM task WHERE id = ?", 1001).Scan(&pausedRow).Error; err != nil {
		t.Fatalf("读回暂停行失败: %v", err)
	}
	if task.TaskStatusEnum(pausedRow.Status) != task.TaskStatusPaused {
		t.Fatalf("统一入口读（读池）应读到已提交 Paused，实际 %d", pausedRow.Status)
	}

	// ② 缺行：语句已提交但目标行已删除 → 不可确认、不登记版本、不回灌
	if err := entry.Exec("DELETE FROM task WHERE id = ?", 1002).Error; err != nil {
		t.Fatalf("删除目标行失败: %v", err)
	}
	mgr.addToPending(1002, task.TaskStatusEnum(TaskStatePaused), "")
	waiter2, ok2 := mgr.registerPersistWait(1002, false)
	if !ok2 || waiter2 == nil {
		t.Fatalf("缺行目标在途暂停应登记等待, ok=%v waiter=%v", ok2, waiter2)
	}
	mgr.doFlush()
	failures2 := mgr.waitForPersistCommit(context.Background(), map[int64]*pauseAckEntry{
		1002: {waiter: waiter2, ok: true},
	})
	if !errors.Is(failures2[1002], ErrPausePersistMissing) {
		t.Fatalf("缺行应标记不可确认（ErrPausePersistMissing），实际: %v", failures2[1002])
	}
	if _, committed := mgr.committedGen[1002]; committed {
		t.Fatal("缺行不得登记提交证明版本")
	}
	if got := mgr.doFlush(); got.retried != 0 {
		t.Fatalf("缺行不得回灌重试，实际回灌 %d 行", got.retried)
	}

	// ③ 恢复摘队：恢复接受即撤销在途暂停落库（等待者被取代、批量通道摘行）
	mgr.addToPending(1003, task.TaskStatusEnum(TaskStatePaused), "")
	waiter3, ok3 := mgr.registerPersistWait(1003, false)
	if !ok3 || waiter3 == nil {
		t.Fatalf("在途暂停应登记等待, ok=%v waiter=%v", ok3, waiter3)
	}
	mgr.cancelPendingPause(1003)
	select {
	case o3 := <-waiter3.ch:
		if !o3.superseded {
			t.Fatalf("恢复摘队应发射取代结果，实际 %+v", o3)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("恢复摘队后等待者未收到取代发射")
	}
	failures3 := mgr.waitForPersistCommit(context.Background(), map[int64]*pauseAckEntry{
		1003: {waiter: nil, ok: false},
	})
	if !errors.Is(failures3[1003], ErrPausePersistUnconfirmed) {
		t.Fatalf("摘队后无版本证据应不可确认，实际: %v", failures3[1003])
	}
	var keptRow struct {
		Status int
		Count  int64
	}
	if err := entry.Raw("SELECT status, COUNT(*) AS count FROM task WHERE id = ? AND status = ?", 1003, int(task.TaskStatusCreated)).Scan(&keptRow).Error; err != nil {
		t.Fatalf("读回恢复目标失败: %v", err)
	}
	if keptRow.Count != 1 {
		t.Fatalf("恢复摘队后 DB 行应保持执行前稳态 Created（status=%d 行数=%d）", keptRow.Status, keptRow.Count)
	}
	if _, inChannel := mgr.pendingStatusUpdates[1003]; inChannel {
		t.Fatal("恢复摘队后批量通道应无该行（防过时 Paused 快照落库覆盖运行态）")
	}

	// ④ 终态即时写（立即强杀持久化语义的进程内对应面）：同步落库、立即可读
	mgr.addToPending(1004, task.TaskStatusEnum(TaskStateFailed), "被用户停止")
	if mgr.committedGen[1004] == 0 {
		t.Fatal("终态即时写应同步登记提交证明版本")
	}
	var termRow struct {
		Status       int
		ErrorMessage string
	}
	if err := entry.Raw("SELECT status, IFNULL(error_message, '') AS error_message FROM task WHERE id = ?", 1004).Scan(&termRow).Error; err != nil {
		t.Fatalf("读回终态行失败: %v", err)
	}
	if task.TaskStatusEnum(termRow.Status) != task.TaskStatusFailed || termRow.ErrorMessage != "被用户停止" {
		t.Fatalf("终态应即时落库可读（Failed + 错误文案），实际 status=%d err=%q", termRow.Status, termRow.ErrorMessage)
	}
}
