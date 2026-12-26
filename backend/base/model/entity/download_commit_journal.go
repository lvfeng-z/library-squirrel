package entity

import (
	"database/sql"
	"errors"

	"github.com/library-squirrel/backend/base/model"
)

// DownloadCommitState 下载提交记录的持久状态（叶任务执行编号隔离的判读基准）。
// 记录本身以删除销记，不作业务软删：
//   - pending：已登记，业务事务尚未提交，需要按登记补偿并撤销本轮；
//   - committed：业务事务已提交（CommittedAt 已写入），只待补写叶终态；
//   - recovering：启动恢复已取得本轮处置权，正在补偿或补写终态；
//   - failed：最近一次恢复失败，记录、备份与文件继续受保护，下次启动重试。
type DownloadCommitState string

const (
	DownloadCommitPending    DownloadCommitState = "pending"
	DownloadCommitCommitted  DownloadCommitState = "committed"
	DownloadCommitRecovering DownloadCommitState = "recovering"
	DownloadCommitFailed     DownloadCommitState = "failed"
)

// Validate 状态取值合法性判定
func (s DownloadCommitState) Validate() error {
	switch s {
	case DownloadCommitPending, DownloadCommitCommitted, DownloadCommitRecovering, DownloadCommitFailed:
		return nil
	case "":
		return ErrDownloadCommitStateUndeclared
	default:
		return ErrDownloadCommitStateInvalid
	}
}

// DownloadCommitMode 本轮提交覆盖的执行模式（纯作品信息、纯资源、混合）
type DownloadCommitMode string

const (
	DownloadCommitModeWorkInfoOnly DownloadCommitMode = "work_info_only"
	DownloadCommitModeResourceOnly DownloadCommitMode = "resource_only"
	DownloadCommitModeMixed        DownloadCommitMode = "mixed"
)

// Validate 模式取值合法性判定（登记必填，不给默认值）
func (m DownloadCommitMode) Validate() error {
	switch m {
	case DownloadCommitModeWorkInfoOnly, DownloadCommitModeResourceOnly, DownloadCommitModeMixed:
		return nil
	case "":
		return ErrDownloadCommitModeUndeclared
	default:
		return ErrDownloadCommitModeInvalid
	}
}

// DownloadCommitPhase 记录所处阶段（诊断与保护范围判断用；恢复按 State 与 CommittedAt 分流）
type DownloadCommitPhase string

const (
	DownloadCommitPhaseRegistered   DownloadCommitPhase = "registered"
	DownloadCommitPhaseBackupLinked DownloadCommitPhase = "backup_linked"
	DownloadCommitPhaseIngestLinked DownloadCommitPhase = "ingest_linked"
	DownloadCommitPhaseCommitted    DownloadCommitPhase = "committed"
)

// Validate 阶段取值合法性判定
func (p DownloadCommitPhase) Validate() error {
	switch p {
	case DownloadCommitPhaseRegistered, DownloadCommitPhaseBackupLinked, DownloadCommitPhaseIngestLinked, DownloadCommitPhaseCommitted:
		return nil
	case "":
		return ErrDownloadCommitPhaseUndeclared
	default:
		return ErrDownloadCommitPhaseInvalid
	}
}

// 枚举校验错误
var (
	ErrDownloadCommitStateUndeclared = errors.New("下载提交记录状态未声明")
	ErrDownloadCommitStateInvalid    = errors.New("下载提交记录状态非法")
	ErrDownloadCommitModeUndeclared  = errors.New("下载提交记录执行模式未声明")
	ErrDownloadCommitModeInvalid     = errors.New("下载提交记录执行模式非法")
	ErrDownloadCommitPhaseUndeclared = errors.New("下载提交记录阶段未声明")
	ErrDownloadCommitPhaseInvalid    = errors.New("下载提交记录阶段非法")
)

// DownloadCommitJournal 下载提交记录（叶任务一轮正式执行的提交账本）：
// 取得提交权后、首次软删或文件变更前登记 pending；业务事务内按任务 ID、执行编号与
// pending 状态条件更新为 committed 并写入实际作品/资源与目标终态；叶终态落库时同事务
// 核对执行编号并删除对应记录。执行编号每轮正式执行唯一，暂停恢复沿用同一编号。
// 无外键（记录必须在任务行被删除后仍可识别保护范围）、无软删列（销记即物理删除）。
// 关联集合列为 JSON 数组文本（规范化排序）；ProtectPaths 为相对库根的正斜杠路径。
type DownloadCommitJournal struct {
	*model.BaseEntity
	// ExecutionID 本轮执行编号（全局唯一，随机 UUID）
	ExecutionID string `gorm:"column:execution_id;not null;uniqueIndex:idx_download_commit_execution_id" json:"executionId"`
	// TaskID 叶任务 ID（唯一：同一叶任务至多一条未处理记录，禁止覆盖）
	TaskID int64 `gorm:"column:task_id;not null;uniqueIndex:idx_download_commit_task_id" json:"taskId"`
	// Workdir 登记时的库根（恢复只处理匹配行，不匹配行保留待对应库根恢复）
	Workdir string `gorm:"column:workdir;not null" json:"workdir"`
	// SiteKey / SiteWorkID 站点作品复合键
	SiteKey    string `gorm:"column:site_key;not null" json:"siteKey"`
	SiteWorkID string `gorm:"column:site_work_id;not null" json:"siteWorkId"`
	// Mode 本轮执行模式（DownloadCommitMode）
	Mode string `gorm:"column:mode;not null" json:"mode"`
	// Phase 当前阶段（DownloadCommitPhase）
	Phase string `gorm:"column:phase;not null" json:"phase"`
	// State 当前状态（DownloadCommitState）
	State string `gorm:"column:state;not null" json:"state"`
	// TargetWorkID 原目标作品 ID（查重命中/替换目标；新建为 0）
	TargetWorkID int64 `gorm:"column:target_work_id;not null;default:0" json:"targetWorkId"`
	// BackupOperationIDs 关联的替换备份操作标识集（resource_mutation_journal.op_id；JSON 数组）
	BackupOperationIDs string `gorm:"column:backup_operation_ids;not null;default:'[]'" json:"backupOperationIds"`
	// IngestIntentIDs 关联的入库登记行 ID 集（store_ingest_journal.id；JSON 数组）
	IngestIntentIDs string `gorm:"column:ingest_intent_ids;not null;default:'[]'" json:"ingestIntentIds"`
	// ProtectPaths 关联文件保护范围（相对库根的正斜杠路径；JSON 数组，规范化排序）
	ProtectPaths string `gorm:"column:protect_paths;not null;default:'[]'" json:"protectPaths"`
	// ActualWorkID 业务事务提交的实际作品 ID（committed 后写入）
	ActualWorkID int64 `gorm:"column:actual_work_id;not null;default:0" json:"actualWorkId"`
	// ResourceID 业务事务提交的实际资源 ID（可空）
	ResourceID sql.NullInt64 `gorm:"column:resource_id" json:"resourceId"`
	// TargetStatus 本轮目标叶终态（task.TaskStatusEnum 数值；0=沿用跳过收口不写任务行）
	TargetStatus int `gorm:"column:target_status;not null;default:0" json:"targetStatus"`
	// TargetError 目标终态的错误信息
	TargetError string `gorm:"column:target_error;not null;default:''" json:"targetError"`
	// FailReason 最近一次恢复失败原因（空串=无失败标记）
	FailReason string `gorm:"column:fail_reason;not null;default:''" json:"failReason"`
	// RecoveryAttempts 已尝试的恢复次数
	RecoveryAttempts int `gorm:"column:recovery_attempts;not null;default:0" json:"recoveryAttempts"`
	// CommittedAt 业务提交标记（毫秒时间戳；0=业务事务未提交）——与最终业务更新同事务写入
	CommittedAt int64 `gorm:"column:committed_at;not null;default:0" json:"committedAt"`
}

// TableName 指定表名
func (DownloadCommitJournal) TableName() string {
	return "download_commit_journal"
}

// NewDownloadCommitJournal 创建下载提交记录
func NewDownloadCommitJournal() *DownloadCommitJournal {
	return &DownloadCommitJournal{
		BaseEntity: &model.BaseEntity{},
	}
}
