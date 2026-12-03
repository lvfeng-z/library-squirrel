# fsmonitor 模块说明

## 一句话职责
感知软件外部对工作目录（workDir）的文件操作（移动/重命名/删除/目录改名），通知用户并提供一键修复（同步 DB 路径 / 复原 / 确认失效）；可选开启**自动修复模式**——live 路径变更按用户策略自动处理，减少人工确认。覆盖**运行时**（事件驱动）与**启动时**（离线对账）两个时机。监控分两域：**store 域**（persistent_store 资源文件）与 **backup 域**（backup 保管清单行文件——外部直删 backup/ 备份文件的缺失感知归本模块，backupGovernance 保持纯 DB 对账）。

## 边界
- 与 persistentStore：persistentStore 管文件落盘 + DB 记录的全生命周期；fsmonitor 监控外部变更并**编排修复**（经接口注入 persistentStore 的查询/修复能力，不直接写其表）
- 与 backup/backupGovernance：backup 域经注入的 `BackupReader`（backup.Service 适配）/`BackupRepairer`（移动同步改路径）/`BackupMissingConfirmer`（backupGovernance——缺失确认事务链：核验文件在位跳过误报，确定缺失单事务内清引用+删清单行，只影响数据库）编排；确认链不触碰磁盘文件
- 不溯源：只关心"文件变了 + 怎么修"，不追踪"哪个进程改的"

## 对外接口（Handler）
| 方法 | 作用 |
| --- | --- |
| `ListPendingChanges` | 列出待修复变更（供前端确认列表） |
| `ConfirmChange(id, action)` | 用户确认修复：`sync`(同步路径) / `restore`(复原) / `ack`(确认失效) |
| `GetAutoRepairPolicySchema` | 自动修复策略可选项集（Key/Label/Options/Default；前端据此渲染策略下拉，选项受 `apply` 实际能力约束） |

前端另监听 Wails 事件 `fsmonitor:change`（变更发生时实时推送，data 含待修复 id/kind/fromPath/toPath）。

## 核心概念
- **FileChange**：原始文件变更（Create/Remove，相对 workDir 的正斜杠路径，平台无关语义；Move 仅 USN 离线产出——已配对的旧→新路径，运行时 fsnotify 不产）
- **ChangeDomain**：变更所属监控域（store/backup）——handleFileChange 按路径域路由，两域分立关联（`Correlator`/`backupWatcher`）共用确认流与修复队列
- **SemanticChange**：关联后的语义变更（`Move` 文件移动 / `Delete` 删除 / `Untracked` 外部新增 / `DirMove` 目录改名），携带 Domain 与关联行 ID（store 域 StoreID / backup 域 BackupID）
- **backup 域策略**（与 store 域分立）：保管清单行无内容指纹列 → 运行时不做指纹配对（外部改名降级为 Delete 报告），Create 不消费（外部文件落入 backup/ 不构成清单行变更）；仅 USN ChangeMove 产 Move（sync=行路径跟随/移出子树视为 Delete）；目录 Remove 按前缀圈行后逐行 stat 复核；文件 Remove 上报前核验清单行当前所指路径——文件在位（瞬态误报）跳过、确定缺失才上报、无法核验（权限/设备/路径错误）保留记录报诊断错误；Delete 的 ack=缺失确认（治理事务链），restore 不适用（文件已失无从复原）；Move 的 restore=经 backup 模块复原原语移回（`BackupFileRestorer` 注入 backup.Service——歧义路径拒绝、禁止覆盖移回清单行记录的保管位置，目标被占用返回冲突保留两边文件；sync 的目标路径被其他清单行占用时由备份模块拒绝改写）
- **能力接口（Deps 注入，nil = 降级）**：`LiveEventSource`(实时事件) / `OfflineChangeProvider`(USN 离线追溯 `usn_provider_windows.go`，Windows 管理员可选、开关门控) / `ReconciliationScanner`(离线对账，含 backup 段) / 指纹(`util/fingerprint.Computer`，`NewPlatformDeps` 自建) / `StoreReader`+`StoreRepairer`(store 域 DB 读写) / `BackupReader`+`BackupRepairer`(backup 域读取与移动同步) + `BackupMissingConfirmer`(backup 域缺失确认，backupGovernance 实现)
- **RepairManager**：待修复变更队列 + 用户确认执行（按 Domain 路由到对应修复能力）
- **自动修复模式（AutoRepair）**：`settings.fsmonitor.autoRepairEnabled` 开启时，live 路径变更在派发链路（`dispatchSemanticChange`，携带 ctx + live/offline 来源）先尝试 `AutoApply`——按策略表（`autoRepairPolicies` 覆盖 + 内置默认）查动作并复用既有 `apply` 执行，成功则不入队、事件 payload 带 `autoHandled=true`；**offline（启动对账）来源一律入队人工确认**（离线批量高发诱因是环境异常——挂载断开/云盘占位/杀软隔离，自动处理会造成无感知批量失效）；失败/无默认动作降级入队。策略可选项集见 `GetAutoRepairPolicySchema`（store/backup × Move/DirMove/Delete，选项受 apply 能力约束；Untracked 不可配置）。自动执行复用 apply 天然带操作抑制。设置读取器（`SetAutoRepairReader`）由 app.go 接线为惰性闭包，运行时改开关/策略即时生效

## 依赖关系
- 依赖（接口注入，app.go 适配）：persistentStore（`StoreReader` 查记录 / `StoreRepairer` 改路径+失效）、backup（`BackupReader` 查清单行 / `BackupRepairer` 移动同步改路径）、backupGovernance（`BackupMissingConfirmer` 缺失确认事务链）、settings（workDir 闭包 + `AutoRepairConfig` 惰性读取器）、WailsEventEmitter（闭包延迟）；指纹由 `util/fingerprint` 提供（`NewPlatformDeps` 自建注入 correlator）。监控范围三面分工：store 白名单 = `storeRegistry` 存储目录注册表（各业务域装配期注册，注册契约见 `backend/storeRegistry/README.md`）、backup 根 = `storeRegistry.BackupDirPath`、域外排除 = 装配期 excludeDirs（`NewPlatformDeps` 传暂存总根，唯一排除面）
- 被依赖：前端 `ChangeConfirmDialog`（确认 UI，域感知文案）、`MainIpcListener`（事件监听）

## 关键设计
- **store 白名单快照时序**：store 存储目录白名单来自 `storeRegistry` 注册表，注册发生在装配期（`app.go` `registerStoreDirs`）且**先于本模块 `Start`**——离线对账扫描根（`scanner.go` collectDiskFiles 遍历 `RegisteredDirs`）与 USN 文件名缓存种子（`frn_cache_windows.go` Build 遍历 `RegisteredPaths`）在监控启动时取注册快照一次，晚于启动的注册对既取快照不可见；实时事件过滤（`handleFileChange` 的 `InScanDirs`）与 USN 路径过滤（emit 的 `InScanDirs`）按事件动态查询注册表
- **指纹落库是移动匹配的必要条件**：Missing 文件已不在磁盘无法现场算指纹，故 `persistent_store` 落盘完成时同步算 `content_fingerprint`（size + 头部 64KB SHA256，几毫秒，不异步）。backup 清单行无指纹列——backup 域运行时无配对能力是既定边界（改名降级 Delete 报告，方案见 `../library-squirrel-docs/plan/fsmonitor覆盖backup方案.md` 决策7）
- **fsnotify Windows rename 只发 Create(新名)**：`renamedFrom` 字段未导出；旧名腿按场景分两种——同目录改名=Rename Op、跨目录移动=Remove Op（行为锚定 `source_rename_probe_test.go`）。`source.go` 把 Rename Op 转发为 `ChangeRemove{FromRename:true}`（旧路径文件确实消失）：backup 域消费（同目录改名的唯一运行时信号），store 域跳过（改名检出走 Create 新名指纹配对，旧名腿进关联会与 Move 双报告）；跨目录移动的 Remove 腿两域都消费
- **目录改名检测**：目录 Create 触发下级扫描（采样 50 文件算指纹配对 DB）→ 聚合最常见旧目录前缀 → `DirMove`；修复用 `GLOB` 批量 REPLACE 下级路径前缀（走 `file_path` 索引，`LIKE` 默认不走索引）
- **路径分隔符统一正斜杠**：DB `file_path` 规范正斜杠（`NormalizeFilePaths` 启动迁移）；`filepath.Dir` 在 Windows 会规范成反斜杠，必须 `ToSlash` 还原
- **操作抑制（suppression）**：`handleFileChange` 关联前查 `storeRegistry.IsSuppressed`，命中即丢弃（两域同口径）——避免软件自身的写入（store/ 各落盘点、backup/ 的还原移出与清理删除）被误报为外部变更。写方在 Create/Remove/Rename 前向 storeRegistry 登记路径：store/ 侧=persistentStore 各落盘点（含 `Delete`/`DeleteWithBackup`）、repair 复原；backup/ 侧=backup.Service 内部两点（`RestoreFile` 源端、`DeleteBackup` 文件端——单一登记点覆盖全部调用方）。仅作用于 fsnotify 实时事件，离线对账与 USN 段不经抑制（自操作靠 DB 行态已对齐天然免疫）。`settings.fsmonitor.suppressEnabled` 可紧急关闭。
- **工作目录未配置（空串）时 `Start` 整体短路**：记 info 日志「工作目录未配置，文件监控与启动对账未启动」即返回——路径层把空串相对化为进程工作目录而非资源库根，以空串为基准的监控与对账不具资源库语义（live 源、USN 离线追溯、启动对账均不启动）；配置 workdir 后经重启生效
- **实时事件源先启消费循环再递归挂表**：fsnotify 的挂表握手（`AddWith` 等回复）与事件推送共用同一内部协程，消费循环未在线时监控树内的并发写入（事件缓冲占满）会阻塞该协程、令递归挂表永等——`Start` 内先启动 `loop` 再 walk；`addWatchRecursive` 按已挂表集合幂等跳过（消费循环的动态补挂与初始 walk 并发可达同一目录）
- **watch 层排除暂存总根**（`NewPlatformDeps` 装配传 `staging.RootName`）：对新建目录的动态补挂（Stat→Walk→Add）存在瞬态打开窗口，与「先建临时名目录、随即 rename 定名」的操作（staging 作用域原子创建）竞态——Windows 上 rename 随机失败为 sharing violation（实测同构序列 300 次迭代 7 次）；暂存子树整体免挂后事件不再产生，事件处理层本就不消费该域。排除只作用于挂表层，其他目录的动态补挂照常（回归锚定 `source_watch_rename_test.go`）
- **降级**：能力 nil（如实时事件源不可用、网络盘）时上层走降级路径（仅离线对账 / 关联降级为原始事件日志）
- **USN readFRN 缓冲须堆分配**：`FSCTL_READ_FILE_USN_DATA`（经文件句柄读单文件/目录 FRN，非管理员可用）属 METHOD_NEITHER，`DeviceIoControl` 输出缓冲必须堆分配（`make([]byte, 64KB)`），栈缓冲（`var buf [N]byte`）触发 `ERROR_INVALID_USER_BUFFER`（C-0b PoC 踩坑）。FRN→路径缓存只存目录（路径解析只查 ParentFRN，恒为目录）
