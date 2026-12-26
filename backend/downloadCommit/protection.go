package downloadCommit

// 保护范围：启动时（暂存清扫与任务派发之前）由全部未收口下载提交记录计算出的
// 只读快照。记录关联的叶任务、替换备份操作、入库登记行、文件路径都受保护：
// 关联任务不得重写或删除，路径不得被清扫或覆盖；无法确定范围时转全局保护（宁停勿写）。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/resourceMutation"
)

// ProtectedTask 一条受保护叶任务的最小描述
type ProtectedTask struct {
	TaskID      int64
	ExecutionID string
	State       string
}

// Protection 保护范围快照
type Protection struct {
	Workdir      string
	Records      int
	Tasks        map[int64]ProtectedTask
	Paths        map[string]struct{}
	OperationIDs map[string]struct{}
	IntentIDs    map[int64]struct{}
	// Global 保护范围无法确定（读取失败/记录损坏/身份冲突）：暂停全部写入与清扫
	Global bool
	Reason string
}

func emptyProtection() *Protection {
	return &Protection{
		Tasks:        make(map[int64]ProtectedTask),
		Paths:        make(map[string]struct{}),
		OperationIDs: make(map[string]struct{}),
		IntentIDs:    make(map[int64]struct{}),
	}
}

// Protection 返回当前保护范围快照（只读，不得修改返回内容）
func (s *Service) Protection() *Protection {
	p := s.protection.Load()
	if p == nil {
		return emptyProtection()
	}
	return p
}

// GloballyBlocked 保护范围是否无法确定（全部写入与清扫应暂停）
func (s *Service) GloballyBlocked() bool { return s.Protection().Global }

// TaskProtected 叶任务是否受保护
func (s *Service) TaskProtected(taskID int64) bool {
	p := s.Protection()
	if p.Global {
		return true
	}
	_, ok := p.Tasks[taskID]
	return ok
}

// PathProtected relPath（相对库根正斜杠）是否位于保护范围
func (s *Service) PathProtected(relPath string) bool {
	p := s.Protection()
	if p.Global {
		return true
	}
	pathList, err := normalizeProtectPaths([]string{relPath})
	if err != nil || len(pathList) == 0 {
		return p.Global
	}
	_, ok := p.Paths[protectPathKey(pathList[0])]
	return ok
}

// LoadProtection 从持久记录重建保护范围快照（启动时以及登记/销记后调用）。
// 读取失败或任一条记录无法解析/身份不完整时置 Global，保留快照并返回错误。
func (s *Service) LoadProtection(ctx context.Context) (*Protection, error) {
	p := emptyProtection()
	p.Workdir = s.getWorkDir()
	if p.Workdir == "" {
		s.protection.Store(p)
		return p, nil
	}
	rows, err := s.repo.ListAll(ctx)
	if err != nil {
		p.Global = true
		p.Reason = fmt.Sprintf("读取下载提交记录失败: %v", err)
		s.protection.Store(p)
		return p, err
	}
	var problems []string
	for _, row := range rows {
		if row.Workdir != p.Workdir {
			continue
		}
		p.Records++
		if err := addProtectionRow(p, row); err != nil {
			problems = append(problems, fmt.Sprintf("任务 %d: %v", row.TaskID, err))
		}
	}
	if len(problems) > 0 {
		p.Global = true
		p.Reason = strings.Join(problems, "; ")
		s.protection.Store(p)
		return p, fmt.Errorf("下载提交保护范围无法确定: %s", p.Reason)
	}
	s.protection.Store(p)
	return p, nil
}

// addProtectionRow 把单条记录并入快照；任何字段损坏都返回错误（由调用方转全局保护）
func addProtectionRow(p *Protection, row *entity.DownloadCommitJournal) error {
	if row.TaskID <= 0 || row.ExecutionID == "" {
		return errors.New("记录缺少任务 ID 或执行编号")
	}
	state := entity.DownloadCommitState(row.State)
	if err := state.Validate(); err != nil {
		return err
	}
	paths, err := parseStringListStrict(row.ProtectPaths)
	if err != nil {
		return fmt.Errorf("保护路径不可读: %w", err)
	}
	cleanPaths, err := normalizeProtectPaths(paths)
	if err != nil {
		return err
	}
	ops, err := parseStringListStrict(row.BackupOperationIDs)
	if err != nil {
		return fmt.Errorf("备份操作标识不可读: %w", err)
	}
	intents, err := parseStringListStrict(row.IngestIntentIDs)
	if err != nil {
		return fmt.Errorf("入库登记行 ID 不可读: %w", err)
	}
	p.Tasks[row.TaskID] = ProtectedTask{TaskID: row.TaskID, ExecutionID: row.ExecutionID, State: row.State}
	for _, rel := range cleanPaths {
		p.Paths[protectPathKey(rel)] = struct{}{}
	}
	for _, op := range ops {
		p.OperationIDs[op] = struct{}{}
	}
	for _, raw := range intents {
		id, perr := strconv.ParseInt(raw, 10, 64)
		if perr != nil || id <= 0 {
			return fmt.Errorf("入库登记行 ID 非法: %q", raw)
		}
		p.IntentIDs[id] = struct{}{}
	}
	return nil
}

// parseStringListStrict 严格解析 JSON 字符串数组（空串=空数组；非法 JSON 报错）
func parseStringListStrict(s string) ([]string, error) {
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	var out []string
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ProtectedIngestIntentIDs 返回受下载提交记录保护的入库登记行 ID 集合，供通用入库恢复
// 跳过这些登记行（保全在途提交的文件）；complete=false 表示保护范围无法确定，应整轮跳过。
func (s *Service) ProtectedIngestIntentIDs() (ids []int64, complete bool) {
	p := s.Protection()
	if p.Global {
		return nil, false
	}
	if len(p.IntentIDs) == 0 {
		return nil, true
	}
	out := make([]int64, 0, len(p.IntentIDs))
	for id := range p.IntentIDs {
		out = append(out, id)
	}
	return out, true
}

// CheckExecutionAllowed 叶任务执行入口的保护判定（任务派发/重试/重新执行前调用）
func (s *Service) CheckExecutionAllowed(_ context.Context, taskID int64) error {
	p := s.Protection()
	if p.Global {
		return fmt.Errorf("%w: %s", ErrProtectionUncertain, p.Reason)
	}
	if t, ok := p.Tasks[taskID]; ok {
		return fmt.Errorf("%w（任务 %d 执行 %s 状态 %s）", ErrTaskProtected, taskID, t.ExecutionID, t.State)
	}
	return nil
}

// CheckPathsAllowed 文件路径写入/清扫前的保护判定
func (s *Service) CheckPathsAllowed(_ context.Context, relPaths ...string) error {
	p := s.Protection()
	if p.Global {
		return fmt.Errorf("%w: %s", ErrProtectionUncertain, p.Reason)
	}
	if len(p.Paths) == 0 || len(relPaths) == 0 {
		return nil
	}
	clean, err := normalizeProtectPaths(relPaths)
	if err != nil {
		return err
	}
	for _, rel := range clean {
		if _, ok := p.Paths[protectPathKey(rel)]; ok {
			return fmt.Errorf("%w（%s）", ErrPathProtected, rel)
		}
	}
	return nil
}

// OperationProtected 替换备份操作标识是否仍受保护
func (s *Service) OperationProtected(opID string) bool {
	p := s.Protection()
	if p.Global {
		return true
	}
	_, ok := p.OperationIDs[opID]
	return ok
}

// AcquireExecutionScope 执行入口使用：先做保护判定，再按共享互斥的同一顺序取得
// 「作品复合键 + 全部文件键」锁，持锁后重新加载保护范围并复查，防止判定与写入之间
// 记录被创建。返回的 Guard 由调用方 Release；未注入互斥时返回 (nil,nil)。
func (s *Service) AcquireExecutionScope(ctx context.Context, taskID int64, relPaths ...string) (*resourceMutation.Guard, error) {
	if err := s.CheckExecutionAllowed(ctx, taskID); err != nil {
		return nil, err
	}
	if err := s.CheckPathsAllowed(ctx, relPaths...); err != nil {
		return nil, err
	}
	guard, err := s.acquireScope(ctx, taskID, relPaths)
	if err != nil {
		return nil, err
	}
	if err := s.CheckExecutionAllowed(ctx, taskID); err != nil {
		releaseGuard(guard)
		return nil, err
	}
	if err := s.CheckPathsAllowed(ctx, relPaths...); err != nil {
		releaseGuard(guard)
		return nil, err
	}
	return guard, nil
}

// AcquireRecoveryScope 恢复入口使用：与执行入口相同的键与取得顺序（作品复合键先于文件键，
// 同由共享互斥排序），但不把正在恢复的本条记录当作阻断；持锁后刷新保护范围快照。
// 刷新失败（如另一条记录损坏转全局保护）不阻断本轮恢复：逐记录恢复仍可处置范围明确的
// 记录，快照保持全局保护直至修复。
func (s *Service) AcquireRecoveryScope(ctx context.Context, taskID int64, relPaths ...string) (*resourceMutation.Guard, error) {
	guard, err := s.acquireScope(ctx, taskID, relPaths)
	if err != nil {
		return nil, err
	}
	_, _ = s.LoadProtection(ctx)
	return guard, nil
}

// acquireScope 申请本轮涉及的共享互斥键：作品复合键（记录存在时）+ 各文件键。
func (s *Service) acquireScope(ctx context.Context, taskID int64, relPaths []string) (*resourceMutation.Guard, error) {
	if s.mutex == nil {
		return nil, nil
	}
	workDir := s.getWorkDir()
	if workDir == "" {
		return nil, errors.New("工作目录未配置，无法取得提交保护互斥")
	}
	keys := make([]string, 0, len(relPaths)+1)
	if taskID > 0 {
		rec, err := s.repo.GetByTaskID(ctx, taskID)
		if err == nil {
			if rec.SiteKey != "" && rec.SiteWorkID != "" {
				keys = append(keys, resourceMutation.WorkLockKey(rec.SiteKey, rec.SiteWorkID))
			}
		} else if !errors.Is(err, ErrRecordNotFound) {
			return nil, err
		}
	}
	clean, err := normalizeProtectPaths(relPaths)
	if err != nil {
		return nil, err
	}
	for _, rel := range clean {
		keys = append(keys, resourceMutation.FileLockKey(workDir, rel))
	}
	if len(keys) == 0 {
		return nil, nil
	}
	guard, err := s.mutex.Acquire(ctx, keys...)
	if err != nil {
		return nil, err
	}
	return guard, nil
}

func releaseGuard(g *resourceMutation.Guard) {
	if g != nil {
		g.Release()
	}
}
