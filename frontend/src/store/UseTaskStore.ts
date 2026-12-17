import { defineStore } from 'pinia'
import { toRaw } from 'vue'
import { arrayNotEmpty, isNullish, notNullish } from '@renderer/utils/CommonUtil.ts'
import { useNotificationStore } from '@renderer/store/UseNotificationStore.ts'
import { useReminderStore } from '@renderer/store/UseReminderStore.ts'
import { useReplaceConfirmStore } from '@renderer/store/UseReplaceConfirmStore.ts'
import { type NewNotificationItem, type NotificationRoute } from '@renderer/model/util/NotificationItem.ts'
import { TaskStatusEnum } from '@renderer/constants/TaskStatusEnum.ts'
import TaskScheduleDTO from '@renderer/model/dto/TaskScheduleDTO.ts'
import { copyIgnoreUndefined } from '@renderer/utils/ObjectUtil.ts'
import { TaskSnapshotItem } from '@bindings/github.com/library-squirrel/backend/taskManager/models.js'
import type { TaskSubscriptionRecord } from '@bindings/github.com/library-squirrel/backend/taskManager/models.js'
import type { TaskTerminalRecord } from '@bindings/github.com/library-squirrel/backend/taskManager/models.js'
import { TaskDTO } from '@bindings/github.com/lvfeng-z/library-squirrel-sdk/dto'
import { TaskProgressDTO } from '@bindings/github.com/library-squirrel/backend/base/model/dto'
import {
  taskAcknowledgeTerminalReminder,
  taskGetNotificationRecovery,
  taskRemoveTerminalNotification
} from '@renderer/apis/http/wrappers/task'
import { TaskNotificationReminderAckRequest, TaskNotificationRemovalRequest } from '@bindings/github.com/library-squirrel/backend/taskManager/models'
import { getTaskSubscriptionWindowId, hasTaskListChange, publishTaskListUpdates, updateTaskListProgress } from './TaskListUpdates'

/** 最近移除的任务 ID 缓存有效期（毫秒） */
const RECENTLY_REMOVED_TTL = 2000
/** 最近结束的任务保留实时终态的时长（毫秒） */
const REMOVE_DELAY = 300

/**
 * 从 taskSnapshotItem 构造 binding TaskProgressDTO
 */
function buildTaskProgressDTO(item: { id: number; taskName: string; status: number; total: number; finished: number }): TaskProgressDTO {
  const taskDTO = new TaskProgressDTO()
  taskDTO.task = new TaskDTO()
  taskDTO.task.id = item.id
  taskDTO.task.taskName = item.taskName
  taskDTO.task.status = item.status
  taskDTO.total = item.total
  taskDTO.finished = item.finished
  return taskDTO
}

/**
 * 创建初始化了 task 字段的空 TaskProgressDTO
 */
function createEmptyTaskProgressDTO(): TaskProgressDTO {
  const dto = new TaskProgressDTO()
  dto.task = new TaskDTO()
  return dto
}

/**
 * 将 IPC 事件中的 taskStateDTO（{id, taskName, status}）适配为 binding TaskProgressDTO
 */
function adaptStateEvent(data: any): TaskProgressDTO {
  const dto = new TaskProgressDTO()
  dto.task = new TaskDTO()
  dto.task.id = data.id
  dto.task.taskName = data.taskName
  dto.task.status = data.status
  return dto
}

export const useTaskStore = defineStore('task', {
  state: (): {
    tasks: Map<number, TaskStoreObj>
    /** 任务 ID → task_type 登记：任务事件与快照载荷不含 task_type，通知条目按类型路由依赖创建点与视图行登记 */
    taskTypes: Map<number, string>
    /** 最近被 removeTask 移除的任务 ID，防止过时的 updateTask 事件重新创建幽灵条目 */
    recentlyRemovedIds: Set<number>
    /** 延迟移除的定时器，key 为任务 ID，收到该 ID 的 setTask 时取消定时器以防止误删 */
    pendingRemoveTimers: Map<number, ReturnType<typeof setTimeout>>
    /** 订阅记录已应用到的任务版本（执行轮次、版本），用于基线/先到更新按行版本取较新值 */
    subscriptionVersions: Map<number, { round: number; version: number }>
  } => {
    return {
      tasks: new Map<number, TaskStoreObj>(),
      taskTypes: new Map<number, string>(),
      recentlyRemovedIds: new Set<number>(),
      pendingRemoveTimers: new Map<number, ReturnType<typeof setTimeout>>(),
      subscriptionVersions: new Map<number, { round: number; version: number }>()
    }
  },
  actions: {
    getTask(taskId: number): TaskProgressDTO | undefined {
      return this.tasks.get(taskId)?.task
    },
    /** 登记任务类型（任务创建点与任务视图行数据调用；通知条目构造时按类型决定跳转目标） */
    setTaskType(taskId: number, taskType: string): void {
      this.taskTypes.set(taskId, taskType)
    },
    setTask(taskList: any[]): void {
      const taskStatus: Map<number, TaskStoreObj> = this.tasks
      const changed = new Set<number>()
      taskList.forEach((raw) => {
        const task = adaptStateEvent(raw)
        if (isNullish(task.task?.id)) {
          throw new Error('UseTaskStore: 赋值任务失败，任务id为空')
        }
        const id = task.task.id
        if (hasTaskListChange(taskStatus.get(id)?.task, task)) changed.add(id)
        // 取消待执行的延迟移除，防止误删重新创建的任务
        this.cancelPendingRemove(id)
        this.recentlyRemovedIds.delete(id)
        taskStatus.set(id, { task })
      })
      publishTaskListUpdates(this, changed)
    },
    hasTask(taskId: number): boolean {
      return this.tasks.has(taskId)
    },
    updateTask(taskList: any[]): void {
      const changed = new Set<number>()
      taskList.forEach((raw) => {
        const task = adaptStateEvent(raw)
        if (isNullish(task.task?.id)) {
          throw new Error('UseTaskStore: 更新任务失败，任务id为空')
        }
        const id = task.task.id
        // 取消待执行的延迟移除，防止误删重新创建的任务
        this.cancelPendingRemove(id)
        let taskStoreObj = this.tasks.get(id)
        // store 中不存在时，若该 ID 最近被移除过则跳过自动创建，防止幽灵条目
        if (isNullish(taskStoreObj)) {
          if (this.recentlyRemovedIds.has(id)) {
            return
          }
          taskStoreObj = { task: createEmptyTaskProgressDTO() }
          this.tasks.set(id, taskStoreObj)
          changed.add(id)
        }
        if (notNullish(task.task.status) && task.task.status !== taskStoreObj.task.task?.status) {
          changed.add(id)
          copyIgnoreUndefined(taskStoreObj.task, task)
        }
      })
      publishTaskListUpdates(this, changed)
    },
    updateTaskSchedule(scheduleDTOList: TaskScheduleDTO[]): void {
      const changed = new Set<number>()
      scheduleDTOList.forEach((rawData) => {
        const scheduleDTO = rawData instanceof TaskScheduleDTO ? rawData : new TaskScheduleDTO(rawData)
        if (isNullish(scheduleDTO.id)) {
          throw new Error('UseTaskStore: 更新任务进度失败，任务id为空')
        }
        const taskStoreObj = this.tasks.get(scheduleDTO.id)
        const task = taskStoreObj?.task
        if (notNullish(task)) {
          if (updateTaskListProgress(task, scheduleDTO)) changed.add(scheduleDTO.id)
        }
      })
      publishTaskListUpdates(this, changed)
    },
    /**
     * 应用任务订阅记录：按（执行轮次、版本）比较后只接受较新的记录。
     * 页面初始查询期间先到的更新先落到本存储，随后到达的持久化基线不会覆盖较新的行值；
     * 通知迁移沿用逐事件路径的状态变化处理，移除记录应用终态后走延迟移除。
     */
    applySubscriptionRecords(records: TaskSubscriptionRecord[]): void {
      if (arrayNotEmpty(records)) {
        const changed = new Set<number>()
        records.forEach((record) => {
          if (isNullish(record?.id) || record.id <= 0) return
          const id = record.id
          const previousVersion = this.subscriptionVersions.get(id)
          const existing = this.tasks.get(id)
          if (!isTaskSubscriptionRecordNewer(previousVersion, record, existing?.task)) return
          this.subscriptionVersions.set(id, { round: record.round ?? 0, version: record.version ?? 0 })
          this.cancelPendingRemove(id)
          this.recentlyRemovedIds.delete(id)
          let taskStoreObj = existing
          if (isNullish(taskStoreObj)) {
            taskStoreObj = { task: createEmptyTaskProgressDTO() }
            this.tasks.set(id, taskStoreObj)
            changed.add(id)
          }
          const task = taskStoreObj.task
          const previousStatus = task.task?.status
          const statusChanged = notNullish(record.status) && record.status !== previousStatus
          const fieldsChanged = mergeSubscriptionRecord(task, record)
          if (statusChanged || fieldsChanged) changed.add(id)
          if (record.removed) this.scheduleRemove(id, false)
        })
        publishTaskListUpdates(this, changed)
      }
    },
    removeTask(ids: number[]) {
      if (arrayNotEmpty(ids)) {
        const pending = new Set(ids.filter((id) => this.scheduleRemove(id, true)))
        publishTaskListUpdates(this, pending)
      }
    },
    scheduleRemove(id: number, deleteTaskType: boolean): boolean {
      if (this.pendingRemoveTimers.has(id) || this.recentlyRemovedIds.has(id)) return false
      const timer = setTimeout(() => {
        this.pendingRemoveTimers.delete(id)
        const deleted = this.tasks.delete(id)
        if (deleteTaskType) this.taskTypes.delete(id)
        this.recentlyRemovedIds.add(id)
        setTimeout(() => this.recentlyRemovedIds.delete(id), RECENTLY_REMOVED_TTL)
        if (deleted) publishTaskListUpdates(this, new Set([id]))
      }, REMOVE_DELAY)
      this.pendingRemoveTimers.set(id, timer)
      return true
    },
    /** 取消指定任务的延迟移除定时器 */
    cancelPendingRemove(taskId: number) {
      const timer = this.pendingRemoveTimers.get(taskId)
      if (notNullish(timer)) {
        clearTimeout(timer)
        this.pendingRemoveTimers.delete(taskId)
      }
    },
    /**
     * 从快照加载任务状态（旧快照推送回退路径的任务行数据）。通知中心由应用级消费方独立跟踪，
     * 本方法只维护任务行数据与移除缓冲。
     */
    loadSnapshot(liveItems: (TaskSnapshotItem | null)[], removedItems: (TaskSnapshotItem | null)[]): void {
      const previous = toRaw(this.tasks)
      const next = new Map<number, TaskStoreObj>()
      const changed = new Set<number>()
      const removedIds = new Set(removedItems.filter(notNullish).map((item) => item.id))

      liveItems.filter(notNullish).forEach((item) => {
        if (removedIds.has(item.id)) return
        this.cancelPendingRemove(item.id)
        this.recentlyRemovedIds.delete(item.id)
        const taskDTO = buildTaskProgressDTO(item)
        if (hasTaskListChange(previous.get(item.id)?.task, taskDTO)) changed.add(item.id)
        next.set(item.id, { task: taskDTO })
      })

      removedItems.filter(notNullish).forEach((item) => {
        if (next.has(item.id) || this.recentlyRemovedIds.has(item.id)) return
        const taskDTO = buildTaskProgressDTO(item)
        if (hasTaskListChange(previous.get(item.id)?.task, taskDTO)) changed.add(item.id)
        next.set(item.id, { task: taskDTO })
        this.scheduleRemove(item.id, false)
      })

      previous.forEach((prev, id) => {
        if (!next.has(id)) {
          if (this.pendingRemoveTimers.has(id)) {
            next.set(id, prev)
          } else {
            changed.add(id)
          }
        }
      })
      this.tasks = next
      publishTaskListUpdates(this, changed)
    }
  }
})

export type TaskStoreObj = {
  /**
   * 任务进度DTO
   */
  task: TaskProgressDTO
}

/** 终态结局：严重度 + 状态文案 */
interface TerminalOutcome {
  level: 'success' | 'warning' | 'error'
  text: string
}

/** 终态结局映射；非终态返回 undefined */
function terminalOutcome(status: number | undefined): TerminalOutcome | undefined {
  if (status === TaskStatusEnum.FINISHED) {
    return { level: 'success', text: '已完成' }
  }
  if (status === TaskStatusEnum.FAILED) {
    return { level: 'error', text: '失败' }
  }
  if (status === TaskStatusEnum.PARTLY_FINISHED) {
    return { level: 'warning', text: '部分完成' }
  }
  return undefined
}

/** 提醒标题用的终态文案（与通知条目状态文案区分） */
function reminderOutcomeText(status: number | undefined): string {
  if (status === TaskStatusEnum.FINISHED) return '完成'
  if (status === TaskStatusEnum.FAILED) return '失败'
  if (status === TaskStatusEnum.PARTLY_FINISHED) return '部分完成'
  return '结束'
}

/** 任务通知条目跳转目标：导出任务去导出视图，其余（插件下载/收件等）去任务面板 */
function taskNotificationRoute(taskType: string | null | undefined): NotificationRoute {
  return { name: taskType === 'export' ? 'exportTaskManage' : 'taskManage' }
}

function isTerminalTaskStatus(status: number | undefined): boolean {
  return status === TaskStatusEnum.FINISHED ||
    status === TaskStatusEnum.FAILED ||
    status === TaskStatusEnum.PARTLY_FINISHED
}

/** 通知消费方跟踪的任务记录（订阅记录/终态摘要/快照的统一形态） */
interface TaskNotificationRecord {
  taskId: number
  parent: boolean
  taskName: string
  taskType: string
  status: number
  total: number
  finished: number
  round: number
  version: number
  removed: boolean
  reminderAcknowledged: boolean
}

interface TaskNotificationTrack {
  key: string
  taskId: number
  parent: boolean
  taskName: string
  taskType: string
  status: number
  total: number
  finished: number
  round: number
  version: number
  notificationId: string | undefined
  terminal: boolean
  reminderAnnounced: boolean
  ackSent: boolean
  deleted: boolean
}

interface TaskNotificationRef {
  trackKey: string
  terminal: boolean
}

function taskNotificationTaskKey(parent: boolean, taskId: number): string {
  return `${parent ? 'parent' : 'task'}:${taskId}`
}

function taskNotificationTrackKey(parent: boolean, taskId: number, round: number): string {
  return `${taskNotificationTaskKey(parent, taskId)}:${round}`
}

function taskNotificationMessage(name: string): string {
  return name !== '' ? name : '未命名任务'
}

/**
 * 应用级任务通知消费方：独立于任务管理页面跟踪全部活跃父任务摘要与独立任务，
 * 覆盖通知面板关闭、切出任务管理、切页与通知订阅重连/页面重载恢复。
 * 同一任务按执行轮次区分重新执行；已留档终态不被同轮次的迟到/重复进度转回活跃。
 */
export const useTaskNotificationStore = defineStore('taskNotification', {
  state: (): {
    tracks: Map<string, TaskNotificationTrack>
    latestRounds: Map<string, number>
    reminderKeys: Set<string>
    notificationRefs: Map<string, TaskNotificationRef>
  } => {
    return {
      tracks: new Map<string, TaskNotificationTrack>(),
      latestRounds: new Map<string, number>(),
      reminderKeys: new Set<string>(),
      notificationRefs: new Map<string, TaskNotificationRef>()
    }
  },
  actions: {
    /** 应用通知范围的任务订阅记录（父任务摘要与独立任务） */
    applySubscriptionRecords(records: (TaskSubscriptionRecord | null)[] | null | undefined): void {
      if (isNullish(records) || records.length === 0) return
      for (const record of records) {
        if (isNullish(record) || (record.id ?? 0) <= 0) continue
        const parent = record.parent === true
        const parentId = record.parentId ?? 0
        if (!parent && parentId !== 0) continue
        this.applyRecord(this.toRecordFromSubscription(record))
      }
    },
    /** 应用主程序终态留档条目（恢复/重载路径） */
    applyTerminalRecord(record: TaskTerminalRecord | null | undefined): void {
      if (isNullish(record) || (record.taskId ?? 0) <= 0) return
      if (record.parent !== true && (record.parentId ?? 0) !== 0) return // 子任务不建通知
      const taskStore = useTaskStore()
      const taskType = record.taskType ?? taskStore.taskTypes.get(record.taskId) ?? ''
      this.applyRecord({
        taskId: record.taskId,
        parent: record.parent === true,
        taskName: record.taskName ?? '',
        taskType,
        status: record.status ?? 0,
        total: record.total ?? 0,
        finished: record.finished ?? 0,
        round: record.round ?? 0,
        version: record.version ?? 0,
        removed: false,
        reminderAcknowledged: record.reminderAcknowledged === true
      })
    },
    /** 页面重载/订阅恢复：从主程序读取活动摘要、终态留档与当前待确认列表 */
    async restoreFromMain(): Promise<void> {
      const windowId = getTaskSubscriptionWindowId()
      if (notNullish(windowId)) {
        try {
          const response = await taskGetNotificationRecovery(windowId)
          const data = response.data
          if (notNullish(data)) {
            for (const record of data.active ?? []) {
              if (notNullish(record)) this.applySubscriptionRecords([record])
            }
            const terminals = [...(data.terminals ?? [])]
              .filter(notNullish)
              .sort((a, b) => (a.terminalAtMillis ?? 0) - (b.terminalAtMillis ?? 0))
            for (const terminal of terminals) this.applyTerminalRecord(terminal)
          }
        } catch (error) {
          console.warn('恢复任务通知失败', error)
        }
      }
      try {
        await useReplaceConfirmStore().restoreFromMain()
      } catch (error) {
        console.warn('恢复待确认列表失败', error)
      }
    },
    /** 旧快照推送回退路径的快照通知消费（父任务摘要与独立任务；子任务不建通知） */
    applySnapshot(snapshot: {
      tasks?: (TaskSnapshotItem | null)[] | null
      parentTasks?: (TaskSnapshotItem | null)[] | null
      removedTasks?: (TaskSnapshotItem | null)[] | null
      removedParentTasks?: (TaskSnapshotItem | null)[] | null
    }): void {
      const tasks = (snapshot.tasks ?? []).filter((item): item is TaskSnapshotItem => notNullish(item))
      const parentTasks = (snapshot.parentTasks ?? []).filter((item): item is TaskSnapshotItem => notNullish(item))
      const removedTasks = (snapshot.removedTasks ?? []).filter((item): item is TaskSnapshotItem => notNullish(item))
      const removedParentTasks = (snapshot.removedParentTasks ?? []).filter((item): item is TaskSnapshotItem => notNullish(item))
      const removedTaskIds = new Set(removedTasks.map((item) => item.id))
      const removedParentIds = new Set(removedParentTasks.map((item) => item.id))
      const present = new Set<string>()
      for (const item of parentTasks) {
        if (removedParentIds.has(item.id)) continue
        this.applySnapshotItem(item, true, false, present)
      }
      for (const item of tasks) {
        if (removedTaskIds.has(item.id)) continue
        if ((item.parentId ?? 0) !== 0) continue // 子任务由任务页按父任务摘要展示，通知只跟踪独立任务
        this.applySnapshotItem(item, false, false, present)
      }
      for (const item of removedParentTasks) this.applySnapshotItem(item, true, true, present)
      for (const item of removedTasks) {
        if ((item.parentId ?? 0) !== 0) continue
        this.applySnapshotItem(item, false, true, present)
      }
      for (const track of [...this.tracks.values()]) {
        if (!track.terminal && !present.has(track.key)) this.removeActiveTrack(track)
      }
    },
    /** 通知被原 remove 入口删除时同步：终态留档通知删除同步到主程序恢复记录 */
    handleNotificationRemoved(id: string): void {
      const ref = this.notificationRefs.get(id)
      if (isNullish(ref)) return
      this.notificationRefs.delete(id)
      const track = this.tracks.get(ref.trackKey)
      if (isNullish(track)) return
      if (ref.terminal) {
        track.deleted = true
        if (track.notificationId === id) track.notificationId = undefined
        void this.sendTerminalRemoval(track)
        return
      }
      if (track.notificationId === id) track.notificationId = undefined
      if (!track.terminal) this.tracks.delete(track.key)
    },
    applySnapshotItem(
      item: TaskSnapshotItem,
      parent: boolean,
      removed: boolean,
      present: Set<string>
    ): void {
      const round = item.round ?? 0
      present.add(taskNotificationTrackKey(parent, item.id, round))
      this.applyRecord({
        taskId: item.id,
        parent,
        taskName: item.taskName ?? '',
        taskType: item.taskType ?? '',
        status: item.status ?? 0,
        total: item.total ?? 0,
        finished: item.finished ?? 0,
        round,
        version: item.version ?? 0,
        removed,
        reminderAcknowledged: false
      })
    },
    toRecordFromSubscription(record: TaskSubscriptionRecord): TaskNotificationRecord {
      const taskStore = useTaskStore()
      const parent = record.parent === true
      const taskId = record.id ?? 0
      const taskType = record.taskType ?? taskStore.taskTypes.get(taskId) ?? ''
      return {
        taskId,
        parent,
        taskName: record.taskName ?? '',
        taskType,
        status: record.status ?? 0,
        total: record.total ?? 0,
        finished: record.finished ?? 0,
        round: record.round ?? 0,
        version: record.version ?? 0,
        removed: record.removed === true,
        reminderAcknowledged: false
      }
    },
    applyRecord(record: TaskNotificationRecord): void {
      if (record.status === TaskStatusEnum.CREATED && !record.removed) return
      const taskKey = taskNotificationTaskKey(record.parent, record.taskId)
      const previousRound = this.latestRounds.get(taskKey)
      if (notNullish(previousRound)) {
        if (record.round < previousRound) return
        if (record.round > previousRound) {
          this.releaseActiveRoundsBefore(taskKey, record.round)
          this.latestRounds.set(taskKey, record.round)
        }
      } else {
        this.latestRounds.set(taskKey, record.round)
      }
      const key = taskNotificationTrackKey(record.parent, record.taskId, record.round)
      let track = this.tracks.get(key)
      const created = isNullish(track)
      if (isNullish(track)) {
        track = {
          key,
          taskId: record.taskId,
          parent: record.parent,
          taskName: record.taskName,
          taskType: record.taskType,
          status: record.status,
          total: record.total,
          finished: record.finished,
          round: record.round,
          version: record.version,
          notificationId: undefined,
          terminal: false,
          reminderAnnounced: false,
          ackSent: false,
          deleted: false
        }
        this.tracks.set(key, track)
      }
      if (track.deleted) return
      if (!created && !record.removed) {
        if (record.version < track.version) return
        if (record.version === track.version && !this.recordFieldsDiffer(track, record)) return
      }
      if (track.terminal) {
        if (record.reminderAcknowledged) {
          this.reminderKeys.add(key)
          track.reminderAnnounced = true
          track.ackSent = true
        }
        if (record.removed) return // 同轮次迟到的移除不撤销已留档终态
        if (!isTerminalTaskStatus(record.status)) return // 迟到/重复的活跃进度不能把终态转回活跃
        if (record.version > track.version) this.mergeTrackRecord(track, record)
        return
      }
      if (record.removed) {
        if (isTerminalTaskStatus(record.status)) {
          this.finalizeTrack(track, record, record.reminderAcknowledged)
        } else {
          this.removeActiveTrack(track)
        }
        return
      }
      if (isTerminalTaskStatus(record.status)) {
        this.finalizeTrack(track, record, record.reminderAcknowledged)
        return
      }
      this.updateActiveTrack(track, record)
    },
    mergeTrackRecord(track: TaskNotificationTrack, record: TaskNotificationRecord): void {
      track.taskName = record.taskName || track.taskName
      track.taskType = record.taskType || track.taskType
      track.status = record.status
      track.total = record.total
      track.finished = record.finished
      track.version = record.version
    },
    updateActiveTrack(track: TaskNotificationTrack, record: TaskNotificationRecord): void {
      const previousNotificationId = track.notificationId
      this.mergeTrackRecord(track, record)
      const notificationStore = useNotificationStore()
      const item: NewNotificationItem = {
        level: 'info',
        category: 'task',
        title: taskNotificationMessage(track.taskName),
        statusText: '执行中',
        progress: { current: track.finished, total: track.total },
        route: taskNotificationRoute(track.taskType)
      }
      if (isNullish(previousNotificationId)) {
        const id = notificationStore.add(item)
        track.notificationId = id
        this.notificationRefs.set(id, { trackKey: track.key, terminal: false })
      } else {
        notificationStore.update(previousNotificationId, item)
        this.notificationRefs.set(previousNotificationId, { trackKey: track.key, terminal: false })
      }
    },
    finalizeTrack(track: TaskNotificationTrack, record: TaskNotificationRecord, acknowledged: boolean): void {
      this.mergeTrackRecord(track, record)
      track.terminal = true
      const outcome = terminalOutcome(track.status) ?? { level: 'success' as const, text: '已完成' }
      const notificationStore = useNotificationStore()
      const item: NewNotificationItem = {
        level: outcome.level,
        category: 'task',
        title: taskNotificationMessage(track.taskName),
        statusText: outcome.text,
        progress: { current: track.finished, total: track.total },
        route: taskNotificationRoute(track.taskType),
        terminal: true
      }
      if (isNullish(track.notificationId)) {
        const id = notificationStore.add(item)
        track.notificationId = id
        this.notificationRefs.set(id, { trackKey: track.key, terminal: true })
      } else {
        notificationStore.update(track.notificationId, item)
        this.notificationRefs.set(track.notificationId, { trackKey: track.key, terminal: true })
      }
      if (acknowledged) {
        this.reminderKeys.add(track.key)
        track.reminderAnnounced = true
        track.ackSent = true
        return
      }
      if (!this.reminderKeys.has(track.key)) {
        this.reminderKeys.add(track.key)
        track.reminderAnnounced = true
        const text = outcome.text
        useReminderStore().announce({
          level: outcome.level,
          title: `任务${reminderOutcomeText(track.status)}`,
          message: `任务【${taskNotificationMessage(track.taskName)}】${text}`,
          category: 'task'
        })
      }
      // 完成通知状态与提醒去重后再确认主程序，主程序据此释放该轮次的补取/重提醒义务
      if (!track.ackSent) {
        track.ackSent = true
        void this.sendReminderAck(track)
      }
    },
    removeActiveTrack(track: TaskNotificationTrack): void {
      if (notNullish(track.notificationId)) {
        useNotificationStore().remove(track.notificationId)
        this.notificationRefs.delete(track.notificationId)
      }
      this.tracks.delete(track.key)
    },
    releaseActiveRoundsBefore(taskKey: string, round: number): void {
      for (const track of [...this.tracks.values()]) {
        if (track.key.startsWith(`${taskKey}:`) && track.round < round && !track.terminal) {
          this.removeActiveTrack(track)
        }
      }
    },
    recordFieldsDiffer(track: TaskNotificationTrack, record: TaskNotificationRecord): boolean {
      return track.status !== record.status ||
        track.total !== record.total ||
        track.finished !== record.finished ||
        (record.taskName !== '' && track.taskName !== record.taskName) ||
        (record.taskType !== '' && track.taskType !== record.taskType)
    },
    async sendReminderAck(track: TaskNotificationTrack): Promise<void> {
      const windowId = getTaskSubscriptionWindowId()
      if (isNullish(windowId)) return
      try {
        await taskAcknowledgeTerminalReminder(new TaskNotificationReminderAckRequest({
          windowId,
          taskId: track.taskId,
          parent: track.parent,
          round: track.round
        }))
      } catch (error) {
        console.warn('确认任务终态提醒失败', error)
      }
    },
    async sendTerminalRemoval(track: TaskNotificationTrack): Promise<void> {
      const windowId = getTaskSubscriptionWindowId()
      if (isNullish(windowId)) return
      try {
        await taskRemoveTerminalNotification(new TaskNotificationRemovalRequest({
          windowId,
          taskId: track.taskId,
          parent: track.parent,
          round: track.round
        }))
      } catch (error) {
        console.warn('同步终态通知删除失败', error)
      }
    }
  }
})

/** 订阅记录是否比已应用版本更新：先比较执行轮次，同轮次再比较版本。 */
function isTaskSubscriptionRecordNewer(
  previous: { round: number; version: number } | undefined,
  record: TaskSubscriptionRecord,
  current: TaskProgressDTO | undefined
): boolean {
  if (isNullish(previous)) return true
  const round = record.round ?? 0
  const version = record.version ?? 0
  if (round !== previous.round) return round > previous.round
  if (version !== previous.version) return version > previous.version
  if (record.removed) return true
  if (isNullish(current)) return true
  return current.task?.status !== record.status ||
    current.total !== record.total ||
    current.finished !== record.finished ||
    (typeof record.taskName === 'string' && record.taskName !== '' && current.task?.taskName !== record.taskName)
}

/** 把订阅记录合并进任务进度 DTO（缺省字段保留旧值），返回状态或进度是否变化。 */
function mergeSubscriptionRecord(target: TaskProgressDTO, record: TaskSubscriptionRecord): boolean {
  let changed = false
  let task = target.task
  if (isNullish(task)) {
    task = new TaskDTO()
    target.task = task
  }
  if (typeof record.taskName === 'string' && record.taskName !== '' && task.taskName !== record.taskName) {
    task.taskName = record.taskName
  }
  if (typeof record.taskType === 'string' && record.taskType !== '' && task.taskType !== record.taskType) {
    task.taskType = record.taskType
  }
  if (notNullish(record.status) && task.status !== record.status) {
    task.status = record.status
    changed = true
  }
  if (updateTaskListProgress(target, record)) changed = true
  return changed
}
