import { useTaskNotificationStore, useTaskStore } from '@renderer/store/UseTaskStore.ts'
import { ElMessage, ElMessageBox } from 'element-plus'
import { useParentTaskStore } from '@renderer/store/UseParentTaskStore.ts'
import ConfirmConfig from '@renderer/model/util/ConfirmConfig.ts'
import GotoPageConfig from '@renderer/model/util/GotoPageConfig.ts'
import { askGotoPage } from '@renderer/utils/PageUtil.ts'
import TaskScheduleDTO from '@renderer/model/dto/TaskScheduleDTO.ts'
import { initSlotSyncListener } from '@renderer/composables/useSlotSyncListener'
import { useReplaceConfirmStore } from '@renderer/store/UseReplaceConfirmStore'
import { useChangeConfirmStore, changeKindName } from '@renderer/store/UseChangeConfirmStore'
import { onMergeEvent } from '@renderer/composables/useMergeProgress'
import { useShareStore } from '@renderer/store/UseShareStore'
import { useShareReceiveStore } from '@renderer/store/UseShareReceiveStore'
import { useWorkdirStatusStore } from '@renderer/store/UseWorkdirStatusStore.ts'
import { shareConsumePendingLink } from '@renderer/apis/http/wrappers/share'
import { Events } from '@wailsio/runtime'
import { TaskSnapshotDTO } from '@bindings/github.com/library-squirrel/backend/taskManager/models.js'
import {
  handleTaskSubscriptionBatch,
  initTaskSubscriptionSession,
  setTaskNotificationRecordHandler,
  setTaskSubscriptionRecordHandler,
  subscribeTaskNotifications
} from '@renderer/store/TaskListUpdates'
import { observeNotificationRemove } from '@renderer/store/UseNotificationStore.ts'

// 自动修复聚合提示：短时间内多起自动处理合并为一条提示（避免弹窗刷屏；详见日志为单一真相源）
let autoHandledCount = 0
let autoHandledTimer: ReturnType<typeof setTimeout> | null = null

function pushAutoHandledNotice() {
  autoHandledCount += 1
  if (autoHandledTimer !== null) return
  autoHandledTimer = setTimeout(() => {
    const count = autoHandledCount
    autoHandledCount = 0
    autoHandledTimer = null
    ElMessage({
      message: `已自动处理 ${count} 条外部变更，详见日志`,
      type: 'success'
    })
  }, 800)
}

export function iniListener() {
  // 任务订阅批次：记录按父/子路由到任务状态存储（按行版本应用），页面订阅由列表控制器持有
  setTaskSubscriptionRecordHandler((records) => {
    const childRecords = records.filter((record) => record.parent !== true)
    const parentRecords = records.filter((record) => record.parent === true)
    if (childRecords.length > 0) useTaskStore().applySubscriptionRecords(childRecords)
    if (parentRecords.length > 0) useParentTaskStore().applySubscriptionRecords(parentRecords)
  })
  Events.On('task-subscription-events', (event: any) => {
    handleTaskSubscriptionBatch(event.data)
  })
  setTaskNotificationRecordHandler((records) => {
    useTaskNotificationStore().applySubscriptionRecords(records)
  })
  // 通知中心的数据源独立于任务管理页面：应用级订阅持续跟踪父任务摘要与独立任务，
  // 页面重载/订阅重连时从主程序恢复活动任务、终态留档与当前待确认列表
  observeNotificationRemove((id) => useTaskNotificationStore().handleNotificationRemoved(id))
  initTaskSubscriptionSession()
  void subscribeTaskNotifications(async () => {
    await useTaskNotificationStore().restoreFromMain()
  }).open()

  // 子任务事件（统一 topic，同 topic FIFO 保证事件顺序）
  Events.On('task-events', (event: any) => {
    const { type, data } = event.data as { type: string; data: any }
    switch (type) {
      case 'updateTask':
        useTaskStore().updateTask(data as any[])
        break
      case 'updateSchedule':
        useTaskStore().updateTaskSchedule((data as any[]).map((d: any) => new TaskScheduleDTO(d)))
        break
      case 'removeTask':
        useTaskStore().removeTask(data as number[])
        break
    }
  })

  // 父任务事件（统一 topic，同 topic FIFO 保证事件顺序）
  Events.On('parent-events', (event: any) => {
    const { type, data } = event.data as { type: string; data: any }
    switch (type) {
      case 'updateParentTask':
        useParentTaskStore().updateParentTask(data as any[])
        break
      case 'updateParentSchedule':
        useParentTaskStore().updateParentTaskSchedule((data as any[]).map((d: any) => new TaskScheduleDTO(d)))
        break
      case 'removeParentTask':
        useParentTaskStore().removeParentTask(data as number[])
        break
    }
  })

  // 合并事件（独立 topic，与任务面板解耦；阶段1 合并不进 taskManager 控制面）
  Events.On('merge-events', (event: any) => {
    const { type, data } = event.data as { type: string; data: any }
    onMergeEvent(type, data)
  })

  // 分享事件（独立 topic，分享发布进度/完成/会话状态/深链到达）
  Events.On('share-events', (event: any) => {
    const { type, data } = event.data as { type: string; data: any }
    switch (type) {
      case 'receive-link':
        // 深链到达：打开接收分享对话框（链接预填），并清空后端待处理缓存
        // （事件送达即前端已就绪，缓存使命完成——防下次启动被消费式拉取重复打开）
        useShareReceiveStore().openWith(data as string)
        void shareConsumePendingLink()
        break
      case 'dial-quota-full':
        // 接收拨号配额耗尽：频繁启动/暂停耗尽速率配额，门控阻塞至窗口滑出（自恢复瞬态）。
        // 后端已冷却去重（10s 内至多一次），此处轻提示让用户知道在等配额而非卡死
        ElMessage({
          message: '接收拨号配额已耗尽，正在等待恢复（约 1 分钟）。频繁启动/暂停会快速消耗配额，请勿频繁操作。',
          type: 'warning',
          duration: 5000
        })
        break
      default:
        useShareStore().onShareEvent(type, data)
    }
  })
  // 冷启动深链兜底：深链事件可能先于前端就绪（本监听注册）而丢失，消费式拉取缓存的
  // 待处理链接（空串=无）
  void shareConsumePendingLink().then((link: string) => {
    if (link !== '') useShareReceiveStore().openWith(link)
  })

  // 分享会话快照兜底：「分享」菜单红点与分享视图会话区的数据引导（启动复原的 state
  // 事件可能先于本监听注册发出；此后由 share-events 持续维护）
  void useShareStore().loadSessions().catch((e) => console.warn('拉取分享会话失败', e))

  // 兼容：setTask / setParentTask（后端当前未发射，保留监听以备将来使用）
  Events.On('taskStatus-setTask', (event: any) => {
    const taskList = event.data as any[]
    useTaskStore().setTask(taskList)
  })

  Events.On('parentTaskStatus-setParentTask', (event: any) => {
    const taskList = event.data as any[]
    useParentTaskStore().setParentTask(taskList)
  })

  // 任务状态快照（旧快照推送回退路径：后端防抖推送实时快照 + 移除缓冲区）
  Events.On('task-snapshot', (event: any) => {
    const snapshot = TaskSnapshotDTO.createFrom(event.data)
    useTaskNotificationStore().applySnapshot(snapshot)
    useTaskStore().loadSnapshot(snapshot.tasks, snapshot.removedTasks)
    useParentTaskStore().loadSnapshot(snapshot.parentTasks, snapshot.removedParentTasks)
  })

  // 作品重复检测 - Wails Events
  Events.On('taskStatus-duplicateDetected', (event: any) => {
    const data = event.data as {
      taskId: number
      taskName: string
      existingWorkId: number
      existingWorkName: string
      conflictRoles?: string[] | null
      confirmRequestId?: string
      round?: number
    }
    useReplaceConfirmStore().add(data)
  })

  // 工作目录外部文件变更 - Wails Events（待用户确认修复：移动/删除；store 域资源文件与 backup 域保管清单行）
  Events.On('fsmonitor:change', (event: any) => {
    const data = event.data as {
      id: number
      domain: number
      kind: number
      fromPath: string
      toPath: string
      storeId: number
      backupId: number
      /** 是否已由自动修复模式处理（true 时不入队，前端改为聚合提示） */
      autoHandled?: boolean
    }
    // 已自动处理：不弹确认框，聚合提示（计数防抖合并批量）
    if (data.autoHandled === true) {
      pushAutoHandledNotice()
      return
    }
    useChangeConfirmStore().add({
      id: data.id,
      domain: data.domain,
      kind: data.kind,
      kindName: changeKindName(data.domain, data.kind),
      fromPath: data.fromPath,
      toPath: data.toPath,
      storeId: data.storeId,
      backupId: data.backupId
    })
  })

  // 工作目录未配置（后端统一发射口：任何模块在请求期拒绝时触发，payload 携发现来源模块名）
  // → 升常驻横幅引导前往设置（初始判定不经此通道，走 MainLayout 挂载时的拉取）
  Events.On('workdir:unconfigured', (event: any) => {
    const data = event.data as { source?: string }
    useWorkdirStatusStore().onUnconfiguredEvent(data?.source ?? '')
  })

  // 工作目录变更（监控运行期间改目录：fsmonitor 已暂停监控）→ 提示重启生效
  Events.On('fsmonitor:workdir-changed', () => {
    ElMessage({
      message: '工作目录已变更，文件监控已暂停，重启应用后生效',
      type: 'warning',
      duration: 6000
    })
  })

  // 自定义确认弹窗 - Wails Events
  Events.On('custom-confirm', async (event: any) => {
    const { confirmId, config } = event.data as { confirmId: string; config: ConfirmConfig }
    try {
      await ElMessageBox.confirm(config.msg, config.title, {
        confirmButtonText: config.confirmButtonText,
        cancelButtonText: config.cancelButtonText,
        type: config.type
      })
      await Events.Emit('custom-confirm-echo', { confirmId, result: true })
    } catch {
      await Events.Emit('custom-confirm-echo', { confirmId, result: false })
    }
  })

  // 跳转页面
  Events.On('goto-page', (event: any) => {
    const config = event.data as GotoPageConfig
    askGotoPage(config)
  })

  // 初始化插槽同步监听器
  initSlotSyncListener()
}
