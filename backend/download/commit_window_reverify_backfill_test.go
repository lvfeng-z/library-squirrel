package download

// 阶段4 第四轮缺口回归（replace-reverify4 缺口 2，A13）：提交窗重验侧的替换授权必须回填
// 会话替换位（workId/isReplace），使提交走替换链——不回填时窗口授权的替换按新建链路落位，
// 被同路径占用核查以「跨作品同路径越权」拒绝（该侧「替换」操作不可达）。

import (
	"context"
	"testing"

	"github.com/library-squirrel/backend/duplicate"
)

// TestCommitWindowReverifyReplaceBackfillsSessionReplaceBits 提交窗锁内重验发现新增冲突 →
// 用户答复替换 → 会话替换位回填（workId=冲突作品、isReplace=true），重验放行并按冲突作品
// 预读受害者（文件互斥含受害者路径）；目标旧 store 行保持活行（软删在提交序列，窗口不动）
func TestCommitWindowReverifyReplaceBackfillsSessionReplaceBits(t *testing.T) {
	db := openReplBaselineDB(t)
	fx := newReplRoutingEnv(t, db)
	workId := int64(603)
	siteWorkId := replSiteWorkId(workId)
	_, _, victimRel := seedReplVictimWork(t, fx, workId, siteWorkId, "old-image")

	// 无既有授权记忆（下载前查重未命中、提交窗内他方新增目标的形态）：首次重验必弹窗
	h, cancel := newConfirmHandle()
	defer cancel()
	sess := newReplSession(t, fx, 1, siteWorkId, replDupResult(duplicate.DuplicateHitConflict, workId,
		[]string{"image"}), h)
	locks := newWindowCountingLocks()
	sess.deps.CommitLocks = locks
	// 会话初始为新建形态（workId=taskId 初值、isReplace=false）——缺口现场
	if sess.isReplace || sess.workId == workId {
		t.Fatalf("前置应为新会话形态: isReplace=%v workId=%d want!=%d", sess.isReplace, sess.workId, workId)
	}

	if !sess.enterCommitWindow() {
		t.Fatalf("窗口重验授权替换后应放行: windowExit=%v failed=%v(%s)", sess.windowExit,
			replHandleFailed(h), replHandleFailMsg(h))
	}
	defer sess.exitCommitWindow()

	if h.confirmCalls != 1 {
		t.Fatalf("新增冲突应恰弹窗一次，实际 %d 次", h.confirmCalls)
	}
	if !sess.isReplace || sess.workId != workId {
		t.Fatalf("替换答复后应回填会话替换位（缺口 2）: isReplace=%v workId=%d want=%d",
			sess.isReplace, sess.workId, workId)
	}
	if len(sess.commitVictimPaths) != 1 || sess.commitVictimPaths[0] != victimRel {
		t.Fatalf("回填后应按冲突作品预读受害者（文件互斥含受害者路径）: %v", sess.commitVictimPaths)
	}
	if sess.commitWorkGuard == nil {
		t.Fatal("放行后应持有提交窗互斥")
	}
	if locks.liveWindows() != 1 {
		t.Fatalf("提交窗应恰一处在持: live=%d", locks.liveWindows())
	}
	// 窗口阶段零资源库变更：受害者行仍活（软删在提交序列）
	if found, deleted, _, _, err := fx.ps.DeletedStoreRowState(context.Background(), victimStoreOf(t, fx, victimRel)); err != nil || !found || deleted {
		t.Fatalf("窗口阶段不得软删受害者: found=%v deleted=%v err=%v", found, deleted, err)
	}
}

// victimStoreOf 按最终 relPath 查受害者 store 行 ID（测试断言辅助）
func victimStoreOf(t *testing.T, fx *replRoutingEnv, relPath string) int64 {
	t.Helper()
	row, err := fx.psRepo.GetByFilePath(context.Background(), relPath)
	if err != nil || row == nil {
		t.Fatalf("查询受害者行失败: %v", err)
	}
	return row.GetID()
}
