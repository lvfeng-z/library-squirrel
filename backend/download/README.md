# download 模块说明

## 一句话职责

插件下载任务的**执行面**：实现 `plugin-download` 任务类型的 ExecutionStrategy（板块组合执行、查重内移确认、多轨下载与断点续传、提交窗口替换软删与失败回滚登记），另持有作品任务领域行（work_task）仓储与板块重执行选择写行器。落盘走**暂存模式**：下载内容先写 `{workDir}/staging/download/{taskID}/` 下的 role_seq 键暂存文件（作用域创建经 task 暂存基建确保入口，目录内含 scope.json 自证描述），全部轨道写满后在提交点统一 rename 进 store/ 并建行挂载——长下载全程零 DB 副作用。

## 边界

- 与 **taskManager**：taskManager 是任务运行时**控制面**（调度/状态机/信号量），本模块是 plugin-download 的执行面——经 `taskManager.StrategyHandle` 上报终态/进度/覆盖确认/跳过，经其恢复信号分叉续传与全新执行；暂停/停止的插件 RPC 转发经 `taskManager.InterruptNotifier`。
- 与 **task**：本模块持有作品任务领域行（work_task）仓储；task 模块建树写行与树双查读行经窄接口（`WorkTaskWriter`/`WorkTaskReader`）注入本仓储消费，双向零 import（app.go 装配缝合）。暂存目录派生、暂存文件命名与作用域确保（task 模块 `DownloadStagingPath`/`StagingFileName`/`EnsureDownloadScope` 基建）同样经窄接口 `StagingPaths` 注入，维持零 import。

## 文件结构

| 文件 | 职责 |
| --- | --- |
| `strategy.go` | PluginDownloadStrategy 执行入口（按 taskId 查领域行、按恢复信号×暂存存在性分叉）+ 中断通知（转发插件 Pause/Stop RPC） |
| `session.go` | 执行会话（一次执行的状态载体：领域行快照/流集合/软暂停消费/失败终态清 pending） |
| `combo.go` | 板块组合执行 + runMode 三态派生（板块模式唯一源=领域行）+ 查重编排（WaitReplaceConfirm 挂起、决策记忆匹配） |
| `persist.go` | 执行前规划（最终路径解析+暂存写入器打开）+ 提交点序列（替换软删 → 登记 → 落位 → 事务内建行挂载 → 失败按声明撤回） |
| `staging.go` | 暂存基建：暂存写入器（文件句柄+全量 sha256 流式哈希+finalize 比对）、暂存目录枚举（role_seq 键解析+偏移推导） |
| `loop.go` | 多轨流管理与下载循环（copyLoop/handleEOF 完整性与哈希校验/软暂停信号消费/进度聚合） |
| `resume.go` | 跨重启续传（暂存枚举偏移、插件 Resume、认领配对与未认领重产；作品定位失败/暂存为空降级完整重跑） |
| `naming.go` | 落盘路径派生（SDK storepath：桶段 = 复合键 SHA256 前 2 位 hex、作品目录段 = 站点复合键单射派生、文件名恒 `{role}_{seq三位}.{ext}`；本文件组装身份输入与 `store/work/` 库内布局前缀） |
| `interfaces.go` | 对外窄接口与依赖集合（Deps；各能力接口由提供方模块实现） |
| `work_task_repository.go` | 作品任务领域行仓储（共享主键覆写守卫、板块选择写行、pending 直写 SQL） |
| `section_recorder.go` | 板块重执行选择写行器（重下载入口两步编排第一步；父请求展开到全部子成员） |

## 核心概念

- **作品信息应答契约（契约 26）**：`CreateWorkInfo` 应答是作品元数据入库的唯一来源，须含非空 `Work`、与任务一致的站点侧作品身份与非空作品名；同代插件返回违规应答时 `ValidateWorkInfoResponse`（`work_info_contract.go`）按插件错误失败收口，不改用 `Start`/`Resume` 的附带 `WorkResponse`，不保存残缺作品。
- **两阶段入库（先取流写满关流、再取信息、提交期同事务写入）**：混合模式先 `Start`/`Resume` 取流并写满校验关流，再以仍有效的任务上下文调 `CreateWorkInfo`；元数据只存本次会话内存，下载窗口不保存作品、不发入库事件、不做关联同步。纯作品信息直接取信息后经独立短事务提交并沿用 `Skip("")` 收口（条件提交标记目标终态 0，提交成功后销记记录）；纯资源不取作品信息、必须定位到已有作品。提交期作品信息、资源行、`resource_store` 挂载与 `downloadCommit.MarkCommitted` 在同一业务事务；业务事务内同时登记 `download_commit_outbox`（`work_ingested` 唯一来源），提交后 `AfterWorkInfoCommit` 只触发异步同步（作品集序等），不再另行写入库事件。
- **提交权与停止边界**：`enterCommitWindow` 在作品锁/文件锁取得、重验通过后、首次正式变更前经 `CommitGateHandle.TryAcquireCommitRight` 与停止请求用同一原子状态竞争。停止先取得执行权：撤销等待、清理本轮暂存、不写正式结果；执行面先取得提交权：随后到达的停止不生效，经既有停止应答通道返回“任务已进入提交阶段，停止未生效”，任务继续提交（成功 Finished、失败按实际错误补偿）。整树停止逐叶判定：仍可停止的叶继续停止；仅当全部可执行叶（终态叶不计）都被拒时沿用单项失败原文，部分停止不新增提示。
- **失败重试与续传目标重验**：全新执行（含失败重试、重启后重试）在 `prepareFreshExecution` 先核保护、清空本任务上一轮暂存并复查（清理失败阻止写入），取流与打开写入器前再核保护；暂停恢复跳过清理。续传在 `resolveResumeTarget` 重新查重并核对授权（确认记忆跨重启丢失时重新确认），与暂存内目标锚点比较：原替换目标已删除/变化时报错失败，不自动改为新建，也不降级整轮重跑。打开暂存写入器前核执行保护与路径保护。
- **执行入口分叉**：按 taskId 查 work_task 行（缺失即失败收口）→ 恢复信号（`handle.ResumeRequested()`，控制面按执行前实时状态==Paused 置位）且暂存目录有轨道文件时走跨重启续传（暂存枚举推导偏移），其余走板块组合（重走查重/板块选择/替换链）。旧模式暂停任务（有未完成行无暂存锚）自动降级全新重下。
- **暂存模式**：执行前为全部 specs 解析最终路径（最终名前置解析，暂存文件名按 role_seq 三位零填充键——续传定位与清扫不依赖元数据重解析，与最终名解耦）。下载循环写暂存（流写入器带全量 sha256 边写边算），失败轨暂存保留（诊断可见、重试重下覆盖）。
- **板块模式三态**（runMode）：`None`=仅作品信息（不拉资源、经 Skip 收口不产生终态）/`All`=全量（roles 取插件 universe，空=插件自决）/`Selected`=用户子集；从领域行 `StoreRoles`（NULL→All、空串→None、非空→Selected）+ `IncludeWorkInfo` 派生，每执行查行（板块模式唯一源）。
- **查重内移**：含资源板块时执行内判定重复——命中冲突先核对确认决策记忆的授权覆盖（阶段4：授权记忆=明确同意的作品身份+冲突板块集合，板块维度比较；已授权板块的代次变化/收窄沿用原决策不重复弹窗），未授权的新增冲突经 `WaitReplaceConfirm` 挂起等待用户整体答复（载荷仅携带未授权板块；答复对当轮集合并集累积只增不减）；跳过答复经 `Skip` 上报回执行前状态。
- **替换链（坍缩到提交窗口）**：含资源板块在已有作品上重执行即替换——软删所选板块旧 store 并登记受害者清单发生在提交点序列首步（全部暂存写满、提交开始才触碰旧 store；腾空 rename 目标：已完成行移文件入 backup、未完成行废弃文件）。下载窗口零软删零登记——失败/暂停/停止于下载时旧 store 一动不动、暂存保留，无回滚需求。提交序列失败时经 Fail 上报由控制面 setFailed 单点按清单复活受害者（同一调用栈同步触发）；成功则 Finish 清登记（软删行进入被替换终态）。恢复会话在作品定位后置替换位（暂停期间软删未发生，提交点补位软删）。会话失败收口只负责关闭流写入句柄释放文件锁，复活动作全部收在控制面单点。
- **提交点**（全部暂存写满后单点，不随执行 ctx 中断）：取得提交权后先 `Register` 本轮待提交记录（执行编号来自 `StrategyHandle.ExecutionID()`）→ 替换软删（旧文件移动前 `AttachBackupOperations` 持久关联预分配备份操作标识）→ `PrepareIngest`（每文件一行独立事务立即提交；处置声明判据=该轨可续传标记）→ 新文件落位前 `AttachIngestIntents` → `PlaceIngest` → 单业务事务：混合模式事务内保存作品信息（`WorkInfoTx.SaveWorkInfoTx`，仅本次解析 ID）+ 逐文件 `CommitIngest` + Resource Save + resource_store 挂载 + `MarkCommitted`（任务/执行编号/pending 条件更新，命中一行才提交，否则整体回滚）+ `work_ingested` outbox 登记（同事务）→ 事务成功后 `PublishOutbox` 投递与异步同步 → `markResourceComplete` → 暂存目录回收。提交失败经 `abortIngested` 按声明撤回，控制面 setFailed 触发替换复原，补偿完成后 `DiscardPendingAfterCompensation` 销记 pending 记录；撤回失败的登记行保留由启动恢复收口。提交成功后、终态写入前崩溃时，`RecoverStartup` 补写终态并补做完整度重算。
- **提交窗保护（阶段4 K，决策6/计划 §4；阶段5 连续覆盖）**：`commitAndFinish` 进入受保护提交窗口——先取**作品互斥**（`WorkLockKey` 站点复合键；冲突时经控制面提交窗等待：登记等待资格→释放执行槽位转「等待中」→锁可用事件驱动唤醒，等待不占并发额度，提交与补偿全程持槽）→ **锁内重验**（重新查重+待恢复操作核验；查重/查询错误可判定失败，不误当无冲突覆写；作品已删除受控失败不以已删 ID 挂载；新增未授权冲突释放锁经既有确认机制展示，替换答复与下载前查重路径同权回填会话替换位（workId=冲突作品、isReplace=true）后重新取锁再次重验——不回填时窗口授权的替换按新建链路落位，被同路径占用核查以「跨作品同路径越权」拒绝〔replace-reverify4 缺口修复〕；二次跳过按决策3清理本任务暂存并核对、回执行前状态、资源/挂载/备份零变更）→ **文件互斥**（目标路径+受害者路径，`FileLockKey`）在重验通过后、软删之前整体取得——受害者文件互斥连续覆盖「预读→软删→落位→建行→挂载→撤回复活」全窗口，消除软删链自取自放的空窗（软删经持锁原语衔接不重复取锁，锁不可重入）→ 提交序列 → 成功收口或失败补偿完成后释放。窗口全程不随暂停/停止中断；恢复链（resume）共用同一提交点，恢复下载补查重由此闭合。
- **完整性哈希**：spec 声明 `ExpectedSha256` 时暂存写满后比对，不符任务 Fail「资源完整性校验失败（role）：来源声明的哈希与下载内容不符」+暂存保留；未声明跳过。实测哈希恒边写边算，提交点建行落 `actual_sha256` 列（双列语义：expected=来源声明、actual=实测）。
- **阶段6 终验故障注入点（`fault_inject.go`，修订 R1，仅测试用）**：环境变量 `LIBSQ_TEST_FAULT=crash_after_commit` 时，`commitAndFinish` 在业务事务提交成功后、任务收尾/终态发布（完整度重算+Finish）之前 `os.Exit(70)` 真实终止进程——kp3（事务提交后强杀）语义的确定性屏障，替代不可复现的真实时序窗口轮询。未设置该环境变量时代码路径零行为差异；生产运行不得设置。阶段4 实机用该点验证：重启恢复补写终态、销记、只一条入库事件、文件完整、`resource_complete` 重算到位。
- **阶段4 验收补齐强杀点（`fault_inject.go`，同名同约定，仅测试用）**：`LIBSQ_TEST_FAULT=crash_after_old_moved`（替换场景旧文件移走〔软删+备份移动〕成功后、入库意图登记前，仅替换路径命中）与 `LIBSQ_TEST_FAULT=crash_after_placed`（新文件落位 `PlaceIngest` 成功后、业务事务开启前——入库意图行仍在，崩溃后可按声明撤回）。二者同为 `os.Exit(70)` 真实终止，未设置环境变量零行为差异；供 A9/A10「旧文件移走后/新文件落位后」逐点强杀实机。
- **续传（暂存锚）**：暂停/崩溃后恢复——枚举暂存 role_seq 键文件 stat 得各轨偏移（文件名扩展名段随条目携带）→ Resume RPC StreamOffsets 全量下发 → 返回 spec 按角色配对暂存轨队列消费全局 seq，认领轨把暂存文件名所载扩展名回填 `spec.Format`（认领轨命名真源=磁盘——恢复轮当次响应不复现创建期声明，如 416 转译空 Header 得空 Format；无扩展名形态回填空串一致命名）；认领的 downloaded 轨按偏移续接（`spec.ResumeWriteOffset` 插件指定优先，前缀读入哈希器保证跨会话实测哈希一致；暂存残留超声明大小截断重下；续传打开失败降级整轨全新写并记 Warn 日志含原因与目标名），未认领轨（derived 一次性产物未完成须整轨重产等）经 Start(role) 整轨重产（当次声明即新命名）。同一 (role,seq) 键多文件并存（不同扩展名）按字节数最多者择取、字节数并列丢弃该键走全新写，处置均记日志。任务所属作品按领域复合键 (site, site_work_id) 定位（暂存模式暂停任务无 pending/资源行）。
- **软暂停**：控制面进入软暂停时 close 广播通道，copyLoop 完成当前在途读取并落盘后收尾退出（磁盘落点对齐真实中断点，供 Range 续传）；排空超时（控制面 2s 兜底）强制取消退化为有损暂停。

- **提交后可靠事件与补偿销记（阶段3补全）**：作品入库事件在业务事务内 `EnqueueOutbox`（稳定事件键 `executionID:work_ingested:workID`），提交成功后 `PublishOutbox` 才投递，失败保留待发项、启动重放，接收端 `journal.AppendOnce` 同事务唯一键去重。提交失败时 `failCommitAndDiscard` 读 `TerminalRollbackReporter.TerminalRollbackError` 与会话 `ingestAbortErr`：撤回或替换复原任一步失败即保留 pending 记录（不销记），启动恢复重试补偿。事务报错后 `recheckCommittedAfterTxError` 以不带事务的新查询复核（committed 按记录继续成功；复核失败则 `Skip` 交回、不撤回文件、不销记记录）。暂存清理失败经 `cleanupStagingDir` → `EnqueueStagingCleanup` 持久凭据，启动 `RetryStagingCleanups` 幂等重试。
## 依赖关系

- 依赖（`Deps`，接口由本模块定义、提供方实现、app.go 装配）：插件执行器工厂（plugin 扩展桥）、作品信息保存/作品复合键定位（work）、资源保存/关联写入/完整度重算（resource）、查重判定（duplicate）、站点键解析（site，查重输入键与目录段派生共用）、提交点入库事务（persistentStore StoreIngestor）、替换链能力（resource）、工作目录（settings）、事务执行器、pending 直写、任务核心行查询（task）、暂存目录派生（task 基建适配）
- 被依赖：taskManager（plugin-download 执行面策略注册 + 重下载板块写行 `SectionRecorder` + 活跃插件计数投影 + work 删除链 pending 清理）、task（建树写行/树双查读行窄接口消费本模块仓储）

## 关键设计

- **无跨执行可变状态**：策略对象无状态，每次 Execute 自建执行会话（领域行快照/流集合/决策位随会话生灭）。
- **多 store 身份**：同 role 内 `store_seq` 唯一定位 store（落盘文件名键/暂存文件名键/续传配对同维度）；resume 的 specs 是未完成子集，全局 seq 从暂存枚举（或全新执行的 specs 全集序）推导，不按 specs 内重计（防部分完成时错位覆盖）。文件名恒带 role_seq 段（单 store 资源不省略），派生规则见 `doc/store-naming-convention.md`。
- **失败终态清 pending**：失败任务不续传（残留 pending 在作品/资源被外部删除或还原后指向失效对象），Fail 上报前清理；暂停保留 pending 供恢复续传定位。

### 实机测试屏障

`LIBSQ_TEST_PRECOMMIT_BARRIER` 指向包含目标任务 ID 的文件。目标任务下载完成后、获取作品锁前写入 `.reached` 并等待 `.release` 文件。`LIBSQ_TEST_LOCK_BARRIER` 的 `.target` 文件可限定持锁屏障的任务，`.reached` 记录实际到达的任务 ID。`LIBSQ_TEST_COMMIT_RIGHT_BARRIER` 在提交权已取得（`claimCommitRight` 成功）、首次正式变更前轮询等待该文件出现并写 `.reached`，用于验证提交权取得后停止被拒原文且任务继续提交。三者仅用于隔离测试，生产运行保持未设置。
