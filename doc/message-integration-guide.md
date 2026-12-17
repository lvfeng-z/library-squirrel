# 消息系统接入指南（通知中心 + 消息提醒系统）

面向后续要向前端用户展示消息的生产者：未来的后台操作（合并、翻译、AI 自动加标签、查重等）与任何消费后端事件的前端模块。两个系统于 2026-08 建成，设计依据见 `../library-squirrel-docs/plan/通知中心通用化方案.md` 与 `../library-squirrel-docs/plan/通用消息提醒系统设计方案.md`。

## 一、四轨机制地图：先选对通道

| 你的需求 | 用哪个 | 形态 |
|---|---|---|
| 用户刚做的操作成败（保存/删除/加载失败） | ElMessage | 顶部居中，瞬时消失 |
| 后台任务的持久追踪（进度/状态/回看/跳转） | **通知中心** | 右侧边栏消息列表，终态保留 |
| 后台事件结局的醒目一过性提醒 | **消息提醒系统 `announce`** | 右上角堆叠卡片，自动关闭 |
| 异步事件需用户决策/动作 | 专用对话框（参考 `ChangeConfirmDialog`） | 模态 |

典型组合（任务型生产者）：通知中心全程追踪 + `announce` 终态提醒，**显式两调**，两系统互不代管（无联动 API）。

判定要点：
- 同步操作反馈绝不走 `announce`（那是 ElMessage 的职责）。
- 异步结局绝不走 ElMessage——用户可能停留在别的页面会错过，且无批量聚合。
- **异步中途的自恢复瞬态提示**（无需决策、无需留档、条件会自行消失）走 ElMessage 轻提示——非「结局」不入 `announce`（无终态语义），通知中心留档对瞬态过重。要求**生产端自带冷却去重**（风暴期不刷屏）。先例：分享接收拨号配额耗尽（后端 10s 冷却去重后推 `share-events` `dial-quota-full`，`MainIpcListener` 转译 ElMessage.warning「等待配额恢复」）。
- 要留档（事后回看）就必须自己调通知中心，`announce` 不会代写。

另有无文本的**常驻入口提示**通道：菜单红点（`useMenuBadgeStore`，`frontend/src/store/UseMenuBadgeStore.ts`）——按菜单项 slotId 写入计数即在侧边菜单对应按钮显示角标（0 隐藏），适用于「有 N 件事等在某页面处理」的待办类提醒（先例：插件检查更新红点）。它与四轨正交：红点管常驻可发现性，事件结局仍按上表选轨。

## 二、通知中心（持久追踪）

store：`useNotificationStore`（`frontend/src/store/UseNotificationStore.ts`）；UI：`NotificationList.vue`（MainLayout 挂载，右侧边栏）。

```ts
add(item: NewNotificationItem): string                      // 建通知，返回 id
update(id: string, partial: Partial<NewNotificationItem>): void  // 原地合并（顶层整体替换）
remove(id: string): void                                     // 撤销追踪时用；不是终态语义
get(id) / getRange(...) / count（总数） / activeCount（仅活跃）
```

字段（`frontend/src/model/util/NotificationItem.ts`）：

| 字段 | 说明 |
|---|---|
| `level` | `'info'\|'success'\|'warning'\|'error'`，严重度着色；**不是生命周期**，终态用 `terminal` |
| `title` | 标题 |
| `category?` | 业务分类（`'task'`/`'merge'`…），供未来过滤 |
| `statusText?` | 状态描述（"下载中"/"完成"/"失败"） |
| `progress?` | `{current, total, percent?}` 动态进度，面板渲染进度条 |
| `exception?` | 失败时的错误描述 |
| `route?` | `{name, params?, query?}` 点击跳转（vue-router 路由 name，如 `'taskManage'`） |
| `render?` | 兜底自绘（返回 VNode），存在则覆盖默认渲染 |
| `terminal?` | 终态标记；置 true 后须放弃 id 引用（见下） |

### 标准生命周期骨架

```ts
const notificationStore = useNotificationStore()
// 开始
const notificationId = notificationStore.add({
  level: 'info',
  category: 'myop',
  title: `操作【${name}】`,
  statusText: '进行中',
  progress: { current: 0, total: 100 },
  route: { name: 'targetPage' }
})
// 进度事件到达
notificationStore.update(notificationId, { progress: { current: finished, total } })
// 终态到达
notificationStore.update(notificationId, { terminal: true, level: 'success', statusText: '完成' })
useReminderStore().announce({ level: 'success', title: '操作完成', message: `操作【${name}】完成`, category: 'myop' })
myState.notificationId = undefined // 终态脱离：放弃引用
```

### 终态脱离不变量（最重要的纪律）

置 `terminal: true` 后**必须放弃持有的活跃通知 id 引用**（置 undefined / 从活跃跟踪表移除）。终态条目靠"无人引用"存活：任何全量重建/清理逻辑只 remove 仍被引用的活跃通知；终态后仍在清理路径 remove，会把用户的回看条目删掉。任务通知中心的应用级消费方（见下节）会保留终态条目的归档引用但不做清理 remove；删除终态条目只能走 `notificationStore.remove` 原入口，并同步主程序恢复记录。

### 任务通知中心的应用级消费方

任务状态通知由 `useTaskNotificationStore`（`frontend/src/store/UseTaskStore.ts`）独立于任务管理页面跟踪，不再由任务页行 store 创建：

- 订阅范围 `notification` 只接收活跃**父任务摘要与独立任务**；父任务聚合为一条常规进度通知（名称、执行中/已完成、进度），完成后更新这一条并留档。关闭通知面板、离开任务管理、切页都不释放该订阅。
- 任务标识 + 执行轮次区分重新执行；同轮次的迟到/重复活跃进度不能把已留档终态转回活跃。终态与移除关联同一执行轮次，同轮次迟到的移除不撤销留档。
- 通知留档与弹出提醒分别更新；已展示提醒按执行轮次去重。前端应用通知状态并完成提醒去重后才向主程序发送确认（`AcknowledgeTaskReminder`），主程序按窗口身份保留活动摘要、最近 500 条/10 分钟终态留档与提醒确认标识，页面重载时由 `GetTaskNotificationRecovery` 恢复；超过补取范围的终态不补弹提醒，任务页按持久任务状态显示。
- 终态通知删除仍走 `notificationStore.remove` 原入口，并经 `RemoveTaskTerminalNotification` 同步到主程序恢复记录。
- 待确认事项继续走独立事件 `taskStatus-duplicateDetected`（带子任务 `taskId`、`confirmRequestId`、`round`），确认窗口不变；当前待确认列表由 `ListTaskConfirmRequests` 从主程序当前等待记录分页重新取得。
- 桌面推送模式由 `config.yaml` 的 `task.pushMode` 固定：默认 `subscription`；显式 `snapshot` 回退旧整份快照推送并重启生效。旧配置的 `task.useSnapshotMode` 在加载时迁移为新默认并记录，一次启动只应用一种桌面推送来源；回退路径的快照事件同样进入该应用级消费方。

### 行为边界

- 会话级、不持久化到磁盘：普通条目刷新即清空；任务通知由主程序按窗口保留活动摘要与终态留档，WebView 重载后经 `GetTaskNotificationRecovery` 恢复（见「任务通知中心的应用级消费方」）；无自动淘汰——低价值高频事件不要每条都 `add`。
- `update` 顶层整体替换：`update(id, { progress: { current: 5 } })` 会丢 `total`，progress 必须传完整对象。
- 角标 = 仅活跃（非终态）条目数；列表最新在前（分页第 1 页为最新条目），终态条目变暗。
- `route` 只能跳路由页；对话框类入口（如作品详情）无法精确落点。

## 三、消息提醒系统（瞬时醒目）

store：`useReminderStore`（`frontend/src/store/UseReminderStore.ts`）；UI：`ReminderStack.vue`（MainLayout 挂载，右上角）。

```ts
announce(input: ReminderInput): void
// { level, title, message, category?, duration? }
```

聚合语义（调用前必读）：

- 300ms 聚合窗内按（**category + level + title**）合并为一张卡片（一次快照触发的多条 announce 在同一同步循环入队，短窗即可完整聚合同批条目）。
- 组内 1 条 → 原样展示；N 条 → 计数 + 前 3 条 + "等 N 条"。
- 同屏最多 3 张卡片，超出排队（尾部显示排队数，随关闭补位）。
- **title 即分组头**：希望批量合并就给相同 title（如「任务完成」「合并完成」）；每条给不同 title 则聚合失效、弹一堆。
- `duration` 缺省按 level：普通 4.5s，error 8s（更长供阅读）。
- 卡片可手动关闭（标题行 × 按钮），关闭后排队卡片自动补位。

使用时机：异步后台事件的**结局**（完成/失败/部分完成），此时用户可能停留在任意页面。同步操作反馈禁用此通道（用 ElMessage）。

## 四、数据源是后端事件时的接入骨架

消息源自后端（Wails Events）时，在 `MainIpcListener.ts` 注册监听并转译为上述两系统调用。任务状态有三种到达形态：

- **旧增量事件**（`task-events`/`parent-events`，`WailsTaskEventPusher` 保留实现与兜底/测试调用，当前桌面配置不选用）→ 直接映射 `add`/`update`/`announce`。
- **全量快照**（旧快照推送回退路径）→ 消费端必须做**迁移检测**：对比替换前状态（prev），判据是「prev 是否已终态」——prev 非终态（活跃/待确认/暂停等）→终态即转终态 + `announce` + 脱离；prev 已终态则跳过（防重复）；prev 缺席按通道区分：快照的移除缓冲（removedItems）仅含本会话新近终止任务，缺席即瞬时任务（全生命周期落在后端防抖窗内），**要提醒**；live 列表可能携带从 DB 装载的历史终态条目（用户 Start 连历史终态子任务一起装载），**不提醒**。任务通知实现为 `useTaskNotificationStore.applySnapshot`（只取父任务摘要与独立任务，子任务不建通知）。
- **任务订阅批次**（默认推送，Wails 事件 `task-subscription-events`）→ 通知范围记录进入 `useTaskNotificationStore.applySubscriptionRecords`；活动摘要/终态留档由主程序按窗口恢复，详见「任务通知中心的应用级消费方」。

教训：终端提醒不能只挂在单一通道上；接入前先确认 `task.pushMode` 当前实际发射的通道形态（默认订阅，`snapshot` 为显式回退），并验证切页、关闭通知面板、页面重载后的恢复。

## 五、禁忌速查

| 禁忌 | 后果 | 正确做法 |
|---|---|---|
| 异步结局用 ElMessage | 用户在别的页面错过；无聚合 | `announce` |
| 终态后仍持 id 且清理时 remove | 回看条目被误删 | 终态脱离（置 undefined） |
| `announce` 每条不同 title | 聚合失效弹一堆 | 想合并用相同 title |
| `update` progress 只传 current | total 被丢、进度条错乱 | progress 传完整对象 |
| 把 `remove` 当终态用 | 无回看、无提醒 | `update(terminal)` + `announce` |
| level 当生命周期用 | 角标/终态语义混乱 | level 表严重度，terminal 表终态 |

## 六、已知边界与延后项

- 提醒卡片无点击跳转（详情走通知中心的 `route`）。
- 卡片无 hover 暂停自动关闭（增强项，可后补）。
- 桌面级系统通知（声音/托盘）未做：未来挂在 `announce` 内部实现，生产者 API 不变。
- 两系统均为纯前端 store，后端无法直接推送：须经前端 Events 监听转译。
- 预计接入方：合并（longops 阶段2/3 完成后经任务模块间接接入）、翻译/AI 自动加标签/查重（发布后）。
