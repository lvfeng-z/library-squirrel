<script setup lang="ts">
import SlotSearchTable from './SlotSearchTable.vue'
import StatusTag from './StatusTag.vue'
import TaskOperationBarActive from './TaskOperationBarActiveV1.vue'
import AutoLoadSelect from './AutoLoadSelect.vue'
import { onActivated, onDeactivated, onMounted, onUnmounted, reactive, Ref, ref, toRaw, watch } from 'vue'
import { TaskStatusEnum } from '@renderer/constants/TaskStatusEnum.ts'
import { taskStatusToKey } from '@renderer/constants/StatusRegistry'
import { BUILTIN_TASK_TYPES } from '@renderer/constants/builtinTaskType.ts'
import { isNullish, notNullish } from '@renderer/utils/CommonUtil.ts'
import { siteQuerySelectItemPageBySiteName } from '@renderer/apis/http'
import { taskListParentSummaries } from '@renderer/apis/http/wrappers/task'
import { useTaskStore } from '@renderer/store/UseTaskStore.ts'
import { useParentTaskStore } from '@renderer/store/UseParentTaskStore.ts'
import {
  createTaskPageSubscription,
  getTaskLastChangeSequence,
  getTaskListChangeClock,
  isTaskSubscriptionSupported,
  subscribeTaskListUpdates,
  updateTaskListProgress,
  type TaskPageSubscriptionController
} from '@renderer/store/TaskListUpdates'
import { TaskSubscriptionScope, TaskSubscriptionScopeKind } from '@bindings/github.com/library-squirrel/backend/taskManager/models'
import { useTaskOperations } from '@renderer/composables/useTaskOperations'
import { TaskProgressDTO, TaskProgressTreeDTO } from '@bindings/github.com/library-squirrel/backend/base/model/dto'
import { TaskQueryDTO } from '@bindings/github.com/library-squirrel/backend/task/models'
import { QueryAttribute, SortOrder } from '@bindings/github.com/library-squirrel/backend/base/query/models'
import { Page } from '@bindings/github.com/library-squirrel/backend/base/model'
import { newPage } from '@renderer/utils/Pager.ts'
import { ElMessage } from 'element-plus'
import lodash from 'lodash'

// props
const props = withDefaults(
  defineProps<{
    // 数据来源：调用方提供具体接口调用（主页查父任务分页、dialog 按 pid 查子任务）
    search: (page: Page<TaskProgressTreeDTO>, query: TaskQueryDTO) => Promise<Page<TaskProgressTreeDTO> | undefined>
    treeData?: boolean
    treeLazy?: boolean
    treeLoad?: (row: TaskProgressTreeDTO) => Promise<TaskProgressTreeDTO[]>
    // 非空表示当前列表是某父任务的子任务页：search 路径改用 children-page 订阅范围，
    // 以便接收这些子任务自身的运行态记录（父任务页仍用 parent-summaries 范围）
    subscriptionParentId?: number
    selectable?: boolean
    multiSelect?: boolean
    pageSizes?: number[]
    toolbarBackground?: string // 工具栏块底色（透传 SlotSearchTable 皮肤参数）
    dataBackground?: string // 数据栏块底色
    toolbarDataGap?: string // 工具栏与数据栏之间的间隔高度
    toolbarRadius?: string // 工具栏块圆角
    dataRadius?: string // 数据栏块圆角
  }>(),
  {
    treeData: false,
    treeLazy: false,
    selectable: true,
    multiSelect: true,
    pageSizes: () => [10, 20, 30, 50, 100],
    toolbarBackground: 'var(--app-bg-surface)',
    dataBackground: 'transparent',
    toolbarDataGap: '5px',
    toolbarRadius: 'var(--app-radius) var(--app-radius) 0 0',
    dataRadius: '0'
  }
)

// model
const data = defineModel<TaskProgressTreeDTO[]>('data', { default: () => [], required: false })
const page = defineModel<Page<TaskProgressTreeDTO>>('page', { required: true })

// 事件：仅「查看」操作上抛调用方（主页打开 TaskDialog、dialog 下钻到子任务）
const emits = defineEmits<{
  (e: 'view', row: TaskProgressTreeDTO): void
  (e: 'selectionChange', rows: TaskProgressTreeDTO[]): void
}>()

// 暴露：供调用方在打开/下钻/删除后触发重新查询
const slotSearchTableRef = ref()
function doSearch() {
  slotSearchTableRef.value?.doSearch()
}
defineExpose({ doSearch })

// 变量
const taskSearchParams: Ref<TaskQueryDTO> = ref(new TaskQueryDTO())
const sort: Ref<{ prop: string; order: 'ascending' | 'descending' | null }> = ref({ prop: '', order: null })
const taskStore = useTaskStore()
const parentTaskStore = useParentTaskStore()

// 构建 query：搜索参数 + 排序字段 + 创建/更新时间默认降序（深拷贝避免污染搜索参数）
function buildQuery(): TaskQueryDTO {
  const query = lodash.cloneDeep(toRaw(taskSearchParams.value))
  if (sort.value.prop && sort.value.order) {
    const orderField = sort.value.prop as keyof TaskQueryDTO
    ;(query as any)[orderField] = {
      value: null,
      order: sort.value.order === 'ascending' ? SortOrder.OrderAsc : SortOrder.OrderDesc,
      priority: -1
    }
  }
  query.createTime = { value: null, order: SortOrder.OrderDesc, priority: 0 }
  query.updateTime = { value: null, order: SortOrder.OrderDesc, priority: 1 }
  return query
}
// 页面级订阅控制器：根任务页只跟踪当前页父行与独立任务，子任务页按父任务持有，
// 折叠/滚出视口仍继续更新；替换子页、切换根页、离开任务管理时释放被替换范围。
let rootSubscription: TaskPageSubscriptionController<Page<TaskProgressTreeDTO> | undefined> | null = null
const childSubscriptions = new Map<TaskProgressTreeDTO, TaskPageSubscriptionController<ChildrenPageResult>>()

interface ChildrenPageResult {
  rows: TaskProgressTreeDTO[]
  ids: number[]
}

// 查询基线到达时的 Store 变更时钟：该行只有在查询开始之后被订阅版/快照版更新过，
// 才允许用 Store 值覆盖查询基线（旧 Store 值不能覆盖更新后的查询结果）。
const rowQueryClocks = new WeakMap<object, number>()

function markRowQueryClocks(rows: (TaskProgressTreeDTO | null)[] | undefined, clock: number): void {
  if (!isTaskSubscriptionSupported()) return
  visitRows(rows ?? [], (_id, row) => rowQueryClocks.set(toRaw(row), clock))
}

type CatchUpRow = { id: number; taskName?: string; status: number; total: number; finished: number }

function applyCatchUpRecordToRow(row: TaskProgressTreeDTO, record: CatchUpRow): void {
  const task = row.taskProgress?.task
  if (typeof record.taskName === 'string' && record.taskName !== '' && notNullish(task)) {
    task.taskName = record.taskName
  }
  syncRow(row, { total: record.total, finished: record.finished, task: { status: record.status } })
}

// 收窄补发的当前运行态直接落到本次查询返回的行上（即使 Store 中同版本值已存在而未再发布变更，
// 新查询行也能拿到当前运行态，不依赖旧 Store 值覆盖基线）；已注册到表格的行同步更新其
// 响应式代理，刷新后未重建表格时也能立即渲染。
function applyCatchUpToRows(rows: (TaskProgressTreeDTO | null)[] | undefined, records: CatchUpRow[]): void {
  if (records.length === 0) return
  const byId = new Map<number, CatchUpRow>()
  for (const record of records) byId.set(record.id, record)
  if (notNullish(rows)) {
    visitRows(rows, (id, row) => {
      const record = byId.get(id)
      if (notNullish(record)) applyCatchUpRecordToRow(row, record)
    })
  }
  for (const record of records) {
    const registered = rowsById.get(record.id)
    if (notNullish(registered)) applyCatchUpRecordToRow(registered, record)
  }
}

function collectRowIds(rows: (TaskProgressTreeDTO | null)[] | undefined, deep: boolean): number[] {
  const ids = new Set<number>()
  if (deep) {
    visitRows(rows ?? [], (id) => ids.add(id))
  } else {
    for (const row of rows ?? []) {
      if (isNullish(row)) continue
      const id = row.taskProgress?.task?.id
      if (notNullish(id)) ids.add(id)
    }
  }
  return [...ids]
}

function releaseRootSubscription(): void {
  const current = rootSubscription
  rootSubscription = null
  if (notNullish(current)) void current.release()
}

function releaseChildSubscription(row: TaskProgressTreeDTO): void {
  const current = childSubscriptions.get(row)
  if (isNullish(current)) return
  childSubscriptions.delete(row)
  void current.release()
}

function releaseAllChildSubscriptions(): void {
  const current = [...childSubscriptions.values()]
  childSubscriptions.clear()
  for (const controller of current) void controller.release()
}

function commitRootPage(result: Page<TaskProgressTreeDTO>): void {
  data.value = (result.data ?? []).filter(notNullish) as TaskProgressTreeDTO[]
  page.value.dataCount = result.dataCount
  page.value.pageCount = result.pageCount
  page.value.currentCount = result.currentCount
}

// openRootPageSubscription 新建当前根任务页订阅：先按查询条件/页码登记并捕获起始版本，
// 再读取当前页，最后按当前页父行与独立任务 ID 收窄；页成员在查询期间变化时重新读取。
function openRootPageSubscription(
  p: Page<TaskProgressTreeDTO>,
  query: TaskQueryDTO
): Promise<Page<TaskProgressTreeDTO> | undefined> {
  releaseRootSubscription()
  const childrenParentId = notNullish(props.subscriptionParentId) && props.subscriptionParentId > 0
    ? props.subscriptionParentId
    : 0
  const scope = new TaskSubscriptionScope({
    kind: childrenParentId > 0
      ? TaskSubscriptionScopeKind.TaskSubscriptionScopeChildrenPage
      : TaskSubscriptionScopeKind.TaskSubscriptionScopeParentSummaries,
    parentId: childrenParentId,
    queryKey: JSON.stringify(query),
    pageNumber: p.pageNumber,
    pageSize: p.pageSize,
    statusFiltered: hasTaskStatusFilter(query)
  })
  let lastRootRows: TaskProgressTreeDTO[] = []
  let controller: TaskPageSubscriptionController<Page<TaskProgressTreeDTO> | undefined> | null = null
  controller = createTaskPageSubscription<Page<TaskProgressTreeDTO> | undefined>({
    scope,
    load: async (isRefresh) => {
      const queryClock = getTaskListChangeClock()
      const result = await props.search(p, query)
      if (notNullish(result?.data)) await restoreParentSummaries(result.data)
      markRowQueryClocks(result?.data, queryClock)
      lastRootRows = (result?.data ?? []).filter(notNullish) as TaskProgressTreeDTO[]
      if (isRefresh && notNullish(result) && rootSubscription === controller) commitRootPage(result)
      return result
    },
    idsOf: (result) => collectRowIds(result?.data, false),
    onCatchUp: (records) => applyCatchUpToRows(lastRootRows, records)
  })
  rootSubscription = controller
  return controller.open().then((result) => {
    if (rootSubscription !== controller) return undefined
    return result
  }, async (error) => {
    if (rootSubscription === controller) rootSubscription = null
    await controller.release()
    throw error
  })
}

// 状态筛选是运行态状态迁移会改变页成员的查询条件：页面订阅声明后，主程序只在
// 该订阅上按状态迁移发页面失效通知，未筛状态的页继续按任务 ID 增量更新。
function hasTaskStatusFilter(query: TaskQueryDTO): boolean {
  return notNullish(query.status?.value)
}

// 包装搜索：内部构建 query 后交调用方提供的接口
function wrappedSearch(p: Page<TaskProgressTreeDTO>): Promise<Page<TaskProgressTreeDTO> | undefined> {
  const query = buildQuery()
  return prepareRows(() => openRootPageSubscription(p, query), (result) => result?.data ?? [])
}

interface ChildLoadResult {
  rows: TaskProgressTreeDTO[]
  ids: number[]
}

function applyChildrenRefresh(row: TaskProgressTreeDTO, rows: TaskProgressTreeDTO[], clock: number): void {
  const array = childrenByParent.get(row)
  if (isNullish(array)) return
  reconcileChildrenArray(array, rows, clock)
}

function reconcileChildrenArray(array: TaskProgressTreeDTO[], rows: TaskProgressTreeDTO[], clock: number): void {
  const existingById = new Map<number, TaskProgressTreeDTO>()
  for (const child of array) {
    const id = child.taskProgress?.task?.id
    if (notNullish(id)) existingById.set(id, child)
  }
  const next: TaskProgressTreeDTO[] = []
  const nextIds = new Set<number>()
  for (const fresh of rows) {
    const id = fresh.taskProgress?.task?.id
    if (isNullish(id)) continue
    nextIds.add(id)
    const existing = existingById.get(id)
    if (notNullish(existing)) {
      if (notNullish(fresh.taskProgress)) existing.taskProgress = reactive(fresh.taskProgress)
      existing.hasChildren = fresh.hasChildren
      next.push(existing)
    } else {
      next.push(reactive(fresh) as TaskProgressTreeDTO)
    }
  }
  for (const child of array) {
    const id = child.taskProgress?.task?.id
    if (notNullish(id) && !nextIds.has(id) && rowsById.get(id) === child) rowsById.delete(id)
  }
  array.splice(0, array.length, ...next)
  for (const nextRow of next) rowQueryClocks.set(toRaw(nextRow), clock)
  registerRows(next)
}

// openChildPageSubscription 替换某父任务的子页订阅；查询期间成员失效时由控制器重新读取并收窄。
function openChildPageSubscription(row: TaskProgressTreeDTO): Promise<ChildLoadResult> {
  const parentId = row.taskProgress?.task?.id
  if (isNullish(parentId)) {
    ElMessage.error('加载失败，父任务id不能为空')
    return Promise.resolve({ rows: [], ids: [] })
  }
  releaseChildSubscription(row)
  const childPage = newPage<TaskProgressTreeDTO>()
  const childQuery = new TaskQueryDTO({ pid: new QueryAttribute({ value: parentId }) })
  const scope = new TaskSubscriptionScope({
    kind: TaskSubscriptionScopeKind.TaskSubscriptionScopeChildrenPage,
    parentId,
    queryKey: JSON.stringify(childQuery),
    pageNumber: childPage.pageNumber,
    pageSize: childPage.pageSize,
    statusFiltered: hasTaskStatusFilter(childQuery)
  })
  let lastChildRows: TaskProgressTreeDTO[] = []
  let controller: TaskPageSubscriptionController<ChildLoadResult> | null = null
  controller = createTaskPageSubscription<ChildLoadResult>({
    scope,
    load: async (isRefresh) => {
      const queryClock = getTaskListChangeClock()
      const children = await props.treeLoad!(row)
      const rows = (children ?? []).filter(notNullish)
      markRowQueryClocks(rows, queryClock)
      if (isRefresh && childSubscriptions.get(row) === controller) applyChildrenRefresh(row, rows, queryClock)
      lastChildRows = isRefresh ? (childrenByParent.get(row) ?? rows) : rows
      return { rows, ids: collectRowIds(rows, false) }
    },
    idsOf: (result) => result.ids,
    onCatchUp: (records) => applyCatchUpToRows(lastChildRows, records)
  })
  childSubscriptions.set(row, controller)
  return controller.open().then(async (result) => {
    if (childSubscriptions.get(row) !== controller || isNullish(result)) {
      await controller.release()
      return { rows: [], ids: [] }
    }
    return result
  }, async (error) => {
    if (childSubscriptions.get(row) === controller) childSubscriptions.delete(row)
    await controller.release()
    throw error
  })
}

const wrappedLoad = props.treeLoad && ((row: TaskProgressTreeDTO) =>
  prepareRows(async () => (await openChildPageSubscription(row)).rows, (children) => children))
// 时间戳格式化
function formatDatetime(timestamp: number | null | undefined): string {
  if (!timestamp) return '-'
  const d = new Date(timestamp)
  const pad = (n: number) => String(n).padStart(2, '0')
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`
}
// 状态别名 key（颜色与文案由 StatusRegistry + 主题令牌驱动）
function getStatusKey(row: TaskProgressTreeDTO): string {
  // proto3 省略默认值 0，缺省状态视为已创建。
  return taskStatusToKey(row.taskProgress?.task?.status ?? TaskStatusEnum.CREATED)
}
// 内置任务类型（taskType ∈ 内置任务类型集合）：名称列前置类型标签；插件任务不显示标签
function isBuiltinTaskType(row: TaskProgressTreeDTO): boolean {
  const taskType = row.taskProgress?.task?.taskType
  return notNullish(taskType) && BUILTIN_TASK_TYPES.has(taskType)
}
// 内置任务类型显示名（未登记类型回退原始字符串）
const builtinTaskTypeLabels: Record<string, string> = {
  'share-receive': '收件',
  'export': '导出',
  'import': '导入'
}
function taskTypeLabel(row: TaskProgressTreeDTO): string {
  const taskType = row.taskProgress?.task?.taskType ?? ''
  return builtinTaskTypeLabels[taskType] ?? taskType
}
// 行样式：父任务加粗、子任务首列缩进
function rowClassName(rowData: { row: unknown; rowIndex: number }) {
  const row = rowData.row as TaskProgressTreeDTO
  const task = row.taskProgress?.task
  if (row.hasChildren || isNullish(task?.pid) || task?.pid === 0) {
    return 'task-list-parent-row'
  }
  return 'task-list-child-row'
}
// 操作栏分发：「查看」上抛调用方，删除后刷新列表（其余操作由 useTaskOperations 处理）
const { buildOperationHandler } = useTaskOperations()
const handleOperationButtonClicked = buildOperationHandler({
  onView: (row: TaskProgressTreeDTO) => emits('view', row),
  onDeleted: () => doSearch()
})

type RowDisplay = Pick<TaskProgressDTO, 'total' | 'finished'> & { task?: { status?: number | null } | null }
const rowsById = new Map<number, TaskProgressTreeDTO>()
const childrenByParent = new Map<TaskProgressTreeDTO, TaskProgressTreeDTO[]>()
const pendingQueries = new Set<Map<number, RowDisplay>>()
const pendingRows = new Map<number, { row: TaskProgressTreeDTO; display: RowDisplay }>()
let frame: number | undefined
let isDeactivated = false

function mergeDisplay(previous: RowDisplay | undefined, live: RowDisplay): RowDisplay {
  return {
    task: { status: live.task?.status ?? previous?.task?.status },
    total: live.total ?? previous?.total ?? null,
    finished: live.finished ?? previous?.finished ?? null
  }
}

function syncRow(row: TaskProgressTreeDTO, live: RowDisplay | undefined): void {
  const progress = row.taskProgress
  if (isNullish(progress) || isNullish(live)) return
  const status = live.task?.status
  if (notNullish(progress.task) && notNullish(status) && progress.task.status !== status) {
    progress.task.status = status
  }
  updateTaskListProgress(progress, live)
}

function visitRows(rows: (TaskProgressTreeDTO | null)[], visit: (id: number, row: TaskProgressTreeDTO) => void): void {
  for (const row of rows) {
    if (isNullish(row)) continue
    const id = row.taskProgress?.task?.id
    if (notNullish(id)) visit(id, row)
    if (row.children) visitRows(row.children, visit)
  }
}

async function restoreParentSummaries(rows: (TaskProgressTreeDTO | null)[]): Promise<void> {
  const parents = new Map<number, TaskProgressTreeDTO>()
  visitRows(rows, (id, row) => {
    if (!row.hasChildren) return
    // 订阅模式下父任务运行态靠过期失效后的基线刷新体现：查询基线需要父汇总作为
    // 当前持久化结果（旧 Store 值由行版本时钟在 registerRows 处挡回）；旧快照模式
    // 仍只在 Store 无实时值时补汇总，避免持久化汇总覆盖实时快照。
    if (isTaskSubscriptionSupported() || !parentTaskStore.getTask(id)) parents.set(id, row)
  })
  if (parents.size === 0) return
  const { data: summaries } = await taskListParentSummaries([...parents.keys()])
  for (const summary of summaries ?? []) {
    const row = parents.get(summary.id)
    if (!row) continue
    // 查询行的状态（已综合内存实时态）优先；汇总仅补持久化进度与缺失状态
    const currentStatus = row.taskProgress?.task?.status
    syncRow(row, {
      total: summary.total,
      finished: summary.finished,
      task: { status: currentStatus ?? summary.status }
    })
  }
}

async function prepareRows<Result>(
  query: () => Promise<Result>,
  getRows: (result: Result) => (TaskProgressTreeDTO | null)[]
): Promise<Result> {
  const changes = new Map<number, RowDisplay>()
  for (const [id, { display }] of pendingRows) changes.set(id, display)
  pendingQueries.add(changes)
  try {
    const result = await query()
    visitRows(getRows(result), (id, row) => syncRow(row, changes.get(id)))
    return result
  } finally {
    pendingQueries.delete(changes)
  }
}

function registerRows(rows: (TaskProgressTreeDTO | null)[]): void {
  visitRows(rows, (id, row) => {
    rowsById.set(id, row)
    const store = row.hasChildren ? parentTaskStore : taskStore
    const queryClock = rowQueryClocks.get(toRaw(row))
    if (queryClock !== undefined && getTaskLastChangeSequence(store, id) <= queryClock) {
      // 查询基线返回后该行未再被订阅版/快照版更新：查询基线（已含父汇总刷新）优先，
      // 旧的 Store 行值不能覆盖它
      return
    }
    syncRow(row, store.getTask(id))
  })
}

function registerChildren(row: TaskProgressTreeDTO, children: TaskProgressTreeDTO[]): void {
  visitRows(childrenByParent.get(row) ?? [], (id, previous) => {
    if (rowsById.get(id) === previous) rowsById.delete(id)
  })
  childrenByParent.set(row, children)
  registerRows(children)
}

function syncChangedRows(ids: ReadonlySet<number>, isParent: boolean): void {
  const store = isParent ? parentTaskStore : taskStore
  for (const id of ids) {
    const live = store.getTask(id)
    if (!live) continue
    const row = rowsById.get(id)
    if (row && Boolean(row.hasChildren) === isParent) {
      const pending = pendingRows.get(id)
      const previous = pending?.row === row ? pending.display : undefined
      pendingRows.set(id, { row, display: mergeDisplay(previous, live) })
    }
    for (const changes of pendingQueries) {
      changes.set(id, mergeDisplay(changes.get(id), live))
    }
  }
  scheduleFrame()
}

function scheduleFrame(): void {
  if (notNullish(frame) || isDeactivated || document.hidden || pendingRows.size === 0) return
  frame = requestAnimationFrame(() => {
    frame = undefined
    const updates = [...pendingRows]
    pendingRows.clear()
    for (const [id, { row, display }] of updates) {
      if (rowsById.get(id) === row) syncRow(row, display)
    }
  })
}

function handleVisibilityChange(): void {
  if (isDeactivated || document.hidden) {
    if (notNullish(frame)) cancelAnimationFrame(frame)
    frame = undefined
    return
  }
  doSearch()
  scheduleFrame()
}

watch(data, (rows) => {
  rowsById.clear()
  childrenByParent.clear()
  pendingRows.clear()
  releaseAllChildSubscriptions()
  registerRows(rows)
}, { immediate: true, flush: 'sync' })
const unsubscribeTaskStore = subscribeTaskListUpdates(taskStore, (ids) => syncChangedRows(ids, false))
const unsubscribeParentTaskStore = subscribeTaskListUpdates(parentTaskStore, (ids) => syncChangedRows(ids, true))

onMounted(() => document.addEventListener('visibilitychange', handleVisibilityChange))
onDeactivated(() => {
  isDeactivated = true
  releaseRootSubscription()
  releaseAllChildSubscriptions()
  handleVisibilityChange()
})
onActivated(() => {
  if (!isDeactivated) return
  isDeactivated = false
  if (!document.hidden) handleVisibilityChange()
})
onUnmounted(() => {
  document.removeEventListener('visibilitychange', handleVisibilityChange)
  if (notNullish(frame)) cancelAnimationFrame(frame)
  pendingRows.clear()
  unsubscribeTaskStore()
  unsubscribeParentTaskStore()
  releaseRootSubscription()
  releaseAllChildSubscriptions()
  rowsById.clear()
  childrenByParent.clear()
  pendingQueries.clear()
})
</script>

<template>
  <slot-search-table
    ref="slotSearchTableRef"
    v-model:data="data"
    v-model:page="page"
    v-model:sort="sort"
    class="task-list"
    :selectable="selectable as boolean"
    :multi-select="multiSelect as boolean"
    :search="wrappedSearch"
    data-key="taskProgress.task.id"
    :row-class-name="rowClassName"
    :tree-lazy="treeLazy"
    :tree-load="wrappedLoad"
    :tree-data="treeData"
    :page-sizes="pageSizes"
    :toolbar-background="toolbarBackground"
    :data-background="dataBackground"
    :toolbar-data-gap="toolbarDataGap"
    :toolbar-radius="toolbarRadius"
    :data-radius="dataRadius"
    @sort-change="doSearch"
    @children-loaded="registerChildren"
    @selection-change="(rows: TaskProgressTreeDTO[]) => emits('selectionChange', rows)"
  >
    <template #toolbarMain>
      <!-- 工具栏前缀插槽：调用方注入页面专属操作（如任务管理页的导入/下载入口按钮），位于筛选区之前 -->
      <slot name="toolbarPrefix" />
      <el-row class="task-list-search-bar">
        <el-col :span="14">
          <el-input
            v-model="taskSearchParams.taskName.value"
            placeholder="输入任务名称"
            clearable
          />
        </el-col>
        <el-col :span="6">
          <auto-load-select
            v-model="taskSearchParams.siteId.value"
            :load="siteQuerySelectItemPageBySiteName"
            placeholder="选择站点"
            remote
            filterable
            clearable
          >
            <template #default="{ list }">
              <el-option
                v-for="item in list"
                :key="item.value"
                :value="item.value"
                :label="item.label"
              />
            </template>
          </auto-load-select>
        </el-col>
        <el-col :span="4">
          <el-select
            v-model="taskSearchParams.status.value"
            placeholder="选择状态"
            clearable
          >
            <el-option
              :value="TaskStatusEnum.CREATED"
              label="已创建"
            />
            <el-option
              :value="TaskStatusEnum.WAITING"
              label="等待中"
            />
            <el-option
              :value="TaskStatusEnum.PROCESSING"
              label="进行中"
            />
            <el-option
              :value="TaskStatusEnum.PAUSED"
              label="暂停"
            />
            <el-option
              :value="TaskStatusEnum.FINISHED"
              label="完成"
            />
            <el-option
              :value="TaskStatusEnum.PARTLY_FINISHED"
              label="部分完成"
            />
            <el-option
              :value="TaskStatusEnum.FAILED"
              label="失败"
            />
          </el-select>
        </el-col>
      </el-row>
    </template>
    <!-- 名称 -->
    <el-table-column
      label="名称"
      min-width="380"
      show-overflow-tooltip
      sortable="custom"
      align="left"
    >
      <template #header>
        <el-tag>名称</el-tag>
      </template>
      <template #default="{ row }">
        <el-tag v-if="isBuiltinTaskType(row)" size="small" class="task-list-type-tag">
          {{ taskTypeLabel(row) }}
        </el-tag>
        {{ row.taskProgress?.task?.taskName ?? '-' }}
      </template>
    </el-table-column>
    <!-- 站点 -->
    <el-table-column
      label="站点"
      width="100"
      align="center"
    >
      <template #header>
        <el-tag>站点</el-tag>
      </template>
      <template #default="{ row }">
        {{ row.taskProgress?.siteName ?? '-' }}
      </template>
    </el-table-column>
    <!-- 是否可接续 -->
    <el-table-column
      label="是否可接续"
      width="80"
      show-overflow-tooltip
      sortable="custom"
      align="center"
    >
      <template #header>
        <el-tag>是否可接续</el-tag>
      </template>
      <template #default="{ row }">
        {{ row.taskProgress?.task?.continuable ?? '-' }}
      </template>
    </el-table-column>
    <!-- 错误信息 -->
    <el-table-column
      label="错误信息"
      width="380"
      show-overflow-tooltip
      sortable="custom"
      align="center"
    >
      <template #header>
        <el-tag>错误信息</el-tag>
      </template>
      <template #default="{ row }">
        {{ row.taskProgress?.task?.errorMessage ?? '-' }}
      </template>
    </el-table-column>
    <!-- 操作列 -->
    <el-table-column
      fixed="right"
      :width="163"
      align="center"
    >
      <template #header>
        <el-tag type="warning">
          操作
        </el-tag>
      </template>
      <template #default="{ row }">
        <task-operation-bar-active
          :row="row"
          :display-progress="row.taskProgress ?? null"
          :button-clicked="handleOperationButtonClicked"
        />
      </template>
    </el-table-column>
    <!-- 状态 -->
    <el-table-column
      label="状态"
      width="110"
      fixed="right"
      sortable="custom"
      align="center"
    >
      <template #header>
        <el-tag>状态</el-tag>
      </template>
      <template #default="{ row }">
        <div style="display: flex; align-items: center; justify-content: center">
          <StatusTag :status="getStatusKey(row)" />
        </div>
      </template>
    </el-table-column>
    <!-- 修改时间 -->
    <el-table-column
      fixed="right"
      label="修改时间"
      width="165"
      show-overflow-tooltip
      sortable="custom"
      align="center"
    >
      <template #header>
        <el-tag>修改时间</el-tag>
      </template>
      <template #default="{ row }">
        {{ formatDatetime(row.taskProgress?.task?.updateTime) }}
      </template>
    </el-table-column>
  </slot-search-table>
</template>

<style scoped>
.task-list {
  height: 100%;
  width: 100%;
}
.task-list-search-bar {
  flex-grow: 1;
}
:deep(.el-table .task-list-parent-row) {
  font-weight: bold;
}
:deep(.el-table .task-list-child-row > :nth-child(3) > .cell :nth-child(1)) {
  transform: translateX(7px);
}
.task-list-type-tag {
  margin-right: 6px;
}
</style>
