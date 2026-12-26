package downloadCommit

// 下载提交记录（download_commit_journal）的业务数据层：登记、关联备份操作/入库意图/
// 文件保护范围、同事务提交标记、叶终态核对落库、启动保护范围加载与恢复。
// 取得提交权后、首次软删或文件变更前登记 pending；业务事务内条件更新 committed；
// 叶终态落库时同事务核对执行编号并删除记录。记录存在即保护：该叶任务不得重写或删除，
// 关联文件不得被清扫或覆盖。

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/library-squirrel/backend/base/logger"
	"github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/database"
	"github.com/library-squirrel/backend/resourceMutation"

	"gorm.io/gorm"
)

// 登记与状态守卫错误
var (
	// ErrRecordExists 叶任务已有未处理记录（禁止覆盖未处理记录）
	ErrRecordExists = errors.New("叶任务已有未处理的下载提交记录，禁止覆盖")
	// ErrExecutionMismatch 执行编号与记录不符（旧轮迟到写回被拒绝）
	ErrExecutionMismatch = errors.New("下载提交记录与执行编号不匹配")
	// ErrInvalidStateTransition 当前状态不允许该动作
	ErrInvalidStateTransition = errors.New("下载提交记录当前状态不允许该动作")
	// ErrCommitOutsideTransaction MarkCommitted 必须在调用方事务内执行（与业务更新同进退）
	ErrCommitOutsideTransaction = errors.New("MarkCommitted 须在调用方事务内调用（ctx 未携带事务）")
	// ErrTaskRowMissing 叶任务行不存在（终态写入回滚，记录保留）
	ErrTaskRowMissing = errors.New("任务行不存在，叶终态写入回滚")
	// ErrCommitNotCommitted 记录尚未标记业务提交，拒绝写叶终态
	ErrCommitNotCommitted = errors.New("下载提交记录尚未确认业务提交，拒绝写叶终态")
)

// 保护判定错误
var (
	// ErrTaskProtected 叶任务存在未完成的下载提交记录
	ErrTaskProtected = errors.New("任务存在未完成的下载提交记录，已阻止执行")
	// ErrPathProtected 文件位于未完成的下载提交保护范围
	ErrPathProtected = errors.New("文件位于下载提交保护范围，已阻止写入或清理")
	// ErrProtectionUncertain 保护范围无法确定（读取/解析失败），暂停受影响的写入与清扫
	ErrProtectionUncertain = errors.New("下载提交保护范围无法确定，已暂停写入与清扫")
)

// NewExecutionID 生成一轮正式执行的全局唯一编号（随机 UUID v4）
func NewExecutionID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// 加密随机源不可用属系统异常；仍给出不可碰撞的时间戳+随机段形式
		var fallback [12]byte
		_, _ = rand.Read(fallback[:])
		return fmt.Sprintf("%d-%s", time.Now().UnixNano(), hex.EncodeToString(fallback[:]))
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// ValidateExecutionID 校验执行编号形态：非空、长度受限、仅安全字符（不含路径片段）
func ValidateExecutionID(id string) error {
	if id == "" || len(id) > 128 {
		return fmt.Errorf("执行编号为空或超长: %q", id)
	}
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return fmt.Errorf("执行编号含非法字符: %q", id)
		}
	}
	return nil
}

// Service 下载提交记录服务
type Service struct {
	repo          *Repository
	workDirGetter func() string
	// protection 当前保护范围快照（启动加载 / 登记与销记后刷新；nil 值语义为空保护）
	protection atomic.Pointer[Protection]
	mutex      *resourceMutation.Mutex
	// ingestAborter 撤回入库登记（persistentStore.Service）
	ingestAborter IngestAborter
	// mutationRecovery 替换备份操作记录的补偿协作（resourceMutation.JournalService）
	mutationRecovery MutationRecovery
	// outboxPublisher 提交后待发事件的接收端（journal.Service 去重追加适配器）
	outboxPublisher OutboxPublisher
	// resourceCompleter 已提交记录恢复后的资源完整度重算（resource.Service）
	resourceCompleter ResourceCompleter
}

// NewService 创建下载提交记录服务
func NewService(repo *Repository, workDirGetter func() string) *Service {
	s := &Service{repo: repo, workDirGetter: workDirGetter}
	s.protection.Store(emptyProtection())
	return s
}

// SetMutex 注入共享互斥（app.go 装配，与 backup/persistentStore/提交窗同一实例）
func (s *Service) SetMutex(m *resourceMutation.Mutex) { s.mutex = m }

// SetIngestAborter 注入入库撤回能力（app.go 装配 persistentStore.Service）
func (s *Service) SetIngestAborter(a IngestAborter) { s.ingestAborter = a }

// SetMutationRecovery 注入替换备份操作记录补偿协作（app.go 装配 resourceMutation.JournalService）
func (s *Service) SetMutationRecovery(m MutationRecovery) { s.mutationRecovery = m }

// ResourceCompleter 资源完整度重算能力：已提交记录在恢复补写终态后补做提交后的完整度重算。
type ResourceCompleter interface {
	RecomputeResourceComplete(ctx context.Context, resourceID int64)
}

// SetResourceCompleter 注入资源完整度重算能力（app.go 装配 resource.Service）
func (s *Service) SetResourceCompleter(c ResourceCompleter) { s.resourceCompleter = c }

// RegisterParams 登记一轮正式执行的参数
type RegisterParams struct {
	ExecutionID  string
	TaskID       int64
	SiteKey      string
	SiteWorkID   string
	Mode         entity.DownloadCommitMode
	TargetWorkID int64
	ProtectPaths []string
}

// Register 登记叶任务本轮执行的待提交记录。执行编号由任务控制面按执行轮生成（唯一），
// 同叶任务已有记录即拒绝（不覆盖未处理记录）。插入失败返回错误，调用方不得继续任何变更。
func (s *Service) Register(ctx context.Context, p RegisterParams) (*entity.DownloadCommitJournal, error) {
	if err := ValidateExecutionID(p.ExecutionID); err != nil {
		return nil, err
	}
	if p.TaskID <= 0 {
		return nil, fmt.Errorf("登记下载提交记录失败：叶任务 ID 非法(%d)", p.TaskID)
	}
	if strings.TrimSpace(p.SiteKey) == "" || strings.TrimSpace(p.SiteWorkID) == "" {
		return nil, errors.New("登记下载提交记录失败：站点作品复合键为空")
	}
	if err := p.Mode.Validate(); err != nil {
		return nil, fmt.Errorf("登记下载提交记录失败：%w", err)
	}
	workDir := s.getWorkDir()
	if workDir == "" {
		return nil, errors.New("登记下载提交记录失败：工作目录未配置")
	}
	paths, err := normalizeProtectPaths(p.ProtectPaths)
	if err != nil {
		return nil, err
	}
	if _, err := s.repo.GetByTaskID(ctx, p.TaskID); err == nil {
		return nil, fmt.Errorf("%w（任务 %d）", ErrRecordExists, p.TaskID)
	} else if !errors.Is(err, ErrRecordNotFound) {
		return nil, fmt.Errorf("查询下载提交记录失败: %w", err)
	}
	if _, err := s.repo.GetByExecutionID(ctx, p.ExecutionID); err == nil {
		return nil, fmt.Errorf("登记下载提交记录失败：执行编号 %q 已被其他记录占用", p.ExecutionID)
	} else if !errors.Is(err, ErrRecordNotFound) {
		return nil, fmt.Errorf("查询下载提交记录失败: %w", err)
	}

	row := entity.NewDownloadCommitJournal()
	row.ExecutionID = p.ExecutionID
	row.TaskID = p.TaskID
	row.Workdir = workDir
	row.SiteKey = strings.TrimSpace(p.SiteKey)
	row.SiteWorkID = strings.TrimSpace(p.SiteWorkID)
	row.Mode = string(p.Mode)
	row.Phase = string(entity.DownloadCommitPhaseRegistered)
	row.State = string(entity.DownloadCommitPending)
	row.TargetWorkID = p.TargetWorkID
	row.BackupOperationIDs = "[]"
	row.IngestIntentIDs = "[]"
	row.ProtectPaths = marshalStringList(paths)
	if err := s.repo.Create(ctx, row); err != nil {
		return nil, fmt.Errorf("登记下载提交记录失败: %w", err)
	}
	s.refreshProtection(ctx)
	return row, nil
}

// AttachBackupOperations 在旧文件移动前登记本轮关联的替换备份操作标识与相关保护路径。
// 只允许 pending 记录；与重复调用幂等（并集）。
func (s *Service) AttachBackupOperations(ctx context.Context, taskID int64, executionID string, opIDs []string, protectPaths []string) error {
	if len(opIDs) == 0 {
		return errors.New("关联替换备份操作失败：操作标识集为空")
	}
	cleanOps := make([]string, 0, len(opIDs))
	for _, op := range opIDs {
		if err := resourceMutation.ValidateOperationID(op); err != nil {
			return fmt.Errorf("关联替换备份操作失败：%w", err)
		}
		cleanOps = append(cleanOps, op)
	}
	paths, err := normalizeProtectPaths(protectPaths)
	if err != nil {
		return err
	}
	rec, err := s.requireRecord(ctx, taskID, executionID)
	if err != nil {
		return err
	}
	if entity.DownloadCommitState(rec.State) != entity.DownloadCommitPending {
		return fmt.Errorf("%w（任务 %d 状态 %s）", ErrInvalidStateTransition, taskID, rec.State)
	}
	updates := map[string]any{
		"backup_operation_ids": marshalStringList(mergeStringLists(parseStringList(rec.BackupOperationIDs), cleanOps)),
		"protect_paths":        marshalStringList(mergeStringLists(parseStringList(rec.ProtectPaths), paths)),
		"phase":                string(entity.DownloadCommitPhaseBackupLinked),
	}
	ok, err := s.repo.conditionalUpdate(ctx, taskID, executionID, pendingStates(), updates)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w（任务 %d 执行 %s）", ErrExecutionMismatch, taskID, executionID)
	}
	s.refreshProtection(ctx)
	return nil
}

// AttachIngestIntents 在新文件落位前登记本轮关联的全部入库登记行与相关保护路径（pending 必填）。
func (s *Service) AttachIngestIntents(ctx context.Context, taskID int64, executionID string, intentIDs []int64, protectPaths []string) error {
	if len(intentIDs) == 0 {
		return errors.New("关联入库意图失败：登记行 ID 集为空")
	}
	for _, id := range intentIDs {
		if id <= 0 {
			return fmt.Errorf("关联入库意图失败：登记行 ID 非法(%d)", id)
		}
	}
	paths, err := normalizeProtectPaths(protectPaths)
	if err != nil {
		return err
	}
	rec, err := s.requireRecord(ctx, taskID, executionID)
	if err != nil {
		return err
	}
	if entity.DownloadCommitState(rec.State) != entity.DownloadCommitPending {
		return fmt.Errorf("%w（任务 %d 状态 %s）", ErrInvalidStateTransition, taskID, rec.State)
	}
	updates := map[string]any{
		"ingest_intent_ids": marshalStringList(mergeStringLists(parseStringList(rec.IngestIntentIDs), int64sToStrings(intentIDs))),
		"protect_paths":     marshalStringList(mergeStringLists(parseStringList(rec.ProtectPaths), paths)),
		"phase":             string(entity.DownloadCommitPhaseIngestLinked),
	}
	ok, err := s.repo.conditionalUpdate(ctx, taskID, executionID, pendingStates(), updates)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w（任务 %d 执行 %s）", ErrExecutionMismatch, taskID, executionID)
	}
	s.refreshProtection(ctx)
	return nil
}

// AddProtectPaths 追加记录的文件保护范围（未收口状态均可）。
func (s *Service) AddProtectPaths(ctx context.Context, taskID int64, executionID string, protectPaths []string) error {
	if len(protectPaths) == 0 {
		return nil
	}
	paths, err := normalizeProtectPaths(protectPaths)
	if err != nil {
		return err
	}
	rec, err := s.requireRecord(ctx, taskID, executionID)
	if err != nil {
		return err
	}
	updates := map[string]any{
		"protect_paths": marshalStringList(mergeStringLists(parseStringList(rec.ProtectPaths), paths)),
	}
	ok, err := s.repo.conditionalUpdate(ctx, taskID, executionID, allStates(), updates)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w（任务 %d 执行 %s）", ErrExecutionMismatch, taskID, executionID)
	}
	s.refreshProtection(ctx)
	return nil
}

// MarkCommitted 在保存作品、关联、资源及挂载的同一业务事务内，以「任务 ID + 执行编号 +
// pending 状态」条件更新为已提交并记录实际作品/资源与目标终态。仅命中一行方可继续提交，
// 否则返回错误令调用方整体回滚。ctx 必须携带调用方事务。
func (s *Service) MarkCommitted(ctx context.Context, p CommitParams) error {
	if _, ok := ctx.Value(database.TxKey).(*gorm.DB); !ok {
		return ErrCommitOutsideTransaction
	}
	if err := validateTargetStatus(p.TargetStatus); err != nil {
		return err
	}
	paths, err := normalizeProtectPaths(p.ProtectPaths)
	if err != nil {
		return err
	}
	rec, err := s.requireRecord(ctx, p.TaskID, p.ExecutionID)
	if err != nil {
		return err
	}
	if entity.DownloadCommitState(rec.State) != entity.DownloadCommitPending {
		return fmt.Errorf("%w（任务 %d 状态 %s）", ErrInvalidStateTransition, p.TaskID, rec.State)
	}
	updates := map[string]any{
		"state":          string(entity.DownloadCommitCommitted),
		"phase":          string(entity.DownloadCommitPhaseCommitted),
		"committed_at":   time.Now().UnixMilli(),
		"actual_work_id": p.ActualWorkID,
		"resource_id":    resourceIDValue(p.ResourceID),
		"target_status":  p.TargetStatus,
		"target_error":   p.TargetError,
		"fail_reason":    "",
		"protect_paths":  marshalStringList(mergeStringLists(parseStringList(rec.ProtectPaths), paths)),
	}
	ok, err := s.repo.conditionalUpdate(ctx, p.TaskID, p.ExecutionID,
		[]string{string(entity.DownloadCommitPending)}, updates)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w（任务 %d 执行 %s 未处于待提交状态）", ErrExecutionMismatch, p.TaskID, p.ExecutionID)
	}
	return nil
}

// CommitParams 业务提交标记参数
type CommitParams struct {
	TaskID       int64
	ExecutionID  string
	ActualWorkID int64
	// ResourceID 可空实际资源 ID（nil=无资源，如纯作品信息）
	ResourceID   *int64
	TargetStatus int
	TargetError  string
	ProtectPaths []string
}

func validateTargetStatus(status int) error {
	switch status {
	case 0, 6, 7, 8: // 0=跳过收口不写任务行；6=Finished、7=Failed、8=PartlyFinished
		return nil
	default:
		return fmt.Errorf("下载提交记录目标终态非法(%d)", status)
	}
}

func resourceIDValue(id *int64) sql.NullInt64 {
	if id == nil || *id <= 0 {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: *id, Valid: true}
}

// TerminalParams 叶终态落库参数（任务控制面带执行编号）
type TerminalParams struct {
	TaskID       int64
	ExecutionID  string
	Status       int
	ErrorMessage string
}

// CommitTaskTerminal 在单个短事务内核对执行编号并写叶终态、删除对应提交记录：
//   - 无记录：普通任务终态写库（非插件下载任务或尚未登记的执行）；
//   - 有记录：执行编号必须一致且状态为 committed，否则拒绝（旧轮迟到写回/未确认提交均被拒绝）；
//   - 任务行不存在：整体回滚，记录保留（ErrTaskRowMissing）。
func (s *Service) CommitTaskTerminal(ctx context.Context, p TerminalParams) error {
	err := database.WithTransactionContext(ctx, s.repo.DB(), func(tx *gorm.DB) error {
		tx = tx.WithContext(ctx)
		var rec entity.DownloadCommitJournal
		lookupErr := tx.Where("task_id = ?", p.TaskID).Take(&rec).Error
		switch {
		case errors.Is(lookupErr, gorm.ErrRecordNotFound):
			rows, err := updateTaskTerminal(tx, p.TaskID, p.Status, p.ErrorMessage)
			if err != nil {
				return err
			}
			if rows == 0 {
				return ErrTaskRowMissing
			}
			return recomputeParentFromLeavesTx(tx, p.TaskID)
		case lookupErr != nil:
			return lookupErr
		}
		if p.ExecutionID == "" || rec.ExecutionID != p.ExecutionID {
			return fmt.Errorf("%w（任务 %d 记录执行 %s 与写入执行 %s 不符）",
				ErrExecutionMismatch, p.TaskID, rec.ExecutionID, p.ExecutionID)
		}
		if entity.DownloadCommitState(rec.State) != entity.DownloadCommitCommitted {
			return fmt.Errorf("%w（任务 %d 状态 %s）", ErrCommitNotCommitted, p.TaskID, rec.State)
		}
		rows, err := updateTaskTerminal(tx, p.TaskID, p.Status, p.ErrorMessage)
		if err != nil {
			return err
		}
		if rows == 0 {
			return ErrTaskRowMissing
		}
		if err := recomputeParentFromLeavesTx(tx, p.TaskID); err != nil {
			return err
		}
		res := tx.Where("task_id = ? AND execution_id = ? AND state = ?",
			p.TaskID, p.ExecutionID, string(entity.DownloadCommitCommitted)).
			Delete(&entity.DownloadCommitJournal{})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 1 {
			return fmt.Errorf("%w（任务 %d 执行 %s 状态 %s 销记未命中）",
				ErrExecutionMismatch, p.TaskID, p.ExecutionID, rec.State)
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.refreshProtection(ctx)
	return nil
}

// recomputeParentFromLeavesTx 叶终态写入的同一事务里按可见兄弟行状态重算父任务状态（父
// 状态从叶重算；重算中断由启动时全量重算补齐）。仍有非终态兄弟时不动父行（父状态由
// 控制面内存聚合维持），避免把未落盘的运行态误判为部分完成。
func recomputeParentFromLeavesTx(tx *gorm.DB, leafID int64) error {
	var pid sql.NullInt64
	if err := tx.Raw("SELECT pid FROM task WHERE id = ?", leafID).Scan(&pid).Error; err != nil {
		return err
	}
	if !pid.Valid || pid.Int64 <= 0 {
		return nil
	}
	var rows []struct {
		Status int
		Cnt    int64
	}
	if err := tx.Raw("SELECT status, COUNT(1) AS cnt FROM task WHERE pid = ? GROUP BY status", pid.Int64).Scan(&rows).Error; err != nil {
		return err
	}
	var total, finished, failed int64
	for _, r := range rows {
		switch r.Status {
		case 6:
			finished += r.Cnt
			total += r.Cnt
		case 7:
			failed += r.Cnt
			total += r.Cnt
		case 8:
			total += r.Cnt
		default:
			return nil // 仍有非终态兄弟：父状态由控制面内存聚合维持
		}
	}
	if total == 0 {
		return nil
	}
	newStatus := 8
	if finished == total {
		newStatus = 6
	} else if failed == total {
		newStatus = 7
	}
	return tx.Exec("UPDATE task SET status = ? WHERE id = ? AND has_child = 1", newStatus, pid.Int64).Error
}

// updateTaskTerminal 单条 UPDATE ... RETURNING 写叶终态（保留原 error_message 空值语义）
func updateTaskTerminal(tx *gorm.DB, taskID int64, status int, errMsg string) (int64, error) {
	var ids []int64
	errValue := sql.NullString{}
	if errMsg != "" {
		errValue = sql.NullString{String: errMsg, Valid: true}
	}
	if err := tx.Raw("UPDATE task SET status = ?, error_message = ? WHERE id = ? RETURNING id",
		status, errValue, taskID).Scan(&ids).Error; err != nil {
		return 0, err
	}
	return int64(len(ids)), nil
}

// requireRecord 读取记录并核对执行编号（不存在与不匹配分别返回可判定错误）
func (s *Service) requireRecord(ctx context.Context, taskID int64, executionID string) (*entity.DownloadCommitJournal, error) {
	rec, err := s.repo.GetByTaskID(ctx, taskID)
	if err != nil {
		if errors.Is(err, ErrRecordNotFound) {
			return nil, fmt.Errorf("%w（任务 %d）", ErrRecordNotFound, taskID)
		}
		return nil, err
	}
	if rec.ExecutionID != executionID {
		return nil, fmt.Errorf("%w（任务 %d 记录执行 %s 与调用执行 %s 不符）",
			ErrExecutionMismatch, taskID, rec.ExecutionID, executionID)
	}
	return rec, nil
}

func (s *Service) getWorkDir() string {
	if s.workDirGetter == nil {
		return ""
	}
	return s.workDirGetter()
}

// Inspect 按任务与执行编号读取当前记录（补偿判定/事务结果未知时复核用；无记录返回
// ErrRecordNotFound，执行编号不符返回 ErrExecutionMismatch）。
func (s *Service) Inspect(ctx context.Context, taskID int64, executionID string) (*entity.DownloadCommitJournal, error) {
	rec, err := s.repo.GetByTaskID(ctx, taskID)
	if err != nil {
		return nil, err
	}
	if rec.ExecutionID != executionID {
		return nil, fmt.Errorf("%w（任务 %d 记录执行 %s 与调用执行 %s 不符）",
			ErrExecutionMismatch, taskID, rec.ExecutionID, executionID)
	}
	return rec, nil
}

// DiscardPendingAfterCompensation 本轮业务事务确认未提交、调用方已按登记完成补偿（撤回
// 入库意图、复原替换文件）后，删除仍处 pending 的本轮记录。不写叶终态：任务终态已由
// 控制面按实际错误写入。仅 task_id + execution_id + state=pending 命中一行才销记。
func (s *Service) DiscardPendingAfterCompensation(ctx context.Context, taskID int64, executionID string) error {
	rec, err := s.requireRecord(ctx, taskID, executionID)
	if err != nil {
		return err
	}
	if entity.DownloadCommitState(rec.State) != entity.DownloadCommitPending {
		return fmt.Errorf("%w（任务 %d 状态 %s）", ErrInvalidStateTransition, taskID, rec.State)
	}
	res := s.repo.dbFromCtx(ctx).WithContext(ctx).
		Where("task_id = ? AND execution_id = ? AND state = ?", taskID, executionID, string(entity.DownloadCommitPending)).
		Delete(&entity.DownloadCommitJournal{})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected != 1 {
		return fmt.Errorf("%w（任务 %d 执行 %s 待提交记录销记未命中）", ErrExecutionMismatch, taskID, executionID)
	}
	s.refreshProtection(ctx)
	return nil
}

// CloseCommittedWithoutTerminal 纯作品信息提交成功沿用跳过收口（不写叶任务行）时销记本轮
// 已提交记录：仅 task_id + execution_id + state=committed + target_status=0 命中一行才删除。
func (s *Service) CloseCommittedWithoutTerminal(ctx context.Context, taskID int64, executionID string) error {
	rec, err := s.requireRecord(ctx, taskID, executionID)
	if err != nil {
		return err
	}
	if entity.DownloadCommitState(rec.State) != entity.DownloadCommitCommitted || rec.TargetStatus != 0 {
		return fmt.Errorf("%w（任务 %d 状态 %s 目标终态 %d 不允许跳过销记）",
			ErrInvalidStateTransition, taskID, rec.State, rec.TargetStatus)
	}
	res := s.repo.dbFromCtx(ctx).WithContext(ctx).
		Where("task_id = ? AND execution_id = ? AND state = ? AND target_status = 0",
			taskID, executionID, string(entity.DownloadCommitCommitted)).
		Delete(&entity.DownloadCommitJournal{})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected != 1 {
		return fmt.Errorf("%w（任务 %d 执行 %s 提交记录销记未命中）", ErrExecutionMismatch, taskID, executionID)
	}
	s.refreshProtection(ctx)
	return nil
}

// refreshProtection 重新加载保护范围快照（失败时快照转全局保护，宁停勿写）
func (s *Service) refreshProtection(ctx context.Context) {
	if _, err := s.LoadProtection(ctx); err != nil {
		logger.Log.Warnw("下载提交保护范围刷新失败，已按全局保护处理", "error", err)
	}
}

func pendingStates() []string {
	return []string{string(entity.DownloadCommitPending)}
}

func allStates() []string {
	return []string{
		string(entity.DownloadCommitPending),
		string(entity.DownloadCommitCommitted),
		string(entity.DownloadCommitRecovering),
		string(entity.DownloadCommitFailed),
	}
}

// ---------- JSON 列辅助 ----------

func parseStringList(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		return nil
	}
	return out
}

func marshalStringList(list []string) string {
	clean := make([]string, 0, len(list))
	seen := make(map[string]struct{}, len(list))
	for _, v := range list {
		if _, dup := seen[v]; dup {
			continue
		}
		seen[v] = struct{}{}
		clean = append(clean, v)
	}
	sort.Strings(clean)
	data, _ := json.Marshal(clean)
	return string(data)
}

func mergeStringLists(base, appendList []string) []string {
	out := make([]string, 0, len(base)+len(appendList))
	out = append(out, base...)
	out = append(out, appendList...)
	return out
}

func int64sToStrings(ids []int64) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, fmt.Sprintf("%d", id))
	}
	return out
}

// normalizeProtectPaths 规范化文件保护范围（相对库根的正斜杠路径；拒绝空串/绝对路径/上溯）
func normalizeProtectPaths(paths []string) ([]string, error) {
	out := make([]string, 0, len(paths))
	for _, raw := range paths {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		p = filepath.ToSlash(p)
		if strings.HasPrefix(p, "/") || (len(p) >= 2 && p[1] == ':') {
			return nil, fmt.Errorf("下载提交保护路径须为相对库根路径: %q", raw)
		}
		clean := path.Clean(p)
		if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
			return nil, fmt.Errorf("下载提交保护路径含非法片段: %q", raw)
		}
		out = append(out, clean)
	}
	return out, nil
}

// protectPathKey 保护路径比较键（Windows 路径大小写不敏感）
func protectPathKey(rel string) string {
	if runtime.GOOS == "windows" {
		return strings.ToLower(rel)
	}
	return rel
}
