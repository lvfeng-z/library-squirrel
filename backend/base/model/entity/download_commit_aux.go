package entity

import "github.com/library-squirrel/backend/base/model"

// DownloadCommitOutbox 提交后待发事件（与业务事务同登记，独立于提交记录/终态销记保留）。
// 稳定事件键唯一：按执行编号+事件类型+对象标识生成；接收端在同一业务事务里以唯一键去重，
// 允许投递后标记删除前崩溃导致的重复投递只产生一次业务效果。
type DownloadCommitOutbox struct {
	*model.BaseEntity
	EventKey    string `gorm:"column:event_key;not null;uniqueIndex:idx_download_commit_outbox_event_key" json:"eventKey"`
	ExecutionID string `gorm:"column:execution_id;not null" json:"executionId"`
	TaskID      int64  `gorm:"column:task_id;not null" json:"taskId"`
	EventType   string `gorm:"column:event_type;not null" json:"eventType"`
	SubjectID   int64  `gorm:"column:subject_id;not null" json:"subjectId"`
	Payload     string `gorm:"column:payload" json:"payload"`
	Attempts    int    `gorm:"column:attempts;not null;default:0" json:"attempts"`
	LastError   string `gorm:"column:last_error;not null;default:''" json:"lastError"`
}

// TableName 指定表名
func (DownloadCommitOutbox) TableName() string { return "download_commit_outbox" }

// NewDownloadCommitOutbox 创建待发事件行
func NewDownloadCommitOutbox() *DownloadCommitOutbox {
	return &DownloadCommitOutbox{BaseEntity: &model.BaseEntity{}}
}

// DownloadCommitCleanup 暂存清理凭据（清理失败后持久留据，恢复启动时幂等重试，成功后删除）。
// 独立于提交记录与任务行保留：任务终态销记记录后若暂存放不下仍可继续收敛。
type DownloadCommitCleanup struct {
	*model.BaseEntity
	TaskID      int64  `gorm:"column:task_id;not null;uniqueIndex:idx_download_commit_cleanup_task_id" json:"taskId"`
	Workdir     string `gorm:"column:workdir;not null" json:"workdir"`
	StagingPath string `gorm:"column:staging_path;not null" json:"stagingPath"`
	Cause       string `gorm:"column:cause;not null;default:''" json:"cause"`
	Attempts    int    `gorm:"column:attempts;not null;default:0" json:"attempts"`
	LastError   string `gorm:"column:last_error;not null;default:''" json:"lastError"`
}

// TableName 指定表名
func (DownloadCommitCleanup) TableName() string { return "download_commit_cleanup" }

// NewDownloadCommitCleanup 创建暂存清理凭据行
func NewDownloadCommitCleanup() *DownloadCommitCleanup {
	return &DownloadCommitCleanup{BaseEntity: &model.BaseEntity{}}
}

// JournalEventDedupe 记账事件接收端去重键：与账行写入同一事务，唯一键冲突即视为重复投递
// 不再产生业务效果（journal_entry 自身按游标追加，重复投递由本表唯一约束拦截）。
type JournalEventDedupe struct {
	*model.BaseEntity
	EventKey  string `gorm:"column:event_key;not null;uniqueIndex:idx_journal_event_dedupe_event_key" json:"eventKey"`
	JournalID int64  `gorm:"column:journal_id;not null;default:0" json:"journalId"`
}

// TableName 指定表名
func (JournalEventDedupe) TableName() string { return "journal_event_dedupe" }

// NewJournalEventDedupe 创建记账事件去重行
func NewJournalEventDedupe() *JournalEventDedupe {
	return &JournalEventDedupe{BaseEntity: &model.BaseEntity{}}
}
