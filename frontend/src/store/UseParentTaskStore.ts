import { defineStore } from 'pinia'
import { toRaw } from 'vue'
import { arrayNotEmpty, isNullish, notNullish } from '@renderer/utils/CommonUtil.ts'
import TaskScheduleDTO from '@renderer/model/dto/TaskScheduleDTO.ts'
import { copyIgnoreUndefined } from '@renderer/utils/ObjectUtil.ts'
import { TaskSnapshotItem } from '@bindings/github.com/library-squirrel/backend/taskManager/models.js'
import { TaskDTO } from '@bindings/github.com/lvfeng-z/library-squirrel-sdk/dto'
import { TaskProgressDTO } from '@bindings/github.com/library-squirrel/backend/base/model/dto'
import { hasTaskListChange, publishTaskListUpdates, updateTaskListProgress } from './TaskListUpdates'

/** 最近移除的父任务 ID 缓存有效期（毫秒） */
const RECENTLY_REMOVED_TTL = 2000
/** 最近结束的父任务保留实时终态的时长（毫秒） */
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

export const useParentTaskStore = defineStore('parentTask', {
  state: (): {
    parentTasks: Map<number, TaskProgressDTO>
    /** 最近被 removeParentTask 移除的任务 ID，防止过时的 updateParentTask 事件重新创建幽灵条目 */
    recentlyRemovedIds: Set<number>
    /** 延迟移除的定时器，key 为任务 ID，收到该 ID 的 setParentTask 时取消定时器以防止误删 */
    pendingRemoveTimers: Map<number, ReturnType<typeof setTimeout>>
  } => {
    return {
      parentTasks: new Map<number, TaskProgressDTO>(),
      recentlyRemovedIds: new Set<number>(),
      pendingRemoveTimers: new Map<number, ReturnType<typeof setTimeout>>()
    }
  },
  actions: {
    getTask(taskId: number): TaskProgressDTO | undefined {
      return this.parentTasks.get(taskId)
    },
    hasTask(taskId: number): boolean {
      return this.parentTasks.has(taskId)
    },
    setParentTask(taskList: any[]): void {
      const taskStatus = this.parentTasks
      const changed = new Set<number>()
      taskList.forEach((raw) => {
        const task = adaptStateEvent(raw)
        if (isNullish(task.task?.id)) {
          throw new Error('UseTaskStatusStore: 赋值父任务失败，任务id为空')
        }
        // 取消待执行的延迟移除，防止误删重新创建的任务
        const id = task.task.id
        this.cancelPendingRemove(id)
        this.recentlyRemovedIds.delete(id)
        if (hasTaskListChange(taskStatus.get(id), task)) changed.add(id)
        taskStatus.set(id, task)
      })
      publishTaskListUpdates(this, changed)
    },
    updateParentTask(taskList: any[]): void {
      const taskStatus = this.parentTasks
      const changed = new Set<number>()
      taskList.forEach((raw) => {
        const task = adaptStateEvent(raw)
        if (isNullish(task.task?.id)) {
          throw new Error('UseTaskStatusStore: 更新父任务失败，任务id为空')
        }
        const id = task.task.id
        // 取消待执行的延迟移除，防止误删重新创建的任务
        this.cancelPendingRemove(id)
        let oldTask = taskStatus.get(id)
        // store 中不存在时，若该 ID 最近被移除过则跳过自动创建，防止幽灵条目
        if (isNullish(oldTask)) {
          if (this.recentlyRemovedIds.has(id)) {
            return
          }
          oldTask = new TaskProgressDTO()
          oldTask.task = new TaskDTO()
          taskStatus.set(id, oldTask)
          changed.add(id)
        }
        if (isNullish(task.task.status)) task.task.status = oldTask.task?.status
        if (oldTask.task?.status !== task.task.status) changed.add(id)
        copyIgnoreUndefined(oldTask, task)
        console.log('update P task', id, oldTask.task?.status)
      })
      publishTaskListUpdates(this, changed)
    },
    updateParentTaskSchedule(scheduleDTOList: TaskScheduleDTO[]): void {
      const taskStatus = this.parentTasks
      const changed = new Set<number>()
      scheduleDTOList.forEach((rawData) => {
        const scheduleDTO = rawData instanceof TaskScheduleDTO ? rawData : new TaskScheduleDTO(rawData)
        if (isNullish(scheduleDTO.id)) {
          throw new Error('UseTaskStatusStore: 更新父任务进度失败，任务id为空')
        }
        const task = taskStatus.get(scheduleDTO.id)
        if (notNullish(task) && updateTaskListProgress(task, scheduleDTO)) {
          changed.add(scheduleDTO.id)
        }
      })
      publishTaskListUpdates(this, changed)
    },
    removeParentTask(ids: number[]) {
      if (arrayNotEmpty(ids)) {
        const pending = new Set(ids.filter((id) => this.scheduleRemove(id)))
        publishTaskListUpdates(this, pending)
      }
    },
    scheduleRemove(id: number): boolean {
      if (this.pendingRemoveTimers.has(id) || this.recentlyRemovedIds.has(id)) return false
      const timer = setTimeout(() => {
        this.pendingRemoveTimers.delete(id)
        const deleted = this.parentTasks.delete(id)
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
     * 从快照加载父任务状态（快照模式使用）。
     * 1. 用实时快照全量替换 store
     * 2. 用移除缓冲区补充被移除任务的终态信息
     * 3. 为缓冲区中的任务设置延迟移除定时器
     */
    loadSnapshot(liveItems: (TaskSnapshotItem | null)[], removedItems: (TaskSnapshotItem | null)[]): void {
      const previous = toRaw(this.parentTasks)
      const next = new Map<number, TaskProgressDTO>()
      const changed = new Set<number>()
      const removedIds = new Set(removedItems.filter(notNullish).map((item) => item.id))

      // 写入实时快照
      liveItems.filter(notNullish).forEach((item) => {
        if (removedIds.has(item.id)) return
        this.cancelPendingRemove(item.id)
        this.recentlyRemovedIds.delete(item.id)
        const taskDTO = buildTaskProgressDTO(item)
        if (hasTaskListChange(previous.get(item.id), taskDTO)) changed.add(item.id)
        next.set(item.id, taskDTO)
      })

      // 2. 补充移除缓冲区
      removedItems.filter(notNullish).forEach((item) => {
        if (next.has(item.id) || this.recentlyRemovedIds.has(item.id)) return
        const taskDTO = buildTaskProgressDTO(item)
        if (hasTaskListChange(previous.get(item.id), taskDTO)) changed.add(item.id)
        next.set(item.id, taskDTO)
        this.scheduleRemove(item.id)
      })
      previous.forEach((task, id) => {
        if (next.has(id)) return
        if (this.pendingRemoveTimers.has(id)) {
          next.set(id, task)
        } else {
          changed.add(id)
        }
      })
      this.parentTasks = next
      publishTaskListUpdates(this, changed)
    }
  }
})
