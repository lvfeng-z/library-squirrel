import { defineStore } from 'pinia'
import { ref, computed } from 'vue'
import { taskListTaskConfirmRequests } from '@renderer/apis/http/wrappers/task'

export interface DuplicateInfo {
  taskId: number
  taskName: string
  existingWorkId: number
  existingWorkName: string
  /** 将被覆盖的板块角色(行级交集后);null/undefined 表示行级信息不可得(查询失败/旧版本载荷) */
  conflictRoles?: string[] | null
  /** 本轮等待确认请求标识（同一请求的多个冲突作品共用） */
  confirmRequestId?: string
  /** 执行轮次（重新执行区分） */
  round?: number
}

export const useReplaceConfirmStore = defineStore('replaceConfirm', () => {
  const list = ref<DuplicateInfo[]>([])
  const loadingTaskIds = ref<Set<number>>(new Set())

  const visible = computed(() => list.value.length > 0)
  const totalCount = computed(() => list.value.length)

  function add(info: DuplicateInfo) {
    const index = list.value.findIndex((item) =>
      item.taskId === info.taskId && item.existingWorkId === info.existingWorkId)
    if (index !== -1) {
      list.value.splice(index, 1, info)
      return
    }
    list.value.push(info)
  }

  /** 从主程序当前等待确认记录分页恢复当前待确认列表（页面重载/订阅恢复） */
  async function restoreFromMain(): Promise<void> {
    const pageSize = 100
    for (let pageNumber = 1; pageNumber <= 1000; pageNumber++) {
      const response = await taskListTaskConfirmRequests(pageNumber, pageSize)
      const items = response.data?.items ?? []
      for (const item of items) {
        if (item === null || item === undefined) continue
        add({
          taskId: item.taskId,
          taskName: item.taskName,
          existingWorkId: item.existingWorkId,
          existingWorkName: item.existingWorkName,
          conflictRoles: item.conflictRoles,
          confirmRequestId: item.confirmRequestId,
          round: item.round
        })
      }
      if (items.length < pageSize) break
    }
  }

  function remove(taskId: number) {
    // 答复语义为任务粒度整体决策:一次答复清理该 taskId 的全部冲突行(同任务多冲突作品各占一行)
    list.value = list.value.filter((item) => item.taskId !== taskId)
    loadingTaskIds.value.delete(taskId)
  }

  function clear() {
    list.value.splice(0, list.value.length)
    loadingTaskIds.value.clear()
  }

  function setLoading(taskId: number, loading: boolean) {
    if (loading) {
      loadingTaskIds.value.add(taskId)
    } else {
      loadingTaskIds.value.delete(taskId)
    }
  }

  function isLoading(taskId: number): boolean {
    return loadingTaskIds.value.has(taskId)
  }

  return {
    list,
    visible,
    totalCount,
    loadingTaskIds,
    add,
    restoreFromMain,
    remove,
    clear,
    setLoading,
    isLoading
  }
})
