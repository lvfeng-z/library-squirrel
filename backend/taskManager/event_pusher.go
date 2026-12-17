package taskManager

import (
	"sync"
	"time"

	"github.com/library-squirrel/backend/base/logger"
)

// TaskEventPusher 任务事件推送器接口
type TaskEventPusher interface {
	PushStateChange(taskId int64, taskName string, state TaskState)
	PushParentStateChange(taskId int64, taskName string, state TaskState)
	PushProgress(taskId int64, total int64, finished int64)
	PushProgressBatch(batch []*taskScheduleDTO)
	PushParentProgress(taskId int64, total int64, finished int64)
	PushError(taskId int64, err string)
	PushTaskRemove(taskIds []int64)
	PushParentTaskRemove(taskIds []int64)
	// PushDuplicateDetected 推送覆盖确认事件;conflictRoles 为将被覆盖的板块角色(行级交集,查询失败时为 nil 表示未知)；
	// confirmRequestID 为本轮等待确认请求标识（同一请求的多个冲突作品共用），round 为执行轮次
	PushDuplicateDetected(taskId int64, taskName string, existingWorkId int64, existingWorkName string, conflictRoles []string, confirmRequestID string, round uint64)
}

// WailsEventEmitter Wails 事件发射器接口
type WailsEventEmitter interface {
	Emit(eventName string, data ...any) bool
}

// ipcEvent IPC 事件信封，将多种事件类型合并到同一 topic 以保证 FIFO 顺序
type ipcEvent struct {
	Type string `json:"type"`
	Data any    `json:"data"`
}

// WailsTaskEventPusher 基于 Wails Events 的任务事件推送器
type WailsTaskEventPusher struct {
	emitter WailsEventEmitter
}

// NewWailsTaskEventPusher 创建 Wails 任务事件推送器
func NewWailsTaskEventPusher(emitter WailsEventEmitter) *WailsTaskEventPusher {
	logger.Log.Info("[TaskPusher] 创建 WailsTaskEventPusher")
	return &WailsTaskEventPusher{emitter: emitter}
}

// emitTaskEvent 向子任务统一 topic 推送事件
func (p *WailsTaskEventPusher) emitTaskEvent(eventType string, data any) {
	p.emitter.Emit("task-events", &ipcEvent{Type: eventType, Data: data})
}

// emitParentEvent 向父任务统一 topic 推送事件
func (p *WailsTaskEventPusher) emitParentEvent(eventType string, data any) {
	p.emitter.Emit("parent-events", &ipcEvent{Type: eventType, Data: data})
}

// PushStateChange 推送任务状态变化到前端
func (p *WailsTaskEventPusher) PushStateChange(taskId int64, taskName string, state TaskState) {
	dto := &taskStateDTO{
		ID:       taskId,
		TaskName: taskName,
		Status:   int(state),
	}
	data := []*taskStateDTO{dto}
	p.emitTaskEvent("updateTask", data)
}

// PushProgress 推送下载进度到前端
func (p *WailsTaskEventPusher) PushProgress(taskId int64, total int64, finished int64) {
	dto := &taskScheduleDTO{
		ID:       taskId,
		Total:    total,
		Finished: finished,
	}
	data := []*taskScheduleDTO{dto}
	p.emitTaskEvent("updateSchedule", data)
}

// PushProgressBatch 批量推送下载进度到前端（合并多次进度更新为一次 Emit）
func (p *WailsTaskEventPusher) PushProgressBatch(batch []*taskScheduleDTO) {
	if len(batch) == 0 {
		return
	}
	p.emitTaskEvent("updateSchedule", batch)
}

// PushError 推送错误到前端
func (p *WailsTaskEventPusher) PushError(taskId int64, err string) {
}

// PushTaskRemove 通知前端移除任务
func (p *WailsTaskEventPusher) PushTaskRemove(taskIds []int64) {
	p.emitTaskEvent("removeTask", taskIds)
}

// PushParentTaskRemove 通知前端移除父任务
func (p *WailsTaskEventPusher) PushParentTaskRemove(taskIds []int64) {
	p.emitParentEvent("removeParentTask", taskIds)
}

// PushParentStateChange 推送父任务状态变化到前端
func (p *WailsTaskEventPusher) PushParentStateChange(taskId int64, taskName string, state TaskState) {
	dto := &taskStateDTO{
		ID:       taskId,
		TaskName: taskName,
		Status:   int(state),
	}
	data := []*taskStateDTO{dto}
	p.emitParentEvent("updateParentTask", data)
}

// PushParentProgress 推送父任务进度（已完成子任务数/总子任务数）到前端
func (p *WailsTaskEventPusher) PushParentProgress(taskId int64, total int64, finished int64) {
	dto := &taskScheduleDTO{
		ID:       taskId,
		Total:    total,
		Finished: finished,
	}
	data := []*taskScheduleDTO{dto}
	p.emitParentEvent("updateParentSchedule", data)
}

// taskStateDTO 任务状态推送 DTO
type taskStateDTO struct {
	ID       int64  `json:"id"`
	TaskName string `json:"taskName"`
	Status   int    `json:"status"`
}

// taskScheduleDTO 任务进度推送 DTO，对应前端 TaskScheduleDTO 的 flat 格式
type taskScheduleDTO struct {
	ID       int64 `json:"id"`
	Total    int64 `json:"total"`
	Finished int64 `json:"finished"`
}

// duplicateDetectedDTO 作品重复检测推送 DTO
type duplicateDetectedDTO struct {
	TaskId           int64    `json:"taskId"`
	TaskName         string   `json:"taskName"`
	ExistingWorkId   int64    `json:"existingWorkId"`
	ExistingWorkName string   `json:"existingWorkName"`
	ConflictRoles    []string `json:"conflictRoles"`
	ConfirmRequestID string   `json:"confirmRequestId,omitempty"`
	Round            uint64   `json:"round,omitempty"`
}

// PushDuplicateDetected 推送作品重复检测事件到前端
func (p *WailsTaskEventPusher) PushDuplicateDetected(taskId int64, taskName string, existingWorkId int64, existingWorkName string, conflictRoles []string, confirmRequestID string, round uint64) {
	dto := &duplicateDetectedDTO{
		TaskId:           taskId,
		TaskName:         taskName,
		ExistingWorkId:   existingWorkId,
		ExistingWorkName: existingWorkName,
		ConflictRoles:    conflictRoles,
		ConfirmRequestID: confirmRequestID,
		Round:            round,
	}
	p.emitter.Emit("taskStatus-duplicateDetected", dto)
}

// NoopEventPusher 空事件推送器，用于测试或 emitter 未就绪时
type NoopEventPusher struct{}

// NewNoopEventPusher 创建空事件推送器
func NewNoopEventPusher() *NoopEventPusher {
	logger.Log.Warn("[TaskPusher] 创建 NoopEventPusher（emitter 未就绪，事件将丢失）")
	return &NoopEventPusher{}
}

func (p *NoopEventPusher) PushStateChange(int64, string, TaskState)       {}
func (p *NoopEventPusher) PushParentStateChange(int64, string, TaskState) {}
func (p *NoopEventPusher) PushProgress(int64, int64, int64)               {}
func (p *NoopEventPusher) PushProgressBatch([]*taskScheduleDTO)           {}
func (p *NoopEventPusher) PushParentProgress(int64, int64, int64)         {}
func (p *NoopEventPusher) PushError(int64, string)                        {}
func (p *NoopEventPusher) PushTaskRemove([]int64)                         {}
func (p *NoopEventPusher) PushParentTaskRemove([]int64)                   {}
func (p *NoopEventPusher) PushDuplicateDetected(int64, string, int64, string, []string, string, uint64) {
}

// TaskSnapshotDTO 快照推送 DTO，包含 Manager 实时快照 + 被移除任务的缓冲区
type TaskSnapshotDTO struct {
	Tasks              []*TaskSnapshotItem `json:"tasks"`
	ParentTasks        []*TaskSnapshotItem `json:"parentTasks"`
	RemovedTasks       []*TaskSnapshotItem `json:"removedTasks"`
	RemovedParentTasks []*TaskSnapshotItem `json:"removedParentTasks"`
}

// TaskSnapshotItem 快照中的单个任务条目
type TaskSnapshotItem struct {
	ID       int64  `json:"id"`
	TaskName string `json:"taskName"`
	TaskType string `json:"taskType,omitempty"`
	ParentID int64  `json:"parentId,omitempty"`
	Status   int    `json:"status"`
	Total    int64  `json:"total"`
	Finished int64  `json:"finished"`
	Version  uint64 `json:"version,omitempty"`
	Round    uint64 `json:"round,omitempty"`
}

// BoundedTaskEventPusher 有界事件推送器：把管理器确认的原始事件交给订阅中心，按版本合并后
// 以受限的普通/优先批次进入 Wails。原始事件仍在每次调用时同步进入订阅中心，终态记账等
// 旁路观察者包装在这层之外，不受批次合并、超限与重载影响。
type BoundedTaskEventPusher struct {
	emitter WailsEventEmitter
	hub     *TaskSubscriptionHub
}

// NewBoundedTaskEventPusher 创建有界订阅推送器（订阅中心由调用方通过 Hub 取用）
func NewBoundedTaskEventPusher(emitter WailsEventEmitter, source TaskRuntimeSource, budget TaskSubscriptionBudget) *BoundedTaskEventPusher {
	return &BoundedTaskEventPusher{emitter: emitter, hub: NewTaskSubscriptionHub(emitter, source, budget)}
}

// Hub 返回任务订阅中心（供 Handler 的订阅协议使用）
func (p *BoundedTaskEventPusher) Hub() *TaskSubscriptionHub {
	return p.hub
}

// Close 停止订阅中心的后台协程
func (p *BoundedTaskEventPusher) Close() {
	p.hub.Close()
}

func (p *BoundedTaskEventPusher) PushStateChange(taskId int64, taskName string, state TaskState) {
	p.hub.PublishState(taskId, false, taskName, state)
}

func (p *BoundedTaskEventPusher) PushParentStateChange(taskId int64, taskName string, state TaskState) {
	p.hub.PublishState(taskId, true, taskName, state)
}

func (p *BoundedTaskEventPusher) PushProgress(taskId int64, total int64, finished int64) {
	p.hub.PublishProgress(taskId)
}

func (p *BoundedTaskEventPusher) PushProgressBatch(batch []*taskScheduleDTO) {
	ids := make([]int64, 0, len(batch))
	for _, dto := range batch {
		ids = append(ids, dto.ID)
	}
	p.hub.PublishProgressBatch(ids)
}

func (p *BoundedTaskEventPusher) PushParentProgress(taskId int64, total int64, finished int64) {
	p.hub.PublishParentProgress(taskId)
}

func (p *BoundedTaskEventPusher) PushError(int64, string) {}

func (p *BoundedTaskEventPusher) PushTaskRemove(taskIds []int64) {
	p.hub.PublishRemove(taskIds, false)
}

func (p *BoundedTaskEventPusher) PushParentTaskRemove(taskIds []int64) {
	p.hub.PublishRemove(taskIds, true)
}

// PushDuplicateDetected 覆盖确认仍走独立 topic（与有界订阅批次解耦）
func (p *BoundedTaskEventPusher) PushDuplicateDetected(taskId int64, taskName string, existingWorkId int64, existingWorkName string, conflictRoles []string, confirmRequestID string, round uint64) {
	if p.emitter == nil {
		return
	}
	p.emitter.Emit("taskStatus-duplicateDetected", &duplicateDetectedDTO{
		TaskId:           taskId,
		TaskName:         taskName,
		ExistingWorkId:   existingWorkId,
		ExistingWorkName: existingWorkName,
		ConflictRoles:    conflictRoles,
		ConfirmRequestID: confirmRequestID,
		Round:            round,
	})
}

// SnapshotDataProvider 快照数据提供者接口，由 Manager 实现
type SnapshotDataProvider interface {
	BuildSnapshot() *TaskSnapshotDTO
}

// SnapshotPusher 快照推送器，收集变更后防抖推送完整状态快照
// 快照来源：Manager 的 taskMap/parentMap 实时状态
// 移除缓冲区：记录被 PushTaskRemove 标记的任务的最新状态（由 PushStateChange 积累）
// flush 时将实时快照和移除缓冲区一并推送，前端先全量替换再用缓冲区补充 + 设定时器
type SnapshotPusher struct {
	provider   SnapshotDataProvider
	emitter    WailsEventEmitter
	debounceMs int
	mu         sync.Mutex
	timer      *time.Timer
	dirty      bool
	// 移除缓冲区：被移除任务的最新状态（带终态信息）
	removedTaskItems   []*TaskSnapshotItem
	removedParentItems []*TaskSnapshotItem
	// 状态记录：用于在 PushTaskRemove 时查找最后状态并转入缓冲区
	taskStates   map[int64]*TaskSnapshotItem
	parentStates map[int64]*TaskSnapshotItem
}

// NewSnapshotPusher 创建快照推送器
func NewSnapshotPusher(emitter WailsEventEmitter, provider SnapshotDataProvider, debounceMs int) *SnapshotPusher {
	logger.Log.Infof("[TaskPusher] 创建 SnapshotPusher（防抖 %dms）", debounceMs)
	return &SnapshotPusher{
		provider:     provider,
		emitter:      emitter,
		debounceMs:   debounceMs,
		taskStates:   make(map[int64]*TaskSnapshotItem),
		parentStates: make(map[int64]*TaskSnapshotItem),
	}
}

// markDirty 标记脏数据。若定时器未运行则启动固定延迟定时器;若已在运行则不重置
// (窗口内全部变更合并到定时器到点时的最终快照,保证延迟有上限)。
func (s *SnapshotPusher) markDirty() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dirty = true
	if s.timer != nil {
		return // 定时器已在运行,不重置;本次变更合并到当前窗口
	}
	s.timer = time.AfterFunc(time.Duration(s.debounceMs)*time.Millisecond, s.flush)
}

// flush 执行快照推送：Manager 实时快照 + 移除缓冲区
func (s *SnapshotPusher) flush() {
	s.mu.Lock()
	if !s.dirty {
		s.mu.Unlock()
		return
	}
	s.dirty = false
	s.timer = nil // 清除定时器引用,允许下次 markDirty 开启新窗口
	// 取出移除缓冲区
	removedTasks := s.removedTaskItems
	removedParents := s.removedParentItems
	s.removedTaskItems = nil
	s.removedParentItems = nil
	// 清空状态记录
	s.taskStates = make(map[int64]*TaskSnapshotItem)
	s.parentStates = make(map[int64]*TaskSnapshotItem)
	s.mu.Unlock()

	// 获取 Manager 实时快照（基于 taskMap/parentMap）
	snapshot := s.provider.BuildSnapshot()
	// 附加移除缓冲区
	snapshot.RemovedTasks = removedTasks
	snapshot.RemovedParentTasks = removedParents

	s.emitter.Emit("task-snapshot", snapshot)
}

// EmitSnapshot 立即推送一次快照（供前端主动请求时使用）
func (s *SnapshotPusher) EmitSnapshot() {
	s.mu.Lock()
	s.dirty = true
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	s.mu.Unlock()
	s.flush()
}

// updateTaskState 更新子任务状态记录（不存在则创建）
func (s *SnapshotPusher) updateTaskState(taskId int64, updateFunc func(item *TaskSnapshotItem)) {
	s.mu.Lock()
	item, ok := s.taskStates[taskId]
	if !ok {
		item = &TaskSnapshotItem{ID: taskId}
		s.taskStates[taskId] = item
	}
	updateFunc(item)
	s.mu.Unlock()
}

// updateParentState 更新父任务状态记录（不存在则创建）
func (s *SnapshotPusher) updateParentState(taskId int64, updateFunc func(item *TaskSnapshotItem)) {
	s.mu.Lock()
	item, ok := s.parentStates[taskId]
	if !ok {
		item = &TaskSnapshotItem{ID: taskId}
		s.parentStates[taskId] = item
	}
	updateFunc(item)
	s.mu.Unlock()
}

// updateExistingTaskState 仅更新已存在的子任务状态（进度更新不应创建新条目）
func (s *SnapshotPusher) updateExistingTaskState(taskId int64, updateFunc func(item *TaskSnapshotItem)) {
	s.mu.Lock()
	if item, ok := s.taskStates[taskId]; ok {
		updateFunc(item)
	}
	s.mu.Unlock()
}

// updateExistingParentState 仅更新已存在的父任务状态
func (s *SnapshotPusher) updateExistingParentState(taskId int64, updateFunc func(item *TaskSnapshotItem)) {
	s.mu.Lock()
	if item, ok := s.parentStates[taskId]; ok {
		updateFunc(item)
	}
	s.mu.Unlock()
}

func (s *SnapshotPusher) PushStateChange(taskId int64, taskName string, state TaskState) {
	s.updateTaskState(taskId, func(item *TaskSnapshotItem) {
		item.TaskName = taskName
		item.Status = int(state)
	})
	// 所有状态变更走 markDirty(固定延迟窗口,不重置),窗口内变更合并到最终快照
	s.markDirty()
}

func (s *SnapshotPusher) PushParentStateChange(taskId int64, taskName string, state TaskState) {
	s.updateParentState(taskId, func(item *TaskSnapshotItem) {
		item.TaskName = taskName
		item.Status = int(state)
	})
	s.markDirty()
}

func (s *SnapshotPusher) PushProgress(taskId int64, total int64, finished int64) {
	s.updateExistingTaskState(taskId, func(item *TaskSnapshotItem) {
		item.Total = total
		item.Finished = finished
	})
	s.markDirty()
}

func (s *SnapshotPusher) PushProgressBatch(batch []*taskScheduleDTO) {
	for _, dto := range batch {
		s.updateExistingTaskState(dto.ID, func(item *TaskSnapshotItem) {
			item.Total = dto.Total
			item.Finished = dto.Finished
		})
	}
	s.markDirty()
}

func (s *SnapshotPusher) PushParentProgress(taskId int64, total int64, finished int64) {
	s.updateExistingParentState(taskId, func(item *TaskSnapshotItem) {
		item.Total = total
		item.Finished = finished
	})
	s.markDirty()
}

func (s *SnapshotPusher) PushError(int64, string) {}

func (s *SnapshotPusher) PushTaskRemove(taskIds []int64) {
	source, hasSource := s.provider.(interface {
		RemovedRuntime(taskID int64) (TaskRuntime, bool)
	})
	s.mu.Lock()
	for _, id := range taskIds {
		if item, ok := s.taskStates[id]; ok {
			if hasSource {
				if rt, found := source.RemovedRuntime(id); found {
					item = snapshotItemFromRuntime(rt)
				}
			}
			s.removedTaskItems = append(s.removedTaskItems, item)
			delete(s.taskStates, id)
		}
	}
	s.mu.Unlock()
	s.markDirty()
}

func (s *SnapshotPusher) PushParentTaskRemove(taskIds []int64) {
	source, hasSource := s.provider.(interface {
		RemovedRuntime(taskID int64) (TaskRuntime, bool)
	})
	s.mu.Lock()
	for _, id := range taskIds {
		if item, ok := s.parentStates[id]; ok {
			if hasSource {
				if rt, found := source.RemovedRuntime(id); found {
					item = snapshotItemFromRuntime(rt)
				}
			}
			s.removedParentItems = append(s.removedParentItems, item)
			delete(s.parentStates, id)
		}
	}
	s.mu.Unlock()
	s.markDirty()
}

// snapshotItemFromRuntime 由移除时保留的运行态构建快照条目（含任务类型/父任务/轮次与版本），
// 供旧快照回退路径的通知消费方区分子任务与独立任务并按执行轮次归档。
func snapshotItemFromRuntime(rt TaskRuntime) *TaskSnapshotItem {
	return &TaskSnapshotItem{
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
}

// PushDuplicateDetected 重复检测仍走独立 topic（与状态推送解耦）
func (s *SnapshotPusher) PushDuplicateDetected(taskId int64, taskName string, existingWorkId int64, existingWorkName string, conflictRoles []string, confirmRequestID string, round uint64) {
	dto := &duplicateDetectedDTO{
		TaskId:           taskId,
		TaskName:         taskName,
		ExistingWorkId:   existingWorkId,
		ExistingWorkName: existingWorkName,
		ConflictRoles:    conflictRoles,
		ConfirmRequestID: confirmRequestID,
		Round:            round,
	}
	s.emitter.Emit("taskStatus-duplicateDetected", dto)
}
