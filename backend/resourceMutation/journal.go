package resourceMutation

// 业务操作恢复记录（resource_mutation_journal）：联合治理方案 §6.1/阶段1设计手记 §3 的
// 业务侧最小所有权账本。backup 恢复账本（文件侧）与 store_ingest_journal（入库侧）只各记
// 自己领域的账，跨两者的操作所有权与业务提交结果由此记录承接：
//   - 移动/落位之前持久化（先账本后动作，同 backup placeStoreFile 纪律）；
//   - committed_at 与最终业务更新同一事务写入，置位即「业务事务已成功」；
//   - 非终态记录的确认备份集即治理引用保护的投影面（BackupReferencer）；
//   - 启动恢复两步（计划 §6.3）：先认领已提交清单钉住引用（先于入库/备份通用恢复），
//     备份账本收敛后依业务提交标记收口（先于 fsmonitor 与治理巡检）。
// 无法证明归属/意图不明时保留现场、备份与记录待决并报告，不做猜测性处置（同 backup
// recovery「无法证明归属保留待决」纪律）。

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/library-squirrel/backend/base/logger"
	"github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/database"
	"github.com/library-squirrel/backend/util"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ErrMutationJournalNotFound 操作记录不存在（按 op_id 推进时找不到行——调用方按装配/时序缺陷处置）
var ErrMutationJournalNotFound = errors.New("资源变更操作记录不存在")

// 备份认领结论的可判定错误（backup.ClaimBackupByOperation 按此归类失败——消费方经
// errors.Is 判定，不做错误文本匹配；定义于本包是因为消费方是操作记录的收口方，backup
// 经既有依赖方向引用）
var (
	// ErrClaimOperationUnknown 账本不存在（操作未发生或已干净收敛回滚）
	ErrClaimOperationUnknown = errors.New("认领失败：未知操作标识（账本不存在）")
	// ErrClaimOperationNotCommitted 账本在但清单未提交（备份动作未完成或待启动恢复收敛）
	ErrClaimOperationNotCommitted = errors.New("认领失败：操作尚未完成清单提交")
)

// NewOperationID 生成业务操作标识（毫秒时间戳 + 随机段，backup 恢复账本文件名安全字符集；
// 口径与 backup 模块内部标识一致——本包被 backup 反向引用，不能复用其私有实现，两处口径
// 由同一注释约定保持同步）
func NewOperationID() string {
	buf := make([]byte, 6)
	_, _ = rand.Read(buf)
	return fmt.Sprintf("%d-%s", time.Now().UnixMilli(), hex.EncodeToString(buf))
}

// ValidateOperationID 校验操作标识：仅允许文件名安全字符（本标识同时是 backup 恢复账本
// 文件名，防账本路径注入；口径与 backup 模块校验一致）
func ValidateOperationID(opID string) error {
	if opID == "" || len(opID) > 128 {
		return fmt.Errorf("操作标识为空或超长: %q", opID)
	}
	for _, r := range opID {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.') {
			return fmt.Errorf("操作标识含非法字符: %q", opID)
		}
	}
	if strings.Contains(opID, "..") {
		return fmt.Errorf("操作标识含相对路径片段: %q", opID)
	}
	return nil
}

// BackupRecoveryClaims 启动恢复的备份认领/复原/消费能力（backup.Service 实现；
// resourceMutation 侧按消费面定义窄接口——SERVICE_DEPENDENCY_VIA_INTERFACE）
type BackupRecoveryClaims interface {
	// ClaimBackupByOperation 以操作标识认领已提交清单的备份清单行 ID（未提交/未知标识返回错误）
	ClaimBackupByOperation(ctx context.Context, opID string) (int64, error)
	// RestoreBackupByIdIfTargetFree 把清单行备份文件复原到目标绝对路径，仅当目标位空闲
	// （目标被占用两边文件保留，返回 false）；禁止覆盖是补偿纪律
	RestoreBackupByIdIfTargetFree(ctx context.Context, id int64, targetAbs string) (bool, error)
	// DeleteBackup 删除备份的磁盘文件与清单行（文件缺失容忍）
	DeleteBackup(ctx context.Context, id int64) error
	// BackupFilePresentById 检查清单行保管路径当前是否有文件（三态：在位/确定缺失/无法核验）
	BackupFilePresentById(ctx context.Context, id int64) (bool, error)
}

// MutationStoreRows store 行软删态核验与已删行引用补写能力（persistentStore.Service 实现）。
// 启动恢复「完成已能确认的软删」用：行已删、引用为空、路径与操作记录受害路径一致时补写
// backup_id；行仍活且归属可确定时完成未竟软删（修订 R1 自动收口——CAS 与操作记录提交
// 标记同事务）。软删行 ↔ 备份清单恢复一一对应
type MutationStoreRows interface {
	// DeletedStoreRowState 查询 store 行软删态（含已删行）：行存在与否 / 是否已删 / 行内
	// 备份引用（0=无）/ 行内文件路径。真实查询错误传播
	DeletedStoreRowState(ctx context.Context, storeID int64) (rowFound bool, deleted bool, backupID int64, filePath string, err error)
	// LinkBackupToDeletedRow 已删行补写备份引用（守卫式单条 UPDATE），返回是否写入
	LinkBackupToDeletedRow(ctx context.Context, storeID int64, filePath string, backupID int64) (bool, error)
	// CompleteSoftDeleteForRecovery 完成已确认归属的未竟软删（启动恢复自动收口）：CAS 软删
	// 受害行（行活+路径守卫——把核验→更新窗口的换代/漂移一并拒绝）并写行内备份引用，与
	// 操作记录业务提交标记（stage=committed、committed_at）同事务。返回是否写入（CAS 零行=
	// 行已被其他操作完成/路径漂移，调用方保全待决）
	CompleteSoftDeleteForRecovery(ctx context.Context, opID string, storeID int64, filePath string, backupID int64) (bool, error)
	// ReviveCompensatedRow 补偿复原后复活软删受害行（「行+账+文件」同生共死）：守卫式复活
	// （行已删+行内引用指向本操作备份+路径一致才写——deleted_at=0、backup_id 置空），解除
	// 对备份清单行的外键引用使备份可消费。返回是否写入（0 行=行已被他方处理/已复活，调用方
	// 按实况收口，不阻断复原后的备份消费）
	ReviveCompensatedRow(ctx context.Context, storeID int64, filePath string, backupID int64) (bool, error)
}

// JournalRepository 操作恢复记录仓储（resource_mutation_journal 自有账本）
type JournalRepository struct {
	*database.BaseRepository[entity.ResourceMutationJournal]
}

// NewJournalRepository 创建操作恢复记录仓储
func NewJournalRepository(db *gorm.DB) *JournalRepository {
	return &JournalRepository{
		BaseRepository: database.NewBaseRepository[entity.ResourceMutationJournal](db),
	}
}

// dbFromCtx 获取当前 context 对应的 GORM DB 实例（事务感知：软删提交事务内的记录推进并入调用方事务）
func (r *JournalRepository) dbFromCtx(ctx context.Context) *gorm.DB {
	return database.DBFromContext(ctx, r.GORM())
}

// GetByOperationID 按操作标识取记录（无命中返回 nil）
func (r *JournalRepository) GetByOperationID(ctx context.Context, opID string) (*entity.ResourceMutationJournal, error) {
	list, err := r.List(ctx, &database.QueryOption{
		Conditions: []clause.Expression{clause.Eq{Column: "op_id", Value: opID}},
		Limit:      1,
	})
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, nil
	}
	return list[0], nil
}

// ListPending 列出未收口记录（stage 非终态：intent/placing/placed/compensating/verify_pending；
// 终态 committed/done 不再参与恢复与引用投影——committed 的引用由业务行 backup_id 承接）
func (r *JournalRepository) ListPending(ctx context.Context) ([]*entity.ResourceMutationJournal, error) {
	all, err := r.List(ctx, &database.QueryOption{})
	if err != nil {
		return nil, err
	}
	pending := make([]*entity.ResourceMutationJournal, 0, len(all))
	for _, row := range all {
		if entity.ResourceMutationStage(row.Stage).IsTerminal() {
			continue
		}
		pending = append(pending, row)
	}
	return pending, nil
}

// UpdateProgress 按 op_id 推进记录：阶段必写；failReason 空串=保留现值；committedAt>0 写入
// 业务提交标记（与最终业务更新同事务调用时经 dbFromCtx 并入调用方事务）；appendBackupIDs
// 追加确认备份集（去重排序）。记录不存在返回 ErrMutationJournalNotFound
func (r *JournalRepository) UpdateProgress(ctx context.Context, opID string, stage entity.ResourceMutationStage,
	failReason string, committedAt int64, appendBackupIDs []int64) error {
	row, err := r.GetByOperationID(ctx, opID)
	if err != nil {
		return err
	}
	if row == nil {
		return ErrMutationJournalNotFound
	}
	updates := map[string]any{
		"stage":       string(stage),
		"update_time": util.GetCurrentTimestamp(),
	}
	if failReason != "" {
		updates["fail_reason"] = failReason
	}
	if committedAt > 0 {
		updates["committed_at"] = committedAt
	}
	if len(appendBackupIDs) > 0 {
		updates["confirmed_backup_ids"] = marshalIDList(mergeIDLists(parseIDList(row.ConfirmedBackupIds), appendBackupIDs))
	}
	return r.dbFromCtx(ctx).WithContext(ctx).
		Model(new(entity.ResourceMutationJournal)).
		Where("op_id = ?", opID).
		Updates(updates).Error
}

// ClearBackupRefs 从未收口记录的确认备份集移除指定清单行 ID（治理悬空引用清列；
// dbFromCtx 模式可并入调用方事务）。终态记录不参与（committed 记录的确认集是历史留痕，
// 其引用已由业务行承接）
func (r *JournalRepository) ClearBackupRefs(ctx context.Context, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	rows, err := r.ListPending(ctx)
	if err != nil {
		return err
	}
	remove := make(map[int64]struct{}, len(ids))
	for _, id := range ids {
		remove[id] = struct{}{}
	}
	for _, row := range rows {
		confirmed := parseIDList(row.ConfirmedBackupIds)
		kept := make([]int64, 0, len(confirmed))
		changed := false
		for _, id := range confirmed {
			if _, hit := remove[id]; hit {
				changed = true
				continue
			}
			kept = append(kept, id)
		}
		if !changed {
			continue
		}
		if err := r.dbFromCtx(ctx).WithContext(ctx).
			Model(new(entity.ResourceMutationJournal)).
			Where("op_id = ?", row.OpID).
			Updates(map[string]any{"confirmed_backup_ids": marshalIDList(kept), "update_time": util.GetCurrentTimestamp()}).Error; err != nil {
			return err
		}
	}
	return nil
}

// JournalService 操作恢复记录服务：登记/推进（persistentStore 等发起方消费）+ 引用方投影
// （backupGovernance 治理消费）+ 启动恢复两步（app.go 装配调用）
type JournalService struct {
	repo *JournalRepository
	// workDirGetter 每次调用获取最新库根（启动恢复按库根过滤：不匹配行保留待对应库根恢复）
	workDirGetter func() string
	// backupClaims 备份认领/复原/消费能力（app.go 装配注入；未装配时恢复入口报装配错误，
	// 不降级执行——恢复收口必须经 backup 模块能力）
	backupClaims BackupRecoveryClaims
	// storeRows store 行状态核验与引用补写能力（app.go 装配注入）
	storeRows MutationStoreRows
}

// NewJournalService 创建操作恢复记录服务
func NewJournalService(repo *JournalRepository, workDirGetter func() string) *JournalService {
	return &JournalService{repo: repo, workDirGetter: workDirGetter}
}

// SetBackupClaims 注入备份认领/复原/消费能力（app.go 装配调用）
func (s *JournalService) SetBackupClaims(c BackupRecoveryClaims) {
	s.backupClaims = c
}

// SetStoreRows 注入 store 行状态核验与引用补写能力（app.go 装配调用）
func (s *JournalService) SetStoreRows(m MutationStoreRows) {
	s.storeRows = m
}

// BeginStoreSoftDelete 登记 store 软删操作记录（移动前持久化，stage=intent）：
// opID 须经 ValidateOperationID（同时是 backup 恢复账本文件名）；filePath 为受害行
// file_path（relPath 域正斜杠）
func (s *JournalService) BeginStoreSoftDelete(ctx context.Context, opID string, workdir string, storeID int64, filePath string) error {
	if err := ValidateOperationID(opID); err != nil {
		return err
	}
	if err := entity.KindStoreSoftDelete.Validate(); err != nil {
		return err
	}
	if storeID <= 0 || filePath == "" {
		return fmt.Errorf("软删操作记录受害行身份不完整: storeId=%d filePath=%q", storeID, filePath)
	}
	row := entity.NewResourceMutationJournal()
	row.OpID = opID
	row.Kind = string(entity.KindStoreSoftDelete)
	row.Workdir = workdir
	row.VictimStoreIds = marshalIDList([]int64{storeID})
	row.VictimFilePaths = marshalPathList([]string{filePath})
	row.Stage = string(entity.StageMutationIntent)
	return s.repo.Create(ctx, row)
}

// AdvanceStoreSoftDelete 推进 store 软删操作记录：stage 必填；failReason 空串=保留现值；
// confirmBackupID>0 追加确认备份集；committedAt>0 写入业务提交标记（与最终软删更新
// 同事务调用）
func (s *JournalService) AdvanceStoreSoftDelete(ctx context.Context, opID string, stage entity.ResourceMutationStage,
	failReason string, confirmBackupID int64, committedAt int64) error {
	if err := stage.Validate(); err != nil {
		return err
	}
	appendIDs := []int64(nil)
	if confirmBackupID > 0 {
		appendIDs = []int64{confirmBackupID}
	}
	return s.repo.UpdateProgress(ctx, opID, stage, failReason, committedAt, appendIDs)
}

// ListPendingIngestIntentIds 未收口操作记录关联的入库登记行 ID 集（启动恢复据此跳过
// 通用 RecoverIngest 对已关联登记行的撤回——计划 §6.3「通用恢复不得先撤回已有业务关联登记」）
func (s *JournalService) ListPendingIngestIntentIds(ctx context.Context) ([]int64, error) {
	rows, err := s.repo.ListPending(ctx)
	if err != nil {
		return nil, err
	}
	seen := make(map[int64]struct{})
	out := make([]int64, 0)
	for _, row := range rows {
		for _, id := range parseIDList(row.IntentIds) {
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			out = append(out, id)
		}
	}
	return out, nil
}

// ========== 治理引用方投影（实现 backupGovernance.BackupReferencer，装配登记于 app.go）==========

// Name 引用方展示名（监视哨统计分组与备份管理面板用）
func (s *JournalService) Name() string {
	return "资源操作记录"
}

// ListReferencedBackupIDs 非终态操作记录确认的备份清单行 ID（引用保护投影：软删/入库等
// 操作未收口前，其备份不受治理保留期清理；终态记录不投影——committed 记录的引用已由
// 业务行 backup_id 承接，done 记录无在途引用）
func (s *JournalService) ListReferencedBackupIDs(ctx context.Context) ([]int64, error) {
	rows, err := s.repo.ListPending(ctx)
	if err != nil {
		return nil, err
	}
	seen := make(map[int64]struct{})
	out := make([]int64, 0)
	for _, row := range rows {
		for _, id := range parseIDList(row.ConfirmedBackupIds) {
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			out = append(out, id)
		}
	}
	return out, nil
}

// ClearBackupRefsByBackupIDs 按引用目标清确认集（治理方算出悬空 ID 后调用）
func (s *JournalService) ClearBackupRefsByBackupIDs(ctx context.Context, ids []int64) error {
	return s.repo.ClearBackupRefs(ctx, ids)
}

// ========== 启动恢复两步（app.go 装配调用；先于 fsmonitor 与治理巡检）==========

// ClaimPendingOperationBackups 启动恢复第一步（计划 §6.3「读取未完成业务操作并保护相关
// 引用和路径」）：对当前库根的未收口记录，凡备份账本已提交清单行的，先认领并把清单行 ID
// 落入确认集——引用保护随记录持久化，先于入库/备份通用恢复与治理巡检生效。placing/intent
// 记录认领成功即证明文件已移动，推进 placed。返回认领的记录数。工作目录未配置时短路
func (s *JournalService) ClaimPendingOperationBackups(ctx context.Context) (int, error) {
	workDir := s.workDirGetter()
	if workDir == "" {
		return 0, nil
	}
	if s.backupClaims == nil {
		return 0, fmt.Errorf("操作记录恢复的备份认领能力未装配")
	}
	rows, err := s.repo.ListPending(ctx)
	if err != nil {
		return 0, fmt.Errorf("查询未收口操作记录失败: %w", err)
	}
	claimed := 0
	for _, row := range rows {
		if row.Workdir != workDir {
			continue
		}
		backupID, err := s.backupClaims.ClaimBackupByOperation(ctx, row.OpID)
		if err != nil || backupID <= 0 {
			// 账本未提交或已收敛：不是错误（备份账本收敛后由第二步依实况收口）
			continue
		}
		stage := entity.ResourceMutationStage(row.Stage)
		alreadyPinned := false
		for _, id := range parseIDList(row.ConfirmedBackupIds) {
			if id == backupID {
				alreadyPinned = true
				break
			}
		}
		if alreadyPinned && (stage == entity.StageMutationPlaced || stage.IsTerminal()) {
			// 已认领且阶段已推进（或已收口）：重复认领为无操作（幂等，不计入返回值）
			continue
		}
		next := stage
		if stage == entity.StageMutationIntent || stage == entity.StageMutationPlacing {
			next = entity.StageMutationPlaced
		}
		if err := s.repo.UpdateProgress(ctx, row.OpID, next, "", 0, []int64{backupID}); err != nil {
			logger.Log.Warnw("操作记录认领推进失败（保留待下次启动重试）", "opId", row.OpID, "error", err)
			continue
		}
		claimed++
	}
	return claimed, nil
}

// ResolvePendingOperations 启动恢复第二步（计划 §6.3「依业务提交标记执行撤回、复原或成功
// 收尾」，在备份账本收敛之后执行）：逐记录按阶段与实况收口——
//   - placed/verify_pending/intent/placing：先做操作所有权核验——已持久化的操作身份（本操作
//     标识认领的备份清单行）+ victim 身份（受害行实况）+ 实际文件状态（备份文件在位）共同
//     判定（计划 §6.2 末段：数据库唯一索引和文件存在检查均不能独立证明归属）。归属可确定
//     即确定性自动收口（修订 R1，用户裁决「能确定归属的完成自动恢复」）：行已删引用为空 →
//     补写行内引用；行仍活身份未换代 → 完成本操作软删（CAS+提交标记同事务）；行已按本操作
//     备份软删 → 提交标记补记。归属不可确定（路径漂移=换代、引用已有主=他方操作、行物理
//     清除、备份缺失、核验查询失败）→ 保全待决，继续阻止同身份后续变更绕过；
//   - compensating：认领备份后按「目标位空闲才复原」复原源文件，复原成功即消费备份收口
//     （失败终态保留 fail_reason）；目标位被占用两边保留待决；
//   - intent/placing：备份未认领且源位无文件、行仍活 → 现场不明待决；源位有文件且行活 →
//     按未完成收口（done，失败留痕）。
//
// 单记录失败不阻断其余（保留待下次启动重试），返回收口记录数。可重复执行（幂等）
func (s *JournalService) ResolvePendingOperations(ctx context.Context) (int, error) {
	workDir := s.workDirGetter()
	if workDir == "" {
		return 0, nil
	}
	if s.backupClaims == nil || s.storeRows == nil {
		return 0, fmt.Errorf("操作记录恢复的备份/store 行能力未装配")
	}
	rows, err := s.repo.ListPending(ctx)
	if err != nil {
		return 0, fmt.Errorf("查询未收口操作记录失败: %w", err)
	}
	closed := 0
	for i, row := range rows {
		// 阶段6补验专用确定性故障注入（L-B 恢复中二次强杀定点，修订 R2，仅
		// LIBSQ_TEST_FAULT=crash_during_recovery[:first|:<n>] 时生效）：待恢复清单已加载
		// （上方 ListPending 成功）、认领步骤已按启动顺序先行，本序号记录的解析动作尚未
		// 执行——「恢复逻辑已开始、目标操作尚未完成」的确定性终止点。未设置环境变量时
		// 本行零行为差异
		crashPointDuringRecovery(i + 1)
		if row.Workdir != workDir {
			logger.Log.Warnw("操作记录所属库根与当前工作目录不匹配，保留待对应库根恢复", "opId", row.OpID, "journalWorkdir", row.Workdir)
			continue
		}
		if closedRow, err := s.resolveRecord(ctx, row, workDir); err != nil {
			logger.Log.Warnw("操作记录恢复收口失败（保留待决，下次启动重试）", "opId", row.OpID, "stage", row.Stage, "error", err)
			continue
		} else if closedRow {
			closed++
		}
	}
	return closed, nil
}

// PrepareCommitCompensation 把下载提交记录关联的替换备份操作转入补偿（阶段
// compensating），随后由 ResolvePendingOperations 按既有「目标位空闲才复原」协议恢复
// 旧文件。调用时机：启动序列的备份账本收敛之后、ResolvePendingOperations 之前——
// 未提交轮次的记录必须先转入补偿，否则通用恢复会把尚未提交的软删前向收口为成功。
// 逐操作校验：缺失、已 committed（不可再撤回）或记录损坏均返回错误，由调用方保留提交
// 记录与文件继续受保护；已处 compensating 为幂等无操作。
func (s *JournalService) PrepareCommitCompensation(ctx context.Context, opIDs []string) error {
	for _, opID := range opIDs {
		row, err := s.repo.GetByOperationID(ctx, opID)
		if err != nil {
			return fmt.Errorf("查询替换操作记录 %s 失败: %w", opID, err)
		}
		if row == nil {
			return fmt.Errorf("%w: %s", ErrMutationJournalNotFound, opID)
		}
		stage := entity.ResourceMutationStage(row.Stage)
		switch stage {
		case entity.StageMutationCompensating:
			continue
		case entity.StageMutationCommitted, entity.StageMutationDone:
			return fmt.Errorf("替换操作记录 %s 已是终态 %s，无法按未提交轮次撤回", opID, stage)
		case entity.StageMutationIntent, entity.StageMutationPlacing,
			entity.StageMutationPlaced, entity.StageMutationVerifyPending:
			if err := s.repo.UpdateProgress(ctx, opID, entity.StageMutationCompensating, "", 0, nil); err != nil {
				return fmt.Errorf("替换操作记录 %s 转入补偿失败: %w", opID, err)
			}
		default:
			return fmt.Errorf("替换操作记录 %s 阶段非法: %s", opID, stage)
		}
	}
	return nil
}

// PrepareCommitCompensationForPendingRecord 下载提交记录仍处于 pending（整笔业务事务未
// 提交）时把关联替换备份操作转入补偿：与 PrepareCommitCompensation 相同，但接受
// committed 阶段——局部软删提交不能单独作为整笔业务事务的终态，整笔未提交仍须复原旧文件。
// done/缺失仍拒绝（缺失操作由调用方按「尚未开始移动」过滤）。
func (s *JournalService) PrepareCommitCompensationForPendingRecord(ctx context.Context, opIDs []string) error {
	for _, opID := range opIDs {
		row, err := s.repo.GetByOperationID(ctx, opID)
		if err != nil {
			return fmt.Errorf("查询替换操作记录 %s 失败: %w", opID, err)
		}
		if row == nil {
			return fmt.Errorf("%w: %s", ErrMutationJournalNotFound, opID)
		}
		stage := entity.ResourceMutationStage(row.Stage)
		switch stage {
		case entity.StageMutationCompensating:
			continue
		case entity.StageMutationDone:
			return fmt.Errorf("替换操作记录 %s 已是终态 %s，无法按未提交轮次撤回", opID, stage)
		case entity.StageMutationCommitted, entity.StageMutationIntent, entity.StageMutationPlacing,
			entity.StageMutationPlaced, entity.StageMutationVerifyPending:
			if err := s.repo.UpdateProgress(ctx, opID, entity.StageMutationCompensating, "", 0, nil); err != nil {
				return fmt.Errorf("替换操作记录 %s 转入补偿失败: %w", opID, err)
			}
		default:
			return fmt.Errorf("替换操作记录 %s 阶段非法: %s", opID, stage)
		}
	}
	return nil
}

// OperationStage 查询操作记录当前阶段（found=false 表示记录不存在），供下载提交记录恢复
// 核验关联操作是否已由既有复原协议收口。
func (s *JournalService) OperationStage(ctx context.Context, opID string) (stage string, found bool, err error) {
	row, err := s.repo.GetByOperationID(ctx, opID)
	if err != nil {
		return "", false, err
	}
	if row == nil {
		return "", false, nil
	}
	return row.Stage, true, nil
}

// resolveRecord 单记录收口：返回是否已收口（记录转入终态或确认无需恢复）。错误=本次无法
// 判定，记录与引用保持原状待下次启动
func (s *JournalService) resolveRecord(ctx context.Context, row *entity.ResourceMutationJournal, workDir string) (bool, error) {
	storeID, victimPath, ok := singleVictim(row)
	if !ok {
		// 受害行身份不完整（非 store 级单行操作或记录损坏）：无法自动收口，保全待决
		s.markVerifyPending(ctx, row, "操作记录受害行身份不完整，无法自动收口")
		return false, nil
	}
	stage := entity.ResourceMutationStage(row.Stage)
	// 认领（幂等；Step A 已认领的记录确认集已有该 ID，重复认领无害）
	backupID, claimErr := s.backupClaims.ClaimBackupByOperation(ctx, row.OpID)
	claimable := claimErr == nil && backupID > 0
	if claimable && (stage == entity.StageMutationIntent || stage == entity.StageMutationPlacing) {
		// 清单已提交证明文件已移动：推进 placed 并钉住确认集
		if err := s.repo.UpdateProgress(ctx, row.OpID, entity.StageMutationPlaced, "", backupID, []int64{backupID}); err != nil {
			return false, err
		}
		stage = entity.StageMutationPlaced
	}

	switch stage {
	case entity.StageMutationCompensating:
		return s.resolveCompensating(ctx, row, storeID, victimPath, workDir, backupID, claimable)
	case entity.StageMutationPlaced, entity.StageMutationVerifyPending, entity.StageMutationIntent, entity.StageMutationPlacing:
		return s.resolvePlacedLike(ctx, row, storeID, victimPath, workDir, backupID, claimable, claimErr)
	default:
		// 终态不该出现在 pending 列表（防御）：视为无需收口
		return false, nil
	}
}

// resolvePlacedLike placed/verify_pending/intent/placing 记录的实况收口：先做操作所有权
// 核验（三元共同判定，见 ResolvePendingOperations 注释），归属可确定即确定性自动收口，
// 不可确定才保全待决并报告（引用保护由确认集投影承担）
func (s *JournalService) resolvePlacedLike(ctx context.Context, row *entity.ResourceMutationJournal, storeID int64,
	victimPath string, workDir string, backupID int64, claimable bool, claimErr error) (bool, error) {
	found, deleted, rowBackupID, rowPath, err := s.storeRows.DeletedStoreRowState(ctx, storeID)
	if err != nil {
		return false, fmt.Errorf("查询受害行状态失败: %w", err)
	}
	if claimable && found && deleted && rowBackupID == 0 && rowPath == victimPath {
		// 行已被（任一权威方）软删且引用为空：备份在位即可安全补写引用，完成已能确认的软删
		present, err := s.backupClaims.BackupFilePresentById(ctx, backupID)
		if err != nil {
			return false, fmt.Errorf("核验备份文件在位失败: %w", err)
		}
		if present {
			linked, err := s.storeRows.LinkBackupToDeletedRow(ctx, storeID, victimPath, backupID)
			if err != nil {
				return false, fmt.Errorf("补写已删行备份引用失败: %w", err)
			}
			if linked {
				if err := s.repo.UpdateProgress(ctx, row.OpID, entity.StageMutationDone, "", 0, nil); err != nil {
					return false, err
				}
				logger.Log.Infow("操作记录恢复：已删行引用为空且备份在位，补写引用完成已能确认的软删", "opId", row.OpID, "storeId", storeID, "backupId", backupID)
				return true, nil
			}
			// 守卫未命中（并发改动）：保持待决下次重判
			return false, nil
		}
		// 备份文件缺失：不落死引用，保全待决
		s.markVerifyPending(ctx, row, "拟补写引用的备份文件缺失，保全待决")
		return false, nil
	}
	if claimable && found && deleted && rowBackupID == backupID && rowPath == victimPath {
		// 行已按本操作备份完成软删而提交标记未及落盘（同事务断言下的中间态，退化装配/外部
		// 改写可达）：备份在位即补记 committed 收敛（不动行）
		return s.catchUpCommittedMarker(ctx, row, storeID, backupID)
	}
	if claimable && found && !deleted && rowBackupID == 0 && rowPath == victimPath {
		// 行仍活且身份未被更新换代替换：归属可确定 → 确定性自动收口（修订 R1 核心）
		return s.completeOwnedSoftDelete(ctx, row, storeID, victimPath, backupID)
	}
	if claimable {
		// 归属不可确定：行实况与操作身份相悖（路径漂移=已换代、行内引用已有主=他方操作、
		// 行已物理清除）→ 保全待决（安全保护语义不变）
		s.markVerifyPending(ctx, row, fmt.Sprintf("行实况与操作身份相悖无法证明归属（found=%v deleted=%v rowBackup=%d rowPath=%q），保全待决", found, deleted, rowBackupID, rowPath))
		return false, nil
	}
	// 备份不可认领（账本已收敛或不存在）：源位有文件且行仍活 = 操作未产生遗留（备份账本
	// 已把文件收敛回源，身份核验由 backup 恢复承担）→ 按未完成收口；否则现场不明待决
	if claimErrUnknown(claimErr) && found && !deleted && s.victimFileAtSource(workDir, victimPath) {
		if err := s.repo.UpdateProgress(ctx, row.OpID, entity.StageMutationDone, "", 0, nil); err != nil {
			return false, err
		}
		logger.Log.Infow("操作记录恢复：备份移动未产生遗留（文件在源位、行仍活），按未完成收口", "opId", row.OpID, "storeId", storeID)
		return true, nil
	}
	s.markVerifyPending(ctx, row, fmt.Sprintf("备份不可认领且现场不明（行 found=%v deleted=%v），保全待决", found, deleted))
	return false, nil
}

// completeOwnedSoftDelete 归属可确定的确定性自动收口（修订 R1；计划 §6.2 矩阵行「文件移动
// 或清单提交完成、资源软删更新未完成」+ 用户裁决「能确定归属的完成自动恢复」）。所有权
// 核验三元已由 resolvePlacedLike 判定齐备：操作身份（备份经本操作标识认领）、行实况（受害
// 行仍活、路径一致、无他方备份引用）、备份实况（清单文件在位）。
//
// 出口选择：完成本操作的软删（前向完成操作意图），不选「复原源文件」。判定依据：
//  1. 本态是「软删更新未及执行」的中断而非失败——计划 §6.2 的复原出口对应 compensating
//     （已明确失败的调用执行还原）；无失败证据即回退会把中断态收得比失败态更激进；
//  2. 收口动作是纯数据库 CAS 更新（单写池串行天然保护），启动恢复全程零锁外文件动作——
//     满足「启动恢复不在锁外做未保护动作」；复原源文件需锁外移动文件，不满足；
//  3. 行+备份构成合法回收站对（旧代文件由本操作备份钉住，无数据丢失面）；K 链恢复重入对
//     已删受害者按「历史残留代不动」跳过（resource/replacement.go planVictimRows），链路兼容。
//
// CAS 行活+路径守卫更新与操作记录 committed 标记同事务（committed_at 语义不变：与最终
// 软删更新同事务写入）。备份缺失（完成软删会落死引用、复原亦无源可回）/CAS 零行/核验失败
// → 保全待决
func (s *JournalService) completeOwnedSoftDelete(ctx context.Context, row *entity.ResourceMutationJournal,
	storeID int64, victimPath string, backupID int64) (bool, error) {
	present, err := s.backupClaims.BackupFilePresentById(ctx, backupID)
	if err != nil {
		return false, fmt.Errorf("核验备份文件在位失败: %w", err)
	}
	if !present {
		s.markVerifyPending(ctx, row, "拟完成软删的备份文件缺失，保全待决")
		return false, nil
	}
	completed, err := s.storeRows.CompleteSoftDeleteForRecovery(ctx, row.OpID, storeID, victimPath, backupID)
	if err != nil {
		return false, fmt.Errorf("完成未竟软删失败: %w", err)
	}
	if !completed {
		// CAS 守卫未命中（核验后行实况变化——启动恢复先于一切调度与监控，防御分支）：待决下次重判
		s.markVerifyPending(ctx, row, "完成软删 CAS 守卫未命中（行实况变化），保全待决")
		return false, nil
	}
	logger.Log.Infow("操作记录恢复：归属核验通过，自动完成未竟软删收口", "opId", row.OpID, "storeId", storeID, "backupId", backupID)
	return true, nil
}

// catchUpCommittedMarker 行已按本操作备份完成软删而提交标记未及落盘的中间态收敛：
// 备份在位才补记 committed（不动行；标记时间=恢复确认时刻，原始事务时间戳不可考）
func (s *JournalService) catchUpCommittedMarker(ctx context.Context, row *entity.ResourceMutationJournal,
	storeID int64, backupID int64) (bool, error) {
	present, err := s.backupClaims.BackupFilePresentById(ctx, backupID)
	if err != nil {
		return false, fmt.Errorf("核验备份文件在位失败: %w", err)
	}
	if !present {
		s.markVerifyPending(ctx, row, "行内引用已指向本操作备份但备份文件缺失，保全待决")
		return false, nil
	}
	if err := s.repo.UpdateProgress(ctx, row.OpID, entity.StageMutationCommitted, "", util.GetCurrentTimestamp(), nil); err != nil {
		return false, err
	}
	logger.Log.Infow("操作记录恢复：行已按本操作备份软删，补记业务提交标记收口", "opId", row.OpID, "storeId", storeID, "backupId", backupID)
	return true, nil
}

// resolveCompensating compensating 记录收口（明确失败的补偿续行）：认领备份后按「目标位
// 空闲才复原」复原源文件；复原成功即把仍按本操作备份保持软删的受害行一并复活（整笔业务
// 事务未提交的局部软删不构成最终状态——「行+账+文件」同生共死，cp-oldmoved1 缺口修复：
// 行内 backup_id 置空同时解除备份清单行的外键引用，使备份可被消费删除），随后消费备份
// 收口（失败终态保留 fail_reason）；目标位被占用（禁止覆盖纪律）或备份不可认领时保全待决
func (s *JournalService) resolveCompensating(ctx context.Context, row *entity.ResourceMutationJournal, storeID int64,
	victimPath string, workDir string, backupID int64, claimable bool) (bool, error) {
	if !claimable {
		// 账本已收敛（复原回源/未发生）：源位有文件且行仍活即干净失败收口；否则待决
		found, deleted, _, _, err := s.storeRows.DeletedStoreRowState(ctx, storeID)
		if err != nil {
			return false, fmt.Errorf("查询受害行状态失败: %w", err)
		}
		if found && !deleted && s.victimFileAtSource(workDir, victimPath) {
			if err := s.repo.UpdateProgress(ctx, row.OpID, entity.StageMutationDone, "", 0, nil); err != nil {
				return false, err
			}
			logger.Log.Infow("操作记录恢复：补偿对象已由备份账本收敛回源，按失败收口", "opId", row.OpID, "storeId", storeID)
			return true, nil
		}
		s.markVerifyPending(ctx, row, "补偿目标备份不可认领且现场不明，保全待决")
		return false, nil
	}
	targetAbs := filepath.Join(workDir, filepath.FromSlash(victimPath))
	// 阶段4 验收 A11 注入（仅 LIBSQ_TEST_FAULT=restore_fail_once 生效，一次性）：备份复原
	// 动作失败返回——记录保留继续保护，两边文件与备份账不动，下次启动重试复原。
	if restoreFaultTake() {
		logger.Log.Warnw("[ResourceMutation] 注入命中：备份复原失败一次（记录保留继续保护）",
			"opId", row.OpID, "backupId", backupID, "point", faultRestoreFailOnce)
		return false, fmt.Errorf("注入：备份复原失败一次")
	}
	restored, err := s.backupClaims.RestoreBackupByIdIfTargetFree(ctx, backupID, targetAbs)
	if err != nil {
		return false, fmt.Errorf("补偿复原失败: %w", err)
	}
	if !restored {
		// 目标位被占用：两边文件保留（不覆盖他方新代），保全待决
		s.markVerifyPending(ctx, row, "补偿复原目标位被占用（两边文件保留），保全待决")
		return false, nil
	}
	// 复原成功：仍按本操作备份保持软删的受害行随文件一并复活（守卫式 CAS：行已删+引用指向
	// 本操作备份+路径一致才写）。零行=行已活或已被他方处理——文件已在源位，按实况收口不阻断
	revived, rerr := s.storeRows.ReviveCompensatedRow(ctx, storeID, victimPath, backupID)
	if rerr != nil {
		return false, fmt.Errorf("补偿后受害行复活失败: %w", rerr)
	}
	if !revived {
		if found, deleted, rowBackupID, rowPath, serr := s.storeRows.DeletedStoreRowState(ctx, storeID); serr != nil {
			logger.Log.Warnw("补偿后受害行状态复核失败（继续按复原实况收口）", "opId", row.OpID, "storeId", storeID, "error", serr)
		} else if found && deleted && rowBackupID != backupID {
			// 行已删但引用指向他方备份：本操作不得替他方处置该行，保全待决（文件已在源位，
			// 备份清单行保留引用保护，下次启动重判）
			s.markVerifyPending(ctx, row, fmt.Sprintf("受害行引用指向他方备份（rowBackup=%d）无法证明归属，保全待决", rowBackupID))
			return false, nil
		} else {
			logger.Log.Infow("操作记录恢复：受害行复活守卫未命中（行已活或已被他方处理），按文件实况继续收口",
				"opId", row.OpID, "storeId", storeID, "rowFound", found, "rowDeleted", deleted, "rowPath", rowPath)
		}
	}
	// 复原成功：消费式删除备份清单行（复活已解除行内引用，无外键牵连）；删除失败交治理
	// 保留期清理（文件已移走，清单行为缺失行），记录按失败收口不再阻塞
	if err := s.backupClaims.DeleteBackup(ctx, backupID); err != nil {
		logger.Log.Warnw("补偿复原成功但备份清单行删除失败（交治理保留期清理）", "opId", row.OpID, "backupId", backupID, "error", err)
	}
	if err := s.repo.UpdateProgress(ctx, row.OpID, entity.StageMutationDone, "", 0, nil); err != nil {
		return false, err
	}
	logger.Log.Infow("操作记录恢复：补偿复原完成（文件已回源位、受害行复活、备份已消费），按失败收口", "opId", row.OpID, "storeId", storeID, "backupId", backupID, "victimRevived", revived)
	return true, nil
}

// markVerifyPending 转待核验并记录原因（幂等：重复转同阶段仅刷新原因）
func (s *JournalService) markVerifyPending(ctx context.Context, row *entity.ResourceMutationJournal, reason string) {
	if err := s.repo.UpdateProgress(ctx, row.OpID, entity.StageMutationVerifyPending, reason, 0, nil); err != nil {
		logger.Log.Warnw("操作记录转待核验失败（保留原阶段）", "opId", row.OpID, "error", err)
		return
	}
	logger.Log.Warnw("操作记录现场无法证明归属，保留文件、备份与待核验记录", "opId", row.OpID, "stage", row.Stage, "reason", reason)
}

// victimFileAtSource 检查受害路径当前是否有文件（Stat 错误按「不在源位」处理——收口判定
// 取保守分支保全待决，错误细节由待决原因与日志呈现）
func (s *JournalService) victimFileAtSource(workDir, victimPath string) bool {
	_, err := os.Stat(filepath.Join(workDir, filepath.FromSlash(victimPath)))
	return err == nil
}

// singleVictim 提取记录的受害行身份（store 级单行操作：恰一行一路径）
func singleVictim(row *entity.ResourceMutationJournal) (storeID int64, victimPath string, ok bool) {
	ids := parseIDList(row.VictimStoreIds)
	paths := parsePathList(row.VictimFilePaths)
	if len(ids) != 1 || len(paths) != 1 || ids[0] <= 0 || paths[0] == "" {
		return 0, "", false
	}
	return ids[0], paths[0], true
}

// claimErrUnknown 账本不存在类错误（操作未发生或已干净收敛——区别于「账本在但未提交」
// 与真实查询错误）
func claimErrUnknown(err error) bool {
	return errors.Is(err, ErrClaimOperationUnknown)
}

// ========== JSON 集合列编解码（规范化排序；空串/损坏按空集处理，损坏行由收口路径保全待决）==========

func parseIDList(s string) []int64 {
	if s == "" {
		return nil
	}
	var ids []int64
	if err := json.Unmarshal([]byte(s), &ids); err != nil {
		return nil
	}
	return ids
}

func parsePathList(s string) []string {
	if s == "" {
		return nil
	}
	var paths []string
	if err := json.Unmarshal([]byte(s), &paths); err != nil {
		return nil
	}
	return paths
}

func marshalIDList(ids []int64) string {
	if ids == nil {
		ids = []int64{}
	}
	clean := make([]int64, 0, len(ids))
	seen := make(map[int64]struct{}, len(ids))
	for _, id := range ids {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		clean = append(clean, id)
	}
	sort.Slice(clean, func(i, j int) bool { return clean[i] < clean[j] })
	data, _ := json.Marshal(clean)
	return string(data)
}

func marshalPathList(paths []string) string {
	if paths == nil {
		paths = []string{}
	}
	clean := make([]string, 0, len(paths))
	seen := make(map[string]struct{}, len(paths))
	for _, p := range paths {
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		clean = append(clean, p)
	}
	sort.Strings(clean)
	data, _ := json.Marshal(clean)
	return string(data)
}

func mergeIDLists(base []int64, appendIDs []int64) []int64 {
	out := make([]int64, 0, len(base)+len(appendIDs))
	out = append(out, base...)
	out = append(out, appendIDs...)
	return out
}
