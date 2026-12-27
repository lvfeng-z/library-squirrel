package resourceMutation_test

// 停止窗口孤儿作品行治理阶段 4 第四轮缺口回归（cp-oldmoved1 / cp-replprot1 / cp-res1）：
//   - 替换链「旧文件移走后」强杀：补偿复原旧文件后，仍按本操作备份保持软删的受害行必须
//     随文件一并复活（「行+账+文件」同生共死），备份清单行随行内引用解除后可消费删除；
//   - 替换链「新文件落位后」强杀：待提交记录的补偿准备必须先按登记声明撤回关联入库意图
//     （新落位文件退回暂存），「目标位空闲才复原」协议才能收敛，不再跨重启循环在
//     verify_pending。
// 启动顺序与生产 app.go 同构：LoadProtection → ClaimPendingOperationBackups →
// PreparePendingCompensation → ResolvePendingOperations → RecoverStartup。

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/downloadCommit"
	"github.com/library-squirrel/backend/persistentStore"
	"github.com/library-squirrel/backend/storeRegistry"
)

// dcRecoveryStoreRegOnce store/work 白名单注册进程级一次（生产由装配期注册；测试二进制内
// 共享——入库意图登记的路径闸门按生产口径运行）
var dcRecoveryStoreRegOnce sync.Once

func registerDCRecoveryStoreDir(t *testing.T) {
	t.Helper()
	dcRecoveryStoreRegOnce.Do(func() {
		if err := storeRegistry.Register(storeRegistry.StoreDir{Path: "store/work", Owner: "phase4-dc-recovery-test"}); err != nil {
			t.Fatalf("注册 store/work 白名单失败: %v", err)
		}
	})
}

// seedCommittedSoftDelete 铺「软删已提交、备份已移动」的替换现场：受害行按本操作备份软删
// （deleted_at>0、backup_id 指向清单行），操作记录 committed（业务提交标记已落、整笔事务未提交）
func seedCommittedSoftDelete(t *testing.T, f *journalFixture, opID, relPath, oldContent string) (int64, int64) {
	t.Helper()
	storeID, absPath := f.seedStoreRow(t, []byte(oldContent), relPath)
	manifestID := f.realMoveWithOperation(t, opID, absPath)
	f.assertFileGone(t, relPath)
	if rows, err := f.psRepo.SoftDeleteWithBackupRows(context.Background(), storeID, manifestID); err != nil || rows != 1 {
		t.Fatalf("软删受害行失败: rows=%d err=%v", rows, err)
	}
	f.insertJournalRow(t, opID, entity.StageMutationCommitted, storeID, relPath, f.workDir, nil, "", 1700000000001)
	return storeID, manifestID
}

// runStartupRecoveryChain 按生产启动顺序执行恢复链，返回 PreparePendingCompensation 与
// ResolvePendingOperations 的计数
func runStartupRecoveryChain(t *testing.T, f *journalFixture, dc *downloadCommit.Service) (prepared int, closed int) {
	t.Helper()
	ctx := context.Background()
	if _, err := dc.LoadProtection(ctx); err != nil {
		t.Fatalf("加载保护范围失败: %v", err)
	}
	if _, err := f.journal.ClaimPendingOperationBackups(ctx); err != nil {
		t.Fatalf("认领备份失败: %v", err)
	}
	prepared, err := dc.PreparePendingCompensation(ctx)
	if err != nil {
		t.Fatalf("补偿准备失败: prepared=%d err=%v", prepared, err)
	}
	closed, err = f.journal.ResolvePendingOperations(ctx)
	if err != nil {
		t.Fatalf("操作记录收口失败: closed=%d err=%v", closed, err)
	}
	return prepared, closed
}

// assertTaskInterrupted 断言任务行已写中断失败终态且提交记录已销记（幂等重跑无副作用）
func assertTaskInterrupted(t *testing.T, f *journalFixture, dc *downloadCommit.Service, taskID int64, execID string) {
	t.Helper()
	ctx := context.Background()
	if _, err := dc.RecoverStartup(ctx); err != nil {
		t.Fatalf("提交记录启动恢复失败: %v", err)
	}
	var got struct {
		Status       int
		ErrorMessage sql.NullString
	}
	if err := f.db.Raw("SELECT status, error_message FROM task WHERE id = ?", taskID).Scan(&got).Error; err != nil {
		t.Fatalf("查询任务行失败: %v", err)
	}
	if got.Status != 7 || got.ErrorMessage.String != downloadCommit.InterruptedBeforeCommitMessage {
		t.Fatalf("待提交轮次应写中断失败终态，实际 %+v", got)
	}
	if _, err := downloadCommit.NewRepository(f.db).GetByTaskID(ctx, taskID); !errors.Is(err, downloadCommit.ErrRecordNotFound) {
		t.Fatalf("收口后提交记录应删除: %v", err)
	}
}

// TestOldMovedCompensationRevivesVictimRow（cp-oldmoved1）：旧文件移走后强杀——补偿复原
// 旧文件回源位的同时复活软删受害行（deleted_at=0、backup_id 清空），备份清单行随后可消费
// 删除；提交记录销记、任务写中断失败终态；重复恢复幂等
func TestOldMovedCompensationRevivesVictimRow(t *testing.T) {
	f := newJournalFixture(t)
	ctx := context.Background()
	const relPath = "store/work/oldmoved/v.mp4"
	storeID, manifestID := seedCommittedSoftDelete(t, f, "op-oldmoved", relPath, "old-generation")

	taskRow := entity.NewTask()
	taskRow.SetID(871)
	taskRow.TaskName = sqlNullString("旧移走强杀任务")
	if err := f.db.Create(taskRow).Error; err != nil {
		t.Fatalf("播种任务行失败: %v", err)
	}
	dc := downloadCommit.NewService(downloadCommit.NewRepository(f.db), func() string { return f.workDir })
	dc.SetMutationRecovery(f.journal)
	const execID = "exec-oldmoved"
	if _, err := dc.Register(ctx, downloadCommit.RegisterParams{
		ExecutionID: execID, TaskID: 871, SiteKey: "test-site", SiteWorkID: "sw871",
		Mode: entity.DownloadCommitModeMixed, ProtectPaths: []string{relPath},
	}); err != nil {
		t.Fatalf("登记下载提交记录失败: %v", err)
	}
	if err := dc.AttachBackupOperations(ctx, 871, execID, []string{"op-oldmoved"}, []string{relPath}); err != nil {
		t.Fatalf("关联替换操作失败: %v", err)
	}

	prepared, closed := runStartupRecoveryChain(t, f, dc)
	if prepared != 1 || closed != 1 {
		t.Fatalf("补偿准备与收口应各 1 条: prepared=%d closed=%d", prepared, closed)
	}
	// 文件已复原回源位
	f.assertFileAt(t, relPath, "old-generation")
	// 受害行已随文件复活（deleted_at=0、backup_id 清空）
	found, deleted, rowBackupID, rowPath, err := f.psSvc.DeletedStoreRowState(ctx, storeID)
	if err != nil || !found || deleted || rowBackupID != 0 || rowPath != relPath {
		t.Fatalf("受害行应已复活为活行: found=%v deleted=%v backup=%d path=%q err=%v", found, deleted, rowBackupID, rowPath, err)
	}
	// 备份清单行已消费删除（行内引用解除后外键不再牵连）
	if f.manifestRow(t, manifestID) != nil {
		t.Fatalf("复原后备份清单行应被消费删除")
	}
	if row := f.journalRow(t, "op-oldmoved"); row.Stage != string(entity.StageMutationDone) {
		t.Fatalf("操作记录应为 done，实际 %s", row.Stage)
	}
	assertTaskInterrupted(t, f, dc, 871, execID)

	// 重复恢复幂等：无待决记录、无重复收口
	if prepared2, closed2 := runStartupRecoveryChain(t, f, dc); prepared2 != 0 || closed2 != 0 {
		t.Fatalf("二次恢复应零准备零收口: prepared=%d closed=%d", prepared2, closed2)
	}
}

// TestPlacedReplaceCompensationConverges（cp-replprot1/cp-res1）：新文件落位后强杀——补偿
// 准备先按登记声明撤回关联入库意图（新落位文件退回暂存），受害者目标位腾空后复原协议收敛：
// 旧文件复原、受害行复活、备份消费、提交记录销记、任务中断终态；跨重启重复恢复幂等收敛
func TestPlacedReplaceCompensationConverges(t *testing.T) {
	registerDCRecoveryStoreDir(t)
	f := newJournalFixture(t)
	ctx := context.Background()
	const relPath = "store/work/placedrepl/v.mp4"
	const stagingRel = "staging/download/872/v.mp4"
	storeID, manifestID := seedCommittedSoftDelete(t, f, "op-placedrepl", relPath, "old-generation")

	taskRow := entity.NewTask()
	taskRow.SetID(872)
	taskRow.TaskName = sqlNullString("落位强杀任务")
	if err := f.db.Create(taskRow).Error; err != nil {
		t.Fatalf("播种任务行失败: %v", err)
	}
	dc := downloadCommit.NewService(downloadCommit.NewRepository(f.db), func() string { return f.workDir })
	dc.SetMutationRecovery(f.journal)
	dc.SetIngestAborter(f.psSvc)
	const execID = "exec-placedrepl"
	if _, err := dc.Register(ctx, downloadCommit.RegisterParams{
		ExecutionID: execID, TaskID: 872, SiteKey: "test-site", SiteWorkID: "sw872",
		Mode: entity.DownloadCommitModeMixed, ProtectPaths: []string{relPath, stagingRel},
	}); err != nil {
		t.Fatalf("登记下载提交记录失败: %v", err)
	}
	if err := dc.AttachBackupOperations(ctx, 872, execID, []string{"op-placedrepl"}, []string{relPath}); err != nil {
		t.Fatalf("关联替换操作失败: %v", err)
	}
	// 新落位文件（未提交轮次）占用受害者目标路径 + 已登记入库意图（可续传轨退回暂存声明）
	absFinal := filepath.Join(f.workDir, filepath.FromSlash(relPath))
	if err := os.WriteFile(absFinal, []byte("new-generation"), 0o644); err != nil {
		t.Fatalf("写新落位文件失败: %v", err)
	}
	intentIDs, err := f.psSvc.PrepareIngest(ctx, []persistentStore.IngestItem{{
		FilePath: relPath, StagingPath: stagingRel, AbortAction: entity.AbortActionReturnToStaging,
	}})
	if err != nil || len(intentIDs) != 1 {
		t.Fatalf("登记入库意图失败: ids=%v err=%v", intentIDs, err)
	}
	if err := dc.AttachIngestIntents(ctx, 872, execID, intentIDs, []string{relPath, stagingRel}); err != nil {
		t.Fatalf("关联入库意图失败: %v", err)
	}

	prepared, closed := runStartupRecoveryChain(t, f, dc)
	if prepared != 1 || closed != 1 {
		t.Fatalf("补偿准备与收口应各 1 条: prepared=%d closed=%d", prepared, closed)
	}
	// 新落位文件已按声明退回暂存（本轮可续传进度保留）；目标位腾空后旧文件已复原回源位
	//（复原协议收敛，不再 verify_pending 循环）
	f.assertFileAt(t, stagingRel, "new-generation")
	f.assertFileAt(t, relPath, "old-generation")
	// 受害行复活、备份消费
	found, deleted, rowBackupID, rowPath, err := f.psSvc.DeletedStoreRowState(ctx, storeID)
	if err != nil || !found || deleted || rowBackupID != 0 || rowPath != relPath {
		t.Fatalf("受害行应已复活为活行: found=%v deleted=%v backup=%d path=%q err=%v", found, deleted, rowBackupID, rowPath, err)
	}
	if f.manifestRow(t, manifestID) != nil {
		t.Fatalf("复原后备份清单行应被消费删除")
	}
	if row := f.journalRow(t, "op-placedrepl"); row.Stage != string(entity.StageMutationDone) {
		t.Fatalf("操作记录应为 done，实际 %s（缺口 4：verify_pending 跨重启不收敛）", row.Stage)
	}
	assertTaskInterrupted(t, f, dc, 872, execID)

	// 跨重启重复恢复幂等收敛（第二次启动同判据）
	if prepared2, closed2 := runStartupRecoveryChain(t, f, dc); prepared2 != 0 || closed2 != 0 {
		t.Fatalf("二次恢复应零准备零收口: prepared=%d closed=%d", prepared2, closed2)
	}
	if _, err := dc.RecoverStartup(ctx); err != nil {
		t.Fatalf("二次提交记录恢复失败: %v", err)
	}
}
