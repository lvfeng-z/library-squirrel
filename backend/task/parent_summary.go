package task

// ParentTaskSummary 是根据子任务汇总的父任务显示状态。
type ParentTaskSummary struct {
	ID       int64          `json:"id"`
	Status   TaskStatusEnum `json:"status"`
	Total    int64          `json:"total"`
	Finished int64          `json:"finished"`
}

// ChildTaskCounts 汇总执行中的子任务或持久化子任务。跳过执行的子任务保留其执行前的状态。
type ChildTaskCounts struct {
	total, finished, failed              int64
	hasProcessing, hasWaiting, hasPaused bool
}

func (c *ChildTaskCounts) Add(status TaskStatusEnum, count int64) {
	c.total += count
	switch status {
	case TaskStatusFinished:
		c.finished += count
	case TaskStatusFailed:
		c.failed += count
	case TaskStatusProcessing, TaskStatusPausing, TaskStatusStopping, TaskStatusWaitingForInput:
		c.hasProcessing = true
	case TaskStatusWaiting:
		c.hasWaiting = true
	case TaskStatusPaused:
		c.hasPaused = true
	}
}

func (c ChildTaskCounts) Summary(id int64) ParentTaskSummary {
	summary := ParentTaskSummary{ID: id, Total: c.total, Finished: c.finished}
	switch {
	case c.hasProcessing:
		summary.Status = TaskStatusProcessing
	case c.hasWaiting:
		summary.Status = TaskStatusWaiting
	case c.hasPaused:
		summary.Status = TaskStatusPaused
	case c.total > 0 && c.finished == c.total:
		summary.Status = TaskStatusFinished
	case c.total > 0 && c.failed == c.total:
		summary.Status = TaskStatusFailed
	case c.finished > 0:
		summary.Status = TaskStatusPartlyFinished
	default:
		summary.Status = TaskStatusCreated
	}
	return summary
}
