package task

// ParentTaskSummary 是根据子任务汇总的父任务显示状态。
type ParentTaskSummary struct {
	ID       int64          `json:"id"`
	Status   TaskStatusEnum `json:"status"`
	Total    int64          `json:"total"`
	Finished int64          `json:"finished"`
}

// ChildTaskCounts 汇总执行中的子任务或持久化子任务。跳过执行的子任务保留其执行前的状态。
// 运行中/等待/暂停各记数量，使父任务可在子任务逐条状态迁移时增量更新计数而不必重扫全部子任务。
type ChildTaskCounts struct {
	total, finished, failed int64
	processing              int64
	waiting                 int64
	paused                  int64
}

// Add 按状态加入 count 个子任务。
func (c *ChildTaskCounts) Add(status TaskStatusEnum, count int64) {
	c.total += count
	switch status {
	case TaskStatusFinished:
		c.finished += count
	case TaskStatusFailed:
		c.failed += count
	case TaskStatusProcessing, TaskStatusPausing, TaskStatusStopping, TaskStatusWaitingForInput:
		c.processing += count
	case TaskStatusWaiting:
		c.waiting += count
	case TaskStatusPaused:
		c.paused += count
	}
}

// Remove 按状态移出 count 个子任务，用于子任务成员替换或状态迁移时的先减后加。
func (c *ChildTaskCounts) Remove(status TaskStatusEnum, count int64) {
	c.total -= count
	switch status {
	case TaskStatusFinished:
		c.finished -= count
	case TaskStatusFailed:
		c.failed -= count
	case TaskStatusProcessing, TaskStatusPausing, TaskStatusStopping, TaskStatusWaitingForInput:
		c.processing -= count
	case TaskStatusWaiting:
		c.waiting -= count
	case TaskStatusPaused:
		c.paused -= count
	}
}

// Transition 把 count 个子任务从 from 状态迁到 to 状态（count 为迁移的子任务数）。
func (c *ChildTaskCounts) Transition(from, to TaskStatusEnum, count int64) {
	c.Remove(from, count)
	c.Add(to, count)
}

// Summary 按固定优先级汇总父任务状态与完成数。
func (c ChildTaskCounts) Summary(id int64) ParentTaskSummary {
	summary := ParentTaskSummary{ID: id, Total: c.total, Finished: c.finished}
	switch {
	case c.processing > 0:
		summary.Status = TaskStatusProcessing
	case c.waiting > 0:
		summary.Status = TaskStatusWaiting
	case c.paused > 0:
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
