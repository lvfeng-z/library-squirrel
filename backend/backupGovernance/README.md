# backupGovernance 模块说明

## 一句话职责

对 backup 保管清单做双向对账治理：正向清理无主备份（清单行不被任何业务列引用且超保留期——兜底替换/合并/崩溃中断等零清理链路造成的目录膨胀），反向清除悬空引用（业务列引用的清单行已不存在），监视哨按引用方统计引用年龄暴露「登记了但无终态清理路径」的生命周期失效。

## 边界

- 与 **backup**：backup 是纯叶子能力包（只记保管位置与时间）；本模块是第三方编排者（ORCHESTRATION_BY_CALLER），经 `BackupCatalog` 接口消费其清单查询、在位核验（`BackupFilePresent` 三态）与仅删记录（`DeleteBackupRecord`）能力，backup 不感知治理与引用方。
- 与 **persistentStore / plugin**：两者以 `BackupReferencer` 身份提供各自的引用集与清列能力（接口由本模块定义、提供方实现，SERVICE_DEPENDENCY_VIA_INTERFACE）；本模块不直接读写他模块表。
- 定位对齐 **fsmonitor**：横切维护域。对账保持纯 DB（清单行存在性为限）；备份文件存在性感知的**缺失确认**由 fsmonitor 发起、本模块编排——核验按 backup 模块的路径语义执行（文件在位即误报，不动任何数据）。

## 对外接口

Wails Handler（备份管理面板 `views/BackupManage.vue` 消费，「备份与回收」二级菜单）：

- `PageBackups(page, referenced *bool)`：分页查保管清单（create_time 倒序），逐行标注有主/无主并按引用态过滤（nil=全部）；fileSize 逐行 os.Stat
- `DeleteBackups(ids)`：批量删除——任一 id ∈ 当前引用集即整体拒绝（错误消息指明有主行）；单行删除不限年龄，「清理全部无主」的圈定走 GetBackupStats 的 expiredOrphanIds（超保留期）
- `RunReconciliationNow()`：手动触发一轮双向对账（复用 RunOnce，runMu 与定时巡检互斥），返回清理统计
- `GetBackupStats()`：占用统计（总占用/有主·无主拆分/按引用方分组=监视哨同源/无主超期圈定）；全量 Stat 大库可达秒级，30s TTL 缓存，删除/巡检后失效

引用态数据面与删除守卫的引用集均走 `collectReferencedStrict`——与对账同一 BackupReferencer 枚举同源，任一引用方查询失败即报错熔断（失败方引用呈现为零 = 误标误删）。

被调用方：

- app 启动序列 `Start()` / 退出 `Stop()`（后台 goroutine：启动即巡检一次 + 每 24h）
- `RunOnce(ctx)`：单轮对账（返回清理统计；与定时巡检经 runMu 串行）
- `ConfirmMissingBackup(ctx, backupId)`：缺失确认（实现 fsmonitor.BackupMissingConfirmer——fsmonitor backup 域手动确认与自动修复共用，经 app.go 注入；批量/重复确认经 confirmMu 串行）。流程：按 ID 重读记录与最新保管路径 → 行不存在幂等成功；文件在位属误报，结束提示零改动；无法核验（权限/设备/路径非法）保留记录报诊断错误；确定缺失才经 `Transactor`（SetMissingConfirmTx 注入，app.go 装配 dbTransactorAdapter）在**单事务**内先严格清除各已登记引用方 backup_id（逐方 fail-fast）、再删备份清单行——任一引用方失败或清单行核验后被并发改动即整体回滚，条目保留可重新确认。全链只影响数据库，不触碰磁盘文件

## 核心概念

- **双向对账**：反向（悬空清列，防御性先行）——引用集 ∖ 现存清单行 = 悬空，逐引用方清列；正向（无主清理）——`ListCreatedBefore(now − 保留期)` 中不被引用集覆盖的清单行逐个删除。两向无数据依赖。
- **引用方枚举**（`BackupReferencer`）：persistent_store.backup_id（含已删行——软删行是合法引用者）、plugin.BackupID（含已卸载行——持有重装能力引用）、resource_mutation_journal 非终态操作记录的确认备份集（2026-12-23 阶段3：软删/入库在途操作的所有权引用——终态 committed 的引用由业务行承接、done 无在途引用，均不投影；悬空清列按集移除确认集元素）。开放集合，登记唯一落点在 app.go 装配处。
- **监视哨**：按引用方分组统计引用数量/占用/最老引用年龄；最老年龄超 90 天（回收站默认保留期 30 天的 3 倍）记 Warn——有主侧生命周期失效时年龄曲线单调上升，必然可见。合法长寿命引用（已卸载插件重装包）会周期性命中 Warn，接受为日志级噪音。
- **保留期**（settings `backupGovernance.retentionDays`，默认 7 天，常开无开关）：正确性参数而非卫生参数——替换任务在途期间其还原点备份合法地零业务引用（内存清单/无清单），保留期垫住该窗口；新备份「先建行后写引用」的写入窗口内 create_time 距今 << 保留期，不进正向候选。

## 依赖关系

- 依赖：backup（BackupCatalog）、persistentStore 与 plugin（BackupReferencer，经 app.go 注入的枚举切片）、settings（RetentionDaysProvider）、数据库事务执行器（Transactor，app.go 以 dbTransactorAdapter 装配——确认链引用清列与删行同事务）
- 被依赖：app（启动/退出挂钩 + Handler 装配）、前端备份管理页（Handler 四方法）、fsmonitor（BackupMissingConfirmer：backup 域缺失确认事务链，经 app.go 闭包适配注入——装配次序上治理服务晚于 fsmonitor 创建）

## 关键设计

- **引用方清列事务参与**：缺失确认链在事务内逐方调 `ClearBackupRefsByBackupIDs`——各引用方仓储实现必须经 ctx 事务句柄（`dbFromCtx` 形态）并入调用方事务，否则回滚不还原本方已清引用（persistentStore 与 plugin 均按此形态实现）。
- **引用集查询失败熔断**：任一引用方 `ListReferencedBackupIDs` 失败（哨兵 nil 标记）时本轮正向清理整体跳过——该方引用呈现为零，进候选即误清活备份。
- **非法态防御清列**：`IllegalBackupRefSanitizer` 可选接口（persistentStore 实现）——活行携带备份引用构造上不可达（backup_id 与 deleted_at 单条 UPDATE 同生共死），检出即外部直改数据库痕迹。
- **无主清理不可逆**：`DeleteBackup` 直接删文件与清单行（无隔离区/软删缓冲），对齐其既有语义。
