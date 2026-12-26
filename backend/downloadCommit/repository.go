package downloadCommit

// download_commit_journal 的仓储：按任务/执行编号读取与条件更新。所有条件写都以
// 「task_id + execution_id + 状态」为守卫，旧执行的迟到写回命中零行即被拒绝。

import (
	"context"
	"errors"
	"fmt"

	"github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/database"
	"github.com/library-squirrel/backend/util"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ErrRecordNotFound 叶任务当前没有未处理的下载提交记录
var ErrRecordNotFound = errors.New("下载提交记录不存在")

// Repository 下载提交记录仓储
type Repository struct {
	*database.BaseRepository[entity.DownloadCommitJournal]
}

// NewRepository 创建下载提交记录仓储
func NewRepository(db *gorm.DB) *Repository {
	return &Repository{BaseRepository: database.NewBaseRepository[entity.DownloadCommitJournal](db)}
}

// DB 返回底层连接（服务层事务与跨表终态落库使用）
func (r *Repository) DB() *gorm.DB { return r.GORM() }

// dbFromCtx 事务感知的 GORM 实例
func (r *Repository) dbFromCtx(ctx context.Context) *gorm.DB {
	return database.DBFromContext(ctx, r.GORM())
}

// ListAll 列出全部记录（启动加载保护范围与恢复用）
func (r *Repository) ListAll(ctx context.Context) ([]*entity.DownloadCommitJournal, error) {
	return r.List(ctx, &database.QueryOption{})
}

// GetByTaskID 按叶任务 ID 取记录（无命中返回 ErrRecordNotFound）
func (r *Repository) GetByTaskID(ctx context.Context, taskID int64) (*entity.DownloadCommitJournal, error) {
	rows, err := r.List(ctx, &database.QueryOption{Limit: 1,
		Conditions: []clause.Expression{clause.Eq{Column: "task_id", Value: taskID}},
	})
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, ErrRecordNotFound
	}
	return rows[0], nil
}

// GetByExecutionID 按执行编号取记录（无命中返回 ErrRecordNotFound）
func (r *Repository) GetByExecutionID(ctx context.Context, executionID string) (*entity.DownloadCommitJournal, error) {
	rows, err := r.List(ctx, &database.QueryOption{Limit: 1,
		Conditions: []clause.Expression{clause.Eq{Column: "execution_id", Value: executionID}},
	})
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, ErrRecordNotFound
	}
	return rows[0], nil
}

// conditionalUpdate 以 task_id + execution_id + 允许状态集为条件更新，返回是否恰好命中一行
func (r *Repository) conditionalUpdate(ctx context.Context, taskID int64, executionID string, states []string, updates map[string]any) (bool, error) {
	if _, ok := updates["update_time"]; !ok {
		updates["update_time"] = util.GetCurrentTimestamp()
	}
	res := r.dbFromCtx(ctx).WithContext(ctx).Model(&entity.DownloadCommitJournal{}).
		Where("task_id = ? AND execution_id = ? AND state IN ?", taskID, executionID, states).
		Updates(updates)
	if res.Error != nil {
		return false, res.Error
	}
	if res.RowsAffected > 1 {
		return false, fmt.Errorf("下载提交记录条件更新命中 %d 行（唯一约束被破坏）", res.RowsAffected)
	}
	return res.RowsAffected == 1, nil
}

// deleteByExecution 按任务 ID 与执行编号删除记录，返回是否恰好命中一行
func (r *Repository) deleteByExecution(ctx context.Context, taskID int64, executionID string) (bool, error) {
	res := r.dbFromCtx(ctx).WithContext(ctx).
		Where("task_id = ? AND execution_id = ?", taskID, executionID).
		Delete(&entity.DownloadCommitJournal{})
	if res.Error != nil {
		return false, res.Error
	}
	return res.RowsAffected == 1, nil
}
