import { mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { defineComponent, h, nextTick, reactive, watch } from 'vue'
import { Page } from '@bindings/github.com/library-squirrel/backend/base/model'
import { TaskProgressDTO, TaskProgressTreeDTO } from '@bindings/github.com/library-squirrel/backend/base/model/dto'
import { TaskDTO } from '@bindings/github.com/lvfeng-z/library-squirrel-sdk/dto'
import { TaskStatusEnum } from '@renderer/constants/TaskStatusEnum'
import {
  createTaskPageSubscription,
  getActiveTaskSubscriptionCount,
  handleTaskSubscriptionBatch,
  resetTaskSubscriptionSessionForTesting,
  setTaskNotificationRecordHandler,
  setTaskSubscriptionRecordHandler,
  subscribeTaskListUpdates,
  subscribeTaskNotifications
} from '@renderer/store/TaskListUpdates'
import { useParentTaskStore } from '@renderer/store/UseParentTaskStore'
import { useTaskNotificationStore, useTaskStore } from '@renderer/store/UseTaskStore'
import { useReplaceConfirmStore } from '@renderer/store/UseReplaceConfirmStore'
import { TaskSubscriptionScope, TaskSubscriptionScopeKind } from '@bindings/github.com/library-squirrel/backend/taskManager/models'
import TaskList from './TaskList.vue'
import SlotSearchTable from './SlotSearchTable.vue'
import TaskOperationBar from './TaskOperationBarActiveV1.vue'

const notifications = vi.hoisted(() => ({
  add: vi.fn(() => 'notification-1'),
  update: vi.fn(),
  remove: vi.fn(),
  announce: vi.fn()
}))
const listParentSummaries = vi.hoisted(() => vi.fn())
const getNotificationRecovery = vi.hoisted(() => vi.fn())
const acknowledgeTerminalReminder = vi.hoisted(() => vi.fn())
const removeTerminalNotification = vi.hoisted(() => vi.fn())
const listTaskConfirmRequests = vi.hoisted(() => vi.fn())
const taskManagerHandler = vi.hoisted(() => ({
  RegisterTaskSubscription: vi.fn(),
  NarrowTaskSubscription: vi.fn(),
  RenewTaskSubscriptions: vi.fn(),
  AckTaskSubscriptionBatch: vi.fn(),
  UnregisterTaskSubscriptions: vi.fn(),
  BeginTaskSubscriptionResync: vi.fn(),
  AbortTaskSubscriptionResync: vi.fn(),
  GetTaskSubscriptionStats: vi.fn()
}))

vi.mock('@renderer/store/UseNotificationStore.ts', () => ({ useNotificationStore: () => notifications }))
vi.mock('@renderer/store/UseReminderStore.ts', () => ({ useReminderStore: () => notifications }))
vi.mock('@renderer/apis/http', () => ({ siteQuerySelectItemPageBySiteName: vi.fn() }))
vi.mock('@renderer/apis/http/wrappers/task', () => ({
  taskListParentSummaries: listParentSummaries,
  taskGetNotificationRecovery: getNotificationRecovery,
  taskAcknowledgeTerminalReminder: acknowledgeTerminalReminder,
  taskRemoveTerminalNotification: removeTerminalNotification,
  taskListTaskConfirmRequests: listTaskConfirmRequests
}))
vi.mock('@renderer/composables/useTaskOperations', () => ({
  isOpInFlight: () => false,
  useTaskOperations: () => ({ buildOperationHandler: () => vi.fn() })
}))
vi.mock('@bindings/github.com/library-squirrel/backend/taskManager', () => ({ Handler: taskManagerHandler }))

function snapshot(id: number, status: TaskStatusEnum, finished = 0, total = 8) {
  return { id, taskName: `任务 ${id}`, status, finished, total }
}

function collectChanges(store: object): number[][] {
  const changes: number[][] = []
  subscribeTaskListUpdates(store, (ids) => changes.push([...ids]))
  return changes
}

function deferred<T>() {
  let resolve!: (value: T) => void
  const promise = new Promise<T>((complete) => { resolve = complete })
  return { promise, resolve }
}

it('只提交最新的分页和子行回包，旧加载结束后不触碰新表格', async () => {
  type Row = { id: number; label: string }
  const old = { id: 1, label: '旧父行' }
  const current = { id: 1, label: '新父行' }
  const oldPage = deferred<Page<Row>>()
  const currentPage = deferred<Page<Row>>()
  const oldChildren = deferred<Row[]>()
  const currentChildren = deferred<Row[]>()
  const newerChildren = deferred<Row[]>()
  const search = vi.fn().mockReturnValueOnce(oldPage.promise).mockReturnValueOnce(currentPage.promise)
  const treeLoad = vi.fn().mockReturnValueOnce(oldChildren.promise)
    .mockReturnValueOnce(currentChildren.promise).mockReturnValueOnce(newerChildren.promise)
  const tableStub = defineComponent({
    name: 'TableStub',
    props: ['data', 'treeLoad'],
    setup(_, { expose }) {
      expose({ clearSelection: vi.fn() })
      return () => h('div')
    }
  })
  const wrapper = mount(SlotSearchTable, {
    props: { data: [old], dataKey: 'id', page: new Page<Row>(), search, treeLoad, treeLazy: true,
      selectable: false, multiSelect: false },
    global: { stubs: { SlotDataTable: tableStub, SearchToolbar: true, ElScrollbar: true, ElPagination: true } }
  })
  const getTable = () => wrapper.findComponent(tableStub)
  const oldResolve = vi.fn()
  const oldLoad = getTable().props('treeLoad')(old, {}, oldResolve)
  const searchBefore = wrapper.vm.doSearch()
  const searchAfter = wrapper.vm.doSearch()
  currentPage.resolve(new Page<Row>({ data: [current], dataCount: 1 }))
  await searchAfter
  await nextTick()
  expect(getTable().props('data')).toEqual([current])
  expect(oldResolve).toHaveBeenCalledExactlyOnceWith([])

  const supersededResolve = vi.fn()
  const currentResolve = vi.fn()
  const superseded = getTable().props('treeLoad')(current, {}, supersededResolve)
  const currentLoad = getTable().props('treeLoad')(current, {}, currentResolve)
  newerChildren.resolve([{ id: 2, label: '最新子行' }])
  await currentLoad
  currentChildren.resolve([{ id: 2, label: '较早子行' }])
  oldChildren.resolve([{ id: 2, label: '旧页子行' }])
  oldPage.resolve(new Page<Row>({ data: [old], dataCount: 9 }))
  await Promise.all([superseded, oldLoad, searchBefore])
  expect(oldResolve).toHaveBeenCalledTimes(1)
  expect(supersededResolve).not.toHaveBeenCalled()
  expect(currentResolve).toHaveBeenCalledExactlyOnceWith([{ id: 2, label: '最新子行' }])
  expect(wrapper.emitted('childrenLoaded')).toEqual([[current, [{ id: 2, label: '最新子行' }]]])
  expect(getTable().props('data')).toEqual([current])
  expect(wrapper.props('page').dataCount).toBe(1)
  wrapper.unmount()
})

let lastSubscriptionId = ''
let subscriptionSerial = 0

function subscriptionRecord(
  id: number,
  status: TaskStatusEnum,
  options: {
    version?: number; round?: number; total?: number; finished?: number; parent?: boolean;
    parentId?: number; taskName?: string; taskType?: string
  } = {}
) {
  return {
    id,
    parentId: options.parentId ?? 0,
    parent: options.parent ?? false,
    taskName: options.taskName ?? `任务 ${id}`,
    taskType: options.taskType,
    status,
    total: options.total ?? 10,
    finished: options.finished ?? 0,
    version: options.version ?? 1,
    round: options.round ?? 1,
    removed: false
  }
}

function subscriptionIdentity(): { windowId: string; sessionGeneration: number } {
  return JSON.parse(window.name) as { windowId: string; sessionGeneration: number }
}

async function flushMicrotasks(rounds = 20): Promise<void> {
  for (let i = 0; i < rounds; i++) await Promise.resolve()
}

function installSubscriptionBackend(): void {
  subscriptionSerial = 0
  lastSubscriptionId = ''
  taskManagerHandler.UnregisterTaskSubscriptions.mockImplementation(async (req: any) => ({
    success: true, msg: 'success', data: { unregistered: req?.subscriptionIds ?? [] }
  }))
  taskManagerHandler.RegisterTaskSubscription.mockImplementation(async (req: any) => {
    subscriptionSerial += 1
    lastSubscriptionId = req?.subscriptionId || `sub-${subscriptionSerial}`
    return {
      success: true, msg: 'success',
      data: {
        windowId: req.windowId,
        sessionGeneration: req.sessionGeneration,
        subscriptionId: lastSubscriptionId,
        scope: req.scope,
        seq: 0,
        membershipVersion: 1,
        trackedIds: [],
        catchUp: []
      }
    }
  })
  taskManagerHandler.NarrowTaskSubscription.mockImplementation(async (req: any) => ({
    success: true, msg: 'success',
    data: {
      subscriptionId: req.subscriptionId,
      seq: 0,
      membershipVersion: 1,
      trackedIds: req.taskIds ?? [],
      catchUp: [],
      pageInvalidated: false
    }
  }))
  taskManagerHandler.RenewTaskSubscriptions.mockImplementation(async (req: any) => ({
    success: true, msg: 'success',
    data: {
      windowId: req.windowId,
      sessionGeneration: req.sessionGeneration,
      renewed: req.subscriptionIds ?? [],
      expired: [],
      resyncSubscriptionIds: [],
      sequences: {}
    }
  }))
  taskManagerHandler.AckTaskSubscriptionBatch.mockResolvedValue({
    success: true, msg: 'success', data: { acked: true, batchKind: 'normal' }
  })
  taskManagerHandler.BeginTaskSubscriptionResync.mockResolvedValue({
    success: true, msg: 'success', data: { started: true, seq: 0, membershipVersion: 1 }
  })
  taskManagerHandler.AbortTaskSubscriptionResync.mockResolvedValue({ success: true, msg: 'success', data: null })
  taskManagerHandler.GetTaskSubscriptionStats.mockResolvedValue({ success: true, msg: 'success', data: null })
  getNotificationRecovery.mockResolvedValue({
    success: true, msg: 'success', data: { windowId: '', active: [], terminals: [] }
  })
  acknowledgeTerminalReminder.mockResolvedValue({ success: true, msg: 'success', data: true })
  removeTerminalNotification.mockResolvedValue({ success: true, msg: 'success', data: true })
  listTaskConfirmRequests.mockResolvedValue({
    success: true, msg: 'success', data: { items: [], total: 0, pageNumber: 1, pageSize: 100 }
  })
}

beforeEach(() => {
  setActivePinia(createPinia())
  vi.clearAllMocks()
  vi.useFakeTimers()
  window.name = ''
  resetTaskSubscriptionSessionForTesting()
  installSubscriptionBackend()
  setTaskSubscriptionRecordHandler((records) => {
    const childRecords = records.filter((record) => record.parent !== true)
    const parentRecords = records.filter((record) => record.parent === true)
    if (childRecords.length > 0) useTaskStore().applySubscriptionRecords(childRecords)
    if (parentRecords.length > 0) useParentTaskStore().applySubscriptionRecords(parentRecords)
  })
  setTaskNotificationRecordHandler((records) => {
    useTaskNotificationStore().applySubscriptionRecords(records)
  })
})

afterEach(() => {
  resetTaskSubscriptionSessionForTesting()
  vi.useRealTimers()
})

describe('任务列表变更信号', () => {
  it('开发工具代理下执行的 Store action 仍通知原 Store 的订阅者', () => {
    for (const store of [useTaskStore(), useParentTaskStore()]) {
      const changes = collectChanges(store)
      const actionReceiver = new Proxy(store, {})
      actionReceiver.loadSnapshot([snapshot(1, TaskStatusEnum.PROCESSING)], [])
      actionReceiver.loadSnapshot([snapshot(1, TaskStatusEnum.PROCESSING, 4)], [])
      expect(store.getTask(1)).toMatchObject({ task: { status: TaskStatusEnum.PROCESSING }, finished: 4 })
      expect(changes).toEqual([[1], [1]])
    }
  })

  it('两种快照只发布变化、新增及消失的 ID，任务名称不影响列表刷新', () => {
    for (const store of [useTaskStore(), useParentTaskStore()]) {
      const changes = collectChanges(store)
      const running = snapshot(1, TaskStatusEnum.PROCESSING)
      const unchanged = snapshot(2, TaskStatusEnum.PAUSED)
      store.loadSnapshot([running, unchanged], [])
      store.loadSnapshot([running, { ...unchanged, taskName: '新名称' }], [])
      store.loadSnapshot([{ ...running, finished: 1 }, snapshot(3, TaskStatusEnum.WAITING)], [])
      expect(changes).toEqual([[1, 2], [1, 3, 2]])
    }
  })

  it('逐事件路径逐批发布，缺省值保留旧进度且 0 覆盖旧值', () => {
    const child = useTaskStore()
    const parent = useParentTaskStore()
    const childChanges = collectChanges(child)
    const parentChanges = collectChanges(parent)
    const running = snapshot(1, TaskStatusEnum.PROCESSING)
    const paused = snapshot(1, TaskStatusEnum.PAUSED)

    child.setTask([running])
    parent.setParentTask([running])
    child.updateTaskSchedule([{ id: 1, total: 10, finished: 5 }])
    parent.updateParentTaskSchedule([{ id: 1, total: 10, finished: 5 }])
    child.updateTaskSchedule([{ id: 1, finished: 0 }])
    parent.updateParentTaskSchedule([{ id: 1, finished: 0 }])
    child.updateTaskSchedule([{ id: 1, finished: 0 }])
    parent.updateParentTaskSchedule([{ id: 1, finished: 0 }])
    child.updateTask([paused])
    parent.updateParentTask([paused])

    for (const store of [child, parent]) {
      expect(store.getTask(1)).toMatchObject({ task: { status: TaskStatusEnum.PAUSED }, total: 10, finished: 0 })
    }
    expect(childChanges).toEqual([[1], [1], [1], [1]])
    expect(parentChanges).toEqual(childChanges)

    child.removeTask([1, 1])
    parent.removeParentTask([1, 1])
    vi.advanceTimersByTime(300)
    expect(childChanges).toEqual([[1], [1], [1], [1], [1], [1]])
    expect(parentChanges).toEqual(childChanges)
  })

  it('任务行快照保留移除缓冲终态，但不再由任务行 store 维护通知', () => {
    for (const store of [useTaskStore(), useParentTaskStore()]) {
      const changes = collectChanges(store)
      const running = snapshot(1, TaskStatusEnum.PROCESSING, 4)
      const done = snapshot(1, TaskStatusEnum.FINISHED, 8)
      store.loadSnapshot([running], [])
      store.loadSnapshot([done], [done, done])
      store.loadSnapshot([], [])
      expect(store.getTask(1)?.task?.status).toBe(TaskStatusEnum.FINISHED)
      expect(changes).toEqual([[1], [1]])
      vi.advanceTimersByTime(300)
      store.loadSnapshot([], [done])
      expect(store.getTask(1)).toBeUndefined()
      expect(changes).toEqual([[1], [1], [1]])
    }
    expect(notifications.add).not.toHaveBeenCalled()
    expect(notifications.update).not.toHaveBeenCalled()
    expect(notifications.announce).not.toHaveBeenCalled()
    expect(notifications.remove).not.toHaveBeenCalled()
  })

  it('通知消费方按父任务聚合终态，移除缓冲与重复快照不重复提醒', () => {
    const taskNotification = useTaskNotificationStore()
    const running = {
      id: 100, taskName: '相册', status: TaskStatusEnum.PROCESSING,
      total: 30, finished: 18, parentId: 0, round: 1, version: 1
    }
    const done = { ...running, status: TaskStatusEnum.FINISHED, finished: 30, version: 2 }
    taskNotification.applySnapshot({ parentTasks: [running], removedParentTasks: [] })
    expect(notifications.add).toHaveBeenCalledTimes(1)
    expect(notifications.add).toHaveBeenLastCalledWith(expect.objectContaining({
      title: '相册',
      statusText: '执行中',
      progress: { current: 18, total: 30 }
    }))
    taskNotification.applySnapshot({ parentTasks: [done], removedParentTasks: [done] })
    expect(notifications.update).toHaveBeenCalledWith('notification-1', expect.objectContaining({
      terminal: true,
      statusText: '已完成',
      progress: { current: 30, total: 30 }
    }))
    expect(notifications.announce).toHaveBeenCalledTimes(1)
    taskNotification.applySnapshot({ parentTasks: [], removedParentTasks: [done] })
    expect(notifications.announce).toHaveBeenCalledTimes(1)
    expect(notifications.remove).not.toHaveBeenCalled()
  })

  it('状态标签、操作与字节进度使用同一行数据，移除后保留终态', async () => {
    const row = reactive(new TaskProgressTreeDTO({
      taskProgress: new TaskProgressDTO({ task: new TaskDTO({ id: 1 }), total: 12 })
    }))
    const localPinia = createPinia()
    const store = useTaskStore(localPinia)
    const pendingPage = deferred<Page<TaskProgressTreeDTO>>()
    const tableStub = defineComponent({
      props: ['search'],
      setup: (_, { slots }) => () => h('div', slots.default?.())
    })
    const wrapper = mount(TaskList, {
      props: { data: [row], page: new Page<TaskProgressTreeDTO>(), search: () => pendingPage.promise },
      global: {
        plugins: [localPinia],
        renderStubDefaultSlot: true,
        stubs: {
          SlotSearchTable: tableStub,
          ElTableColumn: defineComponent({
            setup: (_, { slots }) => () => h('div', slots.default?.({ row }))
          }),
          ElButtonGroup: true,
          ElButton: true,
          ElTooltip: true,
          ElPopover: true,
          ElCheckbox: true,
          ElCheckboxGroup: true,
          ElInput: true,
          ElCol: true,
          ElOption: true,
          ElRow: true,
          ElSelect: true,
          ElTag: true,
          ElProgress: defineComponent({
            props: ['percentage'],
            setup: (props, { slots }) => () => h('div', { 'data-progress': props.percentage },
              slots.default?.({ percentage: props.percentage }))
          }),
          StatusTag: true
        }
      }
    })
    expect(wrapper.find('status-tag-stub').attributes('status')).toBe('task-created')
    expect(wrapper.findComponent(TaskOperationBar).props('displayProgress')).toBe(row.taskProgress)
    const statuses = vi.fn()
    const finished = vi.fn()
    const stopStatus = watch(() => row.taskProgress?.task?.status, statuses, { flush: 'sync' })
    const stopFinished = watch(() => row.taskProgress?.finished, finished, { flush: 'sync' })
    store.setTask([snapshot(1, TaskStatusEnum.WAITING)])
    store.setTask([snapshot(1, TaskStatusEnum.PROCESSING)])
    store.updateTaskSchedule([{ id: 1, finished: 4 }])
    store.updateTaskSchedule([{ id: 1, finished: 0 }])
    expect(statuses).not.toHaveBeenCalled()
    vi.advanceTimersByTime(20)
    await nextTick()
    expect(statuses).toHaveBeenCalledTimes(1)
    expect(finished).toHaveBeenCalledTimes(1)
    store.updateTaskSchedule([{ id: 1, total: 12, finished: 0 }])
    vi.advanceTimersByTime(20)
    expect(finished).toHaveBeenCalledTimes(1)
    expect(wrapper.find('status-tag-stub').attributes('status')).toBe('task-processing')
    expect(wrapper.find('el-tooltip-stub[content="暂停"]').exists()).toBe(true)
    expect(wrapper.text()).toContain('0.00 B / 12.00 B')
    const pageResult = wrapper.findComponent(tableStub).props('search')(new Page<TaskProgressTreeDTO>())
    store.loadSnapshot([], [snapshot(1, TaskStatusEnum.FINISHED, 12, 12)])
    vi.advanceTimersByTime(300)
    const staleRow = new TaskProgressTreeDTO({
      taskProgress: new TaskProgressDTO({ task: new TaskDTO({ id: 1, status: TaskStatusEnum.PROCESSING }) })
    })
    pendingPage.resolve(new Page<TaskProgressTreeDTO>({ data: [staleRow] }))
    await pageResult
    expect(staleRow.taskProgress).toMatchObject({ task: { status: TaskStatusEnum.FINISHED }, finished: 12 })
    await nextTick()
    expect(wrapper.find('status-tag-stub').attributes('status')).toBe('task-completed')
    expect(wrapper.find('[data-progress="100"]').exists()).toBe(true)
    wrapper.unmount()
    stopStatus()
    stopFinished()
    store.setTask([snapshot(1, TaskStatusEnum.PROCESSING)])
    expect(row.taskProgress?.task?.status).toBe(TaskStatusEnum.FINISHED)
  })

  it('隐藏时保留待显示终态，恢复和重挂载时读取父任务汇总', async () => {
    let hidden = false
    const visibility = vi.spyOn(document, 'hidden', 'get').mockImplementation(() => hidden)
    const pinia = createPinia()
    const store = useParentTaskStore(pinia)
    const makeRow = () => reactive(new TaskProgressTreeDTO({
      hasChildren: true,
      taskProgress: new TaskProgressDTO({ task: new TaskDTO({ id: 2 }) })
    }))
    let row = makeRow()
    const suppliedPage = () => Promise.resolve(new Page<TaskProgressTreeDTO>({ data: [row] }))
    let searchResult: Promise<Page<TaskProgressTreeDTO>>
    const tableStub = defineComponent({
      props: ['search'],
      setup(props, { expose }) {
        expose({ doSearch: () => { searchResult = props.search(new Page<TaskProgressTreeDTO>()) } })
        return () => h('div')
      }
    })
    const mountList = () => mount(TaskList, {
      props: { data: [row], search: suppliedPage, page: new Page<TaskProgressTreeDTO>() },
      global: {
        plugins: [pinia],
        stubs: {
          SlotSearchTable: tableStub,
          ElTableColumn: true,
          ElInput: true,
          ElCol: true,
          ElOption: true,
          ElRow: true,
          ElSelect: true,
          ElTag: true
        }
      }
    })
    listParentSummaries.mockResolvedValue({ data: [{ id: 2, status: TaskStatusEnum.FINISHED, total: 7, finished: 7 }] })
    const wrapper = mountList()
    hidden = true
    document.dispatchEvent(new Event('visibilitychange'))
    store.loadSnapshot([], [snapshot(2, TaskStatusEnum.FINISHED, 7, 7)])
    vi.advanceTimersByTime(500)
    expect(row.taskProgress?.task?.status).toBeUndefined()
    expect(store.getTask(2)).toBeUndefined()
    hidden = false
    document.dispatchEvent(new Event('visibilitychange'))
    await searchResult!
    expect(listParentSummaries).toHaveBeenLastCalledWith([2])
    expect(row.taskProgress).toMatchObject({ task: { status: TaskStatusEnum.FINISHED }, finished: 7, total: 7 })
    wrapper.unmount()

    row = makeRow()
    const remounted = mountList()
    remounted.vm.doSearch()
    await searchResult!
    expect(row.taskProgress).toMatchObject({ task: { status: TaskStatusEnum.FINISHED }, finished: 7 })

    const pendingSummary = deferred<{ data: { id: number; status: TaskStatusEnum; total: number; finished: number }[] }>()
    listParentSummaries.mockReturnValueOnce(pendingSummary.promise)
    remounted.vm.doSearch()
    await nextTick()
    store.loadSnapshot([snapshot(2, TaskStatusEnum.PROCESSING, 2, 7)], [])
    pendingSummary.resolve({ data: [{ id: 2, status: TaskStatusEnum.FINISHED, total: 7, finished: 7 }] })
    await searchResult!
    expect(row.taskProgress).toMatchObject({ task: { status: TaskStatusEnum.PROCESSING }, finished: 2 })
    remounted.unmount()
    visibility.mockRestore()
  })
})

describe('任务页订阅生命周期', () => {
  it('初始查询期间先到的更新按行版本保留，收窄基线不覆盖较新值', async () => {
    const scope = new TaskSubscriptionScope({
      kind: TaskSubscriptionScopeKind.TaskSubscriptionScopeChildrenPage,
      parentId: 100
    })
    const loadStarted = deferred<void>()
    const releaseLoad = deferred<void>()
    let loadCount = 0
    taskManagerHandler.NarrowTaskSubscription.mockImplementationOnce(async (req: any) => ({
      success: true,
      msg: 'success',
      data: {
        subscriptionId: req.subscriptionId,
        seq: 0,
        membershipVersion: 1,
        trackedIds: req.taskIds,
        catchUp: [subscriptionRecord(7, TaskStatusEnum.PROCESSING, { version: 3, finished: 1 })],
        pageInvalidated: false
      }
    }))
    const controller = createTaskPageSubscription({
      scope,
      load: async () => {
        loadCount += 1
        if (loadCount === 1) {
          loadStarted.resolve()
          await releaseLoad.promise
        }
        return { rows: [], ids: [7] }
      },
      idsOf: (result) => result.ids
    })
    const opening = controller.open()
    await loadStarted.promise
    expect(lastSubscriptionId).not.toBe('')
    const identity = subscriptionIdentity()
    // 初始查询尚未返回时，任务已被确认完成（版本 5 高于随后收窄补发的版本 3）
    handleTaskSubscriptionBatch({
      windowId: identity.windowId,
      sessionGeneration: identity.sessionGeneration,
      batchId: 1,
      parts: [{
        subscriptionId: lastSubscriptionId,
        seq: 1,
        records: [subscriptionRecord(7, TaskStatusEnum.FINISHED, { version: 5, finished: 10 })]
      }]
    })
    expect(useTaskStore().getTask(7)).toMatchObject({ task: { status: TaskStatusEnum.FINISHED }, finished: 10 })
    releaseLoad.resolve()
    await opening
    expect(loadCount).toBe(1)
    expect(useTaskStore().getTask(7)).toMatchObject({ task: { status: TaskStatusEnum.FINISHED }, finished: 10 })
    await controller.release()
  })

  it('旧页订阅在翻页时释放，旧页响应晚到不改写当前页', async () => {
    const oldCalled = deferred<void>()
    const newCalled = deferred<void>()
    const oldPage = deferred<Page<TaskProgressTreeDTO>>()
    const newPage = deferred<Page<TaskProgressTreeDTO>>()
    const search = vi.fn()
      .mockImplementationOnce(() => { oldCalled.resolve(); return oldPage.promise })
      .mockImplementationOnce(() => { newCalled.resolve(); return newPage.promise })
    const tableStub = defineComponent({
      props: ['search'],
      setup: () => () => h('div')
    })
    const wrapper = mount(TaskList, {
      props: { data: [], page: new Page<TaskProgressTreeDTO>(), search },
      global: {
        stubs: {
          SlotSearchTable: tableStub,
          ElTableColumn: true,
          ElInput: true,
          ElCol: true,
          ElOption: true,
          ElRow: true,
          ElSelect: true,
          ElTag: true
        }
      }
    })
    const searchProp = wrapper.findComponent(tableStub).props('search') as (p: Page<TaskProgressTreeDTO>) => Promise<Page<TaskProgressTreeDTO> | undefined>
    const firstRequest = searchProp(new Page<TaskProgressTreeDTO>({ pageNumber: 1, pageSize: 10 }))
    await oldCalled.promise
    const firstSubscriptionId = lastSubscriptionId
    const secondRequest = searchProp(new Page<TaskProgressTreeDTO>({ pageNumber: 2, pageSize: 10 }))
    await newCalled.promise
    const secondSubscriptionId = lastSubscriptionId
    expect(secondSubscriptionId).not.toBe(firstSubscriptionId)
    newPage.resolve(new Page<TaskProgressTreeDTO>({ data: [], dataCount: 0 }))
    await secondRequest
    oldPage.resolve(new Page<TaskProgressTreeDTO>({ data: [], dataCount: 99 }))
    await firstRequest
    expect(getActiveTaskSubscriptionCount()).toBe(1)
    expect(taskManagerHandler.UnregisterTaskSubscriptions).toHaveBeenCalledWith(expect.objectContaining({
      subscriptionIds: [firstSubscriptionId]
    }))
    wrapper.unmount()
  })

  it('已加载子页折叠期间订阅保持，子任务完成后仍更新行数据', async () => {
    const scope = new TaskSubscriptionScope({
      kind: TaskSubscriptionScopeKind.TaskSubscriptionScopeChildrenPage,
      parentId: 100
    })
    const controller = createTaskPageSubscription({
      scope,
      load: async () => ({ rows: [], ids: [2] }),
      idsOf: (result) => result.ids
    })
    await controller.open()
    const subscriptionId = lastSubscriptionId
    const identity = subscriptionIdentity()
    expect(getActiveTaskSubscriptionCount()).toBe(1)
    handleTaskSubscriptionBatch({
      windowId: identity.windowId,
      sessionGeneration: identity.sessionGeneration,
      batchId: 2,
      parts: [{
        subscriptionId,
        seq: 1,
        records: [subscriptionRecord(2, TaskStatusEnum.FINISHED, { version: 4, finished: 10, total: 10, parentId: 100 })]
      }]
    })
    expect(useTaskStore().getTask(2)).toMatchObject({ task: { status: TaskStatusEnum.FINISHED }, finished: 10 })
    expect(getActiveTaskSubscriptionCount()).toBe(1)
    await controller.release()
    expect(getActiveTaskSubscriptionCount()).toBe(0)
    expect(taskManagerHandler.UnregisterTaskSubscriptions).toHaveBeenCalledWith(expect.objectContaining({
      subscriptionIds: [subscriptionId]
    }))
  })

  it('状态筛选页收到页面失效通知后只重新读取当前页并按新成员收窄', async () => {
    const scope = new TaskSubscriptionScope({
      kind: TaskSubscriptionScopeKind.TaskSubscriptionScopeChildrenPage,
      parentId: 100,
      statusFiltered: true
    })
    let loadCount = 0
    const controller = createTaskPageSubscription({
      scope,
      load: async () => {
        loadCount += 1
        return { rows: [], ids: loadCount === 1 ? [1] : [1, 2] }
      },
      idsOf: (result) => result.ids
    })
    await controller.open()
    const subscriptionId = lastSubscriptionId
    const identity = subscriptionIdentity()
    expect(taskManagerHandler.NarrowTaskSubscription).toHaveBeenLastCalledWith(expect.objectContaining({ taskIds: [1] }))
    handleTaskSubscriptionBatch({
      windowId: identity.windowId,
      sessionGeneration: identity.sessionGeneration,
      batchId: 3,
      parts: [{ subscriptionId, seq: 1, pageInvalidated: true }]
    })
    await flushMicrotasks()
    expect(loadCount).toBe(2)
    expect(taskManagerHandler.NarrowTaskSubscription).toHaveBeenLastCalledWith(expect.objectContaining({ taskIds: [1, 2] }))
    await controller.release()
  })

  it('批次序号缺口只对受影响订阅发起一次恢复查询', async () => {
    const scope = new TaskSubscriptionScope({
      kind: TaskSubscriptionScopeKind.TaskSubscriptionScopeChildrenPage,
      parentId: 100
    })
    const loadIds: number[][] = []
    const controller = createTaskPageSubscription({
      scope,
      load: async () => {
        const ids = loadIds.length === 0 ? [1] : [1, 2]
        loadIds.push(ids)
        return { rows: [], ids }
      },
      idsOf: (result) => result.ids
    })
    await controller.open()
    const subscriptionId = lastSubscriptionId
    const identity = subscriptionIdentity()
    // 连续两个批次都带缺口：同一范围的恢复查询合并为一次
    handleTaskSubscriptionBatch({
      windowId: identity.windowId,
      sessionGeneration: identity.sessionGeneration,
      batchId: 4,
      parts: [{ subscriptionId, seq: 3, records: [subscriptionRecord(1, TaskStatusEnum.PROCESSING, { version: 2 })] }]
    })
    handleTaskSubscriptionBatch({
      windowId: identity.windowId,
      sessionGeneration: identity.sessionGeneration,
      batchId: 5,
      parts: [{ subscriptionId, seq: 4, records: [subscriptionRecord(1, TaskStatusEnum.PROCESSING, { version: 3 })] }]
    })
    await flushMicrotasks()
    expect(taskManagerHandler.BeginTaskSubscriptionResync).toHaveBeenCalledTimes(1)
    expect(loadIds.length).toBe(2)
    expect(taskManagerHandler.NarrowTaskSubscription).toHaveBeenLastCalledWith(expect.objectContaining({ taskIds: [1, 2] }))
    await controller.release()
  })

  it('续期返回过期时重新登记并读取当前基线', async () => {
    const scope = new TaskSubscriptionScope({
      kind: TaskSubscriptionScopeKind.TaskSubscriptionScopeChildrenPage,
      parentId: 100
    })
    let loadCount = 0
    const controller = createTaskPageSubscription({
      scope,
      load: async () => {
        loadCount += 1
        return { rows: [], ids: [3] }
      },
      idsOf: (result) => result.ids
    })
    await controller.open()
    const firstSubscriptionId = lastSubscriptionId
    taskManagerHandler.RenewTaskSubscriptions.mockImplementationOnce(async (req: any) => ({
      success: true,
      msg: 'success',
      data: {
        windowId: req.windowId,
        sessionGeneration: req.sessionGeneration,
        renewed: [],
        expired: req.subscriptionIds,
        resyncSubscriptionIds: [],
        sequences: {}
      }
    }))
    await vi.advanceTimersByTimeAsync(10_000)
    await flushMicrotasks(40)
    expect(taskManagerHandler.RenewTaskSubscriptions).toHaveBeenCalledTimes(1)
    expect(taskManagerHandler.RegisterTaskSubscription).toHaveBeenCalledTimes(2)
    expect(taskManagerHandler.RegisterTaskSubscription).toHaveBeenLastCalledWith(expect.objectContaining({
      subscriptionId: firstSubscriptionId
    }))
    expect(loadCount).toBe(2)
    await controller.release()
  })

  it('WebView 重载换代次后旧代次批次不修改新页，新代次重新登记', async () => {
    const scope = new TaskSubscriptionScope({
      kind: TaskSubscriptionScopeKind.TaskSubscriptionScopeChildrenPage,
      parentId: 100
    })
    const first = createTaskPageSubscription({
      scope,
      load: async () => ({ rows: [], ids: [5] }),
      idsOf: (result) => result.ids
    })
    await first.open()
    const oldIdentity = subscriptionIdentity()
    const oldSubscriptionId = lastSubscriptionId
    // 模拟 WebView 强制重载：页面内登记与代次缓存丢弃，window.name 保留使代次递增
    resetTaskSubscriptionSessionForTesting()
    handleTaskSubscriptionBatch({
      windowId: oldIdentity.windowId,
      sessionGeneration: oldIdentity.sessionGeneration,
      batchId: 9,
      parts: [{
        subscriptionId: oldSubscriptionId,
        seq: 1,
        records: [subscriptionRecord(5, TaskStatusEnum.FINISHED, { version: 9 })]
      }]
    })
    expect(useTaskStore().getTask(5)).toBeUndefined()
    expect(taskManagerHandler.AckTaskSubscriptionBatch).not.toHaveBeenCalled()

    const second = createTaskPageSubscription({
      scope,
      load: async () => ({ rows: [], ids: [5] }),
      idsOf: (result) => result.ids
    })
    await second.open()
    const newIdentity = subscriptionIdentity()
    expect(newIdentity.sessionGeneration).toBe(oldIdentity.sessionGeneration + 1)
    expect(taskManagerHandler.RegisterTaskSubscription).toHaveBeenLastCalledWith(expect.objectContaining({
      sessionGeneration: newIdentity.sessionGeneration
    }))
    expect(taskManagerHandler.UnregisterTaskSubscriptions).toHaveBeenCalledWith(expect.objectContaining({
      sessionGeneration: newIdentity.sessionGeneration,
      subscriptionIds: []
    }))
    handleTaskSubscriptionBatch({
      windowId: newIdentity.windowId,
      sessionGeneration: newIdentity.sessionGeneration,
      batchId: 10,
      parts: [{
        subscriptionId: lastSubscriptionId,
        seq: 1,
        records: [subscriptionRecord(5, TaskStatusEnum.FINISHED, { version: 9 })]
      }]
    })
    expect(useTaskStore().getTask(5)).toMatchObject({ task: { status: TaskStatusEnum.FINISHED } })
    expect(taskManagerHandler.AckTaskSubscriptionBatch).toHaveBeenCalledWith(expect.objectContaining({ batchId: 10 }))
    await second.release()
  })

  it('页面刷新查询基线不被旧父任务 Store 行覆盖，后续订阅版本仍能更新', async () => {
    useParentTaskStore().applySubscriptionRecords([
      subscriptionRecord(5, TaskStatusEnum.PROCESSING, { parent: true, version: 1, round: 12, total: 4, finished: 1 })
    ])
    const row = reactive(new TaskProgressTreeDTO({
      hasChildren: true,
      taskProgress: new TaskProgressDTO({ task: new TaskDTO({ id: 5, status: TaskStatusEnum.CREATED }) })
    }))
    listParentSummaries.mockResolvedValue({
      data: [{ id: 5, status: TaskStatusEnum.CREATED, total: 4, finished: 0 }]
    })
    const search = vi.fn(async () => new Page<TaskProgressTreeDTO>({ data: [row], dataCount: 1 }))
    const tableStub = defineComponent({ props: ['search'], setup: () => () => h('div') })
    const wrapper = mount(TaskList, {
      props: { data: [], page: new Page<TaskProgressTreeDTO>(), search },
      global: {
        stubs: {
          SlotSearchTable: tableStub,
          ElTableColumn: true,
          ElInput: true,
          ElCol: true,
          ElOption: true,
          ElRow: true,
          ElSelect: true,
          ElTag: true
        }
      }
    })
    const searchProp = wrapper.findComponent(tableStub).props('search') as
      (p: Page<TaskProgressTreeDTO>) => Promise<Page<TaskProgressTreeDTO> | undefined>
    await searchProp(new Page<TaskProgressTreeDTO>({ pageNumber: 1, pageSize: 10 }))
    // 真实表格会把查询结果写回 data，触发 registerRows 合流
    await wrapper.setProps({ data: [row] })
    await nextTick()
    expect(row.taskProgress).toMatchObject({ task: { status: TaskStatusEnum.CREATED }, total: 4, finished: 0 })
    const identity = subscriptionIdentity()
    handleTaskSubscriptionBatch({
      windowId: identity.windowId,
      sessionGeneration: identity.sessionGeneration,
      batchId: 40,
      parts: [{
        subscriptionId: lastSubscriptionId,
        seq: 1,
        records: [subscriptionRecord(5, TaskStatusEnum.PROCESSING, {
          parent: true, version: 2, round: 12, total: 4, finished: 2
        })]
      }]
    })
    vi.advanceTimersByTime(20)
    await nextTick()
    expect(row.taskProgress).toMatchObject({ task: { status: TaskStatusEnum.PROCESSING }, finished: 2 })
    wrapper.unmount()
  })

  it('收窄补发的运行态直接落到查询基线行，不依赖旧 Store 值覆盖', async () => {
    useParentTaskStore().applySubscriptionRecords([
      subscriptionRecord(5, TaskStatusEnum.PROCESSING, { parent: true, version: 2, round: 12, total: 4, finished: 2 })
    ])
    const row = reactive(new TaskProgressTreeDTO({
      hasChildren: true,
      taskProgress: new TaskProgressDTO({
        task: new TaskDTO({ id: 5, status: TaskStatusEnum.PROCESSING }),
        total: 4,
        finished: 0
      })
    }))
    listParentSummaries.mockResolvedValue({
      data: [{ id: 5, status: TaskStatusEnum.PROCESSING, total: 4, finished: 0 }]
    })
    taskManagerHandler.NarrowTaskSubscription.mockImplementationOnce(async (req: any) => ({
      success: true,
      msg: 'success',
      data: {
        subscriptionId: req.subscriptionId,
        seq: 0,
        membershipVersion: 1,
        trackedIds: req.taskIds,
        catchUp: [subscriptionRecord(5, TaskStatusEnum.PROCESSING, {
          parent: true, version: 2, round: 12, total: 4, finished: 2
        })],
        pageInvalidated: false
      }
    }))
    const search = vi.fn(async () => new Page<TaskProgressTreeDTO>({ data: [row], dataCount: 1 }))
    const tableStub = defineComponent({ props: ['search'], setup: () => () => h('div') })
    const wrapper = mount(TaskList, {
      props: { data: [], page: new Page<TaskProgressTreeDTO>(), search },
      global: {
        stubs: {
          SlotSearchTable: tableStub,
          ElTableColumn: true,
          ElInput: true,
          ElCol: true,
          ElOption: true,
          ElRow: true,
          ElSelect: true,
          ElTag: true
        }
      }
    })
    const searchProp = wrapper.findComponent(tableStub).props('search') as
      (p: Page<TaskProgressTreeDTO>) => Promise<Page<TaskProgressTreeDTO> | undefined>
    await searchProp(new Page<TaskProgressTreeDTO>({ pageNumber: 1, pageSize: 10 }))
    await wrapper.setProps({ data: [row] })
    await nextTick()
    expect(row.taskProgress).toMatchObject({ task: { status: TaskStatusEnum.PROCESSING }, total: 4, finished: 2 })
    wrapper.unmount()
  })

  it('任务集子任务页按 children-page 范围订阅并在基线后启动/结束后再启动实时更新', async () => {
    const row = reactive(new TaskProgressTreeDTO({
      taskProgress: new TaskProgressDTO({
        task: new TaskDTO({ id: 37, status: TaskStatusEnum.FINISHED }),
        total: 1,
        finished: 1
      })
    }))
    const search = vi.fn(async () => new Page<TaskProgressTreeDTO>({ data: [row], dataCount: 1 }))
    const tableStub = defineComponent({ props: ['search'], setup: () => () => h('div') })
    const wrapper = mount(TaskList, {
      props: {
        data: [row],
        page: new Page<TaskProgressTreeDTO>(),
        search,
        subscriptionParentId: 36
      },
      global: {
        stubs: {
          SlotSearchTable: tableStub,
          ElTableColumn: true,
          ElInput: true,
          ElCol: true,
          ElOption: true,
          ElRow: true,
          ElSelect: true,
          ElTag: true
        }
      }
    })
    const searchProp = wrapper.findComponent(tableStub).props('search') as
      (p: Page<TaskProgressTreeDTO>) => Promise<Page<TaskProgressTreeDTO> | undefined>
    await searchProp(new Page<TaskProgressTreeDTO>({ pageNumber: 1, pageSize: 10 }))
    expect(taskManagerHandler.RegisterTaskSubscription).toHaveBeenLastCalledWith(expect.objectContaining({
      scope: expect.objectContaining({
        kind: TaskSubscriptionScopeKind.TaskSubscriptionScopeChildrenPage,
        parentId: 36
      })
    }))
    const subscriptionId = lastSubscriptionId
    const identity = subscriptionIdentity()
    const deliver = (seq: number, status: TaskStatusEnum, options: { version: number; round: number; finished: number }) => {
      handleTaskSubscriptionBatch({
        windowId: identity.windowId,
        sessionGeneration: identity.sessionGeneration,
        batchId: 41 + seq,
        parts: [{
          subscriptionId,
          seq,
          records: [subscriptionRecord(37, status, {
            parentId: 36, taskName: '子任务 37', total: 1, version: options.version, round: options.round, finished: options.finished
          })]
        }]
      })
    }
    // 基线后启动：子任务进入等待确认
    deliver(1, TaskStatusEnum.WAITING_FOR_INPUT, { version: 2, round: 2, finished: 0 })
    expect(useTaskStore().getTask(37)).toMatchObject({ task: { status: TaskStatusEnum.WAITING_FOR_INPUT } })
    vi.advanceTimersByTime(20)
    await nextTick()
    expect(row.taskProgress?.task?.status).toBe(TaskStatusEnum.WAITING_FOR_INPUT)
    // 执行结束
    deliver(2, TaskStatusEnum.FINISHED, { version: 3, round: 2, finished: 1 })
    vi.advanceTimersByTime(20)
    await nextTick()
    expect(row.taskProgress?.task?.status).toBe(TaskStatusEnum.FINISHED)
    // 结束后再启动：新执行轮次即使版本从 1 重新开始也应应用
    deliver(3, TaskStatusEnum.WAITING_FOR_INPUT, { version: 1, round: 3, finished: 0 })
    vi.advanceTimersByTime(20)
    await nextTick()
    expect(row.taskProgress?.task?.status).toBe(TaskStatusEnum.WAITING_FOR_INPUT)
    wrapper.unmount()
  })

  it('主任务列表内联展开子页按 children-page 订阅返回子行数组，折叠保留订阅，根页替换释放', async () => {
    const parent = reactive(new TaskProgressTreeDTO({
      hasChildren: true,
      taskProgress: new TaskProgressDTO({ task: new TaskDTO({ id: 50, status: TaskStatusEnum.CREATED }), total: 2 })
    }))
    const makeChild = (id: number) => reactive(new TaskProgressTreeDTO({
      taskProgress: new TaskProgressDTO({
        task: new TaskDTO({ id, pid: 50, status: TaskStatusEnum.FINISHED }),
        total: 1,
        finished: 1
      })
    }))
    const children = [makeChild(51), makeChild(52)]
    const treeLoad = vi.fn(async () => children)
    const tableStub = defineComponent({
      props: ['search', 'treeLoad'],
      emits: ['childrenLoaded'],
      setup: () => () => h('div')
    })
    const wrapper = mount(TaskList, {
      props: {
        data: [parent],
        page: new Page<TaskProgressTreeDTO>(),
        search: vi.fn(async () => new Page<TaskProgressTreeDTO>({ data: [parent], dataCount: 1 })),
        treeData: true,
        treeLazy: true,
        treeLoad
      },
      global: {
        stubs: {
          SlotSearchTable: tableStub,
          ElTableColumn: true,
          ElInput: true,
          ElCol: true,
          ElOption: true,
          ElRow: true,
          ElSelect: true,
          ElTag: true
        }
      }
    })
    const table = wrapper.findComponent(tableStub)
    const wrappedLoad = table.props('treeLoad') as (row: TaskProgressTreeDTO) => Promise<TaskProgressTreeDTO[]>
    const loaded = await wrappedLoad(parent)
    expect(Array.isArray(loaded)).toBe(true)
    expect(loaded.map((item) => item.taskProgress?.task?.id)).toEqual([51, 52])
    expect(taskManagerHandler.RegisterTaskSubscription).toHaveBeenLastCalledWith(expect.objectContaining({
      scope: expect.objectContaining({
        kind: TaskSubscriptionScopeKind.TaskSubscriptionScopeChildrenPage,
        parentId: 50
      })
    }))
    table.vm.$emit('childrenLoaded', parent, loaded)
    expect(getActiveTaskSubscriptionCount()).toBe(1)
    const subscriptionId = lastSubscriptionId
    const identity = subscriptionIdentity()
    const deliver = (seq: number, status: TaskStatusEnum, version: number) => {
      handleTaskSubscriptionBatch({
        windowId: identity.windowId,
        sessionGeneration: identity.sessionGeneration,
        batchId: 70 + seq,
        parts: [{
          subscriptionId,
          seq,
          records: [subscriptionRecord(51, status, {
            parentId: 50, version, round: 2, total: 1, finished: status === TaskStatusEnum.FINISHED ? 1 : 0
          })]
        }]
      })
      vi.advanceTimersByTime(20)
    }
    deliver(1, TaskStatusEnum.PROCESSING, 2)
    await nextTick()
    expect(children[0].taskProgress?.task?.status).toBe(TaskStatusEnum.PROCESSING)
    // 折叠不改根页数据，已加载子页订阅保持并继续更新
    expect(getActiveTaskSubscriptionCount()).toBe(1)
    deliver(2, TaskStatusEnum.FINISHED, 3)
    await nextTick()
    expect(children[0].taskProgress?.task?.status).toBe(TaskStatusEnum.FINISHED)
    expect(getActiveTaskSubscriptionCount()).toBe(1)
    // 根页数据替换（翻页/切换根页）释放子页订阅
    await wrapper.setProps({ data: [reactive(new TaskProgressTreeDTO({
      taskProgress: new TaskProgressDTO({ task: new TaskDTO({ id: 60 }), total: 1 })
    }))] })
    expect(getActiveTaskSubscriptionCount()).toBe(0)
    expect(taskManagerHandler.UnregisterTaskSubscriptions).toHaveBeenCalledWith(expect.objectContaining({
      subscriptionIds: [subscriptionId]
    }))
    wrapper.unmount()
  })
})

describe('应用级任务通知消费方', () => {
  it('无任务管理页时按父任务聚合进度与终态，迟到进度和同轮次移除不重复提醒', async () => {
    notifications.add.mockReturnValue('notification-parent')
    const controller = subscribeTaskNotifications(async () => {
      await useTaskNotificationStore().restoreFromMain()
    })
    await controller.open()
    const subscriptionId = lastSubscriptionId
    const identity = subscriptionIdentity()
    handleTaskSubscriptionBatch({
      windowId: identity.windowId,
      sessionGeneration: identity.sessionGeneration,
      batchId: 20,
      parts: [{
        subscriptionId,
        seq: 1,
        records: [
          subscriptionRecord(100, TaskStatusEnum.PROCESSING, {
            parent: true, version: 1, round: 5, total: 30, finished: 18, taskName: '相册'
          }),
          subscriptionRecord(101, TaskStatusEnum.PROCESSING, {
            parent: false, parentId: 100, version: 1, round: 5
          })
        ]
      }]
    })
    expect(notifications.add).toHaveBeenCalledTimes(1)
    expect(notifications.add).toHaveBeenLastCalledWith(expect.objectContaining({
      title: '相册',
      statusText: '执行中',
      progress: { current: 18, total: 30 },
      route: { name: 'taskManage' }
    }))

    handleTaskSubscriptionBatch({
      windowId: identity.windowId,
      sessionGeneration: identity.sessionGeneration,
      batchId: 21,
      parts: [{
        subscriptionId,
        seq: 2,
        records: [subscriptionRecord(100, TaskStatusEnum.PROCESSING, {
          parent: true, version: 2, round: 5, total: 30, finished: 24, taskName: '相册'
        })]
      }]
    })
    expect(notifications.update).toHaveBeenLastCalledWith('notification-parent', expect.objectContaining({
      progress: { current: 24, total: 30 }
    }))

    handleTaskSubscriptionBatch({
      windowId: identity.windowId,
      sessionGeneration: identity.sessionGeneration,
      batchId: 22,
      parts: [{
        subscriptionId,
        seq: 3,
        records: [subscriptionRecord(100, TaskStatusEnum.FINISHED, {
          parent: true, version: 3, round: 5, total: 30, finished: 30, taskName: '相册'
        })]
      }]
    })
    expect(notifications.update).toHaveBeenLastCalledWith('notification-parent', expect.objectContaining({
      terminal: true,
      statusText: '已完成',
      progress: { current: 30, total: 30 }
    }))
    expect(notifications.announce).toHaveBeenCalledTimes(1)
    expect(acknowledgeTerminalReminder).toHaveBeenCalledWith(expect.objectContaining({
      windowId: identity.windowId,
      taskId: 100,
      parent: true,
      round: 5
    }))
    const updateCount = notifications.update.mock.calls.length
    // 同轮次迟到进度不能把已留档终态转回活跃
    handleTaskSubscriptionBatch({
      windowId: identity.windowId,
      sessionGeneration: identity.sessionGeneration,
      batchId: 23,
      parts: [{
        subscriptionId,
        seq: 4,
        records: [subscriptionRecord(100, TaskStatusEnum.PROCESSING, {
          parent: true, version: 2, round: 5, total: 30, finished: 26, taskName: '相册'
        })]
      }]
    })
    expect(notifications.update).toHaveBeenCalledTimes(updateCount)
    expect(notifications.add).toHaveBeenCalledTimes(1)
    // 同轮次移除不撤销终态留档通知
    handleTaskSubscriptionBatch({
      windowId: identity.windowId,
      sessionGeneration: identity.sessionGeneration,
      batchId: 24,
      parts: [{
        subscriptionId,
        seq: 5,
        records: [{
          ...subscriptionRecord(100, TaskStatusEnum.FINISHED, {
            parent: true, version: 3, round: 5, total: 30, finished: 30, taskName: '相册'
          }),
          removed: true
        }]
      }]
    })
    expect(notifications.remove).not.toHaveBeenCalled()
    expect(notifications.announce).toHaveBeenCalledTimes(1)
    await controller.release()
  })

  it('独立任务按自身状态更新通知，重新执行按轮次新建且旧轮次归档保持', () => {
    const taskNotification = useTaskNotificationStore()
    notifications.add.mockReturnValueOnce('n-1').mockReturnValueOnce('n-2')
    taskNotification.applySubscriptionRecords([
      subscriptionRecord(50, TaskStatusEnum.PROCESSING, {
        parent: false, version: 1, round: 1, total: 5, finished: 2, taskName: '导出任务', taskType: 'export'
      })
    ])
    expect(notifications.add).toHaveBeenLastCalledWith(expect.objectContaining({
      title: '导出任务', statusText: '执行中', progress: { current: 2, total: 5 },
      route: { name: 'exportTaskManage' }
    }))
    taskNotification.applySubscriptionRecords([
      subscriptionRecord(50, TaskStatusEnum.FINISHED, {
        parent: false, version: 2, round: 1, total: 5, finished: 5, taskName: '导出任务', taskType: 'export'
      })
    ])
    expect(notifications.update).toHaveBeenLastCalledWith('n-1', expect.objectContaining({
      terminal: true, statusText: '已完成'
    }))
    expect(notifications.announce).toHaveBeenCalledTimes(1)
    // 同一任务重新执行（新轮次）新建一条活跃通知，旧轮次终态留档保留
    taskNotification.applySubscriptionRecords([
      subscriptionRecord(50, TaskStatusEnum.PROCESSING, {
        parent: false, version: 1, round: 2, total: 5, finished: 0, taskName: '导出任务', taskType: 'export'
      })
    ])
    expect(notifications.add).toHaveBeenCalledTimes(2)
    expect(notifications.remove).not.toHaveBeenCalled()
    // 迟到的旧轮次进度不触碰新轮次与旧留档
    const updateCount = notifications.update.mock.calls.length
    taskNotification.applySubscriptionRecords([
      subscriptionRecord(50, TaskStatusEnum.PROCESSING, {
        parent: false, version: 3, round: 1, total: 5, finished: 3, taskName: '导出任务'
      })
    ])
    expect(notifications.update).toHaveBeenCalledTimes(updateCount)
  })

  it('导出任务类型登记作为通知跳转回退，订阅记录缺类型时仍跳导出页', () => {
    useTaskStore().setTaskType(51, 'export')
    useTaskNotificationStore().applySubscriptionRecords([
      subscriptionRecord(51, TaskStatusEnum.PROCESSING, {
        parent: false, version: 1, round: 3, total: 8, finished: 1, taskName: '导出任务'
      })
    ])
    expect(notifications.add).toHaveBeenLastCalledWith(expect.objectContaining({
      title: '导出任务', route: { name: 'exportTaskManage' }
    }))
  })

  it('重载恢复活动摘要与终态留档：已确认终态不重复提醒，未确认补提醒并回执，待确认列表恢复', async () => {
    getNotificationRecovery.mockResolvedValueOnce({
      success: true,
      msg: 'success',
      data: {
        windowId: 'w',
        active: [{
          id: 100, parent: true, taskName: '相册', taskType: '', status: TaskStatusEnum.PROCESSING,
          total: 30, finished: 18, version: 1, round: 5
        }],
        terminals: [
          {
            taskId: 200, parent: true, taskName: '旧相册', taskType: '', status: TaskStatusEnum.FINISHED,
            total: 30, finished: 30, version: 2, round: 2, terminalAtMillis: 1, reminderAcknowledged: true
          },
          {
            taskId: 201, parent: true, taskName: '失败任务', taskType: '', status: TaskStatusEnum.FAILED,
            total: 10, finished: 2, version: 3, round: 4, terminalAtMillis: 2, reminderAcknowledged: false
          }
        ]
      }
    })
    listTaskConfirmRequests.mockResolvedValueOnce({
      success: true,
      msg: 'success',
      data: {
        items: [{
          taskId: 7, taskName: '图片B', confirmRequestId: 'confirm-1', round: 3,
          existingWorkId: 9, existingWorkName: '已有作品A', conflictRoles: ['image']
        }],
        total: 1,
        pageNumber: 1,
        pageSize: 100
      }
    })
    notifications.add.mockReturnValueOnce('n-active').mockReturnValueOnce('n-done').mockReturnValueOnce('n-failed')
    const controller = subscribeTaskNotifications(async () => {
      await useTaskNotificationStore().restoreFromMain()
    })
    await controller.open()
    expect(notifications.add).toHaveBeenCalledTimes(3)
    expect(notifications.announce).toHaveBeenCalledTimes(1)
    expect(acknowledgeTerminalReminder).toHaveBeenCalledTimes(1)
    expect(acknowledgeTerminalReminder).toHaveBeenCalledWith(expect.objectContaining({
      taskId: 201,
      parent: true,
      round: 4
    }))
    const replaceStore = useReplaceConfirmStore()
    expect(replaceStore.list).toHaveLength(1)
    expect(replaceStore.list[0]).toMatchObject({
      taskId: 7, confirmRequestId: 'confirm-1', round: 3, existingWorkId: 9
    })
    // 重复到达的待确认事件按子任务+已有作品去重
    replaceStore.add({ ...replaceStore.list[0] })
    expect(replaceStore.list).toHaveLength(1)
    await controller.release()
  })

  it('通知范围连续两次缺口都能恢复：恢复完成释放同范围占位', async () => {
    let recoverCount = 0
    const controller = subscribeTaskNotifications(async () => {
      recoverCount += 1
    })
    await controller.open()
    expect(recoverCount).toBe(1)
    const subscriptionId = lastSubscriptionId
    const identity = subscriptionIdentity()
    let resyncInFlight = false
    taskManagerHandler.BeginTaskSubscriptionResync.mockImplementation(async () => {
      if (resyncInFlight) {
        return { success: true, msg: 'success', data: { started: false, seq: 0, membershipVersion: 1 } }
      }
      resyncInFlight = true
      return { success: true, msg: 'success', data: { started: true, seq: 0, membershipVersion: 1 } }
    })
    taskManagerHandler.AbortTaskSubscriptionResync.mockImplementation(async () => {
      resyncInFlight = false
      return { success: true, msg: 'success', data: null }
    })
    handleTaskSubscriptionBatch({
      windowId: identity.windowId,
      sessionGeneration: identity.sessionGeneration,
      batchId: 30,
      parts: [{ subscriptionId, seq: 2 }]
    })
    await flushMicrotasks(40)
    expect(recoverCount).toBe(2)
    expect(taskManagerHandler.BeginTaskSubscriptionResync).toHaveBeenCalledTimes(1)
    expect(taskManagerHandler.AbortTaskSubscriptionResync).toHaveBeenCalledTimes(1)
    expect(resyncInFlight).toBe(false)
    // 第二次缺口仍能申请到新的恢复查询并重新读取基线
    handleTaskSubscriptionBatch({
      windowId: identity.windowId,
      sessionGeneration: identity.sessionGeneration,
      batchId: 31,
      parts: [{ subscriptionId, seq: 4 }]
    })
    await flushMicrotasks(40)
    expect(recoverCount).toBe(3)
    expect(taskManagerHandler.BeginTaskSubscriptionResync).toHaveBeenCalledTimes(2)
    expect(taskManagerHandler.AbortTaskSubscriptionResync).toHaveBeenCalledTimes(2)
    await controller.release()
  })

  it('终态通知经原 remove 入口删除后同步主程序恢复记录', async () => {
    const taskNotification = useTaskNotificationStore()
    notifications.add.mockReturnValueOnce('n-delete')
    taskNotification.applySubscriptionRecords([
      subscriptionRecord(60, TaskStatusEnum.FINISHED, {
        parent: true, version: 2, round: 7, total: 4, finished: 4, taskName: '相册'
      })
    ])
    taskNotification.handleNotificationRemoved('n-delete')
    await flushMicrotasks()
    expect(removeTerminalNotification).toHaveBeenCalledWith(expect.objectContaining({
      taskId: 60, parent: true, round: 7
    }))
  })
})
