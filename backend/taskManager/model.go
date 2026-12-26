package taskManager

// 任务运行控制面：per-task actor 模型（命令通道 + 串行状态机）、信号量槽位、信号控制
// （可排空阶段上报/软暂停广播/中断通知）、策略主体执行与终态/进度上报桥接、父任务聚合。
// 任务主体的执行逻辑（板块组合/下载/续传等）在执行面策略（ExecutionStrategy）。

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	pluginsdkliveness "github.com/lvfeng-z/library-squirrel-sdk/liveness"

	"github.com/library-squirrel/backend/base/logger"
	"github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/base/probe"
	"github.com/library-squirrel/backend/downloadCommit"
	"github.com/library-squirrel/backend/resource"
	"github.com/library-squirrel/backend/task"
)

// TaskState 任务状态
type TaskState int32

const (
	TaskStateCreated         TaskState = iota // 0: 已创建（未启动）
	TaskStateWaiting                          // 1: 等待中（排队中）
	TaskStateProcessing                       // 2: 处理中
	TaskStatePausing                          // 3: 暂停中
	TaskStatePaused                           // 4: 已暂停
	TaskStateStopping                         // 5: 停止中
	TaskStateFinished                         // 6: 已完成
	TaskStateFailed                           // 7: 失败
	TaskStatePartlyFinished                   // 8: 部分完成（父任务专用）
	TaskStateWaitingForInput                  // 9: 等待用户确认（瞬态，不持久化）
)

// runResult runStrategy 的返回值类型
type runResult int

const (
	runResultDone    runResult = iota // 终态完成（Finish/Fail 上报后的返回）
	runResultPaused                   // RunCtx 取消中断（用户暂停/停止），交控制面接管
	runResultSkipped                  // 跳过收口（Skip 上报：回执行前状态、不产生终态，处置已在 Skip 内完成）
)

// taskStateName 任务状态名称映射
func taskStateName(s TaskState) string {
	switch s {
	case TaskStateCreated:
		return "Created"
	case TaskStateWaiting:
		return "Waiting"
	case TaskStateProcessing:
		return "Processing"
	case TaskStatePausing:
		return "Pausing"
	case TaskStatePaused:
		return "Paused"
	case TaskStateStopping:
		return "Stopping"
	case TaskStateFinished:
		return "Finished"
	case TaskStateFailed:
		return "Failed"
	case TaskStatePartlyFinished:
		return "PartlyFinished"
	case TaskStateWaitingForInput:
		return "WaitingForInput"
	default:
		return "Unknown"
	}
}

// isStableState 判断任务状态是否为稳定状态（需要持久化到数据库）
func isStableState(state TaskState) bool {
	switch state {
	case TaskStatePaused, TaskStateFinished, TaskStateFailed, TaskStatePartlyFinished:
		return true
	default:
		return false
	}
}

// WorkLockChecker 作品锁查询（由 shareLock.ShareLockRegistry 实现）。替换确认投递前置守卫：
// 确认替换的执行会软删涉及作品的活行 store 文件，作品正被分享拉取持有时在途拉取会读到
// 源文件消失，须在投递前同步拒绝（哨兵错误直达前端触发强制解锁回路）
type WorkLockChecker interface {
	IsLocked(ctx context.Context, workID int64) bool
}

// TaskDeps ManagedTask 的共享依赖集合
// 将 NewManager 和 NewManagedTask 的大量参数收敛为一个结构体，新增依赖只需改此处
type TaskDeps struct {
	Pusher          TaskEventPusher          // 状态/进度/事件推送
	WorkLockChecker WorkLockChecker          // 替换确认投递前置作品锁守卫（Manager 确认答复面使用）
	ReplaceStoreOps resource.ReplaceStoreOps // 替换链复活能力（终态回滚单点触发登记的受害者清单）
	// CommitLocks 提交窗互斥协调（阶段4 决策6：下载/恢复下载提交窗等待与并发额度协调；
	// 装配层经 NewCommitLockCoordinator 注入与 backup/persistentStore 软删链同一互斥单例。
	// nil=未装配，执行面提交窗等待返回装配缺陷错误）
	CommitLocks CommitLockManager
	// InterruptContract 中断通知跳过的插件契约查询（extension.Loader 实现，装配注入）：
	// actor 处理暂停/停止时对「从未实际执行」的任务按（插件, 条目）核实 interruptOnlyAfter
	// Execution 声明，允许才跳过中断通知；nil=契约源未装配，一律照发通知
	InterruptContract InterruptContractSource
	// PluginIdentity 插件任务身份窄投影（work_task 领域行仓储实现，装配注入）：树装载时
	// 一次分块批量读插件身份供通知跳过判定按条目寻址；nil=身份源未装配，一律保守照发通知
	PluginIdentity PluginIdentitySource
	// DownloadCommits 下载提交记录的保护判定与叶终态同事务销记（downloadCommit.Service
	// 实现，app.go 装配）：nil=未装配按既有行为（测试/独立使用）
	DownloadCommits DownloadCommitCommits
}

// execHistory 本次执行经历三态（通知跳过判定依据，语义见 ManagedTask.execHistory）
type execHistory int

const (
	// execHistoryUnknown 未知：默认值与保守回退——冷加载（Paused 行/恢复装载/无法证明
	// 新执行轮次的遗留 Created 行）一律未知，通知照发
	execHistoryUnknown execHistory = iota
	// execHistoryNever 明确新执行轮次（显式开始/终态重试装载）且尚未实际执行：
	// 插件契约允许（interruptOnlyAfterExecution）时暂停/停止可跳过中断通知
	execHistoryNever
	// execHistoryExecuted 已实际进入执行面主体（runStrategy 经取消检查后置位）：
	// 通知一律保留
	execHistoryExecuted
)

// ManagedTask 任务运行控制结构体
type ManagedTask struct {
	taskId   int64
	parentId int64 // 父任务ID，0表示无父任务
	state    atomic.Int32
	ctx      context.Context
	cancel   context.CancelFunc

	// 任务完成信号
	done     chan struct{}
	doneOnce sync.Once

	// actor 通信与生命周期:一条常驻 goroutine 串行处理命令,任务级可变状态只在其内修改
	cmdCh          chan taskCmd  // 命令通道(外部→actor,postCmd 非阻塞投递)
	actorDone      chan struct{} // actor goroutine 退出信号(终态关闭)
	ackWaitTimeout time.Duration // 命令应答等待上界(Pause/Stop 等带应答命令的等待上界,测试可注入缩短)
	actorStarted   atomic.Bool   // 是否已首次 dispatch:dispatch 的 CAS(false→true) 守卫,保证一任务只投一次 cmdStart,重复调用幂等返回 false(取代 dispatchState 三态)
	// 是否已接受过启动命令:冷加载对象（终态行重试/重开）的启动命令属既有入口的新轮派发,
	// 首条命令放行并置位;此后对象进入终态时残留的旧启动命令拒绝
	runAccepted atomic.Bool
	// 本次排队标识：每次进入等待队列分配新值(0=不在等待队列)。调度器内部唤醒命令携带此
	// 标识，actor 核对一致才参与本轮抢槽；控制命令拒投恢复等待资格时按同一标识续用本轮排队
	queueToken atomic.Uint64
	// 明确恢复信号（跨队列保留）：显式恢复命令被 actor 接受时置位、冷加载 Paused 行构造时
	// 置位（该行是上一会话落定的执行前稳态）。信号随等待队列中转不丢失——恢复经队列重新
	// 排队后进入执行时由执行入口（newStrategyHandle）消费（读取即清除），续传分叉不再依赖
	// 进入执行前的瞬时状态（此前经队列中转的恢复一律误判为全新执行）
	resumeIntent atomic.Bool
	manager      *Manager        // back-reference:actor 入队/清理需访问 Manager
	semaphore    chan struct{}   // Manager 信号量(取/释槽位)
	slotHeld     bool            // 当前是否持信号量槽位(仅 actor goroutine 访问)
	runCtx       context.Context // 当前 start/resume 命令的子 ctx(中断在途长任务)
	runCancel    context.CancelFunc

	// 可排空阶段标志（执行面经 MarkDrainPhase 上报，进入/离开下载循环时翻转）：命令监听据此
	// 分流暂停处置——可排空阶段走软暂停（排空在途数据块再停），其余阶段立即取消执行
	drainPhase atomic.Bool
	// 软暂停广播通道（进入软暂停时 close 单次广播；随每条运行命令重建）：执行面以 select 消费，
	// 收到后完成当前在途读取并落盘再收尾退出，使磁盘落点对齐真实中断点（供 Range 续传）
	softPauseCh chan struct{}
	// drain 超时兜底定时器:在途数据迟迟不落盘(插件卡死/网络黑洞)时强制 runCancel,退化为有损立即暂停
	drainTimer *time.Timer
	// 长任务执行期间 watcher 累积的命令(主循环稍后处理)
	pendingCmds []taskCmd
	// 本轮命令监听(nil=真实监听 cmdWatcher)。测试注入受控监听,以通道固定「软暂停广播 →
	// 执行主体返回并发出停止通知 → 写入命令」的交接时序;生产恒为 nil
	watcherFn func(stop <-chan struct{})

	// 执行面策略（按 task_type 查表注入，恒非 nil；主体执行/终态上报经此）
	strategy ExecutionStrategy
	// 策略任务确认通道：WaitReplaceConfirm 挂起等待期间经此接收 Manager.ConfirmReplace
	// 投递的整体答复（缓冲 1，防答复竞态下投递方阻塞）
	confirmCh chan replaceConfirmResult
	// 策略任务终态回滚登记（软删成功后执行器经 SetTerminalRollback 登记；setFailed 单点
	// 触发后清空，Finish 清空；仅 actor goroutine 访问）
	terminalRollback *TerminalRollback
	// terminalRollbackErr 最近一次失败收口同步触发的替换复原结果（nil=成功/无需复原）。
	// 下载执行面据此判断补偿是否完成、能否销记 pending 提交记录。
	terminalRollbackErr error
	// 覆盖确认决策记忆（WaitReplaceConfirm 答复到达时记录；跨暂停/恢复保留，终态
	// Finish/setFailed 清空——重跑重新弹窗）。原子指针承载：写（答复记录/终态清空）
	// 在 actor goroutine，读可来自任意 goroutine（消费方经 ConfirmMemo 取快照副本）
	confirmMemo atomic.Pointer[ReplaceConfirmMemo]
	// 等待确认涉及的冲突作品集合（策略任务 WaitReplaceConfirm 进入等待时记录；替换答复投递前的
	// 作品锁预检用，答复投递后清空）
	confirmConflictWorkIds []int64
	// 本轮等待确认请求标识与冲突明细（当前待确认列表可从主程序按分页重新读取）
	confirmRequestID string
	confirmConflicts []ConflictInfo
	// 确认登记代次（每次进入确认等待递增；原子承载）：登记身份的可比代号——控制侧摘除
	// 确认登记时记录代次，拒投恢复核对同一代次才恢复（禁止恢复已换轮〔新一轮确认〕的登记）
	confirmGen atomic.Uint64

	// 用户在覆盖确认选择跳过：本会话视为终态参与父聚合（AllChildrenTerminal），不持久化、崩溃重启当作未跳过；仅对本次 Start/Retry 执行有效，Resume 不读
	skipped bool

	// 本次执行经历三态（暂停/停止中断通知的跳过判定）：execHistoryUnknown 未知（默认/冷加载/
	// 无法证明新执行轮次）保守通知；execHistoryNever 明确新执行轮次且尚未实际执行，契约允许
	// 可跳过；execHistoryExecuted 已实际进入执行面主体，通知保留。原子承载——主写方为 actor
	// （runStrategy 置已执行、此后不变），装载路径在派发前按明确新执行轮次置「从未执行」；
	// 并发装载下该置位可能晚于另一调用方对同一对象的派发，以 CAS 只在未知态生效，不回退已执行。
	// 暂停/恢复/再次排队/确认等待均保留；新对象按明确的新执行轮次独立初始化
	execHistory atomic.Int32
	// 插件任务身份（装载时自作品任务领域行窄投影取，随任务行落定不变；nil=身份不确定）。
	// 原子指针承载：装载协程派发前写入一次（并发装载下 CAS 只取先到者，两方写值同源相同），
	// actor 处理暂停/停止时读取——避免与并发派发后的读取交错
	pluginIdentity atomic.Pointer[PluginTaskIdentity]

	// 当前错误信息（仅 TaskStateFailed 时有效，通过 onStateChange 回调传递到 Manager）
	errorMessage string

	// 共享依赖
	deps *TaskDeps

	// 任务核心行（加载时 DB 快照：跳过收口回执行前状态的回退基准与展示用；
	// 运行态经 setState 的内存 atomic 承载，不经此字段）
	task *entity.Task

	// atomic 进度快照字段，供 BuildSnapshot 并发安全读取
	progressTotal    atomic.Int64 // 资源总大小
	progressFinished atomic.Int64 // 已下载字节数
	// stateVersion 任务状态/进度每次被确认后的单调版本（同一执行轮次内递增），
	// 订阅交接与迟到更新判定使用。与 runRound 一起构成前端判断新旧记录的依据
	stateVersion atomic.Uint64
	// runRound 本次执行轮次标识（新任务对象/重新执行分配新值），暂停恢复不改变
	runRound uint64
	// executionID 本轮执行编号（下载提交记录按它隔离旧轮迟到写回）：每个任务对象生成一次，
	// 暂停恢复沿用；新对象/重试为新编号。未登记下载提交记录的任务终态写入不依赖它
	executionID string
	// parentRef 所属父任务（AddChild 建立），used by setState 增量维护父任务状态计数
	parentRef atomic.Pointer[ParentTask]

	// 冷加载持久化证据：构造时 DB 行即为稳定态（上会话落库的执行前稳态）时置位，作为
	// 无内存写入历史的暂停请求的已提交复用证据；接受启动/恢复命令（进入瞬态）后清除
	persistSettled atomic.Bool
	// 当前暂停命令的持久化确认证据（actor 暂停处理登记、接口收口读取；actor 串行处理
	// 保证同一时刻至多一个在途登记）。原子指针承载避免与收口读取交错
	pauseAckEvidence atomic.Pointer[pauseAckEntry]
	// 执行轮在途标志：进入执行主体前置位、本轮收尾（槽位释放与清理完成）后复位——
	// 优雅关闭的驻留态收敛判定据此等待真实执行退出（不靠固定 sleep 代替完成证明）
	executing atomic.Bool
	// commitGate 提交权判定状态（每条运行命令复位）：0=open 可停止；1=停止先取得执行权；
	// 2=执行面在提交窗内首次正式变更前取得提交权。停止与提交权以同一个原子 CAS 竞争，
	// 取得提交权后到达的停止请求不再中断提交（经停止应答通道回报）。
	commitGate atomic.Int32

	// 回调函数
	onStateChange func(taskId int64, oldState, newState TaskState, errMsg string)
	onProgress    func(taskId int64, total int64, finished int64)

	// 最近一次进入等待队列的墙钟时刻（unix 纳秒，0=不在队列；测点记录用，行为无关，
	// 供 queue_dequeue 事件换算排队等待时长）
	probeEnqueuedAt atomic.Int64
}

// NewManagedTask 创建托管任务并启动 actor goroutine(一生一灭,任务级可变状态只在其内修改)。
// 运行态按任务行 status 初始化（直接 Store，不经 setState——构造期不触发状态回调、不关 done
// 通道）：构造方均为冷加载（任务不在内存时自 DB 行构建），DB 行是上一会话落定的执行前稳态
// （仅稳定态落库、无刷盘滞后）——Paused 行带着该状态进入执行即命中恢复信号分叉（跨重启续传），
// Created 行首启、终态行重试均全新执行。
func NewManagedTask(taskId, parentId int64, task *entity.Task, deps *TaskDeps, manager *Manager, semaphore chan struct{}) *ManagedTask {
	ctx, cancel := context.WithCancel(context.Background())
	m := &ManagedTask{
		taskId:         taskId,
		parentId:       parentId,
		state:          atomic.Int32{},
		ctx:            ctx,
		cancel:         cancel,
		done:           make(chan struct{}),
		cmdCh:          make(chan taskCmd, 8),
		actorDone:      make(chan struct{}),
		ackWaitTimeout: ackWaitTimeoutDefault,
		confirmCh:      make(chan replaceConfirmResult, 1),
		softPauseCh:    make(chan struct{}),
		manager:        manager,
		semaphore:      semaphore,
		deps:           deps,
		task:           task,
		executionID:    downloadCommit.NewExecutionID(),
	}
	// 运行态自任务行 status 起步（语义见构造注释）；actorStarted 保持零值 false:它是 dispatch 的
	// CAS(false→true) 首派守卫,首次 dispatch 据此投 cmdStart。
	// 创建期赋 true 会使守卫永远失败、cmdStart 不投递,新任务卡在 Created 永不执行。
	m.state.Store(int32(TaskState(task.Status)))
	// 冷加载 Paused 行携带明确恢复信号（跨重启续传分叉可达），与状态一并发布
	if TaskState(task.Status) == TaskStatePaused {
		m.resumeIntent.Store(true)
	}
	go m.actorLoop()
	return m
}

// ==== per-task actor:命令通道 + 主循环 ====

// cmdKind actor 命令种类
type cmdKind int

const (
	cmdStart  cmdKind = iota // 初始执行 / Retry / Redownload
	cmdResume                // 从 Paused/Pausing 恢复(含跨重启续传)
	cmdPause                 // 暂停(仅 Processing/Pausing/Paused 有效)
	cmdStop                  // 停止(终态 Failed)
	cmdWake                  // 调度器内部唤醒(携带排队标识,区别于用户显式恢复)
)

// taskCmd actor 命令
type taskCmd struct {
	kind cmdKind
	ack  chan error // 可选应答(Pause/Stop 等待 actor 处理;nil=fire-and-forget;队列满丢弃时回写错误)
	// queueToken 仅 cmdWake 携带：调度器分配的本次排队标识，actor 核对一致才参与本轮抢槽
	queueToken uint64
	// failReason 仅 cmdStop 携带：置 Failed 终态时记录的失败原因。空=用户主动停止（默认
	// 文案）；插件取消信任/停用等按插件终止场景传入领域原因（如「所属插件已取消信任」），
	// 随命令透传至停止收口（执行中断时经 watcher 暂存的命令同样保有两项载荷）
	failReason string
	// noInterruptNotify 仅 cmdStop 携带：跳过执行面中断通知（不向插件转发停止 RPC）。
	// 插件即将停止的按插件终止场景置位——对它发停止通知无意义且可能拖慢失败
	noInterruptNotify bool
	// req 控制请求测点关联标识（仅观测标注，不参与任何业务分支）：批量暂停/停止接口为同一次
	// 控制请求分配的标识，随命令透传至 actor 侧消费/应答事件，供投递→消费→应答链路按请求关联
	req string
}

// cmdKindName 命令种类的事件字段名（仅测点标注用）
func cmdKindName(k cmdKind) string {
	switch k {
	case cmdStart:
		return "start"
	case cmdResume:
		return "resume"
	case cmdPause:
		return "pause"
	case cmdStop:
		return "stop"
	case cmdWake:
		return "wake"
	}
	return "unknown"
}

// cmdFields 命令测点事件的公共字段（任务、种类与请求关联标识）
func cmdFields(m *ManagedTask, kind cmdKind, req string) map[string]any {
	f := map[string]any{"task_id": m.taskId, "kind": cmdKindName(kind)}
	if req != "" {
		f["req"] = req
	}
	return f
}

// runResultName 策略退出结果的事件字段名（仅测点标注用）
func runResultName(r runResult) string {
	switch r {
	case runResultDone:
		return "done"
	case runResultPaused:
		return "paused"
	case runResultSkipped:
		return "skipped"
	}
	return "unknown"
}

// probeWaitAck 带测点的有界应答等待：包装 waitAck 记录等待方视角的总等待时长与结局
// （ack=正常应答 / unreachable=命令未处理回执 / rejected=命令通道满拒投 / actor_exited /
// timeout=应答上界超时）。等待边界语义不变
func (m *ManagedTask) probeWaitAck(kind cmdKind, req string, ack <-chan error) error {
	start := time.Now()
	err := m.waitAck(ack)
	if probe.On() {
		outcome := "ack"
		switch {
		case err == nil:
		case errors.Is(err, ErrCmdQueueFull):
			outcome = "rejected"
		case errors.Is(err, ErrTaskActorExited):
			outcome = "actor_exited"
		case errors.Is(err, ErrTaskAckTimeout):
			outcome = "timeout"
		case errors.Is(err, ErrTaskNotProcessing):
			outcome = "unreachable"
		default:
			outcome = "err"
		}
		fields := cmdFields(m, kind, req)
		fields["outcome"] = outcome
		fields["wait_ms"] = probe.Ms(time.Since(start))
		fields["err"] = err != nil
		if err != nil {
			fields["err_msg"] = err.Error()
		}
		probe.Emit("cmd_wait", fields)
	}
	return err
}

// postCmd 非阻塞投递命令到 actor。绝不阻塞投递方(投递路径不持 Manager.mu,防死锁)。
// 队列满丢弃时对带应答的命令回写错误——等待方随即收到失败返回,不空等到应答超时;
// 返回命令是否已进入命令通道(false=队列满被丢弃,调用方据此触发后续处置)
func (m *ManagedTask) postCmd(cmd taskCmd) bool {
	posted := false
	select {
	case m.cmdCh <- cmd:
		posted = true
	default:
		logger.Log.Warnf("[TaskManager] 任务 %d cmdCh 满,丢弃命令 %d", m.taskId, cmd.kind)
		if cmd.ack != nil {
			select {
			case cmd.ack <- ErrCmdQueueFull:
			default:
			}
		}
	}
	// 测点：命令投递（含拒投）。事件只覆盖带应答的控制命令（pause/stop 的投递→消费→应答→
	// 拒投链按请求关联标识串链）与一切拒投——start/resume/wake 为 fire-and-forget（无应答/
	// 拒投/超时语义），成功投递不逐条写事件（2 万级批量恢复下事件量会反向支配接口墙钟）
	if probe.On() && (!posted || cmd.ack != nil) {
		fields := cmdFields(m, cmd.kind, cmd.req)
		fields["posted"] = posted
		fields["chan_len"] = len(m.cmdCh)
		probe.Emit("cmd_post", fields)
	}
	return posted
}

// actorLoop actor 主循环:串行处理命令,任务级可变状态只在此 goroutine 内修改。
// 对象创建时启动,终态(或主 ctx 取消)退出;退出前取消任务 ctx 并启动 cmdCh 善后消费。
// 作用域:串行覆盖限主程序调度层(命令按序、状态机一致、槽位独占);不覆盖插件 transport 层
// 的 serveSpecsPull goroutine(per-RPC,受 gRPC stream 控制)。reader 等跨 RPC 对象的访问
// 串行性由每次 Start/Resume 新建 reader 结构性保证,不依赖此 actor(见 plugin-dev-guide.md「ctx 与 reader 契约」)。
func (m *ManagedTask) actorLoop() {
	defer func() {
		if r := recover(); r != nil {
			logger.Log.Errorf("[TaskManager] actor panic taskId=%d: %v", m.taskId, r)
			m.setFailed(fmt.Sprintf("actor panic: %v", r))
		}
		// 取消任务 ctx——命令通道善后消费(drainCmds)的退出条件
		m.cancel()
		go m.drainCmds()
		close(m.actorDone)
	}()
	for {
		select {
		case <-m.ctx.Done():
			return
		case cmd, ok := <-m.cmdCh:
			if !ok {
				return
			}
			// 测点：actor 消费命令（投递→消费→应答链路的消费时点）。只记带应答的控制命令
			// （pause/stop）——run 类命令的消费由 strategy_enter/state_change 序列承载
			if probe.On() && (cmd.kind == cmdPause || cmd.kind == cmdStop) {
				probe.Emit("cmd_consume", cmdFields(m, cmd.kind, cmd.req))
			}
			switch cmd.kind {
			case cmdStart, cmdResume, cmdWake:
				m.handleRunCmd(cmd)
			case cmdPause:
				m.handlePauseCmd(cmd)
			case cmdStop:
				m.handleStopCmd(cmd)
			}
			if isTerminalState(m.GetState()) {
				// 终态返回前收口命令通道缓冲的带应答命令（确定性回执：迟到命令不得开启
				// 新一轮，等待方不空等到善后消费/actor 已退出）——与收尾重放路径同一语义
				m.closeUnreachableQueuedCmds()
				return
			}
		}
	}
}

// drainCmds actor 退出后的命令通道善后消费:退出时任务 ctx 已被取消,本循环消费缓冲内
// 残留命令后随之退出,不随任务对象常驻。投递方经非阻塞 postCmd 投递(满即丢弃并回写
// 应答错误),善后消费不承担解除投递方阻塞的职责
func (m *ManagedTask) drainCmds() {
	for {
		select {
		case _, ok := <-m.cmdCh:
			if !ok {
				return
			}
		case <-m.ctx.Done():
			return
		}
	}
}

// closeUnreachableCmdAcks 逐一回执结束未处理的带应答命令：任务已终态或控制对象已退出时
// 这些命令不再参与处理，等待方在此处获得确定性回执——暂停回执不可暂停错误，停止回执成功
// （对终态任务停止幂等，与停止命令处理的终态分支回执一致），启动/恢复回执不可执行错误
func (m *ManagedTask) closeUnreachableCmdAcks(cmds []taskCmd) {
	for _, c := range cmds {
		m.replyUnreachableCmd(c)
	}
}

// closeUnreachableQueuedCmds 收口命令通道缓冲内的带应答命令：终态或控制对象退出后缓冲命令
// 不再被主循环处理，此处逐一回执；此后新到的命令由善后消费接管，等待方经 actor 退出获得回执
func (m *ManagedTask) closeUnreachableQueuedCmds() {
	for {
		select {
		case c, ok := <-m.cmdCh:
			if !ok {
				return
			}
			m.replyUnreachableCmd(c)
		default:
			return
		}
	}
}

// replyUnreachableCmd 对不再被处理的带应答命令回执确定性结果（应答通道缓冲 1，非阻塞回执）
func (m *ManagedTask) replyUnreachableCmd(c taskCmd) {
	if c.ack == nil {
		return
	}
	reply := error(ErrTaskNotProcessing)
	if c.kind == cmdStop {
		reply = nil
	}
	// 测点：命令未处理回执（终态/收口后通道内残留命令的确定性应答）
	if probe.On() {
		fields := cmdFields(m, c.kind, c.req)
		fields["outcome"] = "unreachable"
		fields["err"] = reply != nil
		probe.Emit("cmd_ack", fields)
	}
	select {
	case c.ack <- reply:
	default:
	}
}

// isTerminalState 是否终态(Finished/Failed/PartlyFinished)
func isTerminalState(s TaskState) bool {
	return s == TaskStateFinished || s == TaskStateFailed || s == TaskStatePartlyFinished
}

// canAcceptNewRun 能否接受新一轮启动命令（actor 主循环与收尾重放共用同一判据）。
// 终态（Finished/Failed/PartlyFinished）在对象已接受过启动命令后不再接受旧启动命令——
// 冷加载对象（终态行重试/重开）的首条启动命令属既有入口的新轮派发，照常放行；控制对象
// 生命周期已结束（任务级 ctx 取消：跳过收口取消、actor 退出善后期）不接受启动命令；
// 执行轮次的 runCtx 取消只结束本轮，已暂停任务仍可经恢复命令进入新一轮。优雅关闭开始后
// 一律拒绝（关闭阶段不再接受新启动/恢复/唤醒，等待中与暂存的重放命令按不可执行回执）
func (m *ManagedTask) canAcceptNewRun() bool {
	if m.manager != nil && m.manager.shuttingDown.Load() {
		return false
	}
	if isTerminalState(m.GetState()) && m.runAccepted.Load() {
		return false
	}
	return m.ctx.Err() == nil
}

// handleRunCmd 处理 start/resume/内部唤醒:取槽位 → 重置执行期信号并派生 runCtx → watcher
// 监听中断命令 → 执行策略主体 → 关停止通知并等 watcher 退出后接手命令 → 处理 result + pendingCmds
func (m *ManagedTask) handleRunCmd(cmd taskCmd) {
	// 内部唤醒的资格核对（先于启动资格检查）：仍处等待状态、命令对应当前排队标识、排队登记
	// 仍在且控制对象未被替换，才参与本轮抢槽；失效唤醒（已摘队待控制、换轮、对象替换）直接
	// 忽略，不触动新一轮排队的登记
	if cmd.kind == cmdWake && !m.wakeStillValid(cmd.queueToken) {
		logger.Log.Infof("[TaskManager] 任务 %d 忽略失效的内部唤醒(排队标识 %d)", m.taskId, cmd.queueToken)
		m.manager.discardOrphanWake(m)
		return
	}
	// 启动资格检查（actor 主循环与收尾重放共用同一判据）：终态或控制对象已退出时拒绝旧启动
	// 命令——不申请槽位、不重置执行期信号、不改状态、不触发清理与入队
	if !m.canAcceptNewRun() {
		logger.Log.Infof("[TaskManager] 任务 %d 已终态或控制对象退出, 拒绝启动命令 %d", m.taskId, cmd.kind)
		m.replyUnreachableCmd(cmd)
		return
	}
	m.runAccepted.Store(true)
	// 接受运行命令即离开上一稳定态：清除构造期持久化证据（DB 行不再代表当前稳态），并
	// 撤销在途暂停持久化等待——恢复进入瞬态使尚未提交的旧暂停写入失效（通道行同步移除，
	// 过时 Paused 快照不再落库）；在途等待者经通道行移除被取代（pauseAckEvidence 保留旧
	// 等待者供收口读取取代结果，下次暂停登记时覆盖）
	m.persistSettled.Store(false)
	if m.manager != nil {
		m.manager.cancelPendingPause(m.taskId)
	}
	// 显式恢复命令即明确恢复信号：置位后随排队/等待状态中转，执行入口消费——恢复经等待
	// 队列重新排队后进入执行时续传分叉不丢失（疑点1 修复的置位点）
	if cmd.kind == cmdResume {
		m.resumeIntent.Store(true)
	}
	// 取信号量槽位(首次进入);取到则出队并核销在途唤醒,取不到入 waitingQueue 等唤醒
	if !m.slotHeld {
		select {
		case m.semaphore <- struct{}{}:
			m.slotHeld = true
			m.dequeueSelf()
		default:
			logger.Log.Infof("[TaskManager] 任务 %d 信号量槽位满,入等待队列(等空闲槽位)", m.taskId)
			m.enqueueSelf()
			// 抢槽失败保留等待资格（已在队列,排队标识不变）：仅核销本次唤醒命令的在途登记并
			// 触发一次调度尝试——有自由槽立即重投唤醒,无槽则留待下次槽位释放重新调度；新启动/
			// 显式恢复的失败路径不核销登记，入队发布触发的调度登记归本轮排队继续生效
			if cmd.kind == cmdWake {
				m.manager.revokeWake(m.taskId, cmd.queueToken)
			}
			m.manager.dispatchFromQueue()
			return
		}
	}

	// 重置执行期信号:排空阶段标志清零、软暂停广播通道重建(close 为单次广播,按执行轮次
	// 重建恢复广播能力)、drain 兜底定时器停用——覆盖全部运行命令(start/resume)
	m.resetRunSignals()
	// 派生 runCtx(每条 run 命令新建,中断在途长任务用)
	m.runCtx, m.runCancel = context.WithCancel(m.ctx)
	// 本轮监听的停止通知与退出完成信号各一条:监听无论因处理暂停/停止命令还是收到停止通知
	// 返回,包装协程都以 defer 关闭 watcherDone。watcherFn 为测试注入的受控监听,生产走真实
	// 监听 cmdWatcher
	stopWatcher := make(chan struct{})
	watcherDone := make(chan struct{})
	watch := m.watcherFn
	if watch == nil {
		watch = m.cmdWatcher
	}
	go func() {
		defer close(watcherDone)
		watch(stopWatcher)
	}()

	// 执行轮在途标志置位：优雅关闭的驻留态收敛判定据此等待真实执行退出（不用固定 sleep
	// 代替完成证明）；本轮收尾（槽位释放与清理完成）后复位
	m.executing.Store(true)
	// 执行策略主体(阻塞在此,可被 watcher 的 runCancel 中断)
	result := m.runStrategy()

	// 先关停止通知,再等监听退出完成:监听取走的命令写入 pendingCmds、drainTimer 的创建都
	// 发生在其返回之前——收到退出完成信号后,本协程接手的待处理命令与定时器才是完整的
	close(stopWatcher)
	<-watcherDone
	if m.drainTimer != nil {
		// drain 正常完成则停定时器;已触发(超时)则 Stop 返回 false,无副作用
		m.drainTimer.Stop()
		m.drainTimer = nil
	}
	if m.runCancel != nil {
		// 此时无在途(drain 已完成或超时已强制取消),取消 stream 作清理
		m.runCancel()
		m.runCancel = nil
	}

	// 跳过收口：Skip 上报内已完成槽位释放（含等待队列唤醒）/状态回退/清理与 actor 取消，
	// 此处不再处置（防清理双跑致前端双推）。控制对象已随取消退出：暂存尾部与命令通道中的
	// 带应答命令逐一回执结束，通道残留此后由善后消费兜底
	if result == runResultSkipped {
		m.executing.Store(false)
		m.closeUnreachableCmdAcks(m.pendingCmds)
		m.pendingCmds = nil
		m.closeUnreachableQueuedCmds()
		return
	}

	// 处理 result + 释放槽位
	switch result {
	case runResultDone: // 终态 Finished/Failed
		m.releaseSlot()
		m.manager.dispatchFromQueue()
		m.manager.cleanupFinishedTask(m)
	case runResultPaused: // 中断(暂停交后续恢复;停止的终态与内存清理由 handleStopCmd 收口)
		m.releaseSlot()
		m.manager.dispatchFromQueue()
	}
	// 本轮执行收尾完成（槽位已释放、终态清理已执行）：复位在途标志——此后仅余命令重放，
	// 不再有执行退出路径
	m.executing.Store(false)

	// 处理 watcher 累积的命令(按序)：每条命令处理前先查启动资格，终态或控制对象退出即停止
	// 重放——剩余带应答命令（暂存列表尾部与命令通道缓冲中的）逐一回执结束，不触发新一轮执行
	pending := m.pendingCmds
	m.pendingCmds = nil
	for i, c := range pending {
		if !m.canAcceptNewRun() {
			m.closeUnreachableCmdAcks(pending[i:])
			m.closeUnreachableQueuedCmds()
			return
		}
		switch c.kind {
		case cmdStart, cmdResume, cmdWake:
			m.handleRunCmd(c)
		case cmdPause:
			m.handlePauseCmd(c)
		case cmdStop:
			m.handleStopCmd(c)
		}
		if isTerminalState(m.GetState()) {
			// 命令把任务推入终态后停止重放，剩余带应答命令逐一回执结束
			m.closeUnreachableCmdAcks(pending[i+1:])
			m.closeUnreachableQueuedCmds()
			return
		}
	}
}

// resetRunSignals 重置执行期信号：排空阶段标志清零、软暂停广播通道重建、drain 兜底定时器停用。
// 每条运行命令进入执行前调用——上一轮执行遗留的信号不得影响新一轮（软暂停广播已 close 的
// 通道会使执行面误判已暂停立即收尾）
func (m *ManagedTask) resetRunSignals() {
	m.drainPhase.Store(false)
	m.commitGate.Store(commitGateOpen)
	m.softPauseCh = make(chan struct{})
	if m.drainTimer != nil {
		m.drainTimer.Stop()
		m.drainTimer = nil
	}
}

// runStrategy 任务主体执行：委托执行面策略，映射其结果到控制面。
// 策略经 handle 自行上报终态（Finish/Fail）或跳过收口（Skip）；RunCtx 取消（用户暂停/停止）时
// 策略返回而不上报终态，此处按中断处理（暂停→runResultPaused 交还控制面，停止→handleStopCmd 置 Failed）。
// 下载阶段软暂停的排空收尾同属中断：执行面收到广播后完成在途数据落盘即返回（无终态、RunCtx 未取消）。
func (m *ManagedTask) runStrategy() (result runResult) {
	// 测点：策略退出结果（与 newStrategyHandle 的 strategy_enter 配对；暂停经软暂停排空收尾
	// 与 RunCtx 强制取消两类中断在此区分——soft_paused=true 即排空完成退出，false 即取消退出）
	defer func() {
		if probe.On() {
			probe.Emit("strategy_exit", map[string]any{
				"task_id": m.taskId, "round": m.runRound,
				"result": runResultName(result), "soft_paused": m.softPauseBroadcast(),
			})
		}
	}()
	defer func() {
		if r := recover(); r != nil {
			logger.Log.Errorf("[TaskManager] 任务 %d 执行 panic: %v", m.taskId, r)
			m.setFailed(fmt.Sprintf("任务执行 panic: %v", r))
		}
	}()
	if m.runCtx.Err() != nil {
		// 命令排队竞态（派发前已取消）：按中断处理，不进执行
		return runResultPaused
	}
	// 通过取消检查后、进入执行面前置位「已执行」：此后暂停/停止一律走现行通知路径
	// （确认等待、暂停恢复再排队等后续中断不因执行主体未产出资源而跳过通知）
	m.execHistory.Store(int32(execHistoryExecuted))
	// 恢复信号在进入执行前置位（策略据其分叉续传与全新执行），故先建句柄再置 Processing
	h := newStrategyHandle(m)
	m.setState(TaskStateProcessing)
	m.strategy.Execute(h)
	if h.terminal {
		return runResultDone
	}
	if h.skipReported {
		// 跳过收口：处置（释放槽位/置收口标志/状态回退/清理/取消 actor）已在 Skip 上报内完成
		return runResultSkipped
	}
	if m.runCtx.Err() != nil {
		return runResultPaused
	}
	if m.softPauseBroadcast() {
		// 下载阶段软暂停的排空收尾：广播已发出且 RunCtx 未取消（排空早于超时兜底），执行面
		// 完成在途数据落盘后正常返回。按中断交还控制面，待处理命令中的暂停随后置 Paused。
		// 广播通道随每条运行命令重建，此处为真即本派发内发起的暂停
		return runResultPaused
	}
	// 契约违约防御：既未上报终态也未被取消——置失败终态，避免任务停在 Processing
	logger.Log.Errorf("[TaskManager] 任务 %d 执行器未上报终态", m.taskId)
	m.setFailed("执行器未上报终态")
	return runResultDone
}

// drainTimeout 优雅暂停的 drain 超时阈值:暂停后等待在途数据落盘的最长时间,超时则强制取消 runCtx,退化为有损立即暂停。
// 单个数据块往返(主程序发起读取 → 插件返回数据 → 主程序落盘)通常 <1s,2s 足够覆盖常态往返,且暂停延迟用户无感。
const drainTimeout = 2 * time.Second

// drainTimerStart 创建 drain 兜底定时器(默认 time.AfterFunc)。测试替换此函数以捕获超时
// 回调、控制其释放时机(模拟挂起的旧轮回调晚触发)
var drainTimerStart = time.AfterFunc

// enqueueStageHook 等待入队发布序列的测试注入点（生产为 nil）：在固定交错点回调，stage 标识
// 位置——enqueueStageBeforeRegister=队列登记前（抢槽失败之后）、enqueueStageAfterRegister=
// 队列登记后、Waiting 置位之前。测试借此把槽位释放与调度固定落在入队交界的两个窗口内
var enqueueStageHook func(stage int)

const (
	enqueueStageBeforeRegister int = iota
	enqueueStageAfterRegister
)

// ackWaitTimeoutDefault 命令应答等待上界的生产默认值:暂停/停止命令的处理时长主体是
// 执行面中断通知(上界 30s,即 liveness.BusinessWaitTimeout),此值覆盖其上加余量
// ——插件侧无响应时控制命令按此上界返回
const ackWaitTimeoutDefault = 35 * time.Second

// cmdWatcher 长任务执行期间监听 cmdCh:可排空阶段（下载循环内）的暂停走优雅暂停（广播软暂停 +
// 启动 drainTimer,不立即取消,在途数据照常落盘）;其余阶段的暂停与停止立即 runCancel
// (无在途数据块需排空/放弃语义);所有命令暂存 pendingCmds 由主循环稍后处理
func (m *ManagedTask) cmdWatcher(stop <-chan struct{}) {
	for {
		select {
		case c := <-m.cmdCh:
			if c.kind == cmdPause {
				if m.drainPhase.Load() {
					// 可排空阶段:优雅暂停——广播执行面完成当前在途往返(读取→落盘)后收尾退出
					m.broadcastSoftPause()
					logger.Log.Infof("[TaskManager] 任务 %d 暂停:下载阶段走优雅暂停(softPause drain)", m.taskId)
					// 测点：软暂停广播（正常排空段的起点；排空上限=drainTimeout 2s）
					if probe.On() {
						probe.Emit("watch_pause", map[string]any{"task_id": m.taskId, "mode": "drain"})
					}
					// drain 超时兜底:在途迟迟不落盘则强制取消,退化为有损立即暂停。回调按值捕获
					// 本轮取消函数与任务 ID——挂起的旧轮回调晚触发时只重复取消旧轮 ctx,不触及
					// 恢复后新轮的执行上下文
					cancel := m.runCancel
					taskID := m.taskId
					m.drainTimer = drainTimerStart(drainTimeout, func() {
						logger.Log.Warnf("[TaskManager] 任务 %d drain 超时,强制取消(退化为有损立即暂停)", taskID)
						// 测点：排空超时强制取消（有损暂停的判别锚）
						if probe.On() {
							probe.Emit("drain_forced", map[string]any{"task_id": taskID})
						}
						cancel()
					})
				} else {
					// 其余阶段:无在途数据块需排空,立即取消 runCtx 中断插件 RPC(快速暂停)
					logger.Log.Infof("[TaskManager] 任务 %d 暂停:立即 runCancel", m.taskId)
					// 测点：立即取消段（非可排空阶段的暂停路径）
					if probe.On() {
						probe.Emit("watch_pause", map[string]any{"task_id": m.taskId, "mode": "cancel"})
					}
					if m.runCancel != nil {
						m.runCancel()
					}
				}
				m.pendingCmds = append(m.pendingCmds, c)
				return
			}
			if c.kind == cmdStop {
				// 提交权判定：停止与提交权以同一个原子 CAS 竞争。执行面已在提交窗内
				// 取得提交权时停止不生效——经既有停止应答通道回报错误，任务继续提交。
				if !m.commitGate.CompareAndSwap(commitGateOpen, commitGateStopped) {
					logger.Log.Infof("[TaskManager] 任务 %d 停止未生效：已进入提交阶段", m.taskId)
					if cmdAck := c.ack; cmdAck != nil {
						select {
						case cmdAck <- ErrStopInCommitPhase:
						default:
						}
					}
					continue
				}
				// 停止是放弃,立即取消(不走 drain)
				logger.Log.Infof("[TaskManager] 任务 %d 停止:立即 runCancel", m.taskId)
				// 测点：执行期停止命令的即时取消（watcher 暂存段）
				if probe.On() {
					probe.Emit("watch_stop", map[string]any{"task_id": m.taskId})
				}
				if m.runCancel != nil {
					m.runCancel()
				}
				m.pendingCmds = append(m.pendingCmds, c)
				return
			}
			m.pendingCmds = append(m.pendingCmds, c)
		case <-stop:
			return
		}
	}
}

// broadcastSoftPause 进入软暂停：close 广播通道（单次；通道随每条运行命令重建）
func (m *ManagedTask) broadcastSoftPause() {
	select {
	case <-m.softPauseCh:
		// 已广播（防御：watcher 生命周期内至多处理一次暂停，正常不可达）
	default:
		close(m.softPauseCh)
	}
}

// softPauseBroadcast 软暂停广播是否已发出（通道 close 后恒真）
func (m *ManagedTask) softPauseBroadcast() bool {
	select {
	case <-m.softPauseCh:
		return true
	default:
		return false
	}
}

// releaseSlot 释放信号量槽位（仅 actor goroutine 调用）。策略任务确认挂起期间
// WaitReplaceConfirm 已自行释放槽位（slotHeld=false），此处按持有的槽位守卫防重复释放
func (m *ManagedTask) releaseSlot() {
	if !m.slotHeld {
		return
	}
	m.slotHeld = false
	<-m.semaphore
}

// enqueueSelf 取不到信号量槽位时入 Manager.waitingQueue 并置 Waiting：分配本次排队标识后
// 先完整发布排队资格（队列登记+排队标识）与等待状态，再触发一次调度——使最后一次槽位释放
// 落在抢槽失败与入队完成之间的任务在发布完成后仍有机会被调度唤醒。已在队列时保持原排队
// 标识与登记不变（保留等待资格）
func (m *ManagedTask) enqueueSelf() {
	if enqueueStageHook != nil {
		enqueueStageHook(enqueueStageBeforeRegister)
	}
	m.manager.mu.Lock()
	if _, queued := m.manager.queuedSet[m.taskId]; queued {
		m.manager.mu.Unlock()
		return // 已在队（成员登记 O(1) 核对：保留原排队标识与登记不变）
	}
	m.queueToken.Store(m.manager.nextQueueToken())
	m.manager.waitingQueue = append(m.manager.waitingQueue, m)
	m.manager.queuedSet[m.taskId] = m
	queueLen := len(m.manager.waitingQueue)
	m.manager.mu.Unlock()
	// 测点：子任务进入信号量等待队列（排队等待段的起点，与 queue_dequeue 配对出等待时长）
	if probe.On() {
		m.probeEnqueuedAt.Store(time.Now().UnixNano())
		probe.Emit("queue_enqueue", map[string]any{
			"task_id": m.taskId, "queue_len": queueLen, "token": m.queueToken.Load(),
		})
	}
	if enqueueStageHook != nil {
		enqueueStageHook(enqueueStageAfterRegister)
	}
	m.setState(TaskStateWaiting)
	m.manager.dispatchFromQueue()
}

// dequeueSelf 取到信号量槽位后从 Manager.waitingQueue 移除自己(若在内)，并核销当前排队
// 标识的在途唤醒登记（标识不一致的旧登记不动，归其所属排队轮次收口）
func (m *ManagedTask) dequeueSelf() {
	var start time.Time
	if probe.On() {
		start = time.Now()
	}
	m.manager.mu.Lock()
	wasQueued := false
	// 成员登记快速路径：无登记（如控制命令已整批摘队）不再扫描队列——批量摘除后离开
	// Waiting 的空操作出队 O(1) 命中，后续空扫描消失
	if _, queued := m.manager.queuedSet[m.taskId]; queued {
		kept := make([]*ManagedTask, 0, len(m.manager.waitingQueue))
		for _, t := range m.manager.waitingQueue {
			if t.taskId != m.taskId {
				kept = append(kept, t)
				continue
			}
			wasQueued = true
		}
		if wasQueued {
			m.manager.waitingQueue = kept
			delete(m.manager.queuedSet, m.taskId)
		}
	}
	wakeCleared := false
	if cur, ok := m.manager.pendingWake[m.taskId]; ok && cur == m.queueToken.Load() {
		delete(m.manager.pendingWake, m.taskId)
		wakeCleared = true
	}
	queueLen := len(m.manager.waitingQueue)
	m.manager.mu.Unlock()
	// 测点：子任务离开等待队列（排队等待段的终点；含唤醒抢槽与控制命令摘队两路）。
	// was_queued 区分真实队列移除与无登记的空操作——离开 Waiting 状态触发的本调用在任务
	// 已被控制命令摘队时不再有队列条目可移除，此类空操作不得计入真实摘队次数
	if probe.On() {
		fields := map[string]any{
			"task_id": m.taskId, "was_queued": wasQueued, "wake_cleared": wakeCleared,
			"queue_len": queueLen, "hold_ms": probe.Ms(time.Since(start)),
		}
		if en := m.probeEnqueuedAt.Swap(0); en > 0 {
			fields["wait_ms"] = probe.Ms(time.Since(time.Unix(0, en)))
		}
		probe.Emit("queue_dequeue", fields)
	}
}

// wakeStillValid 内部唤醒有效性核对：任务仍处等待状态、命令携带当前排队标识、排队登记仍在
// 等待队列且 taskMap 登记的仍是本控制对象。排队标识为 0 或与当前标识不一致即旧唤醒（排队
// 身份已换轮），照常失效
func (m *ManagedTask) wakeStillValid(token uint64) bool {
	if m.GetState() != TaskStateWaiting || token == 0 || token != m.queueToken.Load() {
		return false
	}
	m.manager.mu.Lock()
	defer m.manager.mu.Unlock()
	if cur, ok := m.manager.taskMap[m.taskId]; !ok || cur != m {
		return false
	}
	// 排队登记成员资格（O(1) 核对）：登记对象须仍是本控制对象——对象已替换或已摘队
	// （如控制命令整批摘除待中断）的排队条目不再具备唤醒资格
	if cur, ok := m.manager.queuedSet[m.taskId]; !ok || cur != m {
		return false
	}
	return true
}

// handlePauseCmd 处理 pause 命令:非终态任务 → Paused(命令队列保证 PauseTaskTree 的 pause 覆盖陈旧 resume)。
// Processing 状态额外中断在途执行(runCancel,watcher 在长任务期间已触发时此处幂等);
// 随后经执行面中断通知转发插件暂停 RPC(有上游时关上游 HTTP 保留 validBytes 供 Resume
// Range 续传;无上游时插件幂等处理)。通知按执行经历与插件契约跳过——从未实际执行且
// interruptOnlyAfterExecution 声明允许时不调插件(见 notifyInterrupt)。策略未实现该能力时
// RunCtx 取消即中断信号,无额外通知
func (m *ManagedTask) handlePauseCmd(cmd taskCmd) {
	s := m.GetState()
	if isTerminalState(s) {
		if cmd.ack != nil {
			cmd.ack <- ErrTaskNotProcessing
		}
		return
	}
	if s == TaskStateWaitingForInput {
		// 命令被接受即撤销确认登记（登记规则共用：迟到的用户答复不再触发替换）；确认等待
		// 本体由 RunCtx 取消收尾（cmdWatcher 分流），登记撤销此处兜底收口
		m.manager.removeWaitingForInput(m.taskId)
	}
	if s == TaskStateProcessing {
		m.setState(TaskStatePausing)
		if m.runCancel != nil {
			m.runCancel()
		}
	}
	m.notifyInterrupt(false)
	m.setState(TaskStatePaused)
	// 暂停应答附持久化确认证据：稳定态写入已登记（setState 回调链）——等待其提交或在途
	// 版本复用/无版本证据的判定在登记时一并落定，接口收口按此证据等待数据库提交
	m.pauseAckEvidence.Store(func() *pauseAckEntry {
		waiter, ok := m.manager.registerPersistWait(m.taskId, m.persistSettled.Load())
		return &pauseAckEntry{waiter: waiter, ok: ok}
	}())
	// 测点：暂停链三时点之二（内存摘队，actor 侧 Paused 置位）
	if probe.On() {
		probe.Emit("pause_mem", map[string]any{"task_id": m.taskId, "at": "state_paused"})
	}
	// 测点：暂停命令应答时点（应答先于 ack 写出，等待方经 cmd_wait 对齐总等待）
	if probe.On() {
		fields := cmdFields(m, cmd.kind, cmd.req)
		fields["outcome"] = "ack"
		fields["err"] = false
		probe.Emit("cmd_ack", fields)
	}
	if cmd.ack != nil {
		cmd.ack <- nil
	}
}

// handleStopCmd 处理 stop 命令:置 Failed 终态并清理内存（taskMap 摘除,父任务全部子任务
// 终态时连带清理 parentMap）。命令可携带失败原因（空=用户主动停止的默认文案）与跳过插件
// 停止通知标记（插件即将停止的按插件终止场景,通知无意义且可能拖慢失败）。停止轨的内存
// 收口在此单点完成——actor 中断收尾（runResultPaused）不清理,叶子/独立任务也无
// StopTaskTrees 侧的 cleanupStoppedTree 兜底,不清理则对象滞留 taskMap（IsIdle 恒假）
// 且重试经 claimTask 复用滞留对象后被 dispatch 幂等丢弃。停止通知同受执行经历与插件契约
// 跳过（见 notifyInterrupt）；无论通知与否,Failed 终态、失败原因与内存清理完整执行
func (m *ManagedTask) handleStopCmd(cmd taskCmd) {
	if isTerminalState(m.GetState()) {
		// 测点：已终态任务的停止命令幂等应答（与 actor 侧消费时点配对）
		if probe.On() {
			fields := cmdFields(m, cmd.kind, cmd.req)
			fields["outcome"] = "ack"
			fields["err"] = false
			fields["idempotent"] = true
			probe.Emit("cmd_ack", fields)
		}
		if cmd.ack != nil {
			cmd.ack <- nil
		}
		return
	}
	if m.GetState() == TaskStateWaitingForInput {
		// 命令被接受即撤销确认登记（登记规则共用：迟到的用户答复不再触发替换）；等待挂起
		// 本体由 RunCtx 取消收尾，登记撤销此处兜底收口
		m.manager.removeWaitingForInput(m.taskId)
	}
	m.setState(TaskStateStopping)
	if m.runCancel != nil {
		m.runCancel()
	}
	if !cmd.noInterruptNotify {
		m.notifyInterrupt(true)
	}
	reason := cmd.failReason
	if reason == "" {
		reason = "任务被用户停止"
	}
	m.setFailed(reason)
	m.manager.cleanupFinishedTask(m)
	// 测点：停止命令应答时点（终态已置、清理已完成的收口锚）
	if probe.On() {
		fields := cmdFields(m, cmd.kind, cmd.req)
		fields["outcome"] = "ack"
		fields["err"] = false
		probe.Emit("cmd_ack", fields)
	}
	if cmd.ack != nil {
		cmd.ack <- nil
	}
}

// notifyInterrupt 暂停/停止的执行面通知：仅「明确新执行轮次且尚未实际执行」且插件契约允许
// （清单声明 interruptOnlyAfterExecution）时跳过，已执行或未知一律照发。策略实现 Interrupt
// Notifier（可选能力，按类型断言调用）时转发插件 Pause/Stop RPC。RPC 失败仅由实现方告警——
// 中断的主体信号是运行 ctx 取消，插件侧通知为尽力而为
func (m *ManagedTask) notifyInterrupt(stop bool) {
	if !m.shouldNotifyInterrupt() {
		// 测点：命中跳过的中断通知（逐 ID 计数口径：每个被跳过目标省执行面组装查询与插件 RPC）
		if probe.On() {
			probe.Emit("notify_skip", map[string]any{
				"task_id": m.taskId, "stop": stop,
			})
		}
		return
	}
	notifier, ok := m.strategy.(InterruptNotifier)
	if !ok {
		return
	}
	// 中断通知调用上界：收拢至 SDK liveness.BusinessWaitTimeout（30s，有业务等待类，
	// 原插件代理层 unary 超时同量级）——插件侧无响应时控制命令不被无限拖住
	ctx, cancel := context.WithTimeout(m.ctx, pluginsdkliveness.BusinessWaitTimeout)
	defer cancel()
	// 测点：中断通知总段（含执行面内参数查询与插件 RPC，上界 30s；参数两查询与 RPC 的
	// 分段计时在执行面 notify_interrupt 事件输出，此处为 actor 侧总墙钟）
	var notifyStart time.Time
	if probe.On() {
		notifyStart = time.Now()
	}
	notifier.NotifyInterrupt(ctx, m.taskId, stop)
	if probe.On() {
		probe.Emit("interrupt_notify", map[string]any{
			"task_id": m.taskId, "stop": stop, "dur_ms": probe.Ms(time.Since(notifyStart)),
		})
	}
}

// shouldNotifyInterrupt 中断通知是否照发：仅「明确新执行轮次且尚未实际执行」且契约允许才
// 可跳过——已执行或未知（默认/冷加载/身份或契约不可核实）一律照发。标记不能代替状态判定：
// 已终态/未派发目标仍由命令处理的既有守卫先行处置
func (m *ManagedTask) shouldNotifyInterrupt() bool {
	if m.execHistory.Load() != int32(execHistoryNever) {
		return true
	}
	deps := m.deps
	if deps == nil || deps.InterruptContract == nil {
		return true
	}
	id := m.pluginIdentity.Load()
	if id == nil {
		return true
	}
	return !deps.InterruptContract.InterruptOnlyAfterExecution(id.PluginPublicId, id.PluginExtensionId)
}

// Pause 暂停任务(投递 cmdPause + 有界等 actor 处理;仅 Processing 时返回 nil,否则
// ErrTaskNotProcessing。命令被队列满丢弃、actor 已退出或应答超时返回对应错误,不无限等待)
func (m *ManagedTask) Pause() error {
	ack := make(chan error, 1)
	m.postCmd(taskCmd{kind: cmdPause, ack: ack})
	return m.probeWaitAck(cmdPause, "", ack)
}

// Stop 停止任务(投递 cmdStop + 有界等 actor 处理;无返回值,应答等待异常仅告警)
func (m *ManagedTask) Stop() {
	ack := make(chan error, 1)
	m.postCmd(taskCmd{kind: cmdStop, ack: ack})
	if err := m.probeWaitAck(cmdStop, "", ack); err != nil {
		logger.Log.Warnf("[TaskManager] 任务 %d 停止应答异常: %v", m.taskId, err)
	}
}

// waitAck 有界等待命令应答:应答到达返回其错误;actor 已退出(actorDone 关闭——任务终态
// 或任务 ctx 取消,命令通道改由善后消费接管、不再产出应答)返回 ErrTaskActorExited;超过
// 应答等待上界返回 ErrTaskAckTimeout。actor 处理命令写应答先于其终态退出关闭 actorDone,
// 故 actorDone 就绪时再查一次应答——成功处理的命令不被误报为 actor 已退出
func (m *ManagedTask) waitAck(ack <-chan error) error {
	timer := time.NewTimer(m.ackWaitTimeout)
	defer timer.Stop()
	select {
	case err := <-ack:
		return err
	case <-m.actorDone:
		select {
		case err := <-ack:
			return err
		default:
			return ErrTaskActorExited
		}
	case <-timer.C:
		return ErrTaskAckTimeout
	}
}

// setState 设置任务状态
func (m *ManagedTask) setState(state TaskState) {
	old := TaskState(m.state.Swap(int32(state)))
	if old == state {
		return
	}
	// 离开等待状态即终结本次排队：出队并核销在途唤醒登记——排队资格不残留到处理/暂停/
	// 停止/终态（含控制命令迟到的排队任务）；manager 为 nil 的裸构造任务无队列参与
	if old == TaskStateWaiting && state != TaskStateWaiting && m.manager != nil {
		m.dequeueSelf()
	}
	m.stateVersion.Add(1)
	// 父任务计数按子任务从旧状态到新状态的迁移增量维护；在状态回调（父任务刷新/推送）
	// 之前落定，保证回调读取到的汇总与当前子任务状态一致
	if p := m.parentRef.Load(); p != nil {
		p.noteChildStateChange(m, old, state)
	}
	// 非 Failed 状态清除错误信息（重试后不应保留旧错误）
	if state != TaskStateFailed {
		m.errorMessage = ""
	}
	taskName := ""
	if m.task != nil && m.task.TaskName.Valid {
		taskName = m.task.TaskName.String
	}
	// 测点：状态机逐次迁移的时间戳事件流（重复配对窗口与暂停三时点的对齐骨架）
	if probe.On() {
		probe.Emit("state_change", map[string]any{
			"task_id": m.taskId, "parent_id": m.parentId,
			"from": taskStateName(old), "to": taskStateName(state), "round": m.runRound,
		})
	}
	logger.Log.Infof("[TaskManager] 任务状态变更 [%s](%d): %s → %s", taskName, m.taskId, taskStateName(old), taskStateName(state))
	if m.onStateChange != nil {
		m.onStateChange(m.taskId, old, state, m.errorMessage)
	}
	if state == TaskStateFinished || state == TaskStateFailed {
		m.doneOnce.Do(func() { close(m.done) })
	}
}

// setFailed 设置任务为失败状态，并记录错误信息。失败即触发登记的替换链回滚：按执行器经
// SetTerminalRollback 登记的受害者显式清单复活被软删行（多作品清单由执行器自持；未登记即无
// 软删行可复活——本执行未发生替换，直接让位）；触发后清空登记，重试从空态重新登记。
// 暂停不触发，软删悬空为合法中间态（等恢复延续替换）
func (m *ManagedTask) setFailed(errMsg string) {
	m.errorMessage = errMsg
	// 失败终态清空确认决策记忆（重跑重新弹窗）：先清空再发布终态——终态回调的
	// 观察者首次读到即空，已发出的历史副本由调用方独立持有
	m.confirmMemo.Store(nil)
	m.setState(TaskStateFailed)
	m.triggerTerminalRollback()
}

// triggerTerminalRollback 触发执行器登记的回滚清单：先丢弃替换执行期新建的 store 行
// （行+文件+关联，释放旧代 file_path），再按受害者显式清单复活被软删行（失败/停止经
// setFailed 单点触发）。受害者清单为空即本任务未发生软删替换——新建行清单随之作废
// （非替换失败保留已下载成果，不清理）。一次性：触发后清空登记，重试从空态重新登记
func (m *ManagedTask) triggerTerminalRollback() {
	m.terminalRollbackErr = nil
	if m.terminalRollback == nil {
		return
	}
	rb := m.terminalRollback
	m.terminalRollback = nil
	if len(rb.Victims) == 0 {
		return
	}
	if m.deps == nil || m.deps.ReplaceStoreOps == nil {
		m.terminalRollbackErr = fmt.Errorf("替换复原能力未装配，无法回滚已软删的受害者")
		logger.Log.Warnf("[TaskManager] 任务 %d 终态回滚失败: %v", m.taskId, m.terminalRollbackErr)
		return
	}
	logger.Log.Infof("[TaskManager] 任务 %d 终态回滚: 丢弃 %d 个新建 store 行, 复活 %d 个被替换 store 行",
		m.taskId, len(rb.CreatedStoreIDs), len(rb.Victims))
	if err := m.deps.ReplaceStoreOps.RestoreReplacedStores(context.Background(), resource.RestoreScope{
		Victims:         rb.Victims,
		DiscardStoreIDs: rb.CreatedStoreIDs,
	}); err != nil {
		m.terminalRollbackErr = err
		logger.Log.Warnf("[TaskManager] 任务 %d 终态回滚失败: %v", m.taskId, err)
	}
}

// Done 返回任务完成信号 channel，任务终态（Finished/Failed）时关闭
func (m *ManagedTask) Done() <-chan struct{} {
	return m.done
}

// GetState 获取当前状态
func (m *ManagedTask) GetState() TaskState {
	return TaskState(m.state.Load())
}

// SetOnStateChange 设置状态变化回调
func (m *ManagedTask) SetOnStateChange(fn func(taskId int64, oldState, newState TaskState, errMsg string)) {
	m.onStateChange = fn
}

// SetOnProgress 设置进度回调
func (m *ManagedTask) SetOnProgress(fn func(taskId int64, total int64, finished int64)) {
	m.onProgress = fn
}

// ParentTask 父任务运行结构体
type ParentTask struct {
	taskId    int64
	taskName  string
	state     atomic.Int32
	refreshMu sync.Mutex // 保护 RefreshState 的读取和写入原子性，防止并发 goroutine 推送过时状态
	children  map[int64]*ManagedTask
	mu        sync.RWMutex
	// counts 依据子任务状态增量维护的子任务计数（mu 保护），
	// 父任务汇总从计数直接读取，不随每次子任务变化重扫全部子任务
	counts task.ChildTaskCounts
	// summaryTotal/summaryFinished 最近一次 RefreshState 落定的汇总进度（供带版本的状态读取）
	summaryTotal    atomic.Int64
	summaryFinished atomic.Int64
	// version 汇总状态/完成数/总数变化时递增的版本
	version atomic.Uint64
	// runRound 本轮父任务树执行标识（新树实例分配，重启或重新执行后变化）
	runRound uint64
}

// NewParentTask 创建父任务
func NewParentTask(taskId int64, taskName string) *ParentTask {
	return &ParentTask{
		taskId:   taskId,
		taskName: taskName,
		state:    atomic.Int32{},
		children: make(map[int64]*ManagedTask),
	}
}

// AddChild 添加子任务并登记其当前状态计数；同一 ID 替换为新对象时先移出旧对象计数。
// 子任务对象经 parentRef 在状态迁移时增量回写计数，因此无需重扫成员。
func (p *ParentTask) AddChild(child *ManagedTask) {
	if child == nil {
		return
	}
	p.mu.Lock()
	if existing, ok := p.children[child.taskId]; ok {
		if existing == child {
			p.mu.Unlock()
			return
		}
		// 旧对象可能仍有在途状态迁移：解除其父引用并移出已记入的状态计数
		existing.parentRef.CompareAndSwap(p, nil)
		p.counts.Remove(task.TaskStatusEnum(existing.GetState()), 1)
	}
	child.parentRef.Store(p)
	p.children[child.taskId] = child
	p.counts.Add(task.TaskStatusEnum(child.GetState()), 1)
	p.mu.Unlock()
}

// noteChildStateChange 按子任务从旧状态到新状态的迁移更新计数。
// 仅当该子任务仍是当前成员时生效：被替换出去的旧对象在途迁移不会污染计数。
func (p *ParentTask) noteChildStateChange(child *ManagedTask, oldState, newState TaskState) {
	p.mu.Lock()
	if current, ok := p.children[child.taskId]; ok && current == child {
		p.counts.Transition(task.TaskStatusEnum(oldState), task.TaskStatusEnum(newState), 1)
	}
	p.mu.Unlock()
}

// RebuildCounts 按当前子任务成员重建状态计数（成员集合或状态发生外部变更后的受控重建入口）。
func (p *ParentTask) RebuildCounts() {
	p.mu.Lock()
	counts := task.ChildTaskCounts{}
	for _, child := range p.children {
		counts.Add(task.TaskStatusEnum(child.GetState()), 1)
	}
	p.counts = counts
	p.mu.Unlock()
}

// GetChildren 获取所有子任务
func (p *ParentTask) GetChildren() []*ManagedTask {
	p.mu.RLock()
	defer p.mu.RUnlock()
	children := make([]*ManagedTask, 0, len(p.children))
	for _, child := range p.children {
		children = append(children, child)
	}
	return children
}

// GetChild 获取指定子任务
func (p *ParentTask) GetChild(taskId int64) (*ManagedTask, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	child, ok := p.children[taskId]
	return child, ok
}

// RefreshState 根据已维护的子任务计数刷新父任务状态
// 返回旧状态、新状态、已完成子任务数和子任务总数，供调用方判断是否需要持久化和推送进度
func (p *ParentTask) RefreshState() (oldState, newState TaskState, finishedCount, total int) {
	p.mu.RLock()
	counts := p.counts
	p.mu.RUnlock()
	if counts.Summary(p.taskId).Total == 0 {
		return p.GetState(), p.GetState(), 0, 0
	}

	summary := counts.Summary(p.taskId)
	newState = TaskState(summary.Status)
	oldState = TaskState(p.state.Swap(int32(newState)))
	total = int(summary.Total)
	finishedCount = int(summary.Finished)
	oldTotal := p.summaryTotal.Swap(int64(total))
	oldFinished := p.summaryFinished.Swap(int64(finishedCount))
	if oldState != newState || oldTotal != int64(total) || oldFinished != int64(finishedCount) {
		p.version.Add(1)
	}
	return oldState, newState, finishedCount, total
}

// GetState 获取父任务状态
func (p *ParentTask) GetState() TaskState {
	return TaskState(p.state.Load())
}

// runtimeSnapshot 读取父任务当前汇总快照（版本与执行轮次用于订阅交接）
func (p *ParentTask) runtimeSnapshot() TaskRuntime {
	return TaskRuntime{
		ID:       p.taskId,
		IsParent: true,
		TaskName: p.taskName,
		State:    p.GetState(),
		Total:    p.summaryTotal.Load(),
		Finished: p.summaryFinished.Load(),
		Version:  p.version.Load(),
		Round:    p.runRound,
	}
}

// runtimeSnapshot 读取子任务当前运行态快照（状态/进度与版本在同一执行轮次内一致）
func (m *ManagedTask) runtimeSnapshot() TaskRuntime {
	name := ""
	taskType := ""
	hasChild := false
	if m.task != nil {
		if m.task.TaskName.Valid {
			name = m.task.TaskName.String
		}
		if m.task.TaskType.Valid {
			taskType = m.task.TaskType.String
		}
		hasChild = m.task.HasChild.Valid && m.task.HasChild.Bool
	}
	for {
		before := m.stateVersion.Load()
		state := m.GetState()
		total := m.progressTotal.Load()
		finished := m.progressFinished.Load()
		if before == m.stateVersion.Load() {
			return TaskRuntime{
				ID:       m.taskId,
				ParentID: m.parentId,
				TaskName: name,
				TaskType: taskType,
				HasChild: hasChild,
				State:    state,
				Total:    total,
				Finished: finished,
				Version:  before,
				Round:    m.runRound,
			}
		}
	}
}

// AllChildrenTerminal 检查所有子任务是否都已进入终态（含显式跳过）
// 终态 = Finished/Failed/PartlyFinished（isTerminalState）或被用户跳过（skipped 标志）。
// 不再把 Created 当终态：未启动的 Created 兄弟需保留父任务运行态，跳过改由 skipped 显式表达。
func (p *ParentTask) AllChildrenTerminal() bool {
	for _, child := range p.GetChildren() {
		s := child.GetState()
		if isTerminalState(s) || child.skipped {
			continue
		}
		return false
	}
	return true
}

// pendingLockAcquire 取状态写入锁（pendingMu）并返回带等待/持有计量的释放函数。
// 测点关闭时退化为直接取锁、返回裸 Unlock（零额外开销）。调用方须保证释放函数恰好调用一次；
// 持锁跨数据库写的路径（终态即时写）由持有时长如实反映
func (m *Manager) pendingLockAcquire(site string) (unlock func()) {
	if !probe.On() {
		m.pendingMu.Lock()
		return m.pendingMu.Unlock
	}
	wait0 := time.Now()
	m.pendingMu.Lock()
	wait := time.Since(wait0)
	hold0 := time.Now()
	return func() {
		hold := time.Since(hold0)
		m.pendingMu.Unlock()
		probe.Emit("state_lock", map[string]any{
			"site": site, "wait_ms": probe.Ms(wait), "hold_ms": probe.Ms(hold),
		})
	}
}

// parentLockAcquire 取父任务汇总刷新锁（refreshMu）并返回带等待/持有计量的释放函数。
// 测点关闭时退化为直接取锁、返回裸 Unlock。site 标注取锁位置（child_state_change/
// cleanup_finished/cleanup_stopped）
func parentLockAcquire(p *ParentTask, site string) (unlock func()) {
	if !probe.On() {
		p.refreshMu.Lock()
		return p.refreshMu.Unlock
	}
	wait0 := time.Now()
	p.refreshMu.Lock()
	wait := time.Since(wait0)
	hold0 := time.Now()
	return func() {
		hold := time.Since(hold0)
		p.refreshMu.Unlock()
		probe.Emit("parent_lock", map[string]any{
			"parent_id": p.taskId, "site": site,
			"wait_ms": probe.Ms(wait), "hold_ms": probe.Ms(hold),
		})
	}
}

// 任务管理错误定义
var (
	ErrTaskNotProcessing = &TaskManagerError{message: "task is not in processing state"}
	ErrTaskNotPaused     = &TaskManagerError{message: "task is not in paused state"}
	ErrTaskTreeNotFound  = &TaskManagerError{message: "task tree not found"}
	ErrCmdQueueFull      = &TaskManagerError{message: "task command queue full, command dropped"}
	ErrTaskActorExited   = &TaskManagerError{message: "task actor exited"}
	ErrTaskAckTimeout    = &TaskManagerError{message: "task command ack wait timeout"}
	// ErrStopWaitTimeout 停止任务后等待终态超时（删除链「先停后删」编排：拒绝本次删除，
	// 提示稍后重试——任务主体未在等待上限内退出或行无法停止）
	ErrStopWaitTimeout = errors.New("任务停止超时，请稍后重试删除")
	// ErrPluginTaskStateUnknown 按插件统计或圈定任务时读作品任务领域行失败：停用前检查
	// 与确认框拿不到如实数字，调用方按错误拒绝操作或返回失败，不按零放行
	ErrPluginTaskStateUnknown = errors.New("无法确认该插件的任务状态，请稍后重试")
	// ErrTreeCreationUnfinished 执行入口创建状态守卫：请求任务所属的任务树流式创建尚未收尾
	//（创建中）或已放弃待清理，派发前拒绝本次执行操作
	ErrTreeCreationUnfinished = errors.New("任务树尚未创建完成，不能执行")
	// ErrManagerShuttingDown 优雅关闭开始后的执行/恢复入口拒绝：关闭阶段不再接受新执行操作
	ErrManagerShuttingDown = errors.New("任务管理器正在关闭，不能开始或恢复任务")
	// 暂停持久化确认失败的三类可识别原因（接口按目标聚合返回，保留已成功结果）：
	// 被取代=目标版本尚未提交即被较新状态覆盖（恢复/停止/新暂停）；缺行=目标行已删除
	// 不可确认；超时=等待预算内未获得提交证明（更新不丢失，批量通道继续重试）
	ErrPausePersistSuperseded  = errors.New("暂停已被后续操作取代")
	ErrPausePersistMissing     = errors.New("任务行已删除，暂停状态无法确认")
	ErrPausePersistTimeout     = errors.New("等待暂停状态落库超时")
	ErrPausePersistUnconfirmed = errors.New("暂停状态无持久化证据，不可确认")
	// ErrPauseNotPausable 冷加载判定的显式不可暂停：目标行未派发（Created）或状态不可暂停
	ErrPauseNotPausable = errors.New("任务未在执行中，不能暂停")
	// ErrPauseTargetNotFound 冷加载判定的目标不存在：请求 ID 无对应任务行（已删除或无效）
	ErrPauseTargetNotFound = errors.New("任务不存在，不能暂停")
)

// TaskManagerError 任务管理器错误
type TaskManagerError struct {
	message string
}

func (e *TaskManagerError) Error() string {
	return e.message
}
