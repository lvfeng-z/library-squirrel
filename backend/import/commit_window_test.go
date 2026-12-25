package importer

// 阶段5 导入受保护提交窗口定向测试（计划 §3.4 导入行「预确认后重新核对，推迟实际软删至受
// 保护的提交窗口」）：窗口互斥（真实 resourceMutation.Mutex）建立 → 锁内重新核对（目标已删/
// 自动并入新增冲突 → 可判定失败且互斥释放）→ 窗口内软删走持锁原语并登记回滚 → Close 释放。
// PlanReplace 软删推迟语义（预确认阶段零软删）同文件锚定。两态由阶段验证命令重复运行覆盖。

import (
	"context"
	"testing"

	"github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/duplicate"
	"github.com/library-squirrel/backend/export"
	"github.com/library-squirrel/backend/resource"
	"github.com/library-squirrel/backend/resourceMutation"
	"github.com/library-squirrel/backend/taskManager"
)

// windowStubOps 替换链桩（窗口测试面）：预读返回预置受害者、持锁软删记录凭据调用
type windowStubOps struct {
	planVictims []resource.StoreRef
	lockedCalls []windowLockedCall
	plainCalls  int
}

type windowLockedCall struct {
	workId  int64
	roles   []string
	heldSet []string
}

func (o *windowStubOps) PlanReplaceVictims(ctx context.Context, workId int64, roles []string) ([]resource.StoreRef, error) {
	return o.planVictims, nil
}

func (o *windowStubOps) SoftDeleteWorkStoreRoles(ctx context.Context, workId int64, roles []string) ([]resource.StoreRef, error) {
	o.plainCalls++
	return o.planVictims, nil
}

func (o *windowStubOps) SoftDeleteWorkStoreRolesLocked(ctx context.Context, workId int64, roles []string, lockedRelPaths []string) ([]resource.StoreRef, error) {
	o.lockedCalls = append(o.lockedCalls, windowLockedCall{workId: workId, roles: roles, heldSet: lockedRelPaths})
	return o.planVictims, nil
}

func (o *windowStubOps) RestoreReplacedStores(ctx context.Context, scope resource.RestoreScope) error {
	return nil
}

// windowStubChecker 查重桩：按调用序返回预置判定（PlanReplace 与窗口重验各一次）
type windowStubChecker struct {
	perCall [][]duplicate.DuplicateCheckResult
	calls   int
}

func (c *windowStubChecker) Check(ctx context.Context, items []duplicate.DuplicateCheckItem) ([]duplicate.DuplicateCheckResult, error) {
	out := make([]duplicate.DuplicateCheckResult, len(items))
	if c.calls < len(c.perCall) {
		copy(out, c.perCall[c.calls])
	}
	c.calls++
	return out, nil
}

// windowManifest 单站点单作品 manifest（复合键 pixiv/1001）
func windowManifest() *export.Manifest {
	return &export.Manifest{
		SchemaVersion: export.SchemaVersion,
		Sites:         []export.SiteRecord{{ID: 1, SiteKey: "pixiv", SiteName: new("测试站")}},
		Works: []export.WorkRecord{{
			ID: 1, SiteID: i64Ptr(1), SiteWorkID: new("1001"), SiteWorkName: new("窗口作品"),
			Resources: []export.ResourceRecord{{
				ID: 11, ResourceType: entity.ResourceTypeImage,
				Stores: []export.StoreMount{{StoreType: entity.StoreTypeImage, Generation: "downloaded", StoreSeq: 0, StoreID: 101}},
			}},
		}},
	}
}

// newWindowPlanner 带真实互斥的编排器
func newWindowPlanner(checker duplicate.DuplicateChecker, ops resource.ReplaceStoreOps) (*ReplacePlanner, *resourceMutation.Mutex) {
	muts := resourceMutation.NewMutex()
	p := NewReplacePlanner(checker, ops, nil)
	p.SetMutationLocks(muts)
	return p, muts
}

// TestCommitWindowDefersSoftDeleteUntilWindow 预确认阶段零软删（软删推迟）：PlanReplace 完成
// 确认与内容判定后不触碰替换目标（plainCalls==0），软删目标随计划交窗口
func TestCommitWindowDefersSoftDeleteUntilWindow(t *testing.T) {
	ops := &windowStubOps{planVictims: []resource.StoreRef{{StoreID: 55, ResourceID: 880, FilePath: "store/work/w/x.png"}}}
	checker := &windowStubChecker{perCall: [][]duplicate.DuplicateCheckResult{
		{{Class: duplicate.DuplicateHitConflict, WorkID: 500, WorkName: "已有作品", ConflictRoles: []string{entity.StoreTypeImage}}},
	}}
	p, _ := newWindowPlanner(checker, ops)
	h := &fakeExecHandle{}
	h.task = entity.NewTask()
	h.confirmDecision = taskManager.ReplaceDecisionReplace

	plan, canceled, err := p.PlanReplace(context.Background(), windowManifest(), "", "E:/w", h)
	if err != nil || canceled {
		t.Fatalf("预确认应完成: canceled=%v err=%v", canceled, err)
	}
	if ops.plainCalls != 0 {
		t.Fatalf("预确认阶段不应软删（已推迟至窗口），实际 plainCalls=%d", ops.plainCalls)
	}
	if len(plan.softTargets) != 1 || !plan.softTargets[0].confirmed || plan.softTargets[0].localWorkID != 500 {
		t.Fatalf("软删目标应随计划交窗口，实际 %+v", plan.softTargets)
	}
}

// TestCommitWindowRevalidateRejectsDeletedWork 窗口重验可判定失败（目标作品已删除）：
// 互斥建立后重验发现 Miss → 显式失败且互斥已释放（无泄漏持有）
func TestCommitWindowRevalidateRejectsDeletedWork(t *testing.T) {
	ops := &windowStubOps{planVictims: []resource.StoreRef{{StoreID: 55, ResourceID: 880, FilePath: "store/work/w/x.png"}}}
	checker := &windowStubChecker{perCall: [][]duplicate.DuplicateCheckResult{
		{{Class: duplicate.DuplicateMiss}}, // 窗口重验：目标已被删除
	}}
	p, muts := newWindowPlanner(checker, ops)

	plan := &ReplacePlan{ConfirmedWorks: map[int64]struct{}{1: {}}, softTargets: []replaceSoftTarget{
		{manifestID: 1, localWorkID: 500, roles: []string{entity.StoreTypeImage}, confirmed: true},
	}}
	w, err := p.OpenCommitWindow(context.Background(), windowManifest(), plan, "E:/w",
		[]string{"store/work/w/new.png"})
	if err == nil {
		w.Close()
		t.Fatal("目标已删除应可判定失败")
	}
	if ops.plainCalls != 0 && len(ops.lockedCalls) != 0 {
		t.Fatal("重验拒绝不应软删")
	}
	if g, ok := muts.TryAcquire(resourceMutation.FileLockKey("E:/w", "store/work/w/x.png")); !ok {
		t.Fatal("拒绝后互斥应已释放（无泄漏持有）")
	} else {
		g.Release()
	}
}

// TestCommitWindowAutoMergeRejectsNewConflict 自动并入目标在预确认后出现新增冲突 → 可判定
// 失败（不越权覆盖新增冲突）
func TestCommitWindowAutoMergeRejectsNewConflict(t *testing.T) {
	ops := &windowStubOps{}
	checker := &windowStubChecker{perCall: [][]duplicate.DuplicateCheckResult{
		{{Class: duplicate.DuplicateHitConflict, WorkID: 500, WorkName: "已有作品", ConflictRoles: []string{entity.StoreTypeImage}}},
	}}
	p, _ := newWindowPlanner(checker, ops)
	plan := &ReplacePlan{AutoMergeWorks: map[int64]struct{}{1: {}}, softTargets: []replaceSoftTarget{
		{manifestID: 1, localWorkID: 500, roles: []string{entity.StoreTypeImage}},
	}}
	if w, err := p.OpenCommitWindow(context.Background(), windowManifest(), plan, "E:/w", nil); err == nil {
		w.Close()
		t.Fatal("自动并入目标出现新增冲突应可判定失败")
	}
}

// TestCommitWindowSoftDeleteUnderLocks 窗口成功路径：互斥建立 → 锁内重验放行（冲突仍在、
// 授权覆盖）→ SoftDeleteTargets 走持锁原语（凭据=窗口入口预读受害者路径）并登记回滚 →
// Close 释放互斥
func TestCommitWindowSoftDeleteUnderLocks(t *testing.T) {
	const victimRel = "store/work/w/x.png"
	ops := &windowStubOps{planVictims: []resource.StoreRef{{StoreID: 55, ResourceID: 880, FilePath: victimRel}}}
	checker := &windowStubChecker{perCall: [][]duplicate.DuplicateCheckResult{
		{{Class: duplicate.DuplicateHitConflict, WorkID: 500, WorkName: "已有作品", ConflictRoles: []string{entity.StoreTypeImage}}},
		{{Class: duplicate.DuplicateHitConflict, WorkID: 500, WorkName: "已有作品", ConflictRoles: []string{entity.StoreTypeImage}}},
	}}
	p, muts := newWindowPlanner(checker, ops)
	plan := &ReplacePlan{ConfirmedWorks: map[int64]struct{}{1: {}}, softTargets: []replaceSoftTarget{
		{manifestID: 1, localWorkID: 500, roles: []string{entity.StoreTypeImage}, confirmed: true},
	}}
	w, err := p.OpenCommitWindow(context.Background(), windowManifest(), plan, "E:/w", []string{"store/work/w/new.png"})
	if err != nil {
		t.Fatalf("窗口应建立: %v", err)
	}
	// 窗口内互斥在位：受害者键不可被旁路取得
	if _, ok := muts.TryAcquire(resourceMutation.FileLockKey("E:/w", victimRel)); ok {
		t.Fatal("窗口内受害者路径互斥应在持")
	}
	h := &fakeExecHandle{}
	total, serr := w.SoftDeleteTargets(h)
	if serr != nil || total != 1 {
		t.Fatalf("窗口内软删应完成: total=%d err=%v", total, serr)
	}
	if len(ops.lockedCalls) != 1 || ops.plainCalls != 0 {
		t.Fatalf("窗口内软删应走持锁原语: locked=%d plain=%d", len(ops.lockedCalls), ops.plainCalls)
	}
	if len(ops.lockedCalls[0].heldSet) != 1 || ops.lockedCalls[0].heldSet[0] != victimRel {
		t.Fatalf("持锁凭据应为窗口入口预读受害者路径集，实际 %+v", ops.lockedCalls[0].heldSet)
	}
	h.mu.Lock()
	if len(h.rollbacks) == 0 || len(h.rollbacks[0].Victims) != 1 || h.rollbacks[0].Victims[0].StoreID != 55 {
		h.mu.Unlock()
		t.Fatalf("窗口内软删应登记回滚清单，实际 %+v", h.rollbacks)
	}
	h.mu.Unlock()
	w.Close()
	if g, ok := muts.TryAcquire(resourceMutation.FileLockKey("E:/w", victimRel)); !ok {
		t.Fatal("Close 后互斥应释放（无泄漏持有）")
	} else {
		g.Release()
	}
}
