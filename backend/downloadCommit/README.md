# downloadCommit 模块说明

## 一句话职责

下载提交记录的数据层：以叶任务为单位，为每轮正式执行登记一个全局唯一的执行编号，持久记录
待提交/已提交/恢复状态、实际作品与资源、目标叶终态，以及关联的替换备份操作、入库登记行与
文件保护范围；提供启动保护快照、启动恢复与恢复/执行共用的互斥保护判定。**记录存在即保护**：
未收口记录关联的叶任务不得重写或删除，关联文件不得被清扫或覆盖。

## 边界

- 与 **taskManager**：任务控制面每个任务对象生成一个执行编号（`StrategyHandle.ExecutionID()`，
  暂停恢复沿用同一对象同一编号，新对象/新执行轮为新编号）。叶终态落库经本模块
  `CommitTaskTerminal` 在单事务内核对执行编号、写叶终态并删除已提交记录；任务派发前经
  `CheckExecutionAllowed` 拒绝有关联未收口记录的叶任务。
- 与 **resourceMutation**：替换备份操作以 `resource_mutation_journal.op_id` 关联。待提交轮次在
  通用操作记录收口之前经 `PrepareCommitCompensation` 把关联操作转入 `compensating`（由既有
  「目标位空闲才复原」协议恢复旧文件）；恢复核验关联操作是否已达 `done`。备份引用保护沿用
  操作记录确认集（backupGovernance 已登记该引用方），本模块不新增备份引用方。
- 与 **persistentStore**：入库登记行 ID 关联入库意图；`RecoverIngest` 经 `CommitIngestProtection`
  投影跳过被未收口提交记录关联的登记行（待提交由本模块在补偿顺序下撤回；已提交只保护文件、
  永不撤回）。保护范围无法确定（快照 Global）时整轮入库恢复跳过。
- 与 **backup**：不直接调用备份原语；复原、认领、消费全部沿用 `resourceMutation` 的既有恢复
  协议与顺序（认领 → 入库登记 → 备份账本收敛 → 转入补偿 → 操作记录收口 → 提交记录收口）。
- 与 **staging**：`app.go` 暂存启动清扫的归属判活谓词先查保护快照——被保护任务（含任务行已
  删除）的作用域强制保留，快照全局保护时全部保留。
- 与 **migration**：新增 `download_commit_journal` 表（无外键、无软删列），随启动
  `AutoMigrate` 建表；升级时表为空。无外键使任务行删除后记录仍能识别保护范围。

## 表与状态机（`download_commit_journal`）

关键列：`execution_id`（全局唯一）、`task_id`（叶任务唯一：至多一条未处理记录，禁止覆盖）、
`workdir`、`site_key`/`site_work_id`、`mode`（`work_info_only`/`resource_only`/`mixed`）、
`phase`、`state`、`target_work_id`、`backup_operation_ids`（JSON）、`ingest_intent_ids`（JSON）、
`protect_paths`（JSON，相对库根正斜杠）、`actual_work_id`、`resource_id`（可空）、
`target_status`/`target_error`（`0`=沿用原有跳过收口不写任务行；`6`/`7`/`8`=叶终态数值）、
`fail_reason`、`recovery_attempts`、`committed_at`。

| 状态 | 含义 | 恢复处置 |
| --- | --- | --- |
| `pending` | 已登记，业务事务未提交（`committed_at=0`） | 确认关联替换操作 `done`、撤回全部入库意图后，写本轮中断失败终态并同事务销记；登记后尚无正式改动直接走同路径销记 |
| `committed` | 业务事务已提交（`committed_at>0`，条件更新命中一行才可提交业务事务） | 保护新文件，按 `target_status` 补写叶终态并同事务销记；有资源 ID 时再补做资源完整度重算（提交后、终态前崩溃会跳过执行面的重算）；`target_status=0` 只销记不改任务行；不得回滚、不得撤回、不得重新下载 |
| `recovering` | 启动恢复正在处置（尝试次数已递增） | 重复启动按 `committed_at` 分流重试 |
| `failed` | 最近一次恢复失败（`fail_reason` 留痕） | 记录、备份与文件继续受保护，阻止关联任务重写/删除，下次启动重试 |

状态写全部以 `task_id + execution_id + 状态集` 条件更新并核对命中行数；旧执行编号的关联写、
提交标记、叶终态写一律零行拒绝。唯一索引另保证执行编号全局唯一、叶任务唯一。

## 对外能力（Service）

| 方法 | 作用 |
| --- | --- |
| `NewExecutionID` / `ValidateExecutionID` | 生成/校验执行编号（随机 UUID v4） |
| `Register(RegisterParams)` | 登记 pending（执行编号、叶任务、站点作品复合键、模式、原目标作品 ID、初始保护路径）；同任务已有记录返回 `ErrRecordExists` |
| `AttachBackupOperations(taskID, executionID, opIDs, paths)` | 旧文件移动前关联替换备份操作与路径（仅 pending，并集幂等） |
| `AttachIngestIntents(taskID, executionID, intentIDs, paths)` | 新文件落位前关联全部入库登记行与路径（仅 pending，并集幂等） |
| `AddProtectPaths(taskID, executionID, paths)` | 追加文件保护范围 |
| `MarkCommitted(CommitParams)` | **须在调用方业务事务内**：条件更新为 committed 并写实际作品/资源与目标终态；未命中返回错误令调用方整体回滚 |
| `CommitTaskTerminal(TerminalParams)` | 单事务：核对执行编号与 committed 状态 → 写叶终态 → 删除记录（任务行缺失回滚，返回 `ErrTaskRowMissing`）；无记录时仅做普通终态写库 |
| `LoadProtection(ctx)` / `Protection()` | 启动加载/读取保护快照（任务、路径、操作标识、入库登记行）+ Global 标志 |
| `CheckExecutionAllowed` / `CheckPathsAllowed` | 同一套保护判定（`ErrTaskProtected` / `ErrPathProtected` / `ErrProtectionUncertain`） |
| `ProtectedIngestIntentIDs()` | 入库恢复保护投影（ids + complete；Global 时 complete=false） |
| `AcquireExecutionScope` / `AcquireRecoveryScope` | 恢复与执行共用：按共享互斥顺序一次取得「作品复合键 + 全部文件键」，持锁后刷新快照并复查（恢复入口不把自身记录当阻断） |
| `PreparePendingCompensation(ctx)` | 待提交轮次：备份账本收敛之后、`ResolvePendingOperations` 之前，把关联替换操作转 `compensating`，并按登记声明撤回关联入库意图（新落位文件退回暂存/丢弃——placed 点强杀后新文件占用受害者目标路径，不先撤回则复原协议转 verify_pending 跨重启不收敛；计划 §5「待提交：按原登记撤回新文件、恢复旧文件及挂载」） |
| `RecoverStartup(ctx)` | 启动恢复入口（既有操作记录收口之后）：逐记录独立收口，失败保留记录并继续保护；重复调用幂等。已提交记录补写终态后经注入的 `ResourceCompleter`（`resource.Service`）补做 `RecomputeResourceComplete` |
| `Inspect(taskID, executionID)` | 事务结果未知时按编号复核持久状态（已 committed 则按实际 ID 继续成功收尾，不撤回文件） |
| `DiscardPendingAfterCompensation(taskID, executionID)` | 本轮确认未提交且补偿完成后删除 pending 记录（不写任务终态；终态由控制面按实际错误写入） |
| `CloseCommittedWithoutTerminal(taskID, executionID)` | 纯信息提交成功沿用跳过收口（目标终态 0、不写任务行）时按条件销记已 committed 记录 |

`Protection` 快照在启动时、以及每次登记/关联/销记后刷新。读取失败、记录缺身份/状态非法/JSON
损坏时 `Global=true`：任意任务执行与路径保护均拒绝、入库恢复整轮跳过、暂存清扫全部保留，
直到记录被修复；逐记录恢复仍会处置范围明确的其他记录。

## 装配与启动顺序（app.go）

`DownloadCommitService` 在 `initBaseServices` 创建并注入共享互斥 `MutationLocks`、入库撤回
（persistentStore）、替换补偿（resourceMutation）；`PersistentStoreService.SetCommitProtection`
得到保护投影；`TaskDeps.DownloadCommits` 得到保护判定与终态写入。`initAdvancedServices`
启动序列（fsmonitor 与暂存清扫/任务派发之前）：

1. `DownloadCommitService.LoadProtection`（保护范围先装载）
2. `MutationJournal.ClaimPendingOperationBackups`（既有：先认领在途备份引用）
3. `PersistentStoreService.RecoverIngest`（既有；跳过提交记录关联的登记行）
4. `BackupService.NormalizeFilePaths` + `RecoverPendingOperations`（既有备份账本收敛）
5. `DownloadCommitService.PreparePendingCompensation`（关联替换操作转补偿 + 撤回关联入库意图）
6. `MutationJournal.ResolvePendingOperations`（既有：复原旧文件等）
7. `DownloadCommitService.RecoverStartup`（提交记录收口）
8. `app.taskRepo.RecomputeParentStatusesFromLeaves`（从叶状态全量重算父任务状态，恢复链写完叶终态后的重聚合；TaskService 在后续装配阶段才构造，启动早期直接经先行构造的 task 仓储执行）
9. `DownloadCommitService.PublishOutbox`（待发事件重放：接收端 `journal.AppendOnce` 同事务唯一键去重）
10. `DownloadCommitService.RetryStagingCleanups`（暂存清理凭据幂等重试；受保护路径暂缓）
11. 既有 fsmonitor 启动 … 暂存清扫（归属判活谓词叠加保护快照）… 任务派发（入口保护守卫）

## 阶段 3 接线

- 下载执行面（`backend/download`）提交期在取得提交权后、首次正式变更前 `Register`；替换软删经
  `resource.ReplacementService.SoftDeleteWorkStoreRolesLockedWithOps` 在旧文件移动前回调
  `AttachBackupOperations`（`persistentStore.Service.DeleteWithBackupSourceLockedPreallocated`
  复用预分配操作标识）；`PrepareIngest` 后、`PlaceIngest` 前 `AttachIngestIntents`；业务事务内
  `MarkCommitted`；事务返回错误时先 `Inspect` 复核，确认 committed 则按记录实际 ID 继续成功
  收口（不撤回文件），仍 pending 才按声明撤回并补偿；控制面按实际错误写终态后
  `DiscardPendingAfterCompensation` 销记。纯信息成功后 `CloseCommittedWithoutTerminal`。
- 在线保护：`download.prepareFreshExecution`（全新执行/重试清暂存前后）、`openStagingTracks`
  （打开暂存写入器前）、`task.Service.DeleteTask`（待删任务及直接子任务经
  `SetCommitDeleteProtection` 核对）与暂存清理适配（`taskStagingCleaner` 跳过受保护任务、
  全局保护时暂缓）均先核保护。任务派发前守卫与终态写核对沿用阶段 2 接入（含终态写失败回灌
  重试仍携带执行编号）。
- **可靠事件 outbox**（`download_commit_outbox`）：`download` 的 `commitStaged`/`commitWorkInfoTxOnly` 在
  业务事务内 `EnqueueOutbox`（稳定事件键 = `executionID:work_ingested:workID`；唯一索引，重复
  登记幂等）；事务提交后 `PublishOutbox` 投递，失败保留待发行（attempts/last_error）；启动重放。
  接收端 `journal.Service.AppendOnce` 以 `journal_event_dedupe(event_key 唯一)` 与账行同事务
  去重——投递成功后删除待发行前崩溃导致重复投递只产生一条账行（一次业务效果）。outbox 行独立
  于提交记录与叶终态销记保留。下载提交的 `work_ingested` 只经此 outbox 落账；提交后的
  `AfterWorkInfoCommit` 只触发异步同步（作品集序等），不再自行写入库事件，否则一次提交会留下
  两条账行（实机 smoke2 复现，smoke3 复核为一条）。
- **已提交记录恢复的完整度补做**：`finalizeCommitted` 在终态与销记事务成功后，若记录带资源 ID，
  经 `SetResourceCompleter` 注入的 `resource.Service.RecomputeResourceComplete` 幂等重算资源
  完整度——业务事务成功到终态发布之间崩溃会跳过执行面的 `markResourceComplete`（实机
  crash_after_commit：修复前 `resource_complete=0`，修复后为按本资源实际缺角色算出的 2）。
- **暂存清理凭据**（`download_commit_cleanup`，任务唯一）：提交/停止等待/跳过路径的暂存清理
  失败经 `cleanupStagingDir` → `EnqueueStagingCleanup(taskID, stagingRel, cause)` 持久留据；
  启动 `RetryStagingCleanups` 幂等重试（成功后删除凭据，失败累计 attempts/last_error；任务或
  路径仍受保护时暂缓），只清理本任务下载暂存根下的路径。
- **补偿结果与销记**：`failCommitAndDiscard` 先 `closeStreamWriters` + 控制面 `setFailed`
  （同步替换复原），再读 `TerminalRollbackReporter.TerminalRollbackError` 与会话
  `ingestAbortErr`；任一失败（撤回入库失败/替换复原失败）即**保留 pending 记录**与保护范围，
  下次启动 `PreparePendingCompensation` 用 `PrepareCommitCompensationForPendingRecord` 把
  committed 的替换操作也转为补偿、并先按登记声明撤回关联入库意图（新落位文件退回暂存，
  腾出受害者目标位），由既有复原协议重试复原旧文件并复活受害行，`RecoverStartup` 再次
  撤回意图（幂等）并写终态。
  操作记录尚不存在（Attach 之后、persistentStore 建账之前崩溃）视为旧文件移动未开始，自动
  恢复收口（不因缺失操作永久滞留）。
- **事务结果未知**：事务报错后 `recheckCommittedAfterTxError` 用不带事务的默认连接池上下文
  重试 `Inspect`（新查询，不复用失败事务）；已 committed 按记录实际 ID 继续成功；复核错误则
  `commitOutcomeUnknownError` → 执行面 `Skip` 交回、不撤回文件、不销记记录（保留保护待启动
  恢复核实）。
- **旧轮迟到写阻断**：`taskManager` 的批量/即时状态写携带执行对象 `owner`（`taskOwners`
  身份表）；对象已被同 taskId 的新执行轮取代时丢弃旧轮写回。叶终态同事务在
  `downloadCommit.CommitTaskTerminal` 内按可见兄弟叶重算父状态；重启 `RecomputeParentStatusesFromLeaves`
  补齐中断。
