package entity

import (
	"errors"

	"github.com/library-squirrel/backend/base/model"
)

// ResourceMutationKind 资源变更业务操作类型（恢复记录的业务侧分类；开放枚举，
// 新入口接入时扩充取值并同步 Validate）
type ResourceMutationKind string

// KindStoreSoftDelete store 软删操作（persistentStore.DeleteWithBackup 链：移文件入
// backup + 软删行 + 行内 backup_id 写入的业务操作所有权记录）
const KindStoreSoftDelete ResourceMutationKind = "store_soft_delete"

// Validate 业务操作类型合法性判定：空串或未定义取值拒绝（登记必填，不给默认值）
func (k ResourceMutationKind) Validate() error {
	switch k {
	case KindStoreSoftDelete:
		return nil
	case "":
		return ErrResourceMutationKindUndeclared
	default:
		return ErrResourceMutationKindInvalid
	}
}

// ResourceMutationStage 资源变更操作阶段（跨崩溃状态机的判读基准，对应计划 §6.1 五态：
// 尚未产生副作用 / 文件已移动 / 已完成业务提交 / 正在补偿 / 不确定待核验）
type ResourceMutationStage string

const (
	// StageMutationIntent 已登记操作意图，破坏性动作（文件移动/新文件落位）未发生
	StageMutationIntent ResourceMutationStage = "intent"
	// StageMutationPlacing 文件移动/落位进行中
	StageMutationPlacing ResourceMutationStage = "placing"
	// StageMutationPlaced 文件已移动且备份清单已提交（资源行软删更新未完成）
	StageMutationPlaced ResourceMutationStage = "placed"
	// StageMutationCommitted 业务事务已提交（committed_at 与最终业务更新同事务写入）
	StageMutationCommitted ResourceMutationStage = "committed"
	// StageMutationCompensating 正在补偿（明确失败，复原/清理进行中）
	StageMutationCompensating ResourceMutationStage = "compensating"
	// StageMutationDone 已收口（成功终态或失败终态——失败终态保留 fail_reason 供诊断）
	StageMutationDone ResourceMutationStage = "done"
	// StageMutationVerifyPending 不确定待核验（无法证明归属/意图不明）：保留现场、备份与
	// 记录待决，启动恢复逐次重判
	StageMutationVerifyPending ResourceMutationStage = "verify_pending"
)

// Validate 阶段取值合法性判定
func (s ResourceMutationStage) Validate() error {
	switch s {
	case StageMutationIntent, StageMutationPlacing, StageMutationPlaced, StageMutationCommitted,
		StageMutationCompensating, StageMutationDone, StageMutationVerifyPending:
		return nil
	case "":
		return ErrResourceMutationStageUndeclared
	default:
		return ErrResourceMutationStageInvalid
	}
}

// IsTerminal 终态判定：committed（业务已提交，引用保护由业务行 backup_id 承接）与
// done（已收口）不再参与恢复与引用投影
func (s ResourceMutationStage) IsTerminal() bool {
	return s == StageMutationCommitted || s == StageMutationDone
}

// 枚举校验错误（与入库撤回处置声明同型：登记面必填无默认）
var (
	ErrResourceMutationKindUndeclared  = errors.New("资源变更操作类型未声明")
	ErrResourceMutationKindInvalid     = errors.New("资源变更操作类型非法")
	ErrResourceMutationStageUndeclared = errors.New("资源变更操作阶段未声明")
	ErrResourceMutationStageInvalid    = errors.New("资源变更操作阶段非法")
)

// ResourceMutationJournal 资源变更业务操作恢复记录（联合治理方案 §6.1/阶段1设计手记 §3）：
// 业务侧最小所有权记录，把 backup 恢复账本（文件侧）与 store_ingest_journal（入库侧）的
// 操作所有权及业务提交结果连起来。任何旧资源移走或新文件落位之前可靠持久化；committed_at
// 与最终业务更新同一事务写入，置位即「业务事务已成功」。
// 无外键（避免 FK 表重建批次牵连）、无软删列（账本行以终态收口，不做业务软删）；
// 受害者/确认集等集合列为 JSON 数组文本（规范化排序），身份三列由持有作品身份的调用方填写
// （store 级操作留空——恢复期保护身份以文件路径与行 ID 为准）
type ResourceMutationJournal struct {
	*model.BaseEntity
	// OpID 稳定唯一操作标识（业务生成，重试沿用原标识；同时是 backup 恢复账本文件名，
	// 字符集受账本文件名安全约束约束）
	OpID string `gorm:"column:op_id;not null;uniqueIndex:idx_resource_mutation_journal_op_id" json:"opId"`
	// Kind 业务操作类型（ResourceMutationKind）
	Kind string `gorm:"column:kind;not null" json:"kind"`
	// Workdir 登记时的库根（恢复只处理匹配行，不匹配行保留待对应库根恢复）
	Workdir string `gorm:"column:workdir;not null" json:"workdir"`
	// SiteKey / SiteWorkID / WorkID 作品身份三列（复合键 + 行 ID；store 级操作留空/0）
	SiteKey    string `gorm:"column:site_key;not null;default:''" json:"siteKey"`
	SiteWorkID string `gorm:"column:site_work_id;not null;default:''" json:"siteWorkId"`
	WorkID     int64  `gorm:"column:work_id;not null;default:0" json:"workId"`
	// VictimStoreIds 计划软删的 store 行 ID 集（JSON 数组，规范化排序）
	VictimStoreIds string `gorm:"column:victim_store_ids;not null;default:'[]'" json:"victimStoreIds"`
	// VictimBackupIds 计划软删行的既有备份引用集（JSON 数组；本阶段 L 单 store 操作恒空）
	VictimBackupIds string `gorm:"column:victim_backup_ids;not null;default:'[]'" json:"victimBackupIds"`
	// VictimFilePaths 受害行文件路径集（relPath 域正斜杠；JSON 数组，规范化排序）
	VictimFilePaths string `gorm:"column:victim_file_paths;not null;default:'[]'" json:"victimFilePaths"`
	// ConfirmedBackupIds 已确认归属本操作的备份清单行 ID 集（JSON 数组；非终态记录的确认集
	// 即治理引用保护的投影面）
	ConfirmedBackupIds string `gorm:"column:confirmed_backup_ids;not null;default:'[]'" json:"confirmedBackupIds"`
	// IntentIds 关联的入库登记行（store_ingest_journal）ID 集（JSON 数组；启动恢复据此
	// 跳过通用 RecoverIngest 对已关联登记的撤回）
	IntentIds string `gorm:"column:intent_ids;not null;default:'[]'" json:"intentIds"`
	// CreatedStoreIds 本操作实际建行 ID 集（JSON 数组；K 入库链用，L 软删恒空）
	CreatedStoreIds string `gorm:"column:created_store_ids;not null;default:'[]'" json:"createdStoreIds"`
	// Stage 当前阶段（ResourceMutationStage）
	Stage string `gorm:"column:stage;not null" json:"stage"`
	// FailReason 失败原因（进入失败/待决路径时写入；收口后保留供诊断，空串=无失败标记）
	FailReason string `gorm:"column:fail_reason;not null;default:''" json:"failReason"`
	// CommittedAt 业务提交标记（毫秒时间戳；0=业务事务未提交）——与最终业务更新同事务写入
	CommittedAt int64 `gorm:"column:committed_at;not null;default:0" json:"committedAt"`
}

func (ResourceMutationJournal) TableName() string {
	return "resource_mutation_journal"
}

func NewResourceMutationJournal() *ResourceMutationJournal {
	return &ResourceMutationJournal{
		BaseEntity: &model.BaseEntity{},
	}
}
