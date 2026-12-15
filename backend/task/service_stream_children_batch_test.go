package task

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/site"

	sdkdto "github.com/lvfeng-z/library-squirrel-sdk/dto"
)

// 本文件为流式创建的子行批次块（children_batch，契约 21）聚合与协议违规测试：
//   - 指称聚合：批次块按 plugin_task_id 挂既有父，last=true 即收批；内联子行与批次子行都计入该父。
//   - 多任务交错：不同 PluginTaskId 的 task 块交错发送也各归其父（不依赖块位置）。
//   - 协议违规收流：悬空引用（父 ID 未出现过或指向叶块）、收批后再到批次两类计失败项并丢弃
//     后续块，已到父行与子行保留（部分完成语义）；流结束缺 last 按未收批统一回滚（决策4=甲，
//     父行与全部已落库子行删除、已透出计数经折减数纠偏）。

// batchItem 构造子行批次块条目。
func batchItem(pluginTaskId string, last bool, children ...*sdkdto.TaskCreateChildResponse) *sdkdto.CreateStreamItem {
	return sdkdto.ChildrenBatchItem(pluginTaskId, children, last)
}

// childOf 构造单个子行声明。
func childOf(name, siteWorkId string) *sdkdto.TaskCreateChildResponse {
	return &sdkdto.TaskCreateChildResponse{TaskName: name, SiteWorkId: siteWorkId, Url: "http://x/" + siteWorkId, ResourceType: entity.ResourceTypeImage}
}

// parentBlockOf 构造携带内联子行的父任务块。
func parentBlockOf(pluginTaskId, name string, children ...*sdkdto.TaskCreateChildResponse) *sdkdto.TaskCreateResponse {
	return &sdkdto.TaskCreateResponse{
		PluginTaskId: pluginTaskId, TaskName: name, Url: "http://x/" + pluginTaskId, SiteKey: testSiteKey,
		Children: children,
	}
}

// drainStreamFull 耗尽 stream 输出通道，分别收集 Task 项、Parent 项与 Error 项。
func drainStreamFull(out <-chan *CreateTaskStreamChan) (tasks int, parents int, errs []error) {
	for item := range out {
		switch {
		case item.Task != nil:
			tasks++
		case item.Parent != nil:
			parents++
		case item.Error != nil:
			errs = append(errs, item.Error)
		}
	}
	return
}

// taskNamesInOrder 按落盘顺序取全部核心行任务名。
func taskNamesInOrder(ts []*entity.Task) []string {
	names := make([]string, 0, len(ts))
	for _, t := range ts {
		names = append(names, t.TaskName.String)
	}
	return names
}

// TestHandleCreateTaskStream_InterleavedParentsMergeByReference 多任务交错流：不同 PluginTaskId 的
// task 块交错发送，各归其父——A 的两个块（中间隔着 B 的块）合并为同一父行，子行总数全等且序保持。
func TestHandleCreateTaskStream_InterleavedParentsMergeByReference(t *testing.T) {
	svc, repo := newTestService(t)
	in := taskItemChan(
		parentBlockOf("work-A", "work-A", childOf("a-1", "c-a1")),
		parentBlockOf("work-B", "work-B", childOf("b-1", "c-b1")),
		parentBlockOf("work-A", "work-A", childOf("a-2", "c-a2"), childOf("a-3", "c-a3")),
	)

	out, err := svc.handleCreateTaskStream(context.Background(), in, testListener(), 100)
	if err != nil {
		t.Fatalf("handleCreateTaskStream 返回错误: %v", err)
	}
	tasks, parents, errs := drainStreamFull(out)
	if len(errs) != 0 {
		t.Fatalf("期望零错误项，得到 %v", errs)
	}
	if parents != 2 || tasks != 4 {
		t.Fatalf("期望 2 个 Parent 项 + 4 个 Task 项（A:3 子 + B:1 子），得到 parents=%d tasks=%d", parents, tasks)
	}
	if got := countParents(repo.tasks); got != 2 {
		t.Fatalf("期望 2 个父任务行（A 合并、B 独立），得到 %d", got)
	}
	if len(repo.tasks) != 6 {
		t.Fatalf("期望落盘 6 行（2 父 + 4 子），得到 %d", len(repo.tasks))
	}

	// 父行身份与子行归属：A 的 3 子指向同一父行，B 的 1 子指向另一父行
	parentOfChild := make(map[string]int64) // 子任务名 → 父行 ID
	for _, tk := range repo.tasks {
		if tk.HasChild.Valid && tk.HasChild.Bool {
			continue
		}
		if !tk.Pid.Valid {
			t.Fatalf("子任务 %s 缺少 Pid", tk.TaskName.String)
		}
		parentOfChild[tk.TaskName.String] = tk.Pid.Int64
	}
	if parentOfChild["a-1"] != parentOfChild["a-2"] || parentOfChild["a-1"] != parentOfChild["a-3"] {
		t.Fatalf("A 的三个子任务应指向同一父行，得到映射 %+v", parentOfChild)
	}
	if parentOfChild["b-1"] == parentOfChild["a-1"] {
		t.Fatalf("B 的子任务不应指向 A 的父行，得到映射 %+v", parentOfChild)
	}

	// 序保持：子行按到达顺序落盘（批量缓存按同序 flush），父行在各自块到达时即时落盘
	// （work-A 先于 work-B）
	childNames := make([]string, 0, 4)
	parentNames := make([]string, 0, 2)
	for _, tk := range repo.tasks {
		if tk.HasChild.Valid && tk.HasChild.Bool {
			parentNames = append(parentNames, tk.TaskName.String)
		} else {
			childNames = append(childNames, tk.TaskName.String)
		}
	}
	wantChildren := []string{"a-1", "b-1", "a-2", "a-3"}
	for i := range wantChildren {
		if childNames[i] != wantChildren[i] {
			t.Fatalf("子行落盘顺序应保持到达顺序：期望 %v，得到 %v", wantChildren, childNames)
		}
	}
	wantParents := []string{"work-A", "work-B"}
	for i := range wantParents {
		if parentNames[i] != wantParents[i] {
			t.Fatalf("父行落盘顺序应保持块到达顺序：期望 %v，得到 %v", wantParents, parentNames)
		}
	}
}

// TestHandleCreateTaskStream_InlineAndBatchMixedCounted 同一父的内联子行与批次子行都计入该父：
// 父块内联 1 子 + 批次块 2 子（末批 last=true）→ 父行单条、子行合计 3、全部指向该父。
func TestHandleCreateTaskStream_InlineAndBatchMixedCounted(t *testing.T) {
	svc, repo := newTestService(t)
	in := make(chan *sdkdto.CreateStreamItem, 2)
	in <- sdkdto.TaskItem(parentBlockOf("work-X", "work-X", childOf("inline-1", "c-1")))
	in <- batchItem("work-X", true, childOf("batch-1", "c-2"), childOf("batch-2", "c-3"))
	close(in)

	out, err := svc.handleCreateTaskStream(context.Background(), in, testListener(), 100)
	if err != nil {
		t.Fatalf("handleCreateTaskStream 返回错误: %v", err)
	}
	tasks, parents, errs := drainStreamFull(out)
	if len(errs) != 0 {
		t.Fatalf("期望零错误项，得到 %v", errs)
	}
	if parents != 1 || tasks != 3 {
		t.Fatalf("期望 1 个 Parent 项 + 3 个 Task 项（内联 1 + 批次 2），得到 parents=%d tasks=%d", parents, tasks)
	}
	parent := findParent(repo.tasks)
	if parent == nil {
		t.Fatal("未找到 HasChild=true 的父任务")
	}
	assertChildrenPid(t, repo.tasks, parent.GetID(), 3)
	want := []string{"work-X", "inline-1", "batch-1", "batch-2"}
	got := taskNamesInOrder(repo.tasks)
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("落盘顺序不符（内联先于批次）：期望 %v，得到 %v", want, got)
		}
	}
}

// TestHandleCreateTaskStream_MultiBatchBlocksSameParent 多批次块同父合并：父块（首批内联）+
// 两个批次块（非末批 + 末批）→ 父行单条、子行总数全等（1+2+1）、序保持。
func TestHandleCreateTaskStream_MultiBatchBlocksSameParent(t *testing.T) {
	svc, repo := newTestService(t)
	in := make(chan *sdkdto.CreateStreamItem, 3)
	in <- sdkdto.TaskItem(parentBlockOf("work-X", "work-X", childOf("inline-1", "c-1")))
	in <- batchItem("work-X", false, childOf("batch-1", "c-2"), childOf("batch-2", "c-3"))
	in <- batchItem("work-X", true, childOf("batch-3", "c-4"))
	close(in)

	out, err := svc.handleCreateTaskStream(context.Background(), in, testListener(), 100)
	if err != nil {
		t.Fatalf("handleCreateTaskStream 返回错误: %v", err)
	}
	tasks, parents, errs := drainStreamFull(out)
	if len(errs) != 0 {
		t.Fatalf("期望零错误项，得到 %v", errs)
	}
	if parents != 1 || tasks != 4 {
		t.Fatalf("期望 1 个 Parent 项 + 4 个 Task 项（1+2+1），得到 parents=%d tasks=%d", parents, tasks)
	}
	if got := countParents(repo.tasks); got != 1 {
		t.Fatalf("期望父行单条，得到 %d", got)
	}
	parent := findParent(repo.tasks)
	assertChildrenPid(t, repo.tasks, parent.GetID(), 4)
	want := []string{"work-X", "inline-1", "batch-1", "batch-2", "batch-3"}
	got := taskNamesInOrder(repo.tasks)
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("落盘顺序不符：期望 %v，得到 %v", want, got)
		}
	}
}

// TestHandleCreateTaskStream_BatchDanglingReference 悬空引用收流：批次块指称的父 ID 未出现过
// → 协议违规计失败项，流上后续块丢弃（其后 task 块不落盘），违规前已收批的父行与子行保留。
func TestHandleCreateTaskStream_BatchDanglingReference(t *testing.T) {
	svc, repo := newTestService(t)
	in := make(chan *sdkdto.CreateStreamItem, 4)
	in <- sdkdto.TaskItem(parentBlockOf("work-A", "work-A", childOf("a-1", "c-a1")))
	in <- batchItem("work-A", true)
	in <- batchItem("work-unknown", true, childOf("dangling-1", "c-d1"))
	in <- sdkdto.TaskItem(parentBlockOf("work-B", "work-B", childOf("b-1", "c-b1")))
	close(in)

	out, err := svc.handleCreateTaskStream(context.Background(), in, testListener(), 100)
	if err != nil {
		t.Fatalf("handleCreateTaskStream 返回错误: %v", err)
	}
	tasks, parents, errs := drainStreamFull(out)
	if len(errs) != 1 || !errors.Is(errs[0], ErrChildrenBatchDanglingParent) {
		t.Fatalf("期望恰 1 个悬空引用错误项，得到 %v", errs)
	}
	if parents != 1 || tasks != 1 {
		t.Fatalf("违规前应透出 1 Parent + 1 Task，得到 parents=%d tasks=%d", parents, tasks)
	}
	// 部分完成语义：违规前的父行与子行保留，违规后的 work-B 不落盘
	if len(repo.tasks) != 2 {
		t.Fatalf("期望落盘 2 行（父A + a-1），得到 %d: %v", len(repo.tasks), taskNamesInOrder(repo.tasks))
	}
	if names := taskNamesInOrder(repo.tasks); names[0] != "work-A" || names[1] != "a-1" {
		t.Fatalf("期望仅保留违规前落盘行，得到 %v", names)
	}
}

// TestHandleCreateTaskStream_BatchReferencingLeafIsDangling 批次块指向独立叶任务（叶块不进指称表）
// → 同样按悬空引用收流。
func TestHandleCreateTaskStream_BatchReferencingLeafIsDangling(t *testing.T) {
	svc, repo := newTestService(t)
	leaf := &sdkdto.TaskCreateResponse{
		PluginTaskId: "leaf-1", TaskName: "leaf-1", SiteWorkId: "w-1", Url: "http://x/1",
		SiteKey: testSiteKey, ResourceType: entity.ResourceTypeImage,
	}
	in := make(chan *sdkdto.CreateStreamItem, 2)
	in <- sdkdto.TaskItem(leaf)
	in <- batchItem("leaf-1", true, childOf("child-1", "c-1"))
	close(in)

	out, err := svc.handleCreateTaskStream(context.Background(), in, testListener(), 100)
	if err != nil {
		t.Fatalf("handleCreateTaskStream 返回错误: %v", err)
	}
	tasks, _, errs := drainStreamFull(out)
	if len(errs) != 1 || !errors.Is(errs[0], ErrChildrenBatchDanglingParent) {
		t.Fatalf("期望指向叶块按悬空引用收流，得到 %v", errs)
	}
	if tasks != 1 || len(repo.tasks) != 1 {
		t.Fatalf("叶块自身照常落盘（1 行），得到 tasks=%d 落盘=%d", tasks, len(repo.tasks))
	}
}

// TestHandleCreateTaskStream_BatchAfterLastViolates 收批后再到批次：同父 last 末批已到，其后
// 的批次块按协议违规收流，末批前的子行保留。
func TestHandleCreateTaskStream_BatchAfterLastViolates(t *testing.T) {
	svc, repo := newTestService(t)
	in := make(chan *sdkdto.CreateStreamItem, 3)
	in <- sdkdto.TaskItem(parentBlockOf("work-X", "work-X", childOf("inline-1", "c-0")))
	in <- batchItem("work-X", true, childOf("batch-1", "c-1"))
	in <- batchItem("work-X", true, childOf("late-1", "c-2"))
	close(in)

	out, err := svc.handleCreateTaskStream(context.Background(), in, testListener(), 100)
	if err != nil {
		t.Fatalf("handleCreateTaskStream 返回错误: %v", err)
	}
	tasks, _, errs := drainStreamFull(out)
	if len(errs) != 1 || !errors.Is(errs[0], ErrChildrenBatchAfterLastBatch) {
		t.Fatalf("期望恰 1 个收批后重复批次错误项，得到 %v", errs)
	}
	if tasks != 2 || len(repo.tasks) != 3 {
		t.Fatalf("期望末批前子行保留（父+2 子），得到 tasks=%d 落盘=%d", tasks, len(repo.tasks))
	}
}

// TestHandleCreateTaskStream_BatchMissingLastRollsBackAtStreamEnd 流结束缺末批：父已开批但至流
// 关闭未收到 last → 未收批统一回滚（决策4=甲）——父行与全部已落库子行删除（零残留），批量缓存
// 中未落库子行一并丢弃；缺末批错误项携带回滚折减数（=已透出子行数，消费方成功计数据此归零）。
func TestHandleCreateTaskStream_BatchMissingLastRollsBackAtStreamEnd(t *testing.T) {
	svc, repo := newTestService(t)
	in := make(chan *sdkdto.CreateStreamItem, 2)
	in <- sdkdto.TaskItem(parentBlockOf("work-X", "work-X", childOf("inline-1", "c-1")))
	in <- batchItem("work-X", false, childOf("batch-1", "c-2"))
	close(in)

	out, err := svc.handleCreateTaskStream(context.Background(), in, testListener(), 100)
	if err != nil {
		t.Fatalf("handleCreateTaskStream 返回错误: %v", err)
	}
	var tasks, retracted int
	var errs []error
	for item := range out {
		switch {
		case item.Task != nil:
			tasks++
		case item.Error != nil:
			errs = append(errs, item.Error)
			retracted += item.RetractedTaskCount
		}
	}
	if len(errs) != 1 || !errors.Is(errs[0], ErrChildrenBatchMissingLastBatch) {
		t.Fatalf("期望恰 1 个缺末批错误项，得到 %v", errs)
	}
	if retracted != 2 {
		t.Fatalf("期望回滚折减数 = 已透出子行数 2（内联 1 + 批次 1），得到 %d", retracted)
	}
	if tasks != 2 {
		t.Fatalf("透出面不变：内联 1 子 + 批次 1 子仍按 Task 项透出（回滚经折减数纠偏），得到 tasks=%d", tasks)
	}
	if len(repo.tasks) != 0 {
		t.Fatalf("未收批统一回滚后应零残留（父 + 2 子全删），得到 %d: %v", len(repo.tasks), taskNamesInOrder(repo.tasks))
	}
}

func TestHandleCreateTaskStream_RejectMissingParentID(t *testing.T) {
	svc, repo := newTestService(t)
	in := taskItemChan(
		parentBlockOf("", "work-A", childOf("a-1", "c-a1")),
		parentBlockOf("", "work-B", childOf("b-1", "c-b1")),
	)

	out, err := svc.handleCreateTaskStream(context.Background(), in, testListener(), 100)
	if err != nil {
		t.Fatalf("handleCreateTaskStream 返回错误: %v", err)
	}
	tasks, parents, errs := drainStreamFull(out)
	if len(errs) != 2 || parents != 0 || tasks != 0 || len(repo.tasks) != 0 {
		t.Fatalf("缺标识的两棵树必须写前拒绝: %v parents=%d tasks=%d rows=%d", errs, parents, tasks, len(repo.tasks))
	}
}

// TestHandleCreateTaskStream_BatchChildSiteKeyInherit 批次子行归属键两态：自带非空键按子行键
// 解析站点，空键继承父任务块声明的键（与内联子行同一判定）。
func TestHandleCreateTaskStream_BatchChildSiteKeyInherit(t *testing.T) {
	svc, repo := newCrossSiteTestService(t)
	in := make(chan *sdkdto.CreateStreamItem, 2)
	in <- sdkdto.TaskItem(parentBlockOf("work-X", "work-X", childOf("inline-1", "c-0")))
	in <- batchItem("work-X", true,
		&sdkdto.TaskCreateChildResponse{TaskName: "own", SiteWorkId: "c-1", Url: "http://x/1", SiteKey: testCrossSiteKey, ResourceType: entity.ResourceTypeImage},
		childOf("inh", "c-2"),
	)
	close(in)

	out, err := svc.handleCreateTaskStream(context.Background(), in, testListener(), 100)
	if err != nil {
		t.Fatalf("handleCreateTaskStream 返回错误: %v", err)
	}
	if _, _, errs := drainStreamFull(out); len(errs) != 0 {
		t.Fatalf("期望零错误项，得到 %v", errs)
	}
	for _, tk := range repo.tasks {
		if tk.HasChild.Valid && tk.HasChild.Bool {
			continue
		}
		wt := repo.workTaskOf(tk.GetID())
		if wt == nil || !wt.SiteID.Valid {
			t.Fatalf("子任务 %s 缺少有效 SiteID", tk.TaskName.String)
		}
		want := testSiteID // 空键继承父键（inh 与内联子行 inline-1 同态）
		if tk.TaskName.String == "own" {
			want = testCrossSiteID // own：自带子行键
		}
		if wt.SiteID.Int64 != want {
			t.Errorf("子任务 %s SiteID 应为 %d，得到 %d", tk.TaskName.String, want, wt.SiteID.Int64)
		}
	}
}

// ---- 创建状态生命周期：父行与创建状态同事务、收尾同事务开放执行、放弃转待清理 ----

// UpdateCreationStatus 内存模拟创建状态迁移：仅命中仍处 expected 状态的行改写为 next
// （与生产仓储语义一致），无记录账——迁移结果直接落在行上，断言经行状态读取
func (f *fakeTaskRepo) UpdateCreationStatus(_ context.Context, ids []int64, expected, next int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	idSet := make(map[int64]bool, len(ids))
	for _, id := range ids {
		idSet[id] = true
	}
	for _, tk := range f.tasks {
		if idSet[tk.GetID()] && tk.CreationStatus == expected {
			tk.CreationStatus = next
		}
	}
	return nil
}

// ListCreationGuardRows 内存模拟守卫读：请求行 + 请求行 pid 指向的所属父行（与生产 SQL 的
// 「请求集 ∪ pid 子查询集」两级行集一致）
func (f *fakeTaskRepo) ListCreationGuardRows(_ context.Context, ids []int64) ([]*entity.Task, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	idSet := make(map[int64]bool, len(ids))
	for _, id := range ids {
		idSet[id] = true
	}
	pidSet := make(map[int64]bool)
	for _, tk := range f.tasks {
		if idSet[tk.GetID()] && tk.Pid.Valid {
			pidSet[tk.Pid.Int64] = true
		}
	}
	rows := make([]*entity.Task, 0)
	for _, tk := range f.tasks {
		if idSet[tk.GetID()] || pidSet[tk.GetID()] {
			rows = append(rows, tk)
		}
	}
	return rows, nil
}

// creationStatusOf 按任务名取落盘行的创建状态（未找到返回 -1）
func creationStatusOf(ts []*entity.Task, name string) int {
	for _, tk := range ts {
		if tk.TaskName.String == name {
			return tk.CreationStatus
		}
	}
	return -1
}

// TestHandleCreateTaskStream_ClosedParentOpensExecutable 收批树收尾开放执行：流正常结束且末批
// 合法 → 父行创建状态为可执行、子行为默认值（子行不携创建状态）。末批子行跨事务落库时
// （批量缓存中途满批、收批标记后置于本批子行全部入队），收尾开放执行落在保存最后一批
// 待写子行的事务——批量分片 [2,1] 锚定前段事务不含收尾标记、末事务一次收尾。
func TestHandleCreateTaskStream_ClosedParentOpensExecutable(t *testing.T) {
	svc, repo := newTestService(t)
	in := make(chan *sdkdto.CreateStreamItem, 2)
	in <- sdkdto.TaskItem(parentBlockOf("work-X", "work-X", childOf("inline-1", "c-1")))
	in <- batchItem("work-X", true, childOf("b-1", "c-2"), childOf("b-2", "c-3"))
	close(in)

	out, err := svc.handleCreateTaskStream(context.Background(), in, testListener(), 2)
	if err != nil {
		t.Fatalf("handleCreateTaskStream 返回错误: %v", err)
	}
	if _, _, errs := drainStreamFull(out); len(errs) != 0 {
		t.Fatalf("期望零错误项，得到 %v", errs)
	}
	// 首事务落 [inline-1,b-1]（收批标记未置，不收尾），末事务落 [b-2] 并收尾开放执行
	if len(repo.createBatchSizes) != 2 || repo.createBatchSizes[0] != 2 || repo.createBatchSizes[1] != 1 {
		t.Fatalf("期望批量分片 [2,1]（收尾在末事务），得到 %v", repo.createBatchSizes)
	}
	if got := creationStatusOf(repo.tasks, "work-X"); got != entity.TaskCreationExecutable {
		t.Fatalf("收批树父行创建状态应为可执行 %d，得到 %d", entity.TaskCreationExecutable, got)
	}
	for _, name := range []string{"inline-1", "b-1", "b-2"} {
		if got := creationStatusOf(repo.tasks, name); got != entity.TaskCreationExecutable {
			t.Fatalf("子行 %s 创建状态应为默认可执行 %d，得到 %d", name, entity.TaskCreationExecutable, got)
		}
	}
}

// TestHandleCreateTaskStream_MissingLastCleansTreeKeepsFinishedSiblings 混合流逐棵判定
// （不以整条流计数推定完成）：A 树收批开放执行、独立叶保留、B 树缺末批放弃清理——
// A 的父行与子行带可执行状态保留，B 全部行删除，恰一条缺末批错误项。
func TestHandleCreateTaskStream_MissingLastCleansTreeKeepsFinishedSiblings(t *testing.T) {
	svc, repo := newTestService(t)
	leaf := &sdkdto.TaskCreateResponse{TaskName: "leaf-1", SiteWorkId: "w-1", Url: "http://x/1", SiteKey: testSiteKey, ResourceType: entity.ResourceTypeImage}
	in := make(chan *sdkdto.CreateStreamItem, 5)
	in <- sdkdto.TaskItem(parentBlockOf("work-A", "work-A", childOf("a-1", "c-a1")))
	in <- sdkdto.TaskItem(leaf)
	in <- batchItem("work-A", true, childOf("a-2", "c-a2"))
	in <- sdkdto.TaskItem(parentBlockOf("work-B", "work-B", childOf("b-1", "c-b1")))
	in <- batchItem("work-B", false, childOf("b-2", "c-b2"))
	close(in)

	out, err := svc.handleCreateTaskStream(context.Background(), in, testListener(), 2)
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
		t.Fatalf("期望恰 1 个 B 树缺末批错误项，得到 %v", errs)
	}
	// A 树（收批开放执行）与独立叶保留且可执行
	if got := creationStatusOf(repo.tasks, "work-A"); got != entity.TaskCreationExecutable {
		t.Fatalf("A 树父行应开放执行（创建状态 %d），得到 %d", entity.TaskCreationExecutable, got)
	}
	if got := creationStatusOf(repo.tasks, "leaf-1"); got != entity.TaskCreationExecutable {
		t.Fatalf("独立叶应保留（默认可执行 %d），得到 %d", entity.TaskCreationExecutable, got)
	}
	for _, name := range []string{"work-B", "b-1", "b-2"} {
		if creationStatusOf(repo.tasks, name) != -1 {
			t.Fatalf("放弃树 %s 应随清理消亡，行仍存在", name)
		}
	}
	if got := len(repo.tasks); got != 4 {
		t.Fatalf("期望保留 4 行（A 父 + a-1/a-2 + leaf-1），得到 %d: %v", got, taskNamesInOrder(repo.tasks))
	}
}

// failingCleanupRepo 清理失败注入：DeleteTask 报错，放弃树行保留（可观察放弃登记后的
// 中间持久化状态）
type failingCleanupRepo struct {
	*fakeTaskRepo
}

func (r *failingCleanupRepo) DeleteTask(_ context.Context, _ []int64) ([]int64, error) {
	return nil, errors.New("清理失败注入")
}

// TestHandleCreateTaskStream_MissingLastCleanupFailureKeepsTreeBlocked 放弃登记成功而清理失败：
// 树行保留且父行创建状态=待清理——仍不可执行、手动删除被拒，结果按待确认透出。
func TestHandleCreateTaskStream_MissingLastCleanupFailureKeepsTreeBlocked(t *testing.T) {
	wrapped := &failingCleanupRepo{fakeTaskRepo: newFakeTaskRepo()}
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
	var unknown int
	var errs []error
	for item := range out {
		if item.Error != nil {
			errs = append(errs, item.Error)
			if item.Unknown {
				unknown++
			}
		}
	}
	if len(errs) != 1 || unknown != 1 {
		t.Fatalf("期望恰 1 个待确认错误项（清理失败），得到 errs=%v unknown=%d", errs, unknown)
	}
	if got := creationStatusOf(wrapped.tasks, "work-X"); got != entity.TaskCreationPendingCleanup {
		t.Fatalf("放弃树父行创建状态应为待清理 %d，得到 %d", entity.TaskCreationPendingCleanup, got)
	}
	if len(wrapped.tasks) != 3 {
		t.Fatalf("清理失败时树行应保留（父 + 2 子），得到 %d: %v", len(wrapped.tasks), taskNamesInOrder(wrapped.tasks))
	}
}

// TestHandleCreateTaskStream_InlineParentAbnormalStaysBlocked 单批内联父任务异常结束
// （取消意图终态）：树不开放执行、整树随清理消亡，错误项携带已透出子行折减数。
func TestHandleCreateTaskStream_InlineParentAbnormalStaysBlocked(t *testing.T) {
	svc, repo := newTestService(t)
	in := make(chan *sdkdto.CreateStreamItem, 1)
	in <- sdkdto.TaskItem(parentBlockOf("work-X", "work-X", childOf("inline-1", "c-1"), childOf("inline-2", "c-2")))
	close(in)

	out, err := svc.handleCreateTaskStreamWithOutcome(context.Background(), in, testListener(), 100,
		&stubStreamOutcome{kind: sdkdto.CreateIntentCancelled})
	if err != nil {
		t.Fatalf("handleCreateTaskStreamWithOutcome 返回错误: %v", err)
	}
	var tasks, retracted int
	var errs []error
	for item := range out {
		switch {
		case item.Task != nil:
			tasks++
		case item.Error != nil:
			errs = append(errs, item.Error)
			retracted += item.RetractedTaskCount
		}
	}
	if len(errs) != 1 || !errors.Is(errs[0], ErrChildrenBatchMissingLastBatch) || retracted != 2 || tasks != 2 {
		t.Fatalf("期望恰 1 个缺末批错误项（折减数 2、透出 2 子），得到 errs=%v retracted=%d tasks=%d", errs, retracted, tasks)
	}
	if len(repo.tasks) != 0 {
		t.Fatalf("异常结束的内联树应随清理消亡，得到 %v", taskNamesInOrder(repo.tasks))
	}
}

// ---- 手动删除与未完成树隔离 ----

// TestDeleteTaskRefusesUnfinishedTrees 手动删除守卫：所属父任务创建中/待清理时拒绝删除
// （父行与子行保留），创建状态可执行的树照常删除——直接请求子任务同样按所属父任务判定。
func TestDeleteTaskRefusesUnfinishedTrees(t *testing.T) {
	svc, repo := newTestService(t)
	newTask := func(name string, pid int64, creationStatus int) *entity.Task {
		tk := entity.NewTask()
		tk.TaskName = sql.NullString{String: name, Valid: true}
		tk.HasChild = sql.NullBool{Bool: pid == 0, Valid: true}
		if pid > 0 {
			tk.Pid = sql.NullInt64{Int64: pid, Valid: true}
		}
		tk.CreationStatus = creationStatus
		if err := repo.CreateTask(context.Background(), tk); err != nil {
			t.Fatalf("播种任务 %s 失败: %v", name, err)
		}
		return tk
	}

	// 直接请求子任务：所属父任务创建中 → 拒绝
	creatingParent := newTask("creating", 0, entity.TaskCreationInProgress)
	creatingChild := newTask("creating-child", creatingParent.GetID(), entity.TaskCreationExecutable)
	err := svc.DeleteTask(context.Background(), []int64{creatingChild.GetID()})
	if !errors.Is(err, ErrTreeCreationUnfinished) {
		t.Fatalf("创建中树的手动删除应被拒绝，得到 %v", err)
	}
	if len(repo.tasks) != 2 {
		t.Fatalf("拒绝后树行应保留，得到 %v", taskNamesInOrder(repo.tasks))
	}

	// 请求父任务：待清理 → 拒绝
	pendingParent := newTask("pending", 0, entity.TaskCreationPendingCleanup)
	newTask("pending-child", pendingParent.GetID(), entity.TaskCreationExecutable)
	if err := svc.DeleteTask(context.Background(), []int64{pendingParent.GetID()}); !errors.Is(err, ErrTreeCreationUnfinished) {
		t.Fatalf("待清理树的手动删除应被拒绝，得到 %v", err)
	}
	if len(repo.tasks) != 4 {
		t.Fatalf("拒绝后树行应保留，得到 %v", taskNamesInOrder(repo.tasks))
	}

	// 可执行树照常删除（整树含子行）
	openParent := newTask("open", 0, entity.TaskCreationExecutable)
	newTask("open-child", openParent.GetID(), entity.TaskCreationExecutable)
	if err := svc.DeleteTask(context.Background(), []int64{openParent.GetID()}); err != nil {
		t.Fatalf("可执行树删除失败: %v", err)
	}
	if creationStatusOf(repo.tasks, "open") != -1 || creationStatusOf(repo.tasks, "open-child") != -1 {
		t.Fatalf("可执行树应随删除消亡，得到 %v", taskNamesInOrder(repo.tasks))
	}
	if len(repo.tasks) != 4 {
		t.Fatalf("未完成的两组树应不受影响，得到 %v", taskNamesInOrder(repo.tasks))
	}
}
