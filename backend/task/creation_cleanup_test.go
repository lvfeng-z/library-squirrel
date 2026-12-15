package task

// 后台分批清理与重启接管的锚定测试：
//   - 批次边界（每批一个短事务、按父行查现存子行 ID）与断点续清（清理途中重启从剩余子行继续）；
//   - 启动接管（遗留创建中登记待清理后交后台清理，已完成树不误删、重复接管幂等）；
//   - 有界退避重试（删除失败重试后放弃、待清理保留、解锁后接管续清）与登记失败的后台补偿；
//   - 并行手动删除/子行写入竞态（无误删、无悬空 pid、已完成树不受影响）；
//   - URL 聚合路由在已写入或结果待确认时终止本次请求、不落下一候选；主动提交按项状态。

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/site"
	sdkdto "github.com/lvfeng-z/library-squirrel-sdk/dto"
)

// ---- fakeTaskRepo 的后台清理数据面（方法与生产仓储语义一致；定义在本文件以免散落改动） ----

// ListChildIdsBatch 内存模拟按父行查下一批现存子任务 ID（id 升序封顶）
func (f *fakeTaskRepo) ListChildIdsBatch(_ context.Context, pid int64, limit int) ([]int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ids := make([]int64, 0)
	for _, tk := range f.tasks {
		if tk.Pid.Valid && tk.Pid.Int64 == pid {
			ids = append(ids, tk.GetID())
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	if limit > 0 && len(ids) > limit {
		ids = ids[:limit]
	}
	return ids, nil
}

// ListUnfinishedCreationParentIds 内存模拟启动接管扫描（创建状态非可执行的行集）
func (f *fakeTaskRepo) ListUnfinishedCreationParentIds(_ context.Context) ([]int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ids := make([]int64, 0)
	for _, tk := range f.tasks {
		if tk.CreationStatus != entity.TaskCreationExecutable {
			ids = append(ids, tk.GetID())
		}
	}
	return ids, nil
}

// shrinkCreationCleanupTiming 注入缩值的清理批次与重试节奏（defer 恢复全局值），
// 让失败注入用例在回执窗口内快速落定、不拖慢整套测试。
func shrinkCreationCleanupTiming(t *testing.T, batch int, delays ...time.Duration) {
	t.Helper()
	oldBatch := creationCleanupBatchSize
	oldDelays := creationCleanupRetryDelays
	creationCleanupBatchSize = batch
	creationCleanupRetryDelays = delays
	t.Cleanup(func() {
		creationCleanupBatchSize = oldBatch
		creationCleanupRetryDelays = oldDelays
	})
}

// seedTaskRow 在真库播种一行任务核心行（无领域行——清理链对缺失领域行按空集删除）。
// pid>0 视为子行；creationStatus 仅父行承载非零值。
func seedTaskRow(t *testing.T, svc *Service, name string, pid int64, creationStatus int) int64 {
	t.Helper()
	tk := entity.NewTask()
	tk.TaskName.String = name
	tk.TaskName.Valid = true
	if pid > 0 {
		tk.Pid.Int64 = pid
		tk.Pid.Valid = true
	}
	tk.CreationStatus = creationStatus
	if err := svc.repo.CreateTask(context.Background(), tk); err != nil {
		t.Fatalf("播种任务 %s 失败: %v", name, err)
	}
	return tk.GetID()
}

// waitCleanupIdle 等待服务清理队列排空且在处理中的父任务落定（确定性收尾）。
func waitCleanupIdle(t *testing.T, svc *Service) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := svc.cleanupRunner.waitIdle(ctx); err != nil {
		t.Fatalf("等待清理队列排空超时: %v", err)
	}
}

// TestListChildIdsBatchBounded 批次边界数据源：按父行查现存子行 ID 升序封顶，
// 已删子行不回读（分批推进的游标语义）。
func TestListChildIdsBatchBounded(t *testing.T) {
	svc, db := newRealDBStreamService(t)
	parent := seedTaskRow(t, svc, "p", 0, entity.TaskCreationPendingCleanup)
	for i := 0; i < 5; i++ {
		seedTaskRow(t, svc, fmt.Sprintf("c-%d", i), parent, entity.TaskCreationExecutable)
	}

	first, err := svc.repo.ListChildIdsBatch(context.Background(), parent, 3)
	if err != nil {
		t.Fatalf("首批查询失败: %v", err)
	}
	if len(first) != 3 {
		t.Fatalf("首批应封顶 3 条，得到 %d", len(first))
	}
	if !sort.SliceIsSorted(first, func(i, j int) bool { return first[i] < first[j] }) {
		t.Fatalf("首批应按 id 升序，得到 %v", first)
	}

	// 模拟前段批次已删 2 行：下一批只返回仍存在的子行
	if _, err := svc.repo.DeleteTask(context.Background(), first[:2]); err != nil {
		t.Fatalf("预删首批子行失败: %v", err)
	}
	next, err := svc.repo.ListChildIdsBatch(context.Background(), parent, 3)
	if err != nil {
		t.Fatalf("次批查询失败: %v", err)
	}
	if len(next) != 3 {
		t.Fatalf("次批应只剩 3 条现存子行，得到 %d", len(next))
	}
	for _, id := range first[:2] {
		for _, got := range next {
			if got == id {
				t.Fatalf("已删子行 %d 不应回读", id)
			}
		}
	}
	assertTableCount(t, db, "task", 4) // 父 + 剩余 3 子
}

// TestCleanupAbandonedTreeBatchedDeletion 分批删除：待清理树按注入批次多事务清空，
// 父行最后删除，整树零残留。
func TestCleanupAbandonedTreeBatchedDeletion(t *testing.T) {
	svc, db := newRealDBStreamService(t)
	shrinkCreationCleanupTiming(t, 2)

	parent := seedTaskRow(t, svc, "p", 0, entity.TaskCreationPendingCleanup)
	for i := 0; i < 7; i++ {
		seedTaskRow(t, svc, fmt.Sprintf("c-%d", i), parent, entity.TaskCreationExecutable)
	}
	assertTableCount(t, db, "task", 8)

	if err := svc.cleanupAbandonedTree(context.Background(), parent); err != nil {
		t.Fatalf("待清理树分批清理失败: %v", err)
	}
	assertTableCount(t, db, "task", 0)
	assertTableCount(t, db, "work_task", 0)
}

// TestCleanupResumesFromRemainingChildren 断点续清：清理途中中断后（部分子行已删），
// 从仍存在的子行继续，父行最后删除——重启恢复的数据库层语义。
func TestCleanupResumesFromRemainingChildren(t *testing.T) {
	svc, db := newRealDBStreamService(t)
	shrinkCreationCleanupTiming(t, 2)

	parent := seedTaskRow(t, svc, "p", 0, entity.TaskCreationPendingCleanup)
	childIds := make([]int64, 0, 6)
	for i := 0; i < 6; i++ {
		childIds = append(childIds, seedTaskRow(t, svc, fmt.Sprintf("c-%d", i), parent, entity.TaskCreationExecutable))
	}
	// 清理途中退出：前 4 个子行已删、父行与余下子行仍在
	if _, err := svc.repo.DeleteTask(context.Background(), childIds[:4]); err != nil {
		t.Fatalf("预删前段子行失败: %v", err)
	}
	assertTableCount(t, db, "task", 3)

	if err := svc.cleanupAbandonedTree(context.Background(), parent); err != nil {
		t.Fatalf("续清失败: %v", err)
	}
	assertTableCount(t, db, "task", 0)
}

// TestTakeoverRegistersLegacyTrees 启动接管：遗留创建中与待清理父任务经部分索引圈定、
// 登记待清理后由后台清理至清零；可执行树（已完成）不受影响且重复接管幂等。
func TestTakeoverRegistersLegacyTrees(t *testing.T) {
	svc, db := newRealDBStreamService(t)

	creatingParent := seedTaskRow(t, svc, "legacy-creating", 0, entity.TaskCreationInProgress)
	seedTaskRow(t, svc, "legacy-creating-c1", creatingParent, entity.TaskCreationExecutable)
	seedTaskRow(t, svc, "legacy-creating-c2", creatingParent, entity.TaskCreationExecutable)
	pendingParent := seedTaskRow(t, svc, "legacy-pending", 0, entity.TaskCreationPendingCleanup)
	seedTaskRow(t, svc, "legacy-pending-c1", pendingParent, entity.TaskCreationExecutable)
	openParent := seedTaskRow(t, svc, "finished", 0, entity.TaskCreationExecutable)
	seedTaskRow(t, svc, "finished-c1", openParent, entity.TaskCreationExecutable)

	if err := svc.TakeoverAbandonedCreationTrees(context.Background()); err != nil {
		t.Fatalf("启动接管失败: %v", err)
	}
	waitCleanupIdle(t, svc)

	// 两棵未完成树清零，已完成树原样保留
	assertTableCount(t, db, "task", 2)
	assertCreationStatusCount(t, db, entity.TaskCreationExecutable, 2)
	assertCreationStatusCount(t, db, entity.TaskCreationPendingCleanup, 0)

	// 重复接管幂等：可执行树不进登记面，行集不变
	if err := svc.TakeoverAbandonedCreationTrees(context.Background()); err != nil {
		t.Fatalf("重复接管失败: %v", err)
	}
	waitCleanupIdle(t, svc)
	assertTableCount(t, db, "task", 2)
}

// flakyRegisterRepo 登记失败注入：UpdateCreationStatus 前若干次报错（其余仓储能力内嵌复用）。
type flakyRegisterRepo struct {
	*fakeTaskRepo
	mu       sync.Mutex
	failLeft int
}

func (r *flakyRegisterRepo) UpdateCreationStatus(ctx context.Context, ids []int64, expected, next int) error {
	if len(ids) == 0 {
		return nil // 与生产仓储一致：空集直通（收尾集合为空的事务不消耗注入次数）
	}
	r.mu.Lock()
	if r.failLeft > 0 {
		r.failLeft--
		r.mu.Unlock()
		return errors.New("放弃登记失败注入")
	}
	r.mu.Unlock()
	return r.fakeTaskRepo.UpdateCreationStatus(ctx, ids, expected, next)
}

// TestStreamAbandonmentRegistrationFailureCompensated 在线登记失败由后台有界退避补偿：
// 流收尾的放弃登记失败后，清理入口在重试窗口内补偿登记并完成删除，回执仍按放弃哨兵透出。
func TestStreamAbandonmentRegistrationFailureCompensated(t *testing.T) {
	shrinkCreationCleanupTiming(t, 100, 5*time.Millisecond, 5*time.Millisecond, 5*time.Millisecond)
	wrapped := &flakyRegisterRepo{fakeTaskRepo: newFakeTaskRepo(), failLeft: 2}
	siteSvc := site.NewService(fakeSiteRepo{})
	svc := NewService(wrapped, fakeTransactor{}, nil, nil, siteSvc, nil, nil)

	in := make(chan *sdkdto.CreateStreamItem, 2)
	in <- sdkdto.TaskItem(parentBlockOf("work-X", "work-X", childOf("inline-1", "c-1")))
	in <- batchItem("work-X", false, childOf("batch-1", "c-2"))
	close(in)

	out, err := svc.handleCreateTaskStream(context.Background(), in, testListener(), 100)
	if err != nil {
		t.Fatalf("handleCreateTaskStream 返回错误: %v", err)
	}
	var errs []error
	for item := range out {
		if item.Error != nil {
			errs = append(errs, item.Error)
		}
	}
	if len(errs) != 1 || !errors.Is(errs[0], ErrChildrenBatchMissingLastBatch) {
		t.Fatalf("登记失败补偿成功后应按缺末批哨兵透出，得到 %v", errs)
	}
	if len(wrapped.tasks) != 0 {
		t.Fatalf("补偿清理后树行应消亡，得到 %v", taskNamesInOrder(wrapped.tasks))
	}
}

// TestCleanupRetriesThenGivesUpKeepsPending 删除反复失败：有界退避重试后放弃本轮，树行
// 保留且父行保持待清理（持续拦截执行）；失败面解除后再次清理即续清至清零（重启接管语义）。
func TestCleanupRetriesThenGivesUpKeepsPending(t *testing.T) {
	svc, db := newRealDBStreamService(t)
	shrinkCreationCleanupTiming(t, 100, 5*time.Millisecond, 5*time.Millisecond, 5*time.Millisecond)
	if err := db.Exec(`CREATE TRIGGER reject_task_delete BEFORE DELETE ON task BEGIN SELECT RAISE(ABORT,'cleanup-blocked'); END`).Error; err != nil {
		t.Fatalf("建清理阻断触发器失败: %v", err)
	}

	parent := seedTaskRow(t, svc, "p", 0, entity.TaskCreationPendingCleanup)
	seedTaskRow(t, svc, "c-1", parent, entity.TaskCreationExecutable)
	seedTaskRow(t, svc, "c-2", parent, entity.TaskCreationExecutable)

	if err := svc.cleanupAbandonedTree(context.Background(), parent); err == nil {
		t.Fatalf("删除被触发器阻断时清理应报错（有界重试后放弃）")
	}
	assertTableCount(t, db, "task", 3)
	var creationStatus int64
	if err := db.Raw(`SELECT creation_status FROM task WHERE id = ?`, parent).Scan(&creationStatus).Error; err != nil {
		t.Fatalf("查父行创建状态失败: %v", err)
	}
	if creationStatus != int64(entity.TaskCreationPendingCleanup) {
		t.Fatalf("清理放弃后父行应保持待清理 %d，得到 %d", entity.TaskCreationPendingCleanup, creationStatus)
	}

	// 失败面解除（模拟下次启动接管时的可用库）：续清至清零
	if err := db.Exec(`DROP TRIGGER reject_task_delete`).Error; err != nil {
		t.Fatalf("解除触发器失败: %v", err)
	}
	if err := svc.cleanupAbandonedTree(context.Background(), parent); err != nil {
		t.Fatalf("失败面解除后续清失败: %v", err)
	}
	assertTableCount(t, db, "task", 0)
}

// TestCleanupConcurrentWithDeleteAndInserts 并行竞态：清理批次推进期间，手动删除（父/子）
// 与对同一父的子行写入交错——未完成树守卫拒绝手动删除、外键拒绝悬空子行写入，最终
// 整树清零、无悬空 pid、已完成树不受影响。
func TestCleanupConcurrentWithDeleteAndInserts(t *testing.T) {
	svc, db := newRealDBStreamService(t)
	// 重试窗口须盖过写入面的插入时段：批间落地的补插子行使终事务延后（仍有剩余子行），
	// 退避重试在写入停止后的下一轮续清至清零
	shrinkCreationCleanupTiming(t, 1, 10*time.Millisecond, 10*time.Millisecond, 10*time.Millisecond, 10*time.Millisecond, 10*time.Millisecond, 10*time.Millisecond)

	parent := seedTaskRow(t, svc, "p", 0, entity.TaskCreationPendingCleanup)
	childOne := seedTaskRow(t, svc, "c-1", parent, entity.TaskCreationExecutable)
	for i := 2; i <= 5; i++ {
		seedTaskRow(t, svc, fmt.Sprintf("c-%d", i), parent, entity.TaskCreationExecutable)
	}
	openParent := seedTaskRow(t, svc, "finished", 0, entity.TaskCreationExecutable)
	seedTaskRow(t, svc, "finished-c1", openParent, entity.TaskCreationExecutable)

	stop := make(chan struct{})
	deleteErrs := make(chan error, 64)
	// 手动删除面：反复尝试删除清理中的父行与子行
	go func() {
		defer close(deleteErrs)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if err := svc.DeleteTask(context.Background(), []int64{parent}); err != nil {
				deleteErrs <- err
			}
			if err := svc.DeleteTask(context.Background(), []int64{childOne}); err != nil {
				deleteErrs <- err
			}
			time.Sleep(time.Millisecond)
		}
	}()
	// 子行写入面：向清理中的父行持续补插子行（父行消亡后外键拒绝，写入报错即止）
	insertErrs := make(chan error, 16)
	go func() {
		defer close(insertErrs)
		for i := 0; i < 10; i++ {
			if err := db.Exec(`INSERT INTO task (pid, task_name, status, creation_status) VALUES (?, 'race-child', 0, 0)`, parent).Error; err != nil {
				insertErrs <- err
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()

	group := svc.enqueueCreationCleanup([]int64{parent})
	group.waitSettled(context.Background(), context.Background())
	err, settled := group.resultOf(parent)
	if !settled || err != nil {
		t.Fatalf("竞态下清理应确认清零，settled=%v err=%v", settled, err)
	}
	close(stop)
	for err := range deleteErrs {
		if err != nil && !errors.Is(err, ErrTreeCreationUnfinished) {
			t.Fatalf("手动删除清理中树应被守卫拒绝或直通，得到 %v", err)
		}
	}
	for err := range insertErrs {
		if err == nil || !strings.Contains(err.Error(), "FOREIGN KEY") {
			t.Fatalf("父行消亡后的子行写入应被外键拒绝，得到 %v", err)
		}
	}

	// 整树清零、无悬空 pid、已完成树原样保留
	assertTableCount(t, db, "task", 2)
	var dangling int64
	if err := db.Raw(`SELECT COUNT(*) FROM task c WHERE c.pid IS NOT NULL AND NOT EXISTS (SELECT 1 FROM task p WHERE p.id = c.pid)`).Scan(&dangling).Error; err != nil {
		t.Fatalf("悬空 pid 检查失败: %v", err)
	}
	if dangling != 0 {
		t.Fatalf("不应存在悬空 pid 子行，得到 %d", dangling)
	}
	if err := svc.DeleteTask(context.Background(), []int64{openParent}); err != nil {
		t.Fatalf("已完成树在清理完成后应可正常删除: %v", err)
	}
	assertTableCount(t, db, "task", 0)
}

// TestSubmissionPerItemStatesOnMixedStream 主动提交按项反馈：已收批开放执行的树按项
// 完整，放弃树在清理受阻时按项待确认（保留数随之折减）。
func TestSubmissionPerItemStatesOnMixedStream(t *testing.T) {
	svc, db := newRealDBStreamService(t)
	if err := db.Exec(`CREATE TRIGGER reject_cleanup BEFORE DELETE ON task BEGIN SELECT RAISE(ABORT,'cleanup-blocked'); END`).Error; err != nil {
		t.Fatalf("建清理阻断触发器失败: %v", err)
	}
	shrinkCreationCleanupTiming(t, 100, 5*time.Millisecond, 5*time.Millisecond, 5*time.Millisecond)

	in := make(chan *sdkdto.CreateStreamItem, 4)
	in <- sdkdto.TaskItem(parentBlockOf("work-A", "work-A", childOf("a-inline", "sw-a1")))
	in <- batchItem("work-A", true, childOf("a-batch", "sw-a2"))
	in <- sdkdto.TaskItem(parentBlockOf("work-B", "work-B", childOf("b-inline", "sw-b1")))
	in <- batchItem("work-B", false, childOf("b-batch", "sw-b2"))
	close(in)

	stats := svc.ConsumeTaskStream(context.Background(), testListener(), in, nil)
	if stats.Err == nil || !strings.Contains(stats.Err.Error(), "待确认") {
		t.Fatalf("清理受阻的放弃树应以待确认错误项收口，得到 %v", stats.Err)
	}
	if stats.Unknown != true {
		t.Fatalf("存在待确认项时整体应标待确认")
	}
	a := stats.Items[1]
	if a == nil || a.Retained != 2 || a.Unknown {
		t.Fatalf("已收批树应按项完整保留 2 子，得到 %+v", a)
	}
	b := stats.Items[2]
	if b == nil || !b.Unknown || b.Retained != 0 {
		t.Fatalf("清理受阻的放弃树应按项待确认且保留数折减，得到 %+v", b)
	}
}

// TestURLRouteTerminatesOnUncertainOrWritten URL 聚合路由终止性：首选候选已写入任务或
// 结果待确认时，本次请求终止于该候选，不落到下一候选。
func TestURLRouteTerminatesOnUncertainOrWritten(t *testing.T) {
	candidateAStream := func(closed bool) func(ctx context.Context, url string) (*sdkdto.TaskCreateResult, error) {
		return func(_ context.Context, _ string) (*sdkdto.TaskCreateResult, error) {
			in := make(chan *sdkdto.CreateStreamItem, 2)
			in <- sdkdto.TaskItem(parentBlockOf("work-X", "work-X", childOf("inline-1", "sw-1")))
			in <- batchItem("work-X", closed, childOf("batch-1", "sw-2"))
			close(in)
			return sdkdto.StreamItemsResult(in), nil
		}
	}
	newTwoCandidateService := func(t *testing.T, blocked bool) (*Service, *fakePluginWorkFetcher, *fakePluginWorkFetcher) {
		svc, db := newRealDBStreamService(t)
		if blocked {
			if err := db.Exec(`CREATE TRIGGER reject_cleanup BEFORE DELETE ON task BEGIN SELECT RAISE(ABORT,'cleanup-blocked'); END`).Error; err != nil {
				t.Fatalf("建清理阻断触发器失败: %v", err)
			}
		}
		shrinkCreationCleanupTiming(t, 100, 5*time.Millisecond, 5*time.Millisecond, 5*time.Millisecond)
		handlerA := &fakePluginWorkFetcher{create: candidateAStream(!blocked)}
		handlerB := &fakePluginWorkFetcher{create: candidateAStream(true)}
		svc.workFetchGetter = &fakeWorkFetchGetter{handlers: map[string]sdkdto.WorkFetcher{
			"pub-a/ext-a": handlerA,
			"pub-b/ext-b": handlerB,
		}}
		svc.urlListener = newURLListenerService(namedListener("pub-a", "插件A", "ext-a"), namedListener("pub-b", "插件B", "ext-b"))
		svc.disambigMemory = missDisambigMemory{}
		return svc, handlerA, handlerB
	}

	t.Run("uncertain stops route", func(t *testing.T) {
		svc, handlerA, handlerB := newTwoCandidateService(t, true)
		resp, err := svc.CreateTaskByURL(context.Background(), "http://x/1")
		if err != nil {
			t.Fatalf("结果待确认应经候选失败载体返回响应，得到错误 %v", err)
		}
		if resp == nil || resp.Succeed || resp.AddedQuantity != 0 || !strings.Contains(resp.Msg, "待确认") {
			t.Fatalf("结果待确认的响应形态不符: %+v", resp)
		}
		if handlerA.createCalls != 1 || handlerB.createCalls != 0 {
			t.Fatalf("待确认应终止于首选候选，A=%d B=%d", handlerA.createCalls, handlerB.createCalls)
		}
	})

	t.Run("written stops route", func(t *testing.T) {
		svc, handlerA, handlerB := newTwoCandidateService(t, false)
		resp, err := svc.CreateTaskByURL(context.Background(), "http://x/1")
		if err != nil {
			t.Fatalf("已写入应路由成功，得到错误 %v", err)
		}
		if resp == nil || !resp.Succeed || resp.AddedQuantity != 2 {
			t.Fatalf("已写入的响应形态不符: %+v", resp)
		}
		if handlerA.createCalls != 1 || handlerB.createCalls != 0 {
			t.Fatalf("已写入应终止于首选候选，A=%d B=%d", handlerA.createCalls, handlerB.createCalls)
		}
	})
}
