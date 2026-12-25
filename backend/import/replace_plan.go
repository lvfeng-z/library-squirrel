package importer

// 回灌前置编排的共享能力（自 share 收件执行器提取，行为保持重构）：分享收件与 zip 导入
// 在「manifest → 查重 → 确认 → 入库」链上需要完全一致的前置编排——查重三分类 → 覆盖确认
// （弹窗+决策记忆复用）→ 逐文件内容判定 → 替换全集软删＋终态回滚登记。按「同一语义单一
// 判据」原则单点实现在本模块（回灌全链归 import，share 专注网络层；依赖方向 share→import）。
// 内容判定与本地拷贝见 content_match.go，子 manifest 构造与跳过集见 manifest_subset.go。

import (
	"context"
	"fmt"
	"time"

	"github.com/library-squirrel/backend/base/logger"
	"github.com/library-squirrel/backend/duplicate"
	"github.com/library-squirrel/backend/export"
	"github.com/library-squirrel/backend/resource"
	"github.com/library-squirrel/backend/resourceMutation"
	"github.com/library-squirrel/backend/taskManager"
)

// StoreMountReader 活行 store 挂载内容载荷批量查询（resource.Service 实现，接口由本模块声明）：
// 按作品批量返回其活行 store 的挂载键（store_type + store_seq）、头部指纹与文件路径，
// 供 PlanReplace 逐文件内容判定与暂存拷贝使用。StoreMountInfo 域类型定义在 resource 包。
type StoreMountReader interface {
	ListMountsByWorkIds(ctx context.Context, workIds []int64) (map[int64][]resource.StoreMountInfo, error)
}

// ReplacePlanner 回灌前置编排器：查重三分类 → 确认弹窗（决策记忆复用）→ 逐文件内容判定 →
// 替换全集软删＋终态回滚登记。分享收件执行器与（未来的）zip 导入执行器共用同一实例语义。
type ReplacePlanner struct {
	checker     duplicate.DuplicateChecker // 查重判定能力（manifest 作品键 + 板块角色三分类）
	replaceOps  resource.ReplaceStoreOps   // 替换链能力（软删替换目标 + 失败回滚复活）
	mountReader StoreMountReader           // 活行 store 挂载内容载荷查询（逐文件内容判定；nil=不判定走原替换）
	// locks 资源变更共享互斥（app.go 装配注入）：受保护提交窗口（阶段5 软删推迟）
	locks WindowMutationLocks
}

// NewReplacePlanner 创建回灌前置编排器。checker/replaceOps 未装配（nil）时 PlanReplace 维持
// 全新建/既有跳过旧语义（异常装配兜底，与提取前收件执行器行为一致）。
func NewReplacePlanner(checker duplicate.DuplicateChecker, replaceOps resource.ReplaceStoreOps,
	mountReader StoreMountReader) *ReplacePlanner {
	return &ReplacePlanner{checker: checker, replaceOps: replaceOps, mountReader: mountReader}
}

// ReplacePlan 查重裁决产物：替换全集（确认替换 ∪ 零交集并入）与用户裁决跳过作品。
// 三集合均以 manifest 作品 ID 为键（与 IngestOptions 替换集的键域一致，Ingest 据此回灌）。
type ReplacePlan struct {
	ConfirmedWorks map[int64]struct{} // 确认替换：冲突交集命中且用户选替换
	AutoMergeWorks map[int64]struct{} // 零交集自动并入：不经确认直接增补挂载（决策5）
	SkipWorks      map[int64]struct{} // 用户裁决跳过：整作品跳过，文件不拉
	// softTargets 替换全集软删目标（确认替换 ∪ 零交集并入；阶段5 起软删推迟至受保护
	// 提交窗口执行——OpenCommitWindow 据此取得互斥并软删，PlanReplace 不再提前软删）
	softTargets []replaceSoftTarget
}

// replaceSoftTarget 需软删的替换目标（确认替换与零交集并入共用；窗口消费面）：
// manifest 作品 ID → 本库作品 ID + 软删角色集 + 授权形态。
type replaceSoftTarget struct {
	manifestID  int64
	localWorkID int64
	// Roles 软删角色集：交集角色（冲突命中载荷；零交集为空 → 回退 manifest 板块角色）
	roles []string
	// Confirmed true=经用户确认替换（重验容忍既有冲突仍在）；false=零交集自动并入
	// （重验拒绝新增冲突）
	confirmed bool
}

// PlanReplace 查重 → 确认 → 逐文件内容判定（回灌前置编排主体，软删推迟至提交窗口）：
//   - manifest 作品键（站点键 + 站点侧作品 ID）+ 板块角色集合三分类（DuplicateChecker.Check）
//   - 命中冲突非空 → WaitReplaceConfirm 整体决策（任务粒度，复用 ConfirmReplace 答复）；
//     取消返回 canceled=true，调用方不上报终态交控制面接管
//   - 零交集命中作品自动并入 AutoMergeWorks（查重命中即挂已有作品，弹窗与否只决定确认）
//   - 替换全集（确认替换 ∪ 零交集并入）按各作品「交集角色」（零交集/保守弹窗回退 manifest
//     板块角色全集）圈定软删目标（SoftTargets）——冲突交集替换与零交集 no-op 两语义天然
//     统一（活行交集仅冲突角色）。阶段5 起实际软删推迟至受保护提交窗口（OpenCommitWindow
//     与 SoftDeleteTargets，在 Ingest 提交相位前执行）：预确认后重新核对，实际软删与登记、
//     落位、建行在同一互斥窗口内——旧代空缺窗口不再跨越拉取/解包长阶段
func (p *ReplacePlanner) PlanReplace(ctx context.Context, manifest *export.Manifest,
	staging, workDir string, h taskManager.StrategyHandle) (*ReplacePlan, bool, error) {
	taskID := h.Task().GetID()
	plan := &ReplacePlan{
		ConfirmedWorks: make(map[int64]struct{}),
		AutoMergeWorks: make(map[int64]struct{}),
		SkipWorks:      make(map[int64]struct{}),
	}
	if p.checker == nil || p.replaceOps == nil {
		// 查重/替换能力未装配（异常装配兜底）：维持全新建/既有跳过旧语义
		return plan, false, nil
	}

	// 反解 manifest 作品键与板块角色集合（站点键取 manifest.Sites 映射；无站点身份作品按未命中处理）
	siteKeyByID := make(map[int64]string, len(manifest.Sites))
	for i := range manifest.Sites {
		if s := manifest.Sites[i]; s.SiteKey != "" {
			siteKeyByID[s.ID] = s.SiteKey
		}
	}
	items := make([]duplicate.DuplicateCheckItem, 0, len(manifest.Works))
	rolesByWork := make(map[int64][]string, len(manifest.Works))
	for i := range manifest.Works {
		w := &manifest.Works[i]
		roles := manifestWorkRoles(w)
		rolesByWork[w.ID] = roles
		var siteKey, siteWorkID string
		if w.SiteID != nil {
			siteKey = siteKeyByID[*w.SiteID]
		}
		if w.SiteWorkID != nil {
			siteWorkID = *w.SiteWorkID
		}
		items = append(items, duplicate.DuplicateCheckItem{
			SiteKey:    siteKey,
			SiteWorkID: siteWorkID,
			Roles:      roles,
		})
	}
	checkStart := time.Now()
	results, err := p.checker.Check(ctx, items)
	if err != nil {
		return nil, false, fmt.Errorf("作品查重判定失败: %w", err)
	}
	logger.Log.Debugf("[replace-plan] 任务 %d 作品查重完成 耗时=%s 条目=%d", taskID, time.Since(checkStart), len(items))

	// 三分类分流：冲突作品收集确认输入，零交集作品并入自动增补（未命中作品交 ingest 既有创建）
	var conflicts []taskManager.ConflictInfo
	var confirmTargets, autoTargets []replaceSoftTarget
	for i, res := range results {
		w := &manifest.Works[i]
		switch res.Class {
		case duplicate.DuplicateHitConflict:
			conflicts = append(conflicts, taskManager.ConflictInfo{
				WorkID:        res.WorkID,
				WorkName:      res.WorkName,
				ConflictRoles: res.ConflictRoles,
			})
			confirmTargets = append(confirmTargets, replaceSoftTarget{
				manifestID:  w.ID,
				localWorkID: res.WorkID,
				roles:       res.ConflictRoles,
				confirmed:   true,
			})
		case duplicate.DuplicateHitNoConflict:
			plan.AutoMergeWorks[w.ID] = struct{}{}
			autoTargets = append(autoTargets, replaceSoftTarget{
				manifestID:  w.ID,
				localWorkID: res.WorkID,
				roles:       rolesByWork[w.ID],
			})
		}
	}

	// 冲突作品整体决策（任务粒度）：先查确认决策记忆命中（冲突本地作品 ID 集集合相等）复用决策
	// 不弹窗（单次会话内确认保留）；未命中弹窗等待整体答复（WaitReplaceConfirm 内部已记
	// 记忆，取消返回时供恢复复用）
	if len(conflicts) > 0 {
		if memo := h.ConfirmMemo(); memo != nil && sameIDSet(memo.ConflictWorkIds, ConflictWorkIDsOf(conflicts)) {
			// 记忆命中：复用既有整体决策，不重复弹窗
			logger.Log.Debugf("[replace-plan] 任务 %d 确认决策记忆命中，复用 decision=%d", taskID, memo.Decision)
			applyConfirmDecision(plan, confirmTargets, memo.Decision)
		} else {
			logger.Log.Infof("[replace-plan] 任务 %d 弹窗等待替换确认 冲突数=%d", taskID, len(conflicts))
			confirmStart := time.Now()
			decision, canceled := h.WaitReplaceConfirm(conflicts)
			logger.Log.Infof("[replace-plan] 任务 %d 替换确认返回 耗时=%s canceled=%v decision=%d", taskID, time.Since(confirmStart), canceled, decision)
			if canceled {
				return nil, true, nil // 记忆已由 WaitReplaceConfirm 记录，恢复复用
			}
			applyConfirmDecision(plan, confirmTargets, decision)
		}
	}

	// 逐文件内容判定：确认替换作品按 manifest 文件条目与本地活行 store 内容比对——
	// 全部匹配的整作品跳过（不软删/不拉取/不导入），部分匹配的匹配文件由本地活文件
	// 拷入暂存免重复获取。判定仅作用于确认替换目标（confirmTargets），零交集自动增补不受影响。
	if p.mountReader != nil {
		contentStart := time.Now()
		if err := p.applyContentMatches(ctx, manifest, staging, workDir, plan, &confirmTargets); err != nil {
			return nil, false, fmt.Errorf("逐文件内容判定失败: %w", err)
		}
		logger.Log.Debugf("[replace-plan] 任务 %d 逐文件内容判定完成 耗时=%s 跳过=%d 确认替换=%d", taskID, time.Since(contentStart), len(plan.SkipWorks), len(plan.ConfirmedWorks))
	}

	// 软删目标集（确认替换 ∪ 零交集并入）随计划交执行器：实际软删推迟至受保护提交窗口
	// （阶段5——OpenCommitWindow 在 Ingest 提交相位前取得互斥、锁内重验并软删）。零交集
	// 命中作品经窗口软删为 no-op（活行交集为空），软删后恢复重跑延续同一机制
	plan.softTargets = append(plan.softTargets, autoTargets...)
	if len(plan.ConfirmedWorks) > 0 {
		plan.softTargets = append(plan.softTargets, confirmTargets...)
	}
	logger.Log.Debugf("[replace-plan] 任务 %d 软删替换目标 数量=%d", taskID, len(plan.softTargets))
	return plan, false, nil
}

// WindowMutationLocks 资源变更共享互斥（resourceMutation.Mutex 实现，SetMutationLocks 注入；
// SERVICE_DEPENDENCY_VIA_INTERFACE）。受保护提交窗口以 作品复合键+受害者文件键+目标文件键
// 的整体互斥承载软删与入库提交（与下载提交窗、作品软删、回收站、合并同一单例——同一作品/
// 路径的变更依次执行）。nil=未装配（窗口入口报装配错误，导入链按现状无窗口退化仅限测试）
type WindowMutationLocks interface {
	Acquire(ctx context.Context, keys ...string) (*resourceMutation.Guard, error)
}

// SetMutationLocks 注入资源变更共享互斥（app.go 装配调用；执行器经 NewImportExecution/
// NewReceiveExecution 转注入）。
func (p *ReplacePlanner) SetMutationLocks(l WindowMutationLocks) {
	p.locks = l
}

// ReplaceCommitWindow 受保护提交窗口凭据（阶段5 导入/分享链）：互斥持有凭据 + 锁内重验
// 结论 + 受害者锁集。执行器在 Ingest 返回后 Close 释放（导入提交序列全程持窗）
type ReplaceCommitWindow struct {
	guard       *resourceMutation.Guard
	p           *ReplacePlanner
	softTargets []replaceSoftTarget
	// victimsByWork 各软删目标的受害者路径集（窗口入口锁内预读；软删衔接的凭据面）
	victimsByWork map[int64][]string
}

// OpenCommitWindow 建立受保护提交窗口（阶段5 计划 §3.4 导入行「预确认后重新核对，推迟实际
// 软删至受保护的提交窗口」）：作品复合键 + 受害者文件键（各目标预读）+ 目标文件键（相位二
// 解包产物最终路径）整体获取互斥（NormalizeKeys 排序去重防死锁；锁等待期间不持数据库连接）
// → 锁内重新核对：目标作品已删除、自动并入目标出现新增冲突、查重查询错误均为可判定失败
// （不静默继续）。返回的窗口须在 Ingest 返回后 Close（释放互斥）。
// ctx 用 Background——窗口一经建立，软删与导入提交序列须走完（成功提交或同步补偿收口）
func (p *ReplacePlanner) OpenCommitWindow(ctx context.Context, manifest *export.Manifest,
	plan *ReplacePlan, workDir string, targetRelPaths []string) (*ReplaceCommitWindow, error) {
	if p.locks == nil {
		return nil, fmt.Errorf("导入提交窗互斥未装配（生产装配必须注入，装配缺陷）")
	}
	if p.checker == nil || p.replaceOps == nil {
		return nil, fmt.Errorf("回灌前置编排能力未装配（装配缺陷）")
	}
	siteKeyByID := make(map[int64]string, len(manifest.Sites))
	for i := range manifest.Sites {
		if s := manifest.Sites[i]; s.SiteKey != "" {
			siteKeyByID[s.ID] = s.SiteKey
		}
	}
	workByID := make(map[int64]*export.WorkRecord, len(manifest.Works))
	for i := range manifest.Works {
		workByID[manifest.Works[i].ID] = &manifest.Works[i]
	}

	// 键圈定：作品复合键 + 受害者文件键（锁内预读派生）+ 目标文件键
	keys := make([]string, 0, len(plan.softTargets)*2+len(targetRelPaths))
	victimsByWork := make(map[int64][]string, len(plan.softTargets))
	items := make([]duplicate.DuplicateCheckItem, 0, len(plan.softTargets))
	targetByItem := make([]replaceSoftTarget, 0, len(plan.softTargets))
	for _, t := range plan.softTargets {
		w := workByID[t.manifestID]
		if w == nil {
			return nil, fmt.Errorf("软删目标 %d 在 manifest 中缺失（内部不一致）", t.manifestID)
		}
		if w.SiteID != nil && w.SiteWorkID != nil && *w.SiteWorkID != "" {
			if sk := siteKeyByID[*w.SiteID]; sk != "" {
				keys = append(keys, resourceMutation.WorkLockKey(sk, *w.SiteWorkID))
			}
		}
		victims, verr := p.replaceOps.PlanReplaceVictims(ctx, t.localWorkID, t.roles)
		if verr != nil {
			return nil, fmt.Errorf("提交窗受害者预读失败(本地作品 %d): %w", t.localWorkID, verr)
		}
		paths := make([]string, 0, len(victims))
		for _, v := range victims {
			if v.FilePath == "" {
				continue
			}
			paths = append(paths, v.FilePath)
			keys = append(keys, resourceMutation.FileLockKey(workDir, v.FilePath))
		}
		victimsByWork[t.localWorkID] = paths
		var siteKey, siteWorkID string
		if w.SiteID != nil {
			siteKey = siteKeyByID[*w.SiteID]
		}
		if w.SiteWorkID != nil {
			siteWorkID = *w.SiteWorkID
		}
		items = append(items, duplicate.DuplicateCheckItem{SiteKey: siteKey, SiteWorkID: siteWorkID, Roles: t.roles})
		targetByItem = append(targetByItem, t)
	}
	for _, tp := range targetRelPaths {
		if tp != "" {
			keys = append(keys, resourceMutation.FileLockKey(workDir, tp))
		}
	}
	guard, lerr := p.locks.Acquire(ctx, keys...)
	if lerr != nil {
		return nil, fmt.Errorf("导入提交窗互斥获取失败: %w", lerr)
	}

	// 锁内重新核对（可判定失败——预确认后的现状漂移不静默继续）：目标作品已删除 /
	// 自动并入目标出现新增冲突 / 查重错误
	results, cerr := p.checker.Check(ctx, items)
	if cerr != nil || len(results) != len(items) {
		guard.Release()
		if cerr == nil {
			cerr = fmt.Errorf("查重结果缺失(%d/%d)", len(results), len(items))
		}
		return nil, fmt.Errorf("提交窗重新核对失败: %w", cerr)
	}
	for i, res := range results {
		t := targetByItem[i]
		switch res.Class {
		case duplicate.DuplicateHitNoConflict:
			// 确认替换目标的冲突消失（他方已处置）/自动并入目标维持零交集：均按现状继续
			// （受害者预读随派生自然收敛为空集/新集）
		case duplicate.DuplicateHitConflict:
			if !t.confirmed {
				guard.Release()
				return nil, fmt.Errorf("自动并入目标(本地作品 %d)在预确认后出现新增冲突，中止提交（请重新发起导入）", t.localWorkID)
			}
			// 确认替换目标冲突仍在：整体替换授权覆盖（记忆/弹窗答复），继续提交
		default:
			// DuplicateMiss：目标作品已删除（等待期间被他方删除）——不以已删 ID 继续挂载
			guard.Release()
			return nil, fmt.Errorf("目标作品(本地作品 %d)已删除，无法继续导入替换（可重新发起导入走新建）", t.localWorkID)
		}
	}
	return &ReplaceCommitWindow{guard: guard, p: p, softTargets: plan.softTargets, victimsByWork: victimsByWork}, nil
}

// SoftDeleteTargets 窗口内软删替换全集（各目标持锁原语衔接，锁不可重入——受害者文件互斥
// 已在窗口入口取得）并逐目标登记回滚清单（失败/停止由控制面 setFailed 单点复活，多作品
// 清单合并登记）。返回累计受害者数。任一目标软删失败即中断（已软删目标已登记）
func (w *ReplaceCommitWindow) SoftDeleteTargets(h taskManager.StrategyHandle) (int, error) {
	total := 0
	for _, t := range w.softTargets {
		refs, serr := w.p.replaceOps.SoftDeleteWorkStoreRolesLocked(context.Background(), t.localWorkID, t.roles, w.victimsByWork[t.localWorkID])
		if len(refs) > 0 {
			// 部分清单也可回滚：已软删行先登记（即使错误），再上抛交 Fail 单点复活
			h.SetTerminalRollback(taskManager.TerminalRollback{Victims: refs})
			total += len(refs)
		}
		if serr != nil {
			return total, fmt.Errorf("软删替换目标作品(id=%d)失败: %w", t.localWorkID, serr)
		}
	}
	return total, nil
}

// Close 释放提交窗口互斥（幂等）。执行器在 Ingest 返回（成功/失败）后调用
func (w *ReplaceCommitWindow) Close() {
	if w.guard != nil {
		w.guard.Release()
		w.guard = nil
	}
}

// applyConfirmDecision 将整体决策应用到确认目标集（任务粒度）：替换 → 确认替换集；跳过 → 整作品跳过
// （零交集角色同样不增补）。PlanReplace 的记忆复用与弹窗两路径共用同一落位。
func applyConfirmDecision(plan *ReplacePlan, targets []replaceSoftTarget, decision taskManager.ReplaceDecision) {
	switch decision {
	case taskManager.ReplaceDecisionSkip:
		for _, t := range targets {
			plan.SkipWorks[t.manifestID] = struct{}{}
		}
	default:
		for _, t := range targets {
			plan.ConfirmedWorks[t.manifestID] = struct{}{}
		}
	}
}

// ConflictWorkIDsOf 提取冲突作品的本地 ID 集（保序去重；确认决策记忆键，
// 对齐 taskManager.conflictWorkIds 语义——记忆记录与比对共用同一形态）
func ConflictWorkIDsOf(conflicts []taskManager.ConflictInfo) []int64 {
	ids := make([]int64, 0, len(conflicts))
	seen := make(map[int64]struct{}, len(conflicts))
	for _, c := range conflicts {
		if _, ok := seen[c.WorkID]; ok {
			continue
		}
		seen[c.WorkID] = struct{}{}
		ids = append(ids, c.WorkID)
	}
	return ids
}

// sameIDSet 集合相等比对（顺序无关）：确认记忆键与当前冲突 ID 集一致才复用决策。
// 两次执行的冲突集查重顺序理论可漂移，集合比对消除顺序依赖。
func sameIDSet(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	seen := make(map[int64]struct{}, len(a))
	for _, id := range a {
		seen[id] = struct{}{}
	}
	for _, id := range b {
		if _, ok := seen[id]; !ok {
			return false
		}
	}
	return true
}
