/**
 * Task HTTP API 包装器
 * 使用 requireResponse + ApiResult 统一响应校验
 */

import { requireResponse, type ApiResult } from '../types'
import { Handler as TaskHandler } from '@bindings/github.com/library-squirrel/backend/task'
import { Handler as TaskManagerHandler } from '@bindings/github.com/library-squirrel/backend/taskManager'
import { TaskQueryDTO, CreateTaskByURLRequest, CreateTaskByURLResponse, ParentTaskSummary } from '@bindings/github.com/library-squirrel/backend/task/models'
import { TaskControlConfigDTO, TaskNotificationReminderAckRequest, TaskNotificationRemovalRequest } from '@bindings/github.com/library-squirrel/backend/taskManager/models'
import type { TaskNotificationRecoveryResult, TaskConfirmRequestPage } from '@bindings/github.com/library-squirrel/backend/taskManager/models'
import { TaskDTO } from '@bindings/github.com/lvfeng-z/library-squirrel-sdk/dto/models'
import { TaskProgressDTO, TaskProgressTreeDTO } from '@bindings/github.com/library-squirrel/backend/base/model/dto'
import { Page } from '@bindings/github.com/library-squirrel/backend/base/model/models'

// ========== 查询操作 ==========

export async function taskGetById(id: number): Promise<ApiResult<TaskDTO>> {
  return requireResponse(await TaskHandler.GetById(id), '获取任务')
}

export async function taskQueryPage(page: Page<TaskDTO>, query: TaskQueryDTO): Promise<ApiResult<Page<TaskDTO>>> {
  return requireResponse(await TaskHandler.QueryPage(page, query), '查询任务')
}

export async function taskQueryParentPage(page: Page<TaskProgressTreeDTO>, query: TaskQueryDTO): Promise<ApiResult<Page<TaskProgressTreeDTO>>> {
  return requireResponse(await TaskHandler.QueryParentPage(page, query), '查询父任务')
}

export async function taskQueryChildrenTaskPage(
  page: Page<TaskProgressTreeDTO>,
  query: TaskQueryDTO
): Promise<ApiResult<Page<TaskProgressTreeDTO>>> {
  return requireResponse(await TaskHandler.QueryChildrenTaskPage(page, query), '查询子任务')
}

export async function taskListTree(taskIds: number[], ...includeStatus: number[]): Promise<ApiResult<TaskDTO[]>> {
  const result = requireResponse(await TaskHandler.ListTaskTree(taskIds, ...includeStatus), '获取任务树')
  const data = result.data?.filter((item): item is TaskDTO => item !== null) ?? []
  return { success: true as const, msg: result.msg, data }
}

export async function taskListStatus(ids: number[]): Promise<ApiResult<TaskProgressDTO[]>> {
  const result = requireResponse(await TaskHandler.ListStatus(ids), '查询任务状态')
  const data = result.data?.filter((item): item is TaskProgressDTO => item !== null) ?? []
  return { success: true as const, msg: result.msg, data }
}

export async function taskListParentSummaries(ids: number[]): Promise<ApiResult<ParentTaskSummary[]>> {
  return requireResponse(await TaskHandler.ListParentSummaries(ids), '查询父任务汇总')
}

// ========== 增删改操作 ==========

export async function taskSave(task: TaskDTO): Promise<ApiResult<number>> {
  return requireResponse(await TaskHandler.Save(task), '保存任务', false)
}

export async function taskUpdate(task: TaskDTO): Promise<ApiResult<void>> {
  return requireResponse(await TaskHandler.Update(task), '更新任务', false)
}

export async function taskDelete(taskIds: number[]): Promise<ApiResult<void>> {
  return requireResponse(await TaskHandler.DeleteTask(taskIds), '删除任务', false)
}

export async function taskRefreshStatus(id: number): Promise<ApiResult<number>> {
  return requireResponse(await TaskHandler.RefreshStatus(id), '刷新任务状态')
}

export async function taskSetTreeStatus(
  taskIds: number[],
  status: number,
  includeStatus?: number[]
): Promise<ApiResult<number>> {
  return requireResponse(await TaskHandler.SetTreeStatus(taskIds, status, includeStatus ?? []), '设置任务树状态')
}

/**
 * 根据 URL 创建任务
 *
 * 显选键（插件公开 ID + 扩展点 ID）联合定位一个扩展点候选，两者均留空 = 未显选。
 * URL 命中多个候选且未显选时，响应为冲突载荷（外层成功、data.conflict 为真、data.conflictCandidates 为候选清单，
 * 首位即默认选中项，候选清单顺序由后端给定不再重排），此时后端未调用任何插件，由调用方弹出插件选择器后带键重发。
 * remember 为显选附带的「记住此选择」勾选态：路由成功后把该显选落进粘性记忆，同站点相同候选组合不再询问。
 */
export async function taskCreateByUrl(
  url: string,
  chosenPluginPublicId: string,
  chosenExtensionId: string,
  remember: boolean
): Promise<ApiResult<CreateTaskByURLResponse>> {
  const request = new CreateTaskByURLRequest({ url, chosenPluginPublicId, chosenExtensionId, remember })
  return requireResponse(await TaskHandler.CreateTaskByURL(request), '创建任务')
}

// ========== TaskManager 操作 ==========

export async function taskStartTrees(taskIds: number[]): Promise<ApiResult<void>> {
  return requireResponse(await TaskManagerHandler.StartTaskTrees(taskIds), '启动任务', false)
}

export async function taskPauseTrees(taskIds: number[]): Promise<ApiResult<void>> {
  return requireResponse(await TaskManagerHandler.PauseTaskTrees(taskIds), '暂停任务', false)
}

export async function taskResumeTrees(taskIds: number[]): Promise<ApiResult<void>> {
  return requireResponse(await TaskManagerHandler.ResumeTaskTrees(taskIds), '恢复任务', false)
}

export async function taskStopTrees(taskIds: number[]): Promise<ApiResult<void>> {
  return requireResponse(await TaskManagerHandler.StopTaskTrees(taskIds), '停止任务', false)
}

export async function taskRetryTrees(taskIds: number[]): Promise<ApiResult<void>> {
  return requireResponse(await TaskManagerHandler.RetryTaskTrees(taskIds), '重试任务', false)
}

// 插件名下运行中任务数（Processing/Pausing/Stopping/WaitingForInput），供插件停用/换版确认框明示代价
export async function taskGetActiveCountByPlugin(pluginPublicId: string): Promise<ApiResult<number>> {
  return requireResponse(await TaskManagerHandler.GetActiveTaskCount(pluginPublicId), '查询插件运行中任务数')
}

// 任务控制操作防重入配置（前端操作栏按钮冷却依据，读 config.yaml 的 task.operationCooldownMs）
export async function taskGetTaskControlConfig(): Promise<ApiResult<TaskControlConfigDTO>> {
  return requireResponse(await TaskManagerHandler.GetTaskControlConfig(), '获取任务控制配置')
}

// ========== 作品板块重执行（多选） ==========

// storeRoles 为所选资源 store_type 集合,includeWorkInfo 决定是否执行作品元数据板块
export async function taskRedownload(taskIds: number[], storeRoles: string[], includeWorkInfo: boolean): Promise<ApiResult<void>> {
  return requireResponse(await TaskManagerHandler.Redownload(taskIds, storeRoles, includeWorkInfo), '重新下载板块', false)
}

// ========== 作品替换确认 ==========

export async function taskManagerConfirmReplace(taskId: number, action: string): Promise<ApiResult<void>> {
  return requireResponse(await TaskManagerHandler.ConfirmReplace(taskId, action), '确认替换', false)
}

export async function taskManagerConfirmReplaceBatch(taskIds: number[], action: string): Promise<ApiResult<void>> {
  return requireResponse(await TaskManagerHandler.ConfirmReplaceBatch(taskIds, action), '批量确认替换', false)
}

// ========== 应用级任务通知恢复 ==========

/** 读取指定窗口保留的活动任务摘要、终态留档与提醒确认标识 */
export async function taskGetNotificationRecovery(windowId: string): Promise<ApiResult<TaskNotificationRecoveryResult>> {
  return requireResponse(await TaskManagerHandler.GetTaskNotificationRecovery(windowId), '获取任务通知恢复数据')
}

/** 通知状态已应用且提醒已去重后确认主程序该轮次终态提醒 */
export async function taskAcknowledgeTerminalReminder(req: TaskNotificationReminderAckRequest): Promise<ApiResult<boolean>> {
  return requireResponse(await TaskManagerHandler.AcknowledgeTaskReminder(req), '确认任务终态提醒', false)
}

/** 同步终态通知删除到主程序恢复记录 */
export async function taskRemoveTerminalNotification(req: TaskNotificationRemovalRequest): Promise<ApiResult<boolean>> {
  return requireResponse(await TaskManagerHandler.RemoveTaskTerminalNotification(req), '同步终态通知删除', false)
}

/** 分页读取当前等待用户确认的冲突作品项（含子任务与确认请求标识） */
export async function taskListTaskConfirmRequests(pageNumber: number, pageSize: number): Promise<ApiResult<TaskConfirmRequestPage>> {
  return requireResponse(await TaskManagerHandler.ListTaskConfirmRequests(pageNumber, pageSize), '读取当前待确认列表')
}
