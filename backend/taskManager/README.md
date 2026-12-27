# taskManager 模块说明

## 一句话职责

任务**运行时控制面**：在内存中管理任务树的生命周期（启动/暂停/恢复/停止/重试）、并发控制、状态机推进与进度推送。负责"任务怎么被调度控制"；"任务主体怎么执行"由按 task_type 注册的执行面策略承载（plugin-download 归 `backend/download`、share-receive 归 `backend/share`、export 归 `backend/export`）。

## 边界

- 与 **task**：`task` 负责任务**实体**的持久化 CRUD（创建、查询、删除、状态字段读写，属静态数据）；`taskManager` 负责任务**运行时**的调度控制（属动态）。task 写数据库，taskManager 跑内存状态机并把结果批量刷回数据库。
- 与 **download**：download 实现插件下载任务的执行面策略（板块组合/多轨下载/续传/替换链），taskManager 经策略表按 task_type 路由并经 `StrategyHandle` 与其交互（终态/进度/覆盖确认/跳过/恢复信号/软暂停广播）。

## 对外接口（Handler）

| 方法 | 作用 |
| --- | --- |
| `StartTaskTrees(taskIds)` | 批量启动任务（全量执行） |
| `PauseTaskTrees` / `ResumeTaskTrees` | 批量暂停 / 恢复任务 |
| `StopTaskTrees` | 批量停止任务 |
| `RetryTaskTrees` | 批量重试任务（保留各任务已记录的执行模式） |
| `Redownload(taskIds, storeRoles, includeWorkInfo)` | 板块重执行两步编排：先把板块选择（资源 store_type 集合 + 是否含作品元数据；空资源集=仅作品信息）经 `SectionRecorder` 写入各任务的作品任务领域行（父任务请求展开到全部子成员），再整树启动 |
| `GetTaskState(taskId)` | 查询单任务状态（综合内存 + 数据库） |
| `GetTaskControlConfig()` | 任务控制操作防重入配置（`config.yaml` `task.operationCooldownMs`，前端操作按钮冷却依据；0=不启用） |
| `GetTaskTreeState(taskId)` | 查询任务状态：父任务返回聚合状态、叶子/独立任务返回自身状态 |
| `GetTaskSnapshot()` | 获取所有活跃任务的完整状态快照（只读：含移除缓冲副本；不触发桌面推送，不消耗桌面订阅的移除缓冲与终态补取记录） |
| `IsIdle()` | 是否空闲（无运行中任务） |
| `GetActiveTaskCount(pluginPublicId)` | 统计插件名下运行中或排队中的任务数（运行中=进行中/暂停中/停止中/等待确认，排队中=等待中；返回两类合并数）——供插件停用/换版确认框代价明示；插件身份在作品任务领域行，经 `WorkTaskProjector` 窄投影批量读取后内存过滤，读库失败返回失败响应（拿不到如实数字不给数） |
| `ConfirmReplace` / `ConfirmReplaceBatch` | 用户确认重复作品的替换 / 跳过。replace 答复投递前同步预检等待时记录的冲突作品集合的分享拉取锁，命中返回 `shareLock.ErrWorkLocked` 且不投递（单条不摘条目；批量整体不投递），前端强制解锁后重发即放行；skip 答复不查锁 |
| `ListTaskConfirmRequests(pageNumber, pageSize)` | 分页读取当前等待确认的冲突作品项（子任务、确认请求标识、执行轮次与冲突明细）——待确认窗口在页面重载/订阅恢复后的数据来源 |
| `RegisterTaskSubscription` / `NarrowTaskSubscription` / `RenewTaskSubscriptions` / `AckTaskSubscriptionBatch` / `UnregisterTaskSubscriptions` | 任务订阅协议：按窗口身份+会话代次登记页面/通知范围，页成员确定后按任务 ID 收窄；续期与确认回收；通知范围（`notification`）以 `TrackAll` 跟踪全部活跃父任务摘要与独立任务 |
| `InvalidateTaskSubscriptions` / `BeginTaskSubscriptionResync` / `AbortTaskSubscriptionResync` | 页面成员变化声明（按查询范围/状态筛选范围失效）、同一范围至多一次恢复查询占位 |
| `GetTaskTerminalRecovery` / `GetTaskNotificationRecovery` | 按窗口读取终态留档；通知恢复返回活动摘要、终态留档与前端提醒确认标识（只读不消耗） |
| `AcknowledgeTaskReminder` / `RemoveTaskTerminalNotification` | 前端应用终态通知并完成提醒去重后的确认；终态通知删除同步到窗口恢复记录 |
| `GetTaskSubscriptionStats` | 读取指定窗口的发送观测值（事件数、序列化字节、待发高水位、重同步次数等） |

## 控制语义

- **操作范围按对象类型**：操作**父任务**→作用于整棵树（全部子任务）；操作**叶子/独立任务**→仅作用于自身，不扩散兄弟。前端单行操作传 `[id]`、批量操作传多 id，统一走批量接口。多行混合入选（父+部分子）时父任务的整树语义不被显式子集收窄——派发范围为各入选对象作用范围的并集。
- **派发范围与树查询形态**：`processParentUnit` 的 `leafSet` 参数控制派发面——请求内含父任务时 leafSet 恒为空（整树派发，全部子任务 dispatch）；请求内仅叶子时按叶子集合限定。仓储 `ListTaskTreeCore` 对仅叶子的请求只返回父+该叶（兄弟不加载、父单元随该叶收口即清）；含父请求返回全树（父+全部子，整树加载到 `ParentTask.children` 供聚合与完成判定）。
- **运行中父单元的补派与重纳**：父单元已加载（`claimParent` 输者）时按请求范围处置——整树 Start/Resume（`skipTerminal=true`）补派从未派发的滞留兄弟（Created 且 actor 未启动；不重跑终态子任务）；整树重试（`skipTerminal=false`，tree-mixed2 缺口修复）按重试语义整树重派：终态子任务重建重跑（旧对象 actor 已退出）、驻留 Paused/Pausing 成员纳入派发（`dispatch` 对暂停者投 cmdResume，与冷载 Paused 行经恢复信号的续传语义一致，不得静默零派发）；仅叶子请求把终态子任务重建重跑、从未派发的请求叶子补投 cmdStart、请求叶子驻留 Paused 同样恢复；已派发的运行中子任务（Processing/Waiting 等）跳过（对运行中任务重投开始会破坏其查重/板块组合执行）。
- **未启动兄弟守卫**：Pause/Stop/Resume 对 `!actorStarted && Created` 的兄弟（整树加载驻留但未 dispatch）跳过不投命令（避免误推 Paused/Failed）；`cleanupStoppedTree` 对这些兄弟 `cancel()` 退出 actor 防泄漏。
- **跳过收口（Skip）**：用户在覆盖确认选跳过、或仅作品信息板块完成时，执行面经 `StrategyHandle.Skip` 上报——控制面释放槽位、置 `skipped` 收口标志（内存态、不持久化，`AllChildrenTerminal` 据此视为终态）、状态回任务行加载时 DB 快照（执行前状态，不产生终态）并单次清理。崩溃重启当作未跳过重新执行。
- **静默跳过**：Pause/Stop/Resume 对不在内存的 taskId（`!ok`）静默跳过 return nil（控制操作幂等）。
- **暂停应答语义**：`PauseTaskTrees` 解析去重目标并收集摘队凭据（等待目标的排队标识、确认目标的登记身份）；**已取得执行资格的目标（处理中/暂停中/停止中）在分类循环内即时内联投递**——暂停命令微秒级到达、由 actor 正常中断在途执行；等待队列**整批一次稳定过滤**摘除（O(队列长度+目标数量)，保留未移除项先进先出相对顺序，唤醒竞态已自行出队的无登记目标单列优先补投）；确认条目在确认锁内核对登记身份后摘除；随后锁外对剩余目标批量投 cmdPause 并按任务并行有界等待应答。单任务先置 `Paused`（登记持久化确认证据），**接口收口再等待全部已接受目标的稳定态写入提交**（有界预算+响应调用取消，等待只 select 等待者通道、不持任何管理器/父/状态写入锁）——成功应答对应已提交数据库。命中的目标全部不可暂停（已终态或未派发）时返回 `ErrTaskNotProcessing`。部分失败聚合为 `PausePartialError`（已确认数+未确认目标及原因：拒投/应答超时/被后续命令取代/行已删缺行/等待超时），已确认提交的目标保留已成功结果，不再部分成功返回 nil；**完成竞态目标**（命令在途期间已终态收口）合法跳过，已完成兄弟单独对账（终态即时写落库为准）。投递拒投（命令通道满＝命令未被接受）时按摘队时记录的对象与凭据核对同一控制对象、同一排队/登记轮次（未被其他控制操作撤销、未被消费）后恢复等待资格（按原排队标识重新登记并触发调度）或原子恢复确认登记；应答超时属命令已接受，不盲目恢复资格；终态后迟到的带应答命令获确定性 `ErrTaskNotProcessing` 回执（不静默丢弃）。**冷加载判定**（`resolveColdPauseTargets`）：内存未命中目标锁外批查核心行+实际树关系（正常内存路径零附加查库），已持久化 Paused 幂等成功（禁止重建 actor）、未派发 Created 显式不可暂停、不存在显式错误、全部终态按既有不可处理错误、混合树终态兄弟合法跳过；锁内复核控制对象登记，批查期间对象发布（开始/恢复/重试装载）转活动对象路径——Waiting/Processing 实际瞬态不得凭 DB 最近稳定 Paused 判为已暂停。**父任务聚合确认**：整树暂停且父汇总达稳定态须确认父行提交版本（同一 refreshMu 下捕获子迁移后聚合），父瞬态不等待不存在的父写入。恢复命令接受即撤销在途暂停（通道行移除+等待者被取代）；停止/终态覆盖同样使旧暂停等待者失效。
- **中断通知跳过（执行经历三态）**：`ManagedTask` 内存维护执行经历三态（从未执行/已执行/未知，默认未知；不落库，冷加载 Paused 与异常退出遗留 Created 一律保守未知）。actor 在策略主体 Execute 前通过取消检查后置「已执行」；暂停/停止处理经 `shouldNotifyInterrupt` 共用判定——从未执行且插件契约允许才跳过 `InterruptNotifier`，已执行/未知走现行通知路径。契约依据清单 `extensions.workFetch[]` 条目可选布尔 `interruptOnlyAfterExecution`（默认 false=保守通知；未加载/条目缺失/停用/换版一律 false），能力按插件公开 ID+条目 ID 判定，身份经装载期一次分块窄投影（`ListPluginIdentities`）注入，暂停路径零逐任务查库；三个正式业务插件已声明 true，捆绑 test 插件保持未声明作兼容对照（照发通知）。
- **停止即收口**：停止命令处理（`handleStopCmd`）置 Failed 后在同一处完成内存清理（taskMap 摘除、父任务全部子任务终态时连带清 parentMap、前端移除推送），应答后于清理——叶子/独立任务停止后可立即重试（重试重建对象重新执行）；不清理则对象滞留 taskMap（IsIdle 恒假）且重试复用滞留对象后被 dispatch 幂等丢弃。**整树停止存在拒投目标时不收口**：命令未接受的目标仍存活（等待资格已恢复），此时清理会把在队目标变成登记之外的幽灵任务（不在内存注册表、仍在队列、唤醒后照常抢槽执行）——整树清理仅在全部停止命令被接受并应答时执行，拒投返回 `StopPartialError` 部分失败错误。
- **按插件任务口径与终止**：插件停用/换版观察插件名下任务的口径=运行中（Processing/Pausing/Stopping/WaitingForInput）加排队中（Waiting；已创建、已暂停与终态不计），单一判据 `pluginTaskScope` 供计数与终止共用。`CountByPlugin` 按口径返回运行中与排队中两数（插件身份经 `WorkTaskProjector` 窄投影读领域行内存过滤；读库失败返回 `ErrPluginTaskStateUnknown` 哨兵错误——停用前检查拿不到如实数字时按错误拒绝操作，不按零放行）；`StopTasksByPlugin(pluginPublicId, failReason)` 按同一口径圈定该插件任务并复用停止链路终止：等待队列整批一次摘除（之后并发名额释放不再唤醒它们）、等待确认的摘掉确认条目（登记身份核对+代次记录），再锁外投递带调用方给定失败原因且跳过插件停止通知的停止命令（插件即将停止，通知无意义且可能拖慢失败）；终止命令拒投即命令通道满时，按摘除时记录的对象与排队/登记凭据核对后恢复等待资格（并触发调度）或原子恢复确认登记，任务不被失败。不等应答——调用方可能持插件状态机锁，终止与内存收口由各任务 actor 的停止命令处理异步完成。

## 状态与生命周期不变量

- **手动触发，无自动执行/恢复**：任务创建后停留 Created，等用户手动"开始"才进 Processing；app 重启后 Paused 任务**不自动恢复**，需手动"恢复"。无启动钩子自动跑任务——跨重启续传仅在手动恢复触发时经执行面（download）按恢复信号执行。
- **未完成树不可执行**：流式创建的父任务持持久化创建状态（`task.creation_status`：可执行/创建中/待清理），开始/重试/恢复的树加载（`ensureTreesCreationFinished`）与开始/重下载入口的板块选择写行前均核对——任一请求任务所属树的父行非可执行即在派发前报错，直接请求子任务按所属父判定；手动删除链同守卫并在删除事务内复检。创建中/待清理的树由 task 模块的后台分批清理接管（接管时序见 `backend/task/README.md`「未完成树的后台分批清理与重启接管」）：桌面进程取得同库独占锁后才登记遗留未完成树，实际删除异步推进，清理完成前该树持续不可执行。
- **状态以资源实际状态为准**（续传/重下/完成判定归执行面）：执行面决策点以暂存文件 `os.Stat` 与已提交 store 行为准；控制面只承载状态机与调度。

## 核心概念

- **执行面策略（ExecutionStrategy）**：控制面（actor 循环/信号量/状态机/进度/持久化/恢复调度）留在 taskManager，「任务主体怎么执行」外提为可插拔接口——**全部任务类型经按 `task.task_type` 注册的策略表执行**（Manager 构造时注入，app.go 装配）：`'plugin-download'` → download 模块的插件下载策略（板块组合 + 多轨下载/续传 + 替换链）；`'share-receive'` → share 模块的收件拉取策略；`'export'` → export 模块的导出打包策略（领域行直查取选择参数 → Collect/Plan → 打包 zip，恰用 Task/RunCtx/Fail/Finish/ReportProgress 五方法）；空类型/未注册类型拒启。策略经 `StrategyHandle` 上报终态（Finish/Fail）、跳过收口（Skip）与进度；RunCtx 取消（暂停/停止）即中断信号、终态由控制面接管。`StrategyHandle` 另提供：执行内挂起等待覆盖确认（`WaitReplaceConfirm`——置 WaitingForInput、逐条推冲突事件、记录冲突作品集合供替换答复前置锁预检、等待期间释放信号量槽位，复用 `ConfirmReplace(taskId, action)` 整体答复）、确认决策记忆（`confirmMemo` 原子指针承载完整快照——答复到达即记〔含取消打断时非阻塞读残留答复补记〕，跨暂停/恢复保留、消费方冲突集合匹配时复用决策不重弹窗，Finish/setFailed 在发布成功/失败终态前清空〔重跑重新确认〕；读取经 `ConfirmMemo` 单次原子读后复制结构与冲突 ID 切片返回独立副本——可并发调用，修改返回值不影响内部记忆与后续读取）、终态回滚登记（`SetTerminalRollback`——受害者清单与替换期新建行清单两载荷合并累积；失败/停止时由 setFailed 单点触发：丢弃新建行、复活软删行）、可排空阶段上报（`MarkDrainPhase`——命令监听据此分流暂停处置：可排空阶段走软暂停排空在途再停，其余阶段立即取消）、软暂停广播（`SoftPauseSignal`——控制面进入软暂停时 close，执行面收尾在途读取落盘）、恢复信号（`ResumeRequested`——执行进入策略前实时内存状态==Paused（同会话直恢复/冷加载 Paused 行直启），或跨队列保留的明确恢复信号在位（显式恢复命令接受、冷加载 Paused 行构造时置位的 `resumeIntent`，经等待队列重新排队中转不丢失，执行入口消费即清除——恢复经队列中转的续传分叉不再误判全新执行），执行面据此分叉续传与全新执行）。暂停/停止的插件 RPC 转发经可选能力 `InterruptNotifier`（控制面按类型断言调用，download 实现）。
- **ManagedTask / ParentTask**：内存中的运行任务与父任务聚合。ManagedTask 持任务核心行（加载时 DB 快照——跳过收口回执行前状态的回退基准）；运行态经 atomic state 字段承载，冷加载构造时按 DB 行 status 初始化（进程重启后任务不在内存，DB 行是上一会话落定的执行前稳态、仅稳定态落库——Paused 行带该状态进入执行即命中恢复信号，跨重启续传分叉可达）。
- **信号量**：`maxParallel` 控制全局并发数，超出则进 FIFO 等待队列。
- **板块执行模式**：`{workInfo, storeScope}` 三态——持久化在作品任务领域行（`StoreRoles`/`IncludeWorkInfo`，板块模式唯一源），执行面（download）每次执行查行派生；重下载入口（Handler.Redownload）负责写行后启动；终态不清空（重试按原板块再来一次，后续重下/开始覆盖）。
- **事件推送器**（TaskEventPusher）：四种实现——旧增量直推（WailsTaskEventPusher，当前桌面配置不选用，保留实现与兜底/测试路径）、旧整份快照（SnapshotPusher）、有界订阅发送（BoundedTaskEventPusher，内部为 TaskSubscriptionHub，批次经 `task-subscription-events` 事件 topic 下发）、空实现（NoopEventPusher，emitter 未就绪/测试用）。桌面装配由 `config.yaml` 的 `task.pushMode` 选择：默认 `subscription` 使用有界订阅；显式 `snapshot` 回退旧整份快照，重启生效。旧配置的 `task.useSnapshotMode` 加载时迁移为新默认并记录，一次启动只应用一种桌面推送来源。订阅中心按窗口身份保留活跃父任务/独立任务通知摘要、最近 500 条/10 分钟终态留档与前端提醒确认标识；`AcknowledgeTaskReminder` 在提醒去重后标记确认，`RemoveTaskTerminalNotification` 同步终态通知删除。
- **执行编号与下载提交记录保护（阶段2 数据层）**：每个 `ManagedTask` 对象生成一个随机 UUID 执行编号（`executionID`；暂停恢复沿用同一编号，新对象/新执行轮换新编号），经 `StrategyHandle.ExecutionID()` 交给执行面。`TaskDeps.DownloadCommits`（`downloadCommit.Service` 实现，app.go 装配）提供两个消费面：① 派发前保护守卫 `checkDownloadCommitProtection`——装载的叶任务（非父任务）任一存在未收口的下载提交记录即整批拒绝（`ErrTaskProtected`/`ErrProtectionUncertain` 可经 `errors.Is` 判定），不创建对象、不消费槽位，无关任务各自请求照常；`Redownload` 等写执行设置前的 `guardTreesForDispatch` 同样检查。② 叶终态即时写携带执行编号走 `CommitTaskTerminal`：无记录时普通写库；有记录时须状态 committed 且编号一致，单事务内写叶终态并删除已提交记录（`ErrExecutionMismatch`→旧轮迟到写回被拒绝并回灌批量重试，`ErrCommitNotCommitted`→未确认提交不得写终态，`ErrTaskRowMissing`→回滚保记录）；父任务聚合写不经过该路径。未装配时退化为既有 `BatchSetStatus`。
- **旧轮迟到写阻断与复原结果（阶段3补全）**：`Manager.taskOwners` 记录 taskId→当前执行对象，`addToPendingOwned`（`onStateChange` 传 owner）与 `doFlush` 丢弃已被新一轮对象取代的旧轮批量/即时状态写回（持久化等待者以被取代收尾）。`ManagedTask.terminalRollbackErr` 记录失败收口同步替换复原的结果，经可选 `TerminalRollbackReporter.TerminalRollbackError()`（`strategyHandle` 实现）供下载执行面判断补偿是否完成、能否销记 pending 提交记录。
- **停止与提交权原子边界（阶段3）**：`ManagedTask.commitGate` 每轮执行复位；执行面取得作品锁/文件锁并重验通过后、首次正式变更前经可选句柄能力 `CommitGateHandle.TryAcquireCommitRight`（生产 `strategyHandle` 实现）与停止请求以同一原子 CAS 竞争。停止先取得执行权：cmdWatcher 取消 runCtx、执行面不得再提交；提交权先取得：cmdWatcher 不取消执行，经该停止命令既有应答通道原文回报 `ErrStopInCommitPhase`（“任务已进入提交阶段，停止未生效”），任务继续提交。整树停止逐叶判定：仍可停止的叶继续停止，存在提交权拒绝时不清理整树；仅当全部可执行叶（已终态叶幂等且不计分母）均被拒且无其他失败时 `StopTaskTrees` 原文返回该错误，部分停止返回成功不新增提示。终态即时写失败回灌批量通道的终态行仍携带执行编号经 `CommitTaskTerminal` 核对（`pendingStatusEntry.executionID`），不因批量重试绕过提交记录。
- **状态落盘**：终态（Finished/Failed/PartlyFinished）即时同步写库，进程崩溃也不丢失；非终态（Paused）状态与进度攒在内存，由 `flushLoop` 每 200ms 批量刷库，避免高频写放大。终态即时写与 `doFlush` 的批量 status 写都在 `pendingMu` 临界区内，互斥执行，杜绝批量通道的过时快照回写覆盖终态；终态写失败释放锁、终态行携带新版本回灌批量通道由后续 flush 重试直至落库（不静默丢行、不滞留状态写入锁）。批量 status 写按 SQLite 绑定变量预算切块（`task.BatchSetStatusChunkRows` 推导），每块为单条 UPDATE 携带 `RETURNING id`——**块成功须同时证明每个目标 ID 的行确实受影响并提交**（逐 id 核对受影响集合，不用语句级总数推定成功明细），写失败行回灌重试、语句已提交但行不存在（已删除）标记不可确认且不回灌（`PartialStatusWriteError.Failed/Missing`）。每次状态写入分配独立于前端订阅进度版本的单调持久化写入版本，登记与提交用同一版本证明；暂停接口收口经持久化等待确认实际提交版本后才报成功（见暂停应答语义）。
- **提交窗互斥协调（阶段4 决策6/计划 §3.3）**：下载/恢复下载的提交窗等待复用确认等待的「释放槽位→答复后重取槽」语义——实际互斥等待是不占执行槽位的等待阶段，`maxParallel` 全局并发含义不变。`TaskDeps.CommitLocks`（`CommitLockManager`，装配层经 `NewCommitLockCoordinator` 适配共享资源互斥单例 `resourceMutation.Mutex`，互斥释放观察者回流协调器作锁可用事件源）承载三能力：非阻塞尝试（FIFO 先到先得——同键存在更早等待登记时快路径拒绝，锁可用也不被后来同身份任务旁路超越）、等待登记（有效等待轮身份=任务+执行轮；同轮幂等保持原位与唤醒通道，换轮替换旧登记；唤醒通道容量 1 合并通知，事件驱动禁忙循环）、撤销登记（成功获锁/取消时撤销，撤销后把可授予机会传递给同键下一位等待者——闭合「释放先于登记」「撤销吞掉唤醒」两类丢失唤醒）。句柄侧 `WaitCommitWindow`（可选能力 `CommitWindowWaiter`）：登记先行于释放槽位（登记起同键释放即可达）、释放槽位转既有「等待中」、仅在锁可用事件或 RunCtx 取消时尝试、唤醒后重取槽再次非阻塞尝试；取消返回 `ErrCommitWaitCanceled` 交控制面（槽位保持释放，等待资格已撤销）。确认决策记忆扩板块维度（`Conflicts` 明细：作品身份+冲突板块集合；每轮答复并集只增不减，CoversConflicts/UnauthorizedConflicts 承载覆盖判定与新增冲突提取；跳过收口/终态清空）。

## 依赖关系

- 依赖：`Repository`（任务树核心行查询 `ListTaskTreeCore`/批量状态设置/按站点作品反查）、`task` 包（TaskStatusEnum 状态枚举）、`WorkTaskProjector`（活跃插件计数与按插件终止圈定的作品任务领域行窄投影，download 仓储实现）、`StagingCleaner`（work 删除链清下载暂存，task 模块暂存基建适配实现）、`SectionRecorder`（重下载板块选择写行，download 实现）、`TaskEventPusher`、任务类型执行面策略表（task_type → ExecutionStrategy，构造注入；plugin-download/share-receive 均经此）、 **shareLock**（WorkLockChecker——替换确认投递前置作品锁守卫）、resource 替换链复活能力（终态回滚单点）
- 被依赖：前端任务执行面板（操作栏）、task（运行态任务删除编排的 `RunningStopper` 窄接口实现——`StopAndWaitTerminal(taskIds, timeout)` 停止任务树并按内存目标集轮询等待全部目标离开运行态〔目标解析复用 `resolveTargets`，运行集=可停集：非终态且非未派发的 Created；运行态瞬态不落库，DB 行判定恒漏识别〕，超时返回错误令调用方拒绝删除（删行但执行继续属不可预期态）；不在内存的行（未启动、已终态清理或崩溃残留）无 actor 可停可等，视为非运行直通）、download（实现 plugin-download 执行面策略）、share（实现 share-receive 执行面策略）、export（实现 export 执行面策略）

## 关键设计

- **内存 + 数据库双轨状态**：运行态以内存为准（`GetTaskSnapshot` / `IsIdle`），查询态综合两者（`GetTaskState`）。
- **程序关闭阻断点（`ShutdownGate`）**：程序退出的「等待全部任务真正暂停完成+落库后再继续退出」阻断封装——`Manager` 构造时创建 gate 并自注册优雅关闭（`GracefulShutdown`：拒绝新启动/恢复→清空排队与确认等待→暂停全部瞬态任务→等稳态（驻留态任务以执行轮在途标志等待真实退出，不用固定 sleep 代替完成证明）→最终批写预算内重试）为阻断项，app 在窗口销毁后（`Run()` 返回后）、关闭插件/数据库前调用 `WaitAll` 有界等待（程序关闭总上界 60s=任务优雅关闭+插件生命周期操作 20s——app.go 经 `RegisterWithBudget` 把 `plugin.Service.WaitOperationsIdle` 登记为 `plugin.lifecycleOps` 阻断项，排在任务优雅关闭之后；超时记录后继续退出兜底）。最终批写失败回灌行按调用方预算循环重试，超时或永久失败返回可诊断错误与未提交集合，经 gate `WaitAll` 聚合上报（main.go 记录后继续退出）。**按项预算**：登记阻断项可带上限——`Register` 不带预算（等待沿用调用方的原始上下文，整体时限由调用方控制，原行为、向后兼容），`RegisterWithBudget` 带预算（`WaitAll` 为该项单独派生带该上限的上下文，先到期者生效——前一项耗尽自己的预算后，后一项仍按自己的预算起算、不被挤占）；调用方总预算应取各项之和（带预算项之和加无预算项的等待需要）。单项错误记录后继续其余项、聚合上报。不挂在窗口关闭事件上：wails v3 窗口事件监听器并发 fire-and-forget 分发、内建监听无条件销毁窗口，事件处理器内的等待拦不住 `Run()` 返回与进程退出。其他模块需要阻断程序关闭时经同一 gate 注册，不各自另写等待。
- **per-task actor 模型**：每个 `ManagedTask` 持一条常驻 goroutine(`actorLoop`) + 命令通道(`cmdCh`),任务级可变状态只在 actor goroutine 内修改。外部操作(`Pause`/`Resume`/`Stop`/`ConfirmReplace`/`dispatch`)退化为向 `cmdCh` 非阻塞投递命令(`postCmd`,投递路径不持 `m.mu` 防死锁),actor 串行处理(`handleRunCmd`/`handlePauseCmd`/`handleStopCmd`)。带应答命令(`Pause`/`Stop`)的等待有界：队列满丢弃即回写错误、actor 已退出立返错误、应答超时(默认 35s,覆盖中断通知 30s 上界,即 SDK liveness.BusinessWaitTimeout)返回错误——控制操作不无限阻塞。actor 退出时取消任务 ctx 并以善后消费接管 `cmdCh`(消费残留命令后随 ctx 取消退出,不随任务对象常驻)。命令队列天然记忆(无丢失唤醒)且保证时序——pause 排在 resume 之后最终生效,从结构上消除滞后 goroutine 按陈旧标志重派发。创建层 `claimTask`/`claimParent`(`m.mu` 下 insert-or-get)保证同一 taskId 只有一个对象;`actorStarted` CAS 保证一任务一 actor。策略主体执行期间 `cmdWatcher` 并发监听 `cmdCh`,收到 pause/stop 按阶段分流（可排空阶段〔`drainPhase`，执行面经 MarkDrainPhase 上报〕走软暂停广播 + 2 秒排空超时兜底强制取消 vs 其余阶段立即 `runCancel` 中断在途）；`runCtx.Done` 统一中断执行面。每轮执行以监听退出交接收束：执行主体返回后 actor 先关本轮停止通知、等监听退出完成，才接手监听暂存的待处理命令并停用排空定时器、清理本轮取消函数——暂停/停止命令的应答与状态更新均发生在交接完成之后（监听已取走的命令按序交 actor 处理，未取走的留在 `cmdCh` 由 actor 按既有命令生命周期接管）；排空超时回调按值捕获本轮取消函数与任务 ID，挂起的旧轮回调晚触发时至多重复取消旧轮上下文，不触及恢复后新轮的执行。
- **执行入口与信号量**:`startTaskTrees`(开始/重试)与`resumeTaskTrees`(恢复)从 DB 加载任务树（只查核心行）后调 `dispatch`;`ResumeTaskTrees`(批量恢复:内存命中直接 postCmd,未命中收集走 `resumeTaskTrees` 从 DB 加载)与`ConfirmReplace`(向执行内挂起等待的确认通道投递答复)。`dispatch` 是首启入口(`actorStarted` CAS + 投 `cmdStart`/`cmdResume`)。信号量槽位获取移入 actor 内部(`handleRunCmd` 中 `select semaphore`,取不到则 `enqueueSelf` 入 `waitingQueue`——分配本次排队标识、完整发布队列登记与 Waiting 状态后触发一次调度,覆盖槽位释放落在抢槽失败与入队完成之间的窗口;已在队列时经成员登记 O(1) 判定保留原排队标识)。**等待队列同步成员登记**（`queuedSet`,taskId→排队对象）:与 `waitingQueue` 在同一管理器锁内维护,入队/出队/批量摘队/拒投恢复/孤立唤醒清理/关闭清空共用登记规则——成员资格直接核对 O(1),无登记的出队/摘队走快速路径不再全队列扫描。槽位释放后 `dispatchFromQueue` 在管理器锁内按队列顺序选择「本次排队尚无在途唤醒」的等待者,按可用空槽数（扣除在途唤醒登记）登记在途后投递内部唤醒命令 `cmdWake`（携带排队标识,区别于用户显式恢复的 `cmdResume`）——同一次排队至多一个在途唤醒,连续释放的空槽可依次选中不同等待者;在途扣减只约束发送量,实际槽位仍由信号量决定。唤醒命令通道忙时后台有界重试,耗尽撤销在途登记留待下次槽位释放;子任务消费唤醒前核对等待状态、排队标识与成员登记（对象身份一致,失效唤醒直接忽略）,抢到槽位出队并核销在途登记,抢槽失败保留资格、核销本次唤醒登记并触发一次调度尝试（有自由槽立即重投,无槽留待下次释放）。任务离开等待状态（进入处理/暂停/停止/终态）即出队并核销登记（无登记快速路径）。**批量摘队**（`removeFromQueueBatch`）:`PauseTaskTrees`/`StopTaskTrees`/`StopTasksByPlugin` 收集目标凭据（排队标识/确认登记代次）后管理器锁内一次稳定过滤整批移除（O(队列长度+目标数量),保留未移除项先进先出相对顺序）,按对象及排队标识撤销在途唤醒;锁内核对登记对象与排队标识与本轮凭据一致才移除——已重新排队换轮的目标登记与在途唤醒均保留,迟到摘队不触及新轮;无登记目标（唤醒竞态已自行出队、此刻已在执行）单列返回由调用方优先补投,不等待其余目标批量投递。批量摘队的逐目标测点载荷锁内测得、由调用方在紧急补投之后发射（事件发射成本不参与中断竞态）。拒投恢复（`restoreQueueEligibility`/`restoreWaitingForInput`）凭摘队时记录的对象、排队标识与确认登记代次,在锁内核对同一状态、同一对象与同一排队/登记轮次、未被其他控制操作撤销后恢复登记并触发调度。确认登记与命令接受协调:批量控制路径在确认锁内核对登记身份后摘除条目（记录请求标识与代次）,actor 接受 pause/stop 命令时兜底撤销登记——控制先接受则迟到答复不得触发替换,答复先取得资格则正常提交一次;命令已接受但应答超时不盲目恢复等待资格。策略任务确认挂起期间 `WaitReplaceConfirm` 自行释放槽位、答复后重新取槽(`releaseSlot` 按 slotHeld 守卫防重复释放)。`PauseTaskTrees`/`StopTaskTrees` 批量解析去重并整批摘队后锁外对目标并行投命令(各 actor 独立处理,Stop 带 ack 有界等待收口后对去重 parent `cleanupStoppedTree`——子任务经停止命令自清理可能已连带清树,该清理幂等跳过已清树防重复推送)。优雅关闭(`GracefulShutdown`)的暂停阶段同样按任务并行发起——单任务的中断通知等待时长不叠加进整体关闭耗时(经 `ShutdownGate` 作程序退出阻断项,见关键设计)。
- **依赖全部接口注入**：策略表、仓储、窄投影、事件推送器均通过构造函数注入，`Manager` 不直接持有具体 Service。
- **通知中心任务来源**：`notification` 范围订阅只接收活跃父任务摘要与独立任务（子任务由任务页按页订阅更新）；父任务聚合一条通知，独立任务按自身状态更新。执行轮次（`round`）与版本（`version`）随记录下发用于重新执行区分和终态保护；同轮次重复/迟到进度不改变已留档终态，终态与移除按同一轮次关联。待确认事项走独立事件 `taskStatus-duplicateDetected`（`confirmRequestId` + `round`），不进入父任务聚合通知；当前待确认列表可从 `ListTaskConfirmRequests` 分页重新取得。
- **替换链终态回滚单点**：执行面替换软删成功后经 `SetTerminalRollback` 登记受害者清单（多次软删合并去重）；执行面在 store 行创建事务提交后登记新建行清单（跨执行轮次并集——停止/暂停恢复后失败等中断路径不经会话收口，台账须在控制面存活；当前两载荷登记方为 share-receive——plugin-download 替换链坍缩到提交窗口，只登记受害者、提交事务原子性兜底建行段）。任务失败/停止（含暂停态直接 Stop）统一经 `setFailed` 单点触发 `triggerTerminalRollback`：先按登记丢弃新建行（行+文件+关联，释放旧代 file_path）、再按受害者清单复活；受害者为空即未发生替换，新建行清单随登记作废（非替换失败保留已下载成果）。Finish 清空登记——重试从空态重新登记，不复活历史软删行。软删/复活/丢弃的能力实现见 resource 模块 README 替换链能力节。

### 等锁测试观测

隔离测试设置 `LIBSQ_TEST_WAIT_OBSERVE=1` 时，提交等待登记并释放槽位后记录任务 ID、执行轮次及槽位持有状态。该开关仅用于实机取证，生产运行保持未设置。
### 确认答复观测

`LIBSQ_TEST_CONFIRM_OBSERVE=1` 时，确认通道消费答复后记录任务 ID、执行轮次、确认请求 ID 和决策。该门控仅供隔离实机验收使用。
