import { ref } from 'vue'
import { TaskOperationCodeEnum } from '@renderer/constants/TaskOperationCodeEnum.ts'
import { TaskStatusEnum } from '@renderer/constants/TaskStatusEnum.ts'
import { taskApi } from '@renderer/apis/http'
import { ElMessage, ElMessageBox } from 'element-plus'
import { TaskProgressTreeDTO } from '@bindings/github.com/library-squirrel/backend/base/model/dto'

// ===== 运行态删除统一确认（后端删除编排：命中运行态先停止+有界等待终态再删除） =====
// 运行集口径与后端一致：Processing/Waiting
function isRunningTaskRow(row: TaskProgressTreeDTO): boolean {
  const status = row.taskProgress?.task?.status
  return status === TaskStatusEnum.PROCESSING || status === TaskStatusEnum.WAITING
}

/** 行集合内是否含运行态（Processing/Waiting）任务 */
export function hasRunningTaskRows(rows: TaskProgressTreeDTO[]): boolean {
  return rows.some(isRunningTaskRow)
}

// 含运行态行时弹统一确认；全非运行态直接放行（既有删除交互不变）。取消返回 false
async function confirmDeleteRunningRows(rows: TaskProgressTreeDTO[]): Promise<boolean> {
  if (!hasRunningTaskRows(rows)) return true
  try {
    await ElMessageBox.confirm('任务运行中，将停止任务并删除，是否继续？', '删除任务', {
      type: 'warning',
      confirmButtonText: '停止并删除',
      cancelButtonText: '取消'
    })
    return true
  } catch {
    return false
  }
}

// ===== 操作防重入守卫（模块级单例，跨组件共享）=====
// 任务树 ID → 处于「上一次操作未返回（IPC 在途）或冷却期」的集合：期间该树操作按钮不可再点，
// 点击被静默忽略。目的：压制高频启停——启停风暴反复重拨会烧尽收件拨号配额
// （DialCoordinator 速率门控，阻塞至窗口滑出表现为进度 30-60s 不动）。
const inFlightTreeIds = ref(new Set<number>())
// 冷却时长（毫秒）+ 在途守卫是否等待 IPC 响应：后端 config.yaml 的 task 段，懒加载一次；
// cooldownMs 0=不启用、waitResponse false=操作提交即放行不等响应（均开发者调试放开）。
// 缺省 1500 / true
const DEFAULT_OP_COOLDOWN_MS = 1500
const DEFAULT_OP_WAIT_RESPONSE = true
interface OpGuardConfig {
  cooldownMs: number
  waitResponse: boolean
}
let guardConfigPromise: Promise<OpGuardConfig> | undefined
function getOpGuardConfig(): Promise<OpGuardConfig> {
  if (!guardConfigPromise) {
    guardConfigPromise = taskApi
      .taskGetTaskControlConfig()
      .then((res) => ({
        cooldownMs: res.data?.operationCooldownMs ?? DEFAULT_OP_COOLDOWN_MS,
        waitResponse: res.data?.operationWaitResponse ?? DEFAULT_OP_WAIT_RESPONSE
      }))
      .catch(() => ({ cooldownMs: DEFAULT_OP_COOLDOWN_MS, waitResponse: DEFAULT_OP_WAIT_RESPONSE }))
  }
  return guardConfigPromise
}

// 行按钮在途态（操作栏消费：按钮 loading/禁用，反馈「禁止再次操作」）
export function isOpInFlight(taskId: number): boolean {
  return inFlightTreeIds.value.has(taskId)
}

// 单树守卫执行：在途或冷却期内忽略本次操作并返回 false；否则加入集合执行，
// 冷却期后再放行（返回 true）。冷却期 = 操作返回后仍保留禁止窗口。
// waitResponse=false 时不等待 IPC 响应（提交即视为完成，异常仍以 ElMessage 反馈），
// 供高频启停测试连续下发；forceWait=true 的调用（删除）不受其影响——副作用依赖操作真实完成
async function runGuarded(taskId: number, op: () => Promise<unknown>, forceWait = false): Promise<boolean> {
  if (inFlightTreeIds.value.has(taskId)) return false
  const { cooldownMs, waitResponse } = await getOpGuardConfig()
  if (inFlightTreeIds.value.has(taskId)) return false // 取配置期间被并发操作抢占
  inFlightTreeIds.value.add(taskId)
  const release = () => {
    if (cooldownMs > 0) {
      setTimeout(() => inFlightTreeIds.value.delete(taskId), cooldownMs)
    } else {
      inFlightTreeIds.value.delete(taskId)
    }
  }
  try {
    if (waitResponse || forceWait) {
      await op()
    } else {
      op().catch((e: any) => ElMessage.error(`任务操作失败：${e?.message ?? e}`))
    }
    return true
  } catch (e: any) {
    // 操作失败必须可见：后端部分失败/不可暂停/不存在等错误如实上抛（部分成功的结果
    // 由后端保留——失败子任务按实际状态呈现，不得当作全批成功）。在途态由 finally 释放
    ElMessage.error(`任务操作失败：${e?.message ?? e}`)
    return false
  } finally {
    release()
  }
}

// 批量守卫执行：任一棵在途/冷却则整批忽略；执行期整批在途，冷却期后逐个放行。
// waitResponse/forceWait 语义同 runGuarded
async function runGuardedBatch(taskIds: number[], op: () => Promise<unknown>, forceWait = false): Promise<boolean> {
  if (taskIds.length === 0) return false
  const blocked = taskIds.some((id) => inFlightTreeIds.value.has(id))
  if (blocked) return false
  const { cooldownMs, waitResponse } = await getOpGuardConfig()
  if (taskIds.some((id) => inFlightTreeIds.value.has(id))) return false
  taskIds.forEach((id) => inFlightTreeIds.value.add(id))
  const release = () => {
    taskIds.forEach((id) => {
      if (cooldownMs > 0) {
        setTimeout(() => inFlightTreeIds.value.delete(id), cooldownMs)
      } else {
        inFlightTreeIds.value.delete(id)
      }
    })
  }
  try {
    if (waitResponse || forceWait) {
      await op()
    } else {
      op().catch((e: any) => ElMessage.error(`任务操作失败：${e?.message ?? e}`))
    }
    return true
  } catch (e: any) {
    // 批量操作失败必须可见（错误经 requireResponse 抛出——含后端部分失败的目标清单），
    // 成功子任务保持实际状态；在途态由 finally 释放
    ElMessage.error(`任务操作失败：${e?.message ?? e}`)
    return false
  } finally {
    release()
  }
}

/**
 * 任务操作组合式函数：封装任务控制栏通用的操作分发逻辑。
 * 后端控制接口已批量化（taskIds []），单行操作传 [id]、批量传多 id。「查看」与「删除后副作用」由调用方注入。
 * 「运行」按钮融合开始/继续：按任务状态分流（Paused/Pausing→恢复保留进度，其余→启动/终态重跑）。
 */
export function useTaskOperations() {
  // 行任务 id
  function getRowTaskId(row: TaskProgressTreeDTO): number {
    return Number(row?.taskProgress?.task?.id ?? 0)
  }
  // 重试任务（保留各任务已记录的执行模式）
  async function retryTasks(rows: TaskProgressTreeDTO[]): Promise<void> {
    const ids = rows.map(getRowTaskId)
    if (ids.length === 0) return
    try {
      await taskApi.taskRetryTrees(ids)
    } catch (e: any) {
      ElMessage.error(`重试任务失败：${e.message}`)
    }
  }
  // 启动或恢复任务（按状态分流）：Paused/Pausing→恢复（保留进度），其余→启动（Created 启动/终态重跑）
  async function startOrResumeTasks(rows: TaskProgressTreeDTO[]): Promise<void> {
    const paused: number[] = []
    const others: number[] = []
    for (const row of rows) {
      const status = row.taskProgress?.task?.status
      if (status === TaskStatusEnum.PAUSED || status === TaskStatusEnum.PAUSING) {
        paused.push(getRowTaskId(row))
      } else {
        others.push(getRowTaskId(row))
      }
    }
    try {
      if (paused.length > 0) await taskApi.taskResumeTrees(paused)
      if (others.length > 0) await taskApi.taskStartTrees(others)
    } catch (e: any) {
      ElMessage.error(`启动/恢复任务失败：${e.message}`)
    }
  }
  // 终态板块单独重执行（单行 V1 专属，保留 row 入参）
  async function redownloadSections(row: TaskProgressTreeDTO, storeRoles: string[], includeWorkInfo: boolean): Promise<void> {
    try {
      await taskApi.taskRedownload([getRowTaskId(row)], storeRoles, includeWorkInfo)
    } catch (e: any) {
      ElMessage.error(`重新下载板块失败：${e.message}`)
    }
  }
  // 批量删除任务
  async function deleteTasks(rows: TaskProgressTreeDTO[]): Promise<void> {
    const ids = rows.map(getRowTaskId)
    if (ids.length === 0) return
    try {
      await taskApi.taskDelete(ids)
    } catch (e: any) {
      ElMessage.error(e.message)
    }
  }
  /**
   * 构造操作栏点击分发函数（单行，V1 用）。
   * onView：查看；onDeleted：删除后副作用（仅删除真正执行后触发）。
   * START 走 startOrResume（V1 对 Created 发 START→启动；Paused 由 V1 直接发 RESUME 走恢复分支）。
   * 控制类操作（开始/暂停/恢复/重试/重下/取消/删除）统一经 runGuarded：在途或冷却期内禁止再次操作。
   */
  function buildOperationHandler(opts: {
    onView: (row: TaskProgressTreeDTO) => void
    onDeleted?: (row: TaskProgressTreeDTO) => void
  }) {
    return async function handleOperation(
      row: TaskProgressTreeDTO,
      code: TaskOperationCodeEnum,
      storeRoles?: string[],
      includeWorkInfo?: boolean
    ): Promise<void> {
      const taskId = getRowTaskId(row)
      switch (code) {
        case TaskOperationCodeEnum.VIEW:
          opts.onView(row)
          break
        case TaskOperationCodeEnum.START:
          await runGuarded(taskId, () => startOrResumeTasks([row]))
          break
        case TaskOperationCodeEnum.PAUSE:
          await runGuarded(taskId, () => taskApi.taskPauseTrees([taskId]))
          break
        case TaskOperationCodeEnum.RESUME:
          await runGuarded(taskId, () => taskApi.taskResumeTrees([taskId]))
          break
        case TaskOperationCodeEnum.RETRY:
          await runGuarded(taskId, () => retryTasks([row]))
          break
        case TaskOperationCodeEnum.REDOWNLOAD:
          await runGuarded(taskId, () => redownloadSections(row, storeRoles ?? [], includeWorkInfo ?? false))
          break
        case TaskOperationCodeEnum.CANCEL:
          await runGuarded(taskId, () => taskApi.taskStopTrees([taskId]))
          break
        case TaskOperationCodeEnum.DELETE:
          if (!(await confirmDeleteRunningRows([row]))) break
          if (await runGuarded(taskId, () => deleteTasks([row]), true)) {
            opts.onDeleted?.(row)
          }
          break
        default:
          break
      }
    }
  }
  /**
   * 构造批量操作分发函数（标题栏 TaskControlBar 用）。
   * 「运行」融合开始/继续（START→startOrResume 按状态分流）；按钮组仅运行/暂停/删除。
   * 批量操作经 runGuardedBatch：任一棵在途/冷却则整批忽略。
   * 返回是否真正执行（DELETE 运行态确认被取消时 false，调用方据此跳过删除后副作用）。
   */
  function buildBatchHandler(opts: { onDone?: () => void }) {
    return async function handleBatch(
      rows: TaskProgressTreeDTO[],
      code: TaskOperationCodeEnum
    ): Promise<boolean> {
      const ids = rows.map(getRowTaskId)
      switch (code) {
        case TaskOperationCodeEnum.START:
          await runGuardedBatch(ids, () => startOrResumeTasks(rows))
          break
        case TaskOperationCodeEnum.PAUSE:
          await runGuardedBatch(ids, () => taskApi.taskPauseTrees(ids))
          break
        case TaskOperationCodeEnum.DELETE:
          if (!(await confirmDeleteRunningRows(rows))) return false
          await runGuardedBatch(ids, () => deleteTasks(rows), true)
          break
        default:
          break
      }
      opts.onDone?.()
      return true
    }
  }

  return { getRowTaskId, retryTasks, startOrResumeTasks, redownloadSections, deleteTasks, buildOperationHandler, buildBatchHandler }
}
