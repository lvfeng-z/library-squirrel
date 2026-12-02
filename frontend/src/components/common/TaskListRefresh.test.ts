import { mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { defineComponent, h, nextTick, reactive, watch } from 'vue'
import { Page } from '@bindings/github.com/library-squirrel/backend/base/model'
import { TaskProgressDTO, TaskProgressTreeDTO } from '@bindings/github.com/library-squirrel/backend/base/model/dto'
import { TaskDTO } from '@bindings/github.com/lvfeng-z/library-squirrel-sdk/dto'
import { TaskStatusEnum } from '@renderer/constants/TaskStatusEnum'
import { subscribeTaskListUpdates } from '@renderer/store/TaskListUpdates'
import { useParentTaskStore } from '@renderer/store/UseParentTaskStore'
import { useTaskStore } from '@renderer/store/UseTaskStore'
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

vi.mock('@renderer/store/UseNotificationStore.ts', () => ({ useNotificationStore: () => notifications }))
vi.mock('@renderer/store/UseReminderStore.ts', () => ({ useReminderStore: () => notifications }))
vi.mock('@renderer/apis/http', () => ({ siteQuerySelectItemPageBySiteName: vi.fn() }))
vi.mock('@renderer/apis/http/wrappers/task', () => ({ taskListParentSummaries: listParentSummaries }))
vi.mock('@renderer/composables/useTaskOperations', () => ({
  isOpInFlight: () => false,
  useTaskOperations: () => ({ buildOperationHandler: () => vi.fn() })
}))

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

beforeEach(() => {
  setActivePinia(createPinia())
  vi.clearAllMocks()
  vi.useFakeTimers()
})

afterEach(() => {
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

  it('移除缓冲保留终态一次，后续快照与清理不会重复提醒', () => {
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
    expect(notifications.announce).toHaveBeenCalledTimes(1)
    expect(notifications.update).toHaveBeenCalledWith('notification-1', expect.objectContaining({ terminal: true }))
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
