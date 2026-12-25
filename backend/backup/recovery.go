package backup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/library-squirrel/backend/base/logger"
	"github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/resourceMutation"
	"github.com/library-squirrel/backend/settings"
	"github.com/library-squirrel/backend/util"

	"gorm.io/gorm"
)

// 中断恢复状态机：按恢复账本所记阶段，对照文件实际状态与清单存在性幂等收敛崩溃现场。
// 核心纪律：无法证明路径上文件归属（身份核验不过）时保留文件与待决账本，不做猜测性删除；
// 清单已提交但调用方尚未写入业务引用的窗口，调用方可用已知操作标识认领同一备份；
// 仍处于恢复中的清单行排除在治理清理候选之外（见 pendingRecoveryManifestIDs）。
// 认领失败的可判定类型（ErrClaimOperationUnknown/ErrClaimOperationNotCommitted）定义在
// resourceMutation——消费方（操作记录收口）经 errors.Is 判定，不做错误文本匹配

// RecoverPendingOperations 启动恢复入口：逐条收敛 backup/recovery/ 下未决账本（幂等，可重复调用）。
// 工作目录未配置时跳过（账本按落位时的工作目录记录，未配置即无法定位）。
// 本方法只暴露能力、不自动触发，由应用装配在 fsmonitor/治理启动前调用
func (s *Service) RecoverPendingOperations(ctx context.Context) error {
	workDir := s.getWorkDir()
	if workDir == "" {
		return nil
	}
	journals, err := listJournals(workDir)
	if err != nil {
		return err
	}
	for _, j := range journals {
		// 一致态账本（清单已提交）：清单行在则保留待认领，清单行已被
		// 认领后清理/确认缺失删除时账本随之清扫
		if placementPhase(j.Phase) == phaseRecordCommitted {
			row, err := s.repo.GetById(ctx, j.ManifestID)
			if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				logger.Log.Warnw("恢复账本清扫查询清单行失败（保留账本）", "opId", j.OpID, "error", err)
				continue
			}
			if err == nil && row != nil {
				continue
			}
			_ = deleteJournal(workDir, j.OpID)
			continue
		}
		pending, err := s.resolveJournal(ctx, workDir, j)
		if err != nil {
			logger.Log.Warnw("备份落位恢复失败（保留待决现场）", "opId", j.OpID, "phase", j.Phase, "error", err)
			continue
		}
		if pending {
			logger.Log.Infow("备份落位现场无法证明归属，保留文件与待决账本", "opId", j.OpID, "phase", j.Phase, "sourcePath", j.SourcePath, "targetPath", j.TargetPath)
		}
	}
	return nil
}

// pendingRecoveryManifestIDs 仍处于恢复中的账本所涉清单行 ID。
// 治理正向清理候选（ListCreatedBefore）排除这些行，恢复未收敛前不受保留期清理
func (s *Service) pendingRecoveryManifestIDs() []int64 {
	workDir := s.getWorkDir()
	if workDir == "" {
		return nil
	}
	journals, err := listJournals(workDir)
	if err != nil {
		logger.Log.Warnw("恢复账本扫描失败（本轮不排除任何清单行）", "error", err)
		return nil
	}
	ids := make([]int64, 0, len(journals))
	for _, j := range journals {
		if j.ManifestID > 0 && placementPhase(j.Phase) != phaseRecordCommitted {
			ids = append(ids, j.ManifestID)
		}
	}
	return ids
}

// ClaimBackupByOperation 以已知操作标识认领同一备份（清单已提交但调用方尚未写入业务引用时，
// 调用方凭先前提供的操作标识找回同一清单行）。账本保留至清单行随治理清理或确认删除后清扫，
// 因此认领可跨进程重启重复执行
func (s *Service) ClaimBackupByOperation(ctx context.Context, opID string) (int64, error) {
	if err := validateOperationID(opID); err != nil {
		return 0, err
	}
	workDir := s.getWorkDir()
	if workDir == "" {
		return 0, fmt.Errorf("认领备份失败: %w", settings.ErrWorkDirNotConfigured)
	}
	j, err := loadJournal(workDir, opID)
	if err != nil {
		return 0, err
	}
	if j == nil {
		return 0, fmt.Errorf("%w: %s", resourceMutation.ErrClaimOperationUnknown, opID)
	}
	if placementPhase(j.Phase) != phaseRecordCommitted || j.ManifestID <= 0 {
		return 0, fmt.Errorf("%w: 操作 %s 当前阶段 %s", resourceMutation.ErrClaimOperationNotCommitted, opID, j.Phase)
	}
	row, err := s.repo.GetById(ctx, j.ManifestID)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return 0, fmt.Errorf("认领备份 %d 失败: %w", j.ManifestID, err)
	}
	if err != nil || row == nil {
		_ = deleteJournal(workDir, opID)
		return 0, fmt.Errorf("认领备份失败，操作 %s 对应的清单行已不存在", opID)
	}
	return row.GetID(), nil
}

// resolveJournal 收敛单条账本：返回 pending=true 表示现场无法证明归属、保留待决
func (s *Service) resolveJournal(ctx context.Context, workDir string, j *recoveryJournal) (bool, error) {
	switch j.Kind {
	case kindCopy:
		return s.resolveCopyJournal(ctx, workDir, j)
	case kindMove:
		return s.resolveMoveJournal(ctx, workDir, j)
	default:
		return true, nil
	}
}

// resolveCopyJournal 复制形态收敛：源文件全程未动，暂存与已发布副本皆可再生，可安全清理
func (s *Service) resolveCopyJournal(ctx context.Context, workDir string, j *recoveryJournal) (bool, error) {
	switch placementPhase(j.Phase) {
	case phasePlacePending, phaseStaged:
		// 暂存中/未创建即中断：源仍在，暂存副本直接废弃
		if j.TempPath != "" {
			_ = os.Remove(j.TempPath)
		}
		_ = deleteJournal(workDir, j.OpID)
		return false, nil
	case phasePublished:
		row, err := s.findRowByTargetPath(ctx, j)
		if err != nil {
			return true, err
		}
		if row != nil {
			// 清单已提交而账本阶段未及推进（崩溃窗口）：补记后按已提交收敛
			j.ManifestID = row.GetID()
			j.Phase = string(phaseRecordCommitted)
			_ = writeJournal(workDir, j)
			return false, nil
		}
		if fileExistsAt(j.TargetPath) {
			if !placedIdentityMatches(j, j.TargetPath) {
				// 目标被其他文件占用：不可清理，保留待决
				return true, nil
			}
			// 已发布但清单未提交：源文件仍在、备份可再生，清理副本收口为操作失败
			_ = os.Remove(j.TargetPath)
			_ = deleteJournal(workDir, j.OpID)
			return false, nil
		}
		// 已发布副本也消失：无可清理现场，账本收口
		_ = deleteJournal(workDir, j.OpID)
		return false, nil
	case phaseRecordCommitted:
		return false, nil
	default:
		return true, nil
	}
}

// resolveMoveJournal 移动形态收敛
func (s *Service) resolveMoveJournal(ctx context.Context, workDir string, j *recoveryJournal) (bool, error) {
	switch placementPhase(j.Phase) {
	case phasePlacePending:
		return s.resolveMovePlacePending(ctx, workDir, j)
	case phaseStaged:
		// 跨卷暂存中断：源仍在，暂存副本废弃即干净回滚
		if j.TempPath != "" {
			_ = os.Remove(j.TempPath)
		}
		_ = deleteJournal(workDir, j.OpID)
		return false, nil
	case phasePublished:
		return s.resolveMovePublished(ctx, workDir, j)
	case phaseSourceDeletePending:
		return s.resolveSourceDeletePending(ctx, workDir, j)
	case phaseRecordCommitted:
		return false, nil
	default:
		return true, nil
	}
}

// resolveMovePlacePending 收敛「账本已落、移动未确认完成」现场：移动可能发生在
// 阶段落账之前（崩溃窗口），按源与目标的实际状态判定
func (s *Service) resolveMovePlacePending(ctx context.Context, workDir string, j *recoveryJournal) (bool, error) {
	if fileExistsAt(j.SourcePath) {
		// 源仍在：核验身份后重执行同卷落位（跨卷场景源仍在、无数据风险，留待下次）
		if !sourceIdentityMatches(j, j.SourcePath) {
			// 源路径已被其他文件占用：不得移动他人文件，保留待决
			return true, nil
		}
		for attempt := 0; attempt < maxTargetNameRetries; attempt++ {
			err := moveNoReplace(j.SourcePath, j.TargetPath)
			if err == nil {
				j.Phase = string(phasePublished)
				_ = writeJournal(workDir, j)
				return s.resolveMovePublished(ctx, workDir, j)
			}
			if isTargetOccupiedErr(err) {
				// 换名候选同时避开清单占用键（与落位主流程同一口径）
				nextName := s.nextManifestFreeName(ctx, workDir, targetRelDir(workDir, j.TargetPath), filepath.Base(j.TargetPath))
				j.TargetPath = filepath.Join(filepath.Dir(j.TargetPath), nextName)
				_ = writeJournal(workDir, j)
				continue
			}
			if isCrossVolumeErr(err) {
				return true, nil
			}
			return true, fmt.Errorf("恢复重执行移动失败: %w", err)
		}
		return true, nil
	}
	// 源已不在：移动可能已完成（崩溃在阶段落账前），按目标实际状态判定
	if fileExistsAt(j.TargetPath) {
		if !placedIdentityMatches(j, j.TargetPath) {
			return true, nil
		}
		j.Phase = string(phasePublished)
		_ = writeJournal(workDir, j)
		return s.resolveMovePublished(ctx, workDir, j)
	}
	// 源与目标皆不在：无法证明文件去向，保留待决现场
	return true, nil
}

// resolveMovePublished 收敛「文件已发布、清单未确认」现场：清单在则补记提交；
// 清单不在时同卷移动优先恢复原路径（调用方视图为操作失败、文件应在源路径），
// 原路径被占用则前向补建清单行保留备份；跨卷移动源仍在，清理副本即干净回滚
func (s *Service) resolveMovePublished(ctx context.Context, workDir string, j *recoveryJournal) (bool, error) {
	row, err := s.findRowByTargetPath(ctx, j)
	if err != nil {
		return true, err
	}
	if row != nil {
		j.ManifestID = row.GetID()
		if j.CrossVolume {
			// 清单已提交而源删除未启动（崩溃窗口）：续行删源核验
			j.Phase = string(phaseRecordCommitted)
			_ = writeJournal(workDir, j)
			if delErr := s.deleteMovedSourceAfterCommit(workDir, j); delErr != nil {
				logger.Log.Warnw("恢复续行删源未完成（账本转待核验）", "opId", j.OpID, "error", delErr)
			}
			return false, nil
		}
		j.Phase = string(phaseRecordCommitted)
		_ = writeJournal(workDir, j)
		return false, nil
	}
	if !fileExistsAt(j.TargetPath) {
		// 清单与文件皆无：无法证明现场，保留待决
		return true, nil
	}
	if !placedIdentityMatches(j, j.TargetPath) {
		// 目标被其他文件占用：不可恢复、不可补建，保留待决
		return true, nil
	}
	if j.CrossVolume {
		// 跨卷移动源仍在：清理已发布副本，操作收口为失败（源文件完整保留）
		_ = os.Remove(j.TargetPath)
		_ = deleteJournal(workDir, j.OpID)
		return false, nil
	}
	if fileExistsAt(j.SourcePath) {
		// 原路径已被新文件占用：保留已移动文件，前向补建清单行以供恢复
		return s.forwardCompleteMove(ctx, workDir, j)
	}
	// 恢复原路径（禁止覆盖；占用竞态由原语拒绝后转前向补建）；源父目录可能已被
	// 清理，先确保存在
	if err := util.CreateDirIfNotExists(filepath.Dir(j.SourcePath)); err != nil {
		return true, fmt.Errorf("恢复原路径时创建源目录失败: %w", err)
	}
	release := s.suppressWithinWorkDir(j.SourcePath)
	errRestore := moveNoReplace(j.TargetPath, j.SourcePath)
	release()
	if errRestore == nil {
		_ = deleteJournal(workDir, j.OpID)
		return false, nil
	}
	if isTargetOccupiedErr(errRestore) {
		return s.forwardCompleteMove(ctx, workDir, j)
	}
	return true, fmt.Errorf("恢复原路径失败: %w", errRestore)
}

// forwardCompleteMove 前向补建清单行：文件已占用备份位且无法回源时，把已移动文件
// 登记为正式保管清单（无主态，随既有无引用保留期治理），账本转入已提交
func (s *Service) forwardCompleteMove(ctx context.Context, workDir string, j *recoveryJournal) (bool, error) {
	relPath, err := relSlashPath(j.Workdir, j.TargetPath)
	if err != nil {
		return true, err
	}
	row, err := s.createBackupRow(ctx, filepath.Base(j.TargetPath), relPath, j.Workdir)
	if err != nil {
		return true, err
	}
	j.ManifestID = row.GetID()
	j.Phase = string(phaseRecordCommitted)
	_ = writeJournal(workDir, j)
	return false, nil
}

// resolveSourceDeletePending 收敛跨卷「清单已提交、源删除待核验」现场：
// 源不在即完成；源在须身份与摘要双核验，证明确为原文件才删，否则停止删除保留现场
func (s *Service) resolveSourceDeletePending(ctx context.Context, workDir string, j *recoveryJournal) (bool, error) {
	if !fileExistsAt(j.SourcePath) {
		j.Phase = string(phaseRecordCommitted)
		_ = writeJournal(workDir, j)
		return false, nil
	}
	if !sourceIdentityMatches(j, j.SourcePath) {
		// 源路径已被其他文件占用：停止删除，保留备份与现场
		return true, nil
	}
	if j.SHA256 != "" {
		hash, err := fileHashSHA256(j.SourcePath)
		if err != nil {
			return true, fmt.Errorf("核验源文件内容失败: %w", err)
		}
		if hash != j.SHA256 {
			// 内容不符：无法证明源文件确为原文件，停止删除
			return true, nil
		}
	}
	release := s.suppressWithinWorkDir(j.SourcePath)
	rmErr := s.removeSource(j.SourcePath)
	release()
	if rmErr != nil && !os.IsNotExist(rmErr) {
		return true, fmt.Errorf("恢复删除源文件失败: %w", rmErr)
	}
	j.Phase = string(phaseRecordCommitted)
	_ = writeJournal(workDir, j)
	return false, nil
}

// findRowByTargetPath 按账本目标路径查清单行（账本所记工作目录基准）
func (s *Service) findRowByTargetPath(ctx context.Context, j *recoveryJournal) (*entity.Backup, error) {
	relPath, err := relSlashPath(j.Workdir, j.TargetPath)
	if err != nil {
		return nil, err
	}
	return s.repo.GetByFilePathInWorkDir(ctx, j.Workdir, relPath)
}
