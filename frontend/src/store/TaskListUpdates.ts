import { toRaw } from 'vue'
import { requireResponse } from '@renderer/apis/http/types'
import { Handler as TaskManagerHandler } from '@bindings/github.com/library-squirrel/backend/taskManager'
import {
  TaskSubscriptionAckRequest,
  TaskSubscriptionNarrowRequest,
  TaskSubscriptionRegisterRequest,
  TaskSubscriptionRenewRequest,
  TaskSubscriptionResyncRequest,
  TaskSubscriptionScope,
  TaskSubscriptionScopeKind,
  TaskSubscriptionUnregisterRequest
} from '@bindings/github.com/library-squirrel/backend/taskManager/models'
import type {
  TaskSubscriptionNarrowResult,
  TaskSubscriptionRecord,
  TaskSubscriptionRegisterRequest as TaskSubscriptionRegisterRequestType
} from '@bindings/github.com/library-squirrel/backend/taskManager/models'
import type { TaskProgressDTO } from '@bindings/github.com/library-squirrel/backend/base/model/dto'

type TaskListListener = (ids: ReadonlySet<number>) => void

const listenersByStore = new WeakMap<object, Set<TaskListListener>>()
// 任务列表行内容变更时钟：每次向 Store 订阅者发布变化自增，并按任务 ID 记录最近一次变化序号。
// 页面查询基线与订阅版合流时，只有查询开始之后变化的行才用 Store 值覆盖查询基线。
let taskListChangeClock = 0
let lastChangeSequenceByStore = new WeakMap<object, Map<number, number>>()

export function getTaskListChangeClock(): number {
  return taskListChangeClock
}

export function getTaskLastChangeSequence(store: object, id: number): number {
  return lastChangeSequenceByStore.get(toRaw(store))?.get(id) ?? 0
}

export function subscribeTaskListUpdates(store: object, listener: TaskListListener): () => void {
  const key = toRaw(store)
  let listeners = listenersByStore.get(key)
  if (!listeners) {
    listeners = new Set()
    listenersByStore.set(key, listeners)
  }
  listeners.add(listener)
  return () => listeners.delete(listener)
}

export function publishTaskListUpdates(store: object, ids: ReadonlySet<number>): void {
  if (ids.size === 0) return
  // Pinia 开发工具会为 action 的 this 增加一层代理，订阅与变化序号按原始 Store 对象记录。
  const key = toRaw(store)
  taskListChangeClock += 1
  let sequences = lastChangeSequenceByStore.get(key)
  if (!sequences) {
    sequences = new Map<number, number>()
    lastChangeSequenceByStore.set(key, sequences)
  }
  for (const id of ids) sequences.set(id, taskListChangeClock)
  listenersByStore.get(key)?.forEach((listener) => listener(ids))
}

export function hasTaskListChange(previous: TaskProgressDTO | undefined, next: TaskProgressDTO): boolean {
  return !previous ||
    previous.task?.status !== next.task?.status ||
    previous.total !== next.total ||
    previous.finished !== next.finished
}

export function updateTaskListProgress(
  target: TaskProgressDTO,
  update: { total?: number | null; finished?: number | null }
): boolean {
  let changed = false
  if (update.total != null && target.total !== update.total) {
    target.total = update.total
    changed = true
  }
  if (update.finished != null && target.finished !== update.finished) {
    target.finished = update.finished
    changed = true
  }
  return changed
}

// ========== 任务分页订阅客户端 ==========
//
// 窗口身份与 WebView 会话代次：window.name 为每个浏览上下文独有，页面重载后仍保留，
// 每次加载代次加一；主程序按（窗口身份、代次）隔离旧页面遗留的订阅与待发批次。
// 任务页控制器持有当前页范围的订阅：登记→读取当前页→按页成员任务 ID 收窄，收窄响应中的
// 带版本当前运行态先写入任务状态存储，页面行随后按行版本取较新值；页面失效、漏批缺口、
// 续期过期或桥接异常时只重取当前持有范围，同一范围的恢复查询在服务端同时只允许一次。

export interface TaskSubscriptionPartPayload {
  subscriptionId?: string
  seq?: number
  records?: TaskSubscriptionRecord[] | null
  resync?: boolean
  pageInvalidated?: boolean
}

export interface TaskSubscriptionBatchPayload {
  windowId?: string
  sessionGeneration?: number
  batchId?: number
  batchKind?: string
  parts?: TaskSubscriptionPartPayload[] | null
}

export type TaskSubscriptionRecordHandler = (records: TaskSubscriptionRecord[]) => void

let recordHandler: TaskSubscriptionRecordHandler | null = null
let notificationRecordHandler: TaskSubscriptionRecordHandler | null = null

// MainIpcListener 注入：把订阅记录按父/子路由到对应任务状态存储（记录按行版本应用）。
export function setTaskSubscriptionRecordHandler(handler: TaskSubscriptionRecordHandler | null): void {
  recordHandler = handler
}

// MainIpcListener 注入：应用级通知消费方接收通知范围（父任务摘要与独立任务）的订阅记录。
export function setTaskNotificationRecordHandler(handler: TaskSubscriptionRecordHandler | null): void {
  notificationRecordHandler = handler
}

interface SubscriptionIdentity {
  windowId: string
  sessionGeneration: number
}

let subscriptionIdentity: SubscriptionIdentity | null = null

function createWindowId(): string {
  if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
    return `webview-${crypto.randomUUID()}`
  }
  return `webview-${Date.now().toString(36)}-${Math.random().toString(36).slice(2)}`
}

function loadOrCreateIdentity(): SubscriptionIdentity {
  let parsed: { windowId?: unknown; sessionGeneration?: unknown } | null = null
  try {
    const raw = typeof window !== 'undefined' ? window.name : ''
    if (raw !== '') parsed = JSON.parse(raw) as { windowId?: unknown; sessionGeneration?: unknown }
  } catch {
    parsed = null
  }
  const windowId = typeof parsed?.windowId === 'string' && parsed.windowId !== ''
    ? parsed.windowId
    : createWindowId()
  const previous = typeof parsed?.sessionGeneration === 'number' && Number.isFinite(parsed.sessionGeneration)
    ? parsed.sessionGeneration
    : 0
  const identity = { windowId, sessionGeneration: previous + 1 }
  try {
    if (typeof window !== 'undefined') window.name = JSON.stringify(identity)
  } catch {
    // window.name 不可写时退化为当前页面内身份（旧订阅按期限回收）
  }
  return identity
}

function currentIdentity(): SubscriptionIdentity {
  if (subscriptionIdentity === null) subscriptionIdentity = loadOrCreateIdentity()
  return subscriptionIdentity
}

let sessionPromise: Promise<boolean> | null = null
let sessionEstablished = false
let subscriptionSupported = true

function isTaskSubscriptionUnavailable(error: unknown): boolean {
  const message = error instanceof Error ? error.message : String(error ?? '')
  return message.includes('任务订阅服务未启用') || message.includes('不支持订阅')
}

function isSubscriptionGone(error: unknown): boolean {
  const message = error instanceof Error ? error.message : String(error ?? '')
  return message.includes('任务订阅不存在') || message.includes('WebView 会话')
}

// ensureTaskSubscriptionSession 以当前代次建立会话（带空订阅列表的注销同时使上一代次的
// 订阅与待发批次失效）。当前桌面推送模式不支持订阅时返回 false，调用方回退为仅查询。
export function ensureTaskSubscriptionSession(): Promise<boolean> {
  if (sessionEstablished) return Promise.resolve(subscriptionSupported)
  if (sessionPromise !== null) return sessionPromise
  sessionPromise = (async () => {
    const identity = currentIdentity()
    try {
      await requireResponse(await TaskManagerHandler.UnregisterTaskSubscriptions(
        new TaskSubscriptionUnregisterRequest({
          windowId: identity.windowId,
          sessionGeneration: identity.sessionGeneration,
          subscriptionIds: []
        })
      ), '建立任务订阅会话', false)
      sessionEstablished = true
      subscriptionSupported = true
      return true
    } catch (error) {
      if (isTaskSubscriptionUnavailable(error)) {
        sessionEstablished = true
        subscriptionSupported = false
        return false
      }
      return false
    } finally {
      sessionPromise = null
    }
  })()
  return sessionPromise
}

interface PageSubscriptionOptions<T> {
  scope: TaskSubscriptionScope
  subscriptionId?: string
  // load 读取当前页：首次打开不写入调用方数据，刷新时由调用方把新行落到当前页；
  // trackAll 通知范围下作为恢复/重连时的主程序基线读取
  load: (isRefresh: boolean) => Promise<T>
  idsOf?: (result: T) => number[]
  // trackAll 通知范围：不按页面成员收窄，持续接收范围内全部任务记录
  trackAll?: boolean
  // 收窄补发的当前运行态（带版本，不经过批次序号）：页面行在查询基线后直接应用，
  // 即使 Store 中已有同版本值未再发布变更也能把运行态同步到新行
  onCatchUp?: (records: TaskSubscriptionRecord[]) => void
}

export interface TaskPageSubscriptionController<T> {
  open(): Promise<T | undefined>
  release(): Promise<void>
  readonly supported: boolean
  readonly subscriptionId: string | undefined
}

interface PageSubscriptionState {
  open: boolean
  refresh: boolean
  resync: boolean
  reregister: boolean
}

const entries = new Map<string, PageSubscriptionEntry<unknown>>()

class PageSubscriptionEntry<T> {
  private readonly scope: TaskSubscriptionScope
  private readonly load: (isRefresh: boolean) => Promise<T>
  private readonly idsOf: ((result: T) => number[]) | undefined
  private readonly trackAll: boolean
  private readonly onCatchUp: ((records: TaskSubscriptionRecord[]) => void) | undefined
  private id: string
  private lastSeq = 0
  private membershipVersion = 0
  private supported = false
  private released = false
  private running = false
  private scheduled = false
  private resyncing = false
  private queue: Promise<void> = Promise.resolve()
  private latestResult: T | undefined
  private pending: PageSubscriptionState = { open: false, refresh: false, resync: false, reregister: false }

  constructor(options: PageSubscriptionOptions<T>) {
    this.scope = options.scope
    this.load = options.load
    this.idsOf = options.idsOf
    this.trackAll = options.trackAll === true
    this.onCatchUp = options.onCatchUp
    this.id = options.subscriptionId ?? ''
  }

  get subscriptionId(): string | undefined {
    return this.id === '' ? undefined : this.id
  }

  get isSupported(): boolean {
    return this.supported
  }

  get isReleased(): boolean {
    return this.released
  }

  private hasPending(): boolean {
    return this.pending.open || this.pending.refresh || this.pending.resync || this.pending.reregister
  }

  private enqueue(task: () => Promise<void>): Promise<void> {
    const run = this.queue.then(task, task)
    this.queue = run.then(() => undefined, () => undefined)
    return run
  }

  async open(): Promise<T | undefined> {
    await this.enqueue(async () => { await this.openInternal() })
    if (!this.supported) return this.latestResult
    if (this.released) return undefined
    return this.latestResult
  }

  private async openInternal(): Promise<void> {
    this.running = true
    try {
      if (this.released) return
      const available = await ensureTaskSubscriptionSession()
      if (this.released) return
      if (!available) {
        this.supported = false
        this.latestResult = await this.load(false)
        return
      }
      try {
        await this.register()
      } catch (error) {
        this.supported = false
        if (isTaskSubscriptionUnavailable(error)) subscriptionSupported = false
        this.latestResult = await this.load(false)
        return
      }
      if (this.released) {
        await this.unregister()
        return
      }
      this.supported = true
      entries.set(this.id, this as unknown as PageSubscriptionEntry<unknown>)
      ensureRenewTimer()
      this.pending.open = true
      await this.processPending()
    } finally {
      this.running = false
      if (this.released) {
        if (entries.get(this.id) === (this as unknown as PageSubscriptionEntry<unknown>)) entries.delete(this.id)
      } else if (this.hasPending()) {
        this.scheduleProcess()
      }
    }
  }

  private async register(): Promise<void> {
    const identity = currentIdentity()
    const request = new TaskSubscriptionRegisterRequest({
      windowId: identity.windowId,
      sessionGeneration: identity.sessionGeneration,
      subscriptionId: this.id === '' ? undefined : this.id,
      scope: this.scope,
      trackAll: this.trackAll
    })
    const response = requireResponse(await TaskManagerHandler.RegisterTaskSubscription(
      request as TaskSubscriptionRegisterRequestType
    ), '登记任务订阅')
    const data = response.data
    this.id = data.subscriptionId
    this.lastSeq = data.seq ?? 0
    this.membershipVersion = data.membershipVersion ?? 0
    if (this.released) {
      await this.unregister()
      return
    }
    entries.set(this.id, this as unknown as PageSubscriptionEntry<unknown>)
    this.supported = true
    ensureRenewTimer()
  }

  private async narrow(ids: number[]): Promise<TaskSubscriptionNarrowResult> {
    const identity = currentIdentity()
    const response = requireResponse(await TaskManagerHandler.NarrowTaskSubscription(
      new TaskSubscriptionNarrowRequest({
        windowId: identity.windowId,
        sessionGeneration: identity.sessionGeneration,
        subscriptionId: this.id,
        taskIds: ids,
        observedMembershipVersion: this.membershipVersion
      })
    ), '收窄任务订阅')
    return response.data
  }

  private async loadAndNarrowLoop(commit: boolean): Promise<void> {
    if (this.trackAll) {
      // 通知范围全量跟踪：只读取主程序基线/恢复数据，不按页成员收窄
      const result = await this.load(commit)
      if (!this.released) this.latestResult = result
      return
    }
    for (let attempt = 0; attempt < 5 && !this.released; attempt++) {
      const result = await this.load(commit)
      if (this.released) return
      this.latestResult = result
      const ids = this.idsOf ? this.idsOf(result) : []
      const narrowed = await this.narrow(ids)
      if (this.released) return
      if (narrowed.pageInvalidated) continue
      this.applyNarrowResult(narrowed)
      return
    }
    if (!this.released) {
      // 查询期间成员持续变化：保留当前页内容，稍后重新读取
      this.pending.refresh = true
      this.scheduleProcess()
    }
  }

  private applyNarrowResult(result: TaskSubscriptionNarrowResult): void {
    if (result.catchUp && result.catchUp.length > 0) {
      if (recordHandler !== null) recordHandler(result.catchUp)
      this.onCatchUp?.(result.catchUp)
    }
    this.lastSeq = Math.max(this.lastSeq, result.seq ?? 0)
    if (typeof result.membershipVersion === 'number') this.membershipVersion = result.membershipVersion
  }

  private async beginResync(): Promise<boolean> {
    const identity = currentIdentity()
    const response = requireResponse(await TaskManagerHandler.BeginTaskSubscriptionResync(
      new TaskSubscriptionResyncRequest({
        windowId: identity.windowId,
        sessionGeneration: identity.sessionGeneration,
        subscriptionId: this.id
      })
    ), '申请任务订阅恢复查询')
    return response.data.started
  }

  private async abortResync(): Promise<void> {
    const identity = currentIdentity()
    try {
      await TaskManagerHandler.AbortTaskSubscriptionResync(new TaskSubscriptionResyncRequest({
        windowId: identity.windowId,
        sessionGeneration: identity.sessionGeneration,
        subscriptionId: this.id
      }))
    } catch {
      // 订阅已不存在时占位随订阅回收
    }
  }

  private async processPending(): Promise<void> {
    for (let round = 0; round < 8 && !this.released && this.supported; round++) {
      let didWork = false
      if (this.pending.reregister) {
        this.pending.reregister = false
        await this.register()
        this.pending.refresh = true
        didWork = true
      }
      if (this.released) return
      if (this.pending.open) {
        this.pending.open = false
        didWork = true
        await this.loadAndNarrowLoop(false)
      }
      if (this.pending.resync) {
        this.pending.resync = false
        this.pending.refresh = false
        didWork = true
        if (!this.resyncing) {
          this.resyncing = true
          let started = false
          try {
            started = await this.beginResync()
            if (started) {
              await this.loadAndNarrowLoop(true)
              // 通知范围没有 Narrow 收尾，读到新基线后显式释放同范围的恢复占位，避免后续缺口不再恢复
              if (this.trackAll) await this.abortResync()
            }
          } catch (error) {
            if (started) await this.abortResync()
            throw error
          } finally {
            this.resyncing = false
          }
        }
      }
      if (this.pending.refresh) {
        this.pending.refresh = false
        didWork = true
        await this.loadAndNarrowLoop(true)
      }
      if (!didWork) return
    }
    if (this.hasPending()) this.scheduleProcess()
  }

  private scheduleProcess(): void {
    if (this.released || !this.supported || this.running || this.scheduled) return
    this.scheduled = true
    void this.enqueue(async () => {
      this.scheduled = false
      if (this.released) return
      this.running = true
      try {
        await this.processPending()
      } finally {
        this.running = false
        if (this.hasPending()) this.scheduleProcess()
      }
    }).catch((error) => this.handleBackgroundError(error))
  }

  private handleBackgroundError(error: unknown): void {
    if (isTaskSubscriptionUnavailable(error)) {
      subscriptionSupported = false
      this.supported = false
      if (this.id !== '' && entries.get(this.id) === (this as unknown as PageSubscriptionEntry<unknown>)) {
        entries.delete(this.id)
      }
      stopRenewTimerIfIdle()
      return
    }
    if (isSubscriptionGone(error)) {
      this.pending.reregister = true
      this.scheduleProcess()
      return
    }
    console.warn('任务订阅页面刷新失败', error)
  }

  handlePart(part: TaskSubscriptionPartPayload): void {
    if (this.released || !this.supported) return
    const seq = part.seq ?? 0
    if (seq <= this.lastSeq) return
    const gap = seq > this.lastSeq + 1
    this.lastSeq = seq
    if (part.records && part.records.length > 0) {
      if (this.trackAll) {
        if (notificationRecordHandler !== null) notificationRecordHandler(part.records)
      } else if (recordHandler !== null) {
        recordHandler(part.records)
      }
    }
    if (part.pageInvalidated) this.pending.refresh = true
    if (part.resync || gap) this.pending.resync = true
    if (this.pending.refresh || this.pending.resync) this.scheduleProcess()
  }

  requestRefresh(): void {
    if (this.released || !this.supported) return
    this.pending.refresh = true
    this.scheduleProcess()
  }

  requestResync(): void {
    if (this.released || !this.supported) return
    this.pending.resync = true
    this.scheduleProcess()
  }

  requestReregister(): void {
    if (this.released) return
    if (!this.supported) return
    this.pending.reregister = true
    this.scheduleProcess()
  }

  private async unregister(): Promise<void> {
    const id = this.id
    if (id === '') return
    if (entries.get(id) === (this as unknown as PageSubscriptionEntry<unknown>)) entries.delete(id)
    const identity = currentIdentity()
    try {
      await TaskManagerHandler.UnregisterTaskSubscriptions(new TaskSubscriptionUnregisterRequest({
        windowId: identity.windowId,
        sessionGeneration: identity.sessionGeneration,
        subscriptionIds: [id]
      }))
    } catch {
      // 桥接丢失时由订阅期限兜底回收
    }
    stopRenewTimerIfIdle()
  }

  async release(): Promise<void> {
    if (this.released) return
    this.released = true
    this.pending = { open: false, refresh: false, resync: false, reregister: false }
    if (this.id !== '') await this.unregister()
    stopRenewTimerIfIdle()
  }

  markReleasedWithoutUnregister(): void {
    this.released = true
    this.pending = { open: false, refresh: false, resync: false, reregister: false }
  }
}

// createTaskPageSubscription 创建当前页范围的订阅控制器（同步返回，随后 open 完成登记与基线读取）。
export function createTaskPageSubscription<T>(options: PageSubscriptionOptions<T>): TaskPageSubscriptionController<T> {
  const entry = new PageSubscriptionEntry<T>(options)
  return {
    open: () => entry.open(),
    release: () => entry.release(),
    get supported() { return entry.isSupported },
    get subscriptionId() { return entry.subscriptionId }
  }
}

// getTaskSubscriptionWindowId 当前 WebView 窗口身份（主程序按窗口保留通知摘要与终态留档）。
export function getTaskSubscriptionWindowId(): string | undefined {
  if (typeof window === 'undefined') return undefined
  try {
    return currentIdentity().windowId
  } catch {
    return undefined
  }
}

// subscribeTaskNotifications 建立应用级通知订阅：跟踪全部活跃父任务摘要与独立任务，
// 不随任务管理页面释放；恢复/重连时由 recover 读取主程序的基线数据。
export function subscribeTaskNotifications(
  recover: () => Promise<void>
): TaskPageSubscriptionController<void> {
  const scope = new TaskSubscriptionScope({
    kind: TaskSubscriptionScopeKind.TaskSubscriptionScopeNotification,
    parentId: 0,
    statusFiltered: false
  })
  return createTaskPageSubscription<void>({
    scope,
    trackAll: true,
    load: async () => { await recover() },
    idsOf: () => []
  })
}

// handleTaskSubscriptionBatch 处理主程序推送的任务订阅批次：只处理本窗口当前代次；
// 批次内各分片按订阅序号应用，发现缺口时只请求受影响订阅重新同步。
export function handleTaskSubscriptionBatch(raw: unknown): void {
  if (raw === null || raw === undefined) return
  const batch = raw as TaskSubscriptionBatchPayload
  const identity = currentIdentity()
  if (batch.windowId !== identity.windowId || batch.sessionGeneration !== identity.sessionGeneration) return
  const parts = batch.parts ?? []
  for (const part of parts) {
    if (typeof part.subscriptionId !== 'string') continue
    const entry = entries.get(part.subscriptionId)
    if (entry) entry.handlePart(part)
  }
  if (typeof batch.batchId === 'number' && batch.batchId > 0) {
    void ackTaskSubscriptionBatch(batch.batchId)
  }
}

async function ackTaskSubscriptionBatch(batchId: number): Promise<void> {
  const identity = currentIdentity()
  try {
    await TaskManagerHandler.AckTaskSubscriptionBatch(new TaskSubscriptionAckRequest({
      windowId: identity.windowId,
      sessionGeneration: identity.sessionGeneration,
      batchId
    }))
  } catch {
    // 确认失败由下一轮续期恢复提示或重新登记兜底
  }
}

const RENEW_INTERVAL_MS = 10_000
let renewTimer: ReturnType<typeof setInterval> | null = null
let renewing = false
let renewFailureCount = 0

function ensureRenewTimer(): void {
  if (renewTimer !== null) return
  renewTimer = setInterval(() => { void renewTaskSubscriptions() }, RENEW_INTERVAL_MS)
}

function stopRenewTimerIfIdle(): void {
  if (entries.size > 0) return
  if (renewTimer !== null) {
    clearInterval(renewTimer)
    renewTimer = null
  }
}

async function renewTaskSubscriptions(): Promise<void> {
  if (renewing) return
  const active = Array.from(entries.values()).filter((entry) => !entry.isReleased && entry.isSupported)
  if (active.length === 0 || !sessionEstablished || !subscriptionSupported) return
  renewing = true
  try {
    const identity = currentIdentity()
    const subscriptionIds = active
      .map((entry) => entry.subscriptionId)
      .filter((id): id is string => typeof id === 'string' && id !== '')
    if (subscriptionIds.length === 0) return
    const response = requireResponse(await TaskManagerHandler.RenewTaskSubscriptions(
      new TaskSubscriptionRenewRequest({
        windowId: identity.windowId,
        sessionGeneration: identity.sessionGeneration,
        subscriptionIds
      })
    ), '续期任务订阅')
    const expired = new Set(response.data.expired ?? [])
    const resyncIds = new Set(response.data.resyncSubscriptionIds ?? [])
    for (const entry of active) {
      const id = entry.subscriptionId
      if (id === undefined) continue
      if (expired.has(id)) entry.requestReregister()
      else if (resyncIds.has(id)) entry.requestResync()
    }
    renewFailureCount = 0
  } catch (error) {
    if (isTaskSubscriptionUnavailable(error)) {
      subscriptionSupported = false
      return
    }
    renewFailureCount++
    if (renewFailureCount >= 2) {
      renewFailureCount = 0
      // 桥接连续异常：按当前持有范围重新登记并读取基线
      for (const entry of active) entry.requestReregister()
    }
  } finally {
    renewing = false
  }
}

let sessionInitialized = false
let unloading = false

function unregisterAllForUnload(): void {
  if (unloading) return
  unloading = true
  const identity = currentIdentity()
  const subscriptionIds = Array.from(entries.keys())
  entries.clear()
  if (renewTimer !== null) {
    clearInterval(renewTimer)
    renewTimer = null
  }
  try {
    void TaskManagerHandler.UnregisterTaskSubscriptions(new TaskSubscriptionUnregisterRequest({
      windowId: identity.windowId,
      sessionGeneration: identity.sessionGeneration,
      subscriptionIds
    }))
  } catch {
    // 关闭路径不等待；订阅期限兜底
  }
}

function handleVisibilityResume(): void {
  if (typeof document !== 'undefined' && document.visibilityState === 'visible' && entries.size > 0) {
    void renewTaskSubscriptions()
  }
}

// initTaskSubscriptionSession 建立当前窗口会话并安装回收/续期监听（应用入口调用一次）。
export function initTaskSubscriptionSession(): void {
  if (sessionInitialized) return
  sessionInitialized = true
  void ensureTaskSubscriptionSession()
  if (typeof window !== 'undefined') {
    window.addEventListener('beforeunload', unregisterAllForUnload)
    window.addEventListener('pagehide', unregisterAllForUnload)
  }
  if (typeof document !== 'undefined') {
    document.addEventListener('visibilitychange', handleVisibilityResume)
  }
}

// getActiveTaskSubscriptionCount 当前页面持有的订阅数（运行期核对回收用）。
export function getActiveTaskSubscriptionCount(): number {
  return entries.size
}

// isTaskSubscriptionSupported 当前桌面推送模式是否支持任务订阅（显式回退旧快照模式时为 false）。
export function isTaskSubscriptionSupported(): boolean {
  return subscriptionSupported
}

// resetTaskSubscriptionSessionForTesting 模拟 WebView 重载：丢弃本页面内登记与代次缓存。
export function resetTaskSubscriptionSessionForTesting(): void {
  for (const entry of entries.values()) entry.markReleasedWithoutUnregister()
  entries.clear()
  if (renewTimer !== null) {
    clearInterval(renewTimer)
    renewTimer = null
  }
  taskListChangeClock = 0
  lastChangeSequenceByStore = new WeakMap<object, Map<number, number>>()
  subscriptionIdentity = null
  sessionPromise = null
  sessionEstablished = false
  subscriptionSupported = true
  sessionInitialized = false
  renewing = false
  renewFailureCount = 0
  unloading = false
}
