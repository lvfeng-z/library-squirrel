# resourceMutation 模块说明

## 一句话职责

资源变更的两个共享基础件：**进程内键互斥**（阶段2）与**业务操作恢复记录**（阶段3）——同进程业务变更入口共用同一实例，跨模块协调操作归属、并发串行与崩溃恢复。

## 边界

- 纯基础能力：不感知 work/resource 等业务实体语义；锁键的语义折叠复用 backup 规范化口径（`entity.NormalizeBackupWorkdirKey`/`NormalizeBackupRelPathKey`）。
- 与 **backup**：backup 经 `MutationLocker` 窄接口消费互斥（同源落位串行）；本模块启动恢复经 backup 的认领/守卫复原/消费能力收口（`BackupRecoveryClaims` 窄接口，app.go 注入）。认领失败的可判定错误（`ErrClaimOperationUnknown`/`ErrClaimOperationNotCommitted`）定义在本包、backup 引用（消费方是操作记录收口方，依赖方向不可反转）。
- 与 **persistentStore**：软删链经窄接口消费本模块的操作记录登记/推进（`BeginStoreSoftDelete`/`AdvanceStoreSoftDelete`/`ListPendingIngestIntentIds`），互斥键取 `FileLockKey`；启动恢复反向经 persistentStore 的行实况核验、已删行引用补写与未竟软删收口能力收口（`MutationStoreRows` 窄接口）。

## 键互斥（Mutex，阶段2）

`NewMutex` 构造进程内单例（app.go 装配为 `MutationLocks`）。同键串行、异键并行；多键申请全或无、键集去重排序防死锁；等待可经 ctx 取消（立即移除等待者）；锁不可重入——上层已持锁范围经显式传递复用（先例：`backup.MoveToBackupSourceLocked`）。锁等待期间绝不持有 SQLite 写连接。键助手：`FileLockKey(workDir, relPath)`（库根+relPath 复合，Windows 大小写折叠对齐）、`WorkLockKey(siteKey, siteWorkID)`（作品复合键）。

**释放观察者（2026-12-23 阶段4 K）**：`SetReleaseObserver` 注入释放回调（app.go 装配接到 taskManager 提交窗协调器 `OnKeysReleased`）——全部凭据释放（含取消收口释放）都在互斥临界区内以规范化键集回调一次，使提交窗等待者能感知任意持有方（含不经协调器的软删链/手工入口）的锁释放。回调契约：不得调用本互斥的任何方法（同锁重入死锁），只允许读自身登记表并做非阻塞唤醒投递。

## 业务操作恢复记录（resource_mutation_journal，2026-12-23 阶段3）

- **表**：`resource_mutation_journal`——业务侧最小所有权账本，承接 backup 恢复账本（文件侧）与 store_ingest_journal（入库侧）的跨账本操作归属。无外键、无软删列；`op_id` 唯一索引；关键字段：`kind`（业务类型，本阶段 `store_soft_delete`）、`workdir`（登记时库根，恢复只处理匹配行）、`victim_store_ids`/`victim_file_paths`（JSON 数组）、`confirmed_backup_ids`（已确认备份集）、`intent_ids`（关联入库登记行）、`stage`（intent/placing/placed/committed/compensating/done/verify_pending）、`fail_reason`（收口后保留留痕）、`committed_at`（业务提交标记，与最终业务更新同事务写入）。身份三列（`site_key`/`site_work_id`/`work_id`）由持有作品身份的调用方填写，store 级操作留空。
- **登记纪律**：任何旧资源移走或新文件落位之前持久化（先账本后动作）；每次阶段推进单独 UPDATE 落盘；重试沿用原操作标识。
- **引用保护投影**（实现 backupGovernance.BackupReferencer，登记于 app.go）：非终态记录的 `confirmed_backup_ids` 即治理保护面；终态 committed 的引用由业务行 `backup_id` 承接、done 无在途引用，均不投影。悬空清列按集移除确认集元素（dbFromCtx 形态可入治理确认事务）。
- **启动恢复两步**（app.go 装配调用，先于 fsmonitor 与治理巡检；计划 §6.3 顺序）：
  1. `ClaimPendingOperationBackups`——持久化规范化之后、`RecoverIngest` 之前执行：凡备份账本已提交清单行的未收口记录先认领并把清单行 ID 落入确认集（引用保护随记录持久化先生效）；placing/intent 认领成功即证明文件已移动，推进 placed。已钉住的记录重复认领为无操作。
  2. `ResolvePendingOperations`——backup `RecoverPendingOperations` 之后执行（先认领备份再依业务标记收口；修订 R1 落实用户裁决「能确定归属的完成自动恢复」）：先做操作所有权核验——已持久化的操作身份（本操作标识认领的备份清单行）+ victim 身份（受害行实况）+ 实际文件状态（备份文件在位）共同判定（数据库唯一索引和文件存在检查均不能独立证明归属），归属可确定即确定性自动收口：行已删、行内引用为空、路径一致且备份在位 → 补写引用完成已能确认的软删；行仍活且身份未被换代替换 → 完成本操作软删（CAS 行活+路径守卫更新与操作记录 committed 标记同事务，出口选择依据见 `journal.go completeOwnedSoftDelete` 注释——纯数据库动作、启动恢复零锁外文件 IO）；行已按本操作备份软删 → 提交标记补记。归属不可确定（路径漂移=换代、引用已有主=他方操作、行被物理清除、备份缺失、核验查询失败）→ 保全待决并报告（安全保护语义不变）；compensating 记录按「目标位空闲才复原」复原源文件后，仍按本操作备份保持软删的受害行随文件一并复活（守卫式 `ReviveCompensatedRow`：已删+引用指向本操作备份+路径一致才写——「行+账+文件」同生共死；行内 `backup_id` 置空解除对备份清单行的外键引用使备份可消费删除，修复 cp-oldmoved1「文件复原但软删行与备份账残留」缺口），随后消费备份收口（失败终态保留 fail_reason），目标占用两边保留待决；intent/placing 无账本且文件在源位、行活 → 按未完成收口。单记录失败不阻断其余；无法证明归属/意图不明时保留现场、备份与记录待决（不做猜测性处置），可重复执行（幂等）。
- **下载提交记录协作（停止窗口孤儿作品行治理阶段2）**：`PrepareCommitCompensation(ctx, opIDs)` 把未提交下载轮次关联的操作记录转入 `compensating`（仅 intent/placing/placed/verify_pending；已 `committed`/`done` 或记录缺失返回错误，由调用方保留提交记录与文件继续保护；已 compensating 幂等）。调用时机为既有备份账本收敛之后、`ResolvePendingOperations` 之前——防止通用恢复把尚未提交的软删前向收口，随后由既有「目标位空闲才复原」协议恢复旧文件。`OperationStage(ctx, opID)` 供提交记录恢复核验关联操作是否已达 `done`。两者为 app.go 装配的 `downloadCommit.Service` 调用，不改变既有恢复顺序。
- **接线说明**：`SetBackupClaims`/`SetStoreRows` 注入恢复依赖（app.go 装配；未注入时恢复入口报装配错误，不降级执行）。工作目录未配置时两步均短路；库根不匹配的记录保留待对应库根恢复。
