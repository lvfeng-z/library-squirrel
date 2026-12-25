package download

// 阶段4 K 提交窗重验与授权重验定向测试（计划 §4.2、图点 ✚1/✚2/✚3、验收 §7.1 授权重验/
// 二次跳过行；恢复下载补查重=阶段1手记 §8.4）：真实替换链环境（replRoutingEnv 装配）+
// 提交窗互斥（resourceMutation.Mutex 单例），驱动 enterCommitWindow/exitCommitWindow。
// 查重桩按场景预置判定（提交窗重验与下载前查重共用 DuplicateChecker 契约）；确认答复/
// 决策记忆由 confirmHandle 预置。

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/duplicate"
	"github.com/library-squirrel/backend/taskManager"
)

// stubPendingMutations 待恢复操作查询桩（提交窗重验「待恢复操作」项）
type stubPendingMutations struct {
	pending bool
	err     error
	calls   int
}

func (s *stubPendingMutations) HasPendingMutationForPaths(ctx context.Context, relPaths []string) (bool, error) {
	s.calls++
	return s.pending, s.err
}

// unionMemo 测试侧授权记忆并集（复现控制面答复路径的 mergeReplaceMemo 形态：
// 当轮冲突明细并集进既有授权 + 最近答复覆盖决策）
func unionMemo(base *taskManager.ReplaceConfirmMemo, conflicts []taskManager.ConflictInfo,
	decision taskManager.ReplaceDecision) *taskManager.ReplaceConfirmMemo {
	memo := &taskManager.ReplaceConfirmMemo{Decision: decision}
	if len(conflicts) > 0 {
		memo.ConflictWorkIds = []int64{conflicts[0].WorkID}
	}
	if base == nil {
		memo.Conflicts = append([]taskManager.ConflictInfo(nil), conflicts...)
		return memo
	}
	merged := append([]taskManager.ConflictInfo(nil), base.Conflicts...)
	index := make(map[int64]int, len(merged))
	for i, c := range merged {
		index[c.WorkID] = i
	}
	for _, c := range conflicts {
		if i, ok := index[c.WorkID]; ok {
			seen := make(map[string]struct{}, len(merged[i].ConflictRoles))
			for _, r := range merged[i].ConflictRoles {
				seen[r] = struct{}{}
			}
			for _, r := range c.ConflictRoles {
				if _, dup := seen[r]; !dup {
					seen[r] = struct{}{}
					merged[i].ConflictRoles = append(merged[i].ConflictRoles, r)
				}
			}
			continue
		}
		index[c.WorkID] = len(merged)
		merged = append(merged, taskManager.ConflictInfo{
			WorkID: c.WorkID, WorkName: c.WorkName, ConflictRoles: append([]string(nil), c.ConflictRoles...),
		})
	}
	memo.Conflicts = merged
	return memo
}

// TestCommitWindowAuthorizedGenerationChange 已授权同作品同板块的代次变化不再弹窗（✚1）：
// 授权记忆覆盖当前冲突集时锁内重验直接放行（零确认调用），提交窗互斥在持
func TestCommitWindowAuthorizedGenerationChange(t *testing.T) {
	db := openReplBaselineDB(t)
	fx := newReplRoutingEnv(t, db)
	workId := int64(600)
	siteWorkId := replSiteWorkId(workId)
	seedReplVictimWork(t, fx, workId, siteWorkId, "old-image")

	h, cancel := newConfirmHandle()
	defer cancel()
	// 授权记忆：明确同意作品 workId 的 image 板块替换
	h.memo = &taskManager.ReplaceConfirmMemo{
		ConflictWorkIds: []int64{workId},
		Conflicts: []taskManager.ConflictInfo{{
			WorkID: workId, WorkName: "已存在作品", ConflictRoles: []string{entity.StoreTypeImage},
		}},
		Decision: taskManager.ReplaceDecisionReplace,
	}
	sess := newReplSession(t, fx, 1, siteWorkId, replDupResult(duplicate.DuplicateHitConflict, workId,
		[]string{entity.StoreTypeImage}), h)
	locks := newWindowCountingLocks()
	sess.deps.CommitLocks = locks
	sess.isReplace = true
	sess.workId = workId

	if !sess.enterCommitWindow() {
		t.Fatalf("已授权冲突应直接放行: windowExit=%v failed=%v(%s)", sess.windowExit,
			replHandleFailed(h), replHandleFailMsg(h))
	}
	defer sess.exitCommitWindow()
	if h.confirmCalls != 0 {
		t.Fatalf("已授权板块的代次变化不应弹窗，实际确认调用 %d 次", h.confirmCalls)
	}
	if sess.commitWorkGuard == nil {
		t.Fatal("放行后应持有提交窗互斥")
	}
	if locks.peakWindows() != 1 || locks.liveWindows() != 1 {
		t.Fatalf("提交窗应恰一处在持: peak=%d live=%d", locks.peakWindows(), locks.liveWindows())
	}
}

// TestCommitWindowNewSectionAsksOnce 新增未授权板块必弹窗且只弹一次（✚2）：授权记忆只含
// image 时新增 thumbnail 冲突，确认载荷仅携带未授权板块（已授权明细不重复展示）；替换
// 答复并集进授权后，同一冲突集的再次重验零新弹窗（授权只增不减、无重复弹窗）
func TestCommitWindowNewSectionAsksOnce(t *testing.T) {
	db := openReplBaselineDB(t)
	fx := newReplRoutingEnv(t, db)
	workId := int64(601)
	siteWorkId := replSiteWorkId(workId)
	seedReplVictimWork(t, fx, workId, siteWorkId, "old-image")

	h, cancel := newConfirmHandle()
	defer cancel()
	h.memo = &taskManager.ReplaceConfirmMemo{
		ConflictWorkIds: []int64{workId},
		Conflicts: []taskManager.ConflictInfo{{
			WorkID: workId, WorkName: "已存在作品", ConflictRoles: []string{entity.StoreTypeImage},
		}},
		Decision: taskManager.ReplaceDecisionReplace,
	}
	roles := []string{entity.StoreTypeImage, entity.StoreTypeThumbnail}
	sess := newReplSession(t, fx, 1, siteWorkId, replDupResult(duplicate.DuplicateHitConflict, workId, roles), h)
	sess.deps.CommitLocks = newWindowCountingLocks()
	sess.isReplace = true
	sess.workId = workId

	if !sess.enterCommitWindow() {
		t.Fatalf("替换答复后应放行: windowExit=%v failed=%v(%s)", sess.windowExit,
			replHandleFailed(h), replHandleFailMsg(h))
	}
	defer sess.exitCommitWindow()
	if h.confirmCalls != 1 {
		t.Fatalf("新增未授权板块应恰一次确认（无重复弹窗），实际 %d 次", h.confirmCalls)
	}
	if len(h.conflicts) != 1 || len(h.conflicts[0]) != 1 {
		t.Fatalf("确认载荷应仅未授权冲突，实际 %+v", h.conflicts)
	}
	got := h.conflicts[0][0]
	if got.WorkID != workId || len(got.ConflictRoles) != 1 || got.ConflictRoles[0] != entity.StoreTypeThumbnail {
		t.Fatalf("确认载荷应只含新增 thumbnail 板块(作品 %d)，实际 %+v", workId, got)
	}
}

// TestCommitWindowSkipCleansStaging 二次确认跳过（✚3）：已下载产物位于本任务暂存目录；
// 跳过后暂存目录清理并核对、任务回执行前状态（Skip 上报）、资源/挂载/备份逐项不变
// （持锁阶段零资源库变更），收口为非终态正常完成
func TestCommitWindowSkipCleansStaging(t *testing.T) {
	db := openReplBaselineDB(t)
	fx := newReplRoutingEnv(t, db)
	workId := int64(602)
	siteWorkId := replSiteWorkId(workId)
	_, victimId, finalRel := seedReplVictimWork(t, fx, workId, siteWorkId, "old-image")

	h, cancel := newConfirmHandle()
	defer cancel()
	h.decision = taskManager.ReplaceDecisionSkip
	sess := newReplSession(t, fx, 1, siteWorkId, replDupResult(duplicate.DuplicateHitConflict, workId,
		[]string{entity.StoreTypeImage}), h)
	sess.deps.CommitLocks = newWindowCountingLocks()
	sess.isReplace = true
	sess.workId = workId
	sess.streams = []*streamController{
		newReplReadyStream(t, fx, 1, entity.StoreTypeImage, entity.GenerationDownloaded, finalRel, []byte("new"), true),
	}
	stagingDir := stubStagingPaths{}.StagingPath(fx.workDir, 1)
	if entries, err := os.ReadDir(stagingDir); err != nil || len(entries) == 0 {
		t.Fatalf("跳过前暂存目录应有已下载文件: err=%v entries=%d", err, len(entries))
	}

	if sess.enterCommitWindow() {
		t.Fatal("跳过应取消该次执行")
	}
	if sess.windowExit != comboFinished {
		t.Fatalf("跳过收口应为正常完成（非终态），实际 %v", sess.windowExit)
	}
	if !h.skipped() {
		t.Fatal("跳过应回执行前状态（Skip 上报）")
	}
	if replHandleFinished(h) || replHandleFailed(h) {
		t.Fatal("跳过不产生终态")
	}
	if _, err := os.Stat(stagingDir); !os.IsNotExist(err) {
		t.Fatalf("跳过后暂存目录应已清理: err=%v", err)
	}
	// 资源/挂载/备份逐项不变：受害者行仍活、文件在位、零备份、零回滚登记
	if row := replLiveRowAt(t, fx, finalRel); row.ID != victimId || row.DeletedAt != 0 {
		t.Fatalf("受害者应保持原状，实际 %+v", row)
	}
	if got, err := os.ReadFile(filepath.Join(fx.workDir, filepath.FromSlash(finalRel))); err != nil || string(got) != "old-image" {
		t.Fatalf("受害者文件应原样保留: err=%v got=%q", err, got)
	}
	var backups int64
	if err := fx.db.Raw("SELECT COUNT(*) FROM backup").Scan(&backups).Error; err != nil {
		t.Fatalf("查备份失败: %v", err)
	}
	if backups != 0 {
		t.Fatalf("跳过不应产生备份，实际 %d", backups)
	}
	if len(h.rollbacks) != 0 {
		t.Fatalf("跳过应零回滚登记，实际 %v", h.rollbacks)
	}
}

// TestCommitWindowQueryErrorFailsDecisively 查重查询错误可判定失败（§4.2）：不得误当无冲突
// 继续覆写——失败终态收口，零软删零备份零回滚登记（受害者原样保留）
func TestCommitWindowQueryErrorFailsDecisively(t *testing.T) {
	db := openReplBaselineDB(t)
	fx := newReplRoutingEnv(t, db)
	workId := int64(603)
	siteWorkId := replSiteWorkId(workId)
	_, victimId, finalRel := seedReplVictimWork(t, fx, workId, siteWorkId, "old-image")

	h, cancel := newConfirmHandle()
	defer cancel()
	sess := newReplSession(t, fx, 1, siteWorkId, replDupResult(duplicate.DuplicateHitConflict, workId,
		[]string{entity.StoreTypeImage}), h)
	checker := &fakeDupChecker{result: replDupResult(duplicate.DuplicateHitConflict, workId,
		[]string{entity.StoreTypeImage})}
	checker.err = errors.New("注入查重查询失败")
	sess.deps.DuplicateChecker = checker
	sess.deps.CommitLocks = newWindowCountingLocks()
	sess.isReplace = true
	sess.workId = workId

	if sess.enterCommitWindow() {
		t.Fatal("查重查询错误应可判定失败")
	}
	if !replHandleFailed(h) {
		t.Fatal("查重错误应失败终态收口")
	}
	if h.confirmCalls != 0 {
		t.Fatalf("查询错误不应弹窗，实际 %d 次", h.confirmCalls)
	}
	if row := replLiveRowAt(t, fx, finalRel); row.ID != victimId || row.DeletedAt != 0 {
		t.Fatalf("受害者应原样保留，实际 %+v", row)
	}
	if len(h.rollbacks) != 0 {
		t.Fatalf("零软删应零回滚登记，实际 %v", h.rollbacks)
	}
}

// TestCommitWindowPendingMutationDefers 待恢复操作重验（自决：失败恢复尚未完成的资源暂缓
// 后续修改）：目标路径被未收口操作记录声明持有时提交被暂缓并失败收口，零软删
func TestCommitWindowPendingMutationDefers(t *testing.T) {
	db := openReplBaselineDB(t)
	fx := newReplRoutingEnv(t, db)
	workId := int64(604)
	siteWorkId := replSiteWorkId(workId)
	_, victimId, finalRel := seedReplVictimWork(t, fx, workId, siteWorkId, "old-image")

	h, cancel := newConfirmHandle()
	defer cancel()
	sess := newReplSession(t, fx, 1, siteWorkId, replDupResult(duplicate.DuplicateHitNoConflict, workId, nil), h)
	pending := &stubPendingMutations{pending: true}
	sess.deps.PendingMutationReader = pending
	sess.deps.CommitLocks = newWindowCountingLocks()
	sess.isReplace = true
	sess.workId = workId
	sess.streams = []*streamController{
		newReplReadyStream(t, fx, 1, entity.StoreTypeImage, entity.GenerationDownloaded, finalRel, []byte("new"), false),
	}

	if sess.enterCommitWindow() {
		t.Fatal("存在待恢复操作应暂缓提交")
	}
	if !replHandleFailed(h) || !strings.Contains(replHandleFailMsg(h), "暂缓") {
		t.Fatalf("应按暂缓语义失败收口: failed=%v msg=%q", replHandleFailed(h), replHandleFailMsg(h))
	}
	if pending.calls == 0 {
		t.Fatal("待恢复重验未执行")
	}
	if row := replLiveRowAt(t, fx, finalRel); row.ID != victimId || row.DeletedAt != 0 {
		t.Fatalf("受害者应原样保留，实际 %+v", row)
	}
}

// TestCommitWindowResumeShapeAsks 恢复下载补查重（阶段1手记 §8.4）：恢复链直接 isReplace
// 进入提交窗（不经过下载前查重）时，锁内重验兜底识别新增冲突并弹窗——恢复下载不得绕过
// 提交前重验
func TestCommitWindowResumeShapeAsks(t *testing.T) {
	db := openReplBaselineDB(t)
	fx := newReplRoutingEnv(t, db)
	workId := int64(605)
	siteWorkId := replSiteWorkId(workId)
	seedReplVictimWork(t, fx, workId, siteWorkId, "old-image")

	h, cancel := newConfirmHandle()
	defer cancel()
	h.resumeFlag = true // 恢复信号在位（resume 链形态）
	sess := newReplSession(t, fx, 1, siteWorkId, replDupResult(duplicate.DuplicateHitConflict, workId,
		[]string{entity.StoreTypeImage}), h)
	sess.deps.CommitLocks = newWindowCountingLocks()
	sess.isReplace = true // resume 链形态：未走下载前查重直接置替换
	sess.workId = workId

	if !sess.enterCommitWindow() {
		t.Fatalf("恢复形态的替换答复应放行: failed=%v(%s)", replHandleFailed(h), replHandleFailMsg(h))
	}
	defer sess.exitCommitWindow()
	if h.confirmCalls != 1 {
		t.Fatalf("恢复链新增冲突应经提交窗重验弹窗，实际 %d 次", h.confirmCalls)
	}
}

// TestCommitWindowWorkDeletedFails 替换目标作品在等待期间被删除：锁内活性重验识别 Miss，
// 受控失败收口（不以已删除 ID 继续挂载或静默复活，§4.2）
func TestCommitWindowWorkDeletedFails(t *testing.T) {
	db := openReplBaselineDB(t)
	fx := newReplRoutingEnv(t, db)
	workId := int64(606)
	siteWorkId := replSiteWorkId(workId)
	seedReplVictimWork(t, fx, workId, siteWorkId, "old-image")

	h, cancel := newConfirmHandle()
	defer cancel()
	sess := newReplSession(t, fx, 1, siteWorkId, replDupResult(duplicate.DuplicateMiss, 0, nil), h)
	sess.deps.CommitLocks = newWindowCountingLocks()
	sess.isReplace = true
	sess.workId = workId

	if sess.enterCommitWindow() {
		t.Fatal("作品已删除应受控失败")
	}
	if !replHandleFailed(h) || !strings.Contains(replHandleFailMsg(h), "已删除") {
		t.Fatalf("应按作品已删除失败收口: failed=%v msg=%q", replHandleFailed(h), replHandleFailMsg(h))
	}
}

// TestCommitWindowForeignPathOccupationRejected 跨作品同路径占用识别（计划 §4.2：相同路径
// 不同作品按真实占用拒绝越权覆盖）：目标路径上除本作品受害者外的他方活行在提交序列占用
// 核查点显式拒绝（持久层同路径活行复用会把他方行改写并越权挂载），他方行原样保留
func TestCommitWindowForeignPathOccupationRejected(t *testing.T) {
	db := openReplBaselineDB(t)
	fx := newReplRoutingEnv(t, db)
	workId := int64(607)
	siteWorkId := replSiteWorkId(workId)
	// 他方活行占用本作品的派生目标路径（历史导入散落等非常规形态：本作品无任何活行，
	// 目标路径被其他资源的活行占据——路径部分唯一索引下「受害者之外的活行」只有此形态）
	finalRel := replFinalRel(siteWorkId, "image_000.png")
	foreignId := int64(607001)
	if err := fx.db.Exec("INSERT INTO persistent_store (id, create_time, update_time, deleted_at, file_path, file_name, completed_at) VALUES (?, 0, 0, 0, ?, 'foreign.png', 1)",
		foreignId, finalRel).Error; err != nil {
		t.Fatalf("铺他方活行失败: %v", err)
	}

	h, cancel := newConfirmHandle()
	defer cancel()
	sess := newReplSession(t, fx, 1, siteWorkId, replDupResult(duplicate.DuplicateHitNoConflict, workId, nil), h)
	sess.deps.CommitLocks = newWindowCountingLocks()
	sess.isReplace = true
	sess.workId = workId
	sess.streams = []*streamController{
		newReplReadyStream(t, fx, 1, entity.StoreTypeImage, entity.GenerationDownloaded, finalRel, []byte("new"), false),
	}

	if !sess.enterCommitWindow() {
		t.Fatalf("无冲突应放行进入提交: failed=%v(%s)", replHandleFailed(h), replHandleFailMsg(h))
	}
	defer sess.exitCommitWindow()
	if err := sess.commitStaged(); err == nil || !strings.Contains(err.Error(), "越权") {
		t.Fatalf("跨作品同路径占用应显式拒绝，实际 err=%v", err)
	}
	// 他方活行原样保留（不覆盖、不改写——保留现场供既有冲突处理）
	if n := liveRowCountInDir(t, fx, replDirRel(siteWorkId)); n != 1 {
		t.Fatalf("他方活行应原样保留（目录内唯一活行），实际 %d", n)
	}
	if row := replLiveRowAt(t, fx, finalRel); row.ID != foreignId {
		t.Fatalf("他方活行应原样保留，实际 id=%d", row.ID)
	}
}
