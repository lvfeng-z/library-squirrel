package taskManager

// 任务订阅与有界事件发送：
//   - 任务状态/进度由任务管理器确认后，以单调版本和执行轮次推给订阅；
//   - 每个 WebView 会话按窗口身份 + 会话代次隔离，新代次立即使旧代次的订阅与待发批次失效；
//   - 普通进度按标识合并、限批限量并最多一个待确认批次；终态/待确认/移除/页面失效走优先批次；
//   - 订阅按自己实际发布的批次生成连续序号，客户端发现缺口后按订阅范围重新同步；
//   - 页面用查询范围登记并捕获起始版本，页成员确定后按稳定任务 ID 收窄，交接时返回带版本
//     的当前运行态补发记录；成员可能变化时发送页面失效通知。

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"
)

// 任务订阅错误
var (
	ErrTaskSubscriptionUnavailable     = errors.New("任务订阅服务未启用（当前桌面推送模式不支持订阅）")
	ErrStaleTaskSubscriptionSession    = errors.New("WebView 会话代次已失效")
	ErrTaskSubscriptionSessionNotFound = errors.New("WebView 会话不存在")
	ErrTaskSubscriptionNotFound        = errors.New("任务订阅不存在")
	ErrTaskSubscriptionResyncRunning   = errors.New("该订阅范围已有恢复查询在进行")
)

// TaskRuntime 任务当前运行态快照（版本权威源由任务管理器给出）
type TaskRuntime struct {
	ID       int64     `json:"id"`
	ParentID int64     `json:"parentId,omitempty"`
	IsParent bool      `json:"isParent,omitempty"`
	HasChild bool      `json:"hasChild,omitempty"`
	TaskName string    `json:"taskName"`
	TaskType string    `json:"taskType,omitempty"`
	State    TaskState `json:"state"`
	Total    int64     `json:"total"`
	Finished int64     `json:"finished"`
	// Version 同一执行轮次内任务状态/进度被确认后的单调版本
	Version uint64 `json:"version"`
	// Round 执行轮次标识；重新执行时变化，跨轮次比较时以 Round 优先
	Round uint64 `json:"round"`
}

// TaskRuntimeSource 任务运行时读取面（由 Manager 实现）
type TaskRuntimeSource interface {
	// RuntimeSnapshot 读取当前在内存中的任务/父任务运行态；不在内存返回 false
	RuntimeSnapshot(taskID int64) (TaskRuntime, bool)
	// RemovedRuntime 读取最近移除记录中的运行态（关联移除事件的执行轮次）
	RemovedRuntime(taskID int64) (TaskRuntime, bool)
}

// TaskSubscriptionScopeKind 订阅范围种类
type TaskSubscriptionScopeKind string

const (
	TaskSubscriptionScopeChildrenPage    TaskSubscriptionScopeKind = "children-page"
	TaskSubscriptionScopeParentSummaries TaskSubscriptionScopeKind = "parent-summaries"
	TaskSubscriptionScopeNotification    TaskSubscriptionScopeKind = "notification"
)

// TaskSubscriptionScope 订阅范围：子任务页（父任务 ID + 查询条件 + 页码）或父任务根页/
// 通知中心范围。QueryKey 是发送方对筛选/排序条件序列化后的不透明键，用于页面失效匹配。
type TaskSubscriptionScope struct {
	Kind       TaskSubscriptionScopeKind `json:"kind"`
	ParentID   int64                     `json:"parentId,omitempty"`
	QueryKey   string                    `json:"queryKey,omitempty"`
	PageNumber int                       `json:"pageNumber,omitempty"`
	PageSize   int                       `json:"pageSize,omitempty"`
	// StatusFiltered 查询条件包含任务状态筛选：运行态状态迁移会改变该页成员，
	// 发布点只对这些订阅声明页面失效（不筛状态的页继续按任务 ID 增量更新）
	StatusFiltered bool `json:"statusFiltered,omitempty"`
}

// matches 判定失效范围 pattern 是否命中 target（pattern 空字段为通配）
func (s TaskSubscriptionScope) matches(target TaskSubscriptionScope) bool {
	if s.Kind != "" && s.Kind != target.Kind {
		return false
	}
	if s.ParentID != 0 && s.ParentID != target.ParentID {
		return false
	}
	if s.QueryKey != "" && s.QueryKey != target.QueryKey {
		return false
	}
	if s.PageNumber != 0 && s.PageNumber != target.PageNumber {
		return false
	}
	if s.PageSize != 0 && s.PageSize != target.PageSize {
		return false
	}
	return true
}

// TaskSubscriptionRecord 一条任务/父任务状态或进度记录。Status 为 TaskState 枚举值。
type TaskSubscriptionRecord struct {
	ID       int64  `json:"id"`
	ParentID int64  `json:"parentId,omitempty"`
	Parent   bool   `json:"parent,omitempty"`
	TaskName string `json:"taskName"`
	TaskType string `json:"taskType,omitempty"`
	Status   int    `json:"status"`
	Total    int64  `json:"total"`
	Finished int64  `json:"finished"`
	Version  uint64 `json:"version"`
	Round    uint64 `json:"round"`
	Removed  bool   `json:"removed,omitempty"`
}

// TaskSubscriptionPart 一个订阅在一个发布批次中的分片；Seq 为该订阅实际发布批次的连续序号，
// 从 1 开始递增。Resync=需按范围重新读取基线；PageInvalidated=页成员可能变化，需重新查询当前页。
type TaskSubscriptionPart struct {
	SubscriptionID  string                   `json:"subscriptionId"`
	Seq             uint64                   `json:"seq"`
	Records         []TaskSubscriptionRecord `json:"records,omitempty"`
	Resync          bool                     `json:"resync,omitempty"`
	PageInvalidated bool                     `json:"pageInvalidated,omitempty"`
}

// 批次种类
const (
	TaskSubscriptionBatchNormal   = "normal"
	TaskSubscriptionBatchPriority = "priority"
)

// TaskSubscriptionBatch 一次进入 Wails 的订阅消息（同一 topic 保证 FIFO；BatchID 用于确认）
type TaskSubscriptionBatch struct {
	WindowID          string                 `json:"windowId"`
	SessionGeneration uint64                 `json:"sessionGeneration"`
	BatchID           uint64                 `json:"batchId"`
	BatchKind         string                 `json:"batchKind"`
	Parts             []TaskSubscriptionPart `json:"parts"`
	SentAtMillis      int64                  `json:"sentAtMillis,omitempty"`
}

// TaskSubscriptionRegisterRequest 登记订阅（窗口身份 + 会话代次；SubscriptionID 可空由后端生成）
type TaskSubscriptionRegisterRequest struct {
	WindowID          string                `json:"windowId"`
	SessionGeneration uint64                `json:"sessionGeneration"`
	SubscriptionID    string                `json:"subscriptionId,omitempty"`
	Scope             TaskSubscriptionScope `json:"scope"`
	// TaskIDs 非空时立即按稳定任务 ID 收窄；为空且 TrackAll=false 时先按查询范围等待收窄
	TaskIDs  []int64 `json:"taskIds,omitempty"`
	TrackAll bool    `json:"trackAll,omitempty"`
}

// TaskSubscriptionRegisterResult 登记结果；CatchUp 为收窄 ID 的当前运行态补发记录（带版本），
// 不属于序号批次。MembershipVersion 是登记时捕获的全局失效纪元，供调用方排查/对照。
type TaskSubscriptionRegisterResult struct {
	WindowID          string                   `json:"windowId"`
	SessionGeneration uint64                   `json:"sessionGeneration"`
	SubscriptionID    string                   `json:"subscriptionId"`
	Scope             TaskSubscriptionScope    `json:"scope"`
	Seq               uint64                   `json:"seq"`
	MembershipVersion uint64                   `json:"membershipVersion"`
	TrackedIDs        []int64                  `json:"trackedIds,omitempty"`
	CatchUp           []TaskSubscriptionRecord `json:"catchUp,omitempty"`
	PageInvalidated   bool                     `json:"pageInvalidated,omitempty"`
}

// TaskSubscriptionNarrowRequest 页成员确定后按稳定 ID 收窄状态跟踪
type TaskSubscriptionNarrowRequest struct {
	WindowID                  string  `json:"windowId"`
	SessionGeneration         uint64  `json:"sessionGeneration"`
	SubscriptionID            string  `json:"subscriptionId"`
	TaskIDs                   []int64 `json:"taskIds"`
	ObservedMembershipVersion uint64  `json:"observedMembershipVersion,omitempty"`
}

// TaskSubscriptionNarrowResult 收窄结果；PageInvalidated=true 表示查询期间页成员可能已变化，
// 本次未提交收窄，调用方应重新读取页面后再次收窄。Seq 为当前订阅最后发布序号，作为新基线的
// 序号起点（后续批次从 Seq+1 开始）。
type TaskSubscriptionNarrowResult struct {
	SubscriptionID    string                   `json:"subscriptionId"`
	Seq               uint64                   `json:"seq"`
	MembershipVersion uint64                   `json:"membershipVersion"`
	TrackedIDs        []int64                  `json:"trackedIds,omitempty"`
	CatchUp           []TaskSubscriptionRecord `json:"catchUp,omitempty"`
	PageInvalidated   bool                     `json:"pageInvalidated,omitempty"`
}

// TaskSubscriptionRenewRequest 批量续期当前持有的订阅；过期订阅不因续期复活
type TaskSubscriptionRenewRequest struct {
	WindowID          string   `json:"windowId"`
	SessionGeneration uint64   `json:"sessionGeneration"`
	SubscriptionIDs   []string `json:"subscriptionIds"`
}

// TaskSubscriptionRenewResult Renewed=续期成功；Expired=已失效/不存在（需重新登记并读取基线）；
// ResyncSubscriptionIDs=本应续期但触发恢复（未确认批次超时/待发送溢出），调用方需重新读取该范围
type TaskSubscriptionRenewResult struct {
	WindowID              string            `json:"windowId"`
	SessionGeneration     uint64            `json:"sessionGeneration"`
	Renewed               []string          `json:"renewed,omitempty"`
	Expired               []string          `json:"expired,omitempty"`
	ResyncSubscriptionIDs []string          `json:"resyncSubscriptionIds,omitempty"`
	Sequences             map[string]uint64 `json:"sequences,omitempty"`
}

// TaskSubscriptionAckRequest 确认已应用某个发布批次（按批次确认，清除该通道的未确认占位）
type TaskSubscriptionAckRequest struct {
	WindowID          string `json:"windowId"`
	SessionGeneration uint64 `json:"sessionGeneration"`
	BatchID           uint64 `json:"batchId"`
}

// TaskSubscriptionAckResult 确认结果
type TaskSubscriptionAckResult struct {
	Acked     bool   `json:"acked"`
	BatchKind string `json:"batchKind,omitempty"`
}

// TaskSubscriptionUnregisterRequest 注销订阅；SubscriptionIDs 为空表示注销该会话全部订阅
type TaskSubscriptionUnregisterRequest struct {
	WindowID          string   `json:"windowId"`
	SessionGeneration uint64   `json:"sessionGeneration"`
	SubscriptionIDs   []string `json:"subscriptionIds,omitempty"`
}

// TaskSubscriptionUnregisterResult 注销结果
type TaskSubscriptionUnregisterResult struct {
	Unregistered []string `json:"unregistered,omitempty"`
}

// TaskSubscriptionResyncRequest 申请开始/放弃一次范围恢复查询（同一范围同时只允许一次）
type TaskSubscriptionResyncRequest struct {
	WindowID          string `json:"windowId"`
	SessionGeneration uint64 `json:"sessionGeneration"`
	SubscriptionID    string `json:"subscriptionId"`
}

// TaskSubscriptionResyncResult Started=false 表示该订阅已有恢复查询在进行，不要重复发起
type TaskSubscriptionResyncResult struct {
	Started           bool   `json:"started"`
	Seq               uint64 `json:"seq"`
	MembershipVersion uint64 `json:"membershipVersion"`
}

// TaskTerminalRecord 最近任务终态摘要（供 WebView 重载/通知恢复；按窗口身份保留）
type TaskTerminalRecord struct {
	TaskID               int64  `json:"taskId"`
	Parent               bool   `json:"parent"`
	ParentID             int64  `json:"parentId,omitempty"`
	TaskName             string `json:"taskName"`
	TaskType             string `json:"taskType,omitempty"`
	Status               int    `json:"status"`
	Total                int64  `json:"total"`
	Finished             int64  `json:"finished"`
	Version              uint64 `json:"version"`
	Round                uint64 `json:"round"`
	TerminalAtMillis     int64  `json:"terminalAtMillis"`
	ReminderAcknowledged bool   `json:"reminderAcknowledged,omitempty"`
}

// TaskTerminalRecoveryResult 终态补取结果（不消耗记录）
type TaskTerminalRecoveryResult struct {
	WindowID string               `json:"windowId"`
	Records  []TaskTerminalRecord `json:"records"`
}

// TaskNotificationRecoveryResult 通知中心恢复结果：活动父任务摘要、独立任务摘要与窗口内
// 最近终态留档（终态带前端提醒确认标识）。按窗口身份保留，跨同一次宿主进程中的页面重载恢复。
type TaskNotificationRecoveryResult struct {
	WindowID  string                   `json:"windowId"`
	Active    []TaskSubscriptionRecord `json:"active"`
	Terminals []TaskTerminalRecord     `json:"terminals"`
}

// TaskNotificationReminderAckRequest 前端应用终态通知并完成提醒去重后的确认
type TaskNotificationReminderAckRequest struct {
	WindowID string `json:"windowId"`
	TaskID   int64  `json:"taskId"`
	Parent   bool   `json:"parent"`
	Round    uint64 `json:"round"`
}

// TaskNotificationRemovalRequest 终态通知删除同步（对应通知中心原 remove 入口）
type TaskNotificationRemovalRequest struct {
	WindowID string `json:"windowId"`
	TaskID   int64  `json:"taskId"`
	Parent   bool   `json:"parent"`
	Round    uint64 `json:"round"`
}

// TaskSubscriptionStats 每窗口观测值（前端应用耗时由前端上报，后端阶段先留零）
type TaskSubscriptionStats struct {
	WindowID                      string `json:"windowId"`
	SessionGeneration             uint64 `json:"sessionGeneration"`
	EventCount                    uint64 `json:"eventCount"`
	SerializedBytes               uint64 `json:"serializedBytes"`
	UnackedAgeMs                  int64  `json:"unackedAgeMs"`
	NormalPendingHighWater        int    `json:"normalPendingHighWater"`
	NormalPendingBytesHighWater   int    `json:"normalPendingBytesHighWater"`
	PriorityPendingHighWater      int    `json:"priorityPendingHighWater"`
	PriorityPendingBytesHighWater int    `json:"priorityPendingBytesHighWater"`
	ResyncCount                   uint64 `json:"resyncCount"`
	PageInvalidationCount         uint64 `json:"pageInvalidationCount"`
	ParentSummaryRebuilds         uint64 `json:"parentSummaryRebuilds"`
	FrontendApplyMs               int64  `json:"frontendApplyMs"`
	// Subscriptions 当前会话持有的订阅数（运行期核对页面订阅回收）
	Subscriptions int `json:"subscriptions"`
}

// TaskSubscriptionBudget 发送预算（阶段 1 初值，后续按实测校准）
type TaskSubscriptionBudget struct {
	// NormalDebounce 普通进度合并窗口（保留现有 50ms 作为初始基线）
	NormalDebounce time.Duration
	// NormalBatchMaxRecords/NormalBatchMaxBytes 一个普通批次最多携带的记录数与序列化字节
	NormalBatchMaxRecords int
	NormalBatchMaxBytes   int
	// NormalPendingMaxRecords/NormalPendingMaxBytes 未确认期间累积的待发记录上限；
	// 超限时受影响订阅合并为一次重新同步
	NormalPendingMaxRecords int
	NormalPendingMaxBytes   int
	// PriorityBatchMaxRecords/PriorityBatchMaxBytes 一个优先批次上限（首轮 128 条 / 64 KiB）
	PriorityBatchMaxRecords int
	PriorityBatchMaxBytes   int
	// PriorityPendingMaxRecords/PriorityPendingMaxBytes 优先待发上限；超限折叠为单条恢复提示
	PriorityPendingMaxRecords int
	PriorityPendingMaxBytes   int
	// SubscriptionTTL 订阅无续期回收期限（首轮 30 秒）
	SubscriptionTTL time.Duration
	// UnackedResyncAfter 批次未确认的最长容忍时间，超过后在续期响应中标记重新同步
	UnackedResyncAfter time.Duration
	// TerminalRecoveryLimit/TerminalRecoveryTTL 每窗口最近终态摘要条数与补取期限（首轮 500 条/10 分钟）
	TerminalRecoveryLimit int
	TerminalRecoveryTTL   time.Duration
}

// DefaultTaskSubscriptionBudget 阶段 1 首轮发送预算
func DefaultTaskSubscriptionBudget() TaskSubscriptionBudget {
	return TaskSubscriptionBudget{
		NormalDebounce:            50 * time.Millisecond,
		NormalBatchMaxRecords:     256,
		NormalBatchMaxBytes:       64 * 1024,
		NormalPendingMaxRecords:   2048,
		NormalPendingMaxBytes:     256 * 1024,
		PriorityBatchMaxRecords:   128,
		PriorityBatchMaxBytes:     64 * 1024,
		PriorityPendingMaxRecords: 128,
		PriorityPendingMaxBytes:   64 * 1024,
		SubscriptionTTL:           30 * time.Second,
		UnackedResyncAfter:        5 * time.Second,
		TerminalRecoveryLimit:     500,
		TerminalRecoveryTTL:       10 * time.Minute,
	}
}

func (b TaskSubscriptionBudget) withDefaults() TaskSubscriptionBudget {
	d := DefaultTaskSubscriptionBudget()
	if b.NormalDebounce <= 0 {
		b.NormalDebounce = d.NormalDebounce
	}
	if b.NormalBatchMaxRecords <= 0 {
		b.NormalBatchMaxRecords = d.NormalBatchMaxRecords
	}
	if b.NormalBatchMaxBytes <= 0 {
		b.NormalBatchMaxBytes = d.NormalBatchMaxBytes
	}
	if b.NormalPendingMaxRecords <= 0 {
		b.NormalPendingMaxRecords = d.NormalPendingMaxRecords
	}
	if b.NormalPendingMaxBytes <= 0 {
		b.NormalPendingMaxBytes = d.NormalPendingMaxBytes
	}
	if b.PriorityBatchMaxRecords <= 0 {
		b.PriorityBatchMaxRecords = d.PriorityBatchMaxRecords
	}
	if b.PriorityBatchMaxBytes <= 0 {
		b.PriorityBatchMaxBytes = d.PriorityBatchMaxBytes
	}
	if b.PriorityPendingMaxRecords <= 0 {
		b.PriorityPendingMaxRecords = d.PriorityPendingMaxRecords
	}
	if b.PriorityPendingMaxBytes <= 0 {
		b.PriorityPendingMaxBytes = d.PriorityPendingMaxBytes
	}
	if b.SubscriptionTTL <= 0 {
		b.SubscriptionTTL = d.SubscriptionTTL
	}
	if b.UnackedResyncAfter <= 0 {
		b.UnackedResyncAfter = d.UnackedResyncAfter
	}
	if b.TerminalRecoveryLimit <= 0 {
		b.TerminalRecoveryLimit = d.TerminalRecoveryLimit
	}
	if b.TerminalRecoveryTTL <= 0 {
		b.TerminalRecoveryTTL = d.TerminalRecoveryTTL
	}
	return b
}

// pendingSubscriptionRecord 待发记录及序列化字节数
type pendingSubscriptionRecord struct {
	record TaskSubscriptionRecord
	bytes  int
}

// taskSubscription 一条订阅的登记与待发状态
type taskSubscription struct {
	id         string
	windowID   string
	generation uint64
	scope      TaskSubscriptionScope
	trackAll   bool
	// tracked 非 nil 表示已按稳定 ID 收窄（成员集合可能为空）
	tracked map[int64]struct{}
	// pendingNormal/pendingPriority 按任务 ID 合并取最新值
	pendingNormal   map[int64]pendingSubscriptionRecord
	pendingPriority map[int64]pendingSubscriptionRecord
	// seq 已发布批次连续序号
	seq uint64
	// expiresAt 无续期回收期限
	expiresAt time.Time
	// scopeEpoch/notifiedScopeEpoch 成员失效纪元与已通知纪元
	scopeEpoch         uint64
	notifiedScopeEpoch uint64
	noticeScheduled    bool
	// resyncPending 已判定需要重新同步、尚未随优先批次发出恢复提示
	resyncPending bool
	// resyncInFlight 同一范围同时只允许一次恢复查询
	resyncInFlight bool
}

// outstandingSubscriptionBatch 已发送、等待前端确认的批次
type outstandingSubscriptionBatch struct {
	batchID         uint64
	kind            string
	sentAt          time.Time
	subscriptionIDs []string
}

// webViewSession 一个 WebView 会话代次的订阅与发送状态
type webViewSession struct {
	generation             uint64
	subs                   map[string]*taskSubscription
	trackedIndex           map[int64]map[*taskSubscription]struct{}
	normalOutstanding      *outstandingSubscriptionBatch
	priorityOutstanding    *outstandingSubscriptionBatch
	normalDue              time.Time
	priorityDue            time.Time
	nextBatchID            uint64
	pendingNormalRecords   int
	pendingNormalBytes     int
	pendingPriorityRecords int
	pendingPriorityBytes   int
	normalHighWater        int
	normalBytesHighWater   int
	priorityHighWater      int
	priorityBytesHighWater int
}

// webViewWindow 按窗口身份保留的订阅、统计与终态补取记录（跨会话代次、跨 WebView 重载）
type webViewWindow struct {
	windowID   string
	generation uint64
	session    *webViewSession
	stats      TaskSubscriptionStats
	terminals  []TaskTerminalRecord
	// notifications 当前活跃的父任务摘要/独立任务摘要（按窗口保留，重载恢复用）
	notifications map[int64]TaskSubscriptionRecord
}

// TaskSubscriptionHub 任务订阅与有界发送中心
type TaskSubscriptionHub struct {
	mu      sync.Mutex
	budget  TaskSubscriptionBudget
	source  TaskRuntimeSource
	emitter WailsEventEmitter
	// windows 按窗口身份索引
	windows map[string]*webViewWindow
	// membershipEpoch 页成员失效纪元（每次范围失效递增）
	membershipEpoch uint64
	// known 最近一次观察到的任务记录（判断重复、跨轮次重新激活与过期进度）
	known map[int64]TaskSubscriptionRecord
	// orphanTerminals 尚无窗口登记时的终态摘要（新窗口创建时补齐）
	orphanTerminals []TaskTerminalRecord
	subscriptionSeq uint64
	now             func() time.Time
	wakeCh          chan struct{}
	closeCh         chan struct{}
	closeOnce       sync.Once
	workerWG        sync.WaitGroup
	workerStarted   bool
}

const (
	batchOverheadBytes = 256
	partOverheadBytes  = 160
)

// NewTaskSubscriptionHub 创建订阅中心并启动回收/发送协程
func NewTaskSubscriptionHub(emitter WailsEventEmitter, source TaskRuntimeSource, budget TaskSubscriptionBudget) *TaskSubscriptionHub {
	return newTaskSubscriptionHub(emitter, source, budget, true)
}

func newTaskSubscriptionHub(emitter WailsEventEmitter, source TaskRuntimeSource, budget TaskSubscriptionBudget, startWorker bool) *TaskSubscriptionHub {
	h := &TaskSubscriptionHub{
		budget:          budget.withDefaults(),
		source:          source,
		emitter:         emitter,
		windows:         make(map[string]*webViewWindow),
		known:           make(map[int64]TaskSubscriptionRecord),
		subscriptionSeq: 0,
		wakeCh:          make(chan struct{}, 1),
		closeCh:         make(chan struct{}),
	}
	if startWorker {
		h.workerStarted = true
		h.workerWG.Add(1)
		go h.worker()
	}
	return h
}

// Close 停止订阅中心的后台协程
func (h *TaskSubscriptionHub) Close() {
	h.closeOnce.Do(func() { close(h.closeCh) })
	if h.workerStarted {
		h.workerWG.Wait()
	}
}

func (h *TaskSubscriptionHub) nowTime() time.Time {
	if h.now != nil {
		return h.now()
	}
	return time.Now()
}

// worker 发送/回收协程：只在有批次到期或订阅到期时被唤醒
func (h *TaskSubscriptionHub) worker() {
	defer h.workerWG.Done()
	for {
		h.mu.Lock()
		next := h.nextWakeLocked()
		h.mu.Unlock()
		if next.IsZero() {
			select {
			case <-h.wakeCh:
			case <-h.closeCh:
				return
			}
			continue
		}
		wait := time.Until(next)
		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-timer.C:
			case <-h.wakeCh:
				if !timer.Stop() {
					<-timer.C
				}
				continue
			case <-h.closeCh:
				if !timer.Stop() {
					<-timer.C
				}
				return
			}
		}
		h.mu.Lock()
		h.flushLocked(h.nowTime())
		h.mu.Unlock()
	}
}

// nextWakeLocked 下一个到期时刻（批次发送或订阅回收）
func (h *TaskSubscriptionHub) nextWakeLocked() time.Time {
	var next time.Time
	consider := func(t time.Time) {
		if t.IsZero() {
			return
		}
		if next.IsZero() || t.Before(next) {
			next = t
		}
	}
	for _, window := range h.windows {
		session := window.session
		if session == nil {
			continue
		}
		if session.normalOutstanding == nil {
			consider(session.normalDue)
		}
		if session.priorityOutstanding == nil {
			consider(session.priorityDue)
		}
		for _, sub := range session.subs {
			consider(sub.expiresAt)
		}
	}
	return next
}

func (h *TaskSubscriptionHub) kickWorkerLocked() {
	if !h.workerStarted {
		return
	}
	select {
	case h.wakeCh <- struct{}{}:
	default:
	}
}

// Register 登记一个订阅（创建/替换窗口会话代次；新代次使旧代次订阅与待发批次失效）
func (h *TaskSubscriptionHub) Register(req *TaskSubscriptionRegisterRequest) (*TaskSubscriptionRegisterResult, error) {
	if req == nil || req.WindowID == "" {
		return nil, errors.New("任务订阅登记缺少窗口身份")
	}
	now := h.nowTime()
	h.mu.Lock()
	defer h.mu.Unlock()
	h.purgeExpiredLocked(now)
	window, session, err := h.ensureSessionLocked(req.WindowID, req.SessionGeneration)
	if err != nil {
		return nil, err
	}
	subID := req.SubscriptionID
	if subID == "" {
		h.subscriptionSeq++
		subID = fmt.Sprintf("task-sub-%d", h.subscriptionSeq)
	}
	seq := uint64(0)
	if existing, ok := session.subs[subID]; ok {
		seq = existing.seq
		h.removeSubscriptionLocked(session, existing)
	}
	sub := &taskSubscription{
		id:              subID,
		windowID:        window.windowID,
		generation:      session.generation,
		scope:           req.Scope,
		trackAll:        req.TrackAll,
		seq:             seq,
		expiresAt:       now.Add(h.budget.SubscriptionTTL),
		pendingNormal:   make(map[int64]pendingSubscriptionRecord),
		pendingPriority: make(map[int64]pendingSubscriptionRecord),
	}
	session.subs[subID] = sub
	result := &TaskSubscriptionRegisterResult{
		WindowID:          window.windowID,
		SessionGeneration: session.generation,
		SubscriptionID:    subID,
		Scope:             req.Scope,
		Seq:               seq,
		MembershipVersion: h.membershipEpoch,
	}
	if len(req.TaskIDs) > 0 {
		ids := uniqueSortedIDs(req.TaskIDs)
		h.bindTrackedLocked(session, sub, ids)
		result.TrackedIDs = ids
		result.CatchUp = h.catchUpRecordsLocked(sub, ids)
	}
	h.kickWorkerLocked()
	return result, nil
}

// Narrow 在分页查询返回后按稳定任务 ID 收窄订阅。若查询期间命中成员失效，返回
// PageInvalidated=true 且不提交收窄，调用方应重新读取页面后再调用。
func (h *TaskSubscriptionHub) Narrow(req *TaskSubscriptionNarrowRequest) (*TaskSubscriptionNarrowResult, error) {
	if req == nil {
		return nil, errors.New("任务订阅收窄请求为空")
	}
	now := h.nowTime()
	h.mu.Lock()
	defer h.mu.Unlock()
	h.purgeExpiredLocked(now)
	window, session, err := h.ensureSessionLocked(req.WindowID, req.SessionGeneration)
	if err != nil {
		return nil, err
	}
	sub, ok := session.subs[req.SubscriptionID]
	if !ok {
		return nil, ErrTaskSubscriptionNotFound
	}
	result := &TaskSubscriptionNarrowResult{
		SubscriptionID:    sub.id,
		Seq:               sub.seq,
		MembershipVersion: h.membershipEpoch,
	}
	if sub.scopeEpoch > sub.notifiedScopeEpoch {
		sub.notifiedScopeEpoch = sub.scopeEpoch
		sub.noticeScheduled = false
		sub.resyncInFlight = false
		h.clearSubscriptionPendingLocked(session, sub)
		h.unbindTrackedLocked(session, sub)
		result.PageInvalidated = true
		h.extendExpiryLocked(sub, now)
		return result, nil
	}
	ids := uniqueSortedIDs(req.TaskIDs)
	h.clearSubscriptionPendingLocked(session, sub)
	h.unbindTrackedLocked(session, sub)
	h.bindTrackedLocked(session, sub, ids)
	sub.notifiedScopeEpoch = sub.scopeEpoch
	sub.noticeScheduled = false
	sub.resyncPending = false
	sub.resyncInFlight = false
	h.extendExpiryLocked(sub, now)
	result.Seq = sub.seq
	result.TrackedIDs = ids
	result.CatchUp = h.catchUpRecordsLocked(sub, ids)
	_ = window
	return result, nil
}

// Renew 批量续期当前持有的订阅；仅在有效期内、同代次的订阅可续期，已失效订阅需重新登记。
// 未确认批次超过容忍时间的订阅在该响应中标记需重新同步（并释放旧批次占位）。
func (h *TaskSubscriptionHub) Renew(req *TaskSubscriptionRenewRequest) (*TaskSubscriptionRenewResult, error) {
	if req == nil {
		return nil, errors.New("任务订阅续期请求为空")
	}
	now := h.nowTime()
	h.mu.Lock()
	defer h.mu.Unlock()
	h.purgeExpiredLocked(now)
	window, session, err := h.ensureSessionLocked(req.WindowID, req.SessionGeneration)
	if err != nil {
		return nil, err
	}
	_ = window
	h.releaseStaleBatchesLocked(session, now)
	result := &TaskSubscriptionRenewResult{
		WindowID:          window.windowID,
		SessionGeneration: session.generation,
		Sequences:         make(map[string]uint64),
	}
	seen := make(map[string]struct{}, len(req.SubscriptionIDs))
	for _, id := range req.SubscriptionIDs {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		sub, ok := session.subs[id]
		if !ok {
			result.Expired = append(result.Expired, id)
			continue
		}
		h.extendExpiryLocked(sub, now)
		result.Renewed = append(result.Renewed, id)
		result.Sequences[id] = sub.seq
		if sub.resyncPending {
			sub.resyncPending = false
			h.clearSubscriptionPendingLocked(session, sub)
			result.ResyncSubscriptionIDs = append(result.ResyncSubscriptionIDs, id)
		}
	}
	h.kickWorkerLocked()
	return result, nil
}

// Ack 确认某批次已应用；清除对应通道的未确认占位并继续发送累计的下一批
func (h *TaskSubscriptionHub) Ack(req *TaskSubscriptionAckRequest) (*TaskSubscriptionAckResult, error) {
	if req == nil {
		return nil, errors.New("任务订阅确认请求为空")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.purgeExpiredLocked(h.nowTime())
	_, session, err := h.ensureSessionLocked(req.WindowID, req.SessionGeneration)
	if err != nil {
		return nil, err
	}
	result := &TaskSubscriptionAckResult{}
	if session.normalOutstanding != nil && session.normalOutstanding.batchID == req.BatchID {
		session.normalOutstanding = nil
		result.Acked = true
		result.BatchKind = TaskSubscriptionBatchNormal
		h.scheduleNormalLocked(session)
	}
	if session.priorityOutstanding != nil && session.priorityOutstanding.batchID == req.BatchID {
		session.priorityOutstanding = nil
		result.Acked = true
		result.BatchKind = TaskSubscriptionBatchPriority
		h.schedulePriorityLocked(session)
	}
	return result, nil
}

// Unregister 注销订阅（IDs 为空表示该会话全部订阅）
func (h *TaskSubscriptionHub) Unregister(req *TaskSubscriptionUnregisterRequest) (*TaskSubscriptionUnregisterResult, error) {
	if req == nil {
		return nil, errors.New("任务订阅注销请求为空")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	_, session, err := h.ensureSessionLocked(req.WindowID, req.SessionGeneration)
	if err != nil {
		return nil, err
	}
	result := &TaskSubscriptionUnregisterResult{}
	if len(req.SubscriptionIDs) == 0 {
		ids := make([]string, 0, len(session.subs))
		for id := range session.subs {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			h.removeSubscriptionLocked(session, session.subs[id])
			result.Unregistered = append(result.Unregistered, id)
		}
	} else {
		seen := make(map[string]struct{}, len(req.SubscriptionIDs))
		for _, id := range req.SubscriptionIDs {
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			if sub, ok := session.subs[id]; ok {
				h.removeSubscriptionLocked(session, sub)
				result.Unregistered = append(result.Unregistered, id)
			}
		}
	}
	if len(session.subs) == 0 {
		session.normalOutstanding = nil
		session.priorityOutstanding = nil
		session.normalDue = time.Time{}
		session.priorityDue = time.Time{}
	}
	return result, nil
}

// Invalidate 声明一个范围可能发生页成员变化（查询条件/排序/筛选/创建/删除等）。命中的订阅
// 合并登记一次页面失效通知，并清除已收窄跟踪，等待前端刷新后重新收窄。返回命中订阅数。
func (h *TaskSubscriptionHub) Invalidate(scope TaskSubscriptionScope) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.invalidateScopeLocked(scope)
}

// invalidateScopeLocked 范围失效内部实现（调用方持锁）
func (h *TaskSubscriptionHub) invalidateScopeLocked(scope TaskSubscriptionScope) int {
	return h.invalidateScopeFilteredLocked(scope, false)
}

// invalidateStatusFilteredScopeLocked 仅失效查询条件含状态筛选的订阅（调用方持锁）：
// 运行态状态迁移可能改变按状态筛选页的成员，未筛状态的页继续按任务 ID 增量更新。
func (h *TaskSubscriptionHub) invalidateStatusFilteredScopeLocked(scope TaskSubscriptionScope) int {
	return h.invalidateScopeFilteredLocked(scope, true)
}

// invalidateScopeFilteredLocked 范围失效内部实现（调用方持锁）；statusFilteredOnly 为真时
// 只命中声明了状态筛选的订阅。
func (h *TaskSubscriptionHub) invalidateScopeFilteredLocked(scope TaskSubscriptionScope, statusFilteredOnly bool) int {
	type affectedSub struct {
		window  *webViewWindow
		session *webViewSession
		sub     *taskSubscription
	}
	matched := make([]affectedSub, 0)
	for _, window := range h.windows {
		session := window.session
		if session == nil {
			continue
		}
		for _, sub := range session.subs {
			if !scope.matches(sub.scope) {
				continue
			}
			if statusFilteredOnly && !sub.scope.StatusFiltered {
				continue
			}
			matched = append(matched, affectedSub{window: window, session: session, sub: sub})
		}
	}
	if statusFilteredOnly && len(matched) == 0 {
		return 0
	}
	h.membershipEpoch++
	for _, m := range matched {
		m.window.stats.PageInvalidationCount++
		m.sub.scopeEpoch++
		m.sub.resyncPending = false
		m.sub.resyncInFlight = false
		h.clearSubscriptionPendingLocked(m.session, m.sub)
		h.unbindTrackedLocked(m.session, m.sub)
		if m.sub.scopeEpoch > m.sub.notifiedScopeEpoch && !m.sub.noticeScheduled {
			m.sub.noticeScheduled = true
			h.schedulePriorityLocked(m.session)
		}
	}
	h.kickWorkerLocked()
	return len(matched)
}

// invalidateRuntimeStatusMembershipLocked 运行态状态迁移可能改变按状态筛选页的成员：
// 按任务所在页范围（根任务页或所属父任务的子页）声明状态筛选订阅失效（调用方持锁）。
func (h *TaskSubscriptionHub) invalidateRuntimeStatusMembershipLocked(record TaskSubscriptionRecord) {
	if record.Parent {
		h.invalidateStatusFilteredScopeLocked(TaskSubscriptionScope{Kind: TaskSubscriptionScopeParentSummaries})
		if record.ParentID > 0 {
			h.invalidateStatusFilteredScopeLocked(TaskSubscriptionScope{Kind: TaskSubscriptionScopeChildrenPage, ParentID: record.ParentID})
		}
		return
	}
	if record.ParentID > 0 {
		h.invalidateStatusFilteredScopeLocked(TaskSubscriptionScope{Kind: TaskSubscriptionScopeChildrenPage, ParentID: record.ParentID})
		return
	}
	h.invalidateStatusFilteredScopeLocked(TaskSubscriptionScope{Kind: TaskSubscriptionScopeParentSummaries})
}

// BeginResync 申请开始一次范围恢复查询；同一订阅同时只允许一次，已在进行返回 Started=false
func (h *TaskSubscriptionHub) BeginResync(req *TaskSubscriptionResyncRequest) (*TaskSubscriptionResyncResult, error) {
	if req == nil {
		return nil, errors.New("任务订阅恢复请求为空")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.purgeExpiredLocked(h.nowTime())
	_, session, err := h.ensureSessionLocked(req.WindowID, req.SessionGeneration)
	if err != nil {
		return nil, err
	}
	sub, ok := session.subs[req.SubscriptionID]
	if !ok {
		return nil, ErrTaskSubscriptionNotFound
	}
	result := &TaskSubscriptionResyncResult{Seq: sub.seq, MembershipVersion: h.membershipEpoch}
	if sub.resyncInFlight {
		return result, nil
	}
	sub.resyncInFlight = true
	result.Started = true
	return result, nil
}

// AbortResync 放弃一次恢复查询（查询失败时释放同范围占位，允许重新发起）
func (h *TaskSubscriptionHub) AbortResync(req *TaskSubscriptionResyncRequest) error {
	if req == nil {
		return errors.New("任务订阅恢复请求为空")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	_, session, err := h.ensureSessionLocked(req.WindowID, req.SessionGeneration)
	if err != nil {
		return err
	}
	sub, ok := session.subs[req.SubscriptionID]
	if !ok {
		return ErrTaskSubscriptionNotFound
	}
	sub.resyncInFlight = false
	return nil
}

// ListTerminalRecovery 返回指定窗口最近的终态摘要（只读、不消耗；窗口不存在时返回孤儿记录）
func (h *TaskSubscriptionHub) ListTerminalRecovery(windowID string) *TaskTerminalRecoveryResult {
	now := h.nowTime()
	h.mu.Lock()
	defer h.mu.Unlock()
	h.purgeTerminalsLocked(now)
	result := &TaskTerminalRecoveryResult{WindowID: windowID, Records: []TaskTerminalRecord{}}
	if window, ok := h.windows[windowID]; ok {
		result.Records = append(result.Records, window.terminals...)
		return result
	}
	result.Records = append(result.Records, h.orphanTerminals...)
	return result
}

// NotificationRecovery 返回指定窗口保留的任务通知摘要（活动父任务/独立任务）与终态留档。
// 终态记录带 ReminderAcknowledged，供重载后跳过已展示提醒；本查询只读，不消耗记录。
func (h *TaskSubscriptionHub) NotificationRecovery(windowID string) *TaskNotificationRecoveryResult {
	now := h.nowTime()
	h.mu.Lock()
	defer h.mu.Unlock()
	h.purgeTerminalsLocked(now)
	result := &TaskNotificationRecoveryResult{
		WindowID:  windowID,
		Active:    []TaskSubscriptionRecord{},
		Terminals: []TaskTerminalRecord{},
	}
	if window, ok := h.windows[windowID]; ok {
		ids := make([]int64, 0, len(window.notifications))
		for id := range window.notifications {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		for _, id := range ids {
			result.Active = append(result.Active, window.notifications[id])
		}
		for _, terminal := range window.terminals {
			if terminal.Parent || terminal.ParentID == 0 {
				result.Terminals = append(result.Terminals, terminal)
			}
		}
		return result
	}
	for _, terminal := range h.orphanTerminals {
		if terminal.Parent || terminal.ParentID == 0 {
			result.Terminals = append(result.Terminals, terminal)
		}
	}
	return result
}

// AcknowledgeReminder 标记某窗口某执行轮次的终态提醒已在前端应用通知状态并完成去重。
// 记录保留用于历史通知恢复，但不再触发提醒。
func (h *TaskSubscriptionHub) AcknowledgeReminder(req *TaskNotificationReminderAckRequest) bool {
	if req == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.purgeTerminalsLocked(h.nowTime())
	window, ok := h.windows[req.WindowID]
	if !ok {
		return false
	}
	for i := range window.terminals {
		record := &window.terminals[i]
		if record.TaskID == req.TaskID && record.Parent == req.Parent && record.Round == req.Round {
			record.ReminderAcknowledged = true
			return true
		}
	}
	return false
}

// RemoveTerminalNotification 同步终态通知删除到窗口恢复记录；对应通知中心原 remove 入口。
func (h *TaskSubscriptionHub) RemoveTerminalNotification(req *TaskNotificationRemovalRequest) bool {
	if req == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.purgeTerminalsLocked(h.nowTime())
	window, ok := h.windows[req.WindowID]
	if !ok {
		return false
	}
	kept := window.terminals[:0]
	removed := false
	for _, record := range window.terminals {
		if record.TaskID == req.TaskID && record.Parent == req.Parent && record.Round == req.Round {
			removed = true
			continue
		}
		kept = append(kept, record)
	}
	window.terminals = kept
	return removed
}

// Stats 读取指定窗口的发送统计
func (h *TaskSubscriptionHub) Stats(windowID string) TaskSubscriptionStats {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.nowTime()
	if window, ok := h.windows[windowID]; ok {
		stats := window.stats
		stats.WindowID = window.windowID
		stats.SessionGeneration = window.generation
		if window.session != nil {
			stats.Subscriptions = len(window.session.subs)
			if window.session.normalOutstanding != nil {
				age := now.Sub(window.session.normalOutstanding.sentAt).Milliseconds()
				if age > stats.UnackedAgeMs {
					stats.UnackedAgeMs = age
				}
			}
			if window.session.priorityOutstanding != nil {
				age := now.Sub(window.session.priorityOutstanding.sentAt).Milliseconds()
				if age > stats.UnackedAgeMs {
					stats.UnackedAgeMs = age
				}
			}
		}
		if reporter, ok := h.source.(interface{ ParentSummaryRebuilds() uint64 }); ok {
			stats.ParentSummaryRebuilds = reporter.ParentSummaryRebuilds()
		}
		return stats
	}
	stats := TaskSubscriptionStats{WindowID: windowID}
	if reporter, ok := h.source.(interface{ ParentSummaryRebuilds() uint64 }); ok {
		stats.ParentSummaryRebuilds = reporter.ParentSummaryRebuilds()
	}
	return stats
}

// ==== 发布入口（由有界事件推送器在原始事件确认时调用） ====

// PublishState 发布一次状态确认（子任务/独立任务或父任务）；从运行时权威读取版本/轮次，
// 事件参数仅作为任务已不在内存时的兜底
func (h *TaskSubscriptionHub) PublishState(taskID int64, isParent bool, name string, state TaskState) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.purgeExpiredLocked(h.nowTime())
	rt, ok := h.source.RuntimeSnapshot(taskID)
	if !ok {
		if removed, hasRemoved := h.source.RemovedRuntime(taskID); hasRemoved {
			rt = removed
			rt.State = state
			if rt.TaskName == "" {
				rt.TaskName = name
			}
		} else if prev, hasPrev := h.known[taskID]; hasPrev {
			rt = TaskRuntime{
				ID:       taskID,
				ParentID: prev.ParentID,
				IsParent: isParent,
				TaskName: prev.TaskName,
				TaskType: prev.TaskType,
				State:    state,
				Total:    prev.Total,
				Finished: prev.Finished,
				Version:  prev.Version + 1,
				Round:    prev.Round,
			}
			if name != "" {
				rt.TaskName = name
			}
		} else {
			rt = TaskRuntime{ID: taskID, IsParent: isParent, TaskName: name, State: state}
		}
	}
	h.publishRuntimeLocked(rt, false, h.nowTime())
}

// PublishProgress 发布一次进度确认（管理器已按进度变化递增版本）
func (h *TaskSubscriptionHub) PublishProgress(taskID int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.nowTime()
	h.purgeExpiredLocked(now)
	rt, ok := h.source.RuntimeSnapshot(taskID)
	if !ok {
		return
	}
	h.publishRuntimeLocked(rt, false, now)
}

// PublishParentProgress 发布一次父任务进度确认
func (h *TaskSubscriptionHub) PublishParentProgress(taskID int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.nowTime()
	h.purgeExpiredLocked(now)
	rt, ok := h.source.RuntimeSnapshot(taskID)
	if !ok {
		return
	}
	h.publishRuntimeLocked(rt, false, now)
}

// PublishProgressBatch 发布一批进度确认（同一窗口内逐任务处理，批内消息仍按合并规则压缩）
func (h *TaskSubscriptionHub) PublishProgressBatch(ids []int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.nowTime()
	h.purgeExpiredLocked(now)
	for _, id := range ids {
		rt, ok := h.source.RuntimeSnapshot(id)
		if !ok {
			continue
		}
		h.publishRuntimeLocked(rt, false, now)
	}
}

// PublishRemove 发布任务/父任务移除（移除记录关联执行轮次；页范围随之失效，通知范围收到移除）
func (h *TaskSubscriptionHub) PublishRemove(taskIDs []int64, isParent bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.nowTime()
	h.purgeExpiredLocked(now)
	for _, id := range taskIDs {
		rt, ok := h.source.RemovedRuntime(id)
		if !ok {
			if prev, hasPrev := h.known[id]; hasPrev {
				rt = TaskRuntime{
					ID:       id,
					ParentID: prev.ParentID,
					IsParent: prev.Parent || isParent,
					TaskName: prev.TaskName,
					TaskType: prev.TaskType,
					State:    TaskState(prev.Status),
					Total:    prev.Total,
					Finished: prev.Finished,
					Version:  prev.Version + 1,
					Round:    prev.Round,
				}
			} else {
				rt = TaskRuntime{ID: id, IsParent: isParent, State: TaskStateFailed, Version: 1}
			}
		}
		h.publishRemovalLocked(rt, now)
	}
}

// ==== 内部发布与路由 ====

func (h *TaskSubscriptionHub) publishRuntimeLocked(rt TaskRuntime, removed bool, now time.Time) {
	record := recordFromRuntime(rt, removed)
	prev, hadPrev := h.known[record.ID]
	if hadPrev {
		if record.Round < prev.Round {
			return
		}
		if record.Round == prev.Round {
			if record.Version < prev.Version {
				return
			}
			if record.Version == prev.Version &&
				record.Status == prev.Status && record.Total == prev.Total &&
				record.Finished == prev.Finished && record.TaskName == prev.TaskName {
				return
			}
		}
	}
	urgent := recordUrgent(record)
	if hadPrev && isTerminalState(TaskState(prev.Status)) && record.Round != prev.Round {
		urgent = true
	}
	// 状态或执行轮次变化会改变按状态筛选页的成员：先在这些页范围声明失效（清跟踪、发页失效
	// 通知），未筛状态的页继续按任务 ID 接收本次记录。
	stateMembershipChanged := !hadPrev || prev.Status != record.Status || prev.Round != record.Round
	h.known[record.ID] = record
	h.recordTerminalLocked(record, now)
	h.updateNotificationSummariesLocked(record)
	if stateMembershipChanged {
		h.invalidateRuntimeStatusMembershipLocked(record)
	}

	for _, window := range h.sortedWindowsLocked() {
		session := window.session
		if session == nil {
			continue
		}
		window.stats.EventCount++
		matched := make(map[*taskSubscription]struct{})
		for sub := range session.trackedIndex[record.ID] {
			if subscriptionAcceptsRecord(sub, record) {
				matched[sub] = struct{}{}
			}
		}
		for _, sub := range session.subs {
			if !sub.trackAll || !subscriptionAcceptsRecord(sub, record) {
				continue
			}
			if !trackAllMatchesScope(sub, record) {
				continue
			}
			matched[sub] = struct{}{}
		}
		for sub := range matched {
			if urgent {
				h.enqueueRecordLocked(window, session, sub, record, true)
			} else {
				h.enqueueRecordLocked(window, session, sub, record, false)
			}
		}
	}
}

func (h *TaskSubscriptionHub) publishRemovalLocked(rt TaskRuntime, now time.Time) {
	record := recordFromRuntime(rt, true)
	if prev, ok := h.known[record.ID]; ok && prev.Round > record.Round {
		// 旧轮次的迟到移除不得移除已进入新轮次的任务
		return
	}
	// 页成员可能变化：按移除对象自动失效相关页范围
	if record.Parent {
		h.invalidateScopeLocked(TaskSubscriptionScope{Kind: TaskSubscriptionScopeChildrenPage, ParentID: record.ID})
		h.invalidateScopeLocked(TaskSubscriptionScope{Kind: TaskSubscriptionScopeParentSummaries})
	} else if record.ParentID == 0 {
		h.invalidateScopeLocked(TaskSubscriptionScope{Kind: TaskSubscriptionScopeParentSummaries})
	} else {
		h.invalidateScopeLocked(TaskSubscriptionScope{Kind: TaskSubscriptionScopeChildrenPage, ParentID: record.ParentID})
	}
	if known, ok := h.known[record.ID]; ok && known.Round > record.Round {
		return
	}
	if record.Parent || record.ParentID == 0 {
		h.removeNotificationSummaryLocked(record.ID)
	}
	h.recordTerminalLocked(record, now)
	for _, window := range h.sortedWindowsLocked() {
		session := window.session
		if session == nil {
			continue
		}
		window.stats.EventCount++
		// 通知范围（父任务摘要与独立任务）接收移除记录；页范围已按上面失效并等待刷新
		for _, sub := range session.subs {
			if sub.scope.Kind != TaskSubscriptionScopeNotification {
				continue
			}
			if !(record.Parent || record.ParentID == 0) {
				continue
			}
			if !sub.trackAll {
				if _, ok := session.trackedIndex[record.ID]; !ok {
					continue
				}
				if _, ok := sub.tracked[record.ID]; !ok {
					continue
				}
			}
			h.enqueueRecordLocked(window, session, sub, record, true)
		}
	}
	delete(h.known, record.ID)
}

// recordUrgent 终态与等待确认属于优先处理的小载荷状态
func recordUrgent(record TaskSubscriptionRecord) bool {
	state := TaskState(record.Status)
	return isTerminalState(state) || state == TaskStateWaitingForInput
}

func subscriptionAcceptsRecord(sub *taskSubscription, record TaskSubscriptionRecord) bool {
	switch sub.scope.Kind {
	case TaskSubscriptionScopeChildrenPage:
		return !record.Parent && (sub.scope.ParentID == 0 || record.ParentID == sub.scope.ParentID)
	case TaskSubscriptionScopeParentSummaries, TaskSubscriptionScopeNotification:
		return record.Parent || record.ParentID == 0
	default:
		return true
	}
}

func trackAllMatchesScope(sub *taskSubscription, record TaskSubscriptionRecord) bool {
	switch sub.scope.Kind {
	case TaskSubscriptionScopeChildrenPage:
		return sub.scope.ParentID == 0 || record.ParentID == sub.scope.ParentID
	case TaskSubscriptionScopeParentSummaries:
		if sub.scope.ParentID != 0 && record.Parent && record.ID != sub.scope.ParentID {
			return false
		}
		return true
	default:
		return true
	}
}

func recordFromRuntime(rt TaskRuntime, removed bool) TaskSubscriptionRecord {
	return TaskSubscriptionRecord{
		ID:       rt.ID,
		ParentID: rt.ParentID,
		Parent:   rt.IsParent,
		TaskName: rt.TaskName,
		TaskType: rt.TaskType,
		Status:   int(rt.State),
		Total:    rt.Total,
		Finished: rt.Finished,
		Version:  rt.Version,
		Round:    rt.Round,
		Removed:  removed,
	}
}

// enqueueRecordLocked 按任务 ID 合并到订阅的普通/优先待发集合，并执行待发上限与调度
func (h *TaskSubscriptionHub) enqueueRecordLocked(window *webViewWindow, session *webViewSession, sub *taskSubscription, record TaskSubscriptionRecord, priority bool) {
	if sub.resyncPending {
		return
	}
	if sub.scopeEpoch > sub.notifiedScopeEpoch {
		return
	}
	pending := sub.pendingNormal
	if priority {
		pending = sub.pendingPriority
	}
	if pending == nil {
		if priority {
			pending = make(map[int64]pendingSubscriptionRecord)
			sub.pendingPriority = pending
		} else {
			pending = make(map[int64]pendingSubscriptionRecord)
			sub.pendingNormal = pending
		}
	}
	size := serializedRecordBytes(record)
	if existing, ok := pending[record.ID]; ok {
		if record.Round < existing.record.Round ||
			(record.Round == existing.record.Round && record.Version <= existing.record.Version) {
			return
		}
		oldBytes := existing.bytes
		existing.record = record
		existing.bytes = size
		pending[record.ID] = existing
		if priority {
			session.pendingPriorityBytes += size - oldBytes
		} else {
			session.pendingNormalBytes += size - oldBytes
		}
	} else {
		pending[record.ID] = pendingSubscriptionRecord{record: record, bytes: size}
		if priority {
			session.pendingPriorityRecords++
			session.pendingPriorityBytes += size
		} else {
			session.pendingNormalRecords++
			session.pendingNormalBytes += size
		}
	}
	if priority {
		h.observePriorityHighWaterLocked(window, session)
		if session.pendingPriorityRecords > h.budget.PriorityPendingMaxRecords ||
			session.pendingPriorityBytes > h.budget.PriorityPendingMaxBytes {
			h.collapsePendingLocked(window, session, true)
			return
		}
		h.schedulePriorityLocked(session)
		return
	}
	h.observeNormalHighWaterLocked(window, session)
	if session.pendingNormalRecords > h.budget.NormalPendingMaxRecords ||
		session.pendingNormalBytes > h.budget.NormalPendingMaxBytes {
		h.collapsePendingLocked(window, session, false)
		return
	}
	h.scheduleNormalLocked(session)
}

// 上面的替换分支需要修正字节差值：单独实现以避免旧值写回
func (h *TaskSubscriptionHub) observeNormalHighWaterLocked(window *webViewWindow, session *webViewSession) {
	if session.pendingNormalRecords > window.stats.NormalPendingHighWater {
		window.stats.NormalPendingHighWater = session.pendingNormalRecords
	}
	if session.pendingNormalBytes > window.stats.NormalPendingBytesHighWater {
		window.stats.NormalPendingBytesHighWater = session.pendingNormalBytes
	}
}

func (h *TaskSubscriptionHub) observePriorityHighWaterLocked(window *webViewWindow, session *webViewSession) {
	if session.pendingPriorityRecords > window.stats.PriorityPendingHighWater {
		window.stats.PriorityPendingHighWater = session.pendingPriorityRecords
	}
	if session.pendingPriorityBytes > window.stats.PriorityPendingBytesHighWater {
		window.stats.PriorityPendingBytesHighWater = session.pendingPriorityBytes
	}
}

// collapsePendingLocked 待发超过上限时，把受影响范围的待发记录合并为一次重新同步提示
func (h *TaskSubscriptionHub) collapsePendingLocked(window *webViewWindow, session *webViewSession, priority bool) {
	affected := make([]*taskSubscription, 0)
	for _, sub := range session.subs {
		if priority {
			if len(sub.pendingPriority) > 0 {
				affected = append(affected, sub)
			}
		} else if len(sub.pendingNormal) > 0 {
			affected = append(affected, sub)
		}
	}
	// 按 ID 排序便于稳定测试
	sort.Slice(affected, func(i, j int) bool { return affected[i].id < affected[j].id })
	for _, sub := range affected {
		h.markResyncLocked(window, session, sub)
	}
}

func (h *TaskSubscriptionHub) markResyncLocked(window *webViewWindow, session *webViewSession, sub *taskSubscription) {
	if sub.resyncPending {
		return
	}
	sub.resyncPending = true
	h.clearSubscriptionPendingLocked(session, sub)
	h.unbindTrackedLocked(session, sub)
	window.stats.ResyncCount++
	h.schedulePriorityLocked(session)
}

// ==== 调度与发送 ====

func (h *TaskSubscriptionHub) scheduleNormalLocked(session *webViewSession) {
	if session.normalOutstanding != nil {
		return
	}
	if !h.hasNormalWorkLocked(session) {
		return
	}
	if session.normalDue.IsZero() {
		session.normalDue = h.nowTime().Add(h.budget.NormalDebounce)
		h.kickWorkerLocked()
	}
}

func (h *TaskSubscriptionHub) schedulePriorityLocked(session *webViewSession) {
	if session.priorityOutstanding != nil {
		return
	}
	if !h.hasPriorityWorkLocked(session) {
		return
	}
	if session.priorityDue.IsZero() {
		session.priorityDue = h.nowTime()
		h.kickWorkerLocked()
	}
}

func (h *TaskSubscriptionHub) hasNormalWorkLocked(session *webViewSession) bool {
	for _, sub := range session.subs {
		if len(sub.pendingNormal) > 0 {
			return true
		}
	}
	return false
}

func (h *TaskSubscriptionHub) hasPriorityWorkLocked(session *webViewSession) bool {
	for _, sub := range session.subs {
		if len(sub.pendingPriority) > 0 || sub.resyncPending ||
			(sub.noticeScheduled && sub.scopeEpoch > sub.notifiedScopeEpoch) ||
			sub.scopeEpoch > sub.notifiedScopeEpoch {
			return true
		}
	}
	return false
}

// releaseStaleBatchesLocked 未确认批次超过容忍时间：释放占位并标记受影响订阅重新同步
func (h *TaskSubscriptionHub) releaseStaleBatchesLocked(session *webViewSession, now time.Time) {
	release := func(outstanding **outstandingSubscriptionBatch) {
		batch := *outstanding
		if batch == nil || now.Sub(batch.sentAt) < h.budget.UnackedResyncAfter {
			return
		}
		*outstanding = nil
		for _, id := range batch.subscriptionIDs {
			sub, ok := session.subs[id]
			if !ok {
				continue
			}
			sub.resyncPending = true
			h.clearSubscriptionPendingLocked(session, sub)
			h.unbindTrackedLocked(session, sub)
			if window := h.windowBySessionLocked(session); window != nil {
				window.stats.ResyncCount++
			}
		}
		if session.normalOutstanding == nil {
			h.scheduleNormalLocked(session)
		}
		if session.priorityOutstanding == nil {
			h.schedulePriorityLocked(session)
		}
	}
	release(&session.normalOutstanding)
	release(&session.priorityOutstanding)
}

func (h *TaskSubscriptionHub) windowBySessionLocked(session *webViewSession) *webViewWindow {
	for _, window := range h.windows {
		if window.session == session {
			return window
		}
	}
	return nil
}

// flushLocked 处理所有到期的普通/优先批次（优先批次先进入 Wails）
func (h *TaskSubscriptionHub) flushLocked(now time.Time) {
	h.purgeExpiredLocked(now)
	for _, window := range h.sortedWindowsLocked() {
		session := window.session
		if session == nil {
			continue
		}
		for _, kind := range []string{TaskSubscriptionBatchPriority, TaskSubscriptionBatchNormal} {
			h.flushSessionClassLocked(window, session, kind, now)
		}
	}
}

func (h *TaskSubscriptionHub) flushSessionClassLocked(window *webViewWindow, session *webViewSession, kind string, now time.Time) {
	priority := kind == TaskSubscriptionBatchPriority
	outstanding := session.priorityOutstanding
	due := session.priorityDue
	if !priority {
		outstanding = session.normalOutstanding
		due = session.normalDue
	}
	if outstanding != nil {
		return
	}
	if due.IsZero() || now.Before(due) {
		return
	}
	for attempt := 0; attempt < 2; attempt++ {
		batch, oversize := h.buildBatchLocked(window, session, kind, now)
		if batch != nil {
			h.emitBatchLocked(batch)
			return
		}
		if !oversize {
			break
		}
		if priority {
			h.collapsePendingLocked(window, session, true)
		} else {
			h.collapsePendingLocked(window, session, false)
		}
		if priority {
			if !h.hasPriorityWorkLocked(session) {
				break
			}
		} else if !h.hasNormalWorkLocked(session) {
			break
		}
	}
	// 没有可发送内容或本轮折叠后仍需等待下一轮调度
	if priority {
		if session.priorityOutstanding == nil && !h.hasPriorityWorkLocked(session) {
			session.priorityDue = time.Time{}
		}
	} else if session.normalOutstanding == nil && !h.hasNormalWorkLocked(session) {
		session.normalDue = time.Time{}
	}
}

func (h *TaskSubscriptionHub) emitBatchLocked(batch *TaskSubscriptionBatch) {
	if h.emitter == nil {
		return
	}
	h.emitter.Emit("task-subscription-events", batch)
}

// plannedSubscriptionRecord 选入批次的待发记录
type plannedSubscriptionRecord struct {
	key     int64
	pending pendingSubscriptionRecord
}

type plannedSubscriptionPart struct {
	sub             *taskSubscription
	records         []plannedSubscriptionRecord
	resync          bool
	pageInvalidated bool
}

// buildBatchLocked 按作用域公平拆分构建一个批次（选记录→精确序列化字节裁剪→提交滑动窗口）
func (h *TaskSubscriptionHub) buildBatchLocked(window *webViewWindow, session *webViewSession, kind string, now time.Time) (*TaskSubscriptionBatch, bool) {
	priority := kind == TaskSubscriptionBatchPriority
	maxRecords := h.budget.NormalBatchMaxRecords
	maxBytes := h.budget.NormalBatchMaxBytes
	if priority {
		maxRecords = h.budget.PriorityBatchMaxRecords
		maxBytes = h.budget.PriorityBatchMaxBytes
	}
	subs := h.sortedSubsLocked(session)
	plans := make([]*plannedSubscriptionPart, 0)
	planBySub := make(map[*taskSubscription]*plannedSubscriptionPart)
	usedBytes := batchOverheadBytes
	units := 0
	if priority {
		for _, sub := range subs {
			if units >= maxRecords {
				break
			}
			pageInvalidated := sub.scopeEpoch > sub.notifiedScopeEpoch
			if !sub.resyncPending && !pageInvalidated {
				continue
			}
			overhead := partOverheadBytes + len(sub.id)
			if usedBytes+overhead > maxBytes && len(plans) > 0 {
				continue
			}
			plan := &plannedSubscriptionPart{sub: sub, resync: sub.resyncPending, pageInvalidated: pageInvalidated}
			plans = append(plans, plan)
			planBySub[sub] = plan
			units++
			usedBytes += overhead
		}
	}
	type cursor struct {
		plan    *plannedSubscriptionPart
		sub     *taskSubscription
		pending map[int64]pendingSubscriptionRecord
		keys    []int64
		index   int
	}
	cursors := make([]*cursor, 0)
	for _, sub := range subs {
		if _, exists := planBySub[sub]; exists {
			continue
		}
		pending := sub.pendingNormal
		if priority {
			pending = sub.pendingPriority
		}
		if len(pending) == 0 {
			continue
		}
		keys := make([]int64, 0, len(pending))
		for key := range pending {
			keys = append(keys, key)
		}
		sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
		cursors = append(cursors, &cursor{
			plan:    &plannedSubscriptionPart{sub: sub},
			sub:     sub,
			pending: pending,
			keys:    keys,
		})
	}
	oversize := false
	if len(cursors) > 0 {
		for progress := true; progress && units < maxRecords; {
			progress = false
			for _, cur := range cursors {
				if cur.index >= len(cur.keys) || units >= maxRecords {
					continue
				}
				key := cur.keys[cur.index]
				pending := cur.pending[key]
				overhead := 0
				if len(cur.plan.records) == 0 {
					overhead = partOverheadBytes + len(cur.sub.id)
					if batchOverheadBytes+overhead+pending.bytes > maxBytes {
						oversize = true
						cur.index = len(cur.keys)
						continue
					}
				}
				if usedBytes+overhead+pending.bytes > maxBytes {
					continue
				}
				cur.plan.records = append(cur.plan.records, plannedSubscriptionRecord{key: key, pending: pending})
				cur.index++
				units++
				usedBytes += overhead + pending.bytes
				progress = true
			}
		}
		for _, cur := range cursors {
			if len(cur.plan.records) > 0 {
				plans = append(plans, cur.plan)
			}
		}
	}
	if len(plans) == 0 {
		return nil, oversize
	}
	makeBatch := func(parts []*plannedSubscriptionPart) (*TaskSubscriptionBatch, []byte) {
		batch := &TaskSubscriptionBatch{
			WindowID:          window.windowID,
			SessionGeneration: session.generation,
			BatchID:           session.nextBatchID + 1,
			BatchKind:         kind,
			SentAtMillis:      now.UnixMilli(),
		}
		for _, plan := range parts {
			part := TaskSubscriptionPart{
				SubscriptionID:  plan.sub.id,
				Seq:             plan.sub.seq + 1,
				Resync:          plan.resync,
				PageInvalidated: plan.pageInvalidated,
			}
			for _, record := range plan.records {
				part.Records = append(part.Records, record.pending.record)
			}
			batch.Parts = append(batch.Parts, part)
		}
		raw, _ := json.Marshal(batch)
		return batch, raw
	}
	batch, raw := makeBatch(plans)
	for len(raw) > maxBytes && len(plans) > 0 {
		trimmed := false
		for i := len(plans) - 1; i >= 0; i-- {
			if len(plans[i].records) > 0 {
				plans[i].records = plans[i].records[:len(plans[i].records)-1]
				if len(plans[i].records) == 0 && !plans[i].resync && !plans[i].pageInvalidated {
					plans = append(plans[:i], plans[i+1:]...)
				}
				trimmed = true
				break
			}
		}
		if !trimmed && len(plans) > 0 {
			plans = plans[:len(plans)-1]
		}
		if len(plans) == 0 {
			return nil, true
		}
		batch, raw = makeBatch(plans)
	}
	if len(batch.Parts) == 0 {
		return nil, false
	}

	// 提交：删除已发布记录、更新序号/失效纪元、占用未确认批次
	for _, plan := range plans {
		sub := plan.sub
		sub.seq++
		var pending map[int64]pendingSubscriptionRecord
		if priority {
			pending = sub.pendingPriority
		} else {
			pending = sub.pendingNormal
		}
		for _, record := range plan.records {
			if _, exists := pending[record.key]; !exists {
				continue
			}
			delete(pending, record.key)
			if priority {
				session.pendingPriorityRecords--
				session.pendingPriorityBytes -= record.pending.bytes
			} else {
				session.pendingNormalRecords--
				session.pendingNormalBytes -= record.pending.bytes
			}
		}
		if plan.pageInvalidated {
			sub.notifiedScopeEpoch = sub.scopeEpoch
			sub.noticeScheduled = false
		}
		if plan.resync {
			sub.resyncPending = false
		}
	}
	batch.BatchID = session.nextBatchID + 1
	session.nextBatchID++
	outstanding := &outstandingSubscriptionBatch{batchID: batch.BatchID, kind: kind, sentAt: now}
	for _, plan := range plans {
		outstanding.subscriptionIDs = append(outstanding.subscriptionIDs, plan.sub.id)
	}
	if priority {
		session.priorityOutstanding = outstanding
		session.priorityDue = time.Time{}
	} else {
		session.normalOutstanding = outstanding
		session.normalDue = time.Time{}
	}
	window.stats.SerializedBytes += uint64(len(raw))
	return batch, false
}

func (h *TaskSubscriptionHub) sortedWindowsLocked() []*webViewWindow {
	ids := make([]string, 0, len(h.windows))
	for id := range h.windows {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]*webViewWindow, 0, len(ids))
	for _, id := range ids {
		out = append(out, h.windows[id])
	}
	return out
}

func (h *TaskSubscriptionHub) sortedSubsLocked(session *webViewSession) []*taskSubscription {
	ids := make([]string, 0, len(session.subs))
	for id := range session.subs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]*taskSubscription, 0, len(ids))
	for _, id := range ids {
		out = append(out, session.subs[id])
	}
	return out
}

// ==== 会话/订阅内部操作 ====

func (h *TaskSubscriptionHub) ensureSessionLocked(windowID string, generation uint64) (*webViewWindow, *webViewSession, error) {
	window, ok := h.windows[windowID]
	if !ok {
		window = &webViewWindow{
			windowID:      windowID,
			generation:    generation,
			stats:         TaskSubscriptionStats{WindowID: windowID},
			notifications: make(map[int64]TaskSubscriptionRecord),
		}
		window.session = newWebViewSession(generation)
		window.terminals = append(window.terminals, h.orphanTerminals...)
		// 新窗口建立时补入当前仍在运行的父任务/独立任务摘要；终态留档按窗口推进，不跨窗口搬运。
		for id, record := range h.known {
			if (record.Parent || record.ParentID == 0) && !isTerminalState(TaskState(record.Status)) {
				window.notifications[id] = record
			}
		}
		h.windows[windowID] = window
		h.kickWorkerLocked()
		return window, window.session, nil
	}
	if generation < window.generation {
		return nil, nil, ErrStaleTaskSubscriptionSession
	}
	if generation > window.generation {
		// 新代次立即失效上一代的订阅、待发记录与未确认批次
		window.generation = generation
		window.session = newWebViewSession(generation)
	}
	if window.session == nil {
		window.session = newWebViewSession(window.generation)
	}
	return window, window.session, nil
}

func newWebViewSession(generation uint64) *webViewSession {
	return &webViewSession{
		generation:   generation,
		subs:         make(map[string]*taskSubscription),
		trackedIndex: make(map[int64]map[*taskSubscription]struct{}),
	}
}

func (h *TaskSubscriptionHub) removeSubscriptionLocked(session *webViewSession, sub *taskSubscription) {
	h.unbindTrackedLocked(session, sub)
	h.clearSubscriptionPendingLocked(session, sub)
	delete(session.subs, sub.id)
}

func (h *TaskSubscriptionHub) bindTrackedLocked(session *webViewSession, sub *taskSubscription, ids []int64) {
	if sub.tracked == nil {
		sub.tracked = make(map[int64]struct{}, len(ids))
	}
	for _, id := range ids {
		sub.tracked[id] = struct{}{}
		set := session.trackedIndex[id]
		if set == nil {
			set = make(map[*taskSubscription]struct{})
			session.trackedIndex[id] = set
		}
		set[sub] = struct{}{}
	}
}

func (h *TaskSubscriptionHub) unbindTrackedLocked(session *webViewSession, sub *taskSubscription) {
	for id := range sub.tracked {
		set := session.trackedIndex[id]
		delete(set, sub)
		if len(set) == 0 {
			delete(session.trackedIndex, id)
		}
	}
	sub.tracked = nil
}

// clearSubscriptionPendingLocked 清空订阅待发记录并扣减会话累计
func (h *TaskSubscriptionHub) clearSubscriptionPendingLocked(session *webViewSession, sub *taskSubscription) {
	for _, pending := range sub.pendingNormal {
		session.pendingNormalRecords--
		session.pendingNormalBytes -= pending.bytes
	}
	sub.pendingNormal = make(map[int64]pendingSubscriptionRecord)
	for _, pending := range sub.pendingPriority {
		session.pendingPriorityRecords--
		session.pendingPriorityBytes -= pending.bytes
	}
	sub.pendingPriority = make(map[int64]pendingSubscriptionRecord)
	if session.pendingNormalRecords < 0 {
		session.pendingNormalRecords = 0
	}
	if session.pendingNormalBytes < 0 {
		session.pendingNormalBytes = 0
	}
	if session.pendingPriorityRecords < 0 {
		session.pendingPriorityRecords = 0
	}
	if session.pendingPriorityBytes < 0 {
		session.pendingPriorityBytes = 0
	}
}

func (h *TaskSubscriptionHub) extendExpiryLocked(sub *taskSubscription, now time.Time) {
	sub.expiresAt = now.Add(h.budget.SubscriptionTTL)
	h.kickWorkerLocked()
}

// purgeExpiredLocked 回收连续无续期的订阅；仅按访问/定时驱动，不依赖前端是否还持有
func (h *TaskSubscriptionHub) purgeExpiredLocked(now time.Time) {
	for _, window := range h.windows {
		session := window.session
		if session == nil {
			continue
		}
		expired := make([]*taskSubscription, 0)
		for _, sub := range session.subs {
			if !sub.expiresAt.IsZero() && !now.Before(sub.expiresAt) {
				expired = append(expired, sub)
			}
		}
		for _, sub := range expired {
			h.removeSubscriptionLocked(session, sub)
		}
		if len(session.subs) == 0 && len(expired) > 0 {
			session.normalOutstanding = nil
			session.priorityOutstanding = nil
			session.normalDue = time.Time{}
			session.priorityDue = time.Time{}
			session.pendingNormalRecords = 0
			session.pendingNormalBytes = 0
			session.pendingPriorityRecords = 0
			session.pendingPriorityBytes = 0
		}
	}
	h.purgeTerminalsLocked(now)
}

func (h *TaskSubscriptionHub) purgeTerminalsLocked(now time.Time) {
	cutoff := now.Add(-h.budget.TerminalRecoveryTTL).UnixMilli()
	trim := func(records []TaskTerminalRecord) []TaskTerminalRecord {
		kept := records[:0]
		for _, record := range records {
			if record.TerminalAtMillis >= cutoff {
				kept = append(kept, record)
			}
		}
		if len(kept) > h.budget.TerminalRecoveryLimit {
			kept = kept[len(kept)-h.budget.TerminalRecoveryLimit:]
		}
		return kept
	}
	h.orphanTerminals = trim(h.orphanTerminals)
	for _, window := range h.windows {
		window.terminals = trim(window.terminals)
	}
}

// updateNotificationSummariesLocked 按窗口维护活跃的父任务/独立任务通知摘要；
// 终态记录移出活跃摘要并进入终态留档，迟到或重复的旧进度不会覆盖终态。
func (h *TaskSubscriptionHub) updateNotificationSummariesLocked(record TaskSubscriptionRecord) {
	if !(record.Parent || record.ParentID == 0) {
		return
	}
	for _, window := range h.windows {
		if window.notifications == nil {
			window.notifications = make(map[int64]TaskSubscriptionRecord)
		}
		if isTerminalState(TaskState(record.Status)) {
			delete(window.notifications, record.ID)
			continue
		}
		window.notifications[record.ID] = record
	}
}

// removeNotificationSummaryLocked 任务移除后撤下活跃摘要；终态留档保持独立记录。
func (h *TaskSubscriptionHub) removeNotificationSummaryLocked(taskID int64) {
	for _, window := range h.windows {
		delete(window.notifications, taskID)
	}
}

// recordTerminalLocked 记录终态摘要到每窗口；父任务摘要与独立任务总是记录，
// 子任务仅在当前存在订阅跟踪时记录，避免两万子任务完成淹没父任务终态摘要
func (h *TaskSubscriptionHub) recordTerminalLocked(record TaskSubscriptionRecord, now time.Time) {
	if !isTerminalState(TaskState(record.Status)) {
		return
	}
	terminal := TaskTerminalRecord{
		TaskID:           record.ID,
		Parent:           record.Parent,
		ParentID:         record.ParentID,
		TaskName:         record.TaskName,
		TaskType:         record.TaskType,
		Status:           record.Status,
		Total:            record.Total,
		Finished:         record.Finished,
		Version:          record.Version,
		Round:            record.Round,
		TerminalAtMillis: now.UnixMilli(),
	}
	appendTo := func(records []TaskTerminalRecord) []TaskTerminalRecord {
		for i := range records {
			if records[i].TaskID == terminal.TaskID && records[i].Parent == terminal.Parent && records[i].Round == terminal.Round {
				// 同一终态的重复发布保留前端已确认的提醒标识，避免重载后重复提醒
				terminal.ReminderAcknowledged = records[i].ReminderAcknowledged
				records[i] = terminal
				return records
			}
		}
		records = append(records, terminal)
		if len(records) > h.budget.TerminalRecoveryLimit {
			records = records[len(records)-h.budget.TerminalRecoveryLimit:]
		}
		return records
	}
	tracked := false
	for _, window := range h.windows {
		if window.session != nil {
			if _, ok := window.session.trackedIndex[record.ID]; ok {
				tracked = true
				break
			}
		}
	}
	relevant := record.Parent || record.ParentID == 0 || tracked
	if !relevant {
		return
	}
	if len(h.windows) == 0 {
		h.orphanTerminals = appendTo(h.orphanTerminals)
		return
	}
	for _, window := range h.windows {
		window.terminals = appendTo(window.terminals)
	}
}

// catchUpRecordsLocked 收窄交接用：读取指定 ID 当前运行态（带版本），供前端与分页基线按版本合并
func (h *TaskSubscriptionHub) catchUpRecordsLocked(sub *taskSubscription, ids []int64) []TaskSubscriptionRecord {
	records := make([]TaskSubscriptionRecord, 0, len(ids))
	for _, id := range ids {
		rt, ok := h.source.RuntimeSnapshot(id)
		if !ok {
			continue
		}
		if !subscriptionAcceptsRuntime(sub.scope.Kind, rt) {
			continue
		}
		records = append(records, recordFromRuntime(rt, false))
	}
	return records
}

func subscriptionAcceptsRuntime(kind TaskSubscriptionScopeKind, rt TaskRuntime) bool {
	switch kind {
	case TaskSubscriptionScopeChildrenPage:
		return !rt.IsParent
	case TaskSubscriptionScopeParentSummaries, TaskSubscriptionScopeNotification:
		return rt.IsParent || rt.ParentID == 0
	default:
		return true
	}
}

func serializedRecordBytes(record TaskSubscriptionRecord) int {
	raw, err := json.Marshal(record)
	if err != nil {
		return 0
	}
	return len(raw)
}

func uniqueSortedIDs(ids []int64) []int64 {
	if len(ids) == 0 {
		return nil
	}
	seen := make(map[int64]struct{}, len(ids))
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}
