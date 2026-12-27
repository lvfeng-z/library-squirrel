package work

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/library-squirrel/backend/base/constant"
	"github.com/library-squirrel/backend/base/logger"
	"github.com/library-squirrel/backend/base/model"
	dto2 "github.com/library-squirrel/backend/base/model/dto"
	entity2 "github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/base/probe"
	querypkg "github.com/library-squirrel/backend/base/query"
	"github.com/library-squirrel/backend/database"
	pkgerr "github.com/library-squirrel/backend/error"
	"github.com/library-squirrel/backend/resourceMutation"
	"github.com/library-squirrel/backend/shareLock"
	"github.com/library-squirrel/backend/util"
	sdkdto "github.com/lvfeng-z/library-squirrel-sdk/dto"
)

// ========== 外部模块接口定义（由 work 模块定义自己需要的接口）==========

// LocalTagReader 本地标签读取接口
type LocalTagReader interface {
	// ListByWorkId 查询作品关联的本地标签
	ListByWorkId(ctx context.Context, workId int64) ([]*entity2.LocalTag, error)
	// GetById 根据ID获取
	GetById(ctx context.Context, id int64) (*entity2.LocalTag, error)
}

// LocalAuthorReader 本地作者读取接口
type LocalAuthorReader interface {
	// GetById 根据ID获取
	GetById(ctx context.Context, id int64) (*entity2.LocalAuthor, error)
}

// SiteTagReader 站点标签读取接口
type SiteTagReader interface {
	// ListByWorkId 查询作品关联的站点标签
	ListByWorkId(ctx context.Context, workId int64) ([]*entity2.SiteTag, error)
}

// SiteAuthorReader 站点作者读取接口
type SiteAuthorReader interface {
	// ListByWorkId 查询作品关联的站点作者
	ListByWorkId(ctx context.Context, workId int64) ([]*dto2.RankedSiteAuthor, error)
	// GetById 根据ID获取
	GetById(ctx context.Context, id int64) (*entity2.SiteAuthor, error)
}

// SiteReader 站点读取接口
type SiteReader interface {
	// GetById 根据ID获取
	GetById(ctx context.Context, id int64) (*entity2.Site, error)
	// GetByKey 按站点身份键获取（站点表为注册表投影，键未注册即无行返回未命中错误）
	GetByKey(ctx context.Context, siteKey string) (*entity2.Site, error)
}

// ResourceReader 资源读取接口
type ResourceReader interface {
	// ListByWorkId 查询作品关联的资源
	ListByWorkId(ctx context.Context, workId int64) ([]*entity2.Resource, error)
}

// LocalTagBatchReader 本地标签批量读取接口
type LocalTagBatchReader interface {
	// ListByIds 根据ID列表批量查询
	ListByIds(ctx context.Context, ids []int64) ([]*entity2.LocalTag, error)
}

// SiteTagBatchReader 站点标签批量读取接口
type SiteTagBatchReader interface {
	// ListBySiteTagIds 根据站点标签ID列表批量查询
	ListBySiteTagIds(ctx context.Context, siteTagIds []int64) ([]*entity2.SiteTag, error)
}

// SiteBatchReader 站点批量读取接口
type SiteBatchReader interface {
	// ListByIds 根据ID列表批量查询
	ListByIds(ctx context.Context, ids []int64) ([]*entity2.Site, error)
}

// LocalAuthorBatchReader 本地作者批量读取接口
type LocalAuthorBatchReader interface {
	// ListReWorkAuthor 批量查询作品关联的本地作者，按 workId 分组
	ListReWorkAuthor(ctx context.Context, workIds []int64) (map[int64][]*dto2.RankedLocalAuthor, error)
	// ListByIds 根据ID列表批量查询
	ListByIds(ctx context.Context, ids []int64) ([]*entity2.LocalAuthor, error)
}

// SiteAuthorBatchReader 站点作者批量读取接口
type SiteAuthorBatchReader interface {
	// ListSiteAuthorsByWorkIds 批量查询作品关联的站点作者，按 workId 分组
	ListSiteAuthorsByWorkIds(ctx context.Context, workIds []int64) (map[int64][]*dto2.RankedSiteAuthor, error)
}

// ResourceBatchReader 资源批量读取接口
type ResourceBatchReader interface {
	// ListByWorkIds 批量查询作品关联的资源，按 workId 分组
	ListByWorkIds(ctx context.Context, workIds []int64) (map[int64][]*entity2.Resource, error)
}

// ResourceStoreBatchReader resource_store 批量读取接口(按 resourceId 分组)
type ResourceStoreBatchReader interface {
	ListStoresByResourceIds(ctx context.Context, resourceIds []int64) (map[int64][]*entity2.ResourceStore, error)
}

// StoreBatchReader PersistentStore 批量读取接口
type StoreBatchReader interface {
	// GetByIds 根据 ID 列表批量查询
	GetByIds(ctx context.Context, ids []int64) ([]*entity2.PersistentStore, error)
}

// ReWorkTagBatchReader 作品-标签关联批量读取接口
type ReWorkTagBatchReader interface {
	// ListLocalTagIdsByWorkIds 批量查询作品关联的本地标签ID，按 workId 分组
	ListLocalTagIdsByWorkIds(ctx context.Context, workIds []int64) (map[int64][]int64, error)
	// ListSiteTagIdsByWorkIds 批量查询作品关联的站点标签ID，按 workId 分组
	ListSiteTagIdsByWorkIds(ctx context.Context, workIds []int64) (map[int64][]int64, error)
}

// ReWorkTagWriter 作品-标签关联写入接口
type ReWorkTagWriter interface {
	// DeleteByWorkId 根据作品ID删除所有关联
	DeleteByWorkId(ctx context.Context, workId int64) error
	// DeletePluginSiteByWorkId 删除作品插件来源的 SITE 标签关联（重拉窄域重建：用户手动挂的 SITE 关联与 LOCAL 关联不动）
	DeletePluginSiteByWorkId(ctx context.Context, workId int64) error
	// SaveBatchOnConflict 批量保存，唯一冲突跳过（LOCAL 关联增量入库，保留用户手动设的 namespace 等字段）
	SaveBatchOnConflict(ctx context.Context, rels []*entity2.ReWorkTag) error
	// UpsertBatch 批量 upsert：按 (work_id, tag_id, namespace) 冲突仅刷 update_time（不翻转 source、不动 sort_order），否则插入
	UpsertBatch(ctx context.Context, rels []*entity2.ReWorkTag, tagType int) error
}

// TagNamespaceInventoryWriter tag namespace 维度清单写入（tagNamespace.Service 实现）：
// 入库链写关联 ns 时登记清单行（find-or-create + origin 升级 + last_use 刷新），与关联写入同事务
type TagNamespaceInventoryWriter interface {
	// EnsureUsedBatch 批量登记维度值使用（值归一化，空串不产生清单行）
	EnsureUsedBatch(ctx context.Context, values []string, origin int64) error
}

// AuthorRoleInventoryWriter 作者 role 维度清单写入（authorRole.Service 实现）：
// 入库链写关联 role 时登记清单行（find-or-create + origin 升级 + last_use 刷新），与关联写入同事务
type AuthorRoleInventoryWriter interface {
	// EnsureUsedBatch 批量登记维度值使用（值归一化，空串不产生清单行）
	EnsureUsedBatch(ctx context.Context, values []string, origin int64) error
}

// ReWorkWorkSetWriter 作品-作品集关联写入接口
type ReWorkWorkSetWriter interface {
	// DeleteByWorkId 根据作品ID删除所有关联
	DeleteByWorkId(ctx context.Context, workId int64) error
	// DeletePluginByWorkIdExcluding 删除作品插件来源的作品集成员关联中不在 keepWorkSetIds 内的行（重拉窄域重建）
	DeletePluginByWorkIdExcluding(ctx context.Context, workId int64, keepWorkSetIds []int64) error
	// CreateBatch 批量新建关联
	CreateBatch(ctx context.Context, rels []*entity2.ReWorkWorkSet) error
	// SaveBatchOnConflict 批量保存，唯一冲突跳过该行（增量入库，保留历史关联与 sort_order 元数据）
	SaveBatchOnConflict(ctx context.Context, rels []*entity2.ReWorkWorkSet) error
	// UpdateSiteSortOrders 批量更新原站排序（写 site_sort_order，不影响本地 sort_order）
	UpdateSiteSortOrders(ctx context.Context, workSetId int64, sortOrders map[int64]int) error
	// ListMemberSiteOrderState 读取作品集成员的排序现态投影行（原站序 diff 同步的读取基线；
	// work 侧按同站 + 软删过滤，语义对齐 ListBySiteAndSiteWorkIDs）——聚合同步候选（LIBSQ_SORT_AGG 默认启用）
	ListMemberSiteOrderState(ctx context.Context, siteId, workSetId int64) ([]*entity2.WorkSetMemberSiteOrderState, error)
	// UpdateSiteSortOrdersChangedOnly 仅更新现态与目标不一致的成员行（原站序聚合 diff 的定向写回；
	// SQL 层带变更守卫）——聚合同步候选（LIBSQ_SORT_AGG 默认启用）
	UpdateSiteSortOrdersChangedOnly(ctx context.Context, workSetId int64, sortOrders map[int64]int) error
	// ListWorkSetsWithMissingSiteOrder 枚举存在原站序缺失成员的 (站点, 作品集) 对（重启后
	// 排序待办的库态重建扫描）——聚合同步候选（LIBSQ_SORT_AGG 默认启用）
	ListWorkSetsWithMissingSiteOrder(ctx context.Context) ([]*entity2.WorkSetMissingSiteOrderPair, error)
	// MaxSortOrderByWorkSetId 查询作品集下最大 sort_order（无作品返回 0），buildWorkSetLinks 续排用
	MaxSortOrderByWorkSetId(ctx context.Context, workSetId int64) (int64, error)
}

// WorkSetRelationWriter 作品集间父子关系写入接口（reWorkSetWorkSet 模块实现）
// 用于作品入库后异步拉取父集关系并建立层级 + 写 site_sort_order（对齐 ReWorkWorkSetWriter 的写入角色）
type WorkSetRelationWriter interface {
	// CollectAncestorWorkSetIds 递归查询作品集的所有祖先 ID（环路检测：建立 parent→child 前确认 child 非 parent 祖先）
	CollectAncestorWorkSetIds(ctx context.Context, workSetId int64) ([]int64, error)
	// SaveRelation 幂等建立父子关系（OnConflict DoNothing，重复建立同一关系不报错、不覆盖既有字段）
	SaveRelation(ctx context.Context, rel *entity2.ReWorkSetWorkSet) error
	// UpdateSiteSortOrdersForChild 批量更新一个子集在各父集下的原站序（写 site_sort_order，不影响本地 sort_order）
	UpdateSiteSortOrdersForChild(ctx context.Context, childWorkSetId int64, parentOrders map[int64]int) error
}

// WorkSetOrderFetcher 原站序获取能力（plugin 模块实现，按 task 的 plugin 身份路由到对应插件 proxy）
// 用于作品入库后拉取作品集内作品的原站顺序；nil（未注入）时跳过拉取
type WorkSetOrderFetcher interface {
	// QueryWorkSetOrder 按 (pluginPublicId, extensionId) 定位插件，拉取作品集内作品的原站全序；空=插件不掌握
	QueryWorkSetOrder(ctx context.Context, pluginPublicId, extensionId string, siteId int64, siteWorkSetId string) ([]*sdkdto.WorkOrderEntry, error)
}

// WorkSetRelationFetcher 作品集父集关系获取能力（plugin 模块实现，按 task 的 plugin 身份路由到对应插件 proxy）
// 用于作品入库后拉取其所属各 workSet 的父集关系 + 子集原站序；nil（未注入）时跳过拉取
type WorkSetRelationFetcher interface {
	// QueryWorkSetRelations 按 (pluginPublicId, extensionId) 定位插件，拉取本作品集的父集 + 在各父集下的原站序；空=无父/插件不掌握
	QueryWorkSetRelations(ctx context.Context, pluginPublicId, extensionId string, siteId int64, siteWorkSetId string) ([]*sdkdto.WorkSetRelationEntry, error)
}

// SiteAuthorRefreshScheduler 站点作者信息刷新调度（authorInfo 模块实现，作品入库后自动拉取
// 作者元数据+头像）。契约：实现须非阻塞（内部自行起 goroutine），事务内调用安全；nil（未注入）时跳过
type SiteAuthorRefreshScheduler interface {
	// OnSiteAuthorsUpserted 站点作者已 upsert 完成通知——只传作者 DB ID 集合（返回集含跨站引用
	// 作者，其站点键 ≠ 作品站点，由实现侧按行 JOIN site 反查各自 site_key）
	OnSiteAuthorsUpserted(siteAuthorIds []int64)
}

// LocalTagFindOrCreator 本地标签查找或创建接口
type LocalTagFindOrCreator interface {
	// GetByNames 根据名称列表批量查询
	GetByNames(ctx context.Context, names []string) ([]*entity2.LocalTag, error)
	// Save 创建本地标签
	Save(ctx context.Context, tag *entity2.LocalTag) error
	// SaveBatch 批量创建本地标签
	SaveBatch(ctx context.Context, tags []*entity2.LocalTag) error
}

// LocalAuthorFindOrCreator 本地作者查找或创建接口
type LocalAuthorFindOrCreator interface {
	// GetByNames 根据名称列表批量查询
	GetByNames(ctx context.Context, names []string) ([]*entity2.LocalAuthor, error)
	// Save 创建本地作者
	Save(ctx context.Context, author *entity2.LocalAuthor) error
	// SaveBatch 批量创建本地作者
	SaveBatch(ctx context.Context, authors []*entity2.LocalAuthor) error
}

// SiteAuthorWriter 站点作者写入接口
type SiteAuthorWriter interface {
	// SaveOrUpdateByCompositeKey 按复合键保存或更新，返回内部 DB ID
	SaveOrUpdateByCompositeKey(ctx context.Context, author *entity2.SiteAuthor) (int64, error)
	// GetBySiteAndSiteAuthorID 根据站点ID和站点作者ID查询
	GetBySiteAndSiteAuthorID(ctx context.Context, siteId int64, siteAuthorId string) (*entity2.SiteAuthor, error)
	// BatchUpsert 批量插入或更新（基于 site_id + site_author_id 唯一约束）
	BatchUpsert(ctx context.Context, authors []*entity2.SiteAuthor) error
	// ListBySiteAndSiteAuthorIDs 根据站点ID和站点作者ID列表批量查询
	ListBySiteAndSiteAuthorIDs(ctx context.Context, siteId int64, siteAuthorIds []string) ([]*entity2.SiteAuthor, error)
}

// SiteTagWriter 站点标签写入接口
type SiteTagWriter interface {
	// SaveOrUpdateByCompositeKey 按复合键保存或更新，返回内部 DB ID
	SaveOrUpdateByCompositeKey(ctx context.Context, tag *entity2.SiteTag) (int64, error)
	// GetBySiteAndSiteTagID 根据站点ID和站点标签ID查询
	GetBySiteAndSiteTagID(ctx context.Context, siteId int64, siteTagId string) (*entity2.SiteTag, error)
	// BatchUpsert 批量插入或更新（基于 site_id + site_tag_id 唯一约束）
	BatchUpsert(ctx context.Context, tags []*entity2.SiteTag) error
	// ListBySiteAndSiteTagIDs 根据站点ID和站点标签ID列表批量查询
	ListBySiteAndSiteTagIDs(ctx context.Context, siteId int64, siteTagIds []string) ([]*entity2.SiteTag, error)
}

// WorkSetWriter 作品集写入接口
type WorkSetWriter interface {
	// SaveOrUpdateByCompositeKey 按复合键保存或更新，返回内部 DB ID
	SaveOrUpdateByCompositeKey(ctx context.Context, ws *entity2.WorkSet) (int64, error)
	// GetBySiteAndSiteWorkSetID 根据站点ID和站点作品集ID查询
	GetBySiteAndSiteWorkSetID(ctx context.Context, siteId int64, siteWorkSetId string) (*entity2.WorkSet, error)
	// BatchUpsert 批量插入或更新（基于 site_id + site_work_set_id 唯一约束）
	BatchUpsert(ctx context.Context, workSets []*entity2.WorkSet) error
	// UpsertPartial 按列集插入或更新：仅 columns 列在键冲突时被赋值（未携带列保留库中原值），
	// 新行走普通插入、未携带列为 NULL（作品集声明 proto3 optional 的落库载体）
	UpsertPartial(ctx context.Context, ws *entity2.WorkSet, columns []string) error
	// ListBySiteAndSiteWorkSetIDs 根据站点ID和站点作品集ID列表批量查询
	ListBySiteAndSiteWorkSetIDs(ctx context.Context, siteId int64, siteWorkSetIds []string) ([]*entity2.WorkSet, error)
}

// WorkSetCoverWriter 作品集封面「未设置才写」写入接口（workSet.Service 实现）。
// work 服务装配早于 workSet 服务（workSet 依赖 work 的 FullWorkReader/WorkReader），
// 故经 SetWorkSetCoverWriter 延迟注入；nil（未注入）时跳过封面声明
type WorkSetCoverWriter interface {
	// SetCoverWorkIfEmpty 集当前无封面时写入并返回 true；已有封面或作品不在传递包含内返回 false、nil
	SetCoverWorkIfEmpty(ctx context.Context, workSetId, workId int64) (bool, error)
}

// Transactor 数据库事务执行器
type Transactor interface {
	// ExecInTransaction 在事务中执行 fn，事务 DB 实例通过 ctx 传递
	ExecInTransaction(ctx context.Context, fn func(ctx context.Context) error) error
}

// ReWorkAuthorWriter 作品-作者关联写入接口
type ReWorkAuthorWriter interface {
	// DeleteByWorkId 根据作品ID删除所有关联
	DeleteByWorkId(ctx context.Context, workId int64) error
	// DeletePluginSiteByWorkId 删除作品插件来源的 SITE 作者关联（重拉窄域重建：用户来源关联与 LOCAL 关联不动）
	DeletePluginSiteByWorkId(ctx context.Context, workId int64) error
	// SaveBatchOnConflict 批量保存，唯一冲突跳过（SITE 删后重建批内重复元数据折叠 + LOCAL 关联增量入库，不覆盖用户手动建的关联）
	SaveBatchOnConflict(ctx context.Context, reWorkAuthors []*entity2.ReWorkAuthor) error
}

// ResourceDeleter 资源删除接口
type ResourceDeleter interface {
	// DeleteByWorkId 根据作品ID删除所有资源
	DeleteByWorkId(ctx context.Context, workId int64) error
	// ListByWorkId 查询作品关联的资源
	ListByWorkId(ctx context.Context, workId int64) ([]*entity2.Resource, error)
}

// StoreDeleter PersistentStore 删除接口
type StoreDeleter interface {
	// HardDelete 删除记录及对应文件（物理删记录）
	// backup: 是否对已完成文件进行移动备份
	HardDelete(ctx context.Context, id int64, backup bool) (int64, error)
	// DeleteUnscopedByIds 批量物理删除记录（作品彻底删除链：目标行全为已软删行，
	// HardDelete 的 GetById 受软删 scope 保护会静默跳过，故走 Unscoped 直删）
	DeleteUnscopedByIds(ctx context.Context, ids []int64) error
	// DeleteWithBackup 删除 store 文件（移入 backup 建保管清单行并写行内 backup_id，记录随软删）
	DeleteWithBackup(ctx context.Context, id int64) (int64, error)
	// ListByIdsIncludeDeleted 按 ID 集合查记录行（含已删行；行内 backup_id 与 file_path 供复原/彻底删除链使用）
	ListByIdsIncludeDeleted(ctx context.Context, ids []int64) []*entity2.PersistentStore
	// RestoreByIds 批量复活 store 记录（复原链：清软删标志与 backup_id）
	RestoreByIds(ctx context.Context, ids []int64) error
}

// ResourceStoreHardDeleter resource_store 物理删除接口（作品彻底删除链级联清理）
type ResourceStoreHardDeleter interface {
	// DeleteByResourceIds 批量物理删除 resource 关联行
	DeleteByResourceIds(ctx context.Context, resourceIds []int64) error
}

// CoverReferenceClearer 封面引用清理（作品彻底删除链首步：清 work_set.cover_work_id 指向本作品的
// 引用——外键删除防线下的前置义务；软删集行同样持有引用，清理不分行态，由 workSet 仓储实现）
type CoverReferenceClearer interface {
	ClearCoverReferences(ctx context.Context, workId int64) error
}

// RunningTaskStopper 运行中任务停止接口（逻辑删除前停止关联任务实例，防止重建作品）
// task 记录不在删除范围，仅停止内存中的运行实例
type RunningTaskStopper interface {
	// StopRunningBySiteWork 停止指定作品关联的运行中任务实例
	StopRunningBySiteWork(ctx context.Context, siteId int64, siteWorkId string) error
}

// WorkLockChecker 作品锁查询（由 shareLock.ShareLockRegistry 实现）。软删除会把作品的活行
// store 文件移入 backup，作品正被分享拉取持有时在途拉取会读到源文件消失，须前置拒绝
type WorkLockChecker interface {
	IsLocked(ctx context.Context, workID int64) bool
}

// WorkMutationLocks 资源变更共享互斥（阶段5 接线，resourceMutation.Mutex 实现，经
// SetMutationLocks 注入；SERVICE_DEPENDENCY_VIA_INTERFACE）。软删除在受害者预读之后、
// 文件移入 backup 之前取得 作品复合键+受害者文件键 的整体互斥（多键规范化排序获取，
// 与下载提交窗/回收站/合并同一单例——同一作品的变更依次执行）。nil=未装配退化无互斥
// （仅限测试与独立使用，生产装配必须注入）
type WorkMutationLocks interface {
	Acquire(ctx context.Context, keys ...string) (*resourceMutation.Guard, error)
}

// StoreLockedDeleter 持锁软删原语（persistentStore.Service 实现，SetStoreLockedDeleter
// 注入）：互斥范围内的软删凭据传递入口——共享互斥不可重入，自取锁原语在持锁上下文重复
// 取同键锁会自我等待
type StoreLockedDeleter interface {
	// DeleteWithBackupSourceLocked 调用方已持有源文件互斥的软删闭环
	DeleteWithBackupSourceLocked(ctx context.Context, id int64, lockedRelPath string) (int64, error)
}

// Repository 作品仓储接口（由 service 定义需要的数据库操作方法）
type Repository interface {
	// Create 新建
	Create(ctx context.Context, work *entity2.Work) error
	// Updates 更新
	Updates(ctx context.Context, work *entity2.Work) error
	// GetById 根据ID获取
	GetById(ctx context.Context, id int64) (*entity2.Work, error)
	// List 查询列表
	List(ctx context.Context, opt *database.QueryOption) ([]*entity2.Work, error)
	// Count 统计数量
	Count(ctx context.Context, opt *database.QueryOption) (int64, error)
	// Delete 删除（对 work 实体自动改写为打软删标志；物理删除走 DeleteUnscoped）
	Delete(ctx context.Context, id int64) error
	// DeleteUnscoped 物理删除（级联删除链/死入口用，绕过软删改写）
	DeleteUnscoped(ctx context.Context, id int64) error
	// GetDeletedById 按ID查询已软删行（复原链入口校验；nil = 非已删条目）
	GetDeletedById(ctx context.Context, id int64) (*entity2.Work, error)
	// ClearDeletedFlag 清软删标志（复原核心：一行 UPDATE）
	ClearDeletedFlag(ctx context.Context, id int64) error
	// ListDeletedBefore 查询软删时间早于 expireBefore（毫秒时间戳）的已删行，供 TTL 清理
	ListDeletedBefore(ctx context.Context, expireBefore int64) ([]*entity2.Work, error)
	// Page 分页查询
	Page(ctx context.Context, opt *database.PageOption) (*model.Page[entity2.Work], error)
	// GetBySiteAndSiteWorkID 根据站点和站点作品ID查询
	GetBySiteAndSiteWorkID(ctx context.Context, siteId int64, siteWorkId string) (*entity2.Work, error)
	// ListBySiteAndSiteWorkIDs 批量根据站点和站点作品ID查询
	ListBySiteAndSiteWorkIDs(ctx context.Context, siteIds []int64, siteWorkIds []string) ([]*entity2.Work, error)
	// ListByIds 根据ID列表批量查询
	ListByIds(ctx context.Context, ids []int64) ([]*entity2.Work, error)
	// UpdateLastViewBatch 批量更新最后查看时间
	UpdateLastViewBatch(ctx context.Context, ids []int64, lastView int64) error
	// GetSitePluginIdentity 取站点历史作品任务行携带的插件寻址身份（恢复扫描重建待办时按
	// 站点寻址插件用；无历史身份行返回 nil,nil）——聚合同步候选（LIBSQ_SORT_AGG 默认启用）
	GetSitePluginIdentity(ctx context.Context, siteId int64) (*SitePluginIdentity, error)
}

// Service 作品服务
type Service struct {
	repo Repository

	// 事务执行器
	transactor Transactor

	// 外部模块依赖（通过构造函数注入）
	localTagReader    LocalTagReader
	localAuthorReader LocalAuthorReader
	siteTagReader     SiteTagReader
	siteAuthorReader  SiteAuthorReader
	siteReader        SiteReader
	resourceReader    ResourceReader
	resourceDeleter   ResourceDeleter
	storeDeleter      StoreDeleter

	// 批量读取接口（用于 GetFullWorkInfoByIds）
	localTagBatchReader      LocalTagBatchReader
	siteTagBatchReader       SiteTagBatchReader
	siteBatchReader          SiteBatchReader
	localAuthorBatchReader   LocalAuthorBatchReader
	siteAuthorBatchReader    SiteAuthorBatchReader
	resourceBatchReader      ResourceBatchReader
	resourceStoreBatchReader ResourceStoreBatchReader
	storeBatchReader         StoreBatchReader
	reWorkTagBatchReader     ReWorkTagBatchReader

	// 写入接口（用于 SaveWorkInfo）
	reWorkTagWriter          ReWorkTagWriter
	reWorkWorkSetWriter      ReWorkWorkSetWriter
	siteAuthorWriter         SiteAuthorWriter
	siteTagWriter            SiteTagWriter
	workSetWriter            WorkSetWriter
	reWorkAuthorWriter       ReWorkAuthorWriter
	localTagFindOrCreator    LocalTagFindOrCreator
	localAuthorFindOrCreator LocalAuthorFindOrCreator
	workSetRelationWriter    WorkSetRelationWriter
	// 关联级维度清单写入（入库链写 ns/role 时登记清单行，与关联写入同事务）
	tagNamespaceInventory TagNamespaceInventoryWriter
	authorRoleInventory   AuthorRoleInventoryWriter

	// 原站序获取能力（入库后异步拉取，nil 时跳过；经 SetWorkSetOrderFetcher 延迟注入）
	// 作品集父集关系获取能力（入库后异步拉取，nil 时跳过；经 SetWorkSetRelationFetcher 延迟注入）
	workSetOrderFetcher    WorkSetOrderFetcher
	workSetRelationFetcher WorkSetRelationFetcher

	// 作品集封面「未设置才写」能力（nil 时跳过封面声明；经 SetWorkSetCoverWriter 延迟注入——
	// workSet 服务依赖本服务，装配晚于本服务构造）
	workSetCoverWriter WorkSetCoverWriter

	// 站点作者信息刷新调度（入库后自动拉取，nil 时跳过；经 SetSiteAuthorRefreshScheduler 延迟注入）
	siteAuthorRefreshScheduler SiteAuthorRefreshScheduler

	// 逻辑删除（SoftDeleteWork）所需配置
	runningTaskStopper RunningTaskStopper // 可选，nil 时跳过任务停止
	workLock           WorkLockChecker    // 软删除前置作品锁守卫（作品被分享拉取持有时拒绝）
	// mutationLocks 资源变更共享互斥（阶段5，SetMutationLocks 注入）：软删除在受害者预读
	// 之后取得 作品复合键+受害者文件键 的整体互斥。nil 退化无互斥（仅限测试）
	mutationLocks WorkMutationLocks
	// lockedStoreDeleter 持锁软删原语（阶段5，SetStoreLockedDeleter 注入）：互斥范围内
	// 软删的凭据传递面。未注入时持锁入口显式报装配错误
	lockedStoreDeleter StoreLockedDeleter
	// workDirGetter 库根读取器（阶段5，SetWorkDirGetter 注入）：受害者文件互斥键基准
	workDirGetter func() string

	// 彻底删除（DeleteWorkAndSurroundingData）级联清理接口
	resourceStoreHardDeleter ResourceStoreHardDeleter

	// 封面引用清理（彻底删除链首步，workSet 仓储实现）
	coverReferenceClearer CoverReferenceClearer

	// 排序后台收尾测点的在途计数（LIBSQ_PROBE_DIR 门控启用时经 probeSortTrack 维护，
	// 供基线轮次量化「排序待办从入队到归零」；纯观测值，不参与任何业务分支）
	sortInflightProbe atomic.Int64

	// 原站序聚合同步器（LIBSQ_SORT_AGG 门控默认启用）：按 (站点, 作品集) 键把同集多次导入
	// 聚合为串行 diff 同步循环，见 siteOrderAggCell 与 enqueueSiteOrderSync。显式关闭时
	// 全不触达；字段惰性初始化（sortAggCellLocked），零值 Service 亦安全
	sortAggMu    sync.Mutex
	sortAggCells map[string]*siteOrderAggCell
	sortAggSwept bool // 恢复扫描一次性完成标记（失败则下次派发重试）
}

// NewService 创建作品服务
func NewService(
	repo Repository,
	transactor Transactor,
	localTagReader LocalTagReader,
	localAuthorReader LocalAuthorReader,
	siteTagReader SiteTagReader,
	siteAuthorReader SiteAuthorReader,
	siteReader SiteReader,
	resourceReader ResourceReader,
	reWorkTagWriter ReWorkTagWriter,
	reWorkWorkSetWriter ReWorkWorkSetWriter,
	resourceDeleter ResourceDeleter,
	siteAuthorWriter SiteAuthorWriter,
	siteTagWriter SiteTagWriter,
	workSetWriter WorkSetWriter,
	reWorkAuthorWriter ReWorkAuthorWriter,
	localTagBatchReader LocalTagBatchReader,
	siteTagBatchReader SiteTagBatchReader,
	siteBatchReader SiteBatchReader,
	localAuthorBatchReader LocalAuthorBatchReader,
	siteAuthorBatchReader SiteAuthorBatchReader,
	resourceBatchReader ResourceBatchReader,
	resourceStoreBatchReader ResourceStoreBatchReader,
	storeBatchReader StoreBatchReader,
	reWorkTagBatchReader ReWorkTagBatchReader,
	localTagFindOrCreator LocalTagFindOrCreator,
	localAuthorFindOrCreator LocalAuthorFindOrCreator,
	storeDeleter StoreDeleter,
	runningTaskStopper RunningTaskStopper,
	resourceStoreHardDeleter ResourceStoreHardDeleter,
	workSetRelationWriter WorkSetRelationWriter,
	coverReferenceClearer CoverReferenceClearer,
	workLock WorkLockChecker,
	tagNamespaceInventory TagNamespaceInventoryWriter,
	authorRoleInventory AuthorRoleInventoryWriter,
) *Service {
	return &Service{
		repo:                     repo,
		transactor:               transactor,
		localTagReader:           localTagReader,
		localAuthorReader:        localAuthorReader,
		siteTagReader:            siteTagReader,
		siteAuthorReader:         siteAuthorReader,
		siteReader:               siteReader,
		resourceReader:           resourceReader,
		resourceDeleter:          resourceDeleter,
		localTagBatchReader:      localTagBatchReader,
		siteTagBatchReader:       siteTagBatchReader,
		siteBatchReader:          siteBatchReader,
		localAuthorBatchReader:   localAuthorBatchReader,
		siteAuthorBatchReader:    siteAuthorBatchReader,
		resourceBatchReader:      resourceBatchReader,
		resourceStoreBatchReader: resourceStoreBatchReader,
		reWorkTagBatchReader:     reWorkTagBatchReader,
		reWorkTagWriter:          reWorkTagWriter,
		reWorkWorkSetWriter:      reWorkWorkSetWriter,
		siteAuthorWriter:         siteAuthorWriter,
		siteTagWriter:            siteTagWriter,
		workSetWriter:            workSetWriter,
		reWorkAuthorWriter:       reWorkAuthorWriter,
		localTagFindOrCreator:    localTagFindOrCreator,
		localAuthorFindOrCreator: localAuthorFindOrCreator,
		storeBatchReader:         storeBatchReader,
		storeDeleter:             storeDeleter,
		runningTaskStopper:       runningTaskStopper,
		resourceStoreHardDeleter: resourceStoreHardDeleter,
		workSetRelationWriter:    workSetRelationWriter,
		coverReferenceClearer:    coverReferenceClearer,
		workLock:                 workLock,
		tagNamespaceInventory:    tagNamespaceInventory,
		authorRoleInventory:      authorRoleInventory,
	}
}

// SetWorkSetOrderFetcher 延迟注入原站序获取能力
// plugin 模块在 work 之后初始化（registry 需先就绪），故 WorkSetOrderFetcher 经此 setter 注入
func (s *Service) SetWorkSetOrderFetcher(f WorkSetOrderFetcher) {
	s.workSetOrderFetcher = f
}

// SetWorkSetRelationFetcher 延迟注入作品集父集关系获取能力（同 SetWorkSetOrderFetcher 的延迟注入理由）
func (s *Service) SetWorkSetRelationFetcher(f WorkSetRelationFetcher) {
	s.workSetRelationFetcher = f
}

// SetWorkSetCoverWriter 延迟注入作品集封面「未设置才写」能力（workSet 服务装配晚于本服务，故延迟注入）
func (s *Service) SetWorkSetCoverWriter(w WorkSetCoverWriter) {
	s.workSetCoverWriter = w
}

// SetSiteAuthorRefreshScheduler 延迟注入站点作者信息刷新调度（authorInfo 模块在 work 之后
// 创建其能力依赖，经此 setter 接线；未注入时入库链不触发作者信息拉取）
func (s *Service) SetSiteAuthorRefreshScheduler(scheduler SiteAuthorRefreshScheduler) {
	s.siteAuthorRefreshScheduler = scheduler
}

// SetRunningTaskStopper 延迟注入运行中任务停止器
// taskManager 在 work 之后创建（且其 TaskDeps 依赖 work），形成 work ↔ taskManager 循环，
// 故 RunningTaskStopper 经构造函数传 nil，taskManager 创建后再经此 setter 注入
func (s *Service) SetRunningTaskStopper(stopper RunningTaskStopper) {
	s.runningTaskStopper = stopper
}

// Save 保存作品
func (s *Service) Save(ctx context.Context, work *entity2.Work) error {
	return s.repo.Create(ctx, work)
}

// UpdateById 更新作品（阶段4 写面治理：手动编辑与提交窗互斥——replace-reverify4 缺口修复，
// 「提交窗内 Work.Update 独立编辑被本轮响应覆盖」）。资源变更共享互斥在位时，编辑按作品
// 复合键取得互斥（与下载提交窗/软删链/回收站同一单例，同一作品的变更依次执行）：提交窗
// 持有该键期间编辑等待，窗口结束后编辑生效（用户编辑后到，不被本轮提交响应覆盖）；窗口
// 内到达的编辑也不落进提交事务中间态。无稳定复合键身份（历史行/站点行缺失）无互斥面，
// 按原链路直接更新。锁等待期间不持数据库连接（database.md 纪律）
func (s *Service) UpdateById(ctx context.Context, work *entity2.Work) error {
	if work.ID == 0 {
		return ErrWorkIdRequired
	}
	if s.mutationLocks != nil {
		workKey, kerr := s.WorkLockKeyOf(ctx, work.ID)
		if kerr != nil {
			return kerr
		}
		if workKey != "" {
			guard, aerr := s.mutationLocks.Acquire(ctx, workKey)
			if aerr != nil {
				return fmt.Errorf("作品编辑等待资源互斥失败: %w", aerr)
			}
			defer guard.Release()
		}
	}
	return s.repo.Updates(ctx, work)
}

// GetById 根据ID获取
func (s *Service) GetById(ctx context.Context, id int64) (*entity2.Work, error) {
	return s.repo.GetById(ctx, id)
}

// List 查询列表
func (s *Service) List(ctx context.Context, opt *database.QueryOption) ([]*entity2.Work, error) {
	return s.repo.List(ctx, opt)
}

// ListByIds 根据ID列表批量查询
func (s *Service) ListByIds(ctx context.Context, ids []int64) ([]*entity2.Work, error) {
	return s.repo.ListByIds(ctx, ids)
}

// Count 统计数量
func (s *Service) Count(ctx context.Context, opt *database.QueryOption) (int64, error) {
	return s.repo.Count(ctx, opt)
}

// DeleteWorkAndSurroundingData 删除作品及其周围数据（级联删除）
// DB 操作在事务内原子执行，磁盘文件删除在事务成功后尽力而为
func (s *Service) DeleteWorkAndSurroundingData(ctx context.Context, id int64) error {
	// 事务前：收集需要删除的 Store ID（从 resource_store 收集,不读旧列;文件删除必须在事务后）
	var storeIds []int64
	resources, err := s.resourceDeleter.ListByWorkId(ctx, id)
	if err != nil {
		return err
	}
	resourceIds := make([]int64, 0, len(resources))
	for _, res := range resources {
		resourceIds = append(resourceIds, res.GetID())
	}
	if len(resourceIds) > 0 {
		rsStoreMap, _ := s.resourceStoreBatchReader.ListStoresByResourceIds(ctx, resourceIds)
		for _, rsList := range rsStoreMap {
			for _, rs := range rsList {
				if rs.StoreID > 0 {
					storeIds = append(storeIds, rs.StoreID)
				}
			}
		}
	}

	// 事务内：删除所有 DB 关联 + Resource + Work
	err = s.transactor.ExecInTransaction(ctx, func(txCtx context.Context) error {
		// 首步清封面引用（work_set.cover_work_id 指向本作品）——删 work 前须无子引用（外键删除防线）
		if err := s.coverReferenceClearer.ClearCoverReferences(txCtx, id); err != nil {
			return err
		}
		if err := s.reWorkTagWriter.DeleteByWorkId(txCtx, id); err != nil {
			return err
		}
		if err := s.reWorkWorkSetWriter.DeleteByWorkId(txCtx, id); err != nil {
			return err
		}
		if err := s.reWorkAuthorWriter.DeleteByWorkId(txCtx, id); err != nil {
			return err
		}
		// 级联删 resource_store 关联行（历史链缺此步，遗留孤儿行——本链修复）
		if err := s.resourceStoreHardDeleter.DeleteByResourceIds(txCtx, resourceIds); err != nil {
			return err
		}
		// 物理删 persistent_store 行：本链目标（已删作品）的 store 行全为软删行，HardDelete 的
		// GetById 受软删 scope 保护会静默跳过（NotFound 提前返回），遗留离链孤儿行——故事务内 Unscoped 直删；
		// 原路径文件已移 backup/（由调用方按行内 backup_id 清理备份），链内无文件删除
		if err := s.storeDeleter.DeleteUnscopedByIds(txCtx, storeIds); err != nil {
			return err
		}
		if err := s.resourceDeleter.DeleteByWorkId(txCtx, id); err != nil {
			return err
		}
		// 物理删 work：本链仅服务彻底删除（目标为已删行，软删过滤会挡住普通 Delete）
		return s.repo.DeleteUnscoped(txCtx, id)
	})
	if err != nil {
		return err
	}
	return nil
}

// SoftDeleteWork 软删除作品（移入回收站，可经回收站复原）
//
// 流程：
//  1. 校验 work 为活行；作品被分享拉取持有时拒绝软删（shareLock.ErrWorkLocked，强制解锁后重试）
//  2. 事务外：资源文件经 DeleteWithBackup 移入 backup 目录（建含 work_id 归属的备份记录；persistent_store 记录原地保留）
//  3. 事务内：work 软删一条 UPDATE（GORM softDelete 改写打毫秒时间戳）
//  4. 停止关联的运行中任务实例（task 记录保留）
//
// 从属行（resource/resource_store/re_work_*）原地保留——复原仅需文件还原 + 清标志。
// 资源文件移动在事务外（文件 IO 不可回滚）；事务失败中间态为文件暂离原位但备份记录含 work_id 归属，
// 作品仍为活行，可经再次删除（复用既有备份）或彻底删除清理，不产生无主文件。
// 阶段5 交叉入口保护：互斥已装配时，软删在 作品复合键+受害者文件键 的整体互斥内执行
// （锁内重读受害者派生、经持锁原语软删、覆盖到 work 软删事务完成）——与下载/导入提交窗、
// 回收站复原置换、合并 overwrite 对同一作品/路径的变更依次执行。上层入口已持有互斥时
// （回收站覆盖转移）改走 SoftDeleteWorkSourceLocked
func (s *Service) SoftDeleteWork(ctx context.Context, workId int64) error {
	return s.softDeleteWorkScoped(ctx, workId, nil)
}

// SoftDeleteWorkSourceLocked 调用方已持有 作品复合键+受害者文件互斥 的软删除（锁凭据
// 显式传递——锁不可重入，回收站复原覆盖转移在外层锁内软删占位作品）。lockedFilePaths
// 为调用方持有锁的受害者相对路径集；派生受害者路径不在集合内即显式失败（锁范围漂移）
func (s *Service) SoftDeleteWorkSourceLocked(ctx context.Context, workId int64, lockedFilePaths []string) error {
	return s.softDeleteWorkScoped(ctx, workId, lockedFilePaths)
}

// WorkLockKeyOf 作品复合锁键解析（阶段5 键派生单一源）：workId → 站点复合键
// resourceMutation.WorkLockKey(siteKey, siteWorkID)。活行优先，已删行（回收站条目）同解析；
// 复合键缺失或站点行查不到返回空串（无作品维度互斥面，文件键仍承载保护）——与下载提交窗
// 「无稳定身份不进入替换链」的语义一致。真实查询错误传播
func (s *Service) WorkLockKeyOf(ctx context.Context, workId int64) (string, error) {
	w, err := s.repo.GetById(ctx, workId)
	if err != nil {
		return "", err
	}
	if w == nil {
		w, err = s.repo.GetDeletedById(ctx, workId)
		if err != nil {
			return "", err
		}
	}
	if w == nil || !w.SiteID.Valid || !w.SiteWorkID.Valid || w.SiteWorkID.String == "" {
		return "", nil
	}
	site, err := s.siteReader.GetById(ctx, w.SiteID.Int64)
	if err != nil {
		return "", nil
	}
	if site == nil || site.SiteKey == "" {
		return "", nil
	}
	return resourceMutation.WorkLockKey(site.SiteKey, w.SiteWorkID.String), nil
}

// SetMutationLocks 注入资源变更共享互斥（app.go 装配调用；setter 形态与既有构造签名兼容）。
// nil 退化无互斥，仅限测试与独立使用
func (s *Service) SetMutationLocks(l WorkMutationLocks) {
	s.mutationLocks = l
}

// SetStoreLockedDeleter 注入持锁软删原语（app.go 装配调用）。nil 时持锁入口报装配错误
func (s *Service) SetStoreLockedDeleter(d StoreLockedDeleter) {
	s.lockedStoreDeleter = d
}

// SetWorkDirGetter 注入库根读取器（app.go 装配调用）：受害者文件互斥键以库根为基准。
// nil 时互斥面退化（生产装配必须注入）
func (s *Service) SetWorkDirGetter(getter func() string) {
	s.workDirGetter = getter
}

// workDirOf 当前库根（互斥键派生）
func (s *Service) workDirOf() string {
	if s.workDirGetter == nil {
		return ""
	}
	return s.workDirGetter()
}

// liveWorkStoreRows 收集作品的活行 store 记录（软删过滤）：作品 → 资源 → 关联 → 含删行
// 查询 → 活行筛选。受害者预读（互斥键派生面）与软删分派共用同一派生
func (s *Service) liveWorkStoreRows(ctx context.Context, workId int64) ([]*entity2.PersistentStore, error) {
	resources, err := s.resourceDeleter.ListByWorkId(ctx, workId)
	if err != nil {
		return nil, fmt.Errorf("查询作品资源失败: %w", err)
	}
	resourceIds := make([]int64, 0, len(resources))
	for _, res := range resources {
		resourceIds = append(resourceIds, res.GetID())
	}
	rsStoreMap, _ := s.resourceStoreBatchReader.ListStoresByResourceIds(ctx, resourceIds)
	storeIds := make([]int64, 0)
	for _, rsList := range rsStoreMap {
		for _, rsRow := range rsList {
			if rsRow.StoreID > 0 {
				storeIds = append(storeIds, rsRow.StoreID)
			}
		}
	}
	if len(storeIds) == 0 {
		return nil, nil
	}
	rows := s.storeDeleter.ListByIdsIncludeDeleted(ctx, storeIds)
	live := make([]*entity2.PersistentStore, 0, len(rows))
	for _, row := range rows {
		if row.DeletedAt == 0 {
			live = append(live, row)
		}
	}
	return live, nil
}

// softDeleteWorkScoped 软删除主体（lockedFilePaths 非 nil = 调用方已持有互斥的凭据传递形态）
func (s *Service) softDeleteWorkScoped(ctx context.Context, workId int64, lockedFilePaths []string) error {
	// 1. 校验 work 存在（软删过滤下仅命中活行）
	work, err := s.repo.GetById(ctx, workId)
	if err != nil {
		return err
	}
	if work == nil {
		return ErrWorkNotFound
	}

	// 前置作品锁守卫：软删会移走作品的活行 store 文件，作品正被分享拉取持有时在途拉取会读到
	// 源文件消失，拒绝执行（返回哨兵错误供上层透传，用户知情强制解锁后重试本操作）
	if s.workLock.IsLocked(ctx, workId) {
		logger.Log.Infof("软删除被作品锁拒绝: 作品 %d 正被分享拉取持有", workId)
		return shareLock.ErrWorkLocked
	}

	// 2. [事务外] 资源文件移入 backup（受害者预读派生互斥键，锁内重读后软删——阶段5）。
	// 互斥在位时预读受害者路径并整体获取（作品复合键+受害者文件键；锁等待期间不持数据库
	// 连接——database.md 单写池纪律），锁内重读派生；凭据传递形态（回收站覆盖转移）跳过
	// 自取（锁不可重入）
	callerHeld := lockedFilePaths != nil
	if !callerHeld && s.mutationLocks != nil {
		rows, rerr := s.liveWorkStoreRows(ctx, workId)
		if rerr != nil {
			return rerr
		}
		keys := make([]string, 0, len(rows)+1)
		if workKey, kerr := s.WorkLockKeyOf(ctx, workId); kerr == nil && workKey != "" {
			keys = append(keys, workKey)
		} else if kerr != nil {
			return kerr
		}
		lockedFilePaths = make([]string, 0, len(rows))
		for _, row := range rows {
			if row.FilePath.Valid && row.FilePath.String != "" {
				lockedFilePaths = append(lockedFilePaths, row.FilePath.String)
				keys = append(keys, resourceMutation.FileLockKey(s.workDirOf(), row.FilePath.String))
			}
		}
		if len(resourceMutation.NormalizeKeys(keys)) > 0 {
			guard, aerr := s.mutationLocks.Acquire(ctx, keys...)
			if aerr != nil {
				return fmt.Errorf("软删除等待资源互斥失败: %w", aerr)
			}
			defer guard.Release()
		}
		callerHeld = true
	}

	// 软删分派：互斥在位走持锁原语（逐行路径凭据校验由原语承担）；互斥未装配（nil）退化
	// 无保护链（自取锁原语内部同样无锁）
	rows, err := s.liveWorkStoreRows(ctx, workId)
	if err != nil {
		return err
	}
	lockedSet := make(map[string]struct{}, len(lockedFilePaths))
	for _, p := range lockedFilePaths {
		lockedSet[filepath.ToSlash(p)] = struct{}{}
	}
	for _, row := range rows {
		if callerHeld {
			if s.lockedStoreDeleter == nil {
				return fmt.Errorf("持锁软删原语未注入，无法在资源互斥范围内执行作品软删（装配缺陷）")
			}
			rel := ""
			if row.FilePath.Valid {
				rel = row.FilePath.String
			}
			if rel != "" {
				if _, held := lockedSet[filepath.ToSlash(rel)]; !held {
					return fmt.Errorf("受害者路径 %s 不在调用方锁集内（锁范围漂移），拒绝无保护软删", rel)
				}
			}
			if _, err := s.lockedStoreDeleter.DeleteWithBackupSourceLocked(ctx, row.GetID(), rel); err != nil {
				return err
			}
		} else {
			if _, err := s.storeDeleter.DeleteWithBackup(ctx, row.GetID()); err != nil {
				return err
			}
		}
	}

	// 3. [事务内] work 软删一条 UPDATE
	err = s.transactor.ExecInTransaction(ctx, func(txCtx context.Context) error {
		return s.repo.Delete(txCtx, workId)
	})
	if err != nil {
		return err
	}

	// 4. 停止关联的运行中任务实例（task 记录保留；接口由 taskManager 实现，nil 时跳过）
	if s.runningTaskStopper != nil && work.SiteID.Valid && work.SiteWorkID.Valid {
		if err := s.runningTaskStopper.StopRunningBySiteWork(ctx, work.SiteID.Int64, work.SiteWorkID.String); err != nil {
			logger.Log.Warnf("停止作品 %d 关联运行中任务失败: %v", workId, err)
		}
	}
	return nil
}

// GetDeletedWork 按ID获取已软删作品（复原链入口校验；nil = 非已删条目）
func (s *Service) GetDeletedWork(ctx context.Context, id int64) (*entity2.Work, error) {
	return s.repo.GetDeletedById(ctx, id)
}

// RestoreDeletedWork 清软删标志（复原核心：一行 UPDATE，文件还原由调用方编排）
func (s *Service) RestoreDeletedWork(ctx context.Context, id int64) error {
	return s.repo.ClearDeletedFlag(ctx, id)
}

// ListDeletedBefore 查询软删时间早于 expireBefore 的已删作品，供 TTL 清理
func (s *Service) ListDeletedBefore(ctx context.Context, expireBefore int64) ([]*entity2.Work, error) {
	return s.repo.ListDeletedBefore(ctx, expireBefore)
}

// ListWorkStoresIncludeDeleted 取作品的全部 store 记录行（含已删行；彻底删除链按行内 backup_id 定位备份）
func (s *Service) ListWorkStoresIncludeDeleted(ctx context.Context, workId int64) []*entity2.PersistentStore {
	storeIds, err := s.collectWorkStoreIds(ctx, workId)
	if err != nil {
		logger.Log.Warnf("收集作品 %d store ID 失败: %v", workId, err)
		return []*entity2.PersistentStore{}
	}
	return s.storeDeleter.ListByIdsIncludeDeleted(ctx, storeIds)
}

// mountKey 挂载键（resource_id + store_type + store_seq），多轨身份与文件名消歧的同一身份维度
type mountKey struct {
	resourceId int64
	role       string
	seq        int
}

// deriveRevivableStores 圈定作品的复活集：按挂载键取最新死代。关联保留形态下同键可有多个软删代
// （替换/merge 残留、失效前代），无差别复活会令两活行同 file_path 撞部分唯一索引、备份文件还原互相
// 覆盖；最新死代即该键最后被处置的一代（作品软删链删除的正是删除时的活代），更早代保持死态归
// 回收站文件条目
func (s *Service) deriveRevivableStores(ctx context.Context, workId int64) []*entity2.PersistentStore {
	resources, err := s.resourceDeleter.ListByWorkId(ctx, workId)
	if err != nil {
		logger.Log.Warnf("圈定作品 %d 复活集失败(查资源): %v", workId, err)
		return nil
	}
	resourceIds := make([]int64, 0, len(resources))
	for _, res := range resources {
		resourceIds = append(resourceIds, res.GetID())
	}
	rsStoreMap, _ := s.resourceStoreBatchReader.ListStoresByResourceIds(ctx, resourceIds)
	storeIdSet := make(map[int64]struct{})
	for _, rsList := range rsStoreMap {
		for _, rs := range rsList {
			if rs.StoreID > 0 {
				storeIdSet[rs.StoreID] = struct{}{}
			}
		}
	}
	storeIds := make([]int64, 0, len(storeIdSet))
	for id := range storeIdSet {
		storeIds = append(storeIds, id)
	}
	rows := s.storeDeleter.ListByIdsIncludeDeleted(ctx, storeIds)
	rowById := make(map[int64]*entity2.PersistentStore, len(rows))
	for _, row := range rows {
		rowById[row.GetID()] = row
	}
	newest := make(map[mountKey]*entity2.PersistentStore)
	for _, rsList := range rsStoreMap {
		for _, rs := range rsList {
			row := rowById[rs.StoreID]
			if row == nil || row.DeletedAt == 0 {
				continue // 活行与行缺失不进复活集
			}
			key := mountKey{resourceId: rs.ResourceID, role: rs.StoreType, seq: rs.StoreSeq}
			if cur := newest[key]; cur == nil || row.DeletedAt > cur.DeletedAt {
				newest[key] = row
			}
		}
	}
	result := make([]*entity2.PersistentStore, 0, len(newest))
	for _, row := range newest {
		result = append(result, row)
	}
	return result
}

// ListRevivableWorkStores 取作品的复活集（同键最新死代行；文件还原链按此圈定还原目标，
// 避免更早死代的备份文件还原到同路径互相覆盖）
func (s *Service) ListRevivableWorkStores(ctx context.Context, workId int64) []*entity2.PersistentStore {
	return s.deriveRevivableStores(ctx, workId)
}

// collectWorkStoreIds 收集作品的全部 store ID（resource→resource_store 链）
func (s *Service) collectWorkStoreIds(ctx context.Context, workId int64) ([]int64, error) {
	resources, err := s.resourceDeleter.ListByWorkId(ctx, workId)
	if err != nil {
		return nil, err
	}
	resourceIds := make([]int64, 0, len(resources))
	for _, res := range resources {
		resourceIds = append(resourceIds, res.GetID())
	}
	rsStoreMap, _ := s.resourceStoreBatchReader.ListStoresByResourceIds(ctx, resourceIds)
	storeIds := make([]int64, 0)
	for _, rsList := range rsStoreMap {
		for _, rsRow := range rsList {
			if rsRow.StoreID > 0 {
				storeIds = append(storeIds, rsRow.StoreID)
			}
		}
	}
	return storeIds, nil
}

// RestoreWorkStores 复原作品的 store 记录（复活集=同键最新死代——无差别复活会在双代同路径形态下
// 撞 file_path 部分唯一索引；文件还原由 recycleBin 编排先行，与其共用同一复活集）
func (s *Service) RestoreWorkStores(ctx context.Context, workId int64) error {
	rows := s.deriveRevivableStores(ctx, workId)
	ids := make([]int64, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.GetID())
	}
	return s.storeDeleter.RestoreByIds(ctx, ids)
}

// Page 分页查询
func (s *Service) Page(ctx context.Context, page *model.Page[entity2.Work], query WorkQueryDTO) (*model.Page[entity2.Work], error) {
	conv := querypkg.NewConverter(entity2.Work{})
	opt, err := conv.ToPageOption(query, page.PageNumber, page.PageSize, nil)
	if err != nil {
		return nil, err
	}
	return s.repo.Page(ctx, opt)
}

// GetBySiteAndSiteWorkID 根据站点和站点作品ID查询
func (s *Service) GetBySiteAndSiteWorkID(ctx context.Context, siteId int64, siteWorkId string) (*entity2.Work, error) {
	return s.repo.GetBySiteAndSiteWorkID(ctx, siteId, siteWorkId)
}

// ListBySiteAndSiteWorkIDs 批量根据站点和站点作品ID查询
func (s *Service) ListBySiteAndSiteWorkIDs(ctx context.Context, siteIds []int64, siteWorkIds []string) ([]*entity2.Work, error) {
	return s.repo.ListBySiteAndSiteWorkIDs(ctx, siteIds, siteWorkIds)
}

// GetFullWorkInfoByIds 批量获取作品完整信息（含资源、作者、标签、站点）
func (s *Service) GetFullWorkInfoByIds(ctx context.Context, ids []int64) ([]*dto2.WorkFullDTO, error) {
	if len(ids) == 0 {
		return []*dto2.WorkFullDTO{}, nil
	}

	// Phase 1: 批量查询作品基础信息
	works, err := s.repo.ListByIds(ctx, ids)
	if err != nil {
		return nil, err
	}
	workMap := make(map[int64]*entity2.Work, len(works))
	for _, w := range works {
		workMap[w.GetID()] = w
	}

	// Phase 2: 批量查询本地作者（按 workId 分组）
	localAuthorMap, err := s.localAuthorBatchReader.ListReWorkAuthor(ctx, ids)
	if err != nil {
		logger.Log.Warnf("批量查询作品本地作者失败,本批作品缺本地作者(workIds %d..%d 共%d个): %v", ids[0], ids[len(ids)-1], len(ids), err)
	}

	// Phase 3: 批量查询站点作者（按 workId 分组）
	siteAuthorMap, err := s.siteAuthorBatchReader.ListSiteAuthorsByWorkIds(ctx, ids)
	if err != nil {
		logger.Log.Warnf("批量查询作品站点作者失败,本批作品缺站点作者(workIds %d..%d 共%d个): %v", ids[0], ids[len(ids)-1], len(ids), err)
	}

	// Phase 4: 批量查询资源（按 workId 分组）
	resourceMap, err := s.resourceBatchReader.ListByWorkIds(ctx, ids)
	if err != nil {
		logger.Log.Warnf("批量查询作品资源失败,本批作品缺资源(workIds %d..%d 共%d个): %v", ids[0], ids[len(ids)-1], len(ids), err)
	}

	// Phase 4.5: 批量查询 resource_store 行 + PersistentStore 记录(从 resource_store 收集 storeId,不读旧列)
	var allResourceIds []int64
	for _, resources := range resourceMap {
		for _, res := range resources {
			allResourceIds = append(allResourceIds, res.GetID())
		}
	}
	resourceStoreMap, err := s.resourceStoreBatchReader.ListStoresByResourceIds(ctx, allResourceIds)
	if err != nil {
		logger.Log.Warnf("批量查询资源 store 挂载失败,本批作品缺 store 信息(resourceIds 共%d个): %v", len(allResourceIds), err)
	}
	var allStoreIds []int64
	storeIdSet := make(map[int64]bool)
	for _, rsList := range resourceStoreMap {
		for _, rs := range rsList {
			if rs.StoreID > 0 && !storeIdSet[rs.StoreID] {
				storeIdSet[rs.StoreID] = true
				allStoreIds = append(allStoreIds, rs.StoreID)
			}
		}
	}
	storeMap := make(map[int64]*entity2.PersistentStore)
	if len(allStoreIds) > 0 {
		stores, err := s.storeBatchReader.GetByIds(ctx, allStoreIds)
		if err != nil {
			logger.Log.Warnf("批量查询 persistent_store 失败,本批作品缺 store 实体(storeIds 共%d个): %v", len(allStoreIds), err)
		}
		for _, st := range stores {
			storeMap[st.GetID()] = st
		}
	}

	// Phase 5: 批量查询本地标签ID → 本地标签实体
	localTagIdMap, err := s.reWorkTagBatchReader.ListLocalTagIdsByWorkIds(ctx, ids)
	if err != nil {
		logger.Log.Warnf("批量查询作品本地标签关联失败,本批作品缺本地标签(workIds %d..%d 共%d个): %v", ids[0], ids[len(ids)-1], len(ids), err)
	}
	var allLocalTagIds []int64
	for _, tagIds := range localTagIdMap {
		allLocalTagIds = append(allLocalTagIds, tagIds...)
	}
	localTagEntityMap := make(map[int64]*entity2.LocalTag)
	if len(allLocalTagIds) > 0 {
		localTagEntities, err := s.localTagBatchReader.ListByIds(ctx, allLocalTagIds)
		if err != nil {
			logger.Log.Warnf("批量查询本地标签实体失败,本批作品缺本地标签(localTagIds 共%d个): %v", len(allLocalTagIds), err)
		}
		for _, t := range localTagEntities {
			localTagEntityMap[t.GetID()] = t
		}
	}

	// Phase 6: 批量查询站点标签ID → 站点标签实体
	siteTagIdMap, err := s.reWorkTagBatchReader.ListSiteTagIdsByWorkIds(ctx, ids)
	if err != nil {
		logger.Log.Warnf("批量查询作品站点标签关联失败,本批作品缺站点标签(workIds %d..%d 共%d个): %v", ids[0], ids[len(ids)-1], len(ids), err)
	}
	var allSiteTagIds []int64
	for _, tagIds := range siteTagIdMap {
		allSiteTagIds = append(allSiteTagIds, tagIds...)
	}
	siteTagEntityMap := make(map[int64]*entity2.SiteTag)
	if len(allSiteTagIds) > 0 {
		siteTagEntities, err := s.siteTagBatchReader.ListBySiteTagIds(ctx, allSiteTagIds)
		if err != nil {
			logger.Log.Warnf("批量查询站点标签实体失败,本批作品缺站点标签(siteTagIds 共%d个): %v", len(allSiteTagIds), err)
		}
		for _, t := range siteTagEntities {
			siteTagEntityMap[t.GetID()] = t
		}
	}

	// Phase 6.5: 补充加载站点标签关联的本地标签
	var extraLocalTagIds []int64
	for _, st := range siteTagEntityMap {
		if st.LocalTagID.Valid && st.LocalTagID.Int64 > 0 {
			if _, exists := localTagEntityMap[st.LocalTagID.Int64]; !exists {
				extraLocalTagIds = append(extraLocalTagIds, st.LocalTagID.Int64)
			}
		}
	}
	if len(extraLocalTagIds) > 0 {
		extraLocalTags, err := s.localTagBatchReader.ListByIds(ctx, extraLocalTagIds)
		if err != nil {
			logger.Log.Warnf("批量查询站点标签关联的本地标签失败,站点标签缺本地标签(localTagIds 共%d个): %v", len(extraLocalTagIds), err)
		}
		for _, lt := range extraLocalTags {
			localTagEntityMap[lt.GetID()] = lt
		}
	}

	// Phase 7: 批量查询站点
	var siteIds []int64
	siteIdSet := make(map[int64]bool)
	for _, w := range works {
		if w.SiteID.Valid && w.SiteID.Int64 > 0 && !siteIdSet[w.SiteID.Int64] {
			siteIdSet[w.SiteID.Int64] = true
			siteIds = append(siteIds, w.SiteID.Int64)
		}
	}
	siteEntityMap := make(map[int64]*entity2.Site)
	if len(siteIds) > 0 {
		siteEntities, err := s.siteBatchReader.ListByIds(ctx, siteIds)
		if err != nil {
			logger.Log.Warnf("批量查询站点失败,本批作品与站点标签缺站点(siteIds 共%d个): %v", len(siteIds), err)
		}
		for _, site := range siteEntities {
			siteEntityMap[site.GetID()] = site
		}
	}

	// Phase 8: 组装结果
	result := make([]*dto2.WorkFullDTO, 0, len(ids))
	for _, id := range ids {
		work, ok := workMap[id]
		if !ok {
			continue
		}
		fullDTO := dto2.NewWorkFullDTO(work)

		// 本地作者
		if authors, ok := localAuthorMap[id]; ok && len(authors) > 0 {
			fullDTO.LocalAuthors = authors
		}

		// 站点作者
		if authors, ok := siteAuthorMap[id]; ok && len(authors) > 0 {
			fullDTO.SiteAuthors = authors
		}

		// 站点
		if work.SiteID.Valid && work.SiteID.Int64 > 0 {
			if site, ok := siteEntityMap[work.SiteID.Int64]; ok {
				fullDTO.Site = dto2.NewSiteDTO(site)
			}
		}

		// 本地标签 / 站点标签条目按唯一标签去重：关联唯一键含 ns（同作品同标签多 ns = 多条关联行），
		// 而标签条目不携带 ns（ns 属关联行，由 reWorkTag.ListByWorkId 原始关联返回）——按关联行
		// 展开会产出全同条目，须收敛为每唯一标签一条。作者侧相反：Ranked 条目携带 role，
		// 同作者多 role = 多条目（每关联行一条，见 render_context_convert 注释）
		if tagIds, ok := localTagIdMap[id]; ok && len(tagIds) > 0 {
			seenLocalTagIds := make(map[int64]struct{}, len(tagIds))
			fullDTO.LocalTags = make([]*sdkdto.LocalTagDTO, 0, len(tagIds))
			for _, tagId := range tagIds {
				if _, dup := seenLocalTagIds[tagId]; dup {
					continue
				}
				seenLocalTagIds[tagId] = struct{}{}
				if tag, ok := localTagEntityMap[tagId]; ok {
					fullDTO.LocalTags = append(fullDTO.LocalTags, dto2.NewLocalTagDTO(tag))
				}
			}
		}

		// 站点标签
		if tagIds, ok := siteTagIdMap[id]; ok && len(tagIds) > 0 {
			seenSiteTagIds := make(map[int64]struct{}, len(tagIds))
			fullDTO.SiteTags = make([]*dto2.SiteTagFullDTO, 0, len(tagIds))
			for _, tagId := range tagIds {
				if _, dup := seenSiteTagIds[tagId]; dup {
					continue
				}
				seenSiteTagIds[tagId] = struct{}{}
				if tag, ok := siteTagEntityMap[tagId]; ok {
					stDTO := dto2.NewSiteTagFullDTO(tag)
					if tag.SiteID.Valid && tag.SiteID.Int64 > 0 {
						if site, ok := siteEntityMap[tag.SiteID.Int64]; ok {
							stDTO.Site = dto2.NewSiteDTO(site)
						}
					}
					if tag.LocalTagID.Valid && tag.LocalTagID.Int64 > 0 {
						if localTag, ok := localTagEntityMap[tag.LocalTagID.Int64]; ok {
							stDTO.LocalTag = dto2.NewLocalTagDTO(localTag)
						}
					}
					fullDTO.SiteTags = append(fullDTO.SiteTags, stDTO)
				}
			}
		}

		// 资源(从 resource_store 组装,不读旧列)
		if resources, ok := resourceMap[id]; ok && len(resources) > 0 {
			res := resources[0]
			rsList := resourceStoreMap[res.GetID()]
			fullDTO.Resource = dto2.NewResourceFullDTO(res, rsList, storeMap)
		}

		result = append(result, fullDTO)
	}

	return result, nil
}

// ListRankedLocalAuthorWithWorkIdByWorkIds 根据作品ID列表获取带排名的本地作者
func (s *Service) ListRankedLocalAuthorWithWorkIdByWorkIds(ctx context.Context, workIds []int64) ([]*dto2.RankedLocalAuthor, error) {
	if len(workIds) == 0 {
		return []*dto2.RankedLocalAuthor{}, nil
	}
	// 获取作品列表
	works, err := s.repo.ListByIds(ctx, workIds)
	if err != nil {
		return nil, err
	}

	// 收集所有本地作者ID
	authorMap := make(map[int64]*dto2.RankedLocalAuthor)
	// 作者 DB id → 头像 store 行引用（循环内实体已持有，收集供组装后批量解析头像路径）
	avatarStoreIds := make(map[int64]int64)
	for _, work := range works {
		if work.LocalAuthorID.Valid && work.LocalAuthorID.Int64 > 0 {
			localAuthorId := work.LocalAuthorID.Int64
			if _, exists := authorMap[localAuthorId]; !exists {
				localAuthor, err := s.localAuthorReader.GetById(ctx, localAuthorId)
				if err == nil && localAuthor != nil {
					authorMap[localAuthorId] = &dto2.RankedLocalAuthor{
						Author: *dto2.NewLocalAuthorDTO(localAuthor),
					}
					if localAuthor.AvatarStoreID.Valid && localAuthor.AvatarStoreID.Int64 > 0 {
						avatarStoreIds[localAuthorId] = localAuthor.AvatarStoreID.Int64
					}
				}
			}
		}
	}

	// 批量解析头像路径（软删/未完成行不产出路径）
	if len(avatarStoreIds) > 0 {
		storeIds := make([]int64, 0, len(avatarStoreIds))
		for _, storeId := range avatarStoreIds {
			storeIds = append(storeIds, storeId)
		}
		stores, err := s.storeBatchReader.GetByIds(ctx, storeIds)
		if err != nil {
			return nil, err
		}
		avatarPaths := dto2.AvatarFilePathByStoreID(stores)
		for authorId, ranked := range authorMap {
			if storeId, ok := avatarStoreIds[authorId]; ok {
				ranked.AvatarFilePath = avatarPaths[storeId]
			}
		}
	}

	// 转换为列表
	result := make([]*dto2.RankedLocalAuthor, 0, len(authorMap))
	for _, author := range authorMap {
		result = append(result, author)
	}
	return result, nil
}

// UpdateLastView 批量更新作品最后使用时间
func (s *Service) UpdateLastView(ctx context.Context, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	return s.repo.UpdateLastViewBatch(ctx, ids, util.GetCurrentTimestamp())
}

// ErrWorkIdRequired 错误定义
var (
	ErrWorkIdRequired = &pkgerr.BusinessError{Code: 400, Message: "更新作品失败，id不能为空"}
	ErrWorkNotFound   = &pkgerr.BusinessError{Code: 404, Message: "作品不存在"}
)

// siteOrderSyncTimeout 原站序拉取超时（网络调用，须事务外异步）
const siteOrderSyncTimeout = 30 * time.Second

// sortAggEnv 原站序聚合同步门控的环境变量名
const sortAggEnv = "LIBSQ_SORT_AGG"

// sortAggEnvEnabled 门控取值解析（进程启动时一次读取、运行期恒定；测试可直接以
// t.Setenv 驱动）：默认启用——方案阶段4 终验通过并经用户批准转正（2026-12）；
// LIBSQ_SORT_AGG 取明确「关」值（0/false/off/no，大小写不敏感）时显式关闭，排序
// 同步回退 syncSiteSortOrders 基线路径，行为与 5972d5cb 逐字节一致。其余取值（含
// 未设置与 1）均为启用——聚合只改同步编排不改数据语义，回退面收口在「显式关得掉」
// （正确性不变量与测试映射见 runs/20261217-大批量任务执行吞吐/stage3-sort-agg/design.md）
func sortAggEnvEnabled() bool {
	switch strings.ToLower(os.Getenv(sortAggEnv)) {
	case "0", "false", "off", "no":
		return false
	}
	return true
}

// sortAggEnabled 原站序聚合同步候选门控（方案阶段3 引入，减少重复全序同步与写回）
var sortAggEnabled = sortAggEnvEnabled()

// probeSortTrack 排序后台收尾测点：登记一条在途排序收尾（作品集排序待办入队），返回
// 注销函数——收尾完成/失败/panic 均经调用方 defer 注销，计数归零发 sort_drained，
// 供基线轮次量化「排序待办从入队到归零」。probe 未启用返回 nil、零开销
func (s *Service) probeSortTrack(kind string, taskId int64) func() {
	if !probe.On() {
		return nil
	}
	n := s.sortInflightProbe.Add(1)
	probe.Emit("sort_enqueue", map[string]any{"kind": kind, "task_id": taskId, "inflight": n})
	start := time.Now()
	return func() {
		n := s.sortInflightProbe.Add(-1)
		fields := map[string]any{"kind": kind, "task_id": taskId, "dur_ms": probe.Ms(time.Since(start)), "inflight": n}
		probe.Emit("sort_done", fields)
		if n == 0 {
			probe.Emit("sort_drained", map[string]any{"kind": kind})
		}
	}
}

// SaveWorkInfo 保存作品及全部周边数据，返回作品内部 DB ID。
// 任务领域字段（站点归属/插件身份）在作品任务领域行 workTask
func (s *Service) SaveWorkInfo(ctx context.Context, task *entity2.Task, workTask *entity2.WorkTask, workResp *sdkdto.WorkResponse) (int64, error) {
	var workId int64
	err := s.transactor.ExecInTransaction(ctx, func(txCtx context.Context) error {
		var err error
		workId, err = s.saveWorkInfoInTx(txCtx, task, workTask, workResp)
		return err
	})
	if err != nil {
		return workId, err
	}
	s.AfterSaveWorkInfoCommitted(workTask, workResp)
	return workId, nil
}

// SaveWorkInfoInTx 只执行作品信息保存的事务内部分（调用方已在事务上下文中、并负责
// 提交后才调用 AfterSaveWorkInfoCommitted）：不自行开事务、不发入库事件/异步同步。
func (s *Service) SaveWorkInfoInTx(ctx context.Context, task *entity2.Task, workTask *entity2.WorkTask, workResp *sdkdto.WorkResponse) (int64, error) {
	return s.saveWorkInfoInTx(ctx, task, workTask, workResp)
}

// AfterSaveWorkInfoCommitted 作品信息业务事务成功提交后的异步副作用（网络调用须事务外）。
func (s *Service) AfterSaveWorkInfoCommitted(workTask *entity2.WorkTask, workResp *sdkdto.WorkResponse) {
	if workResp == nil {
		return
	}
	// 事务提交后异步拉取原站序写 site_sort_order：网络调用须事务外（MaxOpenConns=1 死锁），异步不阻塞入库流程。
	// LIBSQ_SORT_AGG 门控（默认启用）：按 (站点, 作品集) 聚合同集多次导入为串行 diff 同步循环（减少重复
	// 全序同步与全树 CASE 写回）；显式关闭（LIBSQ_SORT_AGG=0 等关值）时保持 5972d5cb 基线路径逐字节不变
	if s.workSetOrderFetcher != nil && len(workResp.WorkSets) > 0 {
		if sortAggEnabled {
			s.enqueueSiteOrderSync(workTask, workResp)
		} else {
			go s.syncSiteSortOrders(workTask, workResp)
		}
	}
	// 事务提交后异步拉取作品集父集关系，建立层级 + 写 site_sort_order（同上：网络调用须事务外异步）
	if s.workSetRelationFetcher != nil && len(workResp.WorkSets) > 0 {
		go s.syncWorkSetRelations(workTask, workResp)
	}
}

// syncSiteSortOrders 作品入库后异步拉取其所属各 workSet 的原站全序，映射并写 site_sort_order（事务外、带超时）
func (s *Service) syncSiteSortOrders(workTask *entity2.WorkTask, workResp *sdkdto.WorkResponse) {
	untrack := s.probeSortTrack("site_order", workTask.GetID())
	if untrack != nil {
		defer untrack()
	}
	ctx, cancel := context.WithTimeout(context.Background(), siteOrderSyncTimeout)
	defer cancel()
	siteId := workTask.SiteID.Int64
	for _, ws := range workResp.WorkSets {
		if ws.SiteWorkSetId == "" || !workTask.PluginPublicID.Valid {
			continue
		}
		entries, err := s.workSetOrderFetcher.QueryWorkSetOrder(ctx, workTask.PluginPublicID.String, workTask.PluginExtensionID.String, siteId, ws.SiteWorkSetId)
		if err != nil {
			logger.Log.Warnf("拉取作品集原站序失败 siteWorkSetId=%s: %v", ws.SiteWorkSetId, err)
			continue
		}
		if len(entries) == 0 {
			continue
		}
		if err := s.applySiteSortOrders(ctx, siteId, ws.SiteWorkSetId, entries); err != nil {
			logger.Log.Warnf("写入作品集原站序失败 siteWorkSetId=%s: %v", ws.SiteWorkSetId, err)
		}
	}
}

// applySiteSortOrders 映射 siteWorkId→work.id，写该 workSet 的 site_sort_order（仅本站已入库成员）
func (s *Service) applySiteSortOrders(ctx context.Context, siteId int64, siteWorkSetId string, entries []*sdkdto.WorkOrderEntry) error {
	// 查询调用来源标识：随 ctx 传到仓储与 SQL 测点事件，标注本批查询的发起路径
	ctx = probe.WithCaller(ctx, "work.applySiteSortOrders")
	workSet, err := s.workSetWriter.GetBySiteAndSiteWorkSetID(ctx, siteId, siteWorkSetId)
	if err != nil {
		return fmt.Errorf("查询作品集失败: %w", err)
	}
	// 批量映射 siteWorkId → work.id。ListBySiteAndSiteWorkIDs 是 (siteId, siteWorkId) 平行数组语义，
	// 须为每个 siteWorkId 配同一个 siteId，否则 len(siteIds)=1 只查 siteWorkIds[0]
	siteIds := make([]int64, len(entries))
	siteWorkIds := make([]string, 0, len(entries))
	for i, e := range entries {
		siteIds[i] = siteId
		siteWorkIds = append(siteWorkIds, e.SiteWorkId)
	}
	works, err := s.ListBySiteAndSiteWorkIDs(ctx, siteIds, siteWorkIds)
	if err != nil {
		return fmt.Errorf("批量查询作品失败: %w", err)
	}
	siteWorkIdToWorkId := make(map[string]int64, len(works))
	for _, w := range works {
		if w.SiteWorkID.Valid {
			siteWorkIdToWorkId[w.SiteWorkID.String] = w.GetID()
		}
	}
	sortOrders := make(map[int64]int, len(entries))
	for _, e := range entries {
		if workId, ok := siteWorkIdToWorkId[e.SiteWorkId]; ok {
			sortOrders[workId] = int(e.SortOrder)
		}
	}
	if len(sortOrders) == 0 {
		return nil
	}
	return s.reWorkWorkSetWriter.UpdateSiteSortOrders(ctx, workSet.ID, sortOrders)
}

// ========== 原站序聚合同步候选（LIBSQ_SORT_AGG 默认启用；显式关闭时以下代码不触达） ==========
// 机制：按 (站点, 作品集) 键把同集多次导入聚合为至多一个在途同步循环——循环进行中到达的
// 变更置 dirty、收尾复查触发尾随重跑；每轮向插件拉取该集全序后仅与本集成员现态 diff，把
// 差异行（稳态通常恰为本次新入库成员）经 UpdateSiteSortOrdersChangedOnly 定向更新，消除
// 基线每次导入的 21k 键重复映射与全树 CASE 写回。正确性不变量与测试映射见
// runs/20261217-大批量任务执行吞吐/stage3-sort-agg/design.md

const (
	// siteOrderAggAttempts 单轮 fetch+apply 重试上限（尝试共享该轮 siteOrderSyncTimeout 预算，
	// 与基线单次同步 30s 口径一致）
	siteOrderAggAttempts = 3
	// siteOrderAggAttemptDelay 轮内尝试间隔
	siteOrderAggAttemptDelay = 200 * time.Millisecond
	// siteOrderAggRetryCycles 弃单前的轮间重派上限（首轮失败后再派 ≤3 轮）
	siteOrderAggRetryCycles = 3
	// siteOrderAggRetryDelay 轮间重派间隔
	siteOrderAggRetryDelay = 1 * time.Second
)

// siteOrderAggCell 同一 (站点, 作品集) 的聚合同步单元。running/dirty/retryPending 均由
// sortAggMu 保护：mark 与循环收尾的 dirty 复查同锁，无丢失更新窗；同集循环串行化，
// 旧序写回不可能尾随新序
type siteOrderAggCell struct {
	siteId            int64
	siteWorkSetId     string
	pluginPublicId    string // 插件寻址身份：导入派发在 mark 时携带；恢复扫描单元按站点解析
	pluginExtensionId string
	running           bool
	dirty             bool
	retryPending      bool    // 弃单前重派定时器在途（sortAggWaitIdle 须等待）
	retryLeft         int     // 本失败链剩余轮间重派预算（成功轮归零）
	taskIds           []int64 // 本轮待处理任务 id（首个作 probe task_id；恢复扫描来源为 0）
}

// enqueueSiteOrderSync 候选派发入口：按 workResp 声明的各作品集置 dirty 并惰性启动同步循环，
// 随后触发一次性库态恢复扫描（重启丢窗后的排序待办从库态重建，不变量5）
func (s *Service) enqueueSiteOrderSync(workTask *entity2.WorkTask, workResp *sdkdto.WorkResponse) {
	siteId := workTask.SiteID.Int64
	for _, ws := range workResp.WorkSets {
		if ws.SiteWorkSetId == "" || !workTask.PluginPublicID.Valid {
			continue // 与 syncSiteSortOrders 的逐集过滤一致
		}
		s.markSiteOrderDirty(siteId, ws.SiteWorkSetId, workTask)
	}
	s.recoverPendingSiteOrders()
}

// markSiteOrderDirty 置 dirty 并在无在途循环且无重派定时器时启动同步 goroutine。
// 与循环收尾的 dirty 复查同锁——mark 与收尾竞态时二者必见同一 dirty，变更不丢失
func (s *Service) markSiteOrderDirty(siteId int64, siteWorkSetId string, workTask *entity2.WorkTask) {
	s.sortAggMu.Lock()
	defer s.sortAggMu.Unlock()
	cell := s.sortAggCellLocked(siteId, siteWorkSetId)
	cell.dirty = true
	cell.taskIds = append(cell.taskIds, workTask.GetID())
	if cell.pluginPublicId == "" && workTask.PluginPublicID.Valid {
		// 首个派发任务的插件身份即该集的寻址身份（同集声明只会来自同一插件）
		cell.pluginPublicId = workTask.PluginPublicID.String
		cell.pluginExtensionId = workTask.PluginExtensionID.String
	}
	if !cell.running && !cell.retryPending {
		cell.running = true
		go s.runSiteOrderCycle(cell)
	}
}

// sortAggCellLocked 取（惰性建）聚合单元，须持 sortAggMu
func (s *Service) sortAggCellLocked(siteId int64, siteWorkSetId string) *siteOrderAggCell {
	if s.sortAggCells == nil {
		s.sortAggCells = make(map[string]*siteOrderAggCell)
	}
	key := strconv.FormatInt(siteId, 10) + ":" + siteWorkSetId
	cell, ok := s.sortAggCells[key]
	if !ok {
		cell = &siteOrderAggCell{siteId: siteId, siteWorkSetId: siteWorkSetId}
		s.sortAggCells[key] = cell
	}
	return cell
}

// runSiteOrderCycle 聚合同步循环主体。一轮计一次 sort_enqueue/sort_done（probeSortTrack
// 口径与基线一致，inflight 归零发 sort_drained——聚合后 per-event 语义按 probes.md 允许
// 的方式适配为「每轮一个待办」）。收尾在锁内复查 dirty：聚合期间到达的变更触发尾随重跑，
// 保证最后一次变更之后必有一轮后启动的同步（终态与逐次同步一致）
func (s *Service) runSiteOrderCycle(cell *siteOrderAggCell) {
	for {
		s.sortAggMu.Lock()
		taskId := int64(0)
		if len(cell.taskIds) > 0 {
			taskId = cell.taskIds[0]
		}
		cell.taskIds = nil
		cell.dirty = false
		s.sortAggMu.Unlock()

		untrack := s.probeSortTrack("site_order", taskId)
		err := s.runSiteOrderCycleOnce(cell)
		if untrack != nil {
			untrack()
		}

		s.sortAggMu.Lock()
		if err == nil {
			cell.retryLeft = 0 // 成功轮重置失败链预算
			if cell.dirty {
				s.sortAggMu.Unlock()
				continue
			}
			cell.running = false
			s.sortAggMu.Unlock()
			return
		}
		// 本轮失败：快照已消费 dirty，此处恢复待办并释放 running（重派定时器到点后按
		// dirty 重启循环）；有限重派，预算耗尽弃单——排序留待后续导入的 diff 补齐或下次
		// 进程恢复扫描重建（恢复能力不劣于基线的失败即弃）
		if cell.retryLeft <= 0 {
			cell.retryLeft = siteOrderAggRetryCycles
		} else {
			cell.retryLeft--
		}
		cell.running = false
		if cell.retryLeft == 0 {
			cell.dirty = false
			cell.taskIds = nil
			s.sortAggMu.Unlock()
			logger.Log.Warnf("原站序聚合同步重试耗尽弃单 site=%d siteWorkSetId=%s: %v", cell.siteId, cell.siteWorkSetId, err)
			return
		}
		cell.dirty = true
		cell.retryPending = true
		s.sortAggMu.Unlock()
		time.AfterFunc(siteOrderAggRetryDelay, func() {
			s.sortAggRetryDispatch(cell)
		})
		return
	}
}

// sortAggRetryDispatch 轮间重派定时器回调：仍有待办且无在途循环时重启同步循环
func (s *Service) sortAggRetryDispatch(cell *siteOrderAggCell) {
	s.sortAggMu.Lock()
	cell.retryPending = false
	launch := cell.dirty && !cell.running
	if launch {
		cell.running = true
	}
	s.sortAggMu.Unlock()
	if launch {
		go s.runSiteOrderCycle(cell)
	}
}

// runSiteOrderCycleOnce 单轮同步：解析插件身份 → 拉全序 → diff 写回；轮内重试至多
// siteOrderAggAttempts 次（尝试共享该轮 siteOrderSyncTimeout 预算）
func (s *Service) runSiteOrderCycleOnce(cell *siteOrderAggCell) error {
	ctx, cancel := context.WithTimeout(context.Background(), siteOrderSyncTimeout)
	defer cancel()
	// 插件寻址身份：导入派发的单元在 mark 时携带；恢复扫描的单元按站点从历史作品任务行解析
	// （同一站点的作品集由同一插件提供）。无法解析时本轮收敛跳过，等该站下次导入以正确身份重建
	if cell.pluginPublicId == "" {
		ident, err := s.repo.GetSitePluginIdentity(ctx, cell.siteId)
		if err != nil {
			return fmt.Errorf("解析站点插件身份失败 site=%d: %w", cell.siteId, err)
		}
		if ident == nil || !ident.PluginPublicID.Valid {
			logger.Log.Warnf("站点 %d 无插件身份可寻址，原站序同步跳过 siteWorkSetId=%s", cell.siteId, cell.siteWorkSetId)
			return nil
		}
		cell.pluginPublicId = ident.PluginPublicID.String
		if ident.PluginExtensionID.Valid {
			cell.pluginExtensionId = ident.PluginExtensionID.String
		}
	}
	var lastErr error
	for attempt := 1; attempt <= siteOrderAggAttempts; attempt++ {
		if attempt > 1 {
			select {
			case <-ctx.Done():
				return lastErr
			case <-time.After(siteOrderAggAttemptDelay):
			}
		}
		entries, err := s.workSetOrderFetcher.QueryWorkSetOrder(ctx, cell.pluginPublicId, cell.pluginExtensionId, cell.siteId, cell.siteWorkSetId)
		if err != nil {
			lastErr = fmt.Errorf("拉取作品集原站序失败 siteWorkSetId=%s: %w", cell.siteWorkSetId, err)
			continue
		}
		if len(entries) == 0 {
			return nil // 插件不掌握该集全序：与基线一致不写，成员序保持原状
		}
		if _, err := s.applySiteSortOrdersDiff(ctx, cell.siteId, cell.siteWorkSetId, entries); err != nil {
			lastErr = err
			continue
		}
		return nil
	}
	return lastErr
}

// applySiteSortOrdersDiff 候选核心：读本集成员现态，与插件全序 diff，仅写差异行（取代基线
// applySiteSortOrders 的 21k 键分批映射 + 全树 CASE 写回）。返回写回行数。
// 语义逐条对齐基线 applySiteSortOrders：仅本站活跃成员（仓储 join 过滤）、entries 未含的
// 成员不写、重复 SiteWorkId 条目后值胜出（与基线 map 赋值一致）
func (s *Service) applySiteSortOrdersDiff(ctx context.Context, siteId int64, siteWorkSetId string, entries []*sdkdto.WorkOrderEntry) (int, error) {
	// 查询调用来源标识：随 ctx 传到仓储与 SQL 测点事件（与基线同一 caller 标）
	ctx = probe.WithCaller(ctx, "work.applySiteSortOrders")
	workSet, err := s.workSetWriter.GetBySiteAndSiteWorkSetID(ctx, siteId, siteWorkSetId)
	if err != nil {
		return 0, fmt.Errorf("查询作品集失败: %w", err)
	}
	if workSet == nil {
		return 0, fmt.Errorf("查询作品集失败: 作品集不存在 siteWorkSetId=%s", siteWorkSetId)
	}
	members, err := s.reWorkWorkSetWriter.ListMemberSiteOrderState(ctx, siteId, workSet.GetID())
	if err != nil {
		return 0, fmt.Errorf("查询成员排序现态失败: %w", err)
	}
	target := make(map[string]int64, len(entries))
	for _, e := range entries {
		target[e.SiteWorkId] = e.SortOrder
	}
	diff := make(map[int64]int)
	for _, m := range members {
		if !m.SiteWorkID.Valid {
			continue // 无站点身份键的成员不可能命中任何条目（与基线映射一致）
		}
		t, ok := target[m.SiteWorkID.String]
		if !ok {
			continue // 原站全序不含该成员（已移除/未声明）：与基线一致不写
		}
		if m.SiteSortOrder.Valid && int64(m.SiteSortOrder.Int64) == t {
			continue // 现态已等于目标：零写放大（候选收益的主体）
		}
		diff[m.WorkID] = int(t)
	}
	if len(diff) == 0 {
		return 0, nil
	}
	if err := s.reWorkWorkSetWriter.UpdateSiteSortOrdersChangedOnly(ctx, workSet.GetID(), diff); err != nil {
		return 0, fmt.Errorf("写回原站序差异行失败: %w", err)
	}
	return len(diff), nil
}

// recoverPendingSiteOrders 库态恢复扫描（一次性，失败下次派发重试）：枚举存在原站序缺失
// 成员的 (站点, 作品集) 对并全部置 dirty——重启丢窗后的聚合待办从库态重建，无需持久化队列。
// 插件不掌握的集合空转一轮即收敛，不产生写放大；无插件身份的集合按站点解析，解析失败跳过
func (s *Service) recoverPendingSiteOrders() {
	s.sortAggMu.Lock()
	if s.sortAggSwept {
		s.sortAggMu.Unlock()
		return
	}
	s.sortAggSwept = true // 先置位防并发派发重复扫描；失败在下方复位
	s.sortAggMu.Unlock()

	pairs, err := s.reWorkWorkSetWriter.ListWorkSetsWithMissingSiteOrder(context.Background())
	if err != nil {
		s.sortAggMu.Lock()
		s.sortAggSwept = false
		s.sortAggMu.Unlock()
		logger.Log.Warnf("原站序恢复扫描失败（下次导入派发重试）: %v", err)
		return
	}
	for _, p := range pairs {
		s.sortAggMu.Lock()
		cell := s.sortAggCellLocked(p.SiteID, p.SiteWorkSetID)
		// 该集已有同步在途/待办（running/dirty/retryPending）时跳过：其现态 diff 读会一并
		// 补齐缺失序成员，重复入队只会多出空转尾随轮
		if !cell.running && !cell.dirty && !cell.retryPending {
			cell.dirty = true
			cell.taskIds = append(cell.taskIds, 0) // 恢复扫描来源：task_id=0（probe 对账时区分）
			cell.running = true
			go s.runSiteOrderCycle(cell)
		}
		s.sortAggMu.Unlock()
	}
	if len(pairs) > 0 {
		logger.Log.Infof("原站序恢复扫描完成，重建 %d 个作品集的排序同步待办", len(pairs))
	}
}

// sortAggWaitIdle 等待聚合同步静默（无在途循环、无待处理变更、无重派定时器）——
// 测试确定性收口用，生产代码不得调用；超时返回 false
func (s *Service) sortAggWaitIdle(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		s.sortAggMu.Lock()
		quiet := true
		for _, c := range s.sortAggCells {
			if c.running || c.dirty || c.retryPending {
				quiet = false
				break
			}
		}
		s.sortAggMu.Unlock()
		if quiet {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// syncWorkSetRelations 作品入库后异步拉取其所属各 workSet 的父集关系，建立层级 + 写 site_sort_order（事务外、带超时）
// 对齐 syncSiteSortOrders 的拉取范式（主程序→插件 pull），遍历 workResp.WorkSets 逐集拉取其父集关系
func (s *Service) syncWorkSetRelations(workTask *entity2.WorkTask, workResp *sdkdto.WorkResponse) {
	untrack := s.probeSortTrack("ws_relation", workTask.GetID())
	if untrack != nil {
		defer untrack()
	}
	ctx, cancel := context.WithTimeout(context.Background(), siteOrderSyncTimeout)
	defer cancel()
	siteId := workTask.SiteID.Int64
	for _, ws := range workResp.WorkSets {
		if ws.SiteWorkSetId == "" || !workTask.PluginPublicID.Valid {
			continue
		}
		childWorkSet, err := s.workSetWriter.GetBySiteAndSiteWorkSetID(ctx, siteId, ws.SiteWorkSetId)
		if err != nil {
			logger.Log.Warnf("查询子作品集失败(跳过父集关系同步) siteWorkSetId=%s: %v", ws.SiteWorkSetId, err)
			continue
		}
		parents, err := s.workSetRelationFetcher.QueryWorkSetRelations(ctx, workTask.PluginPublicID.String, workTask.PluginExtensionID.String, siteId, ws.SiteWorkSetId)
		if err != nil {
			logger.Log.Warnf("拉取作品集父集关系失败 siteWorkSetId=%s: %v", ws.SiteWorkSetId, err)
			continue
		}
		if len(parents) == 0 {
			continue
		}
		if err := s.applyWorkSetRelations(ctx, siteId, childWorkSet.ID, parents); err != nil {
			logger.Log.Warnf("写入作品集父集关系失败 siteWorkSetId=%s: %v", ws.SiteWorkSetId, err)
		}
	}
}

// applyWorkSetRelations upsert 父集实体、建立父子关系（事务内环路检测）、写 site_sort_order
// 初始本地序 sort_order 取原站序（SaveRelation 的 OnConflict DoNothing 保证重复拉取不覆盖用户后续拖拽）
func (s *Service) applyWorkSetRelations(ctx context.Context, siteId, childWorkSetId int64, parents []*sdkdto.WorkSetRelationEntry) error {
	validParents := make([]*sdkdto.WorkSetRelationEntry, 0, len(parents))
	parentDTOs := make([]*sdkdto.TaskWorkSetDTO, 0, len(parents))
	for _, p := range parents {
		if p.ParentSiteWorkSetId == "" {
			continue
		}
		validParents = append(validParents, p)
		parentDTOs = append(parentDTOs, &sdkdto.TaskWorkSetDTO{SiteWorkSetId: p.ParentSiteWorkSetId, WorkSetName: p.ParentWorkSetName})
	}
	if len(validParents) == 0 {
		return nil
	}
	return s.transactor.ExecInTransaction(ctx, func(txCtx context.Context) error {
		// upsert 父集实体，回查 DB ID（与 validParents 顺序对齐；父集声明只带名称，逐键按携带列更新）
		parentIds, _, err := s.upsertWorkSets(txCtx, parentDTOs, siteId)
		if err != nil {
			return fmt.Errorf("upsert 父作品集失败: %w", err)
		}
		parentOrders := make(map[int64]int, len(validParents))
		for i, p := range validParents {
			parentDbId := parentIds[i]
			// 环路检测：若 child 已是 parent 的祖先，建 parent→child 会闭合环路，跳过该父
			ancestors, err := s.workSetRelationWriter.CollectAncestorWorkSetIds(txCtx, parentDbId)
			if err != nil {
				return fmt.Errorf("查询父作品集祖先失败(parent=%d): %w", parentDbId, err)
			}
			if slices.Contains(ancestors, childWorkSetId) {
				logger.Log.Warnf("跳过成环的父子关系 parent=%d child=%d", parentDbId, childWorkSetId)
				continue
			}
			// 幂等建立关系：初始 sort_order 取原站序，OnConflict DoNothing 保证重复拉取不覆盖用户后续拖拽
			rel := entity2.NewReWorkSetWorkSet()
			rel.ParentWorkSetID = sql.NullInt64{Int64: parentDbId, Valid: true}
			rel.ChildWorkSetID = sql.NullInt64{Int64: childWorkSetId, Valid: true}
			rel.SortOrder = sql.NullInt64{Int64: p.SortOrder, Valid: true}
			if err := s.workSetRelationWriter.SaveRelation(txCtx, rel); err != nil {
				return fmt.Errorf("建立父子关系失败(parent=%d child=%d): %w", parentDbId, childWorkSetId, err)
			}
			parentOrders[parentDbId] = int(p.SortOrder)
		}
		if len(parentOrders) == 0 {
			return nil
		}
		// 批量写 site_sort_order（覆盖写，支持 re-pull 刷新；不影响本地 sort_order）
		return s.workSetRelationWriter.UpdateSiteSortOrdersForChild(txCtx, childWorkSetId, parentOrders)
	})
}

// saveWorkInfoInTx 事务内执行 SaveWorkInfo 的核心逻辑
func (s *Service) saveWorkInfoInTx(ctx context.Context, task *entity2.Task, workTask *entity2.WorkTask, workResp *sdkdto.WorkResponse) (int64, error) {
	work := dto2.ToWorkEntity(workResp.Work)

	// 确保 SiteID 来自任务（作品任务领域行）
	if workTask.SiteID.Valid {
		work.SiteID = workTask.SiteID
	}

	if !work.SiteID.Valid || work.SiteID.Int64 == 0 {
		return 0, fmt.Errorf("保存作品信息失败，siteId 不能为空，taskId: %d", task.ID)
	}
	if !work.SiteWorkID.Valid || work.SiteWorkID.String == "" {
		return 0, fmt.Errorf("保存作品信息失败，siteWorkId 不能为空，taskId: %d", task.ID)
	}
	siteId := work.SiteID.Int64

	// === Phase 1: upsert 周边主数据 ===
	siteAuthorDBIds, err := s.upsertSiteAuthors(ctx, workResp.SiteAuthors, siteId)
	if err != nil {
		return 0, fmt.Errorf("upsert 站点作者失败: %w", err)
	}
	// 站点作者信息刷新调度（authorInfo 实现，非阻塞契约——内部自行起 goroutine，本事务
	// 不等待；goroutine 内首次库读在单连接上排队至本事务提交后，读到的是已提交状态）
	if s.siteAuthorRefreshScheduler != nil && len(siteAuthorDBIds) > 0 {
		s.siteAuthorRefreshScheduler.OnSiteAuthorsUpserted(siteAuthorDBIds)
	}

	siteTagDBIds, err := s.upsertSiteTags(ctx, workResp.SiteTags, siteId)
	if err != nil {
		return 0, fmt.Errorf("upsert 站点标签失败: %w", err)
	}

	workSetDBIds, sameSiteWorkSetIdx, err := s.upsertWorkSets(ctx, workResp.WorkSets, siteId)
	if err != nil {
		return 0, fmt.Errorf("upsert 作品集失败: %w", err)
	}

	localAuthorDBIds, err := s.resolveLocalAuthors(ctx, workResp.LocalAuthors)
	if err != nil {
		return 0, fmt.Errorf("处理本地作者失败: %w", err)
	}

	localTagDBIds, err := s.resolveLocalTags(ctx, workResp.LocalTags)
	if err != nil {
		return 0, fmt.Errorf("处理本地标签失败: %w", err)
	}
	// === Phase 3: 保存 Work + 关联窄域重建 ===
	// 关联权威随来源（source 列）：插件来源关联按本次声明窄域重建——删「source=PLUGIN 且本次未声明」，
	// 站点移除标签/移出合集时库自动对齐插件声明面；用户来源关联（手动挂联、物理纳入复制）永不触碰。
	// 插件再声明用户已手动挂的同值关联时（唯一键三元组重合）不翻转来源、不重复建行；
	// sort_order 属用户策展不动（PLUGIN 关联删后重插，声明序自然刷新）。
	workId, err := s.saveOrUpdateWork(ctx, work)
	if err != nil {
		return 0, fmt.Errorf("保存作品失败: %w", err)
	}

	// 作者关联：SITE 插件来源窄域重建，LOCAL 增量追加
	if err := s.reWorkAuthorWriter.DeletePluginSiteByWorkId(ctx, workId); err != nil {
		return 0, fmt.Errorf("删除作品插件来源 SITE 作者关联失败: %w", err)
	}
	// 插件声明的 role 直写关联行（role 是关联级维度，不写作者实体行）；维度值归一化，
	// 顺序与 siteAuthorDBIds 一致（upsertSiteAuthors 按 dtos 顺序返回）。
	// role 清单登记与关联写入同事务（ctx 即 SaveWorkInfo 事务上下文），来源 origin=plugin
	siteAuthorRoleNames := make([]string, len(workResp.SiteAuthors))
	for i, a := range workResp.SiteAuthors {
		siteAuthorRoleNames[i] = constant.NormalizeDimensionValue(a.RoleName)
	}
	if err := s.authorRoleInventory.EnsureUsedBatch(ctx, siteAuthorRoleNames, constant.ORIGIN_PLUGIN); err != nil {
		return 0, fmt.Errorf("登记 role 维度清单失败: %w", err)
	}
	siteAuthorLinks := buildSiteAuthorLinks(workId, siteAuthorDBIds, siteAuthorRoleNames)
	if len(siteAuthorLinks) > 0 {
		// OnConflict：插件元数据对同一作者产出多条同 ID DTO 时（upsert 落同一 site_author 行、回查输出重复 DB ID），批内重复折叠为单条关联
		if err := s.reWorkAuthorWriter.SaveBatchOnConflict(ctx, siteAuthorLinks); err != nil {
			return 0, fmt.Errorf("保存作品 SITE 作者关联失败: %w", err)
		}
	}
	// 插件声明的本地作者 role 直写关联行（role 是关联级维度，不写作者实体行）；维度值归一化，
	// 顺序与 localAuthorDBIds 一致（resolveLocalAuthors 按 dtos 顺序返回）。
	// role 清单登记与关联写入同事务（ctx 即 SaveWorkInfo 事务上下文），来源 origin=plugin
	localAuthorRoleNames := make([]string, len(workResp.LocalAuthors))
	for i, a := range workResp.LocalAuthors {
		localAuthorRoleNames[i] = constant.NormalizeDimensionValue(a.GetRoleName())
	}
	if err := s.authorRoleInventory.EnsureUsedBatch(ctx, localAuthorRoleNames, constant.ORIGIN_PLUGIN); err != nil {
		return 0, fmt.Errorf("登记 role 维度清单失败: %w", err)
	}
	localAuthorLinks := buildLocalAuthorLinks(workId, localAuthorDBIds, localAuthorRoleNames)
	if len(localAuthorLinks) > 0 {
		if err := s.reWorkAuthorWriter.SaveBatchOnConflict(ctx, localAuthorLinks); err != nil {
			return 0, fmt.Errorf("保存作品 LOCAL 作者关联失败: %w", err)
		}
	}

	// 标签关联：SITE 插件来源窄域重建，LOCAL 增量追加
	if err := s.reWorkTagWriter.DeletePluginSiteByWorkId(ctx, workId); err != nil {
		return 0, fmt.Errorf("删除作品插件来源 SITE 标签关联失败: %w", err)
	}
	// re_work_tag.namespace 直写插件声明值（namespace 是关联级维度，不经 site_tag 行）；维度值归一化，
	// 顺序与 siteTagDBIds 一致（upsertSiteTags 按 dtos 顺序返回）。
	// ns 清单登记与关联写入同事务（ctx 即 SaveWorkInfo 事务上下文），来源 origin=plugin
	siteTagNamespaces := make([]string, len(workResp.SiteTags))
	for i, t := range workResp.SiteTags {
		siteTagNamespaces[i] = constant.NormalizeDimensionValue(t.Namespace)
	}
	if err := s.tagNamespaceInventory.EnsureUsedBatch(ctx, siteTagNamespaces, constant.ORIGIN_PLUGIN); err != nil {
		return 0, fmt.Errorf("登记 ns 维度清单失败: %w", err)
	}
	siteTagLinks := buildSiteTagLinks(workId, siteTagDBIds, siteTagNamespaces)
	if len(siteTagLinks) > 0 {
		// upsert 冲突（同 work+tag+ns 三元组重合，即插件声明与用户手动挂的关联完全同值）仅刷 update_time
		// 不翻转来源：PLUGIN 行已随窄域删除重插（按本次声明自然刷新），用户手动挂的同值关联保持不动；
		// 插件元数据同 ID 标签 DTO 重复时批内折叠（冲突列 (work_id, site_tag_id, namespace)）
		if err := s.reWorkTagWriter.UpsertBatch(ctx, siteTagLinks, constant.SITE); err != nil {
			return 0, fmt.Errorf("保存作品 SITE 标签关联失败: %w", err)
		}
	}
	localTagLinks := buildLocalTagLinks(workId, localTagDBIds)
	if len(localTagLinks) > 0 {
		if err := s.reWorkTagWriter.SaveBatchOnConflict(ctx, localTagLinks); err != nil {
			return 0, fmt.Errorf("保存作品 LOCAL 标签关联失败: %w", err)
		}
	}

	// 作品集成员关联：插件来源按本次声明窄域重建（未声明的成员关联清理），用户来源关联不动
	if err := s.reWorkWorkSetWriter.DeletePluginByWorkIdExcluding(ctx, workId, workSetDBIds); err != nil {
		return 0, fmt.Errorf("清理作品未声明的插件来源作品集关联失败: %w", err)
	}
	if len(workSetDBIds) > 0 {
		// 各 workSet 当前最大 sort_order，供 buildWorkSetLinks 续排（该 work 排末尾，纠正维度错位不再塌 0）。
		// workSetDBIds 为该 work 声明的少数 workSet，逐个查 max 非典型 N+1。
		maxSortOrders := make(map[int64]int64, len(workSetDBIds))
		for _, wsId := range workSetDBIds {
			maxSort, err := s.reWorkWorkSetWriter.MaxSortOrderByWorkSetId(ctx, wsId)
			if err != nil {
				return 0, fmt.Errorf("查询作品集最大排序失败: %w", err)
			}
			maxSortOrders[wsId] = maxSort
		}
		links := buildWorkSetLinks(workId, workSetDBIds, maxSortOrders)
		if err := s.reWorkWorkSetWriter.SaveBatchOnConflict(ctx, links); err != nil {
			return 0, fmt.Errorf("保存作品作品集关联失败: %w", err)
		}
	}

	// 作品集封面「集无封面才写」（决策2）：求值点在本作品落库与其作品集成员关联建立之后，
	// 故封面指认声明者本作品时必可解析。仅处理本站声明（跨站引用只读挂联，不写新字段/封面）。
	// 已知时序事实：封面指向「同任务中尚未入库的另一件作品」时解析不到 → 静默跳过——本阶段接受的
	// 既有语义，不为封面引入跨作品延迟队列；插件应把封面声明挂在该封面作品自身的作品集声明上。
	s.applyWorkSetCovers(ctx, siteId, workResp.WorkSets, sameSiteWorkSetIdx, workSetDBIds)

	return workId, nil
}

// upsertSiteAuthors 批量处理站点作者声明，返回 DB ID 列表（与 dtos 顺序一致）。
// DTO.SiteKey 缺省（空）或等于作品站点键 = 本站声明（批量 upsert，建行/改行）；声明其他站点键 =
// 跨站引用（find-only 查既有行挂联，不写行不造行，站点键未注册或行不存在报错）
func (s *Service) upsertSiteAuthors(ctx context.Context, dtos []*sdkdto.TaskSiteAuthorDTO, siteId int64) ([]int64, error) {
	if len(dtos) == 0 {
		return nil, nil
	}
	sameDtos, sameIdx, cross, err := partitionCrossSite(ctx, s.siteReader, siteId, dtos,
		func(d *sdkdto.TaskSiteAuthorDTO) string { return d.SiteKey },
		func(d *sdkdto.TaskSiteAuthorDTO) string { return d.SiteAuthorId })
	if err != nil {
		return nil, err
	}
	ids := make([]int64, len(dtos))
	if len(cross) > 0 {
		crossIds, err := s.resolveCrossSiteRefs(ctx, cross, "站点作者", "siteAuthorId",
			func(ctx context.Context, siteId int64, siteAuthorIds []string) (map[string]int64, error) {
				existing, err := s.siteAuthorWriter.ListBySiteAndSiteAuthorIDs(ctx, siteId, siteAuthorIds)
				if err != nil {
					return nil, err
				}
				idMap := make(map[string]int64, len(existing))
				for _, sa := range existing {
					if sa.SiteAuthorID.Valid {
						idMap[sa.SiteAuthorID.String] = sa.ID
					}
				}
				return idMap, nil
			})
		if err != nil {
			return nil, err
		}
		for i, id := range crossIds {
			ids[i] = id
		}
	}
	if len(sameDtos) > 0 {
		sameIds, err := s.batchUpsertSiteAuthors(ctx, sameDtos, siteId)
		if err != nil {
			return nil, err
		}
		for j, i := range sameIdx {
			ids[i] = sameIds[j]
		}
	}
	return ids, nil
}

// batchUpsertSiteAuthors 批量 upsert 本站（作品站点）的站点作者，返回 DB ID 列表（与 dtos 顺序一致）
func (s *Service) batchUpsertSiteAuthors(ctx context.Context, dtos []*sdkdto.TaskSiteAuthorDTO, siteId int64) ([]int64, error) {
	if len(dtos) == 0 {
		return nil, nil
	}

	// 批量 DTO → 实体
	entities := make([]*entity2.SiteAuthor, len(dtos))
	siteAuthorIds := make([]string, len(dtos))
	for i, d := range dtos {
		entities[i] = taskSiteAuthorDTOToEntity(d, siteId)
		siteAuthorIds[i] = d.SiteAuthorId
	}

	// 一次批量 upsert
	if err := s.siteAuthorWriter.BatchUpsert(ctx, entities); err != nil {
		return nil, fmt.Errorf("批量 upsert 站点作者失败: %w", err)
	}

	// 一次批量回查获取 DB ID
	existing, err := s.siteAuthorWriter.ListBySiteAndSiteAuthorIDs(ctx, siteId, siteAuthorIds)
	if err != nil {
		return nil, fmt.Errorf("批量回查站点作者失败: %w", err)
	}

	// 构建按 siteAuthorId → DB ID 的 map
	idMap := make(map[string]int64, len(existing))
	for _, sa := range existing {
		if sa.SiteAuthorID.Valid {
			idMap[sa.SiteAuthorID.String] = sa.ID
		}
	}

	// 按 DTO 原始顺序输出
	ids := make([]int64, len(dtos))
	for i, d := range dtos {
		ids[i] = idMap[d.SiteAuthorId]
	}
	return ids, nil
}

// upsertSiteTags 批量处理站点标签声明，返回 DB ID 列表（与 dtos 顺序一致）。
// 站点键语义同 upsertSiteAuthors：缺省/等于作品站点键 = 本站批量 upsert，其他站点键 = 跨站 find-only
func (s *Service) upsertSiteTags(ctx context.Context, dtos []*sdkdto.TaskSiteTagDTO, siteId int64) ([]int64, error) {
	if len(dtos) == 0 {
		return nil, nil
	}
	sameDtos, sameIdx, cross, err := partitionCrossSite(ctx, s.siteReader, siteId, dtos,
		func(d *sdkdto.TaskSiteTagDTO) string { return d.SiteKey },
		func(d *sdkdto.TaskSiteTagDTO) string { return d.SiteTagId })
	if err != nil {
		return nil, err
	}
	ids := make([]int64, len(dtos))
	if len(cross) > 0 {
		crossIds, err := s.resolveCrossSiteRefs(ctx, cross, "站点标签", "siteTagId",
			func(ctx context.Context, siteId int64, siteTagIds []string) (map[string]int64, error) {
				existing, err := s.siteTagWriter.ListBySiteAndSiteTagIDs(ctx, siteId, siteTagIds)
				if err != nil {
					return nil, err
				}
				idMap := make(map[string]int64, len(existing))
				for _, st := range existing {
					if st.SiteTagID.Valid {
						idMap[st.SiteTagID.String] = st.ID
					}
				}
				return idMap, nil
			})
		if err != nil {
			return nil, err
		}
		for i, id := range crossIds {
			ids[i] = id
		}
	}
	if len(sameDtos) > 0 {
		sameIds, err := s.batchUpsertSiteTags(ctx, sameDtos, siteId)
		if err != nil {
			return nil, err
		}
		for j, i := range sameIdx {
			ids[i] = sameIds[j]
		}
	}
	return ids, nil
}

// batchUpsertSiteTags 批量 upsert 本站（作品站点）的站点标签，返回 DB ID 列表（与 dtos 顺序一致）
func (s *Service) batchUpsertSiteTags(ctx context.Context, dtos []*sdkdto.TaskSiteTagDTO, siteId int64) ([]int64, error) {
	if len(dtos) == 0 {
		return nil, nil
	}

	// 批量 DTO → 实体
	entities := make([]*entity2.SiteTag, len(dtos))
	siteTagIds := make([]string, len(dtos))
	for i, d := range dtos {
		entities[i] = taskSiteTagDTOToEntity(d, siteId)
		siteTagIds[i] = d.SiteTagId
	}

	// 一次批量 upsert
	if err := s.siteTagWriter.BatchUpsert(ctx, entities); err != nil {
		return nil, fmt.Errorf("批量 upsert 站点标签失败: %w", err)
	}

	// 一次批量回查获取 DB ID
	existing, err := s.siteTagWriter.ListBySiteAndSiteTagIDs(ctx, siteId, siteTagIds)
	if err != nil {
		return nil, fmt.Errorf("批量回查站点标签失败: %w", err)
	}

	// 构建按 siteTagId → DB ID 的 map
	idMap := make(map[string]int64, len(existing))
	for _, st := range existing {
		if st.SiteTagID.Valid {
			idMap[st.SiteTagID.String] = st.ID
		}
	}

	// 按 DTO 原始顺序输出
	ids := make([]int64, len(dtos))
	for i, d := range dtos {
		ids[i] = idMap[d.SiteTagId]
	}
	return ids, nil
}

// upsertWorkSets 批量处理作品集声明，返回 DB ID 列表（与 dtos 顺序一致）与本站声明的下标集
// （封面「集无封面才写」只处理本站声明，跨站引用只读挂联、不写新字段/封面）。
// 站点键语义同 upsertSiteAuthors：缺省/等于作品站点键 = 本站 upsert，其他站点键 = 跨站 find-only
func (s *Service) upsertWorkSets(ctx context.Context, dtos []*sdkdto.TaskWorkSetDTO, siteId int64) ([]int64, []int, error) {
	if len(dtos) == 0 {
		return nil, nil, nil
	}
	sameDtos, sameIdx, cross, err := partitionCrossSite(ctx, s.siteReader, siteId, dtos,
		func(d *sdkdto.TaskWorkSetDTO) string { return d.SiteKey },
		func(d *sdkdto.TaskWorkSetDTO) string { return d.SiteWorkSetId })
	if err != nil {
		return nil, nil, err
	}
	ids := make([]int64, len(dtos))
	if len(cross) > 0 {
		crossIds, err := s.resolveCrossSiteRefs(ctx, cross, "作品集", "siteWorkSetId",
			func(ctx context.Context, siteId int64, siteWorkSetIds []string) (map[string]int64, error) {
				existing, err := s.workSetWriter.ListBySiteAndSiteWorkSetIDs(ctx, siteId, siteWorkSetIds)
				if err != nil {
					return nil, err
				}
				idMap := make(map[string]int64, len(existing))
				for _, ws := range existing {
					if ws.SiteWorkSetID.Valid {
						idMap[ws.SiteWorkSetID.String] = ws.ID
					}
				}
				return idMap, nil
			})
		if err != nil {
			return nil, nil, err
		}
		for i, id := range crossIds {
			ids[i] = id
		}
	}
	if len(sameDtos) > 0 {
		sameIds, err := s.batchUpsertWorkSets(ctx, sameDtos, siteId)
		if err != nil {
			return nil, nil, err
		}
		for j, i := range sameIdx {
			ids[i] = sameIds[j]
		}
	}
	return ids, sameIdx, nil
}

// batchUpsertWorkSets 逐去重键 upsert 本站（作品站点）的作品集，返回 DB ID 列表（与 dtos 顺序一致）。
// 落法取方案『待实施期定』甲：每条声明按其实际携带的站点侧字段列更新（未携带列不进赋值、保留旧值），
// 直白且不依赖数据库方言；声明条目通常个位数，逐条代价可忽略。
// 同批重复键（同一 siteWorkSetId 在一条声明里出现多次）先合并再 upsert 一次：站点侧字段取第一个
// 携带该字段的条目、名称取首次出现——与「按声明序逐条 upsert（后条未携带的列保留先条写入值）」
// 等价，并天然满足方案边界条件的「第一个带该字段」。
func (s *Service) batchUpsertWorkSets(ctx context.Context, dtos []*sdkdto.TaskWorkSetDTO, siteId int64) ([]int64, error) {
	if len(dtos) == 0 {
		return nil, nil
	}

	// 按首次出现顺序收集去重键，重复键合并为一条声明
	keys := make([]string, 0, len(dtos))
	mergedByKey := make(map[string]*sdkdto.TaskWorkSetDTO, len(dtos))
	for _, d := range dtos {
		if merged, ok := mergedByKey[d.SiteWorkSetId]; ok {
			mergeTaskWorkSetDeclaration(merged, d)
			continue
		}
		keys = append(keys, d.SiteWorkSetId)
		mergedByKey[d.SiteWorkSetId] = cloneTaskWorkSetDeclaration(d)
	}

	// 逐去重键 upsert（只更新该声明实际携带的列）
	for _, key := range keys {
		entity, columns := taskWorkSetDTOToEntity(mergedByKey[key], siteId)
		if err := s.workSetWriter.UpsertPartial(ctx, entity, columns); err != nil {
			return nil, fmt.Errorf("upsert 作品集失败 siteWorkSetId=%s: %w", key, err)
		}
	}

	// 一次批量回查获取 DB ID
	existing, err := s.workSetWriter.ListBySiteAndSiteWorkSetIDs(ctx, siteId, keys)
	if err != nil {
		return nil, fmt.Errorf("批量回查作品集失败: %w", err)
	}

	// 构建按 siteWorkSetId → DB ID 的 map
	idMap := make(map[string]int64, len(existing))
	for _, ws := range existing {
		if ws.SiteWorkSetID.Valid {
			idMap[ws.SiteWorkSetID.String] = ws.ID
		}
	}

	// 按 DTO 原始顺序输出（重复键的多个下标映射到同一 DB ID）
	ids := make([]int64, len(dtos))
	for i, d := range dtos {
		ids[i] = idMap[d.SiteWorkSetId]
	}
	return ids, nil
}

// applyWorkSetCovers 处理本站作品集声明里的封面（「集无封面才写」，决策2）。
// 求值点由 saveWorkInfoInTx 放在本作品落库与其作品集成员关联建立之后，故封面指认声明者本作品时
// 必可解析；封面指向的作品按（站点，站点作品标识）解析到库内行，解析不到或不在集内 → 记 debug、
// 不报错、不中断入库（场景6）。同一集多条封面声明：首次写入后集已有封面，后续声明静默不写，
// 天然满足「取第一个满足条件者」。封面是插件建议，任何失败都不回滚入库。
func (s *Service) applyWorkSetCovers(ctx context.Context, siteId int64, dtos []*sdkdto.TaskWorkSetDTO, sameSiteIdx []int, ids []int64) {
	if s.workSetCoverWriter == nil {
		return // 未注入封面能力（精简装配/历史测试环境）：跳过
	}
	for _, i := range sameSiteIdx {
		if i >= len(dtos) || i >= len(ids) {
			continue
		}
		d := dtos[i]
		// 空串＝未声明封面（封面列只能「未设置才写」，声明面不提供清空封面语义）
		if d.CoverSiteWorkId == nil || *d.CoverSiteWorkId == "" {
			continue
		}
		workSetId := ids[i]
		if workSetId == 0 {
			continue
		}
		coverWork, err := s.repo.GetBySiteAndSiteWorkID(ctx, siteId, *d.CoverSiteWorkId)
		if err != nil || coverWork == nil {
			// 解析不到（同任务中尚未入库/本站无此行）：静默跳过
			logger.Log.Debugf("作品集封面声明解析不到作品，跳过 siteWorkSetId=%s coverSiteWorkId=%s: %v",
				d.SiteWorkSetId, *d.CoverSiteWorkId, err)
			continue
		}
		written, err := s.workSetCoverWriter.SetCoverWorkIfEmpty(ctx, workSetId, coverWork.GetID())
		if err != nil {
			logger.Log.Warnf("写入作品集封面失败（跳过） siteWorkSetId=%s coverSiteWorkId=%s: %v",
				d.SiteWorkSetId, *d.CoverSiteWorkId, err)
			continue
		}
		if !written {
			// 集已有封面（场景5）或所指作品不在传递包含内（场景6）：均不写
			logger.Log.Debugf("作品集封面未写入（已有封面或作品不在集内） siteWorkSetId=%s coverSiteWorkId=%s",
				d.SiteWorkSetId, *d.CoverSiteWorkId)
		}
	}
}

// crossSiteRef 周边数据声明的跨站引用统一形态：dto 在原列表中的下标、声明的站点键与站点侧 ID
type crossSiteRef struct {
	idx        int
	siteKey    string
	siteSideID string
}

// partitionCrossSite 按声明的站点键拆分周边 DTO：缺省（空键）与等于作品站点键的条目为本站声明
// （返回本站子集与各元素在原列表的下标，供调用方还原输出顺序），其余条目为跨站引用。
// 全部条目都未声明站点键时不查询站点行——本站路径零额外查询，行为与纯本站声明时一致
func partitionCrossSite[T any](ctx context.Context, siteReader SiteReader, siteId int64, dtos []T, siteKeyOf func(T) string, sideIdOf func(T) string) ([]T, []int, []crossSiteRef, error) {
	declared := false
	for _, d := range dtos {
		if siteKeyOf(d) != "" {
			declared = true
			break
		}
	}
	sameIdx := make([]int, len(dtos))
	if !declared {
		for i := range dtos {
			sameIdx[i] = i
		}
		return dtos, sameIdx, nil, nil
	}
	// 有声明站点键才需要作品站点键做本站/跨站判定
	site, err := siteReader.GetById(ctx, siteId)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("查询作品所属站点失败 siteId=%d: %w", siteId, err)
	}
	same := make([]T, 0, len(dtos))
	var cross []crossSiteRef
	for i, d := range dtos {
		key := siteKeyOf(d)
		if key == "" || key == site.SiteKey {
			same = append(same, d)
			sameIdx[len(same)-1] = i
		} else {
			cross = append(cross, crossSiteRef{idx: i, siteKey: key, siteSideID: sideIdOf(d)})
		}
	}
	return same, sameIdx[:len(same)], cross, nil
}

// resolveCrossSiteRefs find-only 解析跨站引用的既有行 DB ID（站点域跨站引用只挂联既有行，
// 不写行不造行——行的身份只能来自其站点的站点侧 ID）。站点键按站点表键寻址解析（站点表为
// SDK identity 注册表的启动投影，未注册键无行即报错）；同站点条目一次批量查行（lookup 返回
// 站点侧 ID → 行 DB ID）；缺行报错并携带站点键与站点侧 ID 供插件定位声明错误。
// 返回 dto 下标 → 行 DB ID
func (s *Service) resolveCrossSiteRefs(ctx context.Context, refs []crossSiteRef, kindLabel, sideIdLabel string, lookup func(ctx context.Context, siteId int64, sideIds []string) (map[string]int64, error)) (map[int]int64, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	// 按站点键分组（保序），同站点一次批量查行
	keys := make([]string, 0, len(refs))
	byKey := make(map[string][]crossSiteRef, len(refs))
	for _, r := range refs {
		if _, ok := byKey[r.siteKey]; !ok {
			keys = append(keys, r.siteKey)
		}
		byKey[r.siteKey] = append(byKey[r.siteKey], r)
	}
	result := make(map[int]int64, len(refs))
	for _, key := range keys {
		site, err := s.siteReader.GetByKey(ctx, key)
		if err != nil || site == nil {
			return nil, fmt.Errorf("跨站引用%s失败: 站点键未注册 siteKey=%s: %v", kindLabel, key, err)
		}
		grp := byKey[key]
		sideIds := make([]string, len(grp))
		for i, r := range grp {
			sideIds[i] = r.siteSideID
		}
		idMap, err := lookup(ctx, site.ID, sideIds)
		if err != nil {
			return nil, fmt.Errorf("跨站引用%s查行失败 siteKey=%s: %w", kindLabel, key, err)
		}
		for _, r := range grp {
			if id, ok := idMap[r.siteSideID]; ok {
				result[r.idx] = id
			} else {
				return nil, fmt.Errorf("跨站引用%s行不存在 siteKey=%s %s=%s", kindLabel, key, sideIdLabel, r.siteSideID)
			}
		}
	}
	return result, nil
}

// resolveLocalAuthors 处理本地作者，返回 DB ID 列表
// ID > 0 时校验存在性；ID == 0 时按名称 find-or-create
func (s *Service) resolveLocalAuthors(ctx context.Context, dtos []*sdkdto.LocalAuthorDTO) ([]int64, error) {
	if len(dtos) == 0 {
		return nil, nil
	}

	// 按 ID 模式和名称模式分组
	var idModeIds []int64
	var nameModeDtos []*sdkdto.LocalAuthorDTO
	for _, d := range dtos {
		if d.Id > 0 {
			idModeIds = append(idModeIds, d.Id)
		} else {
			nameModeDtos = append(nameModeDtos, d)
		}
	}

	// ID 模式：校验存在性并回填缺失的 AuthorName
	var idModeResults []*entity2.LocalAuthor
	if len(idModeIds) > 0 {
		var err error
		idModeResults, err = s.localAuthorBatchReader.ListByIds(ctx, idModeIds)
		if err != nil {
			return nil, fmt.Errorf("查询本地作者失败: %w", err)
		}
		if len(idModeResults) != len(idModeIds) {
			found := make(map[int64]struct{}, len(idModeResults))
			for _, r := range idModeResults {
				found[r.ID] = struct{}{}
			}
			for _, id := range idModeIds {
				if _, ok := found[id]; !ok {
					return nil, fmt.Errorf("本地作者不存在: ID=%d", id)
				}
			}
		}
		// 回填 DTO 中缺失的 AuthorName（插件可能只传了 ID）
		enrichLocalAuthorDTOs(dtos, idModeResults)
	}

	// 名称模式：收集去重名称 → 批量查询 → 创建不存在的
	nameModeIds := make([]int64, 0, len(nameModeDtos))
	if len(nameModeDtos) > 0 {
		// 校验名称有效性
		names := make([]string, 0, len(nameModeDtos))
		nameSet := make(map[string]struct{}, len(nameModeDtos))
		for _, d := range nameModeDtos {
			name := ""
			if d.AuthorName != nil {
				name = *d.AuthorName
			}
			if name == "" {
				return nil, fmt.Errorf("本地作者 ID 为 0 时 AuthorName 不能为空")
			}
			if _, ok := nameSet[name]; !ok {
				names = append(names, name)
				nameSet[name] = struct{}{}
			}
		}

		// 批量查询已有作者
		existing, err := s.localAuthorFindOrCreator.GetByNames(ctx, names)
		if err != nil {
			return nil, fmt.Errorf("查询本地作者失败: %w", err)
		}
		existingMap := make(map[string]int64, len(existing))
		for _, a := range existing {
			if a.AuthorName.Valid {
				existingMap[a.AuthorName.String] = a.ID
			}
		}

		// 创建不存在的作者（已存在的不做任何修改）
		var newAuthors []*entity2.LocalAuthor
		newAuthorNames := make(map[string]*entity2.LocalAuthor)
		for _, d := range nameModeDtos {
			name := *d.AuthorName
			if _, ok := existingMap[name]; ok {
				continue
			}
			// 同名 DTO 可能出现多次，避免重复创建
			if _, dup := newAuthorNames[name]; dup {
				continue
			}

			author := entity2.NewLocalAuthor()
			author.AuthorName = sql.NullString{String: name, Valid: true}
			if d.Introduce != nil && *d.Introduce != "" {
				author.Introduce = sql.NullString{String: *d.Introduce, Valid: true}
			}
			newAuthors = append(newAuthors, author)
			newAuthorNames[name] = author
		}
		if len(newAuthors) > 0 {
			if err := s.localAuthorFindOrCreator.SaveBatch(ctx, newAuthors); err != nil {
				return nil, fmt.Errorf("批量创建本地作者失败: %w", err)
			}
			for name, author := range newAuthorNames {
				existingMap[name] = author.ID
			}
		}

		// 按 DTO 顺序收集 ID
		for _, d := range nameModeDtos {
			if id, ok := existingMap[*d.AuthorName]; ok {
				nameModeIds = append(nameModeIds, id)
			}
		}
	}

	// 按 DTO 原始顺序合并结果
	ids := make([]int64, 0, len(dtos))
	idIdx := 0
	nameIdx := 0
	for _, d := range dtos {
		if d.Id > 0 {
			ids = append(ids, idModeIds[idIdx])
			idIdx++
		} else {
			ids = append(ids, nameModeIds[nameIdx])
			nameIdx++
		}
	}
	return ids, nil
}

// resolveLocalTags 处理本地标签，返回 DB ID 列表
// ID > 0 时校验存在性；ID == 0 时按名称 find-or-create
func (s *Service) resolveLocalTags(ctx context.Context, dtos []*sdkdto.LocalTagDTO) ([]int64, error) {
	if len(dtos) == 0 {
		return nil, nil
	}

	// 按 ID 模式和名称模式分组
	var idModeIds []int64
	var nameModeDtos []*sdkdto.LocalTagDTO
	for _, d := range dtos {
		if d.Id > 0 {
			idModeIds = append(idModeIds, d.Id)
		} else {
			nameModeDtos = append(nameModeDtos, d)
		}
	}

	// ID 模式：校验存在性并回填缺失的 LocalTagName
	var idModeResults []*entity2.LocalTag
	if len(idModeIds) > 0 {
		var err error
		idModeResults, err = s.localTagBatchReader.ListByIds(ctx, idModeIds)
		if err != nil {
			return nil, fmt.Errorf("查询本地标签失败: %w", err)
		}
		if len(idModeResults) != len(idModeIds) {
			found := make(map[int64]struct{}, len(idModeResults))
			for _, r := range idModeResults {
				found[r.ID] = struct{}{}
			}
			for _, id := range idModeIds {
				if _, ok := found[id]; !ok {
					return nil, fmt.Errorf("本地标签不存在: ID=%d", id)
				}
			}
		}
		// 回填 DTO 中缺失的 LocalTagName（插件可能只传了 ID）
		enrichLocalTagDTOs(dtos, idModeResults)
	}

	// 名称模式：收集去重名称 → 批量查询 → 创建不存在的
	nameModeIds := make([]int64, 0, len(nameModeDtos))
	if len(nameModeDtos) > 0 {
		// 校验名称有效性
		names := make([]string, 0, len(nameModeDtos))
		nameSet := make(map[string]struct{}, len(nameModeDtos))
		for _, d := range nameModeDtos {
			name := ""
			if d.LocalTagName != nil {
				name = *d.LocalTagName
			}
			if name == "" {
				return nil, fmt.Errorf("本地标签 ID 为 0 时 LocalTagName 不能为空")
			}
			if _, ok := nameSet[name]; !ok {
				names = append(names, name)
				nameSet[name] = struct{}{}
			}
		}

		// 批量查询已有标签
		existing, err := s.localTagFindOrCreator.GetByNames(ctx, names)
		if err != nil {
			return nil, fmt.Errorf("查询本地标签失败: %w", err)
		}
		existingMap := make(map[string]int64, len(existing))
		for _, t := range existing {
			if t.LocalTagName.Valid {
				existingMap[t.LocalTagName.String] = t.ID
			}
		}

		// 创建不存在的标签（已存在的不做任何修改）
		now := util.GetCurrentTimestamp()
		var newTags []*entity2.LocalTag
		newTagNames := make(map[string]*entity2.LocalTag)
		for _, name := range names {
			if _, ok := existingMap[name]; ok {
				continue
			}
			if _, dup := newTagNames[name]; dup {
				continue
			}
			tag := entity2.NewLocalTag()
			tag.LocalTagName = sql.NullString{String: name, Valid: true}
			tag.BaseLocalTagID = sql.NullInt64{Int64: 0, Valid: true}
			tag.LastUse = sql.NullInt64{Int64: now, Valid: true}
			newTags = append(newTags, tag)
			newTagNames[name] = tag
		}
		if len(newTags) > 0 {
			if err := s.localTagFindOrCreator.SaveBatch(ctx, newTags); err != nil {
				return nil, fmt.Errorf("批量创建本地标签失败: %w", err)
			}
			for name, tag := range newTagNames {
				existingMap[name] = tag.ID
			}
		}

		// 按 DTO 顺序收集 ID
		for _, d := range nameModeDtos {
			if id, ok := existingMap[*d.LocalTagName]; ok {
				nameModeIds = append(nameModeIds, id)
			}
		}
	}

	// 按 DTO 原始顺序合并结果
	ids := make([]int64, 0, len(dtos))
	idIdx := 0
	nameIdx := 0
	for _, d := range dtos {
		if d.Id > 0 {
			ids = append(ids, idModeIds[idIdx])
			idIdx++
		} else {
			ids = append(ids, nameModeIds[nameIdx])
			nameIdx++
		}
	}
	return ids, nil
}

// saveOrUpdateWork 按复合键保存或更新作品。
// 重拉键命中走 Updates 分支时，用户策展字段（nick_name/last_view/local_author_id）不被覆盖依赖
// 双层行为约定：①插件在 WorkResponse.Work 不填三用户字段——ToWorkEntity 携带三字段完整映射且
// gRPC 链逐字段透传（前端用户编辑链依赖该携带，插件填值即写入，无代码防线）；②结构体 Updates 跳零值
// 字段（BaseRepository.Updates 仅更新非零字段），插件未填的字段 Valid=false 属零值被跳过。
// 二者任一破坏（插件填值 / Updates 改全字段写）即保护失效。
func (s *Service) saveOrUpdateWork(ctx context.Context, work *entity2.Work) (int64, error) {
	existing, err := s.repo.GetBySiteAndSiteWorkID(ctx, work.SiteID.Int64, work.SiteWorkID.String)
	if err == nil && existing != nil {
		work.ID = existing.ID
		if err := s.repo.Updates(ctx, work); err != nil {
			return 0, err
		}
		return existing.ID, nil
	}
	if err := s.repo.Create(ctx, work); err != nil {
		return 0, err
	}
	return work.ID, nil
}

// ========== DTO 转换辅助函数 ==========

func taskSiteAuthorDTOToEntity(d *sdkdto.TaskSiteAuthorDTO, siteId int64) *entity2.SiteAuthor {
	return &entity2.SiteAuthor{
		BaseEntity:      &model.BaseEntity{},
		SiteID:          sql.NullInt64{Int64: siteId, Valid: true},
		SiteAuthorID:    sql.NullString{String: d.SiteAuthorId, Valid: true},
		AuthorName:      sql.NullString{String: d.AuthorName, Valid: true},
		FixedAuthorName: sql.NullString{String: d.FixedAuthorName, Valid: d.FixedAuthorName != ""},
		Introduce:       sql.NullString{String: d.Introduce, Valid: d.Introduce != ""},
		Homepage:        sql.NullString{String: d.Homepage, Valid: d.Homepage != ""},
	}
}

func taskSiteTagDTOToEntity(d *sdkdto.TaskSiteTagDTO, siteId int64) *entity2.SiteTag {
	return &entity2.SiteTag{
		BaseEntity:  &model.BaseEntity{},
		SiteID:      sql.NullInt64{Int64: siteId, Valid: true},
		SiteTagID:   sql.NullString{String: d.SiteTagId, Valid: true},
		SiteTagName: sql.NullString{String: d.TagName, Valid: true},
		Description: sql.NullString{String: d.Description, Valid: d.Description != ""},
	}
}

// taskWorkSetDTOToEntity 作品集声明 → 实体，返回实体与本次声明携带的（键冲突时要更新的）列集。
// 站点作者/简介/两个时间按 proto3 optional 的 presence 映射：指针 nil（不填）= 该列不进列集，
// 本次 upsert 保留库中原值；指针非 nil（填了）= 该列进入列集，空串/0 落 NULL（清空）。
// presence 只能看指针非 nil——GetXxx() 对「不填」与「填零值」返回相同零值，不能判 presence。
// 名称每声明覆盖（既有行为），故名称列恒携带；封面不是本实体列，由 applyWorkSetCovers 单独处理。
func taskWorkSetDTOToEntity(d *sdkdto.TaskWorkSetDTO, siteId int64) (*entity2.WorkSet, []string) {
	ws := &entity2.WorkSet{
		BaseEntity:      &model.BaseEntity{},
		SiteID:          sql.NullInt64{Int64: siteId, Valid: true},
		SiteWorkSetID:   sql.NullString{String: d.SiteWorkSetId, Valid: true},
		SiteWorkSetName: sql.NullString{String: d.WorkSetName, Valid: true},
	}
	columns := []string{"site_work_set_name"}
	if d.SiteAuthorId != nil {
		ws.SiteAuthorID = sql.NullString{String: *d.SiteAuthorId, Valid: *d.SiteAuthorId != ""}
		columns = append(columns, "site_author_id")
	}
	if d.SiteWorkSetDescription != nil {
		ws.SiteWorkSetDescription = sql.NullString{String: *d.SiteWorkSetDescription, Valid: *d.SiteWorkSetDescription != ""}
		columns = append(columns, "site_work_set_description")
	}
	if d.SiteUploadTime != nil {
		ws.SiteUploadTime = sql.NullInt64{Int64: *d.SiteUploadTime, Valid: *d.SiteUploadTime != 0}
		columns = append(columns, "site_upload_time")
	}
	if d.SiteUpdateTime != nil {
		ws.SiteUpdateTime = sql.NullInt64{Int64: *d.SiteUpdateTime, Valid: *d.SiteUpdateTime != 0}
		columns = append(columns, "site_update_time")
	}
	return ws, columns
}

// cloneTaskWorkSetDeclaration 复制一条作品集声明的标识与站点侧字段（合并重复键时不改调用方 DTO）
func cloneTaskWorkSetDeclaration(d *sdkdto.TaskWorkSetDTO) *sdkdto.TaskWorkSetDTO {
	out := &sdkdto.TaskWorkSetDTO{
		SiteWorkSetId: d.SiteWorkSetId,
		WorkSetName:   d.WorkSetName,
		SiteKey:       d.SiteKey,
	}
	if d.SiteAuthorId != nil {
		v := *d.SiteAuthorId
		out.SiteAuthorId = &v
	}
	if d.SiteWorkSetDescription != nil {
		v := *d.SiteWorkSetDescription
		out.SiteWorkSetDescription = &v
	}
	if d.SiteUploadTime != nil {
		v := *d.SiteUploadTime
		out.SiteUploadTime = &v
	}
	if d.SiteUpdateTime != nil {
		v := *d.SiteUpdateTime
		out.SiteUpdateTime = &v
	}
	if d.CoverSiteWorkId != nil {
		v := *d.CoverSiteWorkId
		out.CoverSiteWorkId = &v
	}
	return out
}

// mergeTaskWorkSetDeclaration 同批重复键合并：各可选字段保留第一个携带者的值，名称保留首次出现
// （方案边界条件「站点侧字段取本次声明中第一个带该字段的条目」）
func mergeTaskWorkSetDeclaration(dst, src *sdkdto.TaskWorkSetDTO) {
	if dst.SiteAuthorId == nil && src.SiteAuthorId != nil {
		v := *src.SiteAuthorId
		dst.SiteAuthorId = &v
	}
	if dst.SiteWorkSetDescription == nil && src.SiteWorkSetDescription != nil {
		v := *src.SiteWorkSetDescription
		dst.SiteWorkSetDescription = &v
	}
	if dst.SiteUploadTime == nil && src.SiteUploadTime != nil {
		v := *src.SiteUploadTime
		dst.SiteUploadTime = &v
	}
	if dst.SiteUpdateTime == nil && src.SiteUpdateTime != nil {
		v := *src.SiteUpdateTime
		dst.SiteUpdateTime = &v
	}
	// 封面取第一个携带该字段的条目（applyWorkSetCovers 按声明序求值，此处保持一致）
	if dst.CoverSiteWorkId == nil && src.CoverSiteWorkId != nil {
		v := *src.CoverSiteWorkId
		dst.CoverSiteWorkId = &v
	}
}

// ========== 关联实体构建辅助函数 ==========

func buildSiteAuthorLinks(workId int64, siteAuthorIds []int64, roleNames []string) []*entity2.ReWorkAuthor {
	links := make([]*entity2.ReWorkAuthor, 0, len(siteAuthorIds))
	for i, authorId := range siteAuthorIds {
		role := ""
		if i < len(roleNames) {
			role = roleNames[i]
		}
		links = append(links, &entity2.ReWorkAuthor{
			BaseEntity:   &model.BaseEntity{},
			AuthorType:   sql.NullInt64{Int64: constant.SITE, Valid: true},
			WorkID:       sql.NullInt64{Int64: workId, Valid: true},
			SiteAuthorID: sql.NullInt64{Int64: authorId, Valid: true},
			RoleName:     role,
			SortOrder:    sql.NullInt64{Int64: int64(i), Valid: true},
			Source:       constant.PLUGIN,
		})
	}
	return links
}

func buildSiteTagLinks(workId int64, siteTagIds []int64, namespaces []string) []*entity2.ReWorkTag {
	links := make([]*entity2.ReWorkTag, 0, len(siteTagIds))
	for i, tagId := range siteTagIds {
		ns := ""
		if i < len(namespaces) {
			ns = namespaces[i]
		}
		links = append(links, &entity2.ReWorkTag{
			BaseEntity: &model.BaseEntity{},
			WorkID:     sql.NullInt64{Int64: workId, Valid: true},
			TagType:    sql.NullInt64{Int64: constant.SITE, Valid: true},
			SiteTagID:  sql.NullInt64{Int64: tagId, Valid: true},
			Namespace:  ns,
			Source:     constant.PLUGIN,
		})
	}
	return links
}

func buildLocalAuthorLinks(workId int64, localAuthorIds []int64, roleNames []string) []*entity2.ReWorkAuthor {
	links := make([]*entity2.ReWorkAuthor, 0, len(localAuthorIds))
	for i, authorId := range localAuthorIds {
		role := ""
		if i < len(roleNames) {
			role = roleNames[i]
		}
		links = append(links, &entity2.ReWorkAuthor{
			BaseEntity:    &model.BaseEntity{},
			AuthorType:    sql.NullInt64{Int64: constant.LOCAL, Valid: true},
			WorkID:        sql.NullInt64{Int64: workId, Valid: true},
			LocalAuthorID: sql.NullInt64{Int64: authorId, Valid: true},
			RoleName:      role,
			SortOrder:     sql.NullInt64{Int64: int64(i), Valid: true},
			Source:        constant.PLUGIN,
		})
	}
	return links
}

func buildLocalTagLinks(workId int64, localTagIds []int64) []*entity2.ReWorkTag {
	links := make([]*entity2.ReWorkTag, 0, len(localTagIds))
	for _, tagId := range localTagIds {
		links = append(links, &entity2.ReWorkTag{
			BaseEntity: &model.BaseEntity{},
			WorkID:     sql.NullInt64{Int64: workId, Valid: true},
			TagType:    sql.NullInt64{Int64: constant.LOCAL, Valid: true},
			LocalTagID: sql.NullInt64{Int64: tagId, Valid: true},
			Source:     constant.PLUGIN,
		})
	}
	return links
}

// buildWorkSetLinks 构造 work→各 workSet 关联；sort_order 按各 workSet 当前 max+1 续排（该 work 排末尾），
// 纠正旧实现用「workSet 下标」当 sort_order 的维度错位（致集内全塌 0）。site_sort_order 留空待插件拉取。
func buildWorkSetLinks(workId int64, workSetIds []int64, maxSortOrders map[int64]int64) []*entity2.ReWorkWorkSet {
	links := make([]*entity2.ReWorkWorkSet, 0, len(workSetIds))
	for _, wsId := range workSetIds {
		rel := entity2.NewReWorkWorkSet()
		rel.WorkID = sql.NullInt64{Int64: workId, Valid: true}
		rel.WorkSetID = sql.NullInt64{Int64: wsId, Valid: true}
		rel.SortOrder = sql.NullInt64{Int64: maxSortOrders[wsId] + 1, Valid: true}
		rel.Source = constant.PLUGIN
		links = append(links, rel)
	}
	return links
}

// enrichLocalAuthorDTOs 用数据库实体回填 DTO 中缺失的 AuthorName
func enrichLocalAuthorDTOs(dtos []*sdkdto.LocalAuthorDTO, entities []*entity2.LocalAuthor) {
	if len(dtos) == 0 || len(entities) == 0 {
		return
	}
	entityMap := make(map[int64]*entity2.LocalAuthor, len(entities))
	for _, e := range entities {
		entityMap[e.GetID()] = e
	}
	for _, d := range dtos {
		if d.Id <= 0 {
			continue
		}
		if d.AuthorName != nil && *d.AuthorName != "" {
			continue
		}
		if e, ok := entityMap[d.Id]; ok && e.AuthorName.Valid {
			d.AuthorName = &e.AuthorName.String
		}
	}
}

// enrichLocalTagDTOs 用数据库实体回填 DTO 中缺失的 LocalTagName
func enrichLocalTagDTOs(dtos []*sdkdto.LocalTagDTO, entities []*entity2.LocalTag) {
	if len(dtos) == 0 || len(entities) == 0 {
		return
	}
	entityMap := make(map[int64]*entity2.LocalTag, len(entities))
	for _, e := range entities {
		entityMap[e.GetID()] = e
	}
	for _, d := range dtos {
		if d.Id <= 0 {
			continue
		}
		if d.LocalTagName != nil && *d.LocalTagName != "" {
			continue
		}
		if e, ok := entityMap[d.Id]; ok && e.LocalTagName.Valid {
			d.LocalTagName = &e.LocalTagName.String
		}
	}
}
