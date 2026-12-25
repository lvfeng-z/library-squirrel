# backup 模块说明

## 一句话职责

纯文件仓库：将文件收入 `backup/YYYY/MM/DD/` 保管并维护保管清单，支持按清单行 ID 取回与清理；新备份文件的独占落位与中断恢复、保管路径的唯一性与歧义拒绝由本模块独家完成。

## 边界

- **纯保管定位（2026-08-20 纯化裁决）**：backup 是领域无关能力包（MODULE_BOUNDARY_PURITY），表结构**只记保管位置与时间**（file_name/file_path/workdir + 规范化路径键），**禁止任何来源/归属信息**（曾有的 source_type/source_id/original_* 五列已删列退役）。来源关联一律内嵌发起方业务行：`persistent_store.backup_id`、`plugin.BackupID`（引用保管清单行 ID）。
- **独占落位唯一责任方（2026-12-03 防碰撞裁决）**：备份目标位置由本模块独占分配——规范化路径、候选名生成、独占落位、碰撞换名、失败补偿、中断恢复全部在本模块内。调用方只提供源路径并消费结果，禁止为防碰撞预检目标、拼备份文件名、加锁、占位、序列化任务或自行换名重试。
- **同源落位串行（2026-12-23 阶段2 L 基础）**：源文件在库根内的落位由本模块经资源变更共享互斥（`resourceMutation.Mutex`，app.go 装配进程内单例，经 `SetMutationLocker` 注入）以源文件锁串行化——Windows `MoveFileEx` 无替换标志对同源同目标并发双成功（阶段1取证），同源移动必须仅消费一次。锁等待可取消、期间不持数据库连接；调用方仍零加锁。**持锁落位入口（2026-12-23 阶段3）**：已持有源文件锁的业务链（persistentStore 软删链）经 `MoveToBackupSourceLocked` 显式传递锁凭据，落位不再重复取同键锁（互斥不可重入）。未注入（nil）退化无锁，仅限测试与独立使用。库根外源文件（如插件安装包暂存）无 relPath 锁身份，不取锁，由禁止覆盖原语与占用消解兜底。
- **保管路径唯一与歧义拒绝唯一责任方（2026-12-03 唯一约束裁决）**：规范化键（workdir+file_path 组合）的唯一索引、重复组盘点报告、消费入口的歧义拒绝统一在本模块。删除/还原/路径解析/预览/插件重装各入口只经本模块能力消费备份，模块内拒绝共享路径的记录组；调用方不自行判断共享、不自行改名绕让。
- 与 **persistentStore**：persistentStore 管源资源文件与 DB 记录（行内 `backup_id` 引用备份）；backup 管保管副本与清单。persistentStore 经其自定义的 `FileMover` 接口消费 backup（app 装配注入），`HardDelete(id, backup=true)`（物理删除联动留档）与 `DeleteWithBackup(id)`（软删链的文件侧：移文件入 backup、行内写 backup_id 并软删）都经此移动文件。
- 替换/板块重执行的**作品级多 store 软删与回滚编排归发起方 taskManager**（ORCHESTRATION_BY_CALLER）：经 TaskDeps 持久 StoreReplacer/StoreBackupReader/BackupFileRestorer 组合本模块与 persistentStore 能力自行串联；本模块不驻留业务编排器。

## 调用方接入

| 场景 | 接入方式 |
| --- | --- |
| 留存插件安装包 | 通过 [插件模块](../plugin/README.md) 的 `BackupProvider` 调用 `CreateBackup`，保留原文件，把清单行 ID 写入 `plugin.BackupID`。重装时用 `ResolveBackupPathById` 取得安装源。 |
| 软删已完成的资源文件 | 调用 [persistentStore](../persistentStore/README.md) 的 `DeleteWithBackup`。它通过 `FileMover` 移动文件，并在同一次记录更新中写入软删状态和 `backup_id`。替换流程对未完成的文件走废弃分支。 |
| 替换失败回滚或回收站复原 | 业务编排见 [resource](../resource/README.md) 和 [recycleBin](../recycleBin/README.md)。用 `RestoreBackupById` 按清单 ID 还原，目标位于 `store/` 时由调用方登记文件监听抑制。还原后先复活业务行并清掉 `backup_id`，再消费式删除备份清单行，满足外键约束。 |

- 创建时传入源路径即可。保管目录、文件名、碰撞处理和中断恢复由 backup 模块负责。还原和解析使用清单行记录的保管位置，业务方通过清单 ID 调用对应入口。
- 创建结果需要跨重启找回时，在首次调用前生成操作标识，使用带 `WithOperation` 的方法。同一次操作重试沿用原标识，也可用 `ClaimBackupByOperation` 找回已提交的清单行。
- 新增持久化引用方时，将清单 ID 存在业务行，实现 [backupGovernance](../backupGovernance/README.md) 的 `BackupReferencer`，并在 [app.go](../../app.go) 装配时登记。接入时同时落实释放引用的终态路径，供治理正确识别无主备份和悬空引用。

## 对外接口（Service）

| 方法 | 作用 |
| --- | --- |
| `CreateBackup(sourcePath)` | 复制源文件入备份目录并建清单行（保留源文件；插件安装包备份）。独占落位：同名并发各得独立位置，预置目标不受影响 |
| `CreateBackupWithOperation(opID, sourcePath)` | 带调用方操作标识的复制备份：调用方发起前生成标识，清单提交后未拿到 ID（进程中断）时可凭同标识重试或经 `ClaimBackupByOperation` 认领同一备份，不产生重复备份 |
| `MoveToBackup(absFilePath) (id, err)` | 移动源文件入备份目录并建清单行，返回清单行 ID（store 软删链）。同卷用文件系统级禁止覆盖移动，跨卷转暂存复制、清单提交后核验删源 |
| `MoveToBackupWithOperation(opID, absFilePath)` | 带操作标识的移动备份（幂等语义同 CreateBackupWithOperation） |
| `MoveToBackupSourceLocked(opID, absFilePath)` | 调用方已持有源文件锁（`resourceMutation.FileLockKey`）的带标识移动备份（2026-12-23 阶段3）：锁凭据显式传递、落位不重复取锁；调用方契约=锁范围覆盖本调用完整生命周期 |
| `ClaimBackupByOperation(opID) (id, err)` | 以已知操作标识认领同一备份（清单已提交但调用方尚未写入业务引用时找回同一清单行）；可跨重启重复认领，账本保留至清单行清理后由启动恢复清扫。失败错误可判定（2026-12-23 阶段3）：`resourceMutation.ErrClaimOperationUnknown`=账本不存在（未发生/已干净收敛）、`ErrClaimOperationNotCommitted`=账本在但清单未提交 |
| `RestoreBackupByIdIfTargetFree(id, targetAbs)` | 守卫复原原语（2026-12-23 阶段3）：仅当目标位空闲才把备份文件复原到目标绝对路径（目标被占用两边文件保留返回 false，禁止覆盖纪律）；歧义路径拒绝；源端 backup/ 抑制内置、目标端 store/ 抑制由调用方登记。供软删补偿与启动恢复 |
| `BackupFilePresentById(id)` | 按 ID 检查清单行保管路径在位三态（2026-12-23 阶段3）：恢复记录补写行内引用前核验备份在位，不落指向缺失文件的死引用 |
| `RecoverPendingOperations(ctx)` | 启动恢复：逐条收敛 `backup/recovery/` 下未决账本（幂等）。只暴露能力、不自动触发——由应用装配在 fsmonitor/治理启动前调用 |
| `GetById(id)` | 按清单行 ID 查询（对业务行的唯一查询面） |
| `GetBackupPath(backup)` / `ResolveBackupPathById(id) (path, error)` | 取备份文件绝对路径。`ResolveBackupPathById` 为**消费守卫入口**（资源预览、插件重装共用）：歧义路径返回 `ErrAmbiguousBackupPath` 拒绝，行缺失/无保管位置返回空串 |
| `RestoreBackupById(id, targetAbs)` | 把清单行 ID 指向的备份文件还原到目标绝对路径（回收站复原与替换回滚的**统一还原入口**）：歧义路径拒绝、源端 backup/ 域抑制在本方法内登记；目标端 store/ 抑制仍由调用方登记 |
| `RestoreBackupFile(id, currentRelPath)` | 文件监听「复原」的移回原语：文件从当前位置（workDir 相对正斜杠）禁止覆盖移回清单行记录的保管位置。目标被占用返回 `ErrRestoreTargetOccupied`，**两边文件保留**；歧义路径拒绝 |
| `RestoreFile(backupPath, targetPath)` | 从备份绝对路径还原文件到目标绝对路径（RestoreBackupById 的内部原语；存在则覆盖、跨盘回退复制；源端 backup/ 抑制登记） |
| `DeleteBackup(id)` | 删除备份的磁盘文件与清单行（文件缺失容忍、行不存在幂等；文件端抑制在本方法内登记）。**真实删除失败（非文件缺失）不删记录并返回错误**。歧义路径拒绝。两阶段拆分：先 `DeleteBackupFile` 后 `DeleteBackupRecord` |
| `DeleteBackupFile(id)` | 仅删除备份的磁盘文件（清单行不动）——删除流「先文件后记录」Phase A。歧义路径拒绝 |
| `DeleteBackupRecord(id)` | 仅删除备份清单行（不动磁盘文件）——用户明确选择「仅删记录」的降级路径。歧义路径拒绝（重复组归属未核对时删单行破坏组完整性） |
| `UpdateFilePath(id, newFilePath)` | 更新清单行保管路径（实现 fsmonitor.BackupRepairer：backup 域移动同步）。目标规范化键被其他清单行占用时返回 `ErrBackupPathOccupied`（路径同步不覆盖文件、不改写其他记录）；同步到本行自身等价路径（大小写/分隔符变体）放行 |
| `ListCreatedBefore(beforeMs)` | 查询创建时间早于阈值的清单行（实现 backupGovernance.BackupCatalog：正向无主候选）。**仍处于恢复中的清单行排除在候选之外**（恢复未收敛前不受保留期清理） |
| `ListAllIDs()` | 全量投影清单行 ID（实现 backupGovernance.BackupCatalog：反向现存集）——真值面，不排除恢复中的行（已写入业务引用的行不可被判定悬空） |
| `PageBackups(pageNumber, pageSize, includeIDs, excludeIDs)` | 分页查保管清单（实现 backupGovernance.BackupCatalog：管理面板分页） |
| `GetByFilePath(filePath)` / `ListByPathPrefix(prefix)` / `ListAllInWorkDir()` | 按当前工作目录的保管路径查询面（实现 fsmonitor.BackupReader） |
| `AuditBackupPaths(ctx)` | 只读审计全部清单行保管路径：按规范化键分组输出重复组（逐行含清单 ID/文件在位/大小/SHA-256/引用方标注位）与无效路径行（空路径/绝对形态/..上溯）。不改写记录不触碰文件，供旧库升级核对（app 装配方补引用方标注后经只读查询命令暴露） |

> 无 Wails Handler（前端零消费）。无主备份的治理（双向对账/清理调度）由 backupGovernance 编排；恢复账本目录 `backup/recovery/` 内的账本文件无清单行，backup 域对其 Create/Remove 事件零感知。

## 独占落位与中断恢复（2026-12-03 新增能力契约）

### 平台落位原语

| 场景 | Windows | 其他平台 |
| --- | --- | --- |
| 同卷移动（禁止覆盖） | `MoveFileEx`（不带 `MOVEFILE_REPLACE_EXISTING`，带 `WRITE_THROUGH`）：目标被占用内核直接拒绝 | `link` + `remove`：link 原子检查占用（EEXIST 即占用），成功后摘源名；两步间崩溃残留双名由恢复状态机收口 |
| 跨卷判定 | `ERROR_NOT_SAME_DEVICE` | `EXDEV` |
| 复制暂存 | 独占创建（`O_CREATE|O_EXCL`，名字内嵌操作标识）→ 边复制边算 SHA-256 → `Sync` 落盘确认 → 禁止覆盖发布 | 同左 |
| 目标被占用 | 换候选名（原名 + 时间戳与随机段后缀）有限次重试（50 次），占用判定失败即换名；其他错误保留真实原因 | 同左 |

失败语义：复制备份保留源文件；跨卷移动先发布备份、提交清单，再核验删源（删源失败返回可诊断状态并保留可恢复副本）；同卷移动后清单写入失败先尝试以禁止覆盖方式恢复原路径，源路径已被占用时保留已移动文件并记录位置供恢复；无法安全发布时明确失败并保留源文件。

**清单写入失败的归属核验补偿（2026-12-23 阶段2 L 基础）**：同卷移动（源已消费）回移前核验目标位文件归属——① 目标键已被其他清单行占用 → 文件归属既有清单行，唯一副本保留、账本撤除、干净失败（不回移他人备份文件——阶段1取证缺陷形态「败者回移胜者备份致其悬空」在此阻断）；② 目标位文件身份核验不过（非本操作所放）→ 不回移，保留待决账本由启动恢复收敛；③ 归属核验通过 → 禁止覆盖回移原路径。清单建行撞唯一索引（占用预检与建行间的 TOCTOU）按确定占用消解：占用位文件经身份核验即本操作所放（占用行为陈旧行、文件已让位）→ 有界换名重发布并建行；占用位是他人文件 → 转归属核验补偿干净失败。换名兜底以同源互斥已装配为前提——同源双成功的共享副本无法凭身份消歧，未装配互斥时一律不换名。

### 同源互斥与占用消解

| 机制 | 落点 |
| --- | --- |
| 同源落位串行 | `placeStoreFile` 入口对库根内源文件取 `resourceMutation.FileLockKey(workDir, rel)` 文件锁（等待可经 context 取消）；同键串行、异键并行，多键申请由锁服务排序防死锁 |
| 清单占用 TOCTOU 换名兜底 | `commitManifestRow`：建行失败后以占用查询复核（不以错误文本判定），可消解占用经 `nextManifestFreeName` 有界换名重试 |
| 补偿归属核验 | `compensateRecordFailure`：占用/身份核验/回移三分支，真实磁盘/数据库错误按失败补偿、不做无界重试 |

### 恢复账本与状态机

- **账本位置**：`{workDir}/backup/recovery/{操作标识}.json`。在可能移走唯一副本前先落账（临时文件 Sync 后原子改名就位），逐段推进阶段字段。
- **阶段**：`place_pending`（破坏性动作未发生）→ `staged`（暂存副本完整落盘，复制/跨卷路径）→ `published`（文件已禁止覆盖发布到目标）→ `record_committed`（清单已提交，待认领）→（跨卷）`source_delete_pending`（清单已提交，源删除待核验）。
- **身份核验**：账本记录源身份（大小+修改时间）与暂存身份（复制产物实际大小+修改时间）；目标侧按暂存身份优先、同卷移动回退源身份核验「路径上的文件确为本操作所放」；跨卷删源前再核内容摘要（SHA-256）确为原文件。
- **幂等恢复覆盖的窗口**：移动完成但阶段未落账（源不在+目标身份一致→视为已完成收敛）；清单提交成功但阶段未落账（按路径找回清单行补记）；清单提交成功但调用方未拿到 ID（调用方凭已知操作标识重入或 `ClaimBackupByOperation` 认领）；复制中断（暂存/无清单已发布副本清理，源保留）；源路径被新文件占用（不移动他人文件：同卷待决保留现场、清单已提交时前向补建保留备份）。
- **无法证明归属**（身份核验不过、源与目标皆消失、占用者不明）：保留文件与待决账本，不做猜测性处置，启动恢复逐次重试并告警。
- **治理协同**：待决账本涉清单行（`source_delete_pending`）排除在 `ListCreatedBefore` 清理候选之外；`record_committed` 账本随清单行清理（认领后清理/确认缺失删除）由启动恢复清扫。
- **接线说明**：`RecoverPendingOperations` 需应用装配在 fsmonitor/治理启动前调用（本模块内不自动触发）。

## 保管路径唯一约束与歧义拒绝（2026-12-03 新增能力契约）

### 规范化键与唯一索引

- **规范化键**：`entity.NormalizeBackupWorkdirKey` / `entity.NormalizeBackupRelPathKey`（定义于 backup 实体旁，backup 模块与迁移包共用同一函数）——分隔符统一正斜杠、工作目录去尾部斜杠，Windows 上大小写折叠（对齐 NTFS 大小写不敏感语义）。键落清单行 `workdir_key` / `file_path_key` 两列，唯一索引 `idx_backup_path_key(workdir_key, file_path_key)` 由启动迁移安装。
- **空路径旧行处置**：workdir 或 file_path 任一为空的行键落 NULL——SQLite 唯一性不含 NULL，空路径行不参与约束、保留原样，由审计报告单列（empty_path）；无效形态行（绝对路径、含 `..` 上溯、含盘符段）键照常参与唯一性，审计报告单列（invalid_path）。两者只读报告，不改写不删除。
- **键列完备性契约**：键列由启动迁移按当前平台口径回填存量（一致的行不动）+ 写入侧（清单行创建/路径同步）维护增量。守卫判定按行原值重算键后按键列查库；键列 NULL 的行不命中查询——生产库由迁移回填保证完备，外部直插的键 NULL 行不受守卫保护（不做绕过接入的兼容承诺）。
- **迁移**：`migration.MigrateBackupPathUnique` 显式可重跑——干净库直接安装；存在同键多行重复组时阻塞安装（不猜归属不合并，行与文件保全），阻塞组与无效路径行进启动日志（`logBackupPathBlocks`），核对完成后重启触发同一幂等迁移补装；回填+建索引单事务提交，失败整体回滚；索引实际生效（在册+唯一属性+键列核对）才视为迁移完成。回退仅 `DROP INDEX`——写入保护与旧路径守卫不依赖索引，无需反向合并清单或文件。

### 消费守卫（各入口统一接入）

- **歧义拒绝（ErrAmbiguousBackupPath）**：多条清单行共享同一规范化路径（历史重复组）时，删除（文件/记录/组合）、还原（RestoreBackupById/RestoreBackupFile）、路径解析（ResolveBackupPathById——资源预览与插件重装共用）一律拒绝，文件与记录保全待逐组核对。守卫在模块内判定，调用方零防碰撞逻辑；治理确认链（backupGovernance.ConfirmMissingBackup 经 DeleteBackupRecord）自动受同一守卫约束（守卫仓储查询走 dbFromCtx，事务内安全）。
- **新写入清单占用预检**：落位初始名与换名候选避开「缺文件但旧清单仍在」的路径（旧清单语义上仍占用该路径）；文件系统占用由禁止覆盖原语兜底，清单占用与文件占用两维并检。
- **复原冲突（ErrRestoreTargetOccupied）**：fsmonitor「复原」经 RestoreBackupFile 禁止覆盖移回，目标被占用返回冲突，两边文件保留。
- **路径同步冲突（ErrBackupPathOccupied）**：UpdateFilePath 目标键被其他清单行占用时拒绝改写——同步不覆盖文件、不改写其他记录。

### 历史重复组核对（只读）

`AuditBackupPaths` 输出重复组逐行清单 ID、引用方（app 装配方按 BackupReferencer 枚举补标注）、文件状态与内容校验值（SHA-256）；**仅在确认归属后**经既有删除/确认链路处置各自的路径，禁止按最早/最新 ID 猜归属、禁止复制一份冒充多份。

## 核心概念

- **保管清单行**：backup 表行 = 一份被保管的文件（位置 + 时间 + 规范化路径键），无来源信息；被业务行引用（backup_id）即为有主，无引用即为无主（backupGovernance 双向对账的治理对象：无主且超保留期→清理，悬空引用→清列）。
- **RestoreFile**：从备份绝对路径还原文件到目标绝对路径（存在则覆盖、跨盘回退复制）；目标在 store/ 监控白名单内的 fsmonitor 操作抑制由调用方负责。
- **恢复账本（recoveryJournal）**：独占落位操作的中断恢复凭据（操作标识/源路径/目标路径/阶段/清单标识/身份与摘要），操作标识校验仅允许文件名安全字符。

## 依赖关系

- 依赖：无业务模块依赖（纯文件能力）；仅引用 storeRegistry（备份根单一源 `BackupDirPath` + 操作抑制登记）
- 被依赖：persistentStore（FileMover：`HardDelete(backup=true)`/`DeleteWithBackup` 的文件移动）、taskManager（BackupFileRestorer：替换失败回滚经 RestoreBackupById 文件还原）、recycleBin（BackupReader：RestoreBackupById 复原 + 两阶段删除）、plugin（BackupProvider：安装包备份 + Reinstall 经 ResolveBackupPathById 解析可用安装包）、assetserver（BackupPathResolver：`/store/` 已删记录按行内 backup_id 解析备份文件服务，歧义拒绝）、backupGovernance（BackupCatalog：无主对账的清单目录面 + 缺失确认链的核验/仅删记录，守卫自动生效）、fsmonitor（BackupReader/BackupRepairer/BackupFileRestorer：backup 域缺失感知、移动同步与「复原」移回，经 app.go 注入）

## 关键设计

- **backup/ 文件操作的操作抑制登记归本模块**：`RestoreFile`/`RestoreBackupById`/`RestoreBackupFile`（源端移出触发 backup 域 Remove 事件）与 `DeleteBackup` 系（文件先删行后删的窗口）在方法内登记抑制——单一登记点覆盖全部调用方；storeFile 落位的目的端是 Create 事件、账本读写无清单行，backup 域均零感知，无需登记。
- **落位文件均为独占创建或禁止覆盖发布**：不存在「检查后普通 rename」的竞态窗口；同毫秒同名并发由占用方胜出、后到者换名，双方内容各自完整保留。
- **消费守卫的判定口径与索引键同源**：守卫按行原值重算规范化键后按键列查库（`ListByKey`），与唯一索引键列、迁移回填共用同一规范化函数——模块拒绝、数据库拒绝、迁移盘点三者口径一致。

### 移动退出测试点

隔离测试可用 `LIBSQ_TEST_BACKUP_FAULT_FILE` 指向标记文件，内容为 `before_move` 或 `after_move_before_manifest`。移动路径在对应位置记录操作 ID、源路径和目标路径后以 70 退出。恢复测试重启前移除标记文件。生产运行保持未设置。
