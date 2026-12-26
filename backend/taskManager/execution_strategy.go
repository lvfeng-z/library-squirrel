package taskManager

// 执行面策略（可插拔）：控制面（actor 循环/信号量/状态机/进度/持久化/恢复调度）留在
// taskManager，「任务主体怎么执行」外提为接口——全部任务类型（含 plugin-download 插件下载、
// share-receive 分享接收）经按 task_type 注册的策略执行，策略在 Manager 构造时注入
// （app.go 装配），taskManager 不感知具体业务类型。

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/library-squirrel/backend/base/logger"
	"github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/base/probe"
	"github.com/library-squirrel/backend/resource"
)

// ExecutionStrategy 任务主体的执行面策略（taskManager 定义，业务模块实现）。
// Execute 在任务 actor goroutine 内同步调用（阻塞直至终态或中断），期间：
//   - 主体自然完成 → 经 handle 上报 Finish（任务置 Finished 终态）
//   - 主体失败     → 经 handle 上报 Fail(errMsg)（任务置 Failed 终态）
//   - 主体未实际执行（查重命中跳过、非终态板块完成）→ 经 handle 上报 Skip（回执行前状态、
//     不产生终态）
//   - RunCtx 取消（用户暂停/停止）→ 尽快返回且不上报终态，状态由控制面接管
//     （暂停→Paused 可恢复重跑，停止→Failed("任务被用户停止")）
//
// 实现约定：Execute 返回前必须已调用 Finish/Fail/Skip，或 RunCtx 已取消；暂停/停止后的
// 重新执行（Resume/Retry/重开）仍走同一 Execute 入口——主体自身负责从任务 payload
// 与自有持久化状态恢复（恢复语义由各类型自行定义；plugin-download 据恢复信号分叉
// 跨重启续传与全新执行）。
type ExecutionStrategy interface {
	// Execute 执行任务主体至终态或 RunCtx 取消
	Execute(handle StrategyHandle)
}

// ReplaceDecision 覆盖确认的整体决策（任务粒度，对应用户确认答复的单值行动）
type ReplaceDecision int

const (
	ReplaceDecisionSkip    ReplaceDecision = iota // 跳过：不替换，保留已有作品
	ReplaceDecisionReplace                        // 替换：软删旧 store 后挂新
)

// ConflictInfo 单个冲突作品的任务域通用信息（WaitReplaceConfirm 输入，供前端弹窗展示）。
// 载荷只含任务域通用概念（已有作品 ID、冲突角色），不含任何具体业务类型（manifest/分享）概念
type ConflictInfo struct {
	WorkID        int64    // 已有作品 ID（查重命中对象）
	WorkName      string   // 已有作品名（展示）
	ConflictRoles []string // 冲突角色（行级交集，将被覆盖的板块）
}

// TerminalRollback 终态回滚登记载荷（失败/停止时由控制面 setFailed 单点统一触发）。
// 载荷只含任务域通用概念：被软删的 victim store 清单（多作品，软删成功后登记）与替换
// 执行期新建/续接的 store 行清单（创建时登记，回滚时先物理丢弃让位旧代复活）
type TerminalRollback struct {
	Victims []resource.StoreRef // 被软删行清单（失败回滚时按清单复活）
	// CreatedStoreIDs 替换执行期新建/续接的 store 行清单（执行面在行创建事务提交后登记；
	// 终态回滚时先物理丢弃行+文件+关联，释放旧代 file_path）
	CreatedStoreIDs []int64
}

// ErrCommitWaitCanceled 提交互斥等待被取消（暂停/停止经 RunCtx 取消）：执行面按中断返回
// 交控制面接管（槽位保持释放、等待资格已撤销），不作为失败收口
var ErrCommitWaitCanceled = errors.New("提交互斥等待被取消")

// ErrStopInCommitPhase 停止请求到达时执行面已取得提交权：停止不生效，任务继续提交。
// 经停止请求既有错误返回通道回报（单项停止/单父任务全部活动叶均如此时原文返回）
var ErrStopInCommitPhase = errors.New("任务已进入提交阶段，停止未生效")

// 提交权判定状态（ManagedTask.commitGate）：open 可由停止或提交权任一方取得；停止先取得
// 则执行面不得再进入正式变更；执行面先取得则随后到达的停止请求不生效。
const (
	commitGateOpen int32 = iota
	commitGateStopped
	commitGateCommitted
)

// CommitGateHandle 可选句柄能力：执行面在提交窗内重验通过并取得所需锁后、首次正式变更前
// 调用 TryAcquireCommitRight 与到达的停止请求原子竞争。返回 false 表示停止先取得执行权，
// 执行面须撤销等待、清理本轮暂存，不写正式结果。未实现该能力的句柄（测试桩）视为允许提交。
type CommitGateHandle interface {
	TryAcquireCommitRight() bool
}

// TerminalRollbackReporter 可选句柄能力：失败收口同步触发的替换复原结果（nil=成功/无需
// 复原）。下载执行面据此判断补偿是否完成；失败时必须保留 pending 提交记录待启动恢复。
type TerminalRollbackReporter interface {
	TerminalRollbackError() error
}

// ReplaceConfirmMemo 覆盖确认决策记忆（阶段4 §4.2 授权记忆）：用户对某冲突作品集作出的
// 整体答复及其明确授权的作品身份+冲突板块集合（既有作品 ID 集合比较扩板块维度）。
// 跨暂停/恢复保留（同一任务执行轮内不重复弹窗）；每轮替换答复对当轮集合取并集（只增不减
// ——已授权板块以后即使消失再出现也不用重新询问）；跳过收口与终态（Finish/setFailed）清空。
type ReplaceConfirmMemo struct {
	// ConflictWorkIds 决策适用的冲突本地作品 ID 集（Conflicts 的保序去重 ID 投影，兼容保留）
	ConflictWorkIds []int64
	// Conflicts 明确授权的冲突明细（作品身份 + 冲突板块集合；每轮答复并集累积）
	Conflicts []ConflictInfo
	// Decision 最近一轮整体答复（ReplaceDecisionReplace / ReplaceDecisionSkip）
	Decision ReplaceDecision
}

// CoversConflicts 决策记忆覆盖判定（§4.2 重验规则）：当前冲突集中每个作品的冲突板块都已
// 被既有决策记忆覆盖（明确授权的替换，或同集跳过的沿用；板块收窄/消失视为仍被覆盖）时
// 返回 true——命中即沿用原决策不重复弹窗。行级明细不可得的冲突（ConflictRoles nil）按
// 保守未覆盖处理（宁多弹不漏弹）
func (m *ReplaceConfirmMemo) CoversConflicts(conflicts []ConflictInfo) bool {
	if m == nil {
		return false
	}
	return len(m.UnauthorizedConflicts(conflicts)) == 0
}

// UnauthorizedConflicts 提取未授权冲突子集（新增冲突才再次确认）：逐作品取冲突板块减去
// 已授权板块，全部板块已授权的作品不出现在结果中（已授权板块的代次变化不重复询问）。
// 行级明细不可得（nil）的冲突按保守整体未授权
func (m *ReplaceConfirmMemo) UnauthorizedConflicts(conflicts []ConflictInfo) []ConflictInfo {
	if m == nil {
		return cloneConflictInfos(conflicts)
	}
	authorized := make(map[int64]map[string]struct{}, len(m.Conflicts))
	for _, c := range m.Conflicts {
		set, ok := authorized[c.WorkID]
		if !ok {
			set = make(map[string]struct{}, len(c.ConflictRoles))
			authorized[c.WorkID] = set
		}
		for _, r := range c.ConflictRoles {
			set[r] = struct{}{}
		}
	}
	out := make([]ConflictInfo, 0, len(conflicts))
	for _, c := range conflicts {
		if c.ConflictRoles == nil {
			out = append(out, c)
			continue
		}
		set := authorized[c.WorkID]
		roles := make([]string, 0, len(c.ConflictRoles))
		for _, r := range c.ConflictRoles {
			if _, ok := set[r]; !ok {
				roles = append(roles, r)
			}
		}
		if len(roles) == 0 {
			continue
		}
		out = append(out, ConflictInfo{WorkID: c.WorkID, WorkName: c.WorkName, ConflictRoles: roles})
	}
	return out
}

// mergeReplaceMemo 答复记忆合并（只增不减）：把当轮展示的冲突明细并集进既有授权集合，
// 最近答复覆盖整体决策。既有授权的板块以后即使消失再出现也不用重新询问（§4.2）
func mergeReplaceMemo(base *ReplaceConfirmMemo, conflicts []ConflictInfo, decision ReplaceDecision) *ReplaceConfirmMemo {
	memo := &ReplaceConfirmMemo{
		ConflictWorkIds: conflictWorkIds(conflicts),
		Conflicts:       cloneConflictInfos(conflicts),
		Decision:        decision,
	}
	if base == nil {
		return memo
	}
	merged := mergeConflictInfos(base.Conflicts, conflicts)
	memo.Conflicts = merged
	memo.ConflictWorkIds = conflictWorkIds(merged)
	return memo
}

// mergeConflictInfos 冲突明细并集（作品保序去重：先出现者在前；同作品板块并集保持首轮
// 明细原序，新增板块按当轮顺序追加）
func mergeConflictInfos(base, incoming []ConflictInfo) []ConflictInfo {
	out := cloneConflictInfos(base)
	index := make(map[int64]int, len(out))
	for i, c := range out {
		index[c.WorkID] = i
	}
	for _, c := range incoming {
		if i, ok := index[c.WorkID]; ok {
			seen := make(map[string]struct{}, len(out[i].ConflictRoles))
			for _, r := range out[i].ConflictRoles {
				seen[r] = struct{}{}
			}
			for _, r := range c.ConflictRoles {
				if _, dup := seen[r]; !dup {
					seen[r] = struct{}{}
					out[i].ConflictRoles = append(out[i].ConflictRoles, r)
				}
			}
			continue
		}
		index[c.WorkID] = len(out)
		out = append(out, ConflictInfo{WorkID: c.WorkID, WorkName: c.WorkName, ConflictRoles: append([]string(nil), c.ConflictRoles...)})
	}
	return out
}

// replaceConfirmResult 确认通道投递的答复（策略任务执行内挂起等待的唤醒载荷）
type replaceConfirmResult struct {
	decision ReplaceDecision
}

// cloneConflictInfos 复制冲突明细，避免等待确认记录受调用方后续修改影响
func cloneConflictInfos(conflicts []ConflictInfo) []ConflictInfo {
	out := make([]ConflictInfo, 0, len(conflicts))
	for _, c := range conflicts {
		out = append(out, ConflictInfo{
			WorkID:        c.WorkID,
			WorkName:      c.WorkName,
			ConflictRoles: append([]string(nil), c.ConflictRoles...),
		})
	}
	return out
}

// conflictWorkIds 提取冲突作品 ID 集合（保序去重）
func conflictWorkIds(conflicts []ConflictInfo) []int64 {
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

// confirmDecision 由前端确认动作推导整体决策（"skip" → 跳过，其余 → 替换）
func confirmDecision(action string) ReplaceDecision {
	if action == "skip" {
		return ReplaceDecisionSkip
	}
	return ReplaceDecisionReplace
}

// StrategyHandle 执行面策略访问任务上下文与控制面上报的句柄（仅任务 actor
// goroutine 内有效，实现方不得跨 goroutine 持有调用）。
type StrategyHandle interface {
	// Task 任务实体（含 task_type 与该类型的 payload 载荷）
	Task() *entity.Task
	// RunCtx 本次执行的 ctx（暂停/停止时由控制面取消）
	RunCtx() context.Context
	// Finish 上报成功终态（任务 → Finished）
	Finish()
	// Fail 上报失败终态（任务 → Failed，errMsg 落 error_message）
	Fail(errMsg string)
	// ReportProgress 上报进度（total/finished 语义与插件下载进度一致，前端按比值展示）
	ReportProgress(total, finished int64)
	// WaitReplaceConfirm 覆盖确认等待（执行中挂起）：置任务 WaitingForInput、对每个冲突作品
	// 复用现有 PushDuplicateDetected 逐条推送（同 taskId 多事件、现有载荷与事件名不动），
	// 阻塞直至用户整体答复或 RunCtx 取消。返回整体决策（replace/skip，任务粒度）；
	// canceled=true 表示 RunCtx 取消——确认等待期可被暂停打断（非可排空阶段时 cmdPause 立即
	// 取消 runCtx），返回 canceled 交控制面接管；setFailed 单点仍收口确认之后的中断窗口。
	// Execute 约定不上报终态交控制面接管。
	WaitReplaceConfirm(conflicts []ConflictInfo) (decision ReplaceDecision, canceled bool)
	// ConfirmMemo 返回已记住的确认决策记忆（无则 nil；仅策略任务用）。返回独立副本，
	// 修改返回值不影响内部记忆与后续读取
	ConfirmMemo() *ReplaceConfirmMemo
	// SetTerminalRollback 登记终态回滚（失败/停止时由控制面 setFailed 单点统一触发；
	// Execute 的取消返回路径无法区分暂停与停止，不得自行回滚）。两类载荷按 store ID 去重
	// 合并累积：同一任务多次软删（如暂停恢复后延续替换再次软删）的受害者并集登记；执行轮次
	// 内创建/续接的新建行清单同样并集登记（恢复会话的登记不覆盖此前会话），保证终态回滚
	// 覆盖全部软删行与全部新建行
	SetTerminalRollback(rollback TerminalRollback)
	// MarkDrainPhase 执行面上报当前是否处于可排空阶段（进入/离开下载循环时调用）。
	// 控制面命令监听据此分流暂停处置：可排空阶段走软暂停（排空在途数据块再停），
	// 其余阶段立即取消执行
	MarkDrainPhase(in bool)
	// SoftPauseSignal 软暂停广播信号：控制面进入软暂停时 close（单次广播）。
	// 执行面以 select 消费——收到后完成当前在途读取并落盘再收尾退出，
	// 使磁盘落点对齐真实中断点（供 Range 续传）
	SoftPauseSignal() <-chan struct{}
	// Skip 跳过收口上报：任务未实际执行（查重命中跳过、仅作品信息板块完成），回执行前状态、
	// 不产生终态——区别于 Finish/Fail 的第三种正常收口。errMsg 非空表示非终态板块执行失败
	// （推送错误通知后回执行前状态），空表示正常收口。控制面据此释放槽位、置收口标志并清理
	Skip(errMsg string)
	// ResumeRequested 本次执行是否为暂停恢复：执行进入策略前任务实时状态为 Paused，或跨
	// 队列保留的明确恢复信号在位（恢复经等待队列重新排队后中转不丢失）。执行面据此分叉
	// 续传（按已落盘偏移续传）与全新执行（重走查重/板块选择/替换链）
	ResumeRequested() bool
	// ExecutionID 本轮执行编号（随机 UUID，每个任务对象生成一次；暂停恢复沿用同一编号，
	// 新执行轮为新编号）。下载提交记录按它登记并与叶终态持久化核对，隔离旧轮迟到写回
	ExecutionID() string
}

// InterruptNotifier 暂停/停止命令处理时的执行面通知（可选能力，控制面对策略按类型断言调用）。
// 插件下载执行面实现：转发插件 Pause/Stop RPC（保留已落盘字节数，供 Range 续传参数组装）
type InterruptNotifier interface {
	NotifyInterrupt(ctx context.Context, taskID int64, stop bool)
}

// strategyHandle StrategyHandle 的 taskManager 实现：桥接到 ManagedTask 控制面。
type strategyHandle struct {
	m               *ManagedTask
	terminal        bool // 是否已上报终态（Finish/Fail 二选一，只首次生效）
	skipReported    bool // 是否已上报跳过收口（与 terminal 互斥的第三种收口，只首次生效）
	resumeRequested bool // 本次执行是否为暂停恢复（构造时按进入执行前的实时内存状态置位）
	// stateSeen 构造时读到的实时内存状态（仅测点观测记录，不参与业务分支）
	stateSeen TaskState
}

// newStrategyHandle 构建执行句柄。恢复信号两源合一：执行前实时内存状态==Paused（同会话
// 直恢复——内存态两源合一：同会话操作演化〔执行→暂停→恢复均在内存推进，任务行快照不随暂停
// 更新、DB 行在暂停落库的批量窗口内可能仍是旧值，按行/DB 判定恒漏续传退化重下〕与冷加载
// 构造初始化〔进程重启后任务不在内存，构造时按 DB 行 status 初始化——该行是上一会话落定的
// 执行前稳态，无落库滞后〕），或跨队列保留的明确恢复信号在位（resumeIntent：显式恢复命令
// 接受/冷加载 Paused 行构造时置位，经等待队列中转后由本次执行消费——读取即清除，信号只归属
// 一轮执行。此前仅按瞬时状态判定，恢复经队列重新排队后进入执行时实时状态为 Waiting，
// 续传意图丢失误判全新执行）。首启/重试（执行前 Created/终态）均无信号 → 全新执行。
// 构造须先于进入执行的状态置位（runStrategy 在置 Processing 前调用本构造）
func newStrategyHandle(m *ManagedTask) *strategyHandle {
	seen := m.GetState()
	// 消费跨队列保留的明确恢复信号（读取即清除）
	queuedResume := m.resumeIntent.Swap(false)
	resumeRequested := seen == TaskStatePaused || queuedResume
	// 测点：策略进入（每次执行主体启动一次，与 runStrategy 收口的 strategy_exit 配对）。
	// resume_requested 随事件输出——直恢复（状态 Paused）与经等待队列中转的恢复（信号在位、
	// state_seen=Waiting）均取真，续传分叉取值在此定格，供恢复链路逐轮取证
	if probe.On() {
		probe.Emit("strategy_enter", map[string]any{
			"task_id": m.taskId, "round": m.runRound,
			"resume_requested": resumeRequested, "state_seen": taskStateName(seen),
		})
	}
	return &strategyHandle{m: m, resumeRequested: resumeRequested, stateSeen: seen}
}

func (h *strategyHandle) Task() *entity.Task { return h.m.task }

func (h *strategyHandle) RunCtx() context.Context { return h.m.runCtx }

// ConfirmMemo 返回已记住的确认决策记忆（无则 nil；跨暂停/恢复保留，终态清空）。
// 单次原子读快照后复制结构与 ID 切片返回独立副本：调用方可并发读同一份答复的
// 冲突集合与决策，修改返回值不影响内部记忆与后续读取
func (h *strategyHandle) ConfirmMemo() *ReplaceConfirmMemo {
	memo := h.m.confirmMemo.Load()
	if memo == nil {
		return nil
	}
	dup := *memo
	dup.ConflictWorkIds = append([]int64(nil), memo.ConflictWorkIds...)
	dup.Conflicts = cloneConflictInfos(memo.Conflicts)
	return &dup
}

// Finish 上报成功终态：置 Finished（幂等，重复调用与 Fail 之后的调用均为 no-op）。
// 替换完成即软删行进入终态，清空回滚登记与确认记忆——重试从空态重新登记，不复活历史软删行。
// 确认记忆先清空再发布终态：终态回调的观察者首次读到即空，已发出的历史副本由调用方独立持有
func (h *strategyHandle) Finish() {
	if h.terminal {
		return
	}
	h.terminal = true
	h.m.terminalRollback = nil
	h.m.confirmMemo.Store(nil)
	h.m.setState(TaskStateFinished)
}

// Fail 上报失败终态：置 Failed 并记录错误信息（幂等，同 Finish）。
// 失败经控制面 setFailed 单点触发登记的回滚钩子（与停止共用，见 SetTerminalRollback）
func (h *strategyHandle) Fail(errMsg string) {
	if h.terminal {
		return
	}
	h.terminal = true
	h.m.setFailed(errMsg)
}

// ReportProgress 上报进度（复用插件下载进度的控制面回调链：atomic 快照 + 批量推送）
func (h *strategyHandle) ReportProgress(total, finished int64) {
	if h.m.onProgress != nil {
		h.m.onProgress(h.m.taskId, total, finished)
	}
}

// WaitReplaceConfirm 覆盖确认等待：置任务 WaitingForInput、逐条推送冲突事件、注册进等待确认表，
// 释放信号量槽位（确认挂起期间不占并发额度），阻塞直至用户整体答复（确认通道）或 RunCtx 取消。
// 答复到达即记入确认决策记忆（confirmMemo：跨暂停/恢复保留，终态清空），供恢复复用决策不重弹窗。
// 进入等待不排空历史残留答复——取消路径已消费竞态答复（内层取消答复已出队、外层取消非阻塞读），
// 排空反会丢弃刚入队的竞态答复。
// 答复后重新排队取槽继续执行；取消时返回 canceled=true、槽位保持释放（交回控制面，
// 由 handleRunCmd 释放路径按 slotHeld 守卫防重复释放）。
func (h *strategyHandle) WaitReplaceConfirm(conflicts []ConflictInfo) (ReplaceDecision, bool) {
	m := h.m
	requestID := m.manager.nextConfirmRequestID()
	m.confirmRequestID = requestID
	// 确认登记代次递增（先于登记发布）：登记身份的可比代号，控制侧摘除登记时记录、
	// 拒投恢复核对同一代次——禁止恢复已换轮（新一轮确认）的登记
	m.confirmGen.Add(1)
	m.confirmConflicts = cloneConflictInfos(conflicts)
	m.setState(TaskStateWaitingForInput)
	// 记录本次等待涉及的冲突作品集合：替换答复投递前 Manager 同步预检作品锁用
	// （确认替换的执行会软删这些已有作品的活行 store 文件）
	m.confirmConflictWorkIds = conflictWorkIds(conflicts)
	// 注册进等待确认表：供 Manager.ConfirmReplace 投递答复、当前待确认列表分页读取
	m.manager.enqueueWaitingForInput(m)
	if m.deps.Pusher != nil {
		for _, c := range conflicts {
			m.deps.Pusher.PushDuplicateDetected(
				m.taskId, m.task.TaskName.String, c.WorkID, c.WorkName, c.ConflictRoles, requestID, m.runRound)
		}
	}
	// 释放信号量槽位：挂起等待期间不挤占并发额度
	if m.slotHeld {
		m.slotHeld = false
		<-m.semaphore
		m.manager.dispatchFromQueue()
	}
	// 阻塞等待整体答复或 RunCtx 取消。确认等待期可被暂停打断（非可排空阶段时 cmdPause 立即
	// 取消 runCtx）：取消返回 canceled 交控制面接管（暂停→Paused 可恢复、停止→setFailed），
	// setFailed 单点仍收口确认之后的中断窗口。
	select {
	case res := <-m.confirmCh:
		if os.Getenv("LIBSQ_TEST_CONFIRM_OBSERVE") == "1" {
			logger.Log.Infow("确认答复已消费", "taskId", m.taskId, "round", m.runRound, "requestId", requestID, "decision", res.decision)
		}
		// 答复已到达：先记记忆——用户点过确认不白点，暂停恢复复用决策；当轮集合并集进
		// 既有授权（只增不减，阶段4 §4.2）
		m.confirmMemo.Store(mergeReplaceMemo(m.confirmMemo.Load(), conflicts, res.decision))
		// 答复后重新排队取槽（阻塞取槽可被取消打断；取消时槽位保持释放）
		select {
		case m.semaphore <- struct{}{}:
			m.slotHeld = true
		case <-m.runCtx.Done():
			// 内层取消：答复已被 confirmCh 消费、仅取槽被打断——记忆已记，交恢复复用
			m.manager.removeWaitingForInput(m.taskId)
			return res.decision, true
		}
		m.setState(TaskStateProcessing)
		return res.decision, false
	case <-m.runCtx.Done():
		m.manager.removeWaitingForInput(m.taskId)
		// 外层取消竞态：用户已答复但被暂停打断——非阻塞读残留答复记入记忆
		select {
		case res := <-m.confirmCh:
			m.confirmMemo.Store(mergeReplaceMemo(m.confirmMemo.Load(), conflicts, res.decision))
		default:
		}
		return ReplaceDecisionSkip, true
	}
}

// SetTerminalRollback 登记终态回滚载荷（两类清单均按 store ID 去重合并累积）。
// 受害者清单软删成功后登记，多次软删（如暂停恢复后延续替换再次软删）并集保留；
// 新建行清单在行创建事务提交后登记，跨执行轮次（暂停恢复的新会话对续接/重建行再登记）
// 并集保留——单会话台账无法覆盖中断后由控制面收口的路径。触发与清空归控制面
// setFailed 单点 / Finish
func (h *strategyHandle) SetTerminalRollback(rollback TerminalRollback) {
	if len(rollback.Victims) == 0 && len(rollback.CreatedStoreIDs) == 0 {
		return
	}
	m := h.m
	if m.terminalRollback == nil {
		m.terminalRollback = &TerminalRollback{}
	}
	seen := make(map[int64]struct{}, len(m.terminalRollback.Victims)+len(m.terminalRollback.CreatedStoreIDs))
	for _, v := range m.terminalRollback.Victims {
		seen[v.StoreID] = struct{}{}
	}
	for _, v := range rollback.Victims {
		if _, dup := seen[v.StoreID]; dup {
			continue
		}
		seen[v.StoreID] = struct{}{}
		m.terminalRollback.Victims = append(m.terminalRollback.Victims, v)
	}
	createdSeen := make(map[int64]struct{}, len(m.terminalRollback.CreatedStoreIDs))
	for _, id := range m.terminalRollback.CreatedStoreIDs {
		createdSeen[id] = struct{}{}
	}
	for _, id := range rollback.CreatedStoreIDs {
		if _, dup := createdSeen[id]; dup {
			continue
		}
		createdSeen[id] = struct{}{}
		m.terminalRollback.CreatedStoreIDs = append(m.terminalRollback.CreatedStoreIDs, id)
	}
}

// MarkDrainPhase 可排空阶段上报——写入控制面自持的下载阶段标志，命令监听（cmdWatcher）
// 据此分流暂停处置
func (h *strategyHandle) MarkDrainPhase(in bool) {
	h.m.drainPhase.Store(in)
}

// SoftPauseSignal 返回软暂停广播通道（控制面进入软暂停时 close；通道随每条运行命令重建）
func (h *strategyHandle) SoftPauseSignal() <-chan struct{} {
	return h.m.softPauseCh
}

// Skip 跳过收口上报（幂等，重复调用 no-op）：释放信号量槽位（按持有守卫——覆盖确认答复
// 返回路径已重新取槽，跳过时任务持槽，不释放即泄漏）并唤醒等待队列；置收口标志（父任务
// 全子终态判定将跳过视为终态）；状态回任务行加载时 DB 快照（执行前状态，未实际执行不产生
// 终态）；清理任务并取消 actor。errMsg 非空时先推送错误通知（非终态板块失败的对用户可见
// 通道——回退态不落库，无错误通知即完全静默）。此后 runStrategy 返回跳过收口结果，
// 不走「未上报终态」防御与终态路径的兜底清理（防前端双推）
func (h *strategyHandle) Skip(errMsg string) {
	if h.skipReported {
		return
	}
	h.skipReported = true
	m := h.m
	// 跳过收口清除授权记忆（§4.2：跳过/终态/全新执行时清除——本任务的明确授权不作废到
	// 下一轮；终态清空由 Finish/setFailed 承接）
	m.confirmMemo.Store(nil)
	if errMsg != "" {
		m.errorMessage = errMsg
		if m.deps != nil && m.deps.Pusher != nil {
			m.deps.Pusher.PushError(m.taskId, errMsg)
		}
	}
	m.releaseSlot()
	m.manager.dispatchFromQueue()
	// 先置收口标志（随后清理链的全子终态判定视为终态），再回执行前状态与清理
	m.skipped = true
	m.setState(TaskState(m.task.Status))
	m.manager.cleanupFinishedTask(m)
	m.cancel()
}

// ResumeRequested 本次执行是否为暂停恢复（构造时按进入执行前的实时内存状态置位，见 newStrategyHandle）
func (h *strategyHandle) ResumeRequested() bool { return h.resumeRequested }

// ExecutionID 本轮执行编号（见 StrategyHandle.ExecutionID）
func (h *strategyHandle) ExecutionID() string { return h.m.executionID }

// TryAcquireCommitRight 执行面在提交窗内首次正式变更前取得提交权（与停止请求同一原子
// 状态竞争）。false=停止已先行取得执行权，执行面不得继续提交。
func (h *strategyHandle) TryAcquireCommitRight() bool {
	return h.m.commitGate.CompareAndSwap(commitGateOpen, commitGateCommitted)
}

var _ CommitGateHandle = (*strategyHandle)(nil)

// TerminalRollbackError 最近一次失败收口同步触发的替换复原结果（见 TerminalRollbackReporter）
func (h *strategyHandle) TerminalRollbackError() error { return h.m.terminalRollbackErr }

var _ TerminalRollbackReporter = (*strategyHandle)(nil)

// ==== 提交窗互斥协调（阶段4 决策6/计划 §3.3）====

// CommitLockGuard 提交窗互斥持有凭据（Release 幂等；持有与释放应同执行流）
type CommitLockGuard interface {
	Release()
}

// CommitLockCoreGuard 提交窗底层互斥凭据：凭据快照键集（释放通知按同键唤醒等待者）
type CommitLockCoreGuard interface {
	CommitLockGuard
	// Keys 规范化键集快照（去重、稳定字典序）
	Keys() []string
}

// CommitLockCore 提交窗底层互斥原语（消费方 taskManager 定义、装配层适配
// resourceMutation.Mutex——释放事件由装配层挂接互斥释放观察者回流协调器，本接口
// 不承载通知）
type CommitLockCore interface {
	// TryLock 非阻塞尝试取得键集完整互斥（键集已由调用方规范化排序去重）；任一键不可得
	// 返回 false。凭据 Release 幂等
	TryLock(keys []string) (CommitLockCoreGuard, bool)
}

// CommitLockManager 提交窗互斥协调（决策6：等待互斥不占执行槽位、事件驱动唤醒、
// 先到先得不旁路插队）。taskManager 定义消费面，装配层经 NewCommitLockCoordinator 提供
type CommitLockManager interface {
	// TryAcquire 非阻塞尝试取得完整锁范围；同键存在更早等待登记时拒绝（不含本任务自身
	// 登记——等待轮内重试）。成功返回凭据，失败返回 nil
	TryAcquire(taskID int64, keys []string) CommitLockGuard
	// RegisterWaiter 登记提交等待资格（有效等待轮身份=任务+执行轮：同任务同轮幂等，已
	// 登记保持原位与原唤醒通道；runRound 变化替换旧登记）。返回唤醒信号通道（容量 1，
	// 多次通知合并；同键锁释放即收到信号）
	RegisterWaiter(taskID int64, runRound uint64, keys []string) <-chan struct{}
	// UnregisterWaiter 撤销登记（成功得锁/取消时调用；无登记为空操作）。撤销后把可授予
	// 机会传递给同键的下一位等待者（消除「释放先于登记、撤销吞掉唤醒」的丢失唤醒）
	UnregisterWaiter(taskID int64)
}

// CommitWindowWaiter 执行面策略句柄的提交窗等待能力（可选接口：生产 strategyHandle
// 实现；测试柄未实现时执行面回退直连互斥的阻塞获取）
type CommitWindowWaiter interface {
	// WaitCommitWindow 提交窗互斥等待（释放槽位的等待阶段）：快路径非阻塞尝试；不可得
	// 则原子登记本次执行轮等待资格、释放信号量槽位（挂起期间不挤占并发额度）转「等待中」，
	// 仅在锁可用事件或 RunCtx 取消时尝试（禁忙循环）；唤醒后重新取槽并再次非阻塞尝试。
	// 成功返回凭据（槽位保持持有，提交与补偿全程计入并发）；取消返回 ErrCommitWaitCanceled
	// （槽位保持释放交控制面，等待资格已撤销）；协调能力未装配返回装配缺陷错误
	WaitCommitWindow(keys []string) (CommitLockGuard, error)
}

// WaitCommitWindow 提交窗互斥等待实现（契约见 CommitWindowWaiter）。登记先于释放槽位：
// 自登记起同键释放通知即可达，无「释放落在登记前」的丢失唤醒窗口；快路径与唤醒重试都在
// 登记在身的形态下非阻塞尝试（先到先得，不被后来同身份任务旁路超越）
func (h *strategyHandle) WaitCommitWindow(keys []string) (CommitLockGuard, error) {
	m := h.m
	locks := m.deps.CommitLocks
	if locks == nil {
		return nil, fmt.Errorf("任务 %d 提交窗互斥协调能力未装配（装配缺陷）", m.taskId)
	}
	registered := false
	var wake <-chan struct{}
	for {
		if g := locks.TryAcquire(m.taskId, keys); g != nil {
			if registered {
				locks.UnregisterWaiter(m.taskId)
			}
			return g, nil
		}
		if !registered {
			// 原子登记先行，登记后立即再试一次（登记与首试之间可能已全部空闲且无更早
			// 等待者——该空闲不经任何释放事件，只能就地补试）
			wake = locks.RegisterWaiter(m.taskId, m.runRound, keys)
			registered = true
			continue
		}
		// 已登记仍不可得：释放槽位转既有「等待中」（互斥等待不占执行槽位，复用确认等待
		// 的释放语义），槽位释放即唤醒正常任务队列
		if m.slotHeld {
			m.slotHeld = false
			<-m.semaphore
			m.manager.dispatchFromQueue()
		}
		m.setState(TaskStateWaiting)
		if os.Getenv("LIBSQ_TEST_WAIT_OBSERVE") == "1" {
			logger.Log.Infow("提交等待登记完成", "taskId", m.taskId, "round", m.runRound, "slotHeld", m.slotHeld)
		}
		// 事件驱动等待：同键锁可用唤醒或 RunCtx 取消（暂停/停止按既有控制路径接管）
		select {
		case <-wake:
		case <-m.runCtx.Done():
			locks.UnregisterWaiter(m.taskId)
			return nil, ErrCommitWaitCanceled
		}
		// 唤醒后重取槽（阻塞取槽可被取消打断；取消=槽位保持释放、等待资格撤销交控制面）
		select {
		case m.semaphore <- struct{}{}:
			m.slotHeld = true
		case <-m.runCtx.Done():
			locks.UnregisterWaiter(m.taskId)
			return nil, ErrCommitWaitCanceled
		}
		m.setState(TaskStateProcessing)
		// 回到循环顶部以持槽形态非阻塞重试完整锁范围
	}
}
