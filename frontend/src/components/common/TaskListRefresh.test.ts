import { mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { defineComponent, h, nextTick, reactive } from 'vue'
import { Page } from '@bindings/github.com/library-squirrel/backend/base/model'
import { TaskProgressDTO, TaskProgressTreeDTO } from '@bindings/github.com/library-squirrel/backend/base/model/dto'
import { TaskDTO } from '@bindings/github.com/lvfeng-z/library-squirrel-sdk/dto'
import { TaskStatusEnum } from '@renderer/constants/TaskStatusEnum'
import { subscribeTaskListUpdates } from '@renderer/store/TaskListUpdates'
import { useParentTaskStore } from '@renderer/store/UseParentTaskStore'
import { useTaskStore } from '@renderer/store/UseTaskStore'
import TaskList from './TaskList.vue'
import TaskOperationBar from './TaskOperationBarActiveV1.vue'

const notifications = vi.hoisted(() => ({
  add: vi.fn(() => 'notification-1'),
  update: vi.fn(),
  remove: vi.fn(),
  announce: vi.fn()
}))

vi.mock('@renderer/store/UseNotificationStore.ts', () => ({ useNotificationStore: () => notifications }))
vi.mock('@renderer/store/UseReminderStore.ts', () => ({ useReminderStore: () => notifications }))
vi.mock('@renderer/apis/http', () => ({ siteQuerySelectItemPageBySiteName: vi.fn() }))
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

beforeEach(() => {
  setActivePinia(createPinia())
  vi.clearAllMocks()
  vi.useFakeTimers()
})

afterEach(() => {
  vi.useRealTimers()
})

describe('任务列表变更信号', () => {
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
    const wrapper = mount(TaskList, {
      props: { data: [row], page: new Page<TaskProgressTreeDTO>(), search: vi.fn() },
      global: {
        plugins: [localPinia],
        renderStubDefaultSlot: true,
        stubs: {
          SlotSearchTable: defineComponent({
            setup: (_, { slots }) => () => h('div', slots.default?.())
          }),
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
    store.setTask([snapshot(1, TaskStatusEnum.PROCESSING)])
    store.updateTaskSchedule([{ id: 1, finished: 0 }])
    await nextTick()
    expect(wrapper.find('status-tag-stub').attributes('status')).toBe('task-processing')
    expect(wrapper.find('el-tooltip-stub[content="暂停"]').exists()).toBe(true)
    expect(wrapper.text()).toContain('0.00 B / 12.00 B')
    store.loadSnapshot([], [snapshot(1, TaskStatusEnum.FINISHED, 12, 12)])
    vi.advanceTimersByTime(300)
    await nextTick()
    expect(wrapper.find('status-tag-stub').attributes('status')).toBe('task-completed')
    expect(wrapper.find('[data-progress="100"]').exists()).toBe(true)
    wrapper.unmount()
    store.setTask([snapshot(1, TaskStatusEnum.PROCESSING)])
    expect(row.taskProgress?.task?.status).toBe(TaskStatusEnum.FINISHED)
  })
})
