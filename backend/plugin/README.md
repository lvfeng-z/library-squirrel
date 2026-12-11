# plugin 模块说明

## 一句话职责

插件**生命周期管理**与**自存信息**：从 ZIP 包安装、激活、卸载、重装插件，维护插件记录与运行状态；并通过 `plugin_storage`（统一 KV）提供插件自存信息与用户设置（清单根级 `settings` 段声明）的存取。插件系统的架构（扩展点、SDK、前端扩展通信、初始化时序）详见私有环境仓 rules/plugin.md，本文件只描述模块职责与对外接口。

## 边界

- 与 **plugin/extension**：本模块（`backend/plugin`）管插件记录与生命周期入口；`extension/` 子包管运行时扩展点加载（WorkFetcher / SiteBrowser / 前端扩展的注册与桥接）。
- 与 **plugin/participation、plugin/settingresolver**：`participation/` 为参与度真相层（声明集 ⊕ resolver 覆盖表 + 求值编排，见「核心概念」）；`settingresolver/` 为 resolver 脚本求值运行器（受限 JS 运行时、超时中断、输出 shape 校验）。本模块经安装闸门与设置落库触发点接线两者。
- 与 **plugin.md rules**：rules 讲"插件系统怎么设计"（协议、时序、前端扩展数据流），本文件讲"这个 Go 模块提供什么"。

## 对外接口（Handler）

| 方法 | 作用 |
| --- | --- |
| `InstallFromPath(packagePath, trusted)` | 从 ZIP 包安装插件；trusted 透传用户知情同意结果 |
| `InstallBundled(packagePath)`（Service） | 安装捆绑插件（**仅 pre-Run** 由启动期 `InstallBundledPlugins` 调用，检查更新流的检测入口）；bundled 已装记录按构建身份 buildId 检测变化，分支优先级：已装契约不兼容强制直装（记 forced 待办）> 拒绝标记等值静默跳过 > 未打标（buildId 空）回落 version 静默升级 > 记 available 待办保留旧版（前端红点提醒、答复走 `ApplyPendingUpgrade`）；包加载失败记 error 待办；不激活 |
| `Reinstall(pluginPublicId)` | 重新安装（已安装插件）；信任沿用原记录——bundled 强制已信任，第三方保持修复前的信任状态（修复不改变信任状态） |
| `ReinstallFromPath(pluginPublicId, packagePath)` | 从指定包重装（选择安装包修复）；信任沿用原记录（换上新包同样保持） |
| `WaitOperationsIdle(ctx)`（Service） | 等待全部插件改动操作完成（操作占位表清空）：表空立即返回，超时返回携带仍在进行的操作名的错误——供关窗等待闸门按项登记（app.go，20 秒预算） |
| `SetTrusted(pluginPublicId, trusted, force)` | 设置信任状态：true 时落标记并激活；false 时**即时停用运行时**（停进程+参与者清痕迹，不删文件），停用成功才落标记（参与者否决则保持运行、标记不变），force=true 跳过否决检查 |
| `Uninstall(pluginPublicId)` | 卸载插件：停运行时+删插件文件+标记已卸载并清空备份引用，同时直清安装包备份（失败留无主由治理保留期兜底） |
| `GetById` / `GetByPublicId` | 按ID / 公共ID查询 |
| `Page(query)` | 分页查询 |
| `CheckInstalled(publicId)` | 检查是否已安装 |
| `GetPluginRoot()` | 获取插件运行时根目录 |
| `GetPluginStatus(pluginPublicId)` | 获取插件运行状态（生命周期状态、最近一次激活失败原因、进程存活、扩展点列表、声明 URL 监听模式聚合、参与度概要——条目态与求值降级态，见下「参与度真相层」） |
| `GetPendingUpgrades()` | 获取检查更新待办（available 可答复计入红点；forced/error 只读告知） |
| `ApplyPendingUpgrade(pluginPublicId)` | 答复「升级」：对 available 待办执行运行期换版（当次会话生效；运行中任务被参与者否决） |
| `DeclinePendingUpgrade(pluginPublicId)` | 答复「跳过此构建」：持久化拒绝标记（`UpgradeDeclinedBuildID`），下次启动对等值 buildId 静默跳过 |
| `RestorePendingUpgrade(pluginPublicId)` | 「重新提示」反悔入口：清除拒绝标记并立即重跑检测重建待办 |

### 插件设置（SettingHandler）

| 方法 | 作用 |
| --- | --- |
| `GetSettings(pluginPublicId)` | 获取插件用户设置项（声明 + 当前值，加密项已解密） |
| `SaveSetting(pluginPublicId, key, value)` | 保存单个设置项（按声明 `encrypted` 路由加密/明文）；落库后异步触发该插件参与度求值（见「参与度真相层」）与设置变更通知（见「设置变更通知」） |
| `ResetSetting(pluginPublicId, key)` | 重置设置项为默认值；落库后同样触发参与度求值与设置变更通知（均不经 SaveSetting，独立挂接） |

## 核心概念

- **运行时插件 vs 纯 UI 插件**：前者有 Go 入口（DLL 子进程），后者仅 plugin.json。
- **来源（Source）**：插件安装来源（bundled/local/url/marketplace），由主程序按安装入口判定、写入 `plugin.Source`，不由插件声明。
- **信任标记（Trusted）**：`plugin.Trusted`（bool）。bundled 默认 true；第三方经用户知情同意后 true；false 则不激活（运行门控）。重装（修复/升级）时信任取**原记录**的值——bundled 仍强制 true、第三方保持修复前的信任状态（重装不重写用户对插件的信任声明）；全新安装仍用调用方传来的知情同意结果。
- **官方身份（Official）**：`plugin.Official`（bool；NULL/false=未证实）。判定=内容摘要命中主程序内嵌的官方指纹名单（`backend/config/locked_config.yaml`，构建管线生成维护、不参与配置两层合并、磁盘无覆盖物）。与渠道（source）、信任（trusted）均正交：bundled 渠道不短路判定（清单被换自制 zip 时 source=bundled 但 official=false），官方身份恒不接入信任/运行门控与升级资格。安装路径 `installCore` 统一推导（重装换内容随此重算）；启动扫描对判变不成立的已装行按已装目录摘要顺带证实（存量纠正，buildId 命中名单为门槛）。实现在 `official.go`，设计见 `../library-squirrel-docs/plan/插件官方身份判定与来源维度拆分方案.md`。
- **构建身份（BuildID）**：构建管线注入 plugin.json `buildId` 字段的 git describe 标识（同源码状态重构建永远同值，与构建环境无关）。`InstallBundled` 以它做捆绑插件升级检测；静态资产 URL/ETag 缓存键同源（优先 buildId，未打标包回落 version，键取自 `app.go` 的 `manifestCacheKey`，静态资源/前端扩展参与者在激活相位消费）。原 zip 字节 SHA256 存证（IntegrityHash）已退役移除（无判据性读取方）。设计见 `../library-squirrel-docs/plan/插件构建身份与升级判据机制.md`。
- **检查更新待办（pendingUpgrade，内存态）**：启动期检测出的更新事项（available/forced/error 三类），进程生命周期、重启重检；前端「插件」菜单红点与管理页待更新区块消费。落库的只有拒绝标记 `UpgradeDeclinedBuildID`（「跳过此构建」持久化，重装全字段覆盖自然清零）。设计见 `../library-squirrel-docs/plan/插件检查更新方案.md`。
- **PluginStatus**：插件运行状态——生命周期状态（inactive/activating/active/stopping）与最近一次激活失败原因（`GetPluginStatus` 取自状态机只读快照）、进程存活/PID、扩展点列表。
- **参与度真相层（participation/ 子包）**：插件在各派生面（point 词汇 = `workFetch`/`siteAuthorFetch`/`siteBrowsers`/`resourceTypes`/`frontendExtensions`）上**声明条目 × 参与度**的运行期唯一真相源：per 插件会话 = 清单声明集 ⊕ resolver 覆盖表（快照整体替换、零持久化——每次激活末尾由持久 KV 重算重建）。resolver = 清单根级 `settingsResolver` 声明的『全量设置 → 条目参与度』纯函数脚本（求值运行器与契约见 `settingresolver/` 子包）。触发点三处：激活相位末尾（生命周期参与者末位，app.go 装配）、SaveSetting / ResetSetting 落库后（异步，同插件串行且在途合并）。求值失败保留旧表、降级态入状态面（`GetPluginStatus` 的参与度概要经 `SetParticipationStatusProvider` 序列化透出）。变更订阅联动下游面：前端扩展条目级注册/注销（app.go frontendExtensionParticipant）、候选/能力查询过滤与 resourceTypes/siteBrowsers 条目级注册（extension.Loader `AttachParticipation`）、URL 监听条目级登记/摘除（pluginTaskUrlListener——URL 监听无独立 point，按 `workFetch` 条目级变化最小映射联动）。安装闸门 `ValidateResolverForInstall`（脚本在场/体积/语法/默认值 dry-run）挂本模块安装路径。设计见 `../library-squirrel-docs/plan/插件设置驱动的派生面热生效方案.md`。
- **设置变更通知（SettingChangeNotifier）**：设置项保存/重置落库成功后向该插件推送的宿主→插件告知（gRPC `SettingChanged`，来源 save/reset + 变更键）。尽力而为：插件未激活跳过、发送失败/超时降级为 debug 日志，不构成保存流程的失败面；通知器未装配时保存照常（nil 空操作，与参与度触发器同纪律）。实现 `setting_change_notifier.go`，契约设计见 `../library-squirrel-docs/plan/插件设置变更感知能力方案.md`。
- **PluginStorage（插件自存信息）**：统一 KV 存储（`plugin_storage` 单表），取代旧的 `plugin.plugin_data` 与 `secure_storage`。明文项直接读写，加密项 `SetValueEncrypted` 存密文（`util/crypto` 加解密）、读取自动解密。域边界：插件问答沉淀的用户决策记忆不落此表——归独立 `backend/pluginpreference/` 模块（数据主人=用户的决策，管理面可见可删）。

## 依赖关系

- 依赖：`extension/`（扩展点加载）、插件 SDK（HostService 桥接）、settings（激活配置）、`util/crypto`（自存信息加解密）、[backup](../backup/README.md#调用方接入)（BackupProvider：安装包备份的建立/解析/删除）
- 被依赖：app.go 初始化（`LoadPlugins`）、前端插件管理页、backupGovernance（BackupReferencer：安装包备份引用集投影 `ListReferencedBackupIDs`——卸载链清空 backup_id，已卸载行不再持有引用，投影集即当前已安装版本的现役引用；悬空清列 `ClearBackupRefsByBackupIDs` 置 NULL）

## 关键设计

- **操作占位互斥（opLocks）**：`op_lock.go` 的操作占位表按插件公开 ID 记录「进行中的操作名」，是同一插件改动操作的唯一互斥点——一次只做一个改动操作（安装、升级、修复、卸载、设置信任、取消信任、跳过此构建、重新提示、运行），撞上的立即被拒（`ErrPluginOperationInProgress`，文案「该插件正在X，请等X完成后再试」）、不排队不等待。公开入口先取占位（`defer` 释放，中途 panic 也释放）、内部实现不取（`reinstallFromPath`/`install`/`installCore` 等），公开入口之间不互相调用；锁序固定为先取操作占位再进状态机锁（状态机锁内不得取占位——参与者回调期间禁止）。`WaitOperationsIdle` 等占位表清空（表清空信号唤醒、超时错误带仍在进行的操作名）供关窗等待使用。

- **安装包备份生命周期**：备份（`plugin.BackupID` 内嵌引用 backup 清单行）仅服务**当前安装版本**的重装修复（`Reinstall` 以备份文件为安装源）。换版/重装成功后直清旧备份（installCore 末尾，行内引用已指向新备份）；卸载时清空引用并直清备份（失败均留无主由治理保留期兜底）。行永不物理删（卸载仅标记）——重装复用行时 `plugin_storage` 按 ID 延续、设置不丢。第三方插件卸载/换版后重装或回退须自备安装包（bundled 不受影响：重启自动重装用捆绑 zip）。

- **生命周期状态机与激活**：`lifecycleManager`（`lifecycle_manager.go`）以 publicId 为键跟踪插件状态——未激活（不占状态表项）/激活中/运行中/停用中；互斥锁在参与者相位回调执行期间保持持有，生命周期操作全程串行，参与者实现禁止回调生命周期方法（重入死锁）。激活唯一入口 `ActivatePlugin`（`service.go`，启动期批量加载/安装/信任三条路径共用）：信任门控与必填字段校验 → 状态机读 manifest → 参与者按注册顺序正向执行 Activate 注册本域痕迹；任一相位失败即全体参与者逆序 OnStopped 统一回滚（幂等清理）并记录失败原因（下次激活成功时清除，经 `GetPluginStatus` 只读快照透出）；与该插件进行中瞬态（激活中/停用中）交错的调用被 `ErrPluginLifecycleBusy` 拒绝。设计见 `../library-squirrel-docs/plan/插件生命周期统一治理方案.md`。
- **停用与崩溃清理（参与者相位编排）**：停用=全体参与者 PrepareStop 否决检查（force=true 跳过；否决时插件保持运行）→ 按注册逆序 OnStopped 清痕迹。凡持有插件运行痕迹的模块经 `RegisterLifecycleParticipant` 注册（app.go 装配五个参与者，注册顺序即激活相位顺序：静态资源 → 前端扩展 → 进程 → 任务 → 参与度真相层〔末位，激活相位末尾登记声明集并首评〕；进程参与者起停子进程并清理作品拉取/站点浏览器/URL 监听注册表，激活相位依赖的服务与 mainHWND 就绪晚于装配、经 `*App` 惰性读取），注册表是停用清理完备性的唯一审计点——逆序清理令进程域先停、痕迹域后清。插件目录删除（`removeFiles`）独立成原子操作。组合链：卸载=停用+删文件+标记已卸载并清备份引用；重装/换版=停用+删文件+installCore+激活；取消信任=仅停用（不删文件），停用成功才落标记。操作类型（`PluginStopOp`：uninstall/update/untrust）与 force 透传给参与者分级处置——taskManager 参与者在卸载/换版/修复时否决存在运行中或排队中任务的操作（运行中=Processing/Pausing/Stopping/WaitingForInput，排队中=Waiting；已创建、已暂停与终态不计；计数经 `CountByPlugin` 读库失败时按错误拒绝停用、不按零放行）；取消信任不否决（代价由前端确认框按 `GetActiveTaskCount`〔运行中+排队中合并数〕明示后 force 强制停）——强制停用整段跳过否决检查，改调实现 `ForcedStopHook` 的任务参与者 `OnForcedStop`，按插件立即终止运行中与排队中的任务（失败原因「所属插件已取消信任」/其余强制停用「所属插件已停用」；复用停止链路、投停止命令不等应答）。**崩溃路径对称**：loader 崩溃清理摘除进程表条目后经 `SetCrashNotifier` 回调 `NotifyPluginCrashed`，状态机按注册逆序执行同一参与者 OnStopped 集合（仅运行中状态执行；不否决、不停进程）；`LoadPluginProcess` 入口对同名插件已有活跃进程条目返回 `ErrPluginAlreadyLoaded`。设计见 `../library-squirrel-docs/plan/插件热重载体系完善方案.md`。
- **初始化时序约束**：必须先 `SetEventEmitter` 再 `LoadPlugins`，否则插件事件通道不可用（详见 plugin.md）。
- **检查更新流（bundled 生产者）**：检测在 pre-Run（`InstallBundled`，仅此入口——强制分支直装会绕过参与者否决，运行期一律走 `ApplyPendingUpgrade`）；提醒=前端 mounted 拉取 `GetPendingUpgrades` 写 store，经通用菜单红点注册表在「插件」菜单按钮显示 available 数；答复当次生效（`ApplyPendingUpgrade` 走换版链热重载，插件管理页行内升级/跳过按钮 + 多选批量升级）；未打标包与拒绝标记等值时不进待办（维持静默/跳过）；非 bundled 网络检查更新留接口未实现（待办列表/DTO/handler 命名不绑死 bundled）。设计见 `../library-squirrel-docs/plan/插件检查更新方案.md`。
- **插件信任模型（最小集）**：来源追溯 + 知情同意 + 运行门控，非沙箱隔离。`LoadPlugins` → `loadInstalledPlugins` 按 trusted 门控（非真不激活）+ Restricted Mode（settings 开关，仅 bundled，来源未设置视作非 bundled）加载；`ActivatePlugin`（唯一激活入口）起始统一拦截 trusted 非真。完整设计见私有环境仓 rules/plugin.md「插件信任模型」节与 `../library-squirrel-docs/plan/插件信任模型最小集方案.md`。
