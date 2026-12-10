<script setup lang="ts">
import { TaskStatusEnum } from '@renderer/constants/TaskStatusEnum.ts'
import { isNullish, notNullish } from '@renderer/utils/CommonUtil.ts'
import { TaskOperationCodeEnum } from '@renderer/constants/TaskOperationCodeEnum.ts'
import { ALL_STORE_ROLES, StoreRoleLabels } from '@renderer/constants/sectionCode.ts'
import { BUILTIN_TASK_TYPES } from '@renderer/constants/builtinTaskType.ts'
import { useTaskStore } from '@renderer/store/UseTaskStore.ts'
import { useParentTaskStore } from '@renderer/store/UseParentTaskStore.ts'
import { isOpInFlight } from '@renderer/composables/useTaskOperations'
import {
  buildViewportPopperOptions,
  isPopperElementUsable,
  isPopperTriggerExited,
  useViewportPopperKeeper,
  VIEWPORT_POPPER_GAP_ESTIMATE_PX,
  VIEWPORT_POPPER_SAFE_MARGIN_PX,
  VIEWPORT_POPPER_SHELL_ESTIMATE_PX,
  type ViewportPopperKeeperTarget
} from '@renderer/composables/useViewportPopper'
import {computed, onScopeDispose, ref, toRaw, useId, watch, type Ref} from 'vue'
import type { TaskProgressDTO, TaskProgressTreeDTO } from '@bindings/github.com/library-squirrel/backend/base/model/dto'

// props
const props = defineProps<{
  row: TaskProgressTreeDTO
  displayProgress?: TaskProgressDTO | null
  buttonClicked: (row: TaskProgressTreeDTO, code: TaskOperationCodeEnum, storeRoles?: string[], includeWorkInfo?: boolean) => void
}>()

// 变量
// 任务状态与操作按钮状态的对应关系
const taskStatusMapping: {
  [K in TaskStatusEnum]: {
    tooltip: string
    icon: string
    operation: TaskOperationCodeEnum
    processing: boolean
  }
} = {
  [TaskStatusEnum.CREATED]: {
    tooltip: '开始',
    icon: 'Download',
    operation: TaskOperationCodeEnum.START,
    processing: false
  },
  [TaskStatusEnum.PROCESSING]: {
    tooltip: '暂停',
    icon: 'VideoPause',
    operation: TaskOperationCodeEnum.PAUSE,
    processing: true
  },
  [TaskStatusEnum.WAITING]: {
    tooltip: '等待中',
    icon: 'Loading',
    operation: TaskOperationCodeEnum.PAUSE,
    processing: true
  },
  [TaskStatusEnum.PAUSING]: {
    tooltip: '暂停中',
    icon: 'Loading',
    operation: TaskOperationCodeEnum.PAUSE,
    processing: true
  },
  [TaskStatusEnum.PAUSED]: {
    tooltip: '继续',
    icon: 'RefreshRight',
    operation: TaskOperationCodeEnum.RESUME,
    processing: false
  },
  [TaskStatusEnum.STOPPING]: {
    tooltip: '停止中',
    icon: 'Loading',
    operation: TaskOperationCodeEnum.CANCEL,
    processing: true
  },
  [TaskStatusEnum.FINISHED]: {
    tooltip: '再次下载',
    icon: 'RefreshRight',
    operation: TaskOperationCodeEnum.RETRY,
    processing: false
  },
  [TaskStatusEnum.PARTLY_FINISHED]: {
    tooltip: '开始',
    icon: 'VideoPlay',
    operation: TaskOperationCodeEnum.START,
    processing: false
  },
  [TaskStatusEnum.FAILED]: {
    tooltip: '重试',
    icon: 'RefreshRight',
    operation: TaskOperationCodeEnum.RETRY,
    processing: false
  },
  [TaskStatusEnum.WAITING_FOR_INPUT]: {
    tooltip: '等待确认',
    icon: 'Loading',
    operation: TaskOperationCodeEnum.VIEW,
    processing: true
  }
}
// 任务进度信息Store
const taskStore = useTaskStore()
// 父任务进度信息Store
const parentTaskStore = useParentTaskStore()
const rowTaskId = computed<number | undefined>(() => props.row.taskProgress?.task?.id)
const liveProgress = computed(() => {
  if (props.displayProgress !== undefined) return props.displayProgress
  const taskId = rowTaskId.value
  if (isNullish(taskId)) return undefined
  return (props.row.hasChildren ? parentTaskStore : taskStore).getTask(taskId)
})
const status: Ref<number | undefined | null> = computed(() =>
  props.displayProgress !== undefined
    ? props.displayProgress?.task?.status ?? TaskStatusEnum.CREATED
    : liveProgress.value?.task?.status ?? props.row.taskProgress?.task?.status
)
// 本行操作在途/冷却（防重入守卫）：按钮 loading 反馈「禁止再次操作」
const opInFlight = computed<boolean>(() => notNullish(rowTaskId.value) && isOpInFlight(rowTaskId.value))
// 是否为内置任务类型（taskType ∈ 内置任务类型集合，如 share-receive；插件任务不属内置）：无板块概念，
// 终态不提供板块重下、完成后的"再次"动作语义为重新执行
const isBuiltinTask = computed<boolean>(() => {
  const taskType = props.row.taskProgress?.task?.taskType
  return notNullish(taskType) && BUILTIN_TASK_TYPES.has(taskType)
})
// 完成态恒示 100%，瞬时完成的任务可能没有中间进度。
const schedule: Ref<number> = computed<number>((oldValue) => {
  const taskId = props.row.taskProgress?.task?.id
  if (isNullish(taskId)) return isNullish(oldValue) ? 0 : oldValue
  if (status.value === TaskStatusEnum.FINISHED) {
    return 100
  }
  const progress = liveProgress.value ?? props.row.taskProgress
  const finished = progress?.finished
  const total = progress?.total
  if (isNullish(finished) || isNullish(total) || total === 0) {
    return 0
  }
  return Math.round((finished / total) * 100)
})
// 进度（数据量）
const scheduleByte: Ref<string> = computed(() => {
  const taskId = props.row.taskProgress?.task?.id
  if (isNullish(taskId)) return '...'
  const tempStatus = props.displayProgress === undefined ? taskStore.getTask(taskId) : props.displayProgress
  if (notNullish(tempStatus)) {
    const finishedBytes = tempStatus.finished
    let finished: string | undefined
    if (notNullish(finishedBytes)) {
      finished = formatBytes(finishedBytes)
    }
    const totalBytes = tempStatus.total
    let total: string | undefined
    if (notNullish(totalBytes)) {
      total = formatBytes(totalBytes)
    }
    if (isNullish(total)) {
      return isNullish(finished) ? '...' : finished
    } else {
      return finished + ' / ' + total
    }
  } else {
    return '...'
  }
})
const fractions: Ref<string> = computed(() => {
  if (props.row.hasChildren) {
    const taskId = props.row.taskProgress?.task?.id
    if (isNullish(taskId)) return ''
    const parentTask = liveProgress.value
    if (isNullish(parentTask?.total)) {
      return ''
    }
    return (isNullish(parentTask?.finished) ? 0 : parentTask.finished) + '/' + parentTask.total
  } else {
    return ''
  }
})
// 方法
// 任务状态映射为按钮状态
function mapToButtonStatus(): {
  tooltip: string
  icon: string
  operation: TaskOperationCodeEnum
  processing: boolean
} {
  if (notNullish(status.value)) {
    const mapped = taskStatusMapping[status.value]
    // 内置任务无下载语义：终态"再次下载/重试"文案统一为"重新执行"
    if (isBuiltinTask.value && (status.value === TaskStatusEnum.FINISHED || status.value === TaskStatusEnum.FAILED)) {
      return { ...mapped, tooltip: '重新执行' }
    }
    return mapped
  } else {
    return taskStatusMapping['0']
  }
}
// 是否为终态（完成/部分完成/失败）：仅终态下才提供板块单独执行
function isTerminalState(): boolean {
  return (
    status.value === TaskStatusEnum.FINISHED ||
    status.value === TaskStatusEnum.PARTLY_FINISHED ||
    status.value === TaskStatusEnum.FAILED
  )
}
// 资源板块勾选(store_type 集合);作品元数据板块独立勾选。每次打开默认全不选 = 全集
const storeRolesSelected: Ref<string[]> = ref([])
const workInfoSelected: Ref<boolean> = ref(false)
// 本任务可执行的资源板块:声明期 universe(involvedRoles)优先,未声明走兜底集
const availableStoreRoles: Ref<string[]> = computed(() => {
  const involved = props.row.taskProgress?.task?.involvedRoles
  return notNullish(involved) && involved.length > 0 ? involved : ALL_STORE_ROLES
})
// 板块多选提示文本
const sectionTooltips: Ref<string> = computed(() => {
  if (storeRolesSelected.value.length === 0 && !workInfoSelected.value) {
    return '可选择部分执行'
  }
  const sectionText: string[] = []
  if (workInfoSelected.value) {
    sectionText.push('作品信息')
  }
  for (const role of storeRolesSelected.value) {
    const label = StoreRoleLabels[role]
    if (label) {
      sectionText.push(label)
    }
  }
  return '仅执行 ' + sectionText.join('、')
})
// 板块弹出层可见性
const sectionPopoverVisible: Ref<boolean> = ref(false)
const sectionPopperOwnerClass = `task-section-popper-${useId()}`
// —— 视口内定位与滚动退出关闭 ——
// 选项框与内层提示共用视口边界配置：靠近窗口四边时翻转/位移，安全边距内收拢；
// 打开期间由共用修正循环监视触发项，完全退出所属滚动区或视口时关闭选项框
const sectionPopperOptions = buildViewportPopperOptions(['right', 'top', 'bottom'])
const sectionHintPopperOptions = buildViewportPopperOptions()
const operationTooltipOptions = { strategy: 'fixed' as const }
// 组件根元素：下载触发按钮经 data 属性查找——el-popover 的 reference 槽内容被 Element Plus
// cloneVNode 克隆并替换 ref，模板 ref 在该按钮上取不到值
const operationBarRef = ref<HTMLElement | null>(null)
const DOWNLOAD_TRIGGER_SELECTOR = '[data-task-op-download-trigger]'
// 退出抑制：触发项退出滚动区期间禁用选项框——Element Plus 的悬停打开不看 visible 现值，
// 直接 emit true 重建打开态，仅置 visible=false 会被原地重开；disabled 同时阻断打开发射
// 与内容显隐（shouldShow 直接为 false）
const sectionPopoverSuppressed = ref(false)

function downloadTriggerEl(): HTMLElement | null {
  return operationBarRef.value?.querySelector<HTMLElement>(DOWNLOAD_TRIGGER_SELECTOR) ?? null
}

// 触发项回到所属滚动区可视内后，下一次悬停先解除抑制再走正常打开
function handleDownloadTriggerEnter() {
  const triggerEl = downloadTriggerEl()
  if (triggerEl === null) return
  if (!isPopperTriggerExited(triggerEl, triggerEl.closest('.el-scrollbar__wrap'))) {
    sectionPopoverSuppressed.value = false
  }
}

// 每行只读取自己的浮层，快速移过其他行时旧浮层可能还在淡出。
function resolveSectionPopperEl(triggerEl: HTMLElement): HTMLElement | null {
  const id = triggerEl.getAttribute('aria-controls') || triggerEl.getAttribute('aria-describedby')
  const owned = id !== null && id !== '' ? document.getElementById(id) : null
  if (owned instanceof HTMLElement && owned.classList.contains(sectionPopperOwnerClass) && isPopperElementUsable(owned)) return owned
  return (
    [...document.getElementsByClassName(sectionPopperOwnerClass)].find(
      (el): el is HTMLElement => el instanceof HTMLElement && isPopperElementUsable(el)
    ) ?? null
  )
}

const viewportKeeper = useViewportPopperKeeper()

// 复选项内容区最大高度（px）：按翻转后的展开方向与视口可用矩形由共用尺寸计算实时给定，
// 内容超高时内容区内部滚动；空间充足时上限大于内容自然高度，不产生约束（内部滚动消失）。
// null = 尚未计算（不写样式）
const sectionListMaxHeight = ref<number | null>(null)
const sectionListStyle = computed(() =>
  sectionListMaxHeight.value === null ? undefined : { maxHeight: `${sectionListMaxHeight.value}px` }
)

// 打开期间观察触发按钮和视口，关闭过渡由 Element Plus 管理。
let sectionGuardRafId = 0
let sectionExitHidden = false
let sectionHintExitHidden = false
let sectionWrapEl: HTMLElement | null = null

// 内层提示弹层解析：提示触发区的 aria-describedby 指向提示弹层根（teleport 到容器的独立元素，
// 退场态写在选项框根上罩不住它）。EP 仅在提示打开时设置该属性（Trigger 的 ariaDescribedby
// 要求 role=tooltip 且 open），关闭后自动移除——解析结果天然只在提示在显时非空。
function resolveSectionHintPopperEl(popperEl: HTMLElement): HTMLElement | null {
  const hintTrigger = popperEl.querySelector<HTMLElement>('.task-operation-bar-section-tooltip-trigger')
  const id = hintTrigger !== null ? hintTrigger.getAttribute('aria-describedby') : null
  if (id === null || id === '') return null
  const hintPopperEl = document.getElementById(id)
  return hintPopperEl instanceof HTMLElement && hintPopperEl.isConnected ? hintPopperEl : null
}

function syncSectionExitState(triggerEl: HTMLElement, popperEl: HTMLElement) {
  const concealed = isPopperTriggerExited(triggerEl, sectionWrapEl)
  if (concealed && !sectionExitHidden) {
    popperEl.style.visibility = 'hidden'
    sectionExitHidden = true
  } else if (!concealed && sectionExitHidden) {
    popperEl.style.visibility = ''
    sectionExitHidden = false
  }
  // 内层提示弹层随退场态同帧罩住/恢复：选项框退场后内容仍在（visibility 不脱布局），提示
  // 若在显会经自己的 teleport 元素继续跟随锚点重定位，成为悬空残留。提示为 fixed 定位 +
  // 视口边界防溢出（sectionHintPopperOptions），不构成文档滚动越界向量，这里只管视觉残留。
  const hintPopperEl = resolveSectionHintPopperEl(popperEl)
  const hintUsable = hintPopperEl !== null && (hintPopperEl.offsetWidth > 0 || hintPopperEl.offsetHeight > 0)
  if (concealed && hintUsable && !sectionHintExitHidden) {
    hintPopperEl.style.visibility = 'hidden'
    sectionHintExitHidden = true
  } else if (!concealed && sectionHintExitHidden) {
    // 提示可能已自行收起（元素仍在但零尺寸）：能解析到就恢复可见性，解析不到仅清标志
    if (hintPopperEl !== null) hintPopperEl.style.visibility = ''
    sectionHintExitHidden = false
  }
}

const onSectionWrapScroll = () => {
  const triggerEl = downloadTriggerEl()
  const popperEl = triggerEl !== null ? resolveSectionPopperEl(triggerEl) : null
  if (triggerEl !== null && popperEl !== null) {
    syncSectionExitState(triggerEl, popperEl)
  }
}

function guardSectionPopperFrame(triggerEl: HTMLElement) {
  const trigger = triggerEl.getBoundingClientRect()
  const above = trigger.top
  const below = window.innerHeight - trigger.bottom
  // Use the larger side before Popper measures the content. Deriving the cap from the
  // placed bubble makes a taller bubble flip, shrink, and eventually grow again.
  sectionListMaxHeight.value = Math.max(
    0,
    Math.floor(Math.max(above, below) -
      VIEWPORT_POPPER_SAFE_MARGIN_PX -
      VIEWPORT_POPPER_GAP_ESTIMATE_PX -
      VIEWPORT_POPPER_SHELL_ESTIMATE_PX)
  )

  const popperEl = resolveSectionPopperEl(triggerEl)
  if (popperEl !== null) {
    syncSectionExitState(triggerEl, popperEl)
  }
}

function updateSectionPopoverVisible(visible: boolean) {
  if (!visible) {
    sectionPopoverVisible.value = false
    return
  }

  const triggerEl = downloadTriggerEl()
  if (sectionPopoverVisible.value || triggerEl?.matches(':hover')) {
    sectionPopoverVisible.value = true
  }
}

function startSectionOpenGuard(triggerEl: HTMLElement) {
  if (sectionGuardRafId !== 0) return
  const tick = () => {
    sectionGuardRafId = 0
    if (!sectionPopoverVisible.value) return
    guardSectionPopperFrame(triggerEl)
    if (sectionPopoverVisible.value) {
      sectionGuardRafId = requestAnimationFrame(tick)
    }
  }
  sectionGuardRafId = requestAnimationFrame(tick)
}

function stopSectionOpenGuard() {
  if (sectionGuardRafId !== 0) {
    cancelAnimationFrame(sectionGuardRafId)
    sectionGuardRafId = 0
  }
}

watch(sectionPopoverVisible, (visible) => {
  const triggerEl = downloadTriggerEl()
  if (!visible || triggerEl === null) {
    if (sectionWrapEl !== null) {
      sectionWrapEl.removeEventListener('scroll', onSectionWrapScroll)
      sectionWrapEl = null
    }
    stopSectionOpenGuard()
    // 会话结束重置上限：下次打开按当时的视口/触发位置重新计算，不携带上一轮的收紧值。
    // 退场态 visibility:hidden 有意保留到 EP 淡出收尾（期间弹层不可见=不越窗残留），
    // 下次打开的首个自校帧会按「触发项未退出」清除。
    sectionListMaxHeight.value = null
    // 内层提示弹层是 persistent 常驻元素，会话结束时必须清掉退场态内联可见性，
    // 否则残留 hidden 会把下一次打开的提示泡整体藏没
    if (sectionHintExitHidden) {
      const popperEl = resolveSectionPopperEl(triggerEl ?? operationBarRef.value ?? document.body)
      const hintPopperEl = popperEl !== null ? resolveSectionHintPopperEl(popperEl) : null
      if (hintPopperEl !== null) hintPopperEl.style.visibility = ''
      sectionHintExitHidden = false
    }
    viewportKeeper.sync([])
    return
  }
  sectionHintExitHidden = false
  // 退场态监听：与 EP 的滚动定位更新同一事件帧内反应
  sectionWrapEl = triggerEl.closest('.el-scrollbar__wrap')
  sectionWrapEl?.addEventListener('scroll', onSectionWrapScroll, { passive: true })
  // 在第一次定位前就按按钮位置计算内容区上限。
  guardSectionPopperFrame(triggerEl)
  startSectionOpenGuard(triggerEl)
  const target: ViewportPopperKeeperTarget = {
    triggerEl,
    // 位置唯一权威是 EP popper（原生滚动跟随已核实），不注册 popperElOf——keeper 只做退出关闭
    scrollContainerOf: () => triggerEl.closest('.el-scrollbar__wrap') as HTMLElement | null,
    close: () => {
      sectionPopoverSuppressed.value = true
      sectionPopoverVisible.value = false
    }
  }
  viewportKeeper.sync([target])
})

onScopeDispose(() => {
  stopSectionOpenGuard()
  if (sectionWrapEl !== null) {
    sectionWrapEl.removeEventListener('scroll', onSectionWrapScroll)
    sectionWrapEl = null
  }
})
// 执行板块重执行:收集勾选项,都不勾选则下发全集;执行后重置勾选
function handleExecuteSections() {
  sectionPopoverVisible.value = false
  const roles = toRaw(storeRolesSelected.value)
  const includeWorkInfo = workInfoSelected.value
  // 都不勾选 = 该任务可执行全集(声明 universe 或兜底集)+ 作品元数据
  if (roles.length === 0 && !includeWorkInfo) {
    props.buttonClicked(props.row, TaskOperationCodeEnum.REDOWNLOAD, [...availableStoreRoles.value], true)
  } else {
    props.buttonClicked(props.row, TaskOperationCodeEnum.REDOWNLOAD, roles, includeWorkInfo)
  }
  storeRolesSelected.value = []
  workInfoSelected.value = false
}
// 字节数转换为可读的数据量数值
function formatBytes(bytes: number) {
  const units = ['B', 'KB', 'MB', 'GB', 'TB'] // 单位数组
  let size = bytes
  let unitIndex = 0

  // 将字节数逐步除以 1024，直到找到合适的单位
  while (size >= 1024 && unitIndex < units.length - 1) {
    size /= 1024
    unitIndex++
  }

  // 返回格式化的字符串，保留两位小数
  return `${size.toFixed(2)} ${units[unitIndex]}`
}
</script>

<template>
  <div ref="operationBarRef">
    <el-button-group
      v-show="
        (status !== TaskStatusEnum.PROCESSING && status !== TaskStatusEnum.WAITING && status !== TaskStatusEnum.PAUSED && status !== TaskStatusEnum.PAUSING && status !== TaskStatusEnum.STOPPING) ||
          row.hasChildren
      "
      style="margin-left: auto; margin-right: auto; flex-shrink: 0"
    >
      <el-tooltip
        placement="left"
        :popper-options="operationTooltipOptions"
        :enterable="false"
        :show-after="650"
        :hide-after="0"
        content="详情"
      >
        <el-button
          size="small"
          icon="View"
          @click="buttonClicked(row, TaskOperationCodeEnum.VIEW)"
        />
      </el-tooltip>
      <!-- 非终态：执行按钮直接执行（开始/继续/暂停） -->
      <el-tooltip
        v-if="!isTerminalState()"
        placement="left"
        :popper-options="operationTooltipOptions"
        :content="mapToButtonStatus().tooltip"
        :enterable="false"
        :show-after="650"
        :hide-after="0"
      >
        <el-button
          size="small"
          :icon="mapToButtonStatus().icon"
          :loading="
            (mapToButtonStatus().processing && !row.taskProgress?.task?.continuable && !row.taskProgress?.task?.hasChild) ||
            opInFlight
          "
          @click="buttonClicked(row, mapToButtonStatus().operation)"
        />
      </el-tooltip>
      <!-- 终态（插件任务）：执行按钮作为 popover 触发器，多选板块重执行 -->
      <el-popover
        v-else-if="!isBuiltinTask"
        :visible="sectionPopoverVisible"
        @update:visible="updateSectionPopoverVisible"
        :disabled="sectionPopoverSuppressed"
        trigger="hover"
        transition="task-section-popover"
        :show-after="150"
        :hide-after="200"
        :offset="6"
        :enterable="true"
        placement="left"
        :width="160"
        :popper-options="sectionPopperOptions"
        :popper-class="`task-operation-bar-section-popover ${sectionPopperOwnerClass}`"
      >
        <template #reference>
          <el-button
            data-task-op-download-trigger
            size="small"
            icon="Download"
            @mouseenter="handleDownloadTriggerEnter"
            @click="handleExecuteSections"
          />
        </template>
        <div class="task-operation-bar-section-list" :style="sectionListStyle">
          <el-tooltip
            trigger="hover"
            placement="left"
            :popper-options="sectionHintPopperOptions"
          >
            <template #content>
              {{ sectionTooltips }}
            </template>
            <div class="task-operation-bar-section-tooltip-trigger">
              <el-checkbox-group v-model="storeRolesSelected">
                <el-checkbox
                  v-for="role in availableStoreRoles"
                  :key="role"
                  :value="role"
                >
                  {{ StoreRoleLabels[role] }}
                </el-checkbox>
              </el-checkbox-group>
              <el-checkbox v-model="workInfoSelected" style="margin-top: 4px">
                作品信息
              </el-checkbox>
            </div>
          </el-tooltip>
        </div>
      </el-popover>
      <!-- 终态（内置任务类型）：无板块概念，直接整任务重新执行 -->
      <el-tooltip
        v-else
        placement="left"
        :popper-options="operationTooltipOptions"
        :content="mapToButtonStatus().tooltip"
        :enterable="false"
        :show-after="650"
        :hide-after="0"
      >
        <el-button
          size="small"
          icon="RefreshRight"
          @click="buttonClicked(row, TaskOperationCodeEnum.RETRY)"
        />
      </el-tooltip>
      <el-tooltip
        content="取消"
        placement="left"
        :popper-options="operationTooltipOptions"
        :enterable="false"
        :show-after="650"
        :hide-after="0"
      >
        <el-button
          size="small"
          icon="CircleClose"
          @click="buttonClicked(row, TaskOperationCodeEnum.CANCEL)"
        />
      </el-tooltip>
      <el-tooltip
        content="删除"
        placement="left"
        :popper-options="operationTooltipOptions"
        :enterable="false"
        :show-after="650"
        :hide-after="0"
      >
        <el-button
          size="small"
          icon="Delete"
          @click="buttonClicked(row, TaskOperationCodeEnum.DELETE)"
        />
      </el-tooltip>
    </el-button-group>
    <div
      :class="{
        'task-operation-bar-parent-progress': true,
        'task-operation-bar-parent-progress-disappear':
          !(
            status === TaskStatusEnum.PROCESSING ||
            status === TaskStatusEnum.WAITING ||
            status === TaskStatusEnum.PAUSED ||
            status === TaskStatusEnum.PAUSING ||
            status === TaskStatusEnum.STOPPING
          ) || !row.hasChildren
      }"
    >
      <el-progress
        style="width: 100%"
        :percentage="schedule"
        text-inside
        :stroke-width="15"
      >
        <template #default="{ percentage }">
          <span style="font-size: 14px; width: 100px">
            {{ percentage + '% ' }}
          </span>
          <span>
            {{ fractions }}
          </span>
        </template>
      </el-progress>
    </div>
    <el-progress
      v-show="
        (status === TaskStatusEnum.PROCESSING || status === TaskStatusEnum.WAITING || status === TaskStatusEnum.PAUSED || status === TaskStatusEnum.PAUSING || status === TaskStatusEnum.STOPPING) &&
          !row.hasChildren
      "
      style="width: 100%"
      :percentage="schedule"
      text-inside
      :stroke-width="24"
      @click="buttonClicked(row, mapToButtonStatus().operation)"
    >
      <template #default>
        <span style="font-size: 15px">{{ scheduleByte }}</span>
      </template>
    </el-progress>
  </div>
</template>

<style scoped>
.task-operation-bar-parent-progress {
  overflow: hidden;
  transition: height 0.3s ease;
}
.task-operation-bar-parent-progress-disappear {
  transition-delay: 1.4s;
  height: 0;
}
/* 板块弹出层：纵向排列的勾选项 + 执行按钮；最大高度由共用尺寸计算实时内联给定（useViewportPopper），
   内容超高时在内容区内纵向滚动 */
.task-operation-bar-section-list {
  display: flex;
  flex-direction: column;
  gap: 6px;
  overflow-y: auto;
  overflow-x: hidden;
}
/* tooltip 触发器需为单一子元素，内部仍保持纵向排列 */
.task-operation-bar-section-tooltip-trigger {
  display: flex;
  flex-direction: column;
  gap: 4px;
}
/* 气泡宽度独立限制（el-popover :width），长文案允许折行而非撑破气泡 */
.task-operation-bar-section-tooltip-trigger :deep(.el-checkbox) {
  height: auto;
  min-height: 24px;
  white-space: normal;
}
.task-operation-bar-section-tooltip-trigger :deep(.el-checkbox__label) {
  word-break: break-word;
}
</style>
