package downloadCommit

// 暂存清理凭据：提交成功/停止/跳过后的暂存清理失败持久留据（独立于提交记录与任务行），
// 每次启动按库根幂等重试，成功后删除凭据；受下载提交保护的路径/任务暂缓清理。

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/library-squirrel/backend/base/logger"
	"github.com/library-squirrel/backend/base/model/entity"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// removeStagingPath 暂存清理入口（测试可注入失败；生产 os.RemoveAll）
var removeStagingPath = os.RemoveAll

// CleanupReport 一轮暂存清理凭据重试结果
type CleanupReport struct {
	Scanned  int
	Cleaned  int
	Failed   int
	Deferred int
}

// EnqueueStagingCleanup 登记/更新一条暂存清理凭据（任务唯一）。stagingRel 为库根相对路径
// （relPath 域正斜杠），只接受下载暂存属主根下的路径。
func (s *Service) EnqueueStagingCleanup(ctx context.Context, taskID int64, stagingRel, cause string) error {
	if taskID <= 0 {
		return fmt.Errorf("暂存清理凭据任务 ID 非法(%d)", taskID)
	}
	clean := path.Clean(strings.TrimSpace(stagingRel))
	if !strings.HasPrefix(clean, "staging/download/") {
		return fmt.Errorf("暂存清理凭据路径不在下载暂存根下: %q", stagingRel)
	}
	workDir := s.getWorkDir()
	if workDir == "" {
		return fmt.Errorf("暂存清理凭据登记失败：工作目录未配置")
	}
	row := entity.NewDownloadCommitCleanup()
	row.TaskID = taskID
	row.Workdir = workDir
	row.StagingPath = clean
	row.Cause = cause
	row.LastError = cause
	return s.repo.DB().WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "task_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"workdir", "staging_path", "cause", "last_error"}),
	}).Create(row).Error
}

// RetryStagingCleanups 启动恢复时重放暂存清理凭据（幂等：成功后删除凭据，失败递增尝试次数
// 并保留）。任务仍受下载提交保护或路径落在保护范围时暂缓；保护范围不确定时全部暂缓。
func (s *Service) RetryStagingCleanups(ctx context.Context) CleanupReport {
	var report CleanupReport
	workDir := s.getWorkDir()
	if workDir == "" {
		return report
	}
	var rows []*entity.DownloadCommitCleanup
	if err := s.repo.DB().WithContext(ctx).Where("workdir = ?", workDir).Order("id ASC").Find(&rows).Error; err != nil {
		logger.Log.Warnw("读取暂存清理凭据失败（下次启动重试）", "error", err)
		report.Failed++
		return report
	}
	p := s.Protection()
	for _, row := range rows {
		report.Scanned++
		if p.Global || s.TaskProtected(row.TaskID) || s.PathProtected(row.StagingPath) {
			report.Deferred++
			continue
		}
		abs := filepath.Join(workDir, filepath.FromSlash(row.StagingPath))
		err := removeStagingPath(abs)
		if err == nil {
			if _, statErr := os.Stat(abs); statErr == nil {
				err = fmt.Errorf("暂存目录仍存在")
			} else if !os.IsNotExist(statErr) {
				err = statErr
			}
		}
		if err != nil {
			report.Failed++
			logger.Log.Warnw("暂存清理凭据重试失败（凭据保留，下次启动再试）",
				"taskId", row.TaskID, "stagingPath", row.StagingPath, "error", err)
			_ = s.repo.DB().WithContext(ctx).Model(&entity.DownloadCommitCleanup{}).Where("id = ?", row.ID).
				Updates(map[string]any{
					"attempts":   gorm.Expr("attempts + 1"),
					"last_error": truncateError(err.Error()),
				}).Error
			continue
		}
		if derr := s.repo.DB().WithContext(ctx).Where("id = ?", row.ID).
			Delete(&entity.DownloadCommitCleanup{}).Error; derr != nil {
			report.Failed++
			continue
		}
		report.Cleaned++
	}
	return report
}
