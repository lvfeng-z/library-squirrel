package downloadCommit

// 启动恢复：在既有备份认领 → 入库恢复 → 备份账本收敛 → 业务操作记录收口之后执行。
//   - 关联备份操作：先把本轮关联的操作记录转入补偿（PreparePendingCompensation，须在
//     resourceMutation.ResolvePendingOperations 之前调用），由既有复原协议恢复旧文件；
//   - 待提交且确认业务事务未提交：关联操作全部收口、入库意图全部撤回后，写本轮中断失败
//     终态并同事务销记；若登记后尚无正式改动，直接结束本轮；
//   - 已提交但叶终态未落库：保护新文件，按本轮目标终态补写并同事务销记；
//   - 任一环节失败：保留记录、备份与文件，记录转 failed 并继续受保护，下次启动重试。

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/library-squirrel/backend/base/logger"
	"github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/database"

	"gorm.io/gorm"
)

// InterruptedBeforeCommitMessage 待提交记录补偿完成后写入叶任务的失败原因
const InterruptedBeforeCommitMessage = "任务在提交前中断，未写入本轮结果，请重试"

// IngestAborter 入库登记行撤回能力（persistentStore.Service 实现）
type IngestAborter interface {
	AbortIngest(ctx context.Context, intentIDs []int64) error
}

// MutationRecovery 替换备份操作记录的补偿协作（resourceMutation.JournalService 实现）
type MutationRecovery interface {
	// PrepareCommitCompensation 把指定操作记录转入 compensating（待复原），随后由既有
	// ResolvePendingOperations 按复原协议收口；记录缺失/已提交/已收口时返回错误。
	PrepareCommitCompensation(ctx context.Context, opIDs []string) error
	// PrepareCommitCompensationForPendingRecord 同转入补偿，但接受 committed 阶段的替换
	// 操作（下载提交记录仍 pending：整笔业务事务未提交，局部软删提交不构成最终业务标记）。
	PrepareCommitCompensationForPendingRecord(ctx context.Context, opIDs []string) error
	// OperationStage 查询操作记录当前阶段（found=false 表示记录不存在）
	OperationStage(ctx context.Context, opID string) (stage string, found bool, err error)
}

// RecoveryReport 一轮启动恢复的结果
type RecoveryReport struct {
	Scanned       int
	Closed        int
	Failed        int
	FailedTaskIDs []int64
}

// PreparePendingCompensation 在既有备份账本收敛之后、ResolvePendingOperations 之前调用：
//   - 把未提交记录关联的替换备份操作转入补偿，防止通用恢复把尚未提交的软删前向收口；
//   - 随后按登记声明撤回本记录关联的入库意图（cp-replprot1/cp-res1 缺口修复）：placed 点
//     强杀后新落位文件仍占用受害者目标路径，「目标位空闲才复原」协议会因目标被占用转
//     verify_pending 且跨重启不收敛——必须先撤回新文件（可续传轨退回暂存）再由复原协议
//     恢复旧文件（计划 §5「待提交：按原登记撤回新文件、恢复旧文件及挂载」）。
//
// 单条记录失败不影响其余记录（记录保留，下次启动重试）；返回已准备好的记录数与首个错误。
func (s *Service) PreparePendingCompensation(ctx context.Context) (int, error) {
	workDir := s.getWorkDir()
	if workDir == "" {
		return 0, nil
	}
	rows, err := s.repo.ListAll(ctx)
	if err != nil {
		return 0, fmt.Errorf("查询下载提交记录失败: %w", err)
	}
	prepared := 0
	var firstErr error
	for _, rec := range rows {
		if rec.Workdir != workDir || rec.CommittedAt > 0 {
			continue
		}
		act, err := s.prepareOnePendingRecord(ctx, rec)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if act {
			prepared++
		}
	}
	return prepared, firstErr
}

// prepareOnePendingRecord 单条待提交记录的补偿准备：关联替换备份操作转入 compensating +
// 按登记声明撤回关联入库意图（新落位文件退回暂存/丢弃，为「目标位空闲才复原」腾出目标位）。
// 返回是否执行了准备动作（转补偿或撤回意图）；错误=本条无法准备（记录保留继续保护）
func (s *Service) prepareOnePendingRecord(ctx context.Context, rec *entity.DownloadCommitJournal) (bool, error) {
	act := false
	ops, perr := parseStringListStrict(rec.BackupOperationIDs)
	if perr != nil {
		err := fmt.Errorf("任务 %d 备份操作标识不可读: %w", rec.TaskID, perr)
		s.markRecoveryFailed(ctx, rec, err, rec.RecoveryAttempts)
		return false, err
	}
	if len(ops) > 0 {
		if s.mutationRecovery == nil {
			err := fmt.Errorf("任务 %d 关联了替换备份操作但补偿协作能力未装配", rec.TaskID)
			s.markRecoveryFailed(ctx, rec, err, rec.RecoveryAttempts)
			return false, err
		}
		// 尚未创建操作记录的标识视为文件移动从未开始（操作记录在移动前持久化）：无需补偿，
		// 不阻断本轮收口（Attach 后、persistentStore 建记录前崩溃的自动恢复）。
		kept := make([]string, 0, len(ops))
		var lookupErr error
		for _, op := range ops {
			_, found, stageErr := s.mutationRecovery.OperationStage(ctx, op)
			if stageErr != nil {
				lookupErr = fmt.Errorf("查询关联替换操作 %s 阶段失败: %w", op, stageErr)
				break
			}
			if !found {
				logger.Log.Infow("下载提交待提交记录关联的替换操作记录尚未创建（旧文件未移动），视为无需补偿",
					"taskId", rec.TaskID, "opId", op)
				continue
			}
			kept = append(kept, op)
		}
		if lookupErr != nil {
			s.markRecoveryFailed(ctx, rec, lookupErr, rec.RecoveryAttempts)
			return false, fmt.Errorf("任务 %d: %w", rec.TaskID, lookupErr)
		}
		if len(kept) > 0 {
			if err := s.mutationRecovery.PrepareCommitCompensationForPendingRecord(ctx, kept); err != nil {
				s.markRecoveryFailed(ctx, rec, err, rec.RecoveryAttempts)
				logger.Log.Warnw("下载提交记录关联的替换备份操作转入补偿失败（保留待下次启动重试）",
					"taskId", rec.TaskID, "executionId", rec.ExecutionID, "error", err)
				return false, fmt.Errorf("任务 %d: %w", rec.TaskID, err)
			}
			act = true
		}
	}
	// 撤回本记录关联的入库意图（新落位文件按登记声明退回暂存/丢弃）：placed 点强杀后新文件
	// 仍占用受害者目标路径，不先撤回则复原协议「目标位空闲才复原」转 verify_pending 跨重启
	// 不收敛（计划 §5「待提交：按原登记撤回新文件、恢复旧文件及挂载」）。意图不存在（未登记/
	// 已撤回/已消费）时幂等无操作
	intents, ierr := parseIntentIDs(rec.IngestIntentIDs)
	if ierr != nil {
		err := fmt.Errorf("任务 %d: %w", rec.TaskID, ierr)
		s.markRecoveryFailed(ctx, rec, err, rec.RecoveryAttempts)
		return false, err
	}
	if len(intents) > 0 {
		if s.ingestAborter == nil {
			err := fmt.Errorf("任务 %d 关联入库意图但撤回能力未装配", rec.TaskID)
			s.markRecoveryFailed(ctx, rec, err, rec.RecoveryAttempts)
			return false, err
		}
		if err := s.ingestAborter.AbortIngest(ctx, intents); err != nil {
			s.markRecoveryFailed(ctx, rec, err, rec.RecoveryAttempts)
			logger.Log.Warnw("下载提交待提交记录关联的入库意图撤回失败（保留待下次启动重试）",
				"taskId", rec.TaskID, "executionId", rec.ExecutionID, "error", err)
			return false, fmt.Errorf("任务 %d 撤回关联入库意图失败: %w", rec.TaskID, err)
		}
		act = true
	}
	return act, nil
}

// RecoverStartup 启动恢复入口（在既有备份认领、入库恢复、备份账本收敛与业务操作记录
// 收口之后调用；此时本函数的补偿动作依赖的原始协议均已收敛）。逐记录独立收口，单条
// 失败不阻断其余；重复执行幂等。
func (s *Service) RecoverStartup(ctx context.Context) (RecoveryReport, error) {
	var report RecoveryReport
	workDir := s.getWorkDir()
	if workDir == "" {
		return report, nil
	}
	// 阶段4 验收 A11 注入（仅 LIBSQ_TEST_FAULT=commit_query_fail_once 生效，一次性）：
	// 记录清单查询失败——整轮恢复跳过，记录保留、继续保护，下次启动重试。
	if commitQueryFaultTake() {
		logger.Log.Warnw("[DownloadCommit] 注入命中：启动恢复记录查询失败（记录保留待下次启动重试）",
			"point", commitQueryFailOnce)
		return report, fmt.Errorf("注入：查询下载提交记录失败")
	}
	rows, err := s.repo.ListAll(ctx)
	if err != nil {
		return report, fmt.Errorf("查询下载提交记录失败: %w", err)
	}
	for _, listed := range rows {
		if listed.Workdir != workDir {
			continue
		}
		report.Scanned++
		if err := s.recoverOne(ctx, listed.ExecutionID); err != nil {
			report.Failed++
			report.FailedTaskIDs = append(report.FailedTaskIDs, listed.TaskID)
			logger.Log.Warnw("下载提交记录恢复失败（记录、备份与文件保留，继续受保护）",
				"taskId", listed.TaskID, "executionId", listed.ExecutionID, "error", err)
			continue
		}
		report.Closed++
	}
	s.refreshProtection(ctx)
	return report, nil
}

// recoverOne 按执行编号重新读取并处置一条记录（重新读取避免使用过期列表快照）。
func (s *Service) recoverOne(ctx context.Context, executionID string) error {
	rec, err := s.repo.GetByExecutionID(ctx, executionID)
	if err != nil {
		if errors.Is(err, ErrRecordNotFound) {
			return nil // 已被收口（重复恢复幂等）
		}
		return err
	}
	if err := ValidateExecutionID(rec.ExecutionID); err != nil {
		return err
	}
	if rec.TaskID <= 0 {
		return errors.New("下载提交记录缺少叶任务 ID")
	}
	state := entity.DownloadCommitState(rec.State)
	if err := state.Validate(); err != nil {
		return err
	}
	if state == entity.DownloadCommitCommitted && rec.CommittedAt == 0 {
		return errors.New("下载提交记录状态为已提交但缺少提交标记")
	}
	paths, perr := parseStringListStrict(rec.ProtectPaths)
	if perr != nil {
		return fmt.Errorf("保护路径不可读: %w", perr)
	}

	// 恢复与执行共用同一互斥顺序（作品复合键 + 文件键）；启动早期无并发执行方，注入互斥时仍取得凭据。
	guard, gerr := s.AcquireRecoveryScope(ctx, rec.TaskID, paths...)
	if gerr != nil {
		return gerr
	}
	defer releaseGuard(guard)

	// 持锁后重新读取（可能已被并发恢复收口）
	rec, err = s.repo.GetByExecutionID(ctx, executionID)
	if err != nil {
		if errors.Is(err, ErrRecordNotFound) {
			return nil
		}
		return err
	}

	attempts := rec.RecoveryAttempts + 1
	ok, err := s.repo.conditionalUpdate(ctx, rec.TaskID, rec.ExecutionID, allStates(), map[string]any{
		"state":             string(entity.DownloadCommitRecovering),
		"recovery_attempts": attempts,
		"fail_reason":       "",
	})
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w（任务 %d 执行 %s 状态变化）", ErrExecutionMismatch, rec.TaskID, rec.ExecutionID)
	}
	rec.RecoveryAttempts = attempts
	rec.State = string(entity.DownloadCommitRecovering)

	if rec.CommittedAt > 0 {
		err = s.finalizeCommitted(ctx, rec)
	} else {
		err = s.finalizePending(ctx, rec)
	}
	if err != nil {
		s.markRecoveryFailed(ctx, rec, err, attempts)
		return err
	}
	logger.Log.Infow("下载提交记录恢复收口", "taskId", rec.TaskID, "executionId", rec.ExecutionID,
		"committed", rec.CommittedAt > 0, "attempts", attempts)
	return nil
}

// finalizePending 待提交记录的收口：先确认关联替换操作已由既有协议恢复到 done、撤回
// 全部入库意图，再在单事务内写本轮中断失败终态并销记。登记后尚无正式改动时同样走此路径
// （无关联集合，直接销记）。
func (s *Service) finalizePending(ctx context.Context, rec *entity.DownloadCommitJournal) error {
	ops, err := parseStringListStrict(rec.BackupOperationIDs)
	if err != nil {
		return fmt.Errorf("备份操作标识不可读: %w", err)
	}
	for _, op := range ops {
		if s.mutationRecovery == nil {
			return fmt.Errorf("任务 %d 关联替换备份操作但补偿协作能力未装配", rec.TaskID)
		}
		stage, found, err := s.mutationRecovery.OperationStage(ctx, op)
		if err != nil {
			return fmt.Errorf("查询关联替换操作 %s 阶段失败: %w", op, err)
		}
		if !found {
			// 操作记录在旧文件移动前才创建；缺失意味着该操作的移动从未开始，无需补偿。
			logger.Log.Infow("下载提交待提交记录关联的替换操作记录不存在（移动未开始），跳过", "taskId", rec.TaskID, "opId", op)
			continue
		}
		if stage != string(entity.StageMutationDone) {
			return fmt.Errorf("关联替换操作 %s 尚未收口（阶段 %s），旧文件未确认恢复", op, stage)
		}
	}
	intents, err := parseIntentIDs(rec.IngestIntentIDs)
	if err != nil {
		return err
	}
	if len(intents) > 0 {
		if s.ingestAborter == nil {
			return fmt.Errorf("任务 %d 关联入库意图但撤回能力未装配", rec.TaskID)
		}
		if err := s.ingestAborter.AbortIngest(ctx, intents); err != nil {
			return fmt.Errorf("撤回关联入库意图失败: %w", err)
		}
	}
	return database.WithTransactionContext(ctx, s.repo.DB(), func(tx *gorm.DB) error {
		tx = tx.WithContext(ctx)
		// 任务行已被删除时无终态可写（补偿已完成，仍销记）；写入失败由事务整体回滚。
		if _, err := updateTaskTerminal(tx, rec.TaskID, 7, InterruptedBeforeCommitMessage); err != nil {
			return err
		}
		return deleteCommitRecordTx(tx, rec)
	})
}

// finalizeCommitted 已提交记录的收口：按本轮目标终态补写叶任务并同事务销记；
// 目标为 0（纯信息原有跳过收口语义）时不改任务行，只销记。新文件与挂载保持不动。
func (s *Service) finalizeCommitted(ctx context.Context, rec *entity.DownloadCommitJournal) error {
	if err := validateTargetStatus(rec.TargetStatus); err != nil {
		return err
	}
	if err := database.WithTransactionContext(ctx, s.repo.DB(), func(tx *gorm.DB) error {
		tx = tx.WithContext(ctx)
		if rec.TargetStatus != 0 {
			if _, err := updateTaskTerminal(tx, rec.TaskID, rec.TargetStatus, rec.TargetError); err != nil {
				return err
			}
		}
		return deleteCommitRecordTx(tx, rec)
	}); err != nil {
		return err
	}
	// 提交后、叶终态落库前崩溃会跳过下载执行面的完整度重算；恢复补写终态后补做该遗漏收尾
	// （幂等重算只按活 store 行计数，不触文件/挂载）。纯信息记录没有资源 ID，直接跳过。
	if rec.ResourceID.Valid && rec.ResourceID.Int64 > 0 && s.resourceCompleter != nil {
		s.resourceCompleter.RecomputeResourceComplete(ctx, rec.ResourceID.Int64)
	}
	return nil
}

// deleteCommitRecordTx 按 ID + 执行编号条件销记一行，未命中即失败（由事务整体回滚）
func deleteCommitRecordTx(tx *gorm.DB, rec *entity.DownloadCommitJournal) error {
	res := tx.Where("id = ? AND execution_id = ?", rec.ID, rec.ExecutionID).Delete(&entity.DownloadCommitJournal{})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected != 1 {
		return fmt.Errorf("%w（任务 %d 执行 %s 销记未命中）", ErrExecutionMismatch, rec.TaskID, rec.ExecutionID)
	}
	return nil
}

// markRecoveryFailed 恢复失败：记录保留并转 failed（仍受保护），写入可读原因与尝试次数。
func (s *Service) markRecoveryFailed(ctx context.Context, rec *entity.DownloadCommitJournal, cause error, attempts int) {
	reason := strings.TrimSpace(cause.Error())
	if len([]rune(reason)) > 500 {
		reason = string([]rune(reason)[:500])
	}
	ok, err := s.repo.conditionalUpdate(ctx, rec.TaskID, rec.ExecutionID, allStates(), map[string]any{
		"state":             string(entity.DownloadCommitFailed),
		"fail_reason":       reason,
		"recovery_attempts": attempts,
	})
	if err != nil {
		logger.Log.Warnw("写入下载提交记录恢复失败原因失败（记录保留待下次启动重试）",
			"taskId", rec.TaskID, "executionId", rec.ExecutionID, "error", err)
		return
	}
	if !ok {
		logger.Log.Warnw("写入下载提交记录恢复失败原因未命中（记录可能已被收口）",
			"taskId", rec.TaskID, "executionId", rec.ExecutionID)
	}
}

func parseIntentIDs(raw string) ([]int64, error) {
	list, err := parseStringListStrict(raw)
	if err != nil {
		return nil, fmt.Errorf("入库登记行 ID 不可读: %w", err)
	}
	out := make([]int64, 0, len(list))
	for _, s := range list {
		id, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
		if err != nil || id <= 0 {
			return nil, fmt.Errorf("入库登记行 ID 非法: %q", s)
		}
		out = append(out, id)
	}
	return out, nil
}
