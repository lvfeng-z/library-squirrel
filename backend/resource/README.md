# resource 模块说明

## 一句话职责

Resource 实体管理与资源编排：一份 Resource 关联一个作品，通过 `resource_store` 关联表挂载多个 typed store（image/thumbnail/videoTrack/videoMain/...）；并提供音视频合并编排（MergeService，overwrite 原轨道置换前置带分享拉取作品锁守卫）与替换链能力（ReplacementService——替换前置软删、失败回滚复活，前置带分享拉取作品锁守卫）。

## 边界

- 与 **persistentStore**：persistentStore 管具体文件与 `persistent_store` 记录；resource 通过 `resource_store` 关联表引用 store（1 Resource 挂 N typed store）。合并编排经暂存作用域产出产物，persistentStore 承接入库事务（StoreIngestor 四调用：登记→落位→事务内建行）与行管理。
- 与 **work**：work 是作品实体与编排；resource 是作品下的资源映射，work 通过 ResourceUpdater 接口操作 resource。
- 与 **merge**：merge 包提供纯合并能力（`FFmpegMuxer.MergeRemux`）；本模块 MergeService 注入它做音视频合并编排，merge 不感知 store（MODULE_BOUNDARY_PURITY）。
- 与 **backup**：替换链失败回滚经 `ReplaceBackupRestorer`（backup.Service 实现）把软删受害者的文件从 backup 还原回 store/ 并清理备份记录。

## 对外接口（Handler）

| 方法 | 作用 |
| --- | --- |
| `Save(resource)` | 保存资源 |
| `Update(resource)` | 更新资源 |
| `DeleteByWorkId(workId)` | 按作品ID删除所有资源 |
| `GetById(id)` | 按ID查询 |
| `ListByWorkId(workId)` | 查询作品关联的资源列表 |
| `MergeResource(resourceId)` | 异步启动合并（立即返回，进度与结果经 merge-events 事件推送） |
| `MergeCancel(resourceId)` | 取消指定 Resource 的进行中合并（无则 no-op） |
| `RecomputeResourceComplete(resourceId)` | 完整度共享重算（活行 store 角色计数→三态持久化；下载完成/合并/回收站复原置换三方共用，读路径不抛错） |

## 核心概念

- **Resource 实体字段**：`WorkID` / `TaskID`（所属作品 / 产生它的任务）、`ResourceComplete`（完整度三态：0=未校验/1=完整/2=不完整，`sql.NullInt64`）、`SuggestName`（建议文件名）。Resource 不直接持有 store 外键。
- **resource_store 关联表**：1 Resource 挂 N typed store，每行含 `StoreType`（业务角色）、`Generation`（生成方式：downloaded 可续传 / derived 一次性）、`StoreID`（→ persistent_store）、`StoreSeq`（同 role 内 store 序号，路径消歧与续传身份化用）；作品软删除期间关联行原地保留（复原零重建），彻底删除时随级联物理清理（`DeleteByResourceIds`）。**关联保留形态**：store 行软删（替换/merge 残留、外部裁决失效）时其关联行保留——每挂载键 (resource_id, store_type, store_seq) 呈「活行 0..1 + 死行 0..N（按 deleted_at 代次）」；本模块消费面（GetByType/CountAliveTypesByResourceId/DeleteByResourceIdAndTypes）与 DTO 组装（NewResourceFullDTO 经 storeMap 命中过滤）均按行活性过滤。
- **StoreType 开放枚举**（`entity/resource_store.go`，别名 SDK contract 包）：`image`（主资源）、`document`（图文文档）、`thumbnail`（缩略图）、`videoTrack`（视频轨）、`audioTrack`（分离流或外挂音轨，可存多条）、`videoMain`（视频可播放主体：本地封装原文件或分离流合并产物）、`audioMain`（音频可播放主体）。新增类型只加常量、不改表结构；backup/restore/软删按 store 集合遍历，对新类型透明（videoMain 自动被覆盖，零改）。

## 合并编排（MergeService）

音视频合并的业务编排层。合并**异步执行**（不阻塞 IPC），进度与结果经独立 `merge-events` 事件推送（不进 taskManager 控制面，阶段1 止血设计）。设计详见 `../library-squirrel-docs/plan/merge-business.md`（同步期）与 `../library-squirrel-docs/plan/merge-async-stage1.md`（异步化）。

- **异步执行**：`MergeResource` 同步做前置校验（ffmpeg 可用 / 工作目录已配置 / 已存在 videoMain 幂等 / 缺轨 fail-fast / in-flight 守卫），通过则注册 in-flight job（detached ctx，脱离 IPC handler ctx，handler 返回后合并仍跑）并在独立 goroutine 跑合并，立即返回。in-flight 注册表（resourceId→job）防并发叠加 + 作 cancel 锚点。
- **流程**（goroutine 内）：确认资源缺少 videoMain 且只有一条 audioTrack，取 videoTrack/audioTrack store → 经 staging 能力包建产物暂存作用域 `staging/merge/{铸造键}/`（内容形态 merge-out）→ 调 `merge.FFmpegMuxer.MergeRemux` 写作用域内产物文件（带进度回调）→ 入库事务提交点：`PrepareIngest` 登记意图（合并产物为 derived 一次性产物，可整轨重产，撤回处置恒声明**丢弃**）→ `PlaceIngest` 落位（产物路径与文件名经 SDK storepath 派生，与下载侧同口径 `store/work/{桶段}/{作品目录}/videoMain_000.{ext}`——桶段与作品目录按 resource→work→site 反查站点复合键；同卷 rename，操作抑制内置）→ 事务内 `CommitIngest` 建 PersistentStore(videoMain) 行（与删登记行同生共死）+ 挂 `resource_store`。落位/事务失败按登记声明撤回（撤回失败仅记日志，登记行留启动恢复收口）；流程退出显式回收暂存作用域，崩溃/中断残留由启动清扫按 merge 根「一律回收」策略兜底。
- **进度与完成**：ffmpeg stderr 的 `-progress` 输出解析为百分比，经 `MergeEventEmitter.PushProgress` 推前端；终态（成功 mergedStoreId / 失败 errMsg）经 `PushComplete` 推送。前端 useMergeProgress 组合式消费（complete 为权威终态，忽略迟到 progress 防乱序闪烁）。
- **取消**：`MergeCancel` 调 job 的 ctx.cancel，杀 ffmpeg 子进程（`exec.CommandContext`）；取消在 MergeRemux 阶段生效，落盘/overwrite 仅成功路径执行，故不误删原轨。
- **mergeStrategy**（settings.MergeSettings）：`keep`（默认，新建 videoMain 保留原轨道）/ `overwrite`（新建 videoMain、原轨道 store+文件转入回收站——经 `DeleteWithBackup` 软删带备份，可经回收站文件条目复原置换回滚，TTL 到期自动清理）。overwrite 置换前置带作品锁守卫：原轨道所属作品正被分享拉取持有时拒绝置换（返回 `shareLock.ErrWorkLocked`，产物已挂载保留、原轨道不动；资源反查异常时告警放行的软防护）。
- **依赖注入**（接口隔离）：`Merger`（merge.FFmpegMuxer）、`StoreOps`（persistentStore.Service，store 行查询/绝对路径原语/overwrite 软删 DeleteWithBackup）、`StoreIngestor`（persistentStore.Service，入库事务四调用——提交点建行）、`MergeWorkReader`（work.Service——产物目录名派生反查作品站点复合键）、`MergeSiteReader`（site.Service——siteId→site_key 反查）、`MergeSettingsReader`（settings.Service）、`MergeWorkDirProvider`（settings.Service——暂存作用域与最终落位的根目录）、`Transactor`（dbTransactorAdapter）、`ResourceRecomputer`（resource.Service 完整度共享重算）、`MergeEventEmitter`（wailsMergeEmitter，闭包延迟读 Wails emitter，app.go 注入）、`MergeWorkLockChecker`（shareLock.ShareLockRegistry——overwrite 原轨道置换前置作品锁守卫）。ffmpeg 缺失时 merger=nil，调用返回 `ErrMergeUnavailable`。
- **事务**：建 PersistentStore 行（`CommitIngest`，与删入库登记行同事务）与挂 resource_store 同一调用方事务（dbTransactorAdapter，tx 入 ctx，BaseRepository 经 dbFromCtx 感知）；失败时行与登记行删除一并回滚（登记行保留），已落位的产物文件由撤回按丢弃声明清除。

## 替换链能力（ReplacementService）

替换链的通用能力（输入 `(workId, roles)` 纯领域参数，不感知任务语义），自 taskManager 抽入本模块，插件任务与 share-receive 两发起方复用。实现于 `replacement.go`，对外接口 `ReplaceStoreOps`。文件还原与清单删除的契约见[备份调用说明](../backup/README.md#调用方接入)。

- **`SoftDeleteWorkStoreRoles(ctx, workId, roles)`**：替换前置软删——软删作品下**指定角色集合**的活行 store（roles 为显式集合，**空集=不软删任何行**；「空选择=全量板块」的展开归发起方——taskManager 展开为 store_type 封闭枚举全集后传入，能力不承接该语义），已完成行走 `DeleteWithBackup`（移文件入 backup 并写行内 backup_id）、未完成行废弃文件软删（partial 无复原价值）、历史残留死行跳过；返回被软删行清单 `[]StoreRef`（供回滚登记）。`resource_store` 关联不摘——软删行经挂载链可联作品、随作品级联净化，失败回滚复活即挂载回位。前置作品锁守卫：软删会移走作品的活行 store 文件，作品正被分享拉取持有时在途拉取会读到源文件消失，拒绝执行并返回 `shareLock.ErrWorkLocked`（上层透传，用户知情强制解锁后重试本操作）。
- **`RestoreReplacedStores(ctx, scope RestoreScope)`**：失败回滚复活——先按 `DiscardStoreIDs` 物理丢弃替换执行期新建的 store 行（行+文件+关联，发起方在创建/续接行时登记；释放旧代 file_path，受害者清单内的行不参与丢弃——按受害者处置复活），再按备份清单 ID 还原文件、批量复活行并清掉备份引用、删除已还原的备份，最后重算 victim 所属资源完整度。清单来源两途（`RestoreScope`）：`WorkID` 数据驱动派生（按挂载键同键最新死代圈定，软删行即持久还原点；Roles 同为显式集合，空集=无 victim）/ `Victims` 显式清单（策略任务，执行器软删成功后登记的多作品清单）；`WorkID` 途带作品活性守卫（作品已软删则回滚让位）。
- **派生函数**：`deriveReplaceVictims`/`replaceVictimKey`（同键最新死代圈定，活行残留的键跳过——复活会撞部分唯一索引）随迁本模块。
- **依赖注入**（接口隔离）：`ReplaceResourceLister`/`ResourceRecomputer`（resource.Service）、`ReplaceResourceStoreLister`/`ReplaceAssocRemover`（ResourceStoreRepository）、`ReplaceStoreRowReader`/`ReplaceStoreDeleter`/`ReplaceRowHardDeleter`（persistentStore.Service）、`ReplaceBackupRestorer`（backup.Service）、`ReplaceWorkLivenessReader`（work.Service）、`ReplaceWorkDirProvider`（settings.Service）、`ReplaceWorkLockChecker`（shareLock.ShareLockRegistry——前置作品锁守卫）。

## 依赖关系

- 依赖（MergeService）：**merge**（Merger）、**staging**（产物暂存作用域创建/回收）、**persistentStore**（StoreOps + StoreIngestor）、**work**（MergeWorkReader）、**site**（MergeSiteReader）、**settings**（MergeSettingsReader + MergeWorkDirProvider）、database（Transactor）、Wails 事件管道（MergeEventEmitter，经闭包延迟读取，merge-events topic）、**shareLock**（MergeWorkLockChecker——overwrite 原轨道置换前置作品锁守卫）
- 依赖（ReplacementService）：**shareLock**（ReplaceWorkLockChecker——替换前置作品锁守卫；其余依赖见「替换链能力」节）
- 被依赖：**work**（ResourceUpdater）、**task**（任务产出资源）、**taskManager**（`ListStoreTypeSetsByWorkIds`——覆盖确认行级判定查已有作品**活行** store 角色集合，软删残留代不算；`RecomputeResourceComplete`——完整度共享重算；`ReplaceStoreOps`——替换链能力，前置软删/失败回滚复活）、**recycleBin**（`RecomputeResourceComplete`——复原置换后重算）、**merge**（由本模块 MergeService 编排）

## 关键设计

- **合并的模块边界**：merge 包输入输出均为文件路径，不感知 store/work；产物路径派生（`store/work/{桶段}/{作品目录}/videoMain_000.{ext}`）、暂存作用域编排与同卷 rename 落位归发起方本模块（路径派生经 SDK storepath 与下载侧同口径），persistentStore 只承接建行与行管理。
- **合并互斥窗口与源复核（联合治理方案阶段5）**：`runMerge` 在产物路径派生后取得 作品复合键+产物目标路径+原轨源路径 的整体互斥（共享 `resourceMutation.Mutex` 单例，`SetMutationProtection` 装配），覆盖「登记→落位→事务建行挂载→overwrite 原轨软删」全程；锁内复核当前源轨（行被并发软删/置换/路径变更即中止提交——§3.4「产物准备后复核当前源资源」闭合）。overwrite 原轨软删在互斥内走持锁凭据（`MergeLockedStoreOps.DeleteWithBackupSourceLocked`）。互斥未装配（nil）退化无互斥链（仅限测试）。

> 历史 `Enabled` 字段已移除（无激活/禁用 UI，恒为 true，过滤冗余）；`GetEnabledByWorkId` 已删，改用 `ListByWorkId`。
