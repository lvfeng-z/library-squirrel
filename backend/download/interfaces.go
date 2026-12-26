package download

// 插件下载执行面对外窄接口与依赖集合：接口由本模块（消费方）定义、提供方模块实现、
// app.go 装配注入。作品任务领域行仓储（本包内）与各能力提供方均经此契约进入执行面。

import (
	"context"
	"database/sql"

	"github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/downloadCommit"
	"github.com/library-squirrel/backend/duplicate"
	"github.com/library-squirrel/backend/persistentStore"
	"github.com/library-squirrel/backend/resource"

	sdkdto "github.com/lvfeng-z/library-squirrel-sdk/dto"
)

// PluginExecutor 插件任务执行器（插件扩展桥实现）：经 gRPC 调用插件的任务处理 RPC
type PluginExecutor interface {
	// CreateWorkInfo 创建作品信息（核心行 + 作品任务领域行两参；插件身份在领域行）
	CreateWorkInfo(ctx context.Context, task *entity.Task, workTask *entity.WorkTask) (*sdkdto.WorkResponse, error)

	// Start 开始任务，按 storeRoles 选择性返回 StoreSpec 流集合(含 downloaded 与 derived)、WorkResponse 或错误
	// 调用方负责关闭各 StoreSpec.ReadCloser
	Start(ctx context.Context, task *entity.Task, workTask *entity.WorkTask, storeRoles []string) ([]*sdkdto.StoreSpec, *sdkdto.WorkResponse, error)

	// Pause 暂停任务（任务级，广播到全部 stream）
	Pause(ctx context.Context, param *sdkdto.TaskResParam) error

	// Stop 停止任务（任务级）
	Stop(ctx context.Context, param *sdkdto.TaskResParam) error

	// Resume 恢复任务:按 StreamOffsets 续传，返回新的 StoreSpec 流集合
	Resume(ctx context.Context, param *sdkdto.TaskResumeParam) ([]*sdkdto.StoreSpec, *sdkdto.WorkResponse, error)
}

// PluginExecFactory 插件任务执行器获取：按插件公开 ID 取该插件的下载执行器（插件扩展桥实现）
type PluginExecFactory interface {
	Executor(pluginPublicId string) (PluginExecutor, error)
}

// WorkInfoSaver 作品完整信息保存接口
type WorkInfoSaver interface {
	SaveWorkInfo(ctx context.Context, task *entity.Task, workTask *entity.WorkTask, workResp *sdkdto.WorkResponse) (int64, error)
}

// WorkInfoTx 作品信息的事务内保存与提交后副作用（由 work.Service 实现，装配层适配注入）。
// SaveWorkInfoTx 只在调用方业务事务内写入（不开新事务、不发事件/异步同步）；提交后副作用
// 仅在业务事务成功提交后由调用方调用 AfterWorkInfoCommit。
type WorkInfoTx interface {
	SaveWorkInfoTx(ctx context.Context, task *entity.Task, workTask *entity.WorkTask, workResp *sdkdto.WorkResponse) (int64, error)
	AfterWorkInfoCommit(workTask *entity.WorkTask, workResp *sdkdto.WorkResponse, workID int64)
}

// CommitRecorder 下载提交记录数据面（由 downloadCommit.Service 实现）：取得提交权后、首次
// 正式变更前 Register；旧文件移动前 AttachBackupOperations；新文件落位前 AttachIngestIntents；
// 业务事务内 MarkCommitted（条件失效整体回滚）；执行入口/文件路径的保护判定。
type CommitRecorder interface {
	Register(ctx context.Context, p downloadCommit.RegisterParams) (*entity.DownloadCommitJournal, error)
	AttachBackupOperations(ctx context.Context, taskID int64, executionID string, opIDs []string, protectPaths []string) error
	AttachIngestIntents(ctx context.Context, taskID int64, executionID string, intentIDs []int64, protectPaths []string) error
	MarkCommitted(ctx context.Context, p downloadCommit.CommitParams) error
	CheckExecutionAllowed(ctx context.Context, taskID int64) error
	CheckPathsAllowed(ctx context.Context, relPaths ...string) error
	Inspect(ctx context.Context, taskID int64, executionID string) (*entity.DownloadCommitJournal, error)
	DiscardPendingAfterCompensation(ctx context.Context, taskID int64, executionID string) error
	CloseCommittedWithoutTerminal(ctx context.Context, taskID int64, executionID string) error
	// EnqueueOutbox 在业务事务内登记提交后待发事件（稳定事件键唯一）
	EnqueueOutbox(ctx context.Context, p downloadCommit.OutboxParams) error
	// PublishOutbox 投递待发事件（接收端同事务唯一键去重；失败保留待发项待启动重放）
	PublishOutbox(ctx context.Context) downloadCommit.OutboxReport
	// EnqueueStagingCleanup 暂存清理失败时登记持久清理凭据（恢复启动幂等重试）
	EnqueueStagingCleanup(ctx context.Context, taskID int64, stagingRel, cause string) error
}

// ResourceSaver 资源保存接口
type ResourceSaver interface {
	Save(ctx context.Context, resource *entity.Resource) (int64, error)
	Updates(ctx context.Context, resource *entity.Resource) error
}

// WorkDirProvider 工作目录提供者接口
type WorkDirProvider interface {
	GetWorkDir() string
}

// SiteKeyResolver 站点 ID → 站点行批量查询（由 site.Service 实现）。两个消费方：查重输入键
// 形态统一（插件任务侧把 task.SiteID 反查站点键，与 share-receive/zip 导入的 manifest 域键对齐）
// 与落盘目录派生（resolveStoreDir 取 siteKey 组装作品目录名）
type SiteKeyResolver interface {
	ListByIds(ctx context.Context, ids []int64) ([]*entity.Site, error)
}

// ResourceReader 资源查询接口（查找已有作品的资源文件）
type ResourceReader interface {
	// ListByWorkId 查询作品关联的资源
	ListByWorkId(ctx context.Context, workId int64) ([]*entity.Resource, error)
	// GetById 根据 ID 获取资源
	GetById(ctx context.Context, id int64) (*entity.Resource, error)
}

// ResourceRecomputer 资源完整度重算（由 resource.Service 实现；活行 store 角色计数，
// 关联保留形态下软删行关联不计入）
type ResourceRecomputer interface {
	RecomputeResourceComplete(ctx context.Context, resourceId int64)
}

// StoreIngestor 提交点入库事务能力（由 persistentStore.Service 实现）：登记（PrepareIngest，
// 撤回处置声明必填、由调用方按轨声明）→ 落位（PlaceIngest，暂存同卷 rename 到最终路径，
// 操作抑制登记内置其中）→ 调用方业务事务内建行并删登记行（CommitIngest）→ 失败按声明撤回
// （AbortIngest）。调用方自持业务事务，编排归发起方
type StoreIngestor interface {
	// PrepareIngest 登记入库意图：每文件一行独立事务立即提交，返回登记行 ID 清单（与入参
	// 顺序一致）。IngestItem 处置声明必填（该轨能否续传、是否可重产只有调用方知道），
	// 路径均 relPath 域正斜杠
	PrepareIngest(ctx context.Context, items []persistentStore.IngestItem) ([]int64, error)
	// PlaceIngest 落位：逐登记行把文件从暂存位置同卷 rename 到最终路径；任一失败即中止，
	// 已落位文件不动，由调用方决定撤回或重试
	PlaceIngest(ctx context.Context, intentIds []int64) error
	// CommitIngest 在调用方业务事务内（ctx 携带事务）建完整 persistent_store 行并删该文件的
	// 登记行——两动作同生共死，事务回滚则一并撤销。expectedSha/actualSha 为来源声明与暂存
	// 写入流实测的 SHA256（sql.NullString，无效态=未声明/未算）。返回行 ID 供 resource_store 挂载
	CommitIngest(ctx context.Context, intentId int64, relPath string, fileName string, expectedSha, actualSha sql.NullString) (int64, error)
	// AbortIngest 按各行登记时声明的处置撤回（退回暂存/丢弃文件）并删登记行，幂等；未落位的
	// 登记行仅收口登记
	AbortIngest(ctx context.Context, intentIds []int64) error
	// GetByFilePath 按最终落位路径查活行记录（nil=无活行占用）——提交窗的跨作品同路径
	// 占用识别面（计划 §4.2：相同路径不同作品按真实占用拒绝越权覆盖）
	GetByFilePath(ctx context.Context, filePath string) (*entity.PersistentStore, error)
}

// WorkLocator 续传会话定位任务所属作品（由 work.Service 实现）：暂存模式下暂停任务零 DB
// 足迹（资源行在提交点才建），恢复时按领域复合键 (site, site_work_id) 从 work_task 行回填 workId
type WorkLocator interface {
	GetBySiteAndSiteWorkID(ctx context.Context, siteId int64, siteWorkId string) (*entity.Work, error)
}

// StagingPaths 暂存目录派生与暂存文件命名（task 模块暂存基建提供、装配层适配注入——
// download 与 task 双向零 import，经窄接口缝合，先例同 WorkTaskWriter/Reader）
type StagingPaths interface {
	// StagingPath 任务暂存目录绝对路径（absPath 域，仅供 os.* 调用点现场消费）
	StagingPath(workDir string, taskID int64) string
	// StagingFileName 暂存文件名（role_seq 三位零填充键，保留扩展名）
	StagingFileName(role string, storeSeq int, ext string) string
	// EnsureStagingScope 确保任务暂存作用域存在：不存在则经暂存能力包原子入口创建（目录内写
	// 自证描述），已存在（暂停/崩溃后恢复的续传场景）复用；返回目录绝对路径（absPath 域）
	EnsureStagingScope(ctx context.Context, workDir string, taskID int64) (string, error)
}

// ResourceStoreWriter resource_store 关联写入接口(saveResource 多 store 挂载)
type ResourceStoreWriter interface {
	CreateBatch(ctx context.Context, stores []*entity.ResourceStore) error
	// DeleteByResourceIdAndTypes 删除指定 Resource 下、store_type 属于给定集合且指向活行 store 的关联
	DeleteByResourceIdAndTypes(ctx context.Context, resourceId int64, storeTypes []string) error
}

// Transactor 事务执行器接口
type Transactor interface {
	ExecInTransaction(ctx context.Context, fn func(ctx context.Context) error) error
}

// CommitLockGuard 提交窗互斥持有凭据（Release 幂等）
type CommitLockGuard interface {
	Release()
}

// CommitLocks 提交窗资源变更互斥（阶段4 K，决策6/计划 §3.2）：进程内共享单例（app.go
// 装配，与 backup/persistentStore 软删链同一实例）的窄消费面。接口由本模块定义、装配层
// 适配注入。锁等待期间不持数据库连接（database.md 事务连接约束）
type CommitLocks interface {
	// TryAcquire 非阻塞尝试取得键集完整互斥（键集经 resourceMutation.FileLockKey/
	// WorkLockKey 构造、NormalizeKeys 规范化排序去重）；成功返回凭据，失败返回 nil
	TryAcquire(keys ...string) (CommitLockGuard, bool)
	// Acquire 阻塞取得键集完整互斥（提交序列内的文件锁阶段用 Background——提交开始后
	// 不随暂停/停止中断）；ctx 取消返回错误
	Acquire(ctx context.Context, keys ...string) (CommitLockGuard, error)
}

// PendingMutationReader 未收口资源变更操作记录查询（阶段4 §4.2「待恢复操作」重验——自决
// 项「失败恢复尚未完成的资源暂缓后续修改」）。接口由本模块定义、装配层适配
// resourceMutation journal 注入
type PendingMutationReader interface {
	// HasPendingMutationForPaths 查询是否有未收口操作记录声明拥有给定 relPath 集中的路径
	// （受害者文件路径交 intersect 即命中）；真实查询错误传播（不误判为无）
	HasPendingMutationForPaths(ctx context.Context, relPaths []string) (bool, error)
}

// TaskCoreReader 任务核心控制行查询（由 task 模块仓储实现，装配层注入）：
// 中断通知转发插件 Pause/Stop RPC 时组装 TaskResParam 需要核心行载荷
type TaskCoreReader interface {
	GetById(ctx context.Context, id int64) (*entity.Task, error)
}

// WorkTaskStore 作品任务领域行读取（执行入口按 taskId 查行、续传判定与中断通知组装）。
// 由本包仓储实现，装配层注入
type WorkTaskStore interface {
	// GetById 按共享主键（=所属任务 id）查询领域行
	GetById(ctx context.Context, id int64) (*entity.WorkTask, error)
}

// Deps 插件下载执行面的依赖集合：作品任务领域行仓储（本包内）+ 各能力接口
// （接口由本模块定义、提供方模块实现、app.go 装配注入）
type Deps struct {
	// WorkTasks 作品任务领域行读取（执行入口按 taskId 查行/续传判定/板块模式派生源）
	WorkTasks           WorkTaskStore
	PluginExecFactory   PluginExecFactory          // 插件任务执行器获取
	WorkInfoSaver       WorkInfoSaver              // 作品完整信息保存
	WorkLocator         WorkLocator                // 续传会话按 (site, site_work_id) 定位任务所属作品
	ResourceSaver       ResourceSaver              // 资源保存
	WorkDirProvider     WorkDirProvider            // 工作目录
	DuplicateChecker    duplicate.DuplicateChecker // 作品查重判定能力
	SiteKeyResolver     SiteKeyResolver            // 站点 ID → 站点键（查重输入键形态统一 + 落盘目录派生 resolveStoreDir）
	ResourceReader      ResourceReader             // 已有作品资源查询
	ReplaceStoreOps     resource.ReplaceStoreOps   // 替换链能力（提交窗口软删/失败回滚复活）
	ResourceUpdater     ResourceSaver              // 替换场景更新 Resource 的 Store 字段
	StoreIngestor       StoreIngestor              // 提交点入库事务（登记→落位→事务内建行+删登记；失败按声明撤回）
	ResourceStoreWriter ResourceStoreWriter        // resource_store 关联写入
	ResourceRecomputer  ResourceRecomputer         // 资源完整度重算
	Transactor          Transactor                 // 事务执行
	TaskCoreReader      TaskCoreReader             // 任务核心行查询（中断通知组装 TaskResParam）
	StagingPaths        StagingPaths               // 暂存目录派生与暂存文件命名（task 基建适配）
	// CommitLocks 提交窗资源变更互斥（阶段4 K；nil=未装配，提交窗保护退化跳过——仅限
	// 测试与独立使用，生产装配必须注入）
	CommitLocks CommitLocks
	// PendingMutationReader 未收口操作记录查询（阶段4 提交窗重验；nil=跳过该项重验）
	PendingMutationReader PendingMutationReader
	// WorkInfoTx 作品信息事务内保存 + 提交后副作用（nil 时退回 WorkInfoSaver，仅限测试桩）
	WorkInfoTx WorkInfoTx
	// DownloadCommits 下载提交记录（nil=未装配，仅限测试与独立使用）
	DownloadCommits CommitRecorder
}
