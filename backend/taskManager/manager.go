package taskManager

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/library-squirrel/backend/base/logger"
	domain "github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/base/probe"
	"github.com/library-squirrel/backend/downloadCommit"
	"github.com/library-squirrel/backend/shareLock"
	"github.com/library-squirrel/backend/task"
)

// Repository 任务仓储接口（TaskManager 需要的数据库操作——任务核心控制行）
type Repository interface {
	// ListTaskTreeCore 获取任务树核心行列表（只查 task 核心行；树加载路径用，领域数据由执行面策略自取）
	ListTaskTreeCore(ctx context.Context, taskIds []int64, includeStatus ...task.TaskStatusEnum) ([]*domain.Task, error)
	// SetTaskTreeStatus 设置任务树状态
	SetTaskTreeStatus(ctx context.Context, taskIds []int64, status task.TaskStatusEnum, includeStatus ...task.TaskStatusEnum) (int64, error)
	// BatchSetStatus 批量设置任务状态（同时更新 error_message）
	BatchSetStatus(ctx context.Context, statuses map[int64]task.StatusUpdate) error
	// ListBySiteAndSiteWorkID 按 (site_id, site_work_id) 反查关联任务记录（用于作品删除时停止运行中任务）
	ListBySiteAndSiteWorkID(ctx context.Context, siteId int64, siteWorkId string) ([]*domain.Task, error)
}

// WorkTaskProjector 作品任务领域行窄投影（作品任务领域行仓储实现，装配注入）：活跃插件计数先取
// 内存活跃任务集，再经投影批量读领域行按插件身份内存过滤（调用频率=插件停用/换版拦截，低频）
type WorkTaskProjector interface {
	ListByIds(ctx context.Context, ids []int64) (map[int64]*domain.WorkTask, error)
}

// PluginTaskIdentity 插件任务身份（作品任务领域行窄投影载荷，仅存通知跳过判定所需的两键）：
// 插件公开 ID 与作品拉取扩展条目 ID，随任务行创建落定、生命周期内不变。身份不确定（领域行
// 缺失或字段未填）以身份指针为 nil 表达——契约判定一律保守通知
type PluginTaskIdentity struct {
	PluginPublicId    string
	PluginExtensionId string
}

// PluginIdentitySource 插件任务身份窄投影（作品任务领域行仓储实现，装配注入）：树装载时按
// 装载行集一次分块批量读插件身份（调用频率=开始/重试装载，每次控制操作至多一轮），供
// 暂停/停止的中断通知跳过判定按（插件, 条目）寻址能力——暂停路径不得为判定逐任务查库
type PluginIdentitySource interface {
	ListPluginIdentities(ctx context.Context, ids []int64) (map[int64]PluginTaskIdentity, error)
}

// InterruptContractSource 中断通知跳过的插件契约查询（清单声明面能力，extension.Loader 实现，
// 装配注入）：按插件公开 ID 与作品拉取扩展条目 ID 查询已加载清单是否声明 interruptOnlyAfter
// Execution。返回 false（未加载/条目缺失/未声明/条目停用/身份不确定）一律保守照发通知
type InterruptContractSource interface {
	InterruptOnlyAfterExecution(pluginPublicId, extensionId string) bool
}

// StagingCleaner 任务下载暂存目录清理（task 模块暂存基建提供，装配注入）：work 删除链治理
// 调用——作品资源即删，残留暂存会在任务恢复时误续传已删作品的下载产物
type StagingCleaner interface {
	CleanStagingByTaskIds(ctx context.Context, taskIds []int64) error
}

// Manager 任务管理器
type Manager struct {
	// 任务Map（所有运行中的任务）
	taskMap map[int64]*ManagedTask
	// taskOwners taskId → 当前执行对象（旧轮迟到写阻断：批量/终态写前确认对象仍是当前对象）
	taskOwners sync.Map
	// 父任务Map
	parentMap map[int64]*ParentTask
	// 等待信号量的任务队列（FIFO）
	waitingQueue []*ManagedTask
	// 等待队列成员登记（taskId → 排队对象，与 waitingQueue 在同一管理器锁内同步维护）：
	// 入队、出队、批量摘队、拒投恢复、孤立唤醒清理、关闭清空共用登记规则——成员资格
	// 直接核对 O(1)，离开 Waiting 时无登记即走快速路径，不再全队列扫描
	queuedSet map[int64]*ManagedTask
	// 在途唤醒登记：taskId → 本次排队标识。同一排队至多一个在途唤醒；可用空槽数按登记数
	// 扣减（只约束唤醒发送量，实际槽位仍由信号量决定），投递结果反馈后核销或撤销
	pendingWake map[int64]uint64
	// 排队标识分配（每次进入等待队列递增；0 表示不在队列）
	queueTokenSeq atomic.Uint64
	// 互斥锁
	mu sync.RWMutex
	// 优雅关闭标记
	shuttingDown atomic.Bool
	// 批量状态写入（行携带分配时的单调持久化写入版本）
	pendingStatusUpdates   map[int64]pendingStatusEntry
	pendingProgressUpdates map[int64]*taskScheduleDTO
	pendingMu              sync.Mutex
	flushCh                chan struct{}
	closeCh                chan struct{}
	flushDone              chan struct{}
	// 持久化写入版本分配：每个可持久化状态写入一个独立于前端订阅进度版本（stateVersion）
	// 的单调版本，登记阶段与数据库提交阶段用同一版本证明；下载进度变化不推进本版本
	persistGenSeq atomic.Uint64
	// 最近成功提交的持久化版本（taskId → gen，pendingMu 保护）：稳定态写入提交后记录，
	// 供登记等待时判定「同状态已提交版本直接复用」，不创建虚假写入
	committedGen map[int64]uint64
	// 在途持久化等待（taskId → 等待者链，pendingMu 保护）：等待该任务当前未提交稳定态
	// 写入的提交/取代/缺行结果；仅保留活动对象与在途等待的必要信息，发射或清理后即释放
	persistWaits map[int64][]*persistWaiter

	// 信号量（控制并发数）
	semaphore   chan struct{}
	maxParallel int

	// 任务类型执行面策略表（task_type → 策略；构造时注入，运行期只读）
	strategies map[string]ExecutionStrategy

	// 作品任务领域行窄投影（活跃插件计数用）
	workTaskProjector WorkTaskProjector
	// 任务下载暂存目录清理（work 删除链治理调用）
	stagingCleaner StagingCleaner

	// 任务事件推送器
	pusher TaskEventPusher

	// Repository（任务数据库操作）
	repo Repository

	// 共享依赖（透传给 ManagedTask）
	deps *TaskDeps
	// 等待用户确认的任务（WaitingForInput 状态，已释放信号量）
	waitingForInputMap map[int64]*ManagedTask
	waitingForInputMu  sync.Mutex
	// 等待确认请求标识分配（每次进入确认等待递增）
	confirmRequestSeq atomic.Uint64

	// 程序退出阻断点（窗口销毁后、进程退出前由 app 调用 WaitAll；其他模块的退出前收尾
	// 经同一 gate 注册）。构造时自注册本模块的优雅关闭阻断项
	shutdownGate *ShutdownGate

	// 执行轮次标识分配（每个新任务对象/父树实例一个新轮次）
	roundSeq atomic.Uint64
	// 运行态快照索引（与 taskMap/parentMap 同步维护，供订阅/有界推送在不取主锁的情况下读取）
	runtimeMu    sync.RWMutex
	runtimeIndex map[int64]any
	// 最近移除记录（独立于桌面推送，供外部快照按需读取移除字段与订阅移除事件补取）
	removalMu            sync.Mutex
	removedTaskEntries   []*removedRuntimeEntry
	removedParentEntries []*removedRuntimeEntry
	// 任务订阅服务（桌面有界推送装配时注入；旧推送模式下为 nil）
	subscriptionHub atomic.Pointer[TaskSubscriptionHub]
	// 父任务汇总重建次数（正常增量维护路径恒为零，用于观测是否退化为重扫）
	parentSummaryRebuilds atomic.Uint64
	// 控制请求测点关联标识分配（pause/resume/stop/按插件终止各自递增；仅观测标注，
	// 不参与业务分支——同一次控制请求的投递/消费/应答/摘队事件按此标识关联）
	reqSeq atomic.Uint64
}

// TaskConfirmRequestItem 一条当前等待用户确认的冲突作品项（按子任务+确认请求标识归属）
type TaskConfirmRequestItem struct {
	TaskID           int64    `json:"taskId"`
	TaskName         string   `json:"taskName"`
	ConfirmRequestID string   `json:"confirmRequestId"`
	Round            uint64   `json:"round"`
	ExistingWorkID   int64    `json:"existingWorkId"`
	ExistingWorkName string   `json:"existingWorkName"`
	ConflictRoles    []string `json:"conflictRoles"`
}

// TaskConfirmRequestPage 当前待确认列表分页结果
type TaskConfirmRequestPage struct {
	Items      []TaskConfirmRequestItem `json:"items"`
	Total      int                      `json:"total"`
	PageNumber int                      `json:"pageNumber"`
	PageSize   int                      `json:"pageSize"`
}

// removalLedgerLimit 外部快照/订阅移除补取保留的最近移除条数
const removalLedgerLimit = 512

// removedRuntimeEntry 一条被移除任务的运行态快照（含执行轮次与版本）
type removedRuntimeEntry struct {
	runtime TaskRuntime
	item    *TaskSnapshotItem
}

// NewManager 创建任务管理器。
// builtinStrategies 任务类型执行面策略表（task_type → 策略；可为 nil=无注册类型）；
// workTaskProjector/stagingCleaner 为作品任务领域行窄访问与暂存治理（可为 nil=活跃插件计数
// 恒零/清理跳过，测试用）
func NewManager(maxParallel int, repo Repository, pusher TaskEventPusher, deps *TaskDeps, builtinStrategies map[string]ExecutionStrategy, workTaskProjector WorkTaskProjector, stagingCleaner StagingCleaner) *Manager {
	if builtinStrategies == nil {
		builtinStrategies = make(map[string]ExecutionStrategy)
	}
	m := &Manager{
		taskMap:                make(map[int64]*ManagedTask),
		parentMap:              make(map[int64]*ParentTask),
		runtimeIndex:           make(map[int64]any),
		waitingQueue:           make([]*ManagedTask, 0),
		queuedSet:              make(map[int64]*ManagedTask),
		pendingWake:            make(map[int64]uint64),
		maxParallel:            maxParallel,
		semaphore:              make(chan struct{}, maxParallel),
		pendingStatusUpdates:   make(map[int64]pendingStatusEntry),
		pendingProgressUpdates: make(map[int64]*taskScheduleDTO),
		committedGen:           make(map[int64]uint64),
		persistWaits:           make(map[int64][]*persistWaiter),
		flushCh:                make(chan struct{}, 1),
		closeCh:                make(chan struct{}),
		flushDone:              make(chan struct{}),
		repo:                   repo,
		pusher:                 pusher,
		strategies:             builtinStrategies,
		workTaskProjector:      workTaskProjector,
		stagingCleaner:         stagingCleaner,
		deps:                   deps,
		waitingForInputMap:     make(map[int64]*ManagedTask),
		shutdownGate:           NewShutdownGate(),
	}
	// 任务模块自注册退出阻断项：优雅关闭（暂停全部瞬态任务、等待稳态并终刷落盘）——
	// 程序退出必须等全部任务真正暂停完成后再继续
	m.shutdownGate.Register("taskManager.gracefulShutdown", m.GracefulShutdown)
	go m.flushLoop()
	return m
}

// ShutdownGate 返回程序退出阻断点：app 在窗口销毁后、进程退出前调用其 WaitAll 有界等待
// 全部注册项完成；其他模块的退出前收尾经同一 gate 注册，不各自另写等待
func (m *Manager) ShutdownGate() *ShutdownGate {
	return m.shutdownGate
}

// StartTaskTrees 批量启动任务(全量执行)
func (m *Manager) StartTaskTrees(ctx context.Context, taskIds []int64) error {
	return m.startTaskTrees(ctx, taskIds)
}

// startTaskTrees 开始执行多个任务树(开始/重试入口;重试=按各任务已记录的执行模式再来一次)
func (m *Manager) startTaskTrees(ctx context.Context, taskIds []int64) error {
	return m.loadAndStartTaskTrees(ctx, taskIds, false)
}

// resumeTaskTrees 恢复执行多个任务树（恢复入口）
// 所有任务执行的唯二入口之一，skipTerminal 跳过已终态子任务;按各任务已记录的执行模式恢复
func (m *Manager) resumeTaskTrees(ctx context.Context, taskIds []int64) error {
	return m.loadAndStartTaskTrees(ctx, taskIds, true)
}

// loadAndStartTaskTrees 从数据库加载多个任务树并启动（只查任务核心行——领域数据由执行面策略
// 按 taskId 自取；板块模式唯一源=作品任务领域行持久化字段，重下载入口先行写行）
// skipTerminal 为 true 时跳过已终态（Finished/Failed/PartlyFinished）的子任务，仅 Resume 使用
// 多根：一次 ListTaskTreeCore 查询，按 DB 真实父子关系构建内存树
func (m *Manager) loadAndStartTaskTrees(ctx context.Context, taskIds []int64, skipTerminal bool) error {
	if len(taskIds) == 0 {
		return nil
	}
	// 优雅关闭开始后拒绝新启动/恢复/重试：关闭阶段任务一律走向暂停与收尾，不接受新执行轮次
	// （actor 侧对已投递的运行命令同步拒绝——canAcceptNewRun 核对关闭标记，双面收口）
	if m.shuttingDown.Load() {
		return ErrManagerShuttingDown
	}
	logger.Log.Infof("loadAndStartTaskTrees: taskIds=%v, skipTerminal=%v", taskIds, skipTerminal)
	// 测点：批量启动/恢复接口的进入时点与树装载分段（skipTerminal=true 即恢复入口）
	probe.Emit("trees_load", map[string]any{
		"phase": "enter", "ids": len(taskIds), "ids_cap": probe.CutIds(taskIds, 50), "skip_terminal": skipTerminal,
	})

	// 1. 共享一次任务树核心行查询
	treeSpan := probe.Start("tree_load", map[string]any{"ids": len(taskIds)})
	tasks, err := m.repo.ListTaskTreeCore(ctx, taskIds)
	if err != nil {
		treeSpan.End(map[string]any{"err": true, "err_msg": err.Error()})
		logger.Log.Errorf("loadAndStartTaskTrees: ListTaskTreeCore 失败: %v", err)
		return err
	}
	treeSpan.End(map[string]any{"rows": len(tasks)})
	logger.Log.Infof("loadAndStartTaskTrees: 查询到 %d 条任务记录", len(tasks))
	if len(tasks) == 0 {
		return ErrTaskTreeNotFound
	}

	taskById := make(map[int64]*domain.Task, len(tasks))
	for _, t := range tasks {
		taskById[t.ID] = t
	}

	// 创建状态守卫：请求任务所属树尚未创建完成（创建中/待清理）时，整批执行操作在派发前
	// 拒绝——未完成树的行集仍在增长，执行半截树不可预期
	if err := ensureTreesCreationFinished(taskById, taskIds); err != nil {
		return err
	}
	// 下载提交记录保护守卫：存在未收口提交记录的叶任务（或保护范围无法确定）整批拒绝派发，
	// 不创建任务对象、不消费槽位；其余无关任务的请求照常执行（各自装载面独立判定）
	if err := m.checkDownloadCommitProtection(ctx, tasks); err != nil {
		return err
	}

	// 插件身份投影（仅开始/重试装载，一次分块窄投影）：显式开始按当前执行轮次初始化执行
	// 经历，其中从未实际执行的任务在中断通知跳过判定时按（插件, 条目）寻址契约声明——
	// 身份须在派发前随装载一次取得，暂停路径不得逐任务查库。恢复装载的目标均为未知经历
	// （保守照发通知），无需身份。投影失败不阻塞装载：身份缺失按保守通知
	var identities map[int64]PluginTaskIdentity
	if !skipTerminal {
		identities = m.loadPluginIdentities(ctx, tasks)
	}

	// 2. 重复执行保护改由创建层 claimTask/claimParent 原子保证(取代快照,消除 TOCTOU);
	//    循环内仅做实时 isUnitLoaded 检查以跳过已加载单元。

	// 3. 确定处理单元并去重：独立任务为自身 taskId，叶子/父任务为其 actualParentId
	// 同父多叶子归一为同一单元，跳过已运行的单元
	processedUnits := make(map[int64]struct{})
	// parentUnitId → 需 dispatch 的叶子集合(unitLeaf 触发;nil/空=整树 Start,dispatch 全部子任务)
	leafIdsPerParent := make(map[int64]map[int64]struct{})
	// 显式入选启动请求的父单元集合：父任务在请求内即整树语义（操作父任务=作用于全部
	// 子任务），其叶子集合不收窄派发面——显式子集只在没有父任务入选时限定派发范围
	wholeTreeParents := make(map[int64]struct{})
	var standaloneChildren []*ManagedTask
	var parentUnits []int64

	for _, taskId := range taskIds {
		rootTask := taskById[taskId]
		if rootTask == nil {
			continue
		}

		kind := classifyTaskUnit(rootTask)
		var unitId int64
		switch kind {
		case unitStandalone:
			unitId = taskId
		case unitLeaf:
			unitId = rootTask.Pid.Int64
		case unitParent:
			unitId = taskId
			wholeTreeParents[unitId] = struct{}{}
		}

		// unitLeaf 先累积到所属父单元的叶子集合(须在单元去重与 loaded 跳过之前,保证同父多叶子都记录、
		// 且父已 loaded 时仍累积,供 processParentUnit 重新纳入)
		if kind == unitLeaf {
			if leafIdsPerParent[unitId] == nil {
				leafIdsPerParent[unitId] = make(map[int64]struct{})
			}
			leafIdsPerParent[unitId][taskId] = struct{}{}
		}
		// 重复执行保护:独立单元已 loaded 则跳过重复加载。unitLeaf 与父单元不跳过——
		// 父已 loaded 时经 processParentUnit 的 claim 输者路径补派从未派发的滞留兄弟
		// (叶子单启后整树加载驻留 Created 的兄弟),unitLeaf 请求叶子同路径重新纳入。
		// 创建层 claimTask/claimParent 保证并发安全,此处 isUnitLoaded 仅作快路径优化。
		if kind == unitStandalone && m.isUnitLoaded(unitId, true) {
			logger.Log.Infof("loadAndStartTaskTrees: 单元 %d 已在运行，跳过", unitId)
			continue
		}
		// 同单元去重
		if _, processed := processedUnits[unitId]; processed {
			continue
		}
		processedUnits[unitId] = struct{}{}

		if kind == unitStandalone {
			child, _ := m.buildOrReuseChild(rootTask, skipTerminal, identities)

			if child == nil {
				// 已终态，直接持久化当前状态
				finalState := TaskState(rootTask.Status)
				if isStableState(finalState) {
					m.addToPending(unitId, task.TaskStatusEnum(finalState), "", "")
				}
				continue
			}
			standaloneChildren = append(standaloneChildren, child)
		} else {
			parentUnits = append(parentUnits, unitId)
		}
	}

	// 3. 处理各父任务单元，收集需调度的子任务
	allToCheck := make([]*ManagedTask, 0, len(standaloneChildren)+len(parentUnits)*4)
	allToCheck = append(allToCheck, standaloneChildren...)
	for _, parentId := range parentUnits {
		// 父任务显式入选=整树派发（叶子集合不收窄）；仅叶子入选时按叶子集合限定
		leafSet := leafIdsPerParent[parentId]
		if _, wholeTree := wholeTreeParents[parentId]; wholeTree {
			leafSet = nil
		}
		allToCheck = append(allToCheck, m.processParentUnit(tasks, taskById, parentId, skipTerminal, leafSet, identities)...)
	}

	// 4. 分发（受信号量控制；查重在执行面策略内按任务逐个进行——命中冲突经执行内挂起等待用户答复）
	for _, child := range allToCheck {
		m.dispatch(child)
	}

	// 测点：本批派发完成时点（子任务批次尺寸的派发面口径，与 tree_load.rows 对照）
	probe.Emit("trees_load", map[string]any{"phase": "return", "dispatched": len(allToCheck)})

	return nil
}

// ensureTreesCreationFinished 执行入口创建状态守卫：按请求任务 ID 解析所属父任务（子任务→所属父，
// 父任务/独立任务→自身），任一所属树的创建状态非可执行（创建中/待清理）即报错——直接请求子任务
// 同样检查父任务。数据来自已装载的任务树核心行（ListTaskTreeCore 返回行含创建状态列）
func ensureTreesCreationFinished(taskById map[int64]*domain.Task, taskIds []int64) error {
	checked := make(map[int64]struct{}, len(taskIds))
	blocked := make([]int64, 0)
	for _, taskId := range taskIds {
		rootTask := taskById[taskId]
		if rootTask == nil {
			continue
		}
		owner := taskId
		if rootTask.Pid.Valid && rootTask.Pid.Int64 > 0 {
			owner = rootTask.Pid.Int64
		}
		if _, done := checked[owner]; done {
			continue
		}
		checked[owner] = struct{}{}
		if ownerRow := taskById[owner]; ownerRow != nil && ownerRow.CreationStatus != domain.TaskCreationExecutable {
			blocked = append(blocked, owner)
		}
	}
	if len(blocked) == 0 {
		return nil
	}
	return fmt.Errorf("%w（父任务 %v）", ErrTreeCreationUnfinished, blocked)
}

// guardTreesForDispatch 派发前的创建状态守卫（读库形态）：装载请求任务的任务树核心行后
// 应用同一守卫。开始/重下载入口在写板块选择等执行设置前调用，未完成树不产生任何副作用
func (m *Manager) guardTreesForDispatch(ctx context.Context, taskIds []int64) error {
	if len(taskIds) == 0 {
		return nil
	}
	tasks, err := m.repo.ListTaskTreeCore(ctx, taskIds)
	if err != nil {
		return err
	}
	if len(tasks) == 0 {
		return nil // 请求 ID 无行：交由后续树装载路径返回既有 NotFound 语义
	}
	taskById := make(map[int64]*domain.Task, len(tasks))
	for _, t := range tasks {
		taskById[t.ID] = t
	}
	if err := ensureTreesCreationFinished(taskById, taskIds); err != nil {
		return err
	}
	return m.checkDownloadCommitProtection(ctx, tasks)
}

// checkDownloadCommitProtection 下载提交记录保护守卫（读库形态，派发/写执行设置前调用）：
// 装载行内的叶任务（非父任务）任一有未收口提交记录即拒绝整批，错误经 errors.Is 可判定。
func (m *Manager) checkDownloadCommitProtection(ctx context.Context, tasks []*domain.Task) error {
	if m.deps == nil || m.deps.DownloadCommits == nil {
		return nil
	}
	blocked := make([]int64, 0)
	var firstErr error
	for _, t := range tasks {
		if classifyTaskUnit(t) == unitParent {
			continue
		}
		if err := m.deps.DownloadCommits.CheckExecutionAllowed(ctx, t.ID); err != nil {
			blocked = append(blocked, t.ID)
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	if len(blocked) == 0 {
		return nil
	}
	return fmt.Errorf("任务 %v 暂不可执行: %w", blocked, firstErr)
}

// processParentUnit 处理一个父任务单元:创建层 claim 父任务后构建其直接子任务（整树加载到 children 供聚合）。
// leafSet 非空时仅返回集合内的子任务(单独 Start 选中叶子:整树加载但只 dispatch 这些叶子,其余兄弟 Created 不 dispatch);
// leafSet 为 nil 时返回全部子任务(整树 Start)。并发开始同一父任务时输者(claim 失败)直接返回 nil;
// 所有子任务已终态时计算父任务最终状态、回退 claim、推送移除,返回 nil。
// identities 为本批装载的插件任务身份投影（显式开始/重试装载时非 nil，见 loadPluginIdentities）
func (m *Manager) processParentUnit(tasks []*domain.Task, taskById map[int64]*domain.Task, actualParentId int64, skipTerminal bool, leafSet map[int64]struct{}, identities map[int64]PluginTaskIdentity) []*ManagedTask {
	parentTaskName := ""
	if parentEntity := taskById[actualParentId]; parentEntity != nil && parentEntity.TaskName.Valid {
		parentTaskName = parentEntity.TaskName.String
	}

	// 创建层 claim:赢家构建子任务;输者(父单元已在运行)复用 parentTask,按请求范围补派——
	// 整树 Start/Resume(leafSet 空,skipTerminal=true)补派从未派发的滞留兄弟;单独请求叶子
	// (leafSet 非空)重纳请求叶子;整树重试(leafSet 空,skipTerminal=false)按重试语义逐叶重派
	// (终态重建重跑、暂停恢复、驻留未派发补投)——与冷载重试同语义,不得静默零派发
	// (tree-mixed2 缺口修复:父/叶仍驻留内存 Paused 时整树重试零派发)
	parentTask, created := m.claimParent(actualParentId, parentTaskName)
	if !created {
		// 父单元已在运行:整树 Start/Resume(leafSet 空)不重复加载;重试语义(skipTerminal=false)
		// 整树重派;单独请求叶子(leafSet 非空)重纳请求叶子
		if len(leafSet) == 0 {
			if skipTerminal {
				return m.collectUndispatchedChildren(parentTask)
			}
			treeLeaves := make(map[int64]struct{}, len(parentTask.GetChildren())+4)
			for _, t := range tasks {
				if t.Pid.Valid && t.Pid.Int64 == actualParentId {
					treeLeaves[t.GetID()] = struct{}{}
				}
			}
			return m.reinjectLeaves(parentTask, taskById, treeLeaves, identities)
		}
		return m.reinjectLeaves(parentTask, taskById, leafSet, identities)
	}

	for _, t := range tasks {
		if t.Pid.Valid && t.Pid.Int64 == actualParentId {
			if child, _ := m.buildOrReuseChild(t, skipTerminal, identities); child != nil {
				parentTask.AddChild(child)
			}
		}
	}

	// 所有子任务已终态（仅 skipTerminal=true 时可能出现）
	if len(parentTask.GetChildren()) == 0 {
		finalState := m.computeParentFinalState(tasks, actualParentId)
		if isStableState(finalState) {
			m.addToPending(actualParentId, task.TaskStatusEnum(finalState), "", "")
		}
		// claim 了但立即终态:回退 claim,避免 parentMap 残留导致重启误判"已在运行"
		m.mu.Lock()
		delete(m.parentMap, actualParentId)
		m.unregisterRuntimeLocked(actualParentId)
		removedRuntime := parentTask.runtimeSnapshot()
		removedRuntime.State = finalState
		m.recordRemovedRuntime(removedRuntime)
		m.mu.Unlock()
		m.deps.Pusher.PushParentStateChange(actualParentId, parentTaskName, finalState)
		m.deps.Pusher.PushParentTaskRemove([]int64{actualParentId})
		return nil
	}

	// leafSet 非空:整树已加载到 children(供聚合/完成判定),仅 dispatch 集合内的叶子
	if len(leafSet) > 0 {
		toDispatch := make([]*ManagedTask, 0, len(leafSet))
		for _, c := range parentTask.GetChildren() {
			if _, ok := leafSet[c.taskId]; ok {
				toDispatch = append(toDispatch, c)
			}
		}
		return toDispatch
	}
	return parentTask.GetChildren()
}

// collectUndispatchedChildren 收集父单元内已加载(claim)但从未派发的子任务:
// Created 且 actor 未启动(叶子单启路径整树加载驻留的兄弟)。整树 Start 请求命中
// 已加载父单元时补派它们;已派发的运行/终态子任务不动(重复开始幂等、终态重跑属重试语义)。
func (m *Manager) collectUndispatchedChildren(parent *ParentTask) []*ManagedTask {
	var out []*ManagedTask
	for _, child := range parent.GetChildren() {
		if !child.actorStarted.Load() && child.GetState() == TaskStateCreated {
			out = append(out, child)
		}
	}
	return out
}

// reinjectLeaves 把请求的叶子重新纳入已运行的父单元(claimParent 输者路径)。
// 终态子任务(Finished/Failed,已从 taskMap 清理、actor 已退出):buildOrReuseChild 重建新对象,
// AddChild 覆盖 children 中的旧终态对象,返回者统一交 dispatch 重跑。
// 从未派发的子任务(Created 且 actor 未启动,叶子单启路径驻留):直接返回交 dispatch 补投 cmdStart。
// 已派发且暂停的子任务(Paused/Pausing,仍在 taskMap 等待恢复):纳入派发——dispatch 对暂停者
// 投 cmdResume(与赢家路径复用内存对象后 dispatch 的行为、与冷载 Paused 行经恢复信号的续传
// 语义一致;tree-mixed2 缺口修复:整树重试遇内存 Paused 成员零派发)。
// 其余非终态子任务(Processing/Waiting 等)一律跳过:
//  1. 对运行中任务重投开始会重入其查重/板块组合执行,破坏运行中任务;
//  2. 对 Processing/Waiting "开始"属幂等/语义模糊,跳过最安全。
func (m *Manager) reinjectLeaves(parent *ParentTask, taskById map[int64]*domain.Task, leafSet map[int64]struct{}, identities map[int64]PluginTaskIdentity) []*ManagedTask {
	out := make([]*ManagedTask, 0, len(leafSet))
	for leafId := range leafSet {
		t := taskById[leafId]
		if t == nil {
			continue
		}
		if isTerminalState(TaskState(t.Status)) {
			// 终态已从 taskMap 清理→claimTask 重建新对象;skipTerminal=false 表示用户显式请求、不跳过
			child, _ := m.buildOrReuseChild(t, false, identities)
			if child == nil {
				continue
			}
			parent.AddChild(child) // 覆盖 children 中的旧终态对象(其 actor 已退出、无在途命令)
			out = append(out, child)
			continue
		}
		child, ok := parent.GetChild(leafId)
		if !ok {
			continue
		}
		// 从未派发(整树加载驻留):交 dispatch 补投 cmdStart
		if !child.actorStarted.Load() && child.GetState() == TaskStateCreated {
			out = append(out, child)
			continue
		}
		// 已派发且暂停:交 dispatch 投 cmdResume(恢复语义,重试与恢复对暂停成员同一收口)
		if s := child.GetState(); s == TaskStatePaused || s == TaskStatePausing {
			out = append(out, child)
		}
	}
	return out
}

// buildOrReuseChild 构建子任务 ManagedTask(创建层 claim 保证对象唯一)。
// skipTerminal 为 true 时跳过已终态(Finished/Failed/PartlyFinished)的子任务。
// 返回的第二个 bool 表示是否为本次创建(输者复用赢家对象时为 false)。
// 恢复任务的续传判定不经此处——由恢复信号（执行进入策略前的实时内存状态==Paused）与作品
// 领域行的 pending 在执行面会合。
// identities 为本批装载的插件任务身份投影（可 nil）：仅本次新建的对象写入身份并按明确新
// 执行轮次初始化执行经历——复用赢家对象时不动其既有经历与身份
func (m *Manager) buildOrReuseChild(t *domain.Task, skipTerminal bool, identities map[int64]PluginTaskIdentity) (*ManagedTask, bool) {
	dbState := TaskState(t.Status)

	// 跳过已终态的子任务（仅 Resume 场景需要）
	if skipTerminal && (dbState == TaskStateFinished || dbState == TaskStateFailed || dbState == TaskStatePartlyFinished) {
		return nil, false
	}

	mt, created := m.claimTask(t)
	if mt == nil {
		return nil, false
	}
	if created {
		if id, ok := identities[t.GetID()]; ok {
			// 并发装载下另一调用方可能先于本写入完成派发：CAS 只取先到者（两方写值同源相同）
			mt.pluginIdentity.CompareAndSwap(nil, &id)
		}
		// 执行经历按明确新执行轮次初始化（仅显式开始/重试装载，且对象为本次新建）：
		// Created 行=从未派发的明确新开始、终态行=重试重建，均为本执行轮次的「从未执行」；
		// Paused 行无法区分执行前暂停与执行中暂停（跨会话），保守未知。
		// 并发装载下本置位可能晚于另一调用方对同一对象的派发：CAS 只在未知态生效，
		// 不回退已被执行轮次置位的「已执行」
		if !skipTerminal && dbState != TaskStatePaused {
			mt.execHistory.CompareAndSwap(int32(execHistoryUnknown), int32(execHistoryNever))
		}
	}
	return mt, created
}

// loadPluginIdentities 树装载的插件任务身份投影：按装载行集一次批量窄投影（分块在仓储内），
// 行缺失/字段空的条目不写入映射（身份不确定→契约判定保守通知）。身份源未装配或查询失败
// 返回空映射，不阻塞装载——通知跳过判定按保守路径照发
func (m *Manager) loadPluginIdentities(ctx context.Context, tasks []*domain.Task) map[int64]PluginTaskIdentity {
	ids := make([]int64, 0, len(tasks))
	for _, t := range tasks {
		ids = append(ids, t.GetID())
	}
	if len(ids) == 0 {
		return nil
	}
	deps := m.deps
	if deps == nil || deps.PluginIdentity == nil {
		return nil
	}
	identities, err := deps.PluginIdentity.ListPluginIdentities(ctx, ids)
	if err != nil {
		logger.Log.Warnf("[TaskManager] 插件任务身份投影失败（通知跳过判定按保守通知）: %v", err)
		return nil
	}
	return identities
}

// computeParentFinalState 从 DB 任务记录计算父任务的最终状态
// 当所有子任务都已终态时调用，无需创建 ManagedTask 即可确定父任务状态
func (m *Manager) computeParentFinalState(tasks []*domain.Task, parentId int64) TaskState {
	var finished, failed int
	total := 0
	for _, t := range tasks {
		if t.Pid.Valid && t.Pid.Int64 == parentId {
			total++
			switch TaskState(t.Status) {
			case TaskStateFinished:
				finished++
			case TaskStateFailed:
				failed++
			default:
				panic("unhandled default case")
			}
		}
	}
	if total == 0 {
		return TaskStateFinished
	}
	switch {
	case finished == total:
		return TaskStateFinished
	case failed == total:
		return TaskStateFailed
	case finished > 0:
		return TaskStatePartlyFinished
	default:
		return TaskStateFailed
	}
}

// dispatch 任务进入执行的入口:首次 dispatch(actorStarted CAS)投 cmdStart 启动执行;
// 已 dispatch 的任务若处于 Paused/Pausing 投 cmdResume(恢复),其他幂等返回 false。
// actor goroutine 由 NewManagedTask 启动,此处只投首条/恢复命令;槽位获取移入 actor 内部。
func (m *Manager) dispatch(task *ManagedTask) bool {
	if !task.actorStarted.CompareAndSwap(false, true) {
		if s := task.GetState(); s == TaskStatePaused || s == TaskStatePausing {
			task.postCmd(taskCmd{kind: cmdResume})
			return true
		}
		return false
	}
	task.postCmd(taskCmd{kind: cmdStart})
	return true
}

// dispatchFromQueue 信号量槽位释放后的等待队列唤醒：锁内按队列顺序选择「本次排队尚无在途
// 唤醒」的等待任务，按可用空槽数（扣除在途唤醒登记）登记在途后锁外逐个投递内部唤醒命令。
// 同一次排队至多一个在途唤醒，连续释放的多个空槽可依次选中不同等待者；在途扣减只约束
// 发送量，实际槽位仍由信号量决定
func (m *Manager) dispatchFromQueue() {
	type queuedWake struct {
		task  *ManagedTask
		token uint64
	}
	var start time.Time
	if probe.On() {
		start = time.Now()
	}
	m.mu.Lock()
	queueLen := len(m.waitingQueue)
	avail := cap(m.semaphore) - len(m.semaphore) - len(m.pendingWake)
	if avail < 0 {
		avail = 0
	}
	wakes := make([]queuedWake, 0, avail)
	scanned := 0
	for _, t := range m.waitingQueue {
		if avail == 0 {
			break
		}
		scanned++
		if _, inFlight := m.pendingWake[t.taskId]; inFlight {
			continue
		}
		token := t.queueToken.Load()
		m.pendingWake[t.taskId] = token
		wakes = append(wakes, queuedWake{task: t, token: token})
		avail--
	}
	m.mu.Unlock()
	// 测点：槽位释放后的队列调度（扫描面与唤醒数、管理器锁持有时长——批量摘队优化的对照面）
	if probe.On() {
		probe.Emit("queue_dispatch", map[string]any{
			"queue_len": queueLen, "scanned": scanned, "wakes": len(wakes),
			"hold_ms": probe.Ms(time.Since(start)),
		})
	}
	for _, w := range wakes {
		logger.Log.Debugf("[TaskManager] 唤醒等待队列任务 %d (排队标识 %d)", w.task.taskId, w.token)
		m.postWake(w.task, w.token)
	}
}

// nextQueueToken 分配本次排队标识（调用方持 m.mu，随队列登记一并发布）
func (m *Manager) nextQueueToken() uint64 {
	return m.queueTokenSeq.Add(1)
}

// nextProbeReq 分配本次控制请求的测点关联标识（测点关闭时返回空串不产生计数）
func (m *Manager) nextProbeReq(op string) string {
	if !probe.On() {
		return ""
	}
	return fmt.Sprintf("%s-%d", op, m.reqSeq.Add(1))
}

// ctrlProbeStats 一次批量控制请求的测点聚合（目标分类计数、摘队调用/扫描/命中、拒投数）。
// 仅测点开启时创建，各字段由投递 goroutine 并发累加（互斥保护，测点路径不参与业务判定）
type ctrlProbeStats struct {
	mu               sync.Mutex
	classes          map[string]int
	removalCalls     int
	removalScanTotal int
	removalHit       int
	rejected         int
}

func newCtrlProbeStats() *ctrlProbeStats {
	return &ctrlProbeStats{classes: make(map[string]int)}
}

func (s *ctrlProbeStats) addClass(class string) {
	s.mu.Lock()
	s.classes[class]++
	s.mu.Unlock()
}

func (s *ctrlProbeStats) addRemoval(removed bool, scanLen int) {
	s.mu.Lock()
	s.removalCalls++
	s.removalScanTotal += scanLen
	if removed {
		s.removalHit++
	}
	s.mu.Unlock()
}

// addRemovalBatch 批量摘队聚合：一次摘队调用（一次扫描）移除 removedCount 个目标
func (s *ctrlProbeStats) addRemovalBatch(removedCount int, scanLen int) {
	s.mu.Lock()
	s.removalCalls++
	s.removalScanTotal += scanLen
	s.removalHit += removedCount
	s.mu.Unlock()
}

func (s *ctrlProbeStats) addRejected() {
	s.mu.Lock()
	s.rejected++
	s.mu.Unlock()
}

func (s *ctrlProbeStats) snapshot() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return map[string]any{
		"classes": s.classes, "removal_calls": s.removalCalls,
		"removal_scan_total": s.removalScanTotal, "removal_hit": s.removalHit,
		"rejected": s.rejected,
	}
}

// probeTargetClass 控制操作目标分类的事件字段名（仅测点标注用）：未派发 Created、终态、
// 等待队列、等待确认、处理中、暂停中、停止中等逐类计数
func probeTargetClass(t *ManagedTask) string {
	if !t.actorStarted.Load() && t.GetState() == TaskStateCreated {
		return "created_undispatched"
	}
	switch t.GetState() {
	case TaskStateCreated:
		return "created"
	case TaskStateWaiting:
		return "waiting"
	case TaskStateWaitingForInput:
		return "waiting_for_input"
	case TaskStateProcessing:
		return "processing"
	case TaskStatePausing:
		return "pausing"
	case TaskStatePaused:
		return "paused"
	case TaskStateStopping:
		return "stopping"
	case TaskStateFinished:
		return "finished"
	case TaskStateFailed:
		return "failed"
	case TaskStatePartlyFinished:
		return "partly_finished"
	}
	return "unknown"
}

// wakeRetryAttempts/wakeRetryInterval 内部唤醒投递的有界重试参数：命令通道忙时按间隔重试，
// 耗尽后撤销在途登记、留待下次槽位释放重新调度
const (
	wakeRetryAttempts = 50
	wakeRetryInterval = 2 * time.Millisecond
)

// postWake 投递内部唤醒命令；命令通道忙时转后台有界重试（重试期间在途登记保留，持续约束
// 同一排队的重复唤醒）
func (m *Manager) postWake(task *ManagedTask, token uint64) {
	if task.postCmd(taskCmd{kind: cmdWake, queueToken: token}) {
		return
	}
	go m.retryWake(task, token)
}

// retryWake 命令通道忙的内部唤醒有界重试：每轮先核对在途登记仍对应当前排队标识（登记已被
// 撤销或换轮即作废退出，不投递迟到旧唤醒），重试耗尽撤销在途登记并留待下次槽位释放重新调度
func (m *Manager) retryWake(task *ManagedTask, token uint64) {
	for i := 0; i < wakeRetryAttempts; i++ {
		time.Sleep(wakeRetryInterval)
		m.mu.Lock()
		cur, inFlight := m.pendingWake[task.taskId]
		m.mu.Unlock()
		if !inFlight || cur != token {
			return
		}
		if task.postCmd(taskCmd{kind: cmdWake, queueToken: token}) {
			return
		}
	}
	m.revokeWake(task.taskId, token)
	logger.Log.Warnf("[TaskManager] 任务 %d 内部唤醒重试耗尽, 撤销在途登记(排队标识 %d)", task.taskId, token)
}

// revokeWake 撤销指定排队标识的在途唤醒登记：仅当登记仍对应该标识时核销，新一轮登记不受
// 迟到撤销影响
func (m *Manager) revokeWake(taskId int64, token uint64) {
	m.mu.Lock()
	if cur, ok := m.pendingWake[taskId]; ok && cur == token {
		delete(m.pendingWake, taskId)
	}
	m.mu.Unlock()
}

// discardOrphanWake 失效内部唤醒的残留清理：控制对象已被摘除（taskMap 不再登记本对象）时，
// 其排队条目与在途登记一并作废，不继续占据等待队列与在途额度；成员登记缺失时直接走快速
// 路径（不扫描队列）；其余失效形态（摘队待控制、换轮）的登记归各自路径收口
func (m *Manager) discardOrphanWake(task *ManagedTask) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cur, ok := m.taskMap[task.taskId]; ok && cur == task {
		return
	}
	if _, queued := m.queuedSet[task.taskId]; queued {
		kept := make([]*ManagedTask, 0, len(m.waitingQueue))
		for _, t := range m.waitingQueue {
			if t.taskId != task.taskId {
				kept = append(kept, t)
			}
		}
		m.waitingQueue = kept
		delete(m.queuedSet, task.taskId)
	}
	delete(m.pendingWake, task.taskId)
}

// restoreQueueEligibility 控制命令拒投后恢复等待资格：核对同一控制对象（taskMap 仍登记本
// 对象）、同一排队轮次（排队标识与摘队时记录一致——已重新排队换轮即由新轮登记负责，本凭据
// 不再恢复）与未被其他控制操作撤销（登记成员资格与任务级 ctx 仍有效）后，按原排队标识重新
// 登记等待队列并触发一次调度，使被拒投的等待任务不滞留在队列之外。已登记（含换轮新登记）
// 时不重复登记，队列先进先出相对顺序保持
func (m *Manager) restoreQueueEligibility(task *ManagedTask, token uint64) bool {
	if task.GetState() != TaskStateWaiting || task.ctx.Err() != nil || isTerminalState(task.GetState()) {
		return false
	}
	restored := false
	m.mu.Lock()
	if cur, ok := m.taskMap[task.taskId]; ok && cur == task && token != 0 && task.queueToken.Load() == token {
		if _, queued := m.queuedSet[task.taskId]; !queued {
			m.waitingQueue = append(m.waitingQueue, task)
			m.queuedSet[task.taskId] = task
			restored = true
		}
	}
	m.mu.Unlock()
	if restored {
		logger.Log.Infof("[TaskManager] 任务 %d 控制命令拒投, 恢复等待资格(排队标识 %d)", task.taskId, task.queueToken.Load())
		// 测点：拒投后的等待资格恢复（与 queue_remove/cmd_post rejected 按任务关联）
		if probe.On() {
			probe.Emit("queue_restore", map[string]any{
				"task_id": task.taskId, "token": task.queueToken.Load(), "state": taskStateName(task.GetState()),
			})
		}
		m.dispatchFromQueue()
	}
	return restored
}

// nextConfirmRequestID 分配本轮确认请求标识（每次进入确认等待一个独立标识）
func (m *Manager) nextConfirmRequestID() string {
	return fmt.Sprintf("confirm-%d", m.confirmRequestSeq.Add(1))
}

// ==== 提交窗互斥协调器（阶段4 决策6/计划 §3.3：装配层经 NewCommitLockCoordinator 构建）====

// commitLockWaiter 一条提交等待资格：有效等待轮身份（任务+执行轮）+ 规范化键集 + 合并
// 唤醒信号通道（容量 1：多次通知只保留一个待消费信号，事件驱动不忙循环）
type commitLockWaiter struct {
	taskID   int64
	runRound uint64
	keys     []string
	wake     chan struct{}
}

// commitLockCoordinator 提交窗互斥协调器实现（CommitLockManager）。等待登记 FIFO（登记序
// 先到先得）；同键存在更早等待者时快路径拒绝（锁可用也不被后来任务旁路超越）；锁释放
// 事件经装配层挂接的互斥释放观察者回流 OnKeysReleased，按同键等待者的登记序唤醒最早者。
// 线程约定：TryAcquire/RegisterWaiter/UnregisterWaiter 仅任务 actor 调用（互斥等待是执行
// 轮的一部分）；OnKeysReleased 仅互斥释放路径调用。登记表自有锁，与底层互斥零交互
// （观察者回调不得重入互斥，见 resourceMutation.Mutex.SetReleaseObserver 契约）
type commitLockCoordinator struct {
	core CommitLockCore

	mu     sync.Mutex
	order  []*commitLockWaiter           // 登记序（FIFO 唤醒与先到先得依据）
	byTask map[int64]*commitLockWaiter   // 任务 → 当前有效登记（同任务至多一条）
	held   map[int64]CommitLockCoreGuard // 任务 → 经本协调器取得的在持凭据（释放观测用）
}

// NewCommitLockCoordinator 创建提交窗互斥协调器（app.go 装配：core 适配共享互斥单例，
// 并把互斥释放观察者接到本协调器的 OnKeysReleased）。返回具体类型以便装配层直连
// OnKeysReleased；经 CommitLockManager 接口注入 Manager 依赖
func NewCommitLockCoordinator(core CommitLockCore) *commitLockCoordinator {
	return &commitLockCoordinator{
		core:   core,
		byTask: make(map[int64]*commitLockWaiter),
		held:   make(map[int64]CommitLockCoreGuard),
	}
}

// OnKeysReleased 锁释放事件回流（装配层经 resourceMutation.Mutex.SetReleaseObserver 注入）：
// keys 为规范化键集快照。按登记序唤醒最早一位键集相交的等待者（其重新取槽后非阻塞尝试，
// 失败自动回到等待——通知只保证事件可达，不保证授予）
func (c *commitLockCoordinator) OnKeysReleased(keys []string) {
	c.mu.Lock()
	w := c.oldestSharingLocked(keys)
	var wake chan struct{}
	if w != nil {
		wake = w.wake
	}
	c.mu.Unlock()
	if wake != nil {
		select {
		case wake <- struct{}{}:
		default:
			// 已有待消费信号：合并（事件驱动，禁重复唤醒与忙循环）
		}
	}
}

// TryAcquire 实现 CommitLockManager：同键存在更早等待登记（不含本任务自身登记）时拒绝，
// 锁空闲才经底层原语取得
func (c *commitLockCoordinator) TryAcquire(taskID int64, keys []string) CommitLockGuard {
	c.mu.Lock()
	if c.hasEarlierWaiterLocked(taskID, keys) {
		c.mu.Unlock()
		return nil
	}
	c.mu.Unlock()
	g, ok := c.core.TryLock(keys)
	if !ok {
		return nil
	}
	c.mu.Lock()
	c.held[taskID] = g
	c.mu.Unlock()
	return &coordGuard{c: c, taskID: taskID, inner: g}
}

// RegisterWaiter 实现 CommitLockManager：同任务同轮幂等（保持原位与原唤醒通道）；换轮
// 替换旧登记（新登记排到队尾——新执行轮次的新资格）
func (c *commitLockCoordinator) RegisterWaiter(taskID int64, runRound uint64, keys []string) <-chan struct{} {
	normalized := make([]string, 0, len(keys))
	seen := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		if k == "" {
			continue
		}
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		normalized = append(normalized, k)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if cur, ok := c.byTask[taskID]; ok && cur.runRound == runRound {
		return cur.wake // 同轮重复登记：保留原登记与唤醒通道（等待资格不重复登记）
	}
	if cur, ok := c.byTask[taskID]; ok {
		// 旧轮次登记残留（取消路径已撤销，此处为防御）：摘除后按新轮重新登记
		c.removeLocked(cur)
	}
	w := &commitLockWaiter{taskID: taskID, runRound: runRound, keys: normalized, wake: make(chan struct{}, 1)}
	c.order = append(c.order, w)
	c.byTask[taskID] = w
	return w.wake
}

// UnregisterWaiter 实现 CommitLockManager：撤销登记并把可授予机会传递给同键下一位等待者
// （「释放先于登记」与「撤销吞掉唤醒」两类丢失唤醒窗口的收口——撤销本身也是一次锁机会
// 变化：登记表少了一个竞争者）
func (c *commitLockCoordinator) UnregisterWaiter(taskID int64) {
	c.mu.Lock()
	removed, ok := c.byTask[taskID]
	if ok {
		c.removeLocked(removed)
		next := c.oldestSharingLocked(removed.keys)
		var wake chan struct{}
		if next != nil {
			wake = next.wake
		}
		c.mu.Unlock()
		if wake != nil {
			select {
			case wake <- struct{}{}:
			default:
			}
		}
		return
	}
	c.mu.Unlock()
}

// coordGuard 协调器持有的凭据包装：释放时清在持登记（释放通知由互斥释放观察者统一回流，
// 本包装不重复通知）
type coordGuard struct {
	c        *commitLockCoordinator
	taskID   int64
	inner    CommitLockCoreGuard
	released bool
}

// Release 释放凭据（幂等）
func (g *coordGuard) Release() {
	g.c.mu.Lock()
	if g.released {
		g.c.mu.Unlock()
		return
	}
	g.released = true
	if cur, ok := g.c.held[g.taskID]; ok && cur == g.inner {
		delete(g.c.held, g.taskID)
	}
	g.c.mu.Unlock()
	g.inner.Release()
}

// hasEarlierWaiterLocked 同键是否存在排在本任务之前的等待登记（FIFO 队首者=被唤醒候选，
// 其自身获锁不受更晚登记阻挡）。「锁可用但未获槽者不被无界被后来同身份任务超越」：更早
// 等待者在位时快路径拒绝，新来任务只能登记排队（持有 c.mu）
func (c *commitLockCoordinator) hasEarlierWaiterLocked(taskID int64, keys []string) bool {
	keySet := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		keySet[k] = struct{}{}
	}
	for _, w := range c.order {
		for _, k := range w.keys {
			if _, hit := keySet[k]; hit {
				// FIFO 队首命中：排在本任务之前才拒绝（命中者即本任务的登记=队首自身，放行）
				return w.taskID != taskID
			}
		}
	}
	return false
}

// oldestSharingLocked 键集相交的最早登记等待者（FIFO 唤醒；无登记返回 nil）（持有 c.mu）
func (c *commitLockCoordinator) oldestSharingLocked(keys []string) *commitLockWaiter {
	if len(keys) == 0 {
		return nil
	}
	keySet := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		keySet[k] = struct{}{}
	}
	for _, w := range c.order {
		for _, k := range w.keys {
			if _, hit := keySet[k]; hit {
				return w
			}
		}
	}
	return nil
}

// removeLocked 摘除登记（FIFO 序与成员登记同步移除；编译期接口断言见文件尾）（持有 c.mu）
func (c *commitLockCoordinator) removeLocked(w *commitLockWaiter) {
	for i, cand := range c.order {
		if cand == w {
			c.order = append(c.order[:i], c.order[i+1:]...)
			break
		}
	}
	if cur, ok := c.byTask[w.taskID]; ok && cur == w {
		delete(c.byTask, w.taskID)
	}
}

// 编译期接口断言：提交窗互斥协调器实现 CommitLockManager
var _ CommitLockManager = (*commitLockCoordinator)(nil)

// ListConfirmRequests 按当前等待确认记录分页读取冲突作品项（子任务、确认请求标识、轮次与冲突明细）
func (m *Manager) ListConfirmRequests(pageNumber, pageSize int) *TaskConfirmRequestPage {
	if pageNumber < 1 {
		pageNumber = 1
	}
	if pageSize <= 0 {
		pageSize = 20
	}
	m.waitingForInputMu.Lock()
	defer m.waitingForInputMu.Unlock()
	ids := make([]int64, 0, len(m.waitingForInputMap))
	for id := range m.waitingForInputMap {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	items := make([]TaskConfirmRequestItem, 0)
	for _, id := range ids {
		task := m.waitingForInputMap[id]
		if task == nil {
			continue
		}
		taskName := ""
		if task.task != nil && task.task.TaskName.Valid {
			taskName = task.task.TaskName.String
		}
		for _, conflict := range task.confirmConflicts {
			roles := append([]string(nil), conflict.ConflictRoles...)
			items = append(items, TaskConfirmRequestItem{
				TaskID:           task.taskId,
				TaskName:         taskName,
				ConfirmRequestID: task.confirmRequestID,
				Round:            task.runRound,
				ExistingWorkID:   conflict.WorkID,
				ExistingWorkName: conflict.WorkName,
				ConflictRoles:    roles,
			})
		}
	}
	total := len(items)
	start := (pageNumber - 1) * pageSize
	if start > total {
		start = total
	}
	end := start + pageSize
	if end > total {
		end = total
	}
	pageItems := items[start:end]
	if pageItems == nil {
		pageItems = []TaskConfirmRequestItem{}
	}
	return &TaskConfirmRequestPage{
		Items:      pageItems,
		Total:      total,
		PageNumber: pageNumber,
		PageSize:   pageSize,
	}
}

// enqueueWaitingForInput 把任务放入等待确认 map(策略 WaitReplaceConfirm 进入执行内挂起等待时由其调用)
func (m *Manager) enqueueWaitingForInput(task *ManagedTask) {
	m.waitingForInputMu.Lock()
	m.waitingForInputMap[task.taskId] = task
	m.waitingForInputMu.Unlock()
}

// removeWaitingForInput 从等待确认表移除任务（答复由 ConfirmReplace 移除；确认挂起被
// RunCtx 取消时由等待原语自移除，防后续确认命令误投）
func (m *Manager) removeWaitingForInput(taskId int64) {
	m.waitingForInputMu.Lock()
	task := m.waitingForInputMap[taskId]
	delete(m.waitingForInputMap, taskId)
	m.waitingForInputMu.Unlock()
	if task != nil {
		task.confirmConflicts = nil
		task.confirmRequestID = ""
		task.confirmConflictWorkIds = nil
	}
}

// queueRemoveEvent 一次批量摘队的逐目标测点载荷（removed/wake_cleared 锁内测得，锁外发射）
type queueRemoveEvent struct {
	task        *ManagedTask
	removed     bool
	wakeCleared bool
}

// queueRemoveReport 一次批量摘队的锁内计量与处置清单：测点事件由调用方经
// emitQueueRemoveEvents 在紧急补投之后发射
type queueRemoveReport struct {
	removedCount int
	scanLen      int
	queueLen     int
	holdMs       float64
	noopTargets  []*ManagedTask
	events       []queueRemoveEvent
}

// removeFromQueueBatch 批量摘队：管理器锁内一次稳定过滤等待队列，整批移除目标（复杂度
// O(队列长度+目标数量)，保留未移除项相对顺序），并按对象及排队标识撤销对应在途唤醒登记
// （暂停/停止/按插件终止撤销等待资格的第一段；控制命令拒投时经 restoreQueueEligibility
// 按摘队时记录的对象与排队标识恢复）。targets 与 tokens 一一对应（token=摘队前记录的排队
// 标识）；锁内核对登记对象与当前排队标识均与本轮摘队记录一致才移除——已重新排队换轮的
// 目标（新排队轮次登记）不受本次迟到摘队影响，未被移出的队列保持先进先出相对顺序。
// 返回锁内计量与处置清单（含无登记目标与逐目标测点载荷）——无登记（唤醒竞态已自行出队）
// 的目标此刻可能已在执行，调用方对其优先补投（不等待批量投递队列）；换轮目标（已重新排队，
// 新轮登记在队）由调用方按其余目标批量投递。测点事件由调用方经 emitQueueRemoveEvents 在
// 紧急补投之后发射（载荷锁内测得）。目标已不在队列（无登记）的摘队按空操作计量，与真实
// 移除分开统计（扫描成本与摘队次数按真实移除口径归集）
func (m *Manager) removeFromQueueBatch(targets []*ManagedTask, tokens []uint64) queueRemoveReport {
	var holdStart time.Time
	if probe.On() {
		holdStart = time.Now()
	}
	m.mu.Lock()
	report := queueRemoveReport{}
	scanLen := len(m.waitingQueue)
	// 锁内目标核对：登记成员（queuedSet）与本轮记录的排队标识双双一致才摘除——以实际登记
	// 和对象身份为准；逐目标三分判定：真实移除 / 无登记空操作 / 换轮保留（新轮登记不触及）
	removedCount := 0
	removedFlags := make([]bool, len(targets))
	roundSkipped := make([]bool, len(targets))
	removeIDs := make(map[int64]bool, len(targets))
	noopTargets := make([]*ManagedTask, 0, 2)
	for i, tgt := range targets {
		if tgt == nil {
			continue
		}
		token := uint64(0)
		if i < len(tokens) {
			token = tokens[i]
		}
		if token != 0 && tgt.queueToken.Load() != token {
			roundSkipped[i] = true // 已重新排队换轮：新轮登记与在途唤醒均保留，不触及
			continue
		}
		if cur, ok := m.queuedSet[tgt.taskId]; !ok || cur != tgt {
			noopTargets = append(noopTargets, tgt) // 无登记（不在队列）：唤醒竞态已自行出队
			continue
		}
		removedFlags[i] = true
		removeIDs[tgt.taskId] = true
	}
	if len(removeIDs) > 0 {
		kept := make([]*ManagedTask, 0, len(m.waitingQueue)-len(removeIDs))
		for _, t := range m.waitingQueue {
			if removeIDs[t.taskId] && t == m.queuedSet[t.taskId] {
				delete(m.queuedSet, t.taskId)
				removedCount++
				continue
			}
			kept = append(kept, t)
		}
		m.waitingQueue = kept
	}
	// 按对象及排队标识撤销在途唤醒登记：本次排队至多一条在途，摘队即核销（登记属于已终止
	// 的排队轮次，迟到的唤醒命令由消费侧资格核对失效，不触发执行）；换轮目标的新轮在途
	// 唤醒保留，无登记空操作仅清理残留登记
	wakeClearedFlags := make([]bool, len(targets))
	for i, tgt := range targets {
		if tgt == nil || roundSkipped[i] {
			continue
		}
		if _, ok := m.pendingWake[tgt.taskId]; ok {
			delete(m.pendingWake, tgt.taskId)
			wakeClearedFlags[i] = true
		}
	}
	queueLen := len(m.waitingQueue)
	var hold time.Duration
	if probe.On() {
		hold = time.Since(holdStart)
	}
	m.mu.Unlock()
	// 测点载荷锁内测得、由调用方在紧急补投之后发射：逐目标 queue_remove 事件若在本函数
	// 内同步发射（数万条 × 单条发射成本）会把无登记目标的优先补投推迟到任务完成之后，
	// 令唤醒竞态目标失去被中断窗口
	events := make([]queueRemoveEvent, 0, len(targets))
	for i, tgt := range targets {
		if tgt == nil {
			continue
		}
		events = append(events, queueRemoveEvent{task: tgt, removed: removedFlags[i], wakeCleared: wakeClearedFlags[i]})
	}
	report.removedCount = removedCount
	report.scanLen = scanLen
	report.queueLen = queueLen
	if probe.On() {
		report.holdMs = probe.Ms(hold)
	}
	report.noopTargets = noopTargets
	report.events = events
	return report
}

// emitQueueRemoveEvents 发射批量摘队的逐目标测点事件（removed=false 即空操作摘队；批量
// 摘队整批一次扫描，scan_len 记一次扫描的队列长度于首条事件，hold_ms=整批共享的锁持有
// 时长——扫描成本从逐目标 O(目标×队列) 降为单次 O(队列+目标) 的对照锚）
func emitQueueRemoveEvents(report queueRemoveReport) {
	if !probe.On() || len(report.events) == 0 {
		return
	}
	for i, e := range report.events {
		fields := map[string]any{
			"task_id": e.task.taskId, "removed": e.removed,
			"scan_len":  0,
			"queue_len": report.queueLen, "wake_cleared": e.wakeCleared,
			"hold_ms": report.holdMs,
			"batch":   true, "batch_size": len(report.events), "batch_removed": report.removedCount,
		}
		if i == 0 {
			fields["scan_len"] = report.scanLen
		}
		probe.Emit("queue_remove", fields)
	}
}

// ctrlTargetRecord 批量控制目标的摘队凭据：排队标识与确认登记身份在摘队/登记撤销时一并
// 锁定，供拒投恢复在锁内核对同一状态、同一对象与同一排队/登记轮次——未被摘除命中的目标
// 凭据为零值，拒投恢复按状态守卫自然跳过
type ctrlTargetRecord struct {
	task       *ManagedTask
	token      uint64 // 摘队前记录的排队标识（等待队列目标；其余目标零值）
	confirmID  string // 确认请求标识（等待确认目标；观测与日志用）
	confirmGen uint64 // 确认登记代次（等待确认目标；拒投恢复核对同一登记轮次）
}

// detachWaitingForInput 撤销确认等待登记（确认锁内）：核对登记身份（同 taskId 登记的仍是
// 本控制对象）后摘除条目，返回登记的确认请求标识与代次供拒投时原子恢复同一登记。登记不在
// （已答复、未登记或已换轮）时为无登记空操作
func (m *Manager) detachWaitingForInput(task *ManagedTask) (string, uint64, bool) {
	m.waitingForInputMu.Lock()
	cur, ok := m.waitingForInputMap[task.taskId]
	if !ok || cur != task {
		m.waitingForInputMu.Unlock()
		return "", 0, false
	}
	delete(m.waitingForInputMap, task.taskId)
	reqID := cur.confirmRequestID
	gen := cur.confirmGen.Load()
	m.waitingForInputMu.Unlock()
	return reqID, gen, true
}

// restoreWaitingForInput 控制命令拒投后原子恢复确认登记：核对同一状态（仍处等待确认）、
// 同一登记轮次（确认登记代次与摘除时记录一致——已换轮即新一轮确认，禁止恢复）且确认表中
// 无本任务新登记（答复未被消费、未被新一轮覆盖）后，按摘除前的同一登记恢复答复资格；
// 条件不满足（已答复、已换轮、状态已推进）不恢复——迟到命令不开启新一轮
func (m *Manager) restoreWaitingForInput(task *ManagedTask, requestID string, confirmGen uint64) {
	if task == nil || confirmGen == 0 {
		return
	}
	m.waitingForInputMu.Lock()
	_, exists := m.waitingForInputMap[task.taskId]
	if !exists && task.GetState() == TaskStateWaitingForInput && task.confirmGen.Load() == confirmGen {
		m.waitingForInputMap[task.taskId] = task
	}
	m.waitingForInputMu.Unlock()
}

// PauseTaskTrees 批量暂停任务:对每个 taskId 的目标(父→整树、叶子→自身、独立→自身)投 cmdPause
// 并按任务并行有界等待应答（应答先于 Paused 置位，返回即已收口；与 StopTaskTrees 同形）。
// 结果语义:命中的目标全部不可暂停（已终态/未派发——对它们暂停是无效操作）返回
// ErrTaskNotProcessing 不假成功；已投目标全部应答失败（如排空窗口内任务恰好完成转入终态，
// handlePauseCmd 回 ErrTaskNotProcessing）如实上抛聚合错误；部分成功返回 nil（混合树中的
// 终态兄弟静默跳过，不阻塞其余目标）。!ok（不在内存）静默跳过；整树加载但未 dispatch 的
// Created 兄弟不响应（守卫）。
func (m *Manager) PauseTaskTrees(ctx context.Context, taskIds []int64) error {
	if len(taskIds) == 0 {
		return nil
	}
	logger.Log.Infof("[TaskManager] 批量暂停任务: taskIds=%v", taskIds)
	// 测点：暂停链三时点之一（接口入口）；返回时点在本函数收口处，与 pause_mem、
	// task_flush（Paused 落库）按 task_id 关联出三段时序；req 为本次控制请求关联标识，
	// 同一请求的投递/消费/应答/摘队事件按此关联
	probePauseStart := time.Now()
	probeReq := m.nextProbeReq("pause")
	probe.Emit("pause_api", map[string]any{
		"phase": "enter", "ids": len(taskIds), "ids_cap": probe.CutIds(taskIds, 50), "req": probeReq,
	})
	probeStats := newCtrlProbeStats()
	// seen 去重:同一 child 可能被多个 taskId 的 resolveTargets 解析出(如父+其子),避免重复投命令
	seen := make(map[int64]struct{})
	// 本批请求命中的父任务（整树暂停的父聚合确认与叶子请求不扩散兄弟的去重集合）
	seenParents := make(map[int64]*ParentTask)
	// 并行投 cmdPause(各 actor 独立处理,可排空阶段走软暂停排空后置 Paused);wg.Wait 等全部应答
	var wg sync.WaitGroup
	var resultMu sync.Mutex
	considered := 0 // 命中且去重后的目标数（含因终态/未派发被跳过者）
	posted := 0     // 实际投递并等待应答的目标数
	// ack 应答等待条目（投递全部内联完成后再统一并行等待）
	type ackWait struct {
		task *ManagedTask
		ack  chan error
	}
	waits := make([]ackWait, 0, 16)
	// 目标收集（先解析去重并记录摘队凭据，整批一次摘队后再统一投递其余目标——摘队与
	// 命令投递具有明确先后关系）
	records := make([]ctrlTargetRecord, 0, 8)
	waitingObjs := make([]*ManagedTask, 0, 8)
	waitingTokens := make([]uint64, 0, 8)
	// 冷加载判定：内存未命中的请求 id（仅这些目标走 DB 批查，正常内存路径零附加查库）
	missIds := make([]int64, 0, 8)
	// 单个请求的活动目标收集（resolveTargets 命中时解析去重并记录摘队凭据；冷加载复核
	// 命中的对象经同一闭包转活动对象路径处置）
	collectTargets := func(taskId int64) bool {
		targets, parent, ok := m.resolveTargets(taskId)
		if !ok {
			return false
		}
		if parent != nil {
			seenParents[parent.taskId] = parent
		}
		// 取 targets 快照(resolveTargets 已释放 m.mu);投递 cmdPause 不持任何 Manager 锁,防死锁。
		// actor 命令队列保证:即使任务已被投 cmdResume,pause 排在其后最终生效(Paused)。
		for _, child := range targets {
			if _, dup := seen[child.taskId]; dup {
				continue
			}
			seen[child.taskId] = struct{}{}
			considered++
			// 测点：目标分类逐类计数（含因终态/未派发被守卫跳过的目标）
			if probe.On() {
				probeStats.addClass(probeTargetClass(child))
			}
			// 守卫:未首次 dispatch 的 Created 兄弟(整树加载驻留 children 但未启动)不响应控制命令
			if !child.actorStarted.Load() && child.GetState() == TaskStateCreated {
				continue
			}
			// 已终态子任务(混合树中的完成兄弟)跳过:暂停对它们是无效操作
			if isTerminalState(child.GetState()) {
				continue
			}
			// 已取得执行资格的目标（处理中/暂停中/停止中）：分类即内联投递——暂停命令微秒级
			// 到达、由 actor 正常中断在途执行；该目标不在等待队列（摘队与其无关），不等待
			// 整批摘队与其余目标的批量投递（迟到命令不开启新一轮）
			if s := child.GetState(); s == TaskStateProcessing || s == TaskStatePausing || s == TaskStateStopping {
				ack := make(chan error, 1)
				if !child.postCmd(taskCmd{kind: cmdPause, ack: ack, req: probeReq}) {
					if probe.On() {
						probeStats.addRejected()
					}
					// 该类目标无排队/确认凭据，拒投恢复按状态守卫自然跳过
				}
				waits = append(waits, ackWait{task: child, ack: ack})
				posted++
				continue
			}
			rec := ctrlTargetRecord{task: child}
			// Waiting:登记排队凭据入批量摘队集（锁内一次稳定过滤，避免 dispatchFromQueue
			// 再投 cmdResume 干扰——命令队列仍保证 pause 覆盖，摘队减少干扰）
			if child.GetState() == TaskStateWaiting {
				rec.token = child.queueToken.Load()
				waitingObjs = append(waitingObjs, child)
				waitingTokens = append(waitingTokens, rec.token)
			}
			// WaitingForInput:确认锁内摘除登记（记录确认请求标识与代次供拒投恢复），迟到的
			// ConfirmReplace 不再投答复
			if child.GetState() == TaskStateWaitingForInput {
				rec.confirmID, rec.confirmGen, _ = m.detachWaitingForInput(child)
			}
			records = append(records, rec)
			posted++
		}
		return true
	}
	for _, taskId := range taskIds {
		if !collectTargets(taskId) {
			missIds = append(missIds, taskId)
		}
	}
	// 冷加载判定（锁外批查、锁内复核控制对象登记与单调登记代次——查询期间对象已发布、
	// 换代或控制命令已接受则转活动对象路径重取状态，不沿用旧数据库 Paused）：已持久化
	// Paused 幂等成功（禁止重建 actor）、未派发 Created 显式不可暂停、不存在显式错误、
	// 全部终态按既有不可处理错误、混合树终态兄弟合法跳过
	coldSettled, coldRetry, coldFailures, coldErr := m.resolveColdPauseTargets(ctx, missIds)
	if coldErr != nil {
		logger.Log.Errorf("[TaskManager] 批量暂停: 冷加载判定查询失败: %v", coldErr)
		return coldErr
	}
	confirmed := len(coldSettled)
	// 目标级失败集（ack 失败/持久化未确认/冷加载不可暂停或不存在）：收口聚合为部分失败
	// 错误，保留已成功结果——已确认提交的目标不被全批失败掩盖
	failures := make(map[int64]error, len(coldFailures)+4)
	for id, err := range coldFailures {
		failures[id] = err
	}
	// 批查期间对象已发布到内存的请求转活动对象路径二次处置（未再命中按不可处理如实报告）
	for _, taskId := range coldRetry {
		if !collectTargets(taskId) {
			failures[taskId] = ErrTaskNotProcessing
		}
	}
	// 批量摘队（一次锁内稳定过滤）：O(队列长度+目标数量)，保留未移除项相对顺序，按对象及
	// 排队标识撤销在途唤醒登记；换轮目标按新轮登记保留、无登记目标（唤醒竞态已自行出队，
	// 此刻已在执行）单列优先补投——它们的暂停命令不等待批量投递队列
	noopRunning := make(map[int64]bool)
	if len(waitingObjs) > 0 {
		report := m.removeFromQueueBatch(waitingObjs, waitingTokens)
		if probe.On() {
			probeStats.addRemovalBatch(report.removedCount, report.scanLen)
		}
		// 无登记目标（唤醒竞态已自行出队、此刻已在执行）优先补投——先于测点发射与
		// 其余目标批量投递，其暂停命令微秒级到达、由 actor 正常中断在途执行
		for _, obj := range report.noopTargets {
			noopRunning[obj.taskId] = true
			ack := make(chan error, 1)
			if !obj.postCmd(taskCmd{kind: cmdPause, ack: ack, req: probeReq}) {
				if probe.On() {
					probeStats.addRejected()
				}
			}
			waits = append(waits, ackWait{task: obj, ack: ack})
		}
		// 测点发射（载荷锁内测得，此处锁外发射：暂停链三时点之二——管理器侧整批摘等待队列）
		emitQueueRemoveEvents(report)
		for _, obj := range waitingObjs {
			probe.Emit("pause_mem", map[string]any{"task_id": obj.taskId, "at": "queue_removed"})
		}
	}
	// 锁外投递其余目标（已摘队/确认摘除目标）：postCmd 非阻塞、不持任何 Manager 锁；
	// 应答等待按任务并行（有界等待，不因单任务异常无限等待）
	for _, rec := range records {
		if noopRunning[rec.task.taskId] {
			continue // 唤醒竞态目标已随批量摘队优先补投，不重复投递
		}
		ack := make(chan error, 1)
		// 拒投（命令通道满）＝命令未被接受：等待资格撤销未完成，按摘队时记录的对象与
		// 排队/登记凭据核对后恢复（等待队列资格或确认登记），不使该任务滞留队列/确认
		// 表之外；应答超时属命令已接受，不盲目恢复，后续状态仍由 actor 处理
		if !rec.task.postCmd(taskCmd{kind: cmdPause, ack: ack, req: probeReq}) {
			if probe.On() {
				probeStats.addRejected()
			}
			m.restoreQueueEligibility(rec.task, rec.token)
			m.restoreWaitingForInput(rec.task, rec.confirmID, rec.confirmGen)
		}
		waits = append(waits, ackWait{task: rec.task, ack: ack})
	}
	// ack 成功目标集（等持久化提交确认的内存已暂停目标）与完成竞态跳过数
	ackOKTasks := make([]*ManagedTask, 0, len(waits))
	raceTerminal := 0
	for _, w := range waits {
		wg.Add(1)
		go func(c *ManagedTask, ack chan error) {
			defer wg.Done()
			// 有界等待:命令被队列满丢弃、actor 已退出或应答超时即返回,不无限等待
			if err := c.probeWaitAck(cmdPause, probeReq, ack); err != nil {
				// 完成竞态：命令在途期间目标已终态收口（先完成、无需暂停）——合法跳过，
				// 不计入失败（已完成兄弟单独对账：终态即时写已落库，行状态为终态而非 Paused）。
				// 拒投/应答超时仍如实计入失败（不得报整批成功）
				if errors.Is(err, ErrTaskNotProcessing) || errors.Is(err, ErrTaskActorExited) {
					logger.Log.Infof("[TaskManager] 批量暂停:任务 %d 在命令在途期间已终态收口, 合法跳过: %v", c.taskId, err)
					resultMu.Lock()
					raceTerminal++
					resultMu.Unlock()
					return
				}
				logger.Log.Warnf("[TaskManager] 批量暂停:任务 %d 暂停应答异常: %v", c.taskId, err)
				resultMu.Lock()
				failures[c.taskId] = err
				resultMu.Unlock()
				return
			}
			resultMu.Lock()
			ackOKTasks = append(ackOKTasks, c)
			resultMu.Unlock()
		}(w.task, w.ack)
	}
	wg.Wait()

	// 持久化确认收口：等待全部已接受目标的稳定态写入提交（有界预算+响应调用取消）。
	// 等待只 select 各目标登记好的等待者通道——为等待数据库而阻塞的收口协程不持任何
	// 管理器锁、父任务锁或状态写入锁，不阻碍其他控制命令；数据库刷写仍由批处理统一完成
	persistTargets := make(map[int64]*pauseAckEntry, len(ackOKTasks))
	for _, t := range ackOKTasks {
		persistTargets[t.taskId] = t.pauseAckEvidence.Load()
	}
	// 父任务聚合判定（同一聚合锁下捕获目标子任务迁移之后的聚合结果）：整树暂停且父汇总
	// 达稳定态须确认该父稳定版本——父状态未变化则使用已提交版本（回调登记的通道行或已
	// 提交复用）；父为运行等瞬态沿用既有稳定态写入原则，不等待不存在的父写入；后续未选
	// 兄弟合法推进产生的新版本可满足或取代前一父版本（覆盖时旧等待者被取代如实报告）
	for _, parent := range seenParents {
		parentUnlock := parentLockAcquire(parent, "pause_ack")
		_, newState, _, _ := parent.RefreshState()
		if isStableState(newState) {
			waiter, ok := m.registerPersistWait(parent.taskId, false)
			persistTargets[parent.taskId] = &pauseAckEntry{waiter: waiter, ok: ok}
		}
		parentUnlock()
	}
	for id, err := range m.waitForPersistCommit(ctx, persistTargets) {
		failures[id] = err
	}
	confirmed = len(coldSettled)
	for _, t := range ackOKTasks {
		if _, failed := failures[t.taskId]; !failed {
			confirmed++
		}
	}
	// 测点：暂停链三时点之一收口（接口返回时点与结果、目标分类与摘队/拒投聚合）
	var pauseRetErr error
	if len(failures) > 0 {
		// 部分失败：可识别错误保留已成功结果（已确认提交的目标不被全批失败掩盖）；
		// 覆盖现有部分成功返回 nil 的路径——有拒投、超时、持续写库失败或目标在持久化前
		// 被后续命令取代时不得报整批成功
		pauseRetErr = &PausePartialError{Confirmed: confirmed, Failed: failures}
	} else if posted == 0 && considered > 0 && confirmed == 0 {
		// 命中目标全部被守卫跳过（终态/未派发）且无冷加载幂等目标：不可暂停
		pauseRetErr = ErrTaskNotProcessing
	}
	pauseFields := map[string]any{
		"phase": "return", "dur_ms": probe.Ms(time.Since(probePauseStart)),
		"posted": posted, "considered": considered, "err": pauseRetErr != nil,
		"race_terminal": raceTerminal, "req": probeReq,
	}
	if probe.On() {
		for k, v := range probeStats.snapshot() {
			pauseFields[k] = v
		}
	}
	if pauseRetErr != nil {
		pauseFields["err_msg"] = pauseRetErr.Error()
	}
	probe.Emit("pause_api", pauseFields)
	return pauseRetErr
}

// PausePartialError 暂停部分失败：已确认提交的目标数与未确认目标及原因。可识别错误——
// 已确认目标保持已成功（真正暂停且已提交），调用方不得把本错误当作全批失败；前端按各
// 子任务实际状态呈现，禁止显示全批成功
type PausePartialError struct {
	Confirmed int             // 已确认提交（含冷加载幂等）的目标数
	Failed    map[int64]error // 未确认目标及原因（ack 失败/被取代/缺行/超时/不可暂停/不存在）
}

func (e *PausePartialError) Error() string {
	ids := make([]int64, 0, len(e.Failed))
	for id := range e.Failed {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		parts = append(parts, fmt.Sprintf("任务 %d: %v", id, e.Failed[id]))
	}
	return fmt.Sprintf("暂停未全部确认: 已确认落库 %d 个, 未确认 %d 个 (%s)", e.Confirmed, len(e.Failed), strings.Join(parts, "; "))
}

// Unwrap 暴露全部未确认原因供 errors.Is/As 判定（调用方按具体原因识别，如应答超时/拒投）
func (e *PausePartialError) Unwrap() []error {
	errs := make([]error, 0, len(e.Failed))
	ids := make([]int64, 0, len(e.Failed))
	for id := range e.Failed {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, id := range ids {
		errs = append(errs, e.Failed[id])
	}
	return errs
}

// StopPartialError 停止部分失败：未收口目标及原因（可识别错误——已收口目标保持终态，
// 未接受/未应答的目标按实际状态存活，重新停止可继续推进）
type StopPartialError struct {
	Failed map[int64]error
}

func (e *StopPartialError) Error() string {
	ids := make([]int64, 0, len(e.Failed))
	for id := range e.Failed {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		parts = append(parts, fmt.Sprintf("任务 %d: %v", id, e.Failed[id]))
	}
	return fmt.Sprintf("停止未全部完成, 未收口 %d 个 (%s)", len(e.Failed), strings.Join(parts, "; "))
}

// Unwrap 暴露全部未收口原因供 errors.Is/As 判定（调用方按具体原因识别，如应答超时/拒投）
func (e *StopPartialError) Unwrap() []error {
	errs := make([]error, 0, len(e.Failed))
	ids := make([]int64, 0, len(e.Failed))
	for id := range e.Failed {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, id := range ids {
		errs = append(errs, e.Failed[id])
	}
	return errs
}

// resolveColdPauseTargets 冷加载暂停判定：内存未命中目标按批次查核心行与实际树关系
// （仅未命中目标查库），区分已持久化 Paused（幂等成功，禁止重建 actor）、未派发 Created
// （显式不可暂停）、不存在（显式错误）、全部终态（既有不可处理错误）、混合树终态兄弟
// （合法跳过）。锁外批查、锁内复核控制对象登记：查询期间对象已发布（或其父树已发布）则
// 转活动对象路径重取状态，不沿用旧数据库 Paused——Waiting/Processing 实际瞬态不得凭
// DB 最近稳定 Paused 判为已暂停。批查结果与对象发布经管理器锁线性化：先发布后复核的
// 走活动路径，先复核后发布的不写库无冲突（DB Paused 行即幂等证明）
func (m *Manager) resolveColdPauseTargets(ctx context.Context, ids []int64) (settled map[int64]struct{}, retry []int64, failures map[int64]error, err error) {
	settled = make(map[int64]struct{})
	failures = make(map[int64]error)
	if len(ids) == 0 {
		return settled, nil, failures, nil
	}
	rows, qErr := m.repo.ListTaskTreeCore(ctx, ids)
	if qErr != nil {
		return nil, nil, nil, qErr
	}
	rowById := make(map[int64]*domain.Task, len(rows))
	for _, t := range rows {
		rowById[t.GetID()] = t
	}

	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, reqId := range ids {
		row, ok := rowById[reqId]
		if !ok {
			failures[reqId] = ErrPauseTargetNotFound
			continue
		}
		// 锁内复核控制对象登记：请求对象、所属父树（含父请求与叶子请求）已发布即转活动
		// 对象路径——发布方（开始/恢复/重试）已对该任务登记控制对象，DB 行状态不再代表
		// 当前瞬态
		if _, inMem := m.taskMap[reqId]; inMem {
			retry = append(retry, reqId)
			continue
		}
		if _, inMem := m.parentMap[reqId]; inMem {
			retry = append(retry, reqId)
			continue
		}
		if row.Pid.Valid && row.Pid.Int64 > 0 {
			if _, inMem := m.parentMap[row.Pid.Int64]; inMem {
				retry = append(retry, reqId)
				continue
			}
		}
		if classifyTaskUnit(row) == unitParent {
			// 父请求：按全部子行聚合判定（含父请求返回全树）。任意子行已持久化 Paused 即
			// 有合法已暂停目标（幂等成功），混合树终态兄弟合法跳过；全部终态按既有不可
			// 处理错误；无 Paused 且非全终态（未派发 Created 等）显式不可暂停
			hasPaused := false
			allTerminal := true
			childSeen := false
			for _, childRow := range rows {
				if !childRow.Pid.Valid || childRow.Pid.Int64 != reqId {
					continue
				}
				childSeen = true
				st := TaskState(childRow.Status)
				if st == TaskStatePaused {
					hasPaused = true
				}
				if !isTerminalState(st) {
					allTerminal = false
				}
			}
			switch {
			case !childSeen:
				failures[reqId] = ErrPauseTargetNotFound
			case hasPaused:
				settled[reqId] = struct{}{}
			case allTerminal:
				failures[reqId] = ErrTaskNotProcessing
			default:
				failures[reqId] = ErrPauseNotPausable
			}
			continue
		}
		// 叶子/独立请求：判定自身行
		switch st := TaskState(row.Status); {
		case st == TaskStatePaused:
			settled[reqId] = struct{}{}
		case isTerminalState(st):
			failures[reqId] = ErrTaskNotProcessing
		default:
			failures[reqId] = ErrPauseNotPausable
		}
	}
	return settled, retry, failures, nil
}

// ResumeTaskTrees 批量恢复任务:内存命中(Paused/Pausing)投 cmdResume;不在内存的收集后走 resumeTaskTrees(DB 加载)。
// 整树加载但未 dispatch 的 Created 兄弟不响应(守卫);DB 路径错误静默(尽力恢复)。优雅关闭开始后
// 一律拒绝（关闭阶段不接受新恢复，静默尽力语义不适用于关闭拒绝）
func (m *Manager) ResumeTaskTrees(ctx context.Context, taskIds []int64) error {
	if len(taskIds) == 0 {
		return nil
	}
	if m.shuttingDown.Load() {
		return ErrManagerShuttingDown
	}
	logger.Log.Infof("[TaskManager] 批量恢复任务: taskIds=%v", taskIds)
	// 测点：恢复接口进入时点（暂停/恢复配对轮次的窗口锚点之一）；req 为本次控制请求关联标识
	probeResumeStart := time.Now()
	probeReq := m.nextProbeReq("resume")
	probe.Emit("resume_api", map[string]any{
		"phase": "enter", "ids": len(taskIds), "ids_cap": probe.CutIds(taskIds, 50), "req": probeReq,
	})
	seen := make(map[int64]struct{})
	var dbIds []int64
	for _, taskId := range taskIds {
		targets, _, ok := m.resolveTargets(taskId)
		if !ok {
			// 任务不在内存中（如应用重启后），收集走 DB 加载
			dbIds = append(dbIds, taskId)
			continue
		}
		for _, child := range targets {
			if _, dup := seen[child.taskId]; dup {
				continue
			}
			seen[child.taskId] = struct{}{}
			// 守卫:未首次 dispatch 的 Created 兄弟不响应控制命令
			if !child.actorStarted.Load() && child.GetState() == TaskStateCreated {
				continue
			}
			state := child.GetState()
			if state != TaskStatePaused && state != TaskStatePausing {
				continue
			}
			// 投 cmdResume:actor 命令队列记忆,不丢失唤醒。无需 pendingResume 标志。
			child.postCmd(taskCmd{kind: cmdResume, req: probeReq})
		}
	}
	if len(dbIds) > 0 {
		logger.Log.Infof("[TaskManager] 恢复任务: %v 不在内存中，从数据库加载", dbIds)
		_ = m.resumeTaskTrees(ctx, dbIds)
	}
	// 测点：恢复接口返回时点（含不在内存目标走 DB 加载的分段）
	probe.Emit("resume_api", map[string]any{
		"phase": "return", "dur_ms": probe.Ms(time.Since(probeResumeStart)), "db_ids": len(dbIds), "req": probeReq,
	})
	return nil
}

// StopTaskTrees 批量停止任务:对每个 taskId 的目标并行投 cmdStop(带 ack),wg.Wait 后对去重 parent 调 cleanup。
// 整树加载但未 dispatch 的 Created 兄弟不响应(守卫);!ok 静默跳过;独立任务(parent==nil)由 actor 终态自清理。
func (m *Manager) StopTaskTrees(ctx context.Context, taskIds []int64) error {
	if len(taskIds) == 0 {
		return nil
	}
	logger.Log.Infof("[TaskManager] 批量停止任务: taskIds=%v", taskIds)
	// 测点：停止接口进入/返回时点与目标分类、摘队、拒投聚合（req 为本次控制请求关联标识）
	probeStopStart := time.Now()
	probeReq := m.nextProbeReq("stop")
	probe.Emit("stop_api", map[string]any{
		"phase": "enter", "ids": len(taskIds), "ids_cap": probe.CutIds(taskIds, 50), "req": probeReq,
	})
	probeStats := newCtrlProbeStats()
	seen := make(map[int64]struct{})
	seenParents := make(map[int64]*ParentTask)
	// 并行投 cmdStop(各 actor 独立处理,setFailed 终态);wg.Wait 等全部完成再 cleanup
	var wg sync.WaitGroup
	// ack 应答等待条目（投递全部内联完成后再统一并行等待）
	type ackWait struct {
		task *ManagedTask
		ack  chan error
	}
	waits := make([]ackWait, 0, 16)
	// 目标收集（先解析去重并记录摘队凭据，整批一次摘队后再统一投递其余目标——摘队与
	// 命令投递具有明确先后关系）
	records := make([]ctrlTargetRecord, 0, 8)
	waitingObjs := make([]*ManagedTask, 0, 8)
	waitingTokens := make([]uint64, 0, 8)
	// 拒投目标（命令通道满＝命令未接受，任务仍活着）与未收口目标及原因：拒投目标的等待
	// 资格已恢复、任务继续存活，整树不得按已收口清理；收口聚合为部分失败错误。
	// 应答等待按任务并行，失败集写入互斥（收口读取在 wg.Wait 之后串行）
	rejectedStops := make(map[int64]struct{})
	stopFailures := make(map[int64]error)
	// activeTargets 本次请求解析出的可执行叶数（非终态、已派发）。终态叶幂等跳过不计入，
	// 用于判定「所有可执行叶均已取得提交权且无一能停止」的单项失败应答。
	activeTargets := 0
	var stopFailuresMu sync.Mutex
	for _, taskId := range taskIds {
		targets, parent, ok := m.resolveTargets(taskId)
		if !ok {
			continue
		}
		if parent != nil {
			// 同父多 taskId 只 cleanup 一次
			seenParents[parent.taskId] = parent
		}
		for _, child := range targets {
			if _, dup := seen[child.taskId]; dup {
				continue
			}
			seen[child.taskId] = struct{}{}
			// 测点：目标分类逐类计数（含因终态/未派发被守卫跳过的目标）
			if probe.On() {
				probeStats.addClass(probeTargetClass(child))
			}
			// 守卫:未首次 dispatch 的 Created 兄弟不响应控制命令
			if !child.actorStarted.Load() && child.GetState() == TaskStateCreated {
				continue
			}
			state := child.GetState()
			// 跳过已终态子任务：不对已完成的任务重复停止，避免 finished 计数倒退与重复清理
			if state == TaskStateFinished || state == TaskStateFailed || state == TaskStatePartlyFinished {
				continue
			}
			activeTargets++
			// 已取得执行资格的目标（处理中/暂停中/停止中）：分类即内联投递，停止命令微秒级
			// 到达、由 actor 正常中断在途执行
			if state == TaskStateProcessing || state == TaskStatePausing || state == TaskStateStopping {
				ack := make(chan error, 1)
				if !child.postCmd(taskCmd{kind: cmdStop, ack: ack, req: probeReq}) {
					if probe.On() {
						probeStats.addRejected()
					}
				}
				waits = append(waits, ackWait{task: child, ack: ack})
				continue
			}
			rec := ctrlTargetRecord{task: child}
			if state == TaskStateWaiting {
				rec.token = child.queueToken.Load()
				waitingObjs = append(waitingObjs, child)
				waitingTokens = append(waitingTokens, rec.token)
			}
			if state == TaskStateWaitingForInput {
				// 确认锁内摘除登记（记录确认请求标识与代次供拒投恢复），迟到的 ConfirmReplace 不再投答复
				rec.confirmID, rec.confirmGen, _ = m.detachWaitingForInput(child)
			}
			records = append(records, rec)
		}
	}
	// 批量摘队（一次锁内稳定过滤）：O(队列长度+目标数量)，保留未移除项相对顺序，按对象及
	// 排队标识撤销在途唤醒登记；无登记目标（唤醒竞态已自行出队，此刻已在执行）优先补投
	noopRunning := make(map[int64]bool)
	if len(waitingObjs) > 0 {
		report := m.removeFromQueueBatch(waitingObjs, waitingTokens)
		if probe.On() {
			probeStats.addRemovalBatch(report.removedCount, report.scanLen)
		}
		// 无登记目标（唤醒竞态已自行出队、此刻已在执行）优先补投，先于其余目标批量投递
		for _, obj := range report.noopTargets {
			noopRunning[obj.taskId] = true
			ack := make(chan error, 1)
			if !obj.postCmd(taskCmd{kind: cmdStop, ack: ack, req: probeReq}) {
				if probe.On() {
					probeStats.addRejected()
				}
				// 目标未接受停止命令仍存活，整树不得按已收口清理
				rejectedStops[obj.taskId] = struct{}{}
				stopFailures[obj.taskId] = ErrCmdQueueFull
			}
			waits = append(waits, ackWait{task: obj, ack: ack})
		}
		// 测点发射（载荷锁内测得，此处锁外发射）
		emitQueueRemoveEvents(report)
	}
	// 锁外投递其余目标（已摘队/确认摘除目标）：postCmd 非阻塞、不持任何 Manager 锁；
	// 应答等待按任务并行（有界等待）
	for _, rec := range records {
		if noopRunning[rec.task.taskId] {
			continue // 唤醒竞态目标已随批量摘队优先补投，不重复投递
		}
		ack := make(chan error, 1)
		// 拒投（命令通道满）＝命令未被接受：等待资格撤销未完成，按摘队时记录的对象与
		// 排队/登记凭据核对后恢复（等待队列资格或确认登记）；应答超时属命令已接受，
		// 不盲目恢复，后续状态仍由 actor 处理
		if !rec.task.postCmd(taskCmd{kind: cmdStop, ack: ack, req: probeReq}) {
			if probe.On() {
				probeStats.addRejected()
			}
			// 目标未接受停止命令仍存活（等待资格已恢复），整树不得按已收口清理
			rejectedStops[rec.task.taskId] = struct{}{}
			stopFailures[rec.task.taskId] = ErrCmdQueueFull
			m.restoreQueueEligibility(rec.task, rec.token)
			m.restoreWaitingForInput(rec.task, rec.confirmID, rec.confirmGen)
		}
		waits = append(waits, ackWait{task: rec.task, ack: ack})
	}
	for _, w := range waits {
		wg.Add(1)
		go func(c *ManagedTask, ack chan error) {
			defer wg.Done()
			// 有界等待:命令被丢弃、actor 已退出或应答超时即返回,批量停止不因单任务异常无限等待
			if err := c.probeWaitAck(cmdStop, probeReq, ack); err != nil {
				logger.Log.Warnf("[TaskManager] 批量停止:任务 %d 停止应答异常: %v", c.taskId, err)
				stopFailuresMu.Lock()
				stopFailures[c.taskId] = err
				stopFailuresMu.Unlock()
			}
		}(w.task, w.ack)
	}
	wg.Wait()

	// 提交窗内的停止拒绝（执行面已取得提交权）：经停止应答通道回报。若本次请求的全部
	// 可执行叶都被拒且没有其他失败，按单项失败原文返回（前端沿用既有错误提示）；
	// 部分停止时其余仍可停止的叶继续停止，提交中任务继续运行（不清理整树、不新增提示）。
	commitRejected := make(map[int64]struct{})
	otherFailures := make(map[int64]error, len(stopFailures))
	stopFailuresMu.Lock()
	for id, ferr := range stopFailures {
		if errors.Is(ferr, ErrStopInCommitPhase) {
			commitRejected[id] = struct{}{}
		} else {
			otherFailures[id] = ferr
		}
	}
	stopFailuresMu.Unlock()
	allCommitRejected := len(commitRejected) > 0 && len(otherFailures) == 0 && len(commitRejected) >= activeTargets

	// 父任务树:主动清理 parentMap + 残留子任务。不依赖子任务 actor 退出时 cleanupFinishedTask 的
	// 时序——已 Finished/Paused/Waiting 的子任务无运行 goroutine 不会触发 cleanupFinishedTask,
	// 会导致 parentMap 残留、重启时误判"已在运行"。存在拒投目标时不收口：命令未接受的目标
	// 仍存活（等待资格已恢复，随时可被唤醒继续执行），此时清理 parentMap/taskMap 会把在队
	// 目标变成登记之外的幽灵任务（不在内存注册表、仍在队列，唤醒后照常抢槽执行）——整树
	// 清理仅在全部停止命令被接受并应答（目标全部终态收口）时执行
	if len(rejectedStops) == 0 && len(commitRejected) == 0 {
		for _, parent := range seenParents {
			m.cleanupStoppedTree(parent.taskId, parent)
		}
	}
	// 叶子/独立任务(parent==nil):停止命令的内存收口由 handleStopCmd 单点完成——setFailed 后
	// cleanupFinishedTask 摘除 taskMap,父任务全部子任务终态时连带清 parentMap,无需此处主动清理

	// 部分失败：可识别错误保留已成功结果（已收口目标保持终态），不报整批成功——已接受
	// 并应答的停止属有效收口，未接受/未应答的目标按实际状态呈现，重新停止可继续推进
	var stopRetErr error
	if allCommitRejected {
		// 所有可执行叶均已进入提交阶段：沿用单项失败应答（停止未生效原文）
		stopRetErr = ErrStopInCommitPhase
	} else if len(otherFailures) > 0 {
		// 部分停止：提交权已取得的叶不算失败（继续运行，无新增提示），其余失败照常聚合
		stopRetErr = &StopPartialError{Failed: otherFailures}
	}

	// 测点：停止接口返回时点与聚合（拒投数>0 时整树不收口——拒投恢复的等待任务保持登记，
	// 与停止收口不冲突；已收口目标由 actor 自清理完成）
	stopFields := map[string]any{
		"phase": "return", "dur_ms": probe.Ms(time.Since(probeStopStart)),
		"parents": len(seenParents), "req": probeReq,
	}
	if len(rejectedStops) > 0 {
		stopFields["rejected"] = len(rejectedStops)
		stopFields["tree_cleanup"] = false
	}
	if len(commitRejected) > 0 {
		stopFields["commit_rejected"] = len(commitRejected)
		stopFields["tree_cleanup"] = false
	}
	if probe.On() {
		for k, v := range probeStats.snapshot() {
			stopFields[k] = v
		}
	}
	if stopRetErr != nil {
		stopFields["err"] = true
		stopFields["err_msg"] = stopRetErr.Error()
	}
	probe.Emit("stop_api", stopFields)
	return stopRetErr
}

// StopRunningBySiteWork 停止指定作品关联的运行中任务实例（不删 task 记录）
// 反查 (site_id, site_work_id) 关联任务，批量转发到 StopTaskTrees；非运行中的（不在 taskMap/parentMap）静默忽略
func (m *Manager) StopRunningBySiteWork(ctx context.Context, siteId int64, siteWorkId string) error {
	tasks, err := m.repo.ListBySiteAndSiteWorkID(ctx, siteId, siteWorkId)
	if err != nil {
		return fmt.Errorf("查询作品关联任务失败: %w", err)
	}
	taskIds := make([]int64, 0, len(tasks))
	for _, t := range tasks {
		taskIds = append(taskIds, t.GetID())
	}
	if len(taskIds) > 0 {
		_ = m.StopTaskTrees(ctx, taskIds)
	}

	// 清理所有关联任务（含仅存于 DB 的 Paused 任务）的下载暂存目录：
	// work 的 resource/store 即将被删除，残留暂存会在任务恢复时误续传已删作品的下载产物。
	// StopTaskTrees 只停内存中的运行实例，DB 中的任务暂存须在此显式清理
	if len(taskIds) > 0 && m.stagingCleaner != nil {
		if err := m.stagingCleaner.CleanStagingByTaskIds(ctx, taskIds); err != nil {
			logger.Log.Warnf("清理作品关联任务下载暂存目录失败: %v", err)
		}
	}

	return nil
}

// stopWaitPollInterval 停止后等待终态的轮询间隔（终态即时落盘，正常路径首轮或次轮即命中）
const stopWaitPollInterval = 100 * time.Millisecond

// StopAndWaitTerminal 停止任务树并等待全部内存目标离开运行态（task.RunningStopper 实现，任务
// 删除链「先停后删」编排调用）。停止走 StopTaskTrees 立即取消路径（Waiting=队列摘除、Processing=
// 取消执行 ctx，终态即时落盘）；等待按内存目标态轮询，timeout 内未清空返回 ErrStopWaitTimeout
// （调用方拒绝本次删除，不强行删除——删行但执行继续属不可预期态）。不在内存的行（未启动、已
// 终态清理或崩溃残留）无 actor 可停可等，视为非运行直通
func (m *Manager) StopAndWaitTerminal(ctx context.Context, taskIds []int64, timeout time.Duration) error {
	if len(taskIds) == 0 {
		return nil
	}
	// 等待预算覆盖整体编排（含停止本身的命令应答等待），单次删除的总时延有界
	deadline := time.Now().Add(timeout)
	// 停止部分失败（拒投/应答超时）不直接拒绝删除编排：未收口目标仍活着（等待资格已恢复，
	// 运行态轮询会如实识别）或终态尚未确认——删除能否继续以「内存运行态清空」为准轮询判定，
	// 未清空时超时拒绝
	if err := m.StopTaskTrees(ctx, taskIds); err != nil {
		logger.Log.Warnf("[TaskManager] 先停后删: 停止部分失败, 按运行态轮询判定: %v", err)
	}
	for {
		if !m.hasRunningTargets(taskIds) {
			return nil
		}
		if time.Now().After(deadline) {
			return ErrStopWaitTimeout
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(stopWaitPollInterval):
		}
	}
}

// hasRunningTargets 入参任务树内是否有仍处运行态的内存目标。目标解析复用 resolveTargets
// （与 StopTaskTrees 同一解析——独立任务 pid=0 只入 taskMap 不入 parentMap，绕过该解析会
// 漏判独立任务）；运行集=可停集：非终态且非「未派发的 Created 兄弟」（整树加载驻留内存但
// 从未执行、无 actor 活动）。id 不在 taskMap/parentMap（未启动、已终态清理或崩溃残留行）
// 无内存实例，视为非运行
func (m *Manager) hasRunningTargets(taskIds []int64) bool {
	for _, taskId := range taskIds {
		targets, _, ok := m.resolveTargets(taskId)
		if !ok {
			continue
		}
		for _, child := range targets {
			state := child.GetState()
			// 守卫同 StopTaskTrees：未首次 dispatch 的 Created 兄弟不参与运行判定
			if state == TaskStateCreated && !child.actorStarted.Load() {
				continue
			}
			if !isTerminalState(state) {
				return true
			}
		}
	}
	return false
}

// RetryTaskTrees 批量重试任务(保留各任务已记录的执行模式:重试=按原模式再来一次)
func (m *Manager) RetryTaskTrees(ctx context.Context, taskIds []int64) error {
	logger.Log.Infof("[TaskManager] 批量重试任务: taskIds=%v", taskIds)
	// 不重置 DB 状态，Finished/Failed/Created 子任务均会重新执行
	return m.startTaskTrees(ctx, taskIds)
}

// GetTaskTreeState 获取任务状态:父任务返回聚合状态、叶子/独立任务返回自身状态
func (m *Manager) GetTaskTreeState(taskId int64) (TaskState, error) {
	targets, parent, ok := m.resolveTargets(taskId)
	if !ok {
		return TaskStateCreated, ErrTaskTreeNotFound
	}
	if parent != nil {
		// 父任务树:返回聚合的父任务状态
		return parent.GetState(), nil
	}
	// 叶子/独立任务:返回自身状态
	return targets[0].GetState(), nil
}

// GetTaskState 获取任务状态
func (m *Manager) GetTaskState(taskId int64) (TaskState, error) {
	m.mu.RLock()
	managedTask, ok := m.taskMap[taskId]
	m.mu.RUnlock()

	if !ok {
		return TaskStateCreated, ErrTaskTreeNotFound
	}

	return managedTask.GetState(), nil
}

// GetPusher 获取任务事件推送器
func (m *Manager) GetPusher() TaskEventPusher {
	return m.deps.Pusher
}

// SetPusher 设置任务事件推送器（用于 emitter 延迟就绪时替换 Noop）
func (m *Manager) SetPusher(pusher TaskEventPusher) {
	m.deps.Pusher = pusher
}

// GetTaskSnapshot 获取当前所有活跃任务的完整状态快照（只读查询：不触发桌面推送，
// 也不消耗桌面推送的移除补取记录；移除字段取自管理器自己的最近移除记录）
func (m *Manager) GetTaskSnapshot() *TaskSnapshotDTO {
	return m.BuildSnapshot()
}

// IsIdle 检查任务管理器是否处于空闲状态（没有运行中的任务）
func (m *Manager) IsIdle() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.taskMap) == 0
}

// pluginTaskScope 判定任务状态是否计入插件生命周期操作（停用/换版）名下的任务口径，并给出
// 类别：运行中=Processing/Pausing/Stopping/WaitingForInput（在途执行、执行中收敛或执行中待
// 用户确认——插件停用会打断其插件交互）；排队中=Waiting（未取得并发名额，名额一空即被自动
// 唤醒）。Created/Paused/终态不计（未启动与已暂停的任务不阻塞插件停用，暂停任务随停用的
// 存续由用户自行处置）。计数与按插件终止共用本判据
func pluginTaskScope(s TaskState) (inScope, queued bool) {
	switch s {
	case TaskStateProcessing, TaskStatePausing, TaskStateStopping, TaskStateWaitingForInput:
		return true, false
	case TaskStateWaiting:
		return true, true
	default:
		return false, false
	}
}

// CountByPlugin 统计插件名下运行中与排队中的任务数（口径见 pluginTaskScope）。插件身份在
// 作品任务领域行——先取内存活跃任务集，再经窄投影批量读领域行按插件身份内存过滤（调用
// 频率=插件停用/换版拦截，低频）。窄投影读库失败时返回错误：停用前检查与确认框拿不到如实
// 数字，调用方按错误拒绝操作，不按零放行
func (m *Manager) CountByPlugin(pluginPublicId string) (running, queued int, err error) {
	m.mu.RLock()
	ids := make([]int64, 0, len(m.taskMap))
	queuedIds := make(map[int64]struct{})
	for id, mt := range m.taskMap {
		if inScope, isQueued := pluginTaskScope(mt.GetState()); inScope {
			ids = append(ids, id)
			if isQueued {
				queuedIds[id] = struct{}{}
			}
		}
	}
	m.mu.RUnlock()

	if m.workTaskProjector == nil || len(ids) == 0 {
		return 0, 0, nil
	}
	rows, err := m.workTaskProjector.ListByIds(context.Background(), ids)
	if err != nil {
		logger.Log.Warnf("[TaskManager] 插件任务计数投影作品任务领域行失败: %v", err)
		return 0, 0, fmt.Errorf("%w: %w", ErrPluginTaskStateUnknown, err)
	}
	for _, id := range ids {
		wt := rows[id]
		if wt == nil || !wt.PluginPublicID.Valid || wt.PluginPublicID.String != pluginPublicId {
			continue
		}
		if _, isQueued := queuedIds[id]; isQueued {
			queued++
		} else {
			running++
		}
	}
	return running, queued, nil
}

// StopTasksByPlugin 终止插件名下运行中与排队中的全部任务（口径见 pluginTaskScope；插件取消
// 信任/强制停用链路调用，调用方传入失败原因写入各任务的 Failed 终态）。处置复用停止链路：
// 先同步摘除等待中的队列条目与等待确认的确认条目——被终止的运行中任务释放并发名额唤醒
// 队首时，已唤不醒本次要终止的等待中任务；再投递停止命令（带失败原因、跳过插件停止通知）。
// 不等应答：调用方可能持插件状态机锁，终止与内存收口由各任务 actor 的停止命令处理异步
// 完成。窄投影读库失败时返回错误（无法圈定该插件的任务，不部分终止）
func (m *Manager) StopTasksByPlugin(ctx context.Context, pluginPublicId string, failReason string) error {
	m.mu.RLock()
	candidates := make([]*ManagedTask, 0, 4)
	for _, mt := range m.taskMap {
		if inScope, _ := pluginTaskScope(mt.GetState()); inScope {
			candidates = append(candidates, mt)
		}
	}
	m.mu.RUnlock()

	if len(candidates) == 0 || m.workTaskProjector == nil {
		return nil
	}
	ids := make([]int64, len(candidates))
	for i, mt := range candidates {
		ids[i] = mt.taskId
	}
	rows, err := m.workTaskProjector.ListByIds(ctx, ids)
	if err != nil {
		logger.Log.Warnf("[TaskManager] 按插件终止任务投影作品任务领域行失败: %v", err)
		return fmt.Errorf("%w: %w", ErrPluginTaskStateUnknown, err)
	}
	targets := make([]*ManagedTask, 0, len(candidates))
	for _, mt := range candidates {
		wt := rows[mt.taskId]
		if wt != nil && wt.PluginPublicID.Valid && wt.PluginPublicID.String == pluginPublicId {
			targets = append(targets, mt)
		}
	}
	if len(targets) == 0 {
		return nil
	}

	// 第一步：摘除排队与确认条目（等待队列整批一次稳定过滤；确认条目逐个在确认锁内核对
	// 登记身份后摘除并记录确认请求标识——被终止的运行中任务释放并发名额唤醒队首时，已唤
	// 不醒本次要终止的等待中任务）
	probeReq := m.nextProbeReq("stop_plugin")
	probeStats := newCtrlProbeStats()
	records := make([]ctrlTargetRecord, 0, len(targets))
	waitingObjs := make([]*ManagedTask, 0, len(targets))
	waitingTokens := make([]uint64, 0, len(targets))
	for _, mt := range targets {
		rec := ctrlTargetRecord{task: mt}
		switch mt.GetState() {
		case TaskStateWaiting:
			rec.token = mt.queueToken.Load()
			waitingObjs = append(waitingObjs, mt)
			waitingTokens = append(waitingTokens, rec.token)
		case TaskStateWaitingForInput:
			rec.confirmID, rec.confirmGen, _ = m.detachWaitingForInput(mt)
		default:
		}
		records = append(records, rec)
	}
	if len(waitingObjs) > 0 {
		report := m.removeFromQueueBatch(waitingObjs, waitingTokens)
		if probe.On() {
			probeStats.addRemovalBatch(report.removedCount, report.scanLen)
		}
		// 测点发射（载荷锁内测得，此处锁外发射）
		emitQueueRemoveEvents(report)
	}
	// 第二步：锁外投递停止命令，fire-and-forget；拒投（命令通道满）＝命令未被接受，按摘队
	// 时记录的对象与排队/登记凭据核对后恢复等待资格或确认登记并触发调度，不使该任务滞留
	// 队列/确认表之外
	for _, rec := range records {
		if !rec.task.postCmd(taskCmd{kind: cmdStop, failReason: failReason, noInterruptNotify: true, req: probeReq}) {
			if probe.On() {
				probeStats.addRejected()
			}
			m.restoreQueueEligibility(rec.task, rec.token)
			m.restoreWaitingForInput(rec.task, rec.confirmID, rec.confirmGen)
		}
	}
	// 测点：按插件终止的圈定规模与摘队/拒投聚合（不等应答——终止与收口由各 actor 异步完成）
	if probe.On() {
		fields := probeStats.snapshot()
		fields["targets"] = len(targets)
		fields["req"] = probeReq
		probe.Emit("stop_plugin_api", fields)
	}
	return nil
}

// IsKnownTaskType 任务类型是否已注册：执行面策略表成员查询。
// 实现 task.TaskTypeRegistry（app.go 装配注入 task.Service，供创建路径成员校验）
func (m *Manager) IsKnownTaskType(taskType string) bool {
	return m.strategies[taskType] != nil
}

// ConfirmReplace 用户确认替换或跳过重复作品。
// 任务阻塞在执行内的确认等待（actor 阻塞在 Execute 内，cmdCh 无人消费），直接向确认通道
// 投递答复，由 WaitReplaceConfirm 唤醒继续执行。
// replace 答复在投递前同步预检涉及作品的分享拉取锁（checkConfirmWorkLocks）：命中不摘确认
// 条目、不投递，返回 shareLock.ErrWorkLocked 直达前端（前端弹强制解锁确认，用户知情解锁后
// 重发本答复即放行）；skip 答复不动作品资源，不查锁
func (m *Manager) ConfirmReplace(taskId int64, action string) error {
	m.waitingForInputMu.Lock()
	task, ok := m.waitingForInputMap[taskId]
	if !ok {
		m.waitingForInputMu.Unlock()
		return ErrTaskTreeNotFound
	}
	if action != "skip" {
		if err := m.checkConfirmWorkLocks(task); err != nil {
			m.waitingForInputMu.Unlock()
			return err
		}
	}
	delete(m.waitingForInputMap, taskId)
	m.waitingForInputMu.Unlock()
	task.confirmConflictWorkIds = nil
	task.confirmConflicts = nil
	task.confirmRequestID = ""

	logger.Log.Infof("[TaskManager] 确认替换任务: taskId=%d, action=%s", taskId, action)
	task.confirmCh <- replaceConfirmResult{decision: confirmDecision(action)}
	return nil
}

// ConfirmReplaceBatch 批量确认替换或跳过重复作品
// 未在等待确认Map中的任务ID会被静默跳过（尽力而为）。replace 答复投递前同步预检全部涉及作品
// 的分享拉取锁：任一命中即整体不投递（任务全部留在等待确认表，用户解锁后重发本答复），
// 返回 shareLock.ErrWorkLocked；skip 答复不查锁。加锁提取任务后逐个投确认通道，各 actor 独立处理
func (m *Manager) ConfirmReplaceBatch(taskIds []int64, action string) error {
	m.waitingForInputMu.Lock()
	tasks := make([]*ManagedTask, 0, len(taskIds))
	for _, id := range taskIds {
		if task, ok := m.waitingForInputMap[id]; ok {
			tasks = append(tasks, task)
		}
	}
	if action != "skip" {
		for _, task := range tasks {
			if err := m.checkConfirmWorkLocks(task); err != nil {
				m.waitingForInputMu.Unlock()
				return err
			}
		}
	}
	for _, task := range tasks {
		delete(m.waitingForInputMap, task.taskId)
	}
	m.waitingForInputMu.Unlock()

	logger.Log.Infof("[TaskManager] 批量确认替换: count=%d, action=%s", len(tasks), action)
	for _, task := range tasks {
		task.confirmConflictWorkIds = nil
		task.confirmConflicts = nil
		task.confirmRequestID = ""
		task.confirmCh <- replaceConfirmResult{decision: confirmDecision(action)}
	}
	return nil
}

// checkConfirmWorkLocks 替换答复投递前置作品锁预检：涉及作品=任务等待确认时记录的冲突作品集合
// （WaitReplaceConfirm 进入等待时记录），任一被分享拉取持有即返回 shareLock.ErrWorkLocked
// （确认替换的执行会软删其活行 store 文件，在途拉取会读到源文件消失）
func (m *Manager) checkConfirmWorkLocks(task *ManagedTask) error {
	for _, workId := range task.confirmConflictWorkIds {
		if m.deps.WorkLockChecker.IsLocked(context.Background(), workId) {
			logger.Log.Infof("[TaskManager] 替换确认被作品锁拒绝: taskId=%d 涉及作品 %d 正被分享拉取持有", task.taskId, workId)
			return shareLock.ErrWorkLocked
		}
	}
	return nil
}

// GracefulShutdown 暂停所有瞬态任务并等待进入稳态（程序关闭阻断项，经 ShutdownGate 由
// app 在窗口销毁后、进程退出前有界等待）。shuttingDown 标志保证整体流程只执行一次
func (m *Manager) GracefulShutdown(ctx context.Context) error {
	if !m.shuttingDown.CompareAndSwap(false, true) {
		return nil
	}
	logger.Log.Info("[TaskManager] 开始优雅关闭")

	// 清空等待队列与在途唤醒登记
	m.mu.Lock()
	for _, t := range m.waitingQueue {
		t.cancel()
	}
	m.waitingQueue = nil
	m.queuedSet = make(map[int64]*ManagedTask)
	m.pendingWake = make(map[int64]uint64)
	tasks := make([]*ManagedTask, 0, len(m.taskMap))
	for _, t := range m.taskMap {
		tasks = append(tasks, t)
	}
	m.mu.Unlock()

	// 等待用户确认的任务：全部阻塞在执行内的确认等待（actor 阻塞在 Execute 内），取消其 ctx
	// 使 WaitReplaceConfirm 返回取消、Execute 退出、actor 收尾——DB 行停留执行前值、不落库，
	// 重启后按执行前状态给操作入口。在释放等待确认表锁后取消（等待原语的取消分支会取同一把锁自移除）
	m.waitingForInputMu.Lock()
	waiting := make([]*ManagedTask, 0, len(m.waitingForInputMap))
	for _, t := range m.waitingForInputMap {
		waiting = append(waiting, t)
	}
	m.waitingForInputMap = make(map[int64]*ManagedTask)
	m.waitingForInputMu.Unlock()
	for _, t := range waiting {
		t.cancel()
	}

	// 并行暂停所有 Processing 任务:暂停发起与应答等待按任务并行,单任务的中断通知等待
	// (执行面 Pause RPC 转发,至多中断通知上界)不叠加进整体关闭耗时
	var pauseWg sync.WaitGroup
	for _, t := range tasks {
		if t.GetState() == TaskStateProcessing {
			pauseWg.Add(1)
			go func(t *ManagedTask) {
				defer pauseWg.Done()
				if err := t.Pause(); err != nil {
					logger.Log.Warnf("[TaskManager] 优雅关闭：暂停任务 %d 失败: %v", t.taskId, err)
				}
			}(t)
		}
	}
	pauseWg.Wait()

	// 等待所有任务进入稳态（驻留态任务以执行轮在途标志等待真实退出完成——不靠固定 sleep
	// 代替完成证明）
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	for {
		allSettled := true
		for _, t := range tasks {
			if !isShutdownSettled(t) {
				allSettled = false
				break
			}
		}
		if allSettled {
			break
		}
		select {
		case <-ctx.Done():
			// 预算耗尽仍要收尾刷盘：把已登记的稳定态尽量落库后再退出（不静默丢行）
			close(m.closeCh)
			<-m.flushDone
			return m.finalFlushRetry(ctx)
		case <-ticker.C:
		}
	}

	// 最终批写：真实执行策略退出、命令与终态清理及所有会触发状态登记的回调均已完成
	//（暂停 ack 即其状态回调同步完成的证明；驻留态任务以执行轮在途标志确认退出），
	// flushLoop 退出时执行最后一次 doFlush，残余回灌行再经预算内重试直至落库——
	// 超时或永久失败向 ShutdownGate 返回可诊断错误与未提交集合，不静默退出
	close(m.closeCh)
	<-m.flushDone
	return m.finalFlushRetry(ctx)
}

// finalFlushRetry 关闭最终刷写的重试：flushLoop 退出后批量通道仍残留回灌行（写失败待重试）
// 时按固定间隔循环重试直至落库或调用方预算耗尽。成功返回 nil；超时/取消返回可诊断错误
// （携带未提交任务清单），由 ShutdownGate/应用关闭路径汇总上报——等待超时不丢更新
func (m *Manager) finalFlushRetry(ctx context.Context) error {
	interval := time.NewTicker(100 * time.Millisecond)
	defer interval.Stop()
	var lastOut flushOutcome
	for {
		m.pendingMu.Lock()
		remaining := make([]int64, 0, len(m.pendingStatusUpdates))
		for id := range m.pendingStatusUpdates {
			remaining = append(remaining, id)
		}
		m.pendingMu.Unlock()
		if len(remaining) == 0 {
			if len(lastOut.missing) > 0 {
				return fmt.Errorf("关闭最终刷写: %d 个任务行已删除不可确认: %v", len(lastOut.missing), probe.CutIds(lastOut.missing, 50))
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("关闭最终刷写超时, %d 个任务状态未提交: %v (最后错误: %v)", len(remaining), probe.CutIds(remaining, 50), lastOut.writeErr)
		case <-interval.C:
		}
		lastOut = m.doFlush()
	}
}

// isShutdownSettled 优雅关闭的单任务收口判定：稳定态，或无在途执行的驻留态——
// 等待队列的 Waiting/确认等待的 WaitingForInput（两者在关闭起始已被取消，执行已结束）
// 与未派发的 Created（从未启动）。驻留态不会自发迁移进稳定态，按稳定态等待会耗尽
// 全部等待预算（进程滞留到超时才退出）；执行轮在途标志未复位说明取消收尾（执行退出、
// 槽位释放与调度）仍在途，等待其真实完成——不用固定 sleep 代替完成证明
func isShutdownSettled(t *ManagedTask) bool {
	if isStableState(t.GetState()) {
		return true
	}
	switch t.GetState() {
	case TaskStateWaiting, TaskStateWaitingForInput, TaskStateCreated:
		return !t.executing.Load()
	default:
		return false
	}
}

// 辅助方法

// claimTask 原子 insert-or-get 子任务(创建层守卫):同一 taskId 在 taskMap 中只存在一个 ManagedTask。
// 并发开始同一任务时,赢家创建+注册,输者复用赢家的对象(其本轮 newManagedTask 产物被丢弃)。
// newManagedTask 在锁外执行,用 double-check 保证唯一插入。
func (m *Manager) claimTask(t *domain.Task) (mt *ManagedTask, created bool) {
	m.mu.Lock()
	if existing, ok := m.taskMap[t.GetID()]; ok {
		m.mu.Unlock()
		return existing, false
	}
	m.mu.Unlock()

	nm := m.newManagedTask(t)
	if nm == nil {
		return nil, false
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if existing, ok := m.taskMap[t.GetID()]; ok {
		return existing, false // 输者复用赢家
	}
	m.taskMap[nm.taskId] = nm
	m.registerRuntimeLocked(nm.taskId, nm)
	return nm, true
}

// registerRuntimeLocked 登记运行态快照索引（调用方持有 m.mu）
func (m *Manager) registerRuntimeLocked(id int64, runtime any) {
	m.runtimeMu.Lock()
	m.runtimeIndex[id] = runtime
	m.runtimeMu.Unlock()
}

// unregisterRuntimeLocked 摘除运行态快照索引（调用方持有 m.mu）
func (m *Manager) unregisterRuntimeLocked(id int64) {
	m.runtimeMu.Lock()
	delete(m.runtimeIndex, id)
	m.runtimeMu.Unlock()
}

// nextRunRound 分配一个新的执行轮次标识
func (m *Manager) nextRunRound() uint64 {
	return m.roundSeq.Add(1)
}

// claimParent 原子 insert-or-get 父任务(创建层守卫):NewParentTask 仅结构初始化,可在锁内完成
func (m *Manager) claimParent(id int64, name string) (*ParentTask, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if existing, ok := m.parentMap[id]; ok {
		return existing, false
	}
	p := NewParentTask(id, name)
	p.runRound = m.nextRunRound()
	m.parentMap[id] = p
	m.registerRuntimeLocked(id, p)
	return p, true
}

// isUnitLoaded 实时检查单元是否已加载(独立任务查 taskMap,父任务查 parentMap)。
// 仅作 loadAndStartTaskTrees 的快路径优化;并发安全最终由 claimTask/claimParent 保证。
func (m *Manager) isUnitLoaded(unitId int64, isStandalone bool) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if isStandalone {
		_, ok := m.taskMap[unitId]
		return ok
	}
	_, ok := m.parentMap[unitId]
	return ok
}

// recordRemovedRuntime 记录一条被移除任务的运行态（含执行轮次与版本），供外部快照移除字段
// 与订阅移除补取按需只读查询；查询与桌面发送都不消耗该记录
func (m *Manager) recordRemovedRuntime(rt TaskRuntime) {
	item := &TaskSnapshotItem{
		ID:       rt.ID,
		TaskName: rt.TaskName,
		TaskType: rt.TaskType,
		ParentID: rt.ParentID,
		Status:   int(rt.State),
		Total:    rt.Total,
		Finished: rt.Finished,
		Version:  rt.Version,
		Round:    rt.Round,
	}
	entry := &removedRuntimeEntry{runtime: rt, item: item}
	m.removalMu.Lock()
	if rt.IsParent {
		m.removedParentEntries = append(m.removedParentEntries, entry)
		if len(m.removedParentEntries) > removalLedgerLimit {
			m.removedParentEntries = m.removedParentEntries[len(m.removedParentEntries)-removalLedgerLimit:]
		}
	} else {
		m.removedTaskEntries = append(m.removedTaskEntries, entry)
		if len(m.removedTaskEntries) > removalLedgerLimit {
			m.removedTaskEntries = m.removedTaskEntries[len(m.removedTaskEntries)-removalLedgerLimit:]
		}
	}
	m.removalMu.Unlock()
}

// RemovedRuntime 按任务 ID 查询最近移除记录中的运行态（供桌面订阅移除事件关联执行轮次）
func (m *Manager) RemovedRuntime(taskID int64) (TaskRuntime, bool) {
	m.removalMu.Lock()
	defer m.removalMu.Unlock()
	for i := len(m.removedTaskEntries) - 1; i >= 0; i-- {
		if m.removedTaskEntries[i].runtime.ID == taskID {
			return m.removedTaskEntries[i].runtime, true
		}
	}
	for i := len(m.removedParentEntries) - 1; i >= 0; i-- {
		if m.removedParentEntries[i].runtime.ID == taskID {
			return m.removedParentEntries[i].runtime, true
		}
	}
	return TaskRuntime{}, false
}

// RuntimeSnapshot 读取任务（父任务或子/独立任务）当前运行态快照；不在内存返回 false。
// 快照索引与 dict 分离，订阅/有界推送可重复读取而不持任务主锁。
func (m *Manager) RuntimeSnapshot(taskID int64) (TaskRuntime, bool) {
	m.runtimeMu.RLock()
	entry, ok := m.runtimeIndex[taskID]
	m.runtimeMu.RUnlock()
	if !ok {
		return TaskRuntime{}, false
	}
	switch object := entry.(type) {
	case *ManagedTask:
		return object.runtimeSnapshot(), true
	case *ParentTask:
		return object.runtimeSnapshot(), true
	default:
		return TaskRuntime{}, false
	}
}

// SetSubscriptionHub 注入桌面任务订阅服务（有界推送装配时注入；nil 表示当前推送模式
// 未启用订阅协议）
func (m *Manager) SetSubscriptionHub(hub *TaskSubscriptionHub) {
	m.subscriptionHub.Store(hub)
}

// SubscriptionHub 取得当前任务订阅服务（未装配时返回 nil）
func (m *Manager) SubscriptionHub() *TaskSubscriptionHub {
	return m.subscriptionHub.Load()
}

// ParentSummaryRebuilds 已执行的父任务汇总重建次数（正常增量维护路径恒为零）
func (m *Manager) ParentSummaryRebuilds() uint64 {
	return m.parentSummaryRebuilds.Load()
}

// RebuildParentSummary 重建指定父任务的状态计数并刷新汇总（成员或状态被外部修改后的
// 受控恢复入口；只处理受影响父任务，不遍历其他树）
func (m *Manager) RebuildParentSummary(parentID int64) bool {
	m.mu.RLock()
	parent, ok := m.parentMap[parentID]
	m.mu.RUnlock()
	if !ok {
		return false
	}
	parent.refreshMu.Lock()
	parent.RebuildCounts()
	parent.RefreshState()
	parent.refreshMu.Unlock()
	m.parentSummaryRebuilds.Add(1)
	return true
}

// cleanupFinishedTask 清理已终态的子任务，并检查父任务是否可清理
func (m *Manager) cleanupFinishedTask(mt *ManagedTask) {
	// 收集需要从前端 Store 移除的任务 ID（包含当前任务）
	removeIds := []int64{mt.taskId}

	// 从 taskMap 移除子任务
	m.mu.Lock()
	delete(m.taskMap, mt.taskId)
	m.unregisterRuntimeLocked(mt.taskId)
	m.recordRemovedRuntime(mt.runtimeSnapshot())

	// 检查父任务是否所有子任务已终态
	if mt.parentId != 0 {
		parent, ok := m.parentMap[mt.parentId]
		if ok && parent.AllChildrenTerminal() {
			// 确保父任务的最终状态被持久化到数据库
			parentUnlock := parentLockAcquire(parent, "cleanup_finished")
			_, newParentState, _, _ := parent.RefreshState()
			if isStableState(newParentState) {
				m.addToPending(parent.taskId, task.TaskStatusEnum(newParentState), "", "")
			}
			parentUnlock()

			// 收集仍在 taskMap 中的子任务（暂停中的任务），一并清理
			for _, child := range parent.GetChildren() {
				if _, exists := m.taskMap[child.taskId]; exists {
					removeIds = append(removeIds, child.taskId)
					delete(m.taskMap, child.taskId)
					m.unregisterRuntimeLocked(child.taskId)
					m.recordRemovedRuntime(child.runtimeSnapshot())
				}
			}

			logger.Log.Infof("[TaskManager] cleanupFinishedTask: 删除 parentMap[%d]（所有子任务终态）", mt.parentId)
			delete(m.parentMap, mt.parentId)
			m.unregisterRuntimeLocked(mt.parentId)
			m.recordRemovedRuntime(parent.runtimeSnapshot())
			m.mu.Unlock()
			m.deps.Pusher.PushParentTaskRemove([]int64{mt.parentId})
		} else {
			m.mu.Unlock()
		}
	} else {
		m.mu.Unlock()
	}

	// 通知前端批量移除子任务
	m.deps.Pusher.PushTaskRemove(removeIds)
}

// cleanupStoppedTree 停止任务树后主动清理内存：移除 parentMap 及仍在 taskMap 的子任务，持久化父任务终态。
// 停止后已 Finished/Paused/Waiting 的子任务无运行 goroutine 不会触发 cleanupFinishedTask，须由停止流程主动清理，
// 否则 parentMap 残留会导致重启时 loadAndStartTaskTrees 误判"已在运行"而跳过。
// 对后续退出的 Processing 子任务 goroutine 幂等：其 cleanupFinishedTask 发现 parent 已不在 parentMap 时仅清理自身。
func (m *Manager) cleanupStoppedTree(parentId int64, parent *ParentTask) {
	m.mu.Lock()
	// 幂等守卫:parentMap 已无该父即整树已清（停止命令的子任务自清理经 handleStopCmd→
	// cleanupFinishedTask,最后终态子任务会连带清掉 parentMap 与仍在 taskMap 的兄弟）,
	// 重复执行会二次持久化父终态并二次推送移除
	if _, ok := m.parentMap[parentId]; !ok {
		m.mu.Unlock()
		return
	}

	// 持久化父任务最终状态（停止后通常为 Failed 或 PartlyFinished）
	parentUnlock := parentLockAcquire(parent, "cleanup_stopped")
	_, newParentState, _, _ := parent.RefreshState()
	if isStableState(newParentState) {
		m.addToPending(parent.taskId, task.TaskStatusEnum(newParentState), "", "")
	}
	parentUnlock()

	// 收集并移除仍在 taskMap 的子任务（Paused/Waiting 等无 goroutine 清理的残留）
	removeIds := make([]int64, 0, len(parent.GetChildren()))
	for _, child := range parent.GetChildren() {
		if _, exists := m.taskMap[child.taskId]; exists {
			removeIds = append(removeIds, child.taskId)
			delete(m.taskMap, child.taskId)
			m.unregisterRuntimeLocked(child.taskId)
			m.recordRemovedRuntime(child.runtimeSnapshot())
			// 未首次 dispatch 的兄弟 actor 空转阻塞 cmdCh,须 cancel 退出避免 goroutine 泄漏
			if !child.actorStarted.Load() {
				child.cancel()
			}
		}
	}

	delete(m.parentMap, parentId)
	m.unregisterRuntimeLocked(parentId)
	m.recordRemovedRuntime(parent.runtimeSnapshot())
	logger.Log.Infof("[TaskManager] cleanupStoppedTree: 删除 parentMap[%d]（任务树已停止）", parentId)
	m.mu.Unlock()

	if len(removeIds) > 0 {
		m.deps.Pusher.PushTaskRemove(removeIds)
	}
	m.deps.Pusher.PushParentTaskRemove([]int64{parentId})
}

// taskUnitKind 任务单元类型:Start 加载层与控制操作(Pause/Stop/Resume)共用的分类语义
type taskUnitKind int

const (
	unitStandalone taskUnitKind = iota // 独立任务:Pid==0 且无子(单子折叠产物)
	unitLeaf                           // 叶子任务:Pid>0 且无子
	unitParent                         // 父任务:有子(集合任务)
)

// classifyTaskUnit 据任务的 Pid/HasChild 判定单元类型(单一分类来源)。
// Start 据此决定如何构建(taskMap/parentMap),控制操作经 resolveTargets 据内存状态解析目标,
// 二者共享同一套"独立/叶子/父"语义,避免判定分叉(曾致独立任务无法暂停/停止的回归)。
// 不变量:改此分类须保独立任务(pid=0、HasChild=false)与叶子(pid>0)均被正确归类,
// 否则执行/控制操作会漏掉独立 leaf——参见 memory leaf-task-regression-hotspot / standalone-task-pause-regression。
func classifyTaskUnit(t *domain.Task) taskUnitKind {
	if t.HasChild.Valid && t.HasChild.Bool {
		return unitParent
	}
	if t.Pid.Valid && t.Pid.Int64 > 0 {
		return unitLeaf
	}
	return unitStandalone
}

// resolveTargets 解析控制操作(Pause/Stop/Resume)的目标子任务集合。
// 返回目标切片、所属父任务(独立任务与叶子为 nil)、是否命中。父任务返回其全部子任务(整树操作);
// 叶子返回自身(操作叶子只作用于该叶子,不扩散兄弟);独立任务返回自身。单次 RLock 读取,返回的对象指针
// 在锁外迭代安全(对象自身线程安全:GetState/postCmd 各有同步)。目标范围据内存状态派生,无需 isLeaf。
func (m *Manager) resolveTargets(taskId int64) (targets []*ManagedTask, parent *ParentTask, ok bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	// 父任务本身:返回其全部子任务(整树操作)
	if p, hit := m.parentMap[taskId]; hit {
		return p.GetChildren(), p, true
	}
	// 叶子/独立任务
	mt, hit := m.taskMap[taskId]
	if !hit {
		return nil, nil, false
	}
	// 叶子(parentId>0)与独立任务(parentId==0)均返回自身;parent=nil 使 Stop 不触发整树 cleanup
	return []*ManagedTask{mt}, nil, true
}

// GetTaskStates 获取所有内存中任务的当前状态快照
// 实现 task.MemoryStateProvider 接口
func (m *Manager) GetTaskStates() map[int64]int {
	m.mu.RLock()
	defer m.mu.RUnlock()

	states := make(map[int64]int)

	// 子任务状态
	for id, mt := range m.taskMap {
		states[id] = int(mt.GetState())
	}

	// 父任务状态
	for id, pt := range m.parentMap {
		states[id] = int(pt.GetState())
	}

	// 等待确认的任务
	m.waitingForInputMu.Lock()
	for id, mt := range m.waitingForInputMap {
		states[id] = int(mt.GetState())
	}
	m.waitingForInputMu.Unlock()

	return states
}

// BuildSnapshot 构建当前所有活跃任务的完整状态快照（基于 taskMap/parentMap 实时状态）
// 实现 SnapshotDataProvider 接口
func (m *Manager) BuildSnapshot() *TaskSnapshotDTO {
	m.mu.RLock()
	defer m.mu.RUnlock()

	snapshot := &TaskSnapshotDTO{
		Tasks:       make([]*TaskSnapshotItem, 0, len(m.taskMap)+len(m.waitingForInputMap)),
		ParentTasks: make([]*TaskSnapshotItem, 0, len(m.parentMap)),
	}

	// 收集子任务快照（从 atomic 字段读取进度，并发安全）
	for _, mt := range m.taskMap {
		taskType := ""
		if mt.task != nil && mt.task.TaskType.Valid {
			taskType = mt.task.TaskType.String
		}
		snapshot.Tasks = append(snapshot.Tasks, &TaskSnapshotItem{
			ID:       mt.taskId,
			TaskName: mt.task.TaskName.String,
			TaskType: taskType,
			ParentID: mt.parentId,
			Status:   int(mt.GetState()),
			Total:    mt.progressTotal.Load(),
			Finished: mt.progressFinished.Load(),
			Version:  mt.stateVersion.Load(),
			Round:    mt.runRound,
		})
	}

	// 收集父任务快照
	for _, pt := range m.parentMap {
		pt.refreshMu.Lock()
		_, state, finished, total := pt.RefreshState()
		pt.refreshMu.Unlock()
		snapshot.ParentTasks = append(snapshot.ParentTasks, &TaskSnapshotItem{
			ID:       pt.taskId,
			TaskName: pt.taskName,
			Status:   int(state),
			Total:    int64(total),
			Finished: int64(finished),
			Version:  pt.version.Load(),
			Round:    pt.runRound,
		})
	}

	// 收集等待确认的任务（无进度数据）
	m.waitingForInputMu.Lock()
	for _, mt := range m.waitingForInputMap {
		taskType := ""
		if mt.task != nil && mt.task.TaskType.Valid {
			taskType = mt.task.TaskType.String
		}
		snapshot.Tasks = append(snapshot.Tasks, &TaskSnapshotItem{
			ID:       mt.taskId,
			TaskName: mt.task.TaskName.String,
			TaskType: taskType,
			ParentID: mt.parentId,
			Status:   int(mt.GetState()),
			Version:  mt.stateVersion.Load(),
			Round:    mt.runRound,
		})
	}
	m.waitingForInputMu.Unlock()

	// 最近移除记录（只读快照，不消耗桌面推进的移除缓冲）
	m.removalMu.Lock()
	snapshot.RemovedTasks = make([]*TaskSnapshotItem, 0, len(m.removedTaskEntries))
	for _, entry := range m.removedTaskEntries {
		snapshot.RemovedTasks = append(snapshot.RemovedTasks, cloneSnapshotItem(entry.item))
	}
	snapshot.RemovedParentTasks = make([]*TaskSnapshotItem, 0, len(m.removedParentEntries))
	for _, entry := range m.removedParentEntries {
		snapshot.RemovedParentTasks = append(snapshot.RemovedParentTasks, cloneSnapshotItem(entry.item))
	}
	m.removalMu.Unlock()

	return snapshot
}

// cloneSnapshotItem 复制快照条目，避免调用方修改影响移除记录
func cloneSnapshotItem(item *TaskSnapshotItem) *TaskSnapshotItem {
	if item == nil {
		return nil
	}
	dup := *item
	return &dup
}

// newManagedTask 构建托管任务并绑定执行面策略：按 task_type 查注册的策略表，
// 空类型/未注册类型拒启（创建路径已显式写类型，空值属数据异常）
func (m *Manager) newManagedTask(t *domain.Task) *ManagedTask {
	taskType := t.TaskType.String
	if !t.TaskType.Valid || taskType == "" {
		logger.Log.Errorf("获取任务执行面失败: 任务 %d 的 task_type 为空（创建路径未写显式类型）", t.GetID())
		return nil
	}
	strategy, ok := m.strategies[taskType]
	if !ok {
		logger.Log.Errorf("获取任务执行面失败: task_type %q 未注册策略", taskType)
		return nil
	}

	parentId := int64(0)
	if t.Pid.Valid {
		parentId = t.Pid.Int64
	}
	mt := NewManagedTask(t.GetID(), parentId, t, m.deps, m, m.semaphore)
	mt.strategy = strategy
	mt.runRound = m.nextRunRound()
	m.taskOwners.Store(mt.taskId, mt)
	// 冷加载持久化证据：DB 行是上一会话落定的执行前稳态（仅稳定态落库），稳定态行即
	// 无内存写入历史的暂停请求的已提交复用证据；接受运行命令后由 actor 清除
	if isStableState(TaskState(t.Status)) {
		mt.persistSettled.Store(true)
	}

	// 设置状态变化回调
	taskName := t.TaskName.String
	mt.SetOnStateChange(func(taskId int64, oldState, newState TaskState, errMsg string) {
		// 仅稳定状态写入数据库，瞬态只更新内存和前端（跳过收口回执行前状态，非稳定态天然不落盘）
		if isStableState(newState) {
			m.addToPendingOwned(taskId, task.TaskStatusEnum(newState), errMsg, mt.executionID, mt)
		}

		// 推送状态到前端
		m.deps.Pusher.PushStateChange(taskId, taskName, newState)

		// 刷新并持久化父任务状态
		if mt.parentId != 0 {
			// 持 m.mu(RLock) 跨 refreshMu,统一锁顺序为 m.mu → refreshMu(与 cleanupFinishedTask/cleanupStoppedTree/BuildSnapshot 一致)。
			// 旧实现先释放 m.mu 再 refreshMu.Lock→m.mu.RLock,与 cleanupFinishedTask(m.mu.Lock→refreshMu.Lock) 形成锁顺序死锁:
			// 并发完成时 cleanupFinishedTask 阻塞 → executeTask 不退出 → 信号量槽泄漏 → 并行度逐渐下降到 1。
			// 持 RLock 期间 cleanupFinishedTask 无法删 parentMap(需 m.mu Lock),故 ok 判定稳定,无需二次检查。
			m.mu.RLock()
			parent, ok := m.parentMap[mt.parentId]
			if ok {
				parentUnlock := parentLockAcquire(parent, "child_state_change")
				oldParentState, newParentState, finishedCount, total := parent.RefreshState()
				logger.Log.Infof("[TaskManager] 父任务状态刷新: parentId=%d, old=%s, new=%s, finished=%d/%d", parent.taskId, taskStateName(oldParentState), taskStateName(newParentState), finishedCount, total)
				if oldParentState != newParentState && isStableState(newParentState) {
					// 父任务无错误信息，传空字符串（清除 error_message）
					m.addToPending(parent.taskId, task.TaskStatusEnum(newParentState), "", "")
				}
				parentUnlock()
				// 前端推送在聚合锁外执行：锁内只聚合状态与持久化登记——21k 子任务并发迁移时
				// 锁内推送会使 refreshMu 持有放大到数百毫秒（实测 hold max 440ms），全部等待者
				// 排队。推送载荷（状态/计数快照）在锁内已捕获，移出锁不改变推送内容；订阅侧按
				// 版本序消化并发推送的先后
				m.deps.Pusher.PushParentStateChange(parent.taskId, parent.taskName, newParentState)
				m.deps.Pusher.PushParentProgress(parent.taskId, int64(total), int64(finishedCount))
			}
			m.mu.RUnlock()
		}
	})

	// 设置进度回调（写入待合并 map，由 flushLoop 批量推送；同时更新 atomic 字段供快照使用）
	mt.SetOnProgress(func(taskId int64, total int64, finished int64) {
		// 同步更新 atomic 进度字段（快照模式使用）；进度变化计入版本以支撑订阅交接
		if mt.progressTotal.Load() != total || mt.progressFinished.Load() != finished {
			mt.progressTotal.Store(total)
			mt.progressFinished.Store(finished)
			mt.stateVersion.Add(1)
		}

		m.pendingMu.Lock()
		m.pendingProgressUpdates[taskId] = &taskScheduleDTO{ID: taskId, Total: total, Finished: finished}
		m.pendingMu.Unlock()
		select {
		case m.flushCh <- struct{}{}:
		default:
		}
	})

	return mt
}

// pendingStatusEntry 批量通道中的状态写入行：分配时的单调持久化写入版本随行携带，
// 登记阶段（状态变更登记与等待登记）与数据库提交阶段（块成功证明）用同一版本证明
type pendingStatusEntry struct {
	update task.StatusUpdate
	gen    uint64
	// executionID 终态行所属执行轮编号：终态写失败回灌重试时仍按编号核对提交记录，
	// 不经普通批量写绕过（旧轮迟到写回与未确认提交被拒绝，记录保留禁止开新轮）
	executionID string
	// owner 产生该状态写的执行对象（旧轮迟到写阻断：对象已被同 taskId 的新执行轮取代时
	// 丢弃该条目；nil=父任务聚合/测试直写等非叶执行对象写）
	owner *ManagedTask
}

// persistOutcome 单个持久化等待的发射结果：零值=目标版本已实际提交（成功块证明）；
// superseded=该版本尚未提交即被较新状态覆盖（后续命令接受、新状态写入或终态即时写）；
// missing=所在块语句已成功提交但目标行不存在（行已被删除，不可确认也不回灌）
type persistOutcome struct {
	superseded bool
	missing    bool
}

// persistWaiter 单个持久化等待登记：等待某任务当前未提交稳定态写入的提交结果。
// 发射非阻塞（结果缓冲 1），done 保证恰好一次发射；等待方在自己协程内 select 通道，
// 不在任何管理器锁、父任务锁或状态写入锁下等待
type persistWaiter struct {
	ch   chan persistOutcome
	done atomic.Bool
}

func newPersistWaiter() *persistWaiter {
	return &persistWaiter{ch: make(chan persistOutcome, 1)}
}

func (w *persistWaiter) emit(o persistOutcome) {
	if w.done.CompareAndSwap(false, true) {
		w.ch <- o
	}
}

// registerPersistWait 登记持久化等待（pendingMu 内）：目标在批量通道有未提交稳定态行
// 则挂到该行版本等待提交（同轮次同状态在途版本直接复用，不创建虚假写入）；最近已提交
// 版本在位或对象构造时 DB 行即为稳定态（上会话持久化证据）则无需等待（dbSettled=true
// 时 even 无内存写入历史也可确认）。返回 (nil, true)=已提交可直接确认，(nil, false)=
// 无任何版本证据不可确认，（waiter, true)=等待提交
func (m *Manager) registerPersistWait(taskId int64, dbSettled bool) (*persistWaiter, bool) {
	m.pendingMu.Lock()
	defer m.pendingMu.Unlock()
	if entry, ok := m.pendingStatusUpdates[taskId]; ok {
		waiter := newPersistWaiter()
		m.persistWaits[taskId] = append(m.persistWaits[taskId], waiter)
		logger.Log.Debugf("[TaskManager] 任务 %d 登记持久化等待(版本 %d)", taskId, entry.gen)
		return waiter, true
	}
	if _, ok := m.committedGen[taskId]; ok || dbSettled {
		return nil, true
	}
	return nil, false
}

// emitPersistWaitersLocked 发射并释放某任务全部在途持久化等待（须持 pendingMu 调用）。
// 覆盖、恢复进入瞬态与终态即时写使旧版本等待者被取代；块成功提交/缺行由 doFlush 按实际
// 提交证据发射
func (m *Manager) emitPersistWaitersLocked(taskId int64, o persistOutcome) {
	waiters := m.persistWaits[taskId]
	if len(waiters) == 0 {
		return
	}
	delete(m.persistWaits, taskId)
	for _, w := range waiters {
		w.emit(o)
	}
}

// cancelPendingPause 恢复/启动命令接受即撤销该任务的在途暂停持久化等待：从批量通道
// 移除本任务未提交的非终态行（防过时 Paused 快照落库覆盖运行态）并通知其等待者已被取代。
// 终态回灌行不在此删除——终态写入的提交与回灌由终态路径自行管理
func (m *Manager) cancelPendingPause(taskId int64) {
	m.pendingMu.Lock()
	entry, ok := m.pendingStatusUpdates[taskId]
	if ok && !isImmediateTerminal(TaskState(entry.update.Status)) {
		delete(m.pendingStatusUpdates, taskId)
		m.emitPersistWaitersLocked(taskId, persistOutcome{superseded: true})
	}
	m.pendingMu.Unlock()
}

// pauseAckEntry 单个暂停目标的持久化确认证据（actor 暂停处理登记，接口收口读取）：
// waiter 非 nil 等待提交；waiter 为 nil 时 ok=true 已提交复用直接确认、ok=false 无版本
// 证据不可确认
type pauseAckEntry struct {
	waiter *persistWaiter
	ok     bool
}

// 持久化确认等待预算：暂停应答的落库等待上界（命令应答上界同量级——批刷合并窗加最坏
// 批量写墙钟，超时目标按等待超时如实报告，不丢更新，批量通道继续重试直至落库）
const persistWaitBudget = 35 * time.Second

// waitForPersistCommit 等待目标集合的持久化写入提交确认：按登记好的等待者逐一等待发射
// 结果（共享同一等待预算并响应调用取消），返回未确认目标及原因。等待只 select 各等待者
// 通道，不进入任何管理器锁、父任务锁或状态写入锁——为等待数据库而阻塞的收口协程不阻碍
// 其他控制命令与状态写入推进
func (m *Manager) waitForPersistCommit(ctx context.Context, targets map[int64]*pauseAckEntry) map[int64]error {
	failures := make(map[int64]error, len(targets))
	deadline := time.NewTimer(persistWaitBudget)
	defer deadline.Stop()
	for taskId, entry := range targets {
		if entry == nil {
			// actor 未登记确认证据（应答异常等防御面）：按不可确认如实报告
			failures[taskId] = ErrPausePersistUnconfirmed
			continue
		}
		if entry.waiter == nil {
			if !entry.ok {
				failures[taskId] = ErrPausePersistUnconfirmed
			}
			continue
		}
		select {
		case o := <-entry.waiter.ch:
			switch {
			case o.missing:
				failures[taskId] = ErrPausePersistMissing
			case o.superseded:
				failures[taskId] = ErrPausePersistSuperseded
			}
		case <-ctx.Done():
			failures[taskId] = fmt.Errorf("%w: %v", ErrPausePersistTimeout, ctx.Err())
		case <-deadline.C:
			failures[taskId] = ErrPausePersistTimeout
		}
	}
	if len(failures) == 0 {
		return nil
	}
	return failures
}

// flushLoop 后台批量刷盘协程，空闲时阻塞在 channel 上零开销
func (m *Manager) flushLoop() {
	for {
		select {
		case <-m.closeCh:
			m.doFlush()
			close(m.flushDone)
			return
		case <-m.flushCh:
		}

		// 批量窗口：200ms 内的变更合并为一次写入
		time.Sleep(200 * time.Millisecond)
		m.doFlush()
	}
}

// flushOutcome 单轮批刷结果（关闭最终刷写的重试判定用）：writeErr 为整轮写库的聚合错误
// （nil=全部块提交），retried 为回灌待重试行数，missing 为语句已提交但行不存在（已删除）
// 的不可确认行
type flushOutcome struct {
	writeErr error
	retried  int
	missing  []int64
}

// doFlush 将积攒的任务状态变更批量写入数据库，以及积攒进度变化推送到前端
func (m *Manager) doFlush() flushOutcome {
	unlock := m.pendingLockAcquire("do_flush")
	if len(m.pendingStatusUpdates) == 0 && len(m.pendingProgressUpdates) == 0 {
		unlock()
		return flushOutcome{}
	}
	pendingStatus := m.pendingStatusUpdates
	m.pendingStatusUpdates = make(map[int64]pendingStatusEntry)
	// 旧轮迟到写阻断：批量通道条目的 owner 若已被同 taskId 的新执行对象取代，丢弃该旧轮
	// 状态写回（不覆盖新一轮状态），其持久化等待以被取代收尾。
	for id, entry := range pendingStatus {
		if entry.owner == nil {
			continue
		}
		if cur, ok := m.taskOwners.Load(id); ok && cur == entry.owner {
			continue
		}
		delete(pendingStatus, id)
		m.emitPersistWaitersLocked(id, persistOutcome{superseded: true})
		logger.Log.Infof("[TaskManager] 批量状态写丢弃旧执行对象的迟到条目: task=%d status=%d", id, entry.update.Status)
	}
	var writeErr error
	var retriedRows int
	var missingIds []int64
	// 状态写库在 pendingMu 内完成,与 addToPending 终态即时写互斥:
	// 终态即时写已把该任务从批量通道移除并即时落盘,此处取出的快照不含终态,回写不会覆盖终态
	if len(pendingStatus) > 0 {
		statusOnly := make(map[int64]task.StatusUpdate, len(pendingStatus))
		pausedCount := 0
		for id, entry := range pendingStatus {
			statusOnly[id] = entry.update
			if entry.update.Status == task.TaskStatusPaused {
				pausedCount++
			}
		}
		// 批量日志聚合为单行：逐行 Infof 在状态写入锁内写盘（21k 行批刷时锁持有被日志 IO
		// 显著放大），逐 ID 面由 task_flush 测点的 paused_ids 载荷承载
		logger.Log.Infof("[TaskManager] doFlush: 批量状态写入 %d 行（Paused %d 行）", len(statusOnly), pausedCount)
		writeStart := time.Now()
		// 失败行清单：仓储按绑定参数预算切块、块为单语句整块提交，部分失败错误携带
		// 未落库行；其他仓储实现整批失败无清单时按全批兜底——重试按行 id 幂等覆盖，
		// 已落库行重写同值无害
		var retryEntries map[int64]pendingStatusEntry
		var missingSet map[int64]struct{}
		// 带执行编号的终态行单独走 CommitTaskTerminal（核对编号 + 写终态 + 销记同事务）。
		// 即时写失败回灌到批量通道的终态行也走这条路径，不因批量重试绕过提交记录。
		terminalFailures := make(map[int64]pendingStatusEntry)
		if m.deps != nil && m.deps.DownloadCommits != nil {
			var terminalWrites map[int64]pendingStatusEntry
			for id, entry := range pendingStatus {
				if entry.executionID != "" && isImmediateTerminal(TaskState(entry.update.Status)) {
					if terminalWrites == nil {
						terminalWrites = make(map[int64]pendingStatusEntry)
					}
					terminalWrites[id] = entry
				}
			}
			for id, entry := range terminalWrites {
				delete(statusOnly, id)
				err := m.deps.DownloadCommits.CommitTaskTerminal(context.Background(), downloadCommit.TerminalParams{
					TaskID: id, ExecutionID: entry.executionID,
					Status: int(entry.update.Status), ErrorMessage: entry.update.ErrorMessage.String,
				})
				switch {
				case err == nil:
					m.committedGen[id] = entry.gen
					m.emitPersistWaitersLocked(id, persistOutcome{})
				case errors.Is(err, downloadCommit.ErrTaskRowMissing):
					if missingSet == nil {
						missingSet = make(map[int64]struct{})
					}
					missingSet[id] = struct{}{}
				default:
					terminalFailures[id] = entry
					logger.Log.Errorf("[TaskManager] 终态重试写入任务 %d 失败（提交记录保留，稍后按编号重试）: %v", id, err)
				}
			}
		}
		writeErr = m.repo.BatchSetStatus(context.Background(), statusOnly)
		if writeErr != nil {
			var partial *task.PartialStatusWriteError
			if errors.As(writeErr, &partial) {
				// 仅缺行无失败块时 Failed 为空、其余行已提交——不整批兜底回灌（缺行不进
				// 重试清单，回灌重试永不命中会永久滞留通道）
				if len(partial.Failed) > 0 {
					retryEntries = make(map[int64]pendingStatusEntry, len(partial.Failed))
					for id, u := range partial.Failed {
						entry := pendingStatus[id]
						entry.update = u
						retryEntries[id] = entry
					}
				}
				if len(partial.Missing) > 0 {
					missingSet = make(map[int64]struct{}, len(partial.Missing))
					for _, id := range partial.Missing {
						missingSet[id] = struct{}{}
					}
				}
			} else {
				retryEntries = pendingStatus
			}
		}
		if len(terminalFailures) > 0 {
			if retryEntries == nil {
				retryEntries = make(map[int64]pendingStatusEntry, len(terminalFailures))
			}
			for id, entry := range terminalFailures {
				retryEntries[id] = entry
			}
			if writeErr == nil {
				writeErr = fmt.Errorf("终态写入失败待重试 %d 行", len(terminalFailures))
			}
		}
		// 测点：暂停链三时点之三（状态落库）——本批写入的尺寸、写库占用与 Paused 行清单，
		// paused_ids 与 pause_mem/state_change 按 task_id 关联出「摘队→落库」滞后
		if probe.On() {
			pausedIds := make([]int64, 0, 8)
			for id, entry := range pendingStatus {
				if entry.update.Status == task.TaskStatusPaused {
					pausedIds = append(pausedIds, id)
				}
			}
			flushFields := map[string]any{
				"status_count":   len(pendingStatus),
				"progress_count": len(m.pendingProgressUpdates),
				"write_ms":       probe.Ms(time.Since(writeStart)),
				"paused_count":   len(pausedIds),
				"err":            writeErr != nil,
			}
			if len(pausedIds) > 0 {
				flushFields["paused_ids"] = probe.CutIds(pausedIds, 50)
			}
			if writeErr != nil {
				flushFields["err_msg"] = writeErr.Error()
				flushFields["failed_rows"] = len(retryEntries)
			}
			probe.Emit("task_flush", flushFields)
		}
		// 块成功证明与结果发射（持 pendingMu：登记方与提交方在同一锁下串行，等待者要么
		// 挂上未提交行的版本、要么看到已提交版本）：仅实际受影响并提交的行确认其版本；
		// 缺行（语句已提交但行不存在）发射不可确认且不回灌；失败行保留原版本回灌重试
		for id, entry := range pendingStatus {
			if _, isRetry := retryEntries[id]; isRetry {
				continue
			}
			if _, isMissing := missingSet[id]; isMissing {
				logger.Log.Errorf("[TaskManager] 批量状态写入: 任务 %d 行不存在（已删除），版本 %d 不可确认", id, entry.gen)
				missingIds = append(missingIds, id)
				m.emitPersistWaitersLocked(id, persistOutcome{missing: true})
				continue
			}
			m.committedGen[id] = entry.gen
			m.emitPersistWaitersLocked(id, persistOutcome{})
		}
		if writeErr != nil {
			// 失败行回灌批量通道（原版本随行保留），交由下一轮 flush 合并窗重试直至落库
			// （不静默丢行）。全程持 pendingMu：写库期间 addToPending 全部阻塞，回灌不与
			// 并发写入交错；回灌后到达的新状态按同一 map 键覆盖以最新为准并通知旧版本
			// 等待者被取代，终态即时写在解锁后先从通道删除该行再落盘，同样盖过回灌的过期行
			for id, entry := range retryEntries {
				m.pendingStatusUpdates[id] = entry
			}
			retriedRows = len(retryEntries)
			logger.Log.Errorf("[TaskManager] 批量写入任务状态未完全落库: %d/%d 行已回灌待重试: %v", len(retryEntries), len(pendingStatus), writeErr)
			// 重新点燃 flush 通道：失败行经 200ms 合并窗后的下一轮 flush 重试
			select {
			case m.flushCh <- struct{}{}:
			default:
			}
		}
	}
	pendingProgress := m.pendingProgressUpdates
	m.pendingProgressUpdates = make(map[int64]*taskScheduleDTO)
	unlock()

	// 批量推送下载进度到前端
	if len(pendingProgress) > 0 {
		batch := make([]*taskScheduleDTO, 0, len(pendingProgress))
		for _, dto := range pendingProgress {
			batch = append(batch, dto)
		}
		m.deps.Pusher.PushProgressBatch(batch)
	}
	return flushOutcome{writeErr: writeErr, retried: retriedRows, missing: missingIds}
}

// addToPending 添加状态变更:终态即时落盘,非终态进批量通道由 flushLoop 合并刷库。
// 每次状态写入分配单调持久化版本，通道覆盖与提交发射按版本证明。
// executionID 可传（叶任务的执行编号）：终态写入走下载提交记录的编号核对与同事务销记；
// 不传（父任务聚合/测试直写）按既有批量状态写入。
func (m *Manager) addToPending(taskId int64, status task.TaskStatusEnum, errMsg string, executionID ...string) {
	execID := ""
	if len(executionID) > 0 {
		execID = executionID[0]
	}
	m.addToPendingOwned(taskId, status, errMsg, execID, nil)
}

// addToPendingOwned 同 addToPending，owner 为产生状态写的执行对象。旧轮迟到写阻断：owner
// 已被同 taskId 的新执行轮对象取代时不写回（旧对象延迟状态回调/重试不覆盖新一轮状态）。
// owner 为 nil 表示父任务聚合/测试直写等非叶执行对象写，沿用原语义。
func (m *Manager) addToPendingOwned(taskId int64, status task.TaskStatusEnum, errMsg, execID string, owner *ManagedTask) {
	if owner != nil {
		if cur, ok := m.taskOwners.Load(taskId); !ok || cur != owner {
			logger.Log.Infof("[TaskManager] 任务 %d 旧执行对象状态写回已阻断（对象已被新的执行轮取代）", taskId)
			return
		}
	}
	if isImmediateTerminal(TaskState(status)) {
		// 终态即时落盘:同步写库,不进批量通道,进程崩溃也不丢失终态
		unlock := m.pendingLockAcquire("add_terminal")
		// 该任务可能在终态前已把 Paused 等非终态写进批量通道;终态即时写后,
		// 残留的非终态快照会被随后的 doFlush 回写覆盖终态,故先从批量通道移除——
		// 被移除行的在途持久化等待者同时被取代（终态覆盖旧暂停）
		if _, ok := m.pendingStatusUpdates[taskId]; ok {
			delete(m.pendingStatusUpdates, taskId)
			m.emitPersistWaitersLocked(taskId, persistOutcome{superseded: true})
		}
		// 测点：终态即时写的落库时点与写占用（排序收尾与整轮墙钟对齐的终态锚）
		terminalSpan := probe.Start("task_terminal", map[string]any{"task_id": taskId, "status": int(status)})
		gen := m.persistGenSeq.Add(1)
		var writeErr error
		if m.deps != nil && m.deps.DownloadCommits != nil && execID != "" {
			// 阶段4 验收 A11 注入探针（仅 LIBSQ_TEST_FAULT=stale_terminal_probe_once 生效，
			// 一次性）：以伪旧轮执行编号先行条件写——按编号核对的条件更新 0 命中被拒绝，
			// 不产生任何行变更；探针结果仅记日志，随后真实终态写照常执行。
			if stale := staleTerminalProbeOnce(); stale != "" {
				perr := m.deps.DownloadCommits.CommitTaskTerminal(context.Background(),
					downloadCommit.TerminalParams{TaskID: taskId, ExecutionID: stale, Status: int(status), ErrorMessage: errMsg})
				logger.Log.Warnw("[TaskManager] 迟到状态写探针结果（旧轮执行编号条件写）",
					"taskId", taskId, "staleExecID", stale, "rejected", perr != nil, "err", perr)
			}
			// 叶终态与提交记录同事务：核对执行编号（旧轮迟到写回被拒绝）、写终态并删除已提交记录
			writeErr = m.deps.DownloadCommits.CommitTaskTerminal(context.Background(),
				downloadCommit.TerminalParams{TaskID: taskId, ExecutionID: execID, Status: int(status), ErrorMessage: errMsg})
		} else {
			writeErr = m.repo.BatchSetStatus(context.Background(), map[int64]task.StatusUpdate{
				taskId: {Status: status, ErrorMessage: sql.NullString{String: errMsg, Valid: errMsg != ""}},
			})
		}
		if writeErr != nil {
			terminalSpan.End(map[string]any{"err": true, "err_msg": writeErr.Error()})
			logger.Log.Errorf("[TaskManager] 即时写入任务 %d 终态 %d 失败: %v", taskId, status, writeErr)
			// 终态写失败不滞留状态写入锁：终态行携带新版本回灌批量通道，由后续 flush
			// 重试直至落库（不静默丢行）；在途等待者随行保留等待提交
			m.pendingStatusUpdates[taskId] = pendingStatusEntry{
				update:      task.StatusUpdate{Status: status, ErrorMessage: sql.NullString{String: errMsg, Valid: errMsg != ""}},
				gen:         gen,
				executionID: execID,
				owner:       owner,
			}
			select {
			case m.flushCh <- struct{}{}:
			default:
			}
			unlock()
			return
		}
		terminalSpan.End(nil)
		m.committedGen[taskId] = gen
		unlock()
		return
	}

	// 非终态(Paused):进批量通道,由 flushLoop 合并刷库。较新状态覆盖未提交旧行时,
	// 旧版本的在途等待者已被取代（后续命令接受或新稳定态写入）
	unlock := m.pendingLockAcquire("add_batch")
	if _, ok := m.pendingStatusUpdates[taskId]; ok {
		m.emitPersistWaitersLocked(taskId, persistOutcome{superseded: true})
	}
	gen := m.persistGenSeq.Add(1)
	m.pendingStatusUpdates[taskId] = pendingStatusEntry{
		update: task.StatusUpdate{
			Status:       status,
			ErrorMessage: sql.NullString{String: errMsg, Valid: errMsg != ""},
		},
		gen:   gen,
		owner: owner,
	}
	unlock()

	select {
	case m.flushCh <- struct{}{}:
	default:
	}
}

// isImmediateTerminal 是否为应即时落盘的终态(Finished/Failed/PartlyFinished);Paused 保留批量通道以支持续传。
// 执行模式(StoreRoles/IncludeWorkInfo)在终态不清空——保留供重试按原模式再来一次;
// 后续全量开始/重下经板块选择写行能力覆盖，不泄漏
func isImmediateTerminal(s TaskState) bool {
	return s == TaskStateFinished || s == TaskStateFailed || s == TaskStatePartlyFinished
}
