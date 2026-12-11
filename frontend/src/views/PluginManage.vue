<script setup lang="ts">
import BaseView from '@renderer/views/BaseView.vue'
import SearchTable from '@renderer/components/common/SearchTable.vue'
import StatusTag from '@renderer/components/common/StatusTag.vue'
import PluginStatusPanel from '@renderer/components/plugin/PluginStatusPanel.vue'
import {computed, h, onMounted, ref, Ref} from 'vue'
import {useRouter} from 'vue-router'
import OperationItem from '@renderer/model/util/OperationItem.ts'
import DialogMode from '@renderer/model/util/DialogMode.ts'
import {Thead} from '@renderer/model/util/Thead.ts'
import ApiUtil from '@renderer/utils/ApiUtil.ts'
import DataTableOperationResponse from '@renderer/model/util/DataTableOperationResponse.ts'
import {arrayIsEmpty, arrayNotEmpty, isNullish, notNullish} from '@renderer/utils/CommonUtil.ts'
import {ElMessage, ElMessageBox} from 'element-plus'
import PluginDialog from '@renderer/components/dialogs/PluginDialog.vue'
import PluginSettingDialog from '@renderer/components/dialogs/PluginSettingDialog.vue'
import PluginCustomSettingDialog from '@renderer/components/dialogs/PluginCustomSettingDialog.vue'
import {PluginQueryDTO} from '@bindings/github.com/library-squirrel/backend/plugin/models'
import {Operator, SortOrder} from '@bindings/github.com/library-squirrel/backend/base/query/models'
import {isBlank, isNotBlank} from '@renderer/utils/StringUtil.ts'
import {fileSysUtilApi, pluginApi, taskApi} from '@renderer/apis/http'
import type {ApiResult} from '@renderer/apis/http/types'
import {PluginDTO, PendingUpgradeDTO} from "@bindings/github.com/library-squirrel/backend/base/model/dto"
import {Page} from "@bindings/github.com/library-squirrel/backend/base/model"
import {usePluginUpdateStore} from '@renderer/store/UsePluginUpdateStore.ts'
import {useSlotRegistryStore} from '@renderer/store/SlotRegistryStore.ts'

const router = useRouter()

// 前端扩展注册表：dialog 呈现的自定义设置页组件按复合键存于此（不挂路由）
const slotRegistryStore = useSlotRegistryStore()

// onMounted
onMounted(() => {
  // 使用各字段的 Order 属性进行排序，通过 Priority 控制优先级
  pluginSearchParams.value.updateTime = { value: null, order: SortOrder.OrderDesc, priority: 0 }
  pluginSearchParams.value.createTime = { value: null, order: SortOrder.OrderDesc, priority: 1 }
  pluginSearchTable.value.doSearch()
  // 进入页面即刷新检查更新待办（红点与待更新区块同步）
  pluginUpdateStore.refresh()
})

// 变量
// 插件数据表组件的实例
const pluginSearchTable = ref()
// 插件分页参数
const pluginPage: Ref<Page<PluginDTO>> = ref(new Page<PluginDTO>())
// 列表当前行（queryPage 每次查询刷新；SearchTable 行数据留在组件内部，v-model:page 仅回写分页元数据）
const tableRows: Ref<PluginDTO[]> = ref([])
// 插件操作栏按钮（首个 rule 命中的为主按钮，其余进下拉；升级/跳过仅对有可升级待办的行显示）。
// 经 search-table 的自定义操作栏插槽渲染（见模板 #customOperations），文案、代号、显隐规则仍取本配置
const pluginOperationButton: OperationItem<PluginDTO>[] = [
  { label: '升级', icon: 'Upload', code: 'upgrade', buttonType: 'primary', rule: (row) => notNullish(findAvailableByPublicId(String(row.publicId))) },
  { label: '设置', icon: 'Setting', code: 'settings' },
  { label: '查看', icon: 'View', code: DialogMode.VIEW },
  { label: '信任', icon: 'Check', code: 'trust' },
  { label: '修复', icon: 'Refresh', code: 'reinstall' },
  { label: '状态', icon: 'Monitor', code: 'status' },
  { label: '跳过此构建', icon: 'Close', code: 'decline', rule: (row) => notNullish(findAvailableByPublicId(String(row.publicId))) },
  { label: '卸载', icon: 'delete', code: 'uninstall' }
]
// 改动类按钮代号（操作进行中的置灰范围：升级、信任、修复、跳过此构建、卸载；设置/查看/状态照常可点）
const changeOperationButtonCodes = ['upgrade', 'trust', 'reinstall', 'decline', 'uninstall']
// 进行中的操作名 → 操作列按钮代号（该按钮显示加载中）；「重新提示」「运行」「安装」不在操作列
const inFlightOperationButtonCode: Record<string, string> = {
  '升级': 'upgrade',
  '设置信任': 'trust',
  '取消信任': 'trust',
  '修复': 'reinstall',
  '跳过此构建': 'decline',
  '卸载': 'uninstall'
}
// 操作栏弹层 popper 策略（与公共操作栏一致：fixed 防表格滚动容器内抖动）
const operationPopperOptions = { strategy: 'fixed' as const }
// 行命中的操作按钮（rule 缺省恒真；首项为主按钮、其余进展开菜单——与 DataTable 公共操作栏同规则）
function rowOperationButtons(row: PluginDTO): OperationItem<PluginDTO>[] {
  return pluginOperationButton.filter((item) => (item.rule === undefined ? true : item.rule(row)))
}
// 行主按钮（命中显隐规则的第一项；本页恒有命中——设置等无 rule 项兜底，退化分支仅为类型完备）
function rowMainOperationButton(row: PluginDTO): OperationItem<PluginDTO> {
  return rowOperationButtons(row)[0] ?? { label: '', icon: '', code: '' }
}
// 行展开菜单项（主按钮之外的命中项）
function rowDropDownOperationButtons(row: PluginDTO): OperationItem<PluginDTO>[] {
  return rowOperationButtons(row).slice(1)
}
// 行按钮加载中：该插件进行中的操作对应此按钮（进行中的那项显示加载中）
function isRowButtonLoading(row: PluginDTO, buttonCode: string): boolean {
  const publicId = String(row.publicId)
  const opName = inFlightOps.value[publicId] ?? ''
  return isNotBlank(opName) && inFlightOperationButtonCode[opName] === buttonCode
}
// 行按钮置灰：该插件有操作进行中、此按钮属改动类且不是进行中的那一项
function isRowButtonBusyDisabled(row: PluginDTO, buttonCode: string): boolean {
  return (
    isPluginOpInFlight(String(row.publicId)) &&
    changeOperationButtonCodes.includes(buttonCode) &&
    !isRowButtonLoading(row, buttonCode)
  )
}
// 插件的表头
const pluginThead: Ref<Thead<PluginDTO>[]> = ref([
  new Thead({
    type: 'text',
    defaultDisabled: true,
    key: 'name',
    title: '名称',
    hide: false,
    headerAlign: 'center',
    dataAlign: 'center',
    showOverflowTooltip: true
  }),
  new Thead({
    type: 'text',
    defaultDisabled: true,
    key: 'author',
    title: '作者',
    hide: false,
    headerAlign: 'center',
    dataAlign: 'center',
    showOverflowTooltip: true
  }),
  new Thead({
    type: 'text',
    defaultDisabled: true,
    key: 'version',
    title: '版本号',
    hide: false,
    width: 100,
    headerAlign: 'center',
    dataAlign: 'center',
    showOverflowTooltip: true
  }),
  new Thead({
    type: 'custom',
    defaultDisabled: true,
    key: 'source',
    title: '来源',
    hide: false,
    width: 90,
    headerAlign: 'center',
    dataAlign: 'center',
    render: (data, row) => h(StatusTag, { status: buildSourceStatusKey(row) })
  }),
  new Thead({
    type: 'custom',
    defaultDisabled: true,
    key: 'trusted',
    title: '信任',
    hide: false,
    width: 90,
    headerAlign: 'center',
    dataAlign: 'center',
    render: (data) => h(StatusTag, { status: data === true ? 'plugin-trusted' : 'plugin-unverified' })
  }),
  new Thead({
    type: 'datetime',
    defaultDisabled: true,
    key: 'createTime',
    title: '安装时间',
    hide: false,
    width: 180,
    headerAlign: 'center',
    dataAlign: 'center',
    showOverflowTooltip: true
  })
])
// 来源状态 key：官方身份优先（内容摘要命中官方指纹名单→plugin-official 绿），未证实按安装渠道 plugin-{source}（bundled/local/url/marketplace）
function buildSourceStatusKey(plugin: PluginDTO | null | undefined): string {
  return plugin?.official === true ? 'plugin-official' : `plugin-${plugin?.source ?? ''}`
}
// 插件的查询参数
const pluginSearchParams: Ref<PluginQueryDTO> = ref<PluginQueryDTO>(new PluginQueryDTO())
// 被选中的插件（多选，供批量升级）
const selectedPlugins: Ref<PluginDTO[]> = ref([])
// 对话框开关
const dialogState: Ref<boolean> = ref(false)
// 对话框的数据
const dialogData: Ref<PluginDTO> = ref(new PluginDTO())
// 状态抽屉开关
const drawerVisible: Ref<boolean> = ref(false)
// 状态抽屉对应的插件 publicId
const statusPublicId: Ref<string> = ref('')
// 设置对话框开关
const settingDialogState: Ref<boolean> = ref(false)
// 设置对话框对应的插件 publicId
const settingPublicId: Ref<string> = ref('')
// 自定义设置弹窗（dialog 呈现）开关与目标条目（宿主本地状态，打开控制全在宿主）
const customSettingDialogState: Ref<boolean> = ref(false)
// 自定义设置弹窗目标：插件 publicId 与设置页扩展条目 Id（复合键两段）
const customSettingPublicId: Ref<string> = ref('')
const customSettingExtensionId: Ref<string> = ref('')

// 检查更新待办（红点数据源同 store；本页承担答复：升级/跳过/重新提示）
const pluginUpdateStore = usePluginUpdateStore()
// 插件操作进行中表：插件公开 ID → 进行中的操作名（界面原话，与后端操作占位名同词）。每个改动
// 操作发请求前登记、请求结束（成败皆然，含异常）清除，驱动本页置灰与悬停说明；后端操作占位表
// 为最权威兜底（置灰覆盖不到的入口由后端拒绝并带原因）
const inFlightOps: Ref<Record<string, string>> = ref({})

// 该插件是否有改动操作进行中（操作列与「重新提示」的置灰判定）
function isPluginOpInFlight(publicId: string): boolean {
  return isNotBlank(inFlightOps.value[publicId] ?? undefined)
}

// 撞车提示文案：与后端拒绝文案同句式（「该插件正在X，请等X完成后再试」）
function buildOpBusyMessage(publicId: string): string {
  const opName = inFlightOps.value[publicId] ?? ''
  return `该插件正在${opName}，请等${opName}完成后再试`
}

// 登记进行中的操作（首个登记生效——后到请求已被置灰拦住或将被后端拒绝，不覆盖先到的登记）
function registerInFlightOp(publicId: string, opName: string): void {
  if (!isPluginOpInFlight(publicId)) {
    inFlightOps.value = { ...inFlightOps.value, [publicId]: opName }
  }
}

// 清除进行中的操作（与登记同操作名才清除，防串名误清并行请求先到的登记）
function clearInFlightOp(publicId: string, opName: string): void {
  if (inFlightOps.value[publicId] !== opName) {
    return
  }
  const next = { ...inFlightOps.value }
  delete next[publicId]
  inFlightOps.value = next
}

// 包裹改动操作请求：发请求前登记、请求结束（成败皆然，含异常）清除——异常也清除，防按钮永久置灰
async function withInFlightOp<T>(publicId: string, opName: string, request: () => Promise<T>): Promise<T> {
  registerInFlightOp(publicId, opName)
  try {
    return await request()
  } finally {
    clearInFlightOp(publicId, opName)
  }
}

// 已跳过更新的 bundled 插件（来自本页插件列表数据，PluginDTO 透传拒绝标记）
const declinedPlugins = computed<PluginDTO[]>(() => {
  return tableRows.value.filter(
    (plugin) => plugin?.source === 'bundled' && isNotBlank(plugin.upgradeDeclinedBuildId ?? undefined)
  ) as PluginDTO[]
})

// 列表是否存在非官方插件（第三方免责提示仅此时显示，纯官方库下省略；仅 true 视为官方，false/NULL 一律非官方——保守方向）
const hasThirdPartyPlugin = computed(() => {
  return tableRows.value.some((plugin) => plugin?.official !== true)
})

// 待更新区块是否可见（告知类任一非空；可升级项经行内按钮与批量升级答复，不占区块）
const hasPendingEntry = computed(() => {
  return (
    arrayNotEmpty(pluginUpdateStore.forcedList) ||
    arrayNotEmpty(pluginUpdateStore.errorList) ||
    arrayNotEmpty(declinedPlugins.value)
  )
})

// 按插件身份键查其可升级待办
function findAvailableByPublicId(publicId: string): PendingUpgradeDTO | undefined {
  return pluginUpdateStore.availableList.find((item) => item.publicId === publicId)
}

// 选中插件中的可升级待办（批量升级目标）
const selectedAvailableItems = computed<PendingUpgradeDTO[]>(() => {
  const selectedIds = new Set(selectedPlugins.value.map((plugin) => String(plugin.publicId)))
  return pluginUpdateStore.availableList.filter((item) => selectedIds.has(item.publicId))
})

// 批量升级按钮禁用态（未选中任何可升级插件）
const batchUpgradeDisabled = computed(() => arrayIsEmpty(selectedAvailableItems.value))

// 批量卸载按钮禁用态（未选中任何插件）
const batchUninstallDisabled = computed(() => arrayIsEmpty(selectedPlugins.value))

// 版本展示文案（含降级标注）
function versionText(item: PendingUpgradeDTO): string {
  const direction = item.direction === 'down' ? '（降级）' : ''
  return `v${item.installedVersion} → v${item.targetVersion}${direction}`
}

// 插件生命周期操作（安装/重装/升级/信任）成功响应的降级判定：msg 非 "success" 即后端降级文案
// （操作主体成功但激活失败），Success 默认 Msg 为 "success"
function isDegradedMsg(res: { msg: string }): boolean {
  return res.msg !== 'success'
}

// 生命周期操作成功分支提示：降级文案以 warning 取代默认成功提示——同一动作不弹两条成功系提示
function toastSuccessOrDegraded(res: { msg: string }, successToast: () => void): void {
  if (isDegradedMsg(res)) {
    ElMessage.warning(res.msg)
  } else {
    successToast()
  }
}

// 点击升级：先按运行中或排队中任务数分流——N>0 引导先去暂停（服务端必否决，不提供「仍要尝试」），
// N=0 直接确认执行；数字查询失败时如实提示并中止本次点击（不弹确认框——拿不到数字不引导也不放行）
async function handleUpgradeClicked(item: PendingUpgradeDTO) {
  let activeCount: number
  try {
    activeCount = (await taskApi.taskGetActiveCountByPlugin(item.publicId)).data
  } catch (e) {
    ElMessage.error((e as Error).message)
    return
  }
  if (activeCount > 0) {
    ElMessageBox.confirm(
      `该插件有 ${activeCount} 个任务正在运行或排队，升级前需先暂停（已暂停任务不受影响）。`,
      '插件升级',
      { confirmButtonText: '去任务页', cancelButtonText: '取消', type: 'warning' }
    )
      .then(() => {
        router.push({ name: 'taskManage' })
      })
      .catch(() => {})
    return
  }
  ElMessageBox.confirm(`将【${item.pluginName}】升级：${versionText(item)}`, '插件升级', {
    confirmButtonText: '升级', cancelButtonText: '取消'
  })
    .then(() => applyPendingUpgrade(item))
    .catch(() => {})
}

// 执行换版核心（无提示）。单条与批量共用；成功时 result 为响应（msg 非 "success" 即激活失败降级
// 文案），失败（请求异常或被后端否决）时 result 为 null、failure 携带后端返回的失败原因原文
async function doApplyUpgrade(item: PendingUpgradeDTO): Promise<{ result: ApiResult<PluginDTO> | null; failure: string }> {
  const publicId = item.publicId
  if (isPluginOpInFlight(publicId)) {
    return { result: null, failure: buildOpBusyMessage(publicId) }
  }
  try {
    const result = await withInFlightOp(publicId, '升级', () => pluginApi.pluginApplyPendingUpgrade(publicId))
    return { result, failure: '' }
  } catch (e) {
    return { result: null, failure: (e as Error).message }
  }
}

// 单条升级（行内按钮路径）：成败即时提示并刷新；失败提示带后端返回的原因原文
async function applyPendingUpgrade(item: PendingUpgradeDTO) {
  const { result, failure } = await doApplyUpgrade(item)
  if (notNullish(result)) {
    toastSuccessOrDegraded(result, () => ElMessage.success(`【${item.pluginName}】已升级到 v${item.targetVersion}`))
  } else {
    ElMessage.error(`升级失败：【${item.pluginName}】（${failure}）`)
  }
  await pluginUpdateStore.refresh()
  pluginSearchTable.value.doSearch()
}

// 批量升级：顺序升级选中插件中的可升级项（逐项走服务端否决），汇总结果
function handleBatchUpgradeClicked() {
  const targets = selectedAvailableItems.value
  const skipped = selectedPlugins.value.length - targets.length
  const skipText = skipped > 0 ? `，${skipped} 个选中项无可用更新将跳过` : ''
  ElMessageBox.confirm(
    `将升级 ${targets.length} 个插件${skipText}。存在运行中或排队中任务的插件的升级将被阻止。`,
    '批量升级',
    { confirmButtonText: '升级', cancelButtonText: '取消', type: 'warning' }
  )
    .then(async () => {
      let successCount = 0
      const failures: string[] = []
      const degraded: string[] = []
      for (const item of targets) {
        const { result, failure } = await doApplyUpgrade(item)
        if (notNullish(result)) {
          successCount++
          if (isDegradedMsg(result)) {
            degraded.push(`【${item.pluginName}】${result.msg}`)
          }
        } else {
          failures.push(`${item.pluginName}：${failure}`)
        }
      }
      if (arrayIsEmpty(failures)) {
        ElMessage.success(`批量升级完成：${successCount} 个成功`)
      } else {
        ElMessage.warning(`批量升级完成：${successCount} 个成功，${failures.length} 个失败（${failures.join('、')}）`)
      }
      if (arrayNotEmpty(degraded)) {
        ElMessage.warning(`升级后激活失败：${degraded.join('；')}`)
      }
      await pluginUpdateStore.refresh()
      pluginSearchTable.value.doSearch()
    })
    .catch(() => {})
}

// 批量卸载：顺序卸载选中插件（逐项走服务端否决——运行中或排队中任务阻止卸载），失败汇总带原因
function handleBatchUninstallClicked() {
  const targets = selectedPlugins.value
  ElMessageBox.confirm(
    `确认卸载选中的 ${targets.length} 个插件？卸载后其扩展功能将不可用；存在运行中或排队中任务的插件的卸载将被阻止。`,
    '批量卸载',
    { confirmButtonText: '卸载', cancelButtonText: '取消', type: 'warning' }
  )
    .then(async () => {
      let successCount = 0
      const failures: string[] = []
      for (const plugin of targets) {
        try {
          await withInFlightOp(String(plugin.publicId), '卸载', () =>
            pluginApi.pluginUnInstall(String(plugin.publicId))
          )
          successCount++
        } catch (e) {
          failures.push(`${String(plugin.name)}：${(e as Error).message}`)
        }
      }
      if (arrayIsEmpty(failures)) {
        ElMessage.success(`批量卸载完成：${successCount} 个成功`)
      } else {
        ElMessage.warning(`批量卸载完成：${successCount} 个成功，${failures.length} 个失败（${failures.join('、')}）`)
      }
      await pluginUpdateStore.refresh()
      pluginSearchTable.value.doSearch()
    })
    .catch(() => {})
}

// 跳过此构建：持久化拒绝标记，下次启动对等值 buildId 静默跳过，直到新构建出现
function handleDeclineClicked(item: PendingUpgradeDTO) {
  ElMessageBox.confirm(
    `跳过【${item.pluginName}】的此构建（v${item.targetVersion}）？下次启动不再提示，直到新构建出现。`,
    '跳过此构建',
    { confirmButtonText: '跳过', cancelButtonText: '取消', type: 'warning' }
  )
    .then(async () => {
      try {
        await withInFlightOp(item.publicId, '跳过此构建', () => pluginApi.pluginDeclinePendingUpgrade(item.publicId))
        ElMessage.success('已跳过此构建')
      } catch (e) {
        ElMessage.error((e as Error).message)
      } finally {
        await pluginUpdateStore.refresh()
        pluginSearchTable.value.doSearch()
      }
    })
    .catch(() => {})
}

// 重新提示（反悔入口）：清除拒绝标记并立即重跑检测重建待办
async function handleRestoreClicked(plugin: PluginDTO) {
  try {
    await withInFlightOp(String(plugin.publicId), '重新提示', () =>
      pluginApi.pluginRestorePendingUpgrade(String(plugin.publicId))
    )
    ElMessage.success('已恢复更新提示')
  } catch (e) {
    ElMessage.error((e as Error).message)
  } finally {
    await pluginUpdateStore.refresh()
    pluginSearchTable.value.doSearch()
  }
}

// 「重新提示」按钮状态：该插件有其它操作进行中时置灰并悬停说明；自身进行中显示加载中
function isRestoreOpInFlight(plugin: PluginDTO): boolean {
  return inFlightOps.value[String(plugin.publicId)] === '重新提示'
}
function isRestoreBusyDisabled(plugin: PluginDTO): boolean {
  return isPluginOpInFlight(String(plugin.publicId)) && !isRestoreOpInFlight(plugin)
}

// 方法
// 分页查询插件
async function queryPage(page: Page<PluginDTO>): Promise<Page<PluginDTO>> {
  pluginSearchParams.value.name.operator = Operator.OpLike
  pluginSearchParams.value.author.operator = Operator.OpLike
  const response = await pluginApi.pluginQueryPage(page, pluginSearchParams.value)
  tableRows.value = (response.data?.data ?? []).filter(notNullish)
  return response.data
}
// 自定义操作栏按钮点击：构造与公共操作栏同形的响应（id 取行键）走同一分发
function handleCustomRowButtonClicked(row: PluginDTO, item: OperationItem<PluginDTO>) {
  const operationResponse: DataTableOperationResponse<PluginDTO> = {
    id: String(row.id),
    code: item.code,
    data: row
  }
  handleRowButtonClicked(operationResponse)
}
// 处理插件数据行按钮点击事件
function handleRowButtonClicked(op: DataTableOperationResponse<PluginDTO>) {
  switch (op.code) {
    case DialogMode.VIEW:
      dialogData.value = op.data
      dialogState.value = true
      break
    case 'settings':
      handleSettingsClicked(op.data)
      break
    case 'trust':
      handleTrust(op.data)
      break
    case 'reinstall':
      beforeReInstall(String(op.data.publicId))
      break
    case 'status':
      statusPublicId.value = String(op.data.publicId)
      drawerVisible.value = true
      break
    case 'upgrade': {
      const item = findAvailableByPublicId(String(op.data.publicId))
      if (isNullish(item)) {
        ElMessage.info('该插件无可用更新')
      } else {
        handleUpgradeClicked(item)
      }
      break
    }
    case 'decline': {
      const item = findAvailableByPublicId(String(op.data.publicId))
      if (isNullish(item)) {
        ElMessage.info('该插件无可用更新')
      } else {
        handleDeclineClicked(item)
      }
      break
    }
    case 'uninstall':
      unInstall(String(op.data.publicId))
      break
    default:
      break
  }
}
// 处理被选中的插件改变的事件（多选；选中集供批量升级使用）
function handleSelectionChange(selections: PluginDTO[]) {
  selectedPlugins.value = selections
}
// 重新安装前询问安装来源
async function beforeReInstall(pluginPublicId: string) {
  ElMessageBox.confirm('请选择修复方式', '', {
    confirmButtonText: '自动修复',
    cancelButtonText: '选择安装包修复',
    type: 'warning',
    distinguishCancelAndClose: true
  })
    .then(() => reInstall(pluginPublicId))
    .catch(async (action: 'cancel' | 'close') => {
      if (action === 'cancel') {
        const packagePath = await selectPackage()
        if (isNotBlank(packagePath)) {
          return reInstallFromPath(pluginPublicId, packagePath)
        }
      }
    })
}
// 重新安装（自动修复）：信任沿用原记录——后端重装不重写信任声明（修复前后信任状态保持）
async function reInstall(pluginPublicId: string) {
  try {
    const result = await withInFlightOp(pluginPublicId, '修复', () => pluginApi.pluginReinstall(pluginPublicId))
    pluginSearchTable.value.doSearch()
    toastSuccessOrDegraded(result, () => ElMessage({ type: 'success', message: '修复完成' }))
  } catch (e) {
    pluginSearchTable.value.doSearch()
    ElMessage({ type: 'error', message: `修复失败，${(e as Error).message}` })
  }
}
// 卸载
async function unInstall(pluginPublicId: string) {
  ElMessageBox.confirm('确认卸载该插件？卸载后其扩展功能将不可用。', '卸载插件', {
    confirmButtonText: '卸载', cancelButtonText: '取消', type: 'warning'
  })
    .then(async () => {
      try {
        await withInFlightOp(pluginPublicId, '卸载', () => pluginApi.pluginUnInstall(pluginPublicId))
        pluginSearchTable.value.doSearch()
        ElMessage({ type: 'success', message: '已卸载' })
      } catch (e) {
        pluginSearchTable.value.doSearch()
        ElMessage({ type: 'error', message: `卸载失败，${(e as Error).message}` })
      }
    })
    .catch(() => {})
}
// 「设置」入口分流：状态 DTO 的 settingsPageExtensionId 是清单静态声明面（未激活插件同样返回），
// 与生命周期态、settingsPresent 呈现形式共同分流——无声明开标准设置弹窗；有声明时运行中直达
// 自定义页（route 整页 / dialog 弹窗两形态）、未运行确认后激活再进。
// 替代式语义：声明自定义设置页后标准弹窗对该插件不再出现
async function handleSettingsClicked(plugin: PluginDTO) {
  const publicId = String(plugin.publicId)
  let lifecycleState = ''
  let settingsPageExtensionId = ''
  let settingsPresent = ''
  try {
    const status = (await pluginApi.pluginGetStatus(publicId)).data
    lifecycleState = status?.lifecycleState ?? ''
    settingsPageExtensionId = status?.settingsPageExtensionId ?? ''
    settingsPresent = status?.settingsPresent ?? ''
  } catch (e) {
    ElMessage.error((e as Error).message)
    return
  }
  if (isBlank(settingsPageExtensionId)) {
    settingPublicId.value = publicId
    settingDialogState.value = true
    return
  }
  if (lifecycleState === 'activating' || lifecycleState === 'stopping') {
    ElMessage.info('插件正在启动/停止，请稍后再试')
    return
  }
  // 自定义页呈现形式分流：dialog 开弹窗壳（不走路由），route 跳整页路由
  const isDialogPresent = settingsPresent === 'dialog'
  if (lifecycleState === 'active') {
    if (isDialogPresent) {
      openPluginSettingsDialog(publicId, settingsPageExtensionId)
    } else {
      goToPluginSettingsPage(publicId, settingsPageExtensionId)
    }
    return
  }
  // 操作进行中：不打开「是否现在运行」确认框——提示与操作栏置灰悬停同句（「运行」在后端取操作占位兜底）
  if (isPluginOpInFlight(publicId)) {
    ElMessage.info(buildOpBusyMessage(publicId))
    return
  }
  ElMessageBox.confirm('该插件的设置页面需要运行插件，是否现在运行？', '运行插件', {
    confirmButtonText: '运行', cancelButtonText: '取消'
  })
    .then(() => {
      if (isDialogPresent) {
        activateThenOpenSettingsDialog(publicId, settingsPageExtensionId)
      } else {
        activateThenGoToSettingsPage(publicId, settingsPageExtensionId)
      }
    })
    .catch(() => {})
}

// 跳转插件自定义设置页。路由名 = publicId/extensionId 复合名（与侧栏菜单跳转同一注册面）；
// 路由未注册说明设置页条目被参与度停用——提示且不跳转
function goToPluginSettingsPage(publicId: string, extensionId: string) {
  const routeName = `${publicId}/${extensionId}`
  if (router.hasRoute(routeName)) {
    router.push({ name: routeName })
  } else {
    ElMessage.warning('设置页条目已被参与度停用')
  }
}

// 确认运行后激活插件并进入其自定义设置页。激活返回早于前端扩展路由注册（参与者编排 + 前端
// 事件推送有时延），短重试（10×200ms）等待路由就绪再跳转；激活失败透传原因，未信任门控的
// 拒绝文案叠加信任指引（信任保持管理页专职入口，此处不做引导信任流）
async function activateThenGoToSettingsPage(publicId: string, extensionId: string) {
  try {
    await withInFlightOp(publicId, '运行', () => pluginApi.pluginActivate(publicId))
  } catch (e) {
    const reason = (e as Error).message
    const trustHint = reason.includes('未信任') ? '，请先在插件管理中信任该插件' : ''
    ElMessage.error(`${reason}${trustHint}`)
    return
  }
  const routeName = `${publicId}/${extensionId}`
  for (let i = 0; i < 10; i++) {
    if (router.hasRoute(routeName)) {
      router.push({ name: routeName })
      return
    }
    await new Promise((resolve) => setTimeout(resolve, 200))
  }
  if (router.hasRoute(routeName)) {
    router.push({ name: routeName })
  } else {
    ElMessage.info('插件已运行，请稍后从菜单或再次点击设置进入')
  }
}

// 打开插件自定义设置弹窗（dialog 呈现）。内容组件按复合键存于前端扩展注册表——注册表无该
// 条目说明设置页条目被参与度停用，提示且不开弹窗（与 route 路同款停用文案）
function openPluginSettingsDialog(publicId: string, extensionId: string) {
  if (slotRegistryStore.viewSlots.has(`${publicId}/${extensionId}`)) {
    customSettingPublicId.value = publicId
    customSettingExtensionId.value = extensionId
    customSettingDialogState.value = true
  } else {
    ElMessage.warning('设置页条目已被参与度停用')
  }
}

// 确认运行后激活插件并打开其设置弹窗。激活返回早于前端扩展注册表条目注册（参与者编排 +
// 前端事件推送有时延），短重试（10×200ms）等待注册表条目就绪再开弹窗；激活失败透传原因，
// 未信任门控的拒绝文案叠加信任指引（信任保持管理页专职入口，此处不做引导信任流）
async function activateThenOpenSettingsDialog(publicId: string, extensionId: string) {
  try {
    await withInFlightOp(publicId, '运行', () => pluginApi.pluginActivate(publicId))
  } catch (e) {
    const reason = (e as Error).message
    const trustHint = reason.includes('未信任') ? '，请先在插件管理中信任该插件' : ''
    ElMessage.error(`${reason}${trustHint}`)
    return
  }
  const slotId = `${publicId}/${extensionId}`
  for (let i = 0; i < 10; i++) {
    if (slotRegistryStore.viewSlots.has(slotId)) {
      openPluginSettingsDialog(publicId, extensionId)
      return
    }
    await new Promise((resolve) => setTimeout(resolve, 200))
  }
  if (slotRegistryStore.viewSlots.has(slotId)) {
    openPluginSettingsDialog(publicId, extensionId)
  } else {
    ElMessage.info('插件已运行，请稍后再次点击设置进入')
  }
}

// 设置插件信任状态（手动信任/取消信任）：取消信任即时停用运行时——确认框按运行中或排队中任务数
// 明示代价（数字含等待中）；数字查询失败时如实提示并中止本次点击（不弹确认框——拿不到数字不明示代价）
async function handleTrust(plugin: PluginDTO) {
  const publicId = String(plugin.publicId)
  if (plugin.trusted === true) {
    let activeCount: number
    try {
      activeCount = (await taskApi.taskGetActiveCountByPlugin(publicId)).data
    } catch (e) {
      ElMessage.error((e as Error).message)
      return
    }
    const message = activeCount > 0
      ? `取消信任将立即停用该插件，其 ${activeCount} 个任务将失败终止。确认取消信任？`
      : '取消信任将立即停用该插件。确认取消信任？'
    ElMessageBox.confirm(message, '取消信任', {
      confirmButtonText: '取消信任', cancelButtonText: '保留', type: 'warning'
    })
      .then(async () => {
        try {
          await withInFlightOp(publicId, '取消信任', () => pluginApi.pluginSetTrusted(publicId, false, true))
          pluginSearchTable.value.doSearch()
          ElMessage.success('已取消信任并停用')
        } catch (e) {
          ElMessage.error((e as Error).message)
        }
      })
      .catch(() => {})
  } else {
    try {
      const result = await withInFlightOp(publicId, '设置信任', () => pluginApi.pluginSetTrusted(publicId, true))
      pluginSearchTable.value.doSearch()
      toastSuccessOrDegraded(result, () => ElMessage.success('已信任并激活'))
    } catch (e) {
      ElMessage.error((e as Error).message)
    }
  }
}
// 选择安装包
async function selectPackage(): Promise<string | undefined> {
  const response = await fileSysUtilApi.fileSysUtilSelectFile('选择插件安装包', undefined, [
    { DisplayName: '插件包', Pattern: '*.zip' }
  ])
  if (ApiUtil.check(response)) {
    const dirSelectResult = ApiUtil.data(response) as { canceled: boolean; filePaths: string[] }
    if (!dirSelectResult.canceled && arrayNotEmpty(dirSelectResult.filePaths)) {
      return dirSelectResult.filePaths[0]
    }
  }
  return undefined
}
async function handleInstallClicked() {
  const packagePath = await selectPackage()
  if (isNotBlank(packagePath)) {
    // 手动安装（用户选择的本地包）知情同意：告知完整宿主能力风险，确认后传 trusted=true；取消则不安装。
    // 文案中性化——不断言包的发布者身份，官方判定由 host 指纹名单在安装后给出（列表绿「官方」标呈现）
    ElMessageBox.confirm(
      '此插件非随主程序捆绑分发，安装运行后将获得宿主完整权限，包括：读写你的全部资源库数据、创建下载任务、发起任意网络请求、打开原生窗口、执行任意代码。<br><br>注意：插件作者身份无法验证，运行期间造成的数据外泄或损坏将不可逆。<br><br>请仅在你了解并信任该插件及其作者时确认安装。',
      '安装插件',
      { confirmButtonText: '确认安装', cancelButtonText: '取消', type: 'warning', dangerouslyUseHTMLString: true }
    )
      .then(() => installFromPath(packagePath, true))
      .catch(() => {})
  }
}
// 通过安装包路径安装插件。trusted 透传知情同意结果（true=已确认信任；false=未信任，装后需手动信任）
async function installFromPath(packagePath: string, trusted: boolean = false) {
  try {
    const result = await pluginApi.pluginInstallFromPath(packagePath, trusted)
    toastSuccessOrDegraded(result, () => ApiUtil.msg(result))
    pluginSearchTable.value.doSearch()
  } catch (e) {
    ElMessage.error((e as Error).message)
  }
}
// 通过安装包路径重新安装插件（选择安装包修复）：信任沿用原记录
async function reInstallFromPath(publicPublicId: string, packagePath: string) {
  try {
    const result = await withInFlightOp(publicPublicId, '修复', () =>
      pluginApi.pluginReinstallFromPath(publicPublicId, packagePath)
    )
    toastSuccessOrDegraded(result, () => ApiUtil.msg(result))
    pluginSearchTable.value.doSearch()
  } catch (e) {
    ElMessage.error((e as Error).message)
  }
}
</script>
<template>
  <base-view>
    <template #default>
      <div class="plugin-manage-container">
        <!-- 检查更新告知区块：可升级项经行内按钮与批量升级答复，此处仅保留告知与反悔（已跳过/已自动升级/安装失败） -->
        <div
          v-if="hasPendingEntry"
          class="plugin-pending-panel"
        >
          <div
            v-if="arrayNotEmpty(declinedPlugins)"
            class="plugin-pending-group"
          >
            <div class="plugin-pending-group-title">已跳过</div>
            <div
              v-for="plugin in declinedPlugins"
              :key="plugin.id"
              class="plugin-pending-row"
            >
              <span class="plugin-pending-name">{{ plugin.name }}</span>
              <span class="plugin-pending-version">已跳过构建 {{ plugin.upgradeDeclinedBuildId }}</span>
              <!-- 该插件有操作进行中时置灰并悬停说明；自身进行中显示加载中 -->
              <el-tooltip
                :disabled="!isRestoreBusyDisabled(plugin)"
                :content="buildOpBusyMessage(String(plugin.publicId))"
                placement="top"
              >
                <span class="plugin-op-restore-wrapper">
                  <el-button
                    size="small"
                    :loading="isRestoreOpInFlight(plugin)"
                    :disabled="isRestoreBusyDisabled(plugin)"
                    @click="handleRestoreClicked(plugin)"
                  >
                    重新提示
                  </el-button>
                </span>
              </el-tooltip>
            </div>
          </div>
          <div
            v-if="arrayNotEmpty(pluginUpdateStore.forcedList)"
            class="plugin-pending-group"
          >
            <div class="plugin-pending-group-title">已自动升级</div>
            <div
              v-for="item in pluginUpdateStore.forcedList"
              :key="item.publicId"
              class="plugin-pending-row"
            >
              <span class="plugin-pending-name">{{ item.pluginName }}</span>
              <span class="plugin-pending-version">{{ versionText(item) }}（已装版本契约不兼容，已强制升级）</span>
            </div>
          </div>
          <div
            v-if="arrayNotEmpty(pluginUpdateStore.errorList)"
            class="plugin-pending-group"
          >
            <div class="plugin-pending-group-title">捆绑包安装失败</div>
            <div
              v-for="(item, index) in pluginUpdateStore.errorList"
              :key="index"
              class="plugin-pending-row"
            >
              <span class="plugin-pending-name">{{ item.pluginName }}</span>
              <span class="plugin-pending-message">{{ item.message }}</span>
            </div>
          </div>
        </div>
        <!-- 第三方免责提示：仅列表存在非官方插件时显示 -->
        <div
          v-if="hasThirdPartyPlugin"
          class="plugin-disclaimer"
        >
          来源标记区分官方与第三方插件；第三方插件由其作者独立维护，相关问题请咨询插件作者。
        </div>
        <search-table
          ref="pluginSearchTable"
          v-model:page="pluginPage"
          class="plugin-manage-left-search-table"
          data-key="id"
          :operation-button="pluginOperationButton"
          :custom-operation-button="true"
          :thead="pluginThead"
          :search="queryPage"
          :multi-select="true"
          :selectable="true"
          :page-sizes="[10, 20, 50, 100]"
          :operation-width="280"
          toolbar-radius="var(--app-radius)"
          data-radius="var(--app-radius)"
          @row-button-clicked="handleRowButtonClicked"
          @selection-change="handleSelectionChange"
        >
          <template #toolbarMain>
            <!-- 第一行：按钮类操作（批量卸载为破坏性操作：danger + tone-fail） -->
            <el-button
              :disabled="batchUpgradeDisabled"
              @click="handleBatchUpgradeClicked"
            >
              批量升级
            </el-button>
              <el-button
                type="danger"
                class="tone-fail"
                :disabled="batchUninstallDisabled"
                @click="handleBatchUninstallClicked"
              >
                批量卸载
              </el-button>
              <el-button
                type="primary"
                @click="handleInstallClicked"
              >
                安装
              </el-button>
              <!-- 第二行：输入类筛选（全宽元素强制分行——工具栏显式分行由消费者负责） -->
              <div class="plugin-toolbar-filter-row">
                <el-input
                  v-model="pluginSearchParams.name.value"
                  class="plugin-name-search-input"
                  placeholder="输入名称"
                  clearable
                  @clear="pluginSearchParams.name.value = null"
                />
                <el-input
                  v-model="pluginSearchParams.author.value"
                  class="plugin-author-search-input"
                  placeholder="输入作者"
                  clearable
                  @clear="pluginSearchParams.author.value = null"
                />
                <el-select
                  v-model="pluginSearchParams.source.value"
                  class="plugin-source-search-select"
                  placeholder="选择来源"
                  clearable
                  @clear="pluginSearchParams.source.value = null"
                >
                  <el-option
                    label="捆绑"
                    value="bundled"
                  />
                  <el-option
                    label="本地"
                    value="local"
                  />
                  <el-option
                    label="网络"
                    value="url"
                  />
                  <el-option
                    label="市场"
                    value="marketplace"
                  />
                </el-select>
              </div>
          </template>
          <template #toolbarDropdown>
            <el-button />
          </template>
          <!-- 操作列自定义渲染：与公共操作栏同规则（命中显隐规则的首项为主按钮、其余进展开菜单）；
               该插件有操作进行中时，进行中的那项显示加载中、其余改动按钮置灰并悬停说明原因，
               设置/查看/状态照常可点（悬停说明先例 BackupManage 操作栏） -->
          <template #customOperations="{ row }">
            <el-tooltip
              :disabled="!isRowButtonBusyDisabled(row, rowMainOperationButton(row).code)"
              :content="buildOpBusyMessage(String(row.publicId))"
              placement="top"
            >
              <el-dropdown
                placement="left"
                :popper-options="operationPopperOptions"
              >
                <el-button
                  :type="rowMainOperationButton(row).buttonType"
                  :icon="rowMainOperationButton(row).icon"
                  :loading="isRowButtonLoading(row, rowMainOperationButton(row).code)"
                  :disabled="isRowButtonBusyDisabled(row, rowMainOperationButton(row).code)"
                  @click="handleCustomRowButtonClicked(row, rowMainOperationButton(row))"
                >
                  {{ rowMainOperationButton(row).label }}
                </el-button>
                <template #dropdown>
                  <el-dropdown-menu>
                    <el-dropdown-item
                      v-for="item in rowDropDownOperationButtons(row)"
                      :key="item.code"
                      :icon="item.icon"
                      :disabled="isRowButtonBusyDisabled(row, item.code)"
                      @click="handleCustomRowButtonClicked(row, item)"
                    >
                      <!-- 置灰项的悬停说明：说明面铺满菜单项内容行（菜单项 li 的禁用态不接监听，禁用按钮式鼠标事件落在承载 span 上） -->
                      <el-tooltip
                        :disabled="!isRowButtonBusyDisabled(row, item.code)"
                        :content="buildOpBusyMessage(String(row.publicId))"
                        placement="top"
                      >
                        <span class="plugin-op-item-tip">{{ item.label }}</span>
                      </el-tooltip>
                    </el-dropdown-item>
                  </el-dropdown-menu>
                </template>
              </el-dropdown>
            </el-tooltip>
          </template>
        </search-table>
      </div>

      <el-drawer
        v-model="drawerVisible"
        title="插件状态"
        direction="rtl"
        size="450px"
        :destroy-on-close="false"
      >
        <PluginStatusPanel
          v-if="isNotBlank(statusPublicId)"
          :public-id="statusPublicId"
        />
      </el-drawer>
    </template>
    <template #dialog>
      <plugin-dialog
        v-model:form-data="dialogData"
        v-model:state="dialogState"
        :mode="DialogMode.VIEW"
      />
      <!-- 常驻挂载、开关纯由 state 控制：AutoHeightDialog 依赖 @open 做高度封顶测量，
           同 tick 先赋 publicId 再开窗的 v-if 首挂形态会让 @open 不发射、测量零执行 -->
      <plugin-setting-dialog
        v-model:state="settingDialogState"
        :public-id="settingPublicId"
      />
      <plugin-custom-setting-dialog
        v-model:state="customSettingDialogState"
        :public-id="customSettingPublicId"
        :extension-id="customSettingExtensionId"
      />
    </template>
  </base-view>
</template>

<style scoped>
.plugin-manage-container {
  display: flex;
  flex-direction: column;
  justify-content: center;
  align-items: center;
  /* 容器不带底色：一体感由 SearchTable 自身的工具栏面与数据面（含分页面）连成的卡片承担；
     间距纯 margin（原 padding+margin 各 5px 中的 padding 用于把底色铺到内部元素之外，随底色移除退役，总边距 10px 不变） */
  width: calc(100% - 20px);
  height: calc(100% - 20px);
  margin: 10px;
}
.plugin-manage-left-search-table {
  flex: 1;
  min-height: 0;
  width: 100%;
}
/* 工具栏第二行：输入类筛选容器（全宽强制分行，内部可放多个输入控件） */
.plugin-toolbar-filter-row {
  width: 100%;
  display: flex;
  gap: 8px;
}
/* 工具栏折行后筛选控件的宽度约束（无约束的输入框折行点不可控） */
.plugin-name-search-input {
  width: 220px;
}
.plugin-author-search-input {
  width: 180px;
}
.plugin-source-search-select {
  width: 140px;
}
/* 第三方免责提示行（插件列表上方 muted 小字） */
.plugin-disclaimer {
  flex-shrink: 0;
  width: 100%;
  color: var(--app-text-secondary);
  font-size: 12px;
  margin-bottom: 5px;
  box-sizing: border-box;
}
/* 检查更新待办区块（有待办时显示于表格上方） */
.plugin-pending-panel {
  flex-shrink: 0;
  width: 100%;
  max-height: 30%;
  overflow-y: auto;
  /* 容器去底色后自带卡片面，与下方 SearchTable 卡片各自成块 */
  background: var(--app-bg-surface);
  border-radius: var(--app-radius);
  margin-bottom: 5px;
  padding: 5px 10px;
  box-sizing: border-box;
}
.plugin-pending-group-title {
  color: var(--app-text-secondary);
  font-size: 12px;
  margin: 5px 0;
}
.plugin-pending-row {
  display: flex;
  align-items: center;
  gap: 10px;
  margin: 4px 0;
}
.plugin-pending-name {
  color: var(--app-text-primary);
  min-width: 140px;
}
.plugin-pending-version {
  color: var(--app-text-regular);
  flex: 1;
}
.plugin-pending-message {
  color: var(--app-text-regular);
  flex: 1;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
/* 「重新提示」按钮悬停说明的承载面（禁用按钮不发鼠标事件，悬停监听落在外层 span——先例 BackupManage 操作栏） */
.plugin-op-restore-wrapper {
  display: inline-flex;
}
/* 置灰菜单项悬停说明的承载面：铺满菜单项内容行（菜单项 li 禁用态不接监听，承载 span 代为触发） */
.plugin-op-item-tip {
  display: block;
  flex: 1;
}
</style>
