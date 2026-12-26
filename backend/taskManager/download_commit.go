package taskManager

// 下载提交记录在任务控制面的两个消费面：执行入口的保护判定（未收口记录阻断关联任务）
// 与叶终态的核对落库（带执行编号、同事务删除已提交记录）。具体数据层在 downloadCommit。

import (
	"context"

	"github.com/library-squirrel/backend/downloadCommit"
)

// DownloadCommitCommits 下载提交记录的保护判定与叶终态写入（downloadCommit.Service 实现）
type DownloadCommitCommits interface {
	// CheckExecutionAllowed 叶任务存在未收口提交记录时返回可判定错误（ErrTaskProtected
	// / ErrProtectionUncertain），nil=允许执行
	CheckExecutionAllowed(ctx context.Context, taskID int64) error
	// CommitTaskTerminal 单事务核对执行编号并写叶终态、删除对应已提交记录
	CommitTaskTerminal(ctx context.Context, p downloadCommit.TerminalParams) error
}
