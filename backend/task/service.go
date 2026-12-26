package task

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/library-squirrel/backend/base/logger"
	"github.com/library-squirrel/backend/base/model"
	"github.com/library-squirrel/backend/base/model/dto"
	"github.com/library-squirrel/backend/base/model/entity"
	querypkg "github.com/library-squirrel/backend/base/query"
	"github.com/library-squirrel/backend/database"
	pkgerr "github.com/library-squirrel/backend/error"
	"github.com/library-squirrel/backend/pluginTaskUrlListener"
	"github.com/library-squirrel/backend/route"
	"github.com/library-squirrel/backend/site"
	"github.com/library-squirrel/backend/stickymemory"
	"github.com/library-squirrel/backend/util"
	sdkdto "github.com/lvfeng-z/library-squirrel-sdk/dto"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 错误定义
var (
	ErrUrlNotSupported   = &pkgerr.BusinessError{Code: 400, Message: "url不受支持"}
	ErrNoPluginFound     = &pkgerr.BusinessError{Code: 500, Message: "尝试了所有插件均未成功"}
	ErrSiteKeyRequired   = &pkgerr.BusinessError{Code: 400, Message: "创建任务失败，插件返回的任务信息中缺少站点键"}
	ErrSiteNotFound      = &pkgerr.BusinessError{Code: 400, Message: "创建任务失败，没有找到站点对应的信息"}
	ErrPluginDataInvalid = &pkgerr.BusinessError{Code: 500, Message: "序列化插件保存的pluginData失败"}
	ErrWorkFetchFailed   = &pkgerr.BusinessError{Code: 500, Message: "插件创建任务失败"}
	// ErrChosenCandidateInvalid 交互面显选键未命中该 URL 的候选集（两键联合定位一个扩展点候选）
	ErrChosenCandidateInvalid = &pkgerr.BusinessError{Code: 400, Message: "所选的插件扩展点不在该链接的候选集内"}
)

// StatusUpdate 待持久化的状态变更（包含状态和错误信息）
type StatusUpdate struct {
	Status       TaskStatusEnum
	ErrorMessage sql.NullString
}

// TaskStatusEnum 任务状态枚举，与 taskManager.TaskState 保持一致
type TaskStatusEnum int

const (
	TaskStatusCreated         TaskStatusEnum = 0
	TaskStatusWaiting         TaskStatusEnum = 1
	TaskStatusProcessing      TaskStatusEnum = 2
	TaskStatusPausing         TaskStatusEnum = 3
	TaskStatusPaused          TaskStatusEnum = 4
	TaskStatusStopping        TaskStatusEnum = 5
	TaskStatusFinished        TaskStatusEnum = 6
	TaskStatusFailed          TaskStatusEnum = 7
	TaskStatusPartlyFinished  TaskStatusEnum = 8
	TaskStatusWaitingForInput TaskStatusEnum = 9
)

// MemoryStateProvider 内存任务状态提供者接口
// 由 taskManager.Manager 实现，用于查询时综合内存中的实时状态
type MemoryStateProvider interface {
	// GetTaskStates 获取所有内存中任务的当前状态快照
	// 返回 map[taskId]status，包含父任务和子任务
	GetTaskStates() map[int64]int
}

// isTransientStatus 判断状态是否为瞬态（不会出现在数据库中）。
// Created 不在其列：任务行建立即落 Created，未调度的任务不在内存、以 DB 行为权威状态
// （运行中任务 DB 行恒 Created，内存异态由稳态分支的排除条件消化）
func isTransientStatus(status int) bool {
	switch TaskStatusEnum(status) {
	case TaskStatusWaiting, TaskStatusProcessing,
		TaskStatusPausing, TaskStatusStopping:
		return true
	default:
		return false
	}
}

// Repository 任务仓储接口（由 service 定义需要的数据库操作方法）
type Repository interface {
	// Create 新建（核心行）
	Create(ctx context.Context, task *entity.Task) error
	// CreateBatch 批量新建（核心行）
	CreateBatch(ctx context.Context, tasks []*entity.Task) error
	// Updates 更新（核心行）
	Updates(ctx context.Context, task *entity.Task) error
	// GetById 根据ID获取（核心行）
	GetById(ctx context.Context, id int64) (*entity.Task, error)
	// List 查询列表
	List(ctx context.Context, opt *database.QueryOption) ([]*entity.Task, error)
	// Count 统计数量
	Count(ctx context.Context, opt *database.QueryOption) (int64, error)
	// Delete 删除
	Delete(ctx context.Context, id int64) error
	// Page 分页查询
	Page(ctx context.Context, opt *database.PageOption) (*model.Page[entity.Task], error)
	// QueryParentPage 分页查询父任务（挂作品任务领域表左连接，支持领域列过滤）
	QueryParentPage(ctx context.Context, opt *database.PageOption) (*model.Page[entity.Task], error)
	// RefreshTaskStatus 刷新父任务状态（按子任务状态聚合；叶子/独立任务无子行，无操作）
	RefreshTaskStatus(ctx context.Context, taskId int64) (int64, error)
	// RecomputeParentStatusesFromLeaves 启动时从叶状态重算全部父任务状态
	RecomputeParentStatusesFromLeaves(ctx context.Context) (int64, error)
	ListParentSummaries(ctx context.Context, ids []int64) ([]ParentTaskSummary, error)
	// ListTaskTree 获取任务树列表（核心行圈定 + 领域行双查组装）
	ListTaskTree(ctx context.Context, taskIds []int64, includeStatus ...TaskStatusEnum) (*TaskTreeRows, error)
	// SetTaskTreeStatus 设置任务树状态
	SetTaskTreeStatus(ctx context.Context, taskIds []int64, status TaskStatusEnum, includeStatus ...TaskStatusEnum) (int64, error)
	// ListStatus 查询状态列表
	ListStatus(ctx context.Context, ids []int64) ([]*entity.Task, error)
	// CreateTask 创建任务核心行
	CreateTask(ctx context.Context, task *entity.Task) error
	// CreateWorkTaskForTask 为已落库核心行建作品任务领域行（主键覆写为 taskID）
	CreateWorkTaskForTask(ctx context.Context, taskID int64, wt *entity.WorkTask) error
	// CreateWorkTaskBatch 批量建作品任务领域行（各领域行已持核心行共享主键）
	CreateWorkTaskBatch(ctx context.Context, wts []*entity.WorkTask) error
	// SaveWorkTaskForTask 全字段 UPSERT 作品任务领域行（通用编辑端点用）
	SaveWorkTaskForTask(ctx context.Context, taskID int64, wt *entity.WorkTask) error
	// GetWorkTaskById 按共享主键（=所属任务 id）查询作品任务领域行
	GetWorkTaskById(ctx context.Context, taskID int64) (*entity.WorkTask, error)
	// ListWorkTasksByIds 按共享主键集合批量查询作品任务领域行
	ListWorkTasksByIds(ctx context.Context, ids []int64) (map[int64]*entity.WorkTask, error)
	// ListChildrenTask 查询子任务列表
	ListChildrenTask(ctx context.Context, pid int64) ([]*entity.Task, error)
	// QueryChildrenTaskPage 查询子任务分页（挂作品任务领域表左连接）
	QueryChildrenTaskPage(ctx context.Context, opt *database.PageOption) (*model.Page[entity.Task], error)
	// ListSchedule 查询任务进度列表
	ListSchedule(ctx context.Context, ids []int64) ([]*entity.Task, error)
	// DeleteTask 删除任务（包含子任务：领域行先于核心行）- 批量删除，返回全量被删任务 ID 集
	DeleteTask(ctx context.Context, ids []int64) ([]int64, error)
	// ClearResourceTaskId 批量清空资源行对任务及其子任务的 task_id 引用（删除链前置步）
	ClearResourceTaskId(ctx context.Context, ids []int64) error
	// BatchSetStatus 批量设置任务状态（同时更新 error_message）
	BatchSetStatus(ctx context.Context, statuses map[int64]StatusUpdate) error
	// ListCreationGuardRows 创建状态守卫数据源：按任务 ID 集查核心行并连带所属父行（事务感知，
	// 执行/删除入口解析所属树后核对创建状态；删除事务内复检同源）
	ListCreationGuardRows(ctx context.Context, taskIds []int64) ([]*entity.Task, error)
	// UpdateCreationStatus 批量改写父任务创建状态（仅命中仍处 expected 状态的行；事务感知——
	// 收尾开放执行与最后一批子行写入同一事务）
	UpdateCreationStatus(ctx context.Context, parentIds []int64, expected int, next int) error
	// ListChildIdsBatch 按父行查下一批实际存在的子任务 ID（id 升序、limit 封顶；事务感知——
	// 后台分批清理的批次边界，批查询与该批删除同一事务）
	ListChildIdsBatch(ctx context.Context, pid int64, limit int) ([]int64, error)
	// ListUnfinishedCreationParentIds 启动接管扫描：以部分索引圈定创建状态非可执行的父任务行
	ListUnfinishedCreationParentIds(ctx context.Context) ([]int64, error)
	// ListBySiteAndSiteWorkID 根据站点和站点作品ID查询关联任务列表
	ListBySiteAndSiteWorkID(ctx context.Context, siteId int64, siteWorkId string) ([]*entity.Task, error)
}

// TaskWithWorkTask 任务核心行与其作品任务领域行的成对载体：创建计划的成员与
// 分页/树查询双查后的组装单元（WorkTask 可为 nil——内置类型任务无作品领域行）
type TaskWithWorkTask struct {
	Task     *entity.Task
	WorkTask *entity.WorkTask
}

// taskProgressTreeBuilder 任务进度树构建器，复用通用 TreeBuilder
var taskProgressTreeBuilder = util.NewTreeBuilder[*dto.TaskProgressTreeDTO](
	func(node *dto.TaskProgressTreeDTO) int64 { return node.TaskProgress.Task.Id },
	func(node *dto.TaskProgressTreeDTO) int64 {
		if node.TaskProgress.Task.Pid != nil {
			return *node.TaskProgress.Task.Pid
		}
		return 0
	},
	0,
)

func setTaskProgressTreeChildren(node *dto.TaskProgressTreeDTO, children []*dto.TaskProgressTreeDTO) {
	node.Children = children
}

// buildTaskProgressTree 将任务成对载体列表构建为 TaskProgressTreeDTO 树形结构
func buildTaskProgressTree(pairs []*TaskWithWorkTask) []*dto.TaskProgressTreeDTO {
	if len(pairs) == 0 {
		return nil
	}
	dtos := make([]*dto.TaskProgressTreeDTO, len(pairs))
	for i, pair := range pairs {
		dtos[i] = dto.NewTaskProgressTreeDTO(dto.AssembleTaskDTO(pair.Task, pair.WorkTask, nil))
	}
	return taskProgressTreeBuilder.BuildTree(dtos, setTaskProgressTreeChildren)
}

// WorkFetchProvider 作品拉取提供者接口
// 用于获取插件的作品拉取，解耦 task 模块对 plugin 模块的直接依赖
type WorkFetchProvider interface {
	// GetWorkFetcher 获取作品拉取
	GetWorkFetcher(pluginPublicId, extensionId string) (sdkdto.WorkFetcher, error)
}

// Transactor 事务执行器接口
type Transactor interface {
	ExecInTransaction(ctx context.Context, fn func(ctx context.Context) error) error
}

// TaskTypeRegistry 已知任务类型提供者（taskManager 持执行面策略表实现；延迟注入解决
// 装配时序——TaskService 先于 TaskManager 创建）。nil 时不校验成员资格（仅非空校验）
type TaskTypeRegistry interface {
	// IsKnownTaskType 任务类型是否已注册（执行面策略表成员 ∪ 插件下载类型）
	IsKnownTaskType(taskType string) bool
}

// RunningStopper 运行态任务停止器（taskManager.Manager 实现；延迟注入解决装配时序——
// TaskService 先于 TaskManager 创建）。任务删除链「先停后删」编排依赖
type RunningStopper interface {
	// StopAndWaitTerminal 停止任务树并等待全部内存目标离开运行态（非运行任务快速直通）；
	// timeout 内未完成返回错误（调用方拒绝本次删除，不强行删除——删行但执行继续属不可预期态）
	StopAndWaitTerminal(ctx context.Context, taskIds []int64, timeout time.Duration) error
}

// PageSubscriptionInvalidator 任务页面订阅失效端口（taskManager 订阅中心提供）。
// 任务行增删或筛选相关字段变化可能改变页成员时，由任务模块声明对应范围失效，
// 订阅中心据此合并发送一次页面失效通知。
type PageSubscriptionInvalidator interface {
	// InvalidateChildrenPage 声明指定父任务的子任务页成员可能变化
	InvalidateChildrenPage(parentID int64)
	// InvalidateParentSummaries 声明根任务页（父任务与独立任务）的成员可能变化
	InvalidateParentSummaries()
}

// DisambiguationMemory 交互冲突面显选的粘性记忆读写接口（stickymemory.Service 实现）：
// 多候选冲突时先查记忆，命中即免问直路由；显选且路由成功后按「记住此选择」落记忆。
// 仅交互入口触达，程序化入口不查不写
type DisambiguationMemory interface {
	// Recall 取回一次记忆：命中返回 (显选候选全键, true)，未命中或读取失败返回 ("", false)
	Recall(ctx context.Context, domain, contextKey string) (string, bool)
	// Remember 记住一次显选（同 domain 与 contextKey 重写覆盖）
	Remember(ctx context.Context, domain, contextKey, value string) error
}

// deleteStopWaitTimeout 删除链「先停后删」的停止等待上限（与控制命令 ack 有界等待同量级：
// 任务主体逐文件检查点退出 + 终态即时落盘，正常路径远低于此值）
const deleteStopWaitTimeout = 35 * time.Second

// Service 任务服务
type Service struct {
	repo             Repository
	transactor       Transactor
	workFetchGetter  WorkFetchProvider
	urlListener      *pluginTaskUrlListener.Service
	siteSvc          *site.Service
	memoryProvider   MemoryStateProvider
	taskTypeRegistry TaskTypeRegistry
	runningStopper   RunningStopper
	workDirGetter    func() string
	disambigMemory   DisambiguationMemory
	// pageInvalidator 页面订阅失效端口（延迟注入：taskManager 订阅中心就绪后回填）
	pageInvalidator PageSubscriptionInvalidator
	// cleanupOnce/cleanupRunner 后台分批清理的单例启动面：首次登记放弃树时惰性创建
	// 处理循环（进程生命周期常驻，队列排空后挂起等待下一次登记）
	cleanupOnce   sync.Once
	cleanupRunner *creationCleanupRunner
	// commitProtection 下载提交保护（任务删除入口：存在未收口提交记录/保护范围不确定时
	// 拒绝删除，关联文件与暂存保留待恢复）；由装配层延迟注入
	commitProtection CommitDeleteProtection
}

// CommitDeleteProtection 删除入口的下载提交保护判定（downloadCommit.Service 实现）
type CommitDeleteProtection interface {
	CheckExecutionAllowed(ctx context.Context, taskID int64) error
	TaskProtected(taskID int64) bool
	GloballyBlocked() bool
}

// SetCommitDeleteProtection 注入删除入口的下载提交保护判定
func (s *Service) SetCommitDeleteProtection(p CommitDeleteProtection) {
	s.commitProtection = p
}

// NewService 创建任务服务。workDirGetter 供删除链清理下载暂存目录取 workDir
// （空串=未配置，清理函数容忍跳过）；disambigMemory 为交互面消歧记忆（冲突免问直路由）
func NewService(repo Repository, transactor Transactor, workFetchGetter WorkFetchProvider, urlListener *pluginTaskUrlListener.Service, siteSvc *site.Service, workDirGetter func() string, disambigMemory DisambiguationMemory) *Service {
	return &Service{
		repo:            repo,
		transactor:      transactor,
		workFetchGetter: workFetchGetter,
		urlListener:     urlListener,
		siteSvc:         siteSvc,
		workDirGetter:   workDirGetter,
		disambigMemory:  disambigMemory,
	}
}

// SetMemoryProvider 设置内存任务状态提供者（延迟注入，解决初始化顺序问题）
func (s *Service) SetMemoryProvider(provider MemoryStateProvider) {
	s.memoryProvider = provider
}

// SetTaskTypeRegistry 设置已知任务类型提供者（延迟注入：TaskManager 创建后回填）
func (s *Service) SetTaskTypeRegistry(reg TaskTypeRegistry) {
	s.taskTypeRegistry = reg
}

// SetRunningStopper 设置运行态任务停止器（延迟注入：TaskManager 创建后回填）
func (s *Service) SetRunningStopper(stopper RunningStopper) {
	s.runningStopper = stopper
}

// SetPageSubscriptionInvalidator 设置页面订阅失效端口（延迟注入：taskManager 创建后回填）
func (s *Service) SetPageSubscriptionInvalidator(invalidator PageSubscriptionInvalidator) {
	s.pageInvalidator = invalidator
}

// notifyPageMembershipChanged 任务行增删或可能改变页成员的状态/字段变化发生时，声明受影响页范围失效：
// 根级任务（pid 为空）影响根任务页，子任务影响所属父任务的子页，有子行的任务自身也影响其子页。
// 同一批任务按范围去重，避免集中创建时逐行重复声明失效。
func (s *Service) notifyPageMembershipChanged(tasks ...*entity.Task) {
	if s.pageInvalidator == nil {
		return
	}
	parentPages := false
	childrenPages := make(map[int64]struct{})
	for _, task := range tasks {
		if task == nil {
			continue
		}
		if task.Pid.Valid && task.Pid.Int64 > 0 {
			childrenPages[task.Pid.Int64] = struct{}{}
		} else {
			parentPages = true
		}
		if task.HasChild.Valid && task.HasChild.Bool {
			if id := task.GetID(); id > 0 {
				childrenPages[id] = struct{}{}
			}
		}
	}
	if parentPages {
		s.pageInvalidator.InvalidateParentSummaries()
	}
	for parentID := range childrenPages {
		s.pageInvalidator.InvalidateChildrenPage(parentID)
	}
}

// notifyTreeStatusMembership 任务树状态批量更新可能改变按状态筛选的页成员：
// 按更新前的任务行解析所属父任务后声明对应页范围失效。
func (s *Service) notifyTreeStatusMembership(rows []*entity.Task) {
	if len(rows) == 0 {
		return
	}
	s.notifyPageMembershipChanged(rows...)
}

// buildPageOptionWithMemory 构建 PageOption，综合内存中的任务状态调整查询条件
// 并挂作品任务领域表左连接（领域列过滤经全限定列名引用）
// 瞬态状态：从内存收集匹配 ID → 清除 Status 条件 → 添加 task.id IN (匹配IDs)
// 稳态状态：从内存收集不匹配 ID → 保留 Status 条件 → 追加 task.id NOT IN (不匹配IDs)
// （内存综合条件同样经限定列名引用：连接后 task 与 work_task 同有 id 列，裸 id 产生歧义引用）
func (s *Service) buildPageOptionWithMemory(query TaskQueryDTO, page, pageSize int) (*database.PageOption, error) {
	opt, err := s.buildPageOptionCore(query, page, pageSize)
	if err != nil {
		return nil, err
	}
	opt.Joins = append(opt.Joins, workTaskLeftJoin())
	return opt, nil
}

// buildPageOptionCore 构建 PageOption 的内存状态综合部分（连接子句由外层追加）
func (s *Service) buildPageOptionCore(query TaskQueryDTO, page, pageSize int) (*database.PageOption, error) {
	// 无状态过滤或无内存提供者：标准转换
	if query.Status.Value == nil || s.memoryProvider == nil {
		conv := querypkg.NewConverter(entity.Task{})
		return conv.ToPageOption(query, page, pageSize, nil)
	}

	targetStatus := int(*query.Status.Value)
	states := s.memoryProvider.GetTaskStates()

	if isTransientStatus(targetStatus) {
		// 瞬态：收集内存中匹配的 ID
		var matchingIDs []int64
		for id, state := range states {
			if state == targetStatus {
				matchingIDs = append(matchingIDs, id)
			}
		}

		// 清除 Status 条件（DB 中不存在瞬态）
		query.Status.Value = nil

		conv := querypkg.NewConverter(entity.Task{})
		opt, err := conv.ToPageOption(query, page, pageSize, nil)
		if err != nil {
			return nil, err
		}

		if len(matchingIDs) > 0 {
			vals := make([]any, len(matchingIDs))
			for i, id := range matchingIDs {
				vals[i] = id
			}
			opt.Conditions = append(opt.Conditions, clause.IN{
				Column: clause.Column{Name: "task.id"},
				Values: vals,
			})
		} else {
			// 无匹配任务，返回永假条件（限定列名：查询挂 work_task 左连接，两表同有 id 列）
			opt.Conditions = append(opt.Conditions, clause.Eq{
				Column: clause.Column{Name: "task.id"}, Value: int64(-1),
			})
		}
		return opt, nil
	}

	// 稳态：收集内存中状态不同的 ID（需排除，防止 DB 旧状态干扰）
	var excludeIDs []any
	for id, state := range states {
		if state != targetStatus {
			excludeIDs = append(excludeIDs, id)
		}
	}

	conv := querypkg.NewConverter(entity.Task{})
	opt, err := conv.ToPageOption(query, page, pageSize, nil)
	if err != nil {
		return nil, err
	}

	if len(excludeIDs) > 0 {
		opt.Conditions = append(opt.Conditions, clause.Not(clause.IN{
			Column: clause.Column{Name: "task.id"},
			Values: excludeIDs,
		}))
	}
	return opt, nil
}

// overlayMemoryStates 用内存中的实时状态覆写查询结果中的状态
// 使首次加载即显示正确状态，而非等待推送更新
func (s *Service) overlayMemoryStates(tasks []*entity.Task) {
	if s.memoryProvider == nil || len(tasks) == 0 {
		return
	}
	states := s.memoryProvider.GetTaskStates()
	for _, task := range tasks {
		if state, ok := states[task.GetID()]; ok {
			task.Status = state
		}
	}
}

// GetById 根据ID获取：核心行 + 作品任务领域行成对返回（内置类型无作品领域行，WorkTask 为 nil）
func (s *Service) GetById(ctx context.Context, id int64) (*entity.Task, *entity.WorkTask, error) {
	task, err := s.repo.GetById(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	workTask, err := s.repo.GetWorkTaskById(ctx, id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return task, nil, nil
		}
		return nil, nil, err
	}
	return task, workTask, nil
}

// Save 保存任务：核心行与作品任务领域行成对创建（workTask 为 nil 时仅建核心行）
func (s *Service) Save(ctx context.Context, task *entity.Task, workTask *entity.WorkTask) error {
	if err := s.transactor.ExecInTransaction(ctx, func(txCtx context.Context) error {
		if err := s.repo.Create(txCtx, task); err != nil {
			return err
		}
		if workTask == nil {
			return nil
		}
		return s.repo.CreateWorkTaskForTask(txCtx, task.GetID(), workTask)
	}); err != nil {
		return err
	}
	s.notifyPageMembershipChanged(task)
	return nil
}

// SaveBatch 批量保存任务核心行
func (s *Service) SaveBatch(ctx context.Context, tasks []*entity.Task) error {
	if err := s.repo.CreateBatch(ctx, tasks); err != nil {
		return err
	}
	s.notifyPageMembershipChanged(tasks...)
	return nil
}

// Update 更新任务：核心行走部分更新；作品任务领域行全字段 UPSERT（为 nil 时仅更新核心行）
func (s *Service) Update(ctx context.Context, task *entity.Task, workTask *entity.WorkTask) error {
	if err := s.repo.Updates(ctx, task); err != nil {
		return err
	}
	if workTask != nil {
		if err := s.repo.SaveWorkTaskForTask(ctx, task.GetID(), workTask); err != nil {
			return err
		}
	}
	s.notifyPageMembershipChanged(task)
	return nil
}

// Delete 删除任务
func (s *Service) Delete(ctx context.Context, id int64) error {
	return s.repo.Delete(ctx, id)
}

// List 查询列表
func (s *Service) List(ctx context.Context, opt *database.QueryOption) ([]*entity.Task, error) {
	return s.repo.List(ctx, opt)
}

// Count 统计数量
func (s *Service) Count(ctx context.Context, opt *database.QueryOption) (int64, error) {
	return s.repo.Count(ctx, opt)
}

// Page 分页查询：核心行分页 + 作品任务领域行批量装配
func (s *Service) Page(ctx context.Context, page *model.Page[entity.Task], query TaskQueryDTO) (*model.Page[TaskWithWorkTask], error) {
	opt, err := s.buildPageOptionWithMemory(query, page.PageNumber, page.PageSize)
	if err != nil {
		return nil, err
	}
	result, err := s.repo.Page(ctx, opt)
	if err != nil {
		return nil, err
	}
	s.overlayMemoryStates(result.Data)
	return s.pairWithWorkTasks(ctx, result)
}

// QueryParentPage 分页查询父任务：核心行分页 + 作品任务领域行批量装配
func (s *Service) QueryParentPage(ctx context.Context, page *model.Page[entity.Task], query TaskQueryDTO) (*model.Page[TaskWithWorkTask], error) {
	opt, err := s.buildPageOptionWithMemory(query, page.PageNumber, page.PageSize)
	if err != nil {
		return nil, err
	}
	result, err := s.repo.QueryParentPage(ctx, opt)
	if err != nil {
		return nil, err
	}
	s.overlayMemoryStates(result.Data)
	return s.pairWithWorkTasks(ctx, result)
}

// pairWithWorkTasks 核心行分页批量装配作品任务领域行（双查组装，无领域行处 nil）
func (s *Service) pairWithWorkTasks(ctx context.Context, page *model.Page[entity.Task]) (*model.Page[TaskWithWorkTask], error) {
	if len(page.Data) == 0 {
		return model.NewPage[TaskWithWorkTask](nil, page.DataCount, page.PageNumber, page.PageSize), nil
	}
	ids := make([]int64, 0, len(page.Data))
	for _, t := range page.Data {
		ids = append(ids, t.GetID())
	}
	workTasks, err := s.repo.ListWorkTasksByIds(ctx, ids)
	if err != nil {
		return nil, err
	}
	data := make([]*TaskWithWorkTask, 0, len(page.Data))
	for _, t := range page.Data {
		data = append(data, &TaskWithWorkTask{Task: t, WorkTask: workTasks[t.GetID()]})
	}
	return model.NewPage[TaskWithWorkTask](data, page.DataCount, page.PageNumber, page.PageSize), nil
}

// RefreshTaskStatus 刷新父任务状态（按子任务状态聚合；叶子/独立任务无子行，无操作）
func (s *Service) RefreshTaskStatus(ctx context.Context, taskId int64) (int64, error) {
	return s.repo.RefreshTaskStatus(ctx, taskId)
}

// RecomputeParentStatusesFromLeaves 启动时从叶状态重算全部父任务状态（恢复链写完叶终态后
// 的父状态重聚合；重算中断后下次启动全量重算补齐）。
func (s *Service) RecomputeParentStatusesFromLeaves(ctx context.Context) (int64, error) {
	return s.repo.RecomputeParentStatusesFromLeaves(ctx)
}

// ListParentSummaries 按指定父任务 ID 从持久化子任务恢复显示状态。
func (s *Service) ListParentSummaries(ctx context.Context, ids []int64) ([]ParentTaskSummary, error) {
	return s.repo.ListParentSummaries(ctx, ids)
}

// SetTreeStatus 设置任务树状态
func (s *Service) SetTreeStatus(ctx context.Context, taskIds []int64, status TaskStatusEnum, includeStatus ...TaskStatusEnum) (int64, error) {
	rows, _ := s.repo.ListStatus(ctx, taskIds)
	affected, err := s.repo.SetTaskTreeStatus(ctx, taskIds, status, includeStatus...)
	if err != nil {
		return 0, err
	}
	s.notifyTreeStatusMembership(rows)
	return affected, nil
}

// ListTaskTree 获取任务树列表（核心行 + 领域行双查组装）
func (s *Service) ListTaskTree(ctx context.Context, taskIds []int64, includeStatus ...TaskStatusEnum) (*TaskTreeRows, error) {
	return s.repo.ListTaskTree(ctx, taskIds, includeStatus...)
}

// ListStatus 查询状态列表：核心行批量查 + 作品任务领域行装配为进度 DTO
func (s *Service) ListStatus(ctx context.Context, ids []int64) ([]*dto.TaskProgressDTO, error) {
	tasks, err := s.repo.ListStatus(ctx, ids)
	if err != nil {
		return nil, err
	}
	workTasks, err := s.repo.ListWorkTasksByIds(ctx, ids)
	if err != nil {
		return nil, err
	}
	result := make([]*dto.TaskProgressDTO, len(tasks))
	for i, task := range tasks {
		taskDTO := dto.AssembleTaskDTO(task, workTasks[task.GetID()], nil)
		progressDTO := dto.NewTaskProgressDTO(taskDTO)
		if task.Status == int(TaskStatusFinished) {
			progressDTO.Schedule = new(100)
		}
		result[i] = progressDTO
	}
	return result, nil
}

// CreateTask 创建任务（IPC 入口）：核心行写显式插件下载类型，与作品任务领域行事务内成对落库
func (s *Service) CreateTask(ctx context.Context, req *dto.CreateTaskRequest) (*entity.Task, error) {
	task := &entity.Task{
		BaseEntity: &model.BaseEntity{},
		// pid 外键引用 task.id（无 id=0 行）：req.Pid=0 → NULL=根级任务
		Pid:      sql.NullInt64{Int64: req.Pid, Valid: req.Pid != 0},
		TaskName: sql.NullString{String: req.TaskName, Valid: true},
		HasChild: sql.NullBool{Bool: req.HasChild, Valid: true},
		Status:   int(TaskStatusCreated),
		TaskType: sql.NullString{String: entity.TaskTypePluginDownload, Valid: true},
	}
	// site_id 外键引用 site.id（无 id=0 行）：req.SiteID=0 → NULL=未关联站点。
	// 领域行主键未绑定（落库口 CreateForTask 覆写为核心行 id）
	wt := &entity.WorkTask{BaseEntity: &model.BaseEntity{},
		SiteID:            sql.NullInt64{Int64: int64(req.SiteID), Valid: req.SiteID != 0},
		SiteWorkID:        sql.NullString{String: req.SiteWorkID, Valid: true},
		URL:               sql.NullString{String: req.URL, Valid: true},
		PluginPublicID:    sql.NullString{String: req.PluginPublicID, Valid: true},
		PluginExtensionID: sql.NullString{String: req.PluginExtensionID, Valid: true},
		PluginData:        sql.NullString{String: req.PluginData, Valid: true},
	}
	err := s.transactor.ExecInTransaction(ctx, func(txCtx context.Context) error {
		if err := s.repo.CreateTask(txCtx, task); err != nil {
			return err
		}
		return s.repo.CreateWorkTaskForTask(txCtx, task.GetID(), wt)
	})
	if err != nil {
		return nil, err
	}
	s.notifyPageMembershipChanged(task)
	return task, nil
}

// ErrTaskTypeEmpty 创建内置任务时任务类型为空
var ErrTaskTypeEmpty = &pkgerr.BusinessError{Code: 400, Message: "任务类型为空"}

// ErrTaskTypeUnknown 创建内置任务时任务类型未注册（既非执行面策略类型也非插件下载类型）
var ErrTaskTypeUnknown = &pkgerr.BusinessError{Code: 400, Message: "未知的任务类型"}

// validateBuiltinTaskType 校验内置任务类型：非空 + 成员资格（任务类型注册器已注入时；
// nil 注册器跳过成员校验——装配早期/最小测试装配场景）
func (s *Service) validateBuiltinTaskType(taskType string) error {
	if taskType == "" {
		return ErrTaskTypeEmpty
	}
	if s.taskTypeRegistry != nil && !s.taskTypeRegistry.IsKnownTaskType(taskType) {
		return ErrTaskTypeUnknown
	}
	return nil
}

// CreateBuiltinTask 创建内置类型任务（task_type 非插件下载类型，非插件执行；领域载荷由
// 该类型归属方写自有领域表，任务核心行不承载）。taskName 供任务面板展示。
// 创建后停留 Created，启动/暂停/停止等运行控制与插件任务一致（经 taskManager）。
func (s *Service) CreateBuiltinTask(ctx context.Context, taskType string, taskName string) (*entity.Task, error) {
	taskType = strings.TrimSpace(taskType)
	if err := s.validateBuiltinTaskType(taskType); err != nil {
		return nil, err
	}
	task := &entity.Task{
		BaseEntity: &model.BaseEntity{},
		TaskName:   sql.NullString{String: taskName, Valid: true},
		Status:     int(TaskStatusCreated),
		TaskType:   sql.NullString{String: taskType, Valid: true},
		// 内置任务恒为独立叶子任务：has_child 须落 0 而非 NULL——任务树查询以
		// has_child = 0/1 二值圈定 children/parent，NULL 与两分支皆不匹配（行从树查询消失）
		HasChild: sql.NullBool{Bool: false, Valid: true},
	}
	if err := s.repo.CreateTask(ctx, task); err != nil {
		return nil, err
	}
	s.notifyPageMembershipChanged(task)
	return task, nil
}

// BuiltinTaskChild 内置任务树子任务入参：任务名。
// children 顺序即子任务展示顺序（任务树查询按创建序返回子任务）；领域载荷由建树调用方
// 持子任务 ID 后写入自有领域表
type BuiltinTaskChild struct {
	TaskName string
}

// ErrBuiltinTaskNoChildren 创建内置任务树时子任务为空
var ErrBuiltinTaskNoChildren = &pkgerr.BusinessError{Code: 400, Message: "子任务为空"}

// ErrBuiltinTaskChildrenNoParent 创建内置任务树子任务时父任务 ID 无效
var ErrBuiltinTaskChildrenNoParent = &pkgerr.BusinessError{Code: 400, Message: "父任务 ID 无效"}

// newBuiltinTaskParent 构造内置任务树父容器实体：has_child=1（Valid=true）、pid=NULL、task_type 落值。
// has_child 落 1 而非 NULL——任务树查询以 has_child=0/1 二值圈定 children/parent，NULL 与两分支
// 皆不匹配（行从树查询消失），同 CreateBuiltinTask 的叶子二值落法。
func newBuiltinTaskParent(taskType string, parentName string) *entity.Task {
	return &entity.Task{
		BaseEntity: &model.BaseEntity{},
		TaskName:   sql.NullString{String: parentName, Valid: true},
		Status:     int(TaskStatusCreated),
		TaskType:   sql.NullString{String: taskType, Valid: true},
		HasChild:   sql.NullBool{Bool: true, Valid: true},
	}
}

// newBuiltinTaskChild 构造内置任务树子任务实体：pid=parentID、has_child=false、task_type 落值。
func newBuiltinTaskChild(taskType string, parentID int64, c BuiltinTaskChild) *entity.Task {
	return &entity.Task{
		BaseEntity: &model.BaseEntity{},
		Pid:        sql.NullInt64{Int64: parentID, Valid: true},
		TaskName:   sql.NullString{String: c.TaskName, Valid: true},
		Status:     int(TaskStatusCreated),
		TaskType:   sql.NullString{String: taskType, Valid: true},
		HasChild:   sql.NullBool{Bool: false, Valid: true},
	}
}

// CreateBuiltinTaskTree 创建内置任务树：1 个父容器（task_type=taskType、has_child=true、pid=NULL）
// + N 个子任务（pid=父任务ID、has_child=false、task_type=taskType）。
// 事务内建父得 ID → 回填子 pid；任一步失败整体回滚。返回父任务（含 ID）。
// 父容器为纯聚合节点（has_child=1），无执行面；子任务各自独立执行。
func (s *Service) CreateBuiltinTaskTree(ctx context.Context, taskType string, parentName string, children []BuiltinTaskChild) (*entity.Task, error) {
	taskType = strings.TrimSpace(taskType)
	if err := s.validateBuiltinTaskType(taskType); err != nil {
		return nil, err
	}
	if len(children) == 0 {
		return nil, ErrBuiltinTaskNoChildren
	}
	parent := newBuiltinTaskParent(taskType, parentName)
	err := s.transactor.ExecInTransaction(ctx, func(txCtx context.Context) error {
		if err := s.repo.CreateTask(txCtx, parent); err != nil {
			return err
		}
		parentID := parent.GetID()
		for _, c := range children {
			if err := s.repo.CreateTask(txCtx, newBuiltinTaskChild(taskType, parentID, c)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.notifyPageMembershipChanged(parent)
	return parent, nil
}

// CreateBuiltinTaskParent 创建内置任务树父容器（has_child=true、pid=NULL、task_type 落值）。
// 单独建父供调用方在「子任务入参依赖父任务 ID」的场景——如收件建树先建父任务、落盘共享清单
// 到父任务目录、再建子任务（子任务领域行经父目录路径定位清单）；失败回滚由调用方显式 DeleteTask 整树。
func (s *Service) CreateBuiltinTaskParent(ctx context.Context, taskType string, parentName string) (*entity.Task, error) {
	taskType = strings.TrimSpace(taskType)
	if err := s.validateBuiltinTaskType(taskType); err != nil {
		return nil, err
	}
	parent := newBuiltinTaskParent(taskType, parentName)
	if err := s.repo.CreateTask(ctx, parent); err != nil {
		return nil, err
	}
	s.notifyPageMembershipChanged(parent)
	return parent, nil
}

// CreateBuiltinTaskChildren 在既有父任务下创建内置任务树子任务（pid=parentID、has_child=false、
// task_type 落值），返回创建的子任务（含 ID，供调用方写各自领域行）。children 顺序即子任务展示顺序。
// 非事务——调用方（share Receive 建树）在建子失败时自行 DeleteTask 回滚整树（显式删树语义）。
func (s *Service) CreateBuiltinTaskChildren(ctx context.Context, taskType string, parentID int64, children []BuiltinTaskChild) ([]*entity.Task, error) {
	taskType = strings.TrimSpace(taskType)
	if err := s.validateBuiltinTaskType(taskType); err != nil {
		return nil, err
	}
	if parentID <= 0 {
		return nil, ErrBuiltinTaskChildrenNoParent
	}
	if len(children) == 0 {
		return nil, ErrBuiltinTaskNoChildren
	}
	created := make([]*entity.Task, 0, len(children))
	for _, c := range children {
		child := newBuiltinTaskChild(taskType, parentID, c)
		if err := s.repo.CreateTask(ctx, child); err != nil {
			return nil, err
		}
		created = append(created, child)
	}
	s.notifyPageMembershipChanged(created...)
	return created, nil
}

// DeleteTask 删除任务（包含子任务）- 批量删除
// 删除即放弃执行：无条件先经停止器「停止 + 有界等待终态」再进删除链（暂存即时清理等收尾
// 自然落在停止完成后）——运行态是瞬态、内存权威、不落库，运行判定由停止器按内存目标集
// 自查，非运行任务（不在内存或已终态，含建树回滚删 Created 态树）在其内部快速直通；等待
// 超时拒绝删除（提示稍后重试，不强行删除——删行但执行继续属不可预期态）。
// 手动删除守卫：请求任务解析所属父任务后核对创建状态，创建中或待清理的树拒绝删除
// （未完成树的行集仍在增长、已放弃树归清理入口处置）；删除事务内复检同一守卫，
// 覆盖检查后状态变化。
// 事务内先清 resource.task_id 引用再删任务行：外键强制下引用未清即删行被拒（NULL=非任务产）。
// 提交后清理被删任务（含子任务）的下载暂存目录——暂存目录按任务 ID 派生，生命周期与任务行一致，
// 任务行消亡即失去归属；删除时即时清理，不等启动清扫兜底
func (s *Service) DeleteTask(ctx context.Context, ids []int64) error {
	if err := s.refuseUnfinishedTrees(ctx, ids); err != nil {
		return err
	}
	if err := s.checkCommitProtection(ctx, ids); err != nil {
		return err
	}
	if s.runningStopper != nil {
		if err := s.runningStopper.StopAndWaitTerminal(ctx, ids, deleteStopWaitTimeout); err != nil {
			return err
		}
	}
	var deletedIds []int64
	var membershipRows []*entity.Task
	if rows, rowErr := s.repo.ListCreationGuardRows(ctx, ids); rowErr != nil {
		logger.Log.Warnf("删除任务前读取页成员范围失败: %v", rowErr)
	} else {
		membershipRows = rows
	}
	if err := s.transactor.ExecInTransaction(ctx, func(txCtx context.Context) error {
		if err := s.refuseUnfinishedTrees(txCtx, ids); err != nil {
			return err
		}
		if err := s.repo.ClearResourceTaskId(txCtx, ids); err != nil {
			return err
		}
		deleted, err := s.repo.DeleteTask(txCtx, ids)
		if err != nil {
			return err
		}
		deletedIds = deleted
		return nil
	}); err != nil {
		return err
	}
	// 暂存清理是文件系统副作用，置于事务提交后：事务回滚时任务行仍在，暂存须留给恢复判定。
	// 清理失败不阻断删除——任务行已消亡，残留暂存由启动清扫按任务行缺失回收
	if s.workDirGetter != nil {
		if cerr := CleanupStagingByTaskIds(s.workDirGetter(), deletedIds); cerr != nil {
			logger.Log.Warnf("清理被删任务下载暂存目录失败: %v", cerr)
		}
	}
	if len(membershipRows) > 0 {
		deletedSet := make(map[int64]struct{}, len(deletedIds))
		for _, id := range deletedIds {
			deletedSet[id] = struct{}{}
		}
		affected := make([]*entity.Task, 0, len(membershipRows))
		for _, row := range membershipRows {
			if _, ok := deletedSet[row.GetID()]; ok {
				affected = append(affected, row)
			}
		}
		s.notifyPageMembershipChanged(affected...)
	}
	return nil
}

// checkCommitProtection 删除入口保护：待删任务及其直接子任务任一存在未收口下载提交记录
// （或保护范围无法确定）即拒绝删除，关联文件/暂存保留待恢复。
func (s *Service) checkCommitProtection(ctx context.Context, ids []int64) error {
	if s.commitProtection == nil {
		return nil
	}
	checked := make(map[int64]struct{}, len(ids))
	check := func(id int64) error {
		if _, ok := checked[id]; ok {
			return nil
		}
		checked[id] = struct{}{}
		return s.commitProtection.CheckExecutionAllowed(ctx, id)
	}
	for _, id := range ids {
		if err := check(id); err != nil {
			return fmt.Errorf("任务 %d 存在未收口的下载提交记录或保护范围不确定，暂不能删除: %w", id, err)
		}
		children, err := s.repo.ListChildrenTask(ctx, id)
		if err != nil {
			return fmt.Errorf("查询任务 %d 子任务以核对下载提交保护失败: %w", id, err)
		}
		for _, child := range children {
			if err := check(child.GetID()); err != nil {
				return fmt.Errorf("任务 %d 存在未收口的下载提交记录或保护范围不确定，暂不能删除: %w", child.GetID(), err)
			}
		}
	}
	return nil
}

// refuseUnfinishedTrees 手动删除守卫：按请求任务 ID 解析所属父任务（子任务→所属父，
// 父任务/独立任务→自身），任一所属树的创建状态非可执行（创建中/待清理）即拒绝本次删除。
// 数据经 ListCreationGuardRows 一次取齐（请求行 + 所属父行，事务感知）
func (s *Service) refuseUnfinishedTrees(ctx context.Context, ids []int64) error {
	rows, err := s.repo.ListCreationGuardRows(ctx, ids)
	if err != nil {
		return err
	}
	rowById := make(map[int64]*entity.Task, len(rows))
	for _, row := range rows {
		rowById[row.GetID()] = row
	}
	checked := make(map[int64]struct{}, len(ids))
	blocked := make([]int64, 0)
	for _, id := range ids {
		row := rowById[id]
		if row == nil {
			continue // 行不存在的 ID 交由删除链按既有语义处理
		}
		owner := id
		if row.Pid.Valid && row.Pid.Int64 > 0 {
			owner = row.Pid.Int64
		}
		if _, done := checked[owner]; done {
			continue
		}
		checked[owner] = struct{}{}
		if ownerRow := rowById[owner]; ownerRow != nil && ownerRow.CreationStatus != int(entity.TaskCreationExecutable) {
			blocked = append(blocked, owner)
		}
	}
	if len(blocked) == 0 {
		return nil
	}
	return fmt.Errorf("%w（父任务 %v）", ErrTreeCreationUnfinished, blocked)
}

// openTreeCreation 独立短事务开放执行：已无待写行的父任务收尾（创建中 → 可执行）。
// 仅命中仍处创建中的行，事务失败时状态保持创建中
func (s *Service) openTreeCreation(ctx context.Context, parentId int64) error {
	return s.repo.UpdateCreationStatus(ctx, []int64{parentId}, int(entity.TaskCreationInProgress), int(entity.TaskCreationExecutable))
}

// QueryTreeDataPage 查询任务树数据分页
func (s *Service) QueryTreeDataPage(ctx context.Context, page, pageSize int, queryDTO *TaskQueryDTO) (*dto.TreeDataPageDTO, error) {
	conv := querypkg.NewConverter(entity.Task{})
	opt, err := conv.ToPageOption(queryDTO, page, pageSize, nil)
	if err != nil {
		return nil, err
	}
	opt.Joins = append(opt.Joins, workTaskLeftJoin())

	// 分页查询父任务（has_child=1 OR pid IS NULL，根级任务 pid=NULL）+ 领域行装配
	resultPage, err := s.repo.QueryParentPage(ctx, opt)
	if err != nil {
		return nil, err
	}
	pairPage, err := s.pairWithWorkTasks(ctx, resultPage)
	if err != nil {
		return nil, err
	}

	// 将分页数据构建为 TaskProgressTreeDTO 树
	tree := buildTaskProgressTree(pairPage.Data)

	// 获取 TreeID 和 TreeName（从分页数据中获取）
	var treeID int64
	var treeName string
	if len(pairPage.Data) > 0 {
		treeID = pairPage.Data[0].Task.GetID()
		treeName = pairPage.Data[0].Task.TaskName.String
	}

	return &dto.TreeDataPageDTO{
		TreeID:   treeID,
		TreeName: treeName,
		Total:    pairPage.DataCount,
		Tasks:    tree,
	}, nil
}

// ListChildrenTask 查询子任务列表：核心行 + 作品任务领域行成对装配
func (s *Service) ListChildrenTask(ctx context.Context, pid int64) ([]*TaskWithWorkTask, error) {
	tasks, err := s.repo.ListChildrenTask(ctx, pid)
	if err != nil {
		return nil, err
	}
	return s.attachWorkTasks(ctx, tasks)
}

// ListBySiteAndSiteWorkID 根据站点和站点作品ID查询关联任务列表（核心行 + 领域行成对装配）
func (s *Service) ListBySiteAndSiteWorkID(ctx context.Context, siteId int64, siteWorkId string) ([]*TaskWithWorkTask, error) {
	tasks, err := s.repo.ListBySiteAndSiteWorkID(ctx, siteId, siteWorkId)
	if err != nil {
		return nil, err
	}
	return s.attachWorkTasks(ctx, tasks)
}

// attachWorkTasks 为核心行列表批量装配作品任务领域行（无领域行处 nil）
func (s *Service) attachWorkTasks(ctx context.Context, tasks []*entity.Task) ([]*TaskWithWorkTask, error) {
	if len(tasks) == 0 {
		return make([]*TaskWithWorkTask, 0), nil
	}
	ids := make([]int64, 0, len(tasks))
	for _, t := range tasks {
		ids = append(ids, t.GetID())
	}
	workTasks, err := s.repo.ListWorkTasksByIds(ctx, ids)
	if err != nil {
		return nil, err
	}
	pairs := make([]*TaskWithWorkTask, 0, len(tasks))
	for _, t := range tasks {
		pairs = append(pairs, &TaskWithWorkTask{Task: t, WorkTask: workTasks[t.GetID()]})
	}
	return pairs, nil
}

// QueryChildrenTaskPage 查询子任务分页：核心行分页 + 作品任务领域行批量装配
func (s *Service) QueryChildrenTaskPage(ctx context.Context, page *model.Page[entity.Task], query TaskQueryDTO) (*model.Page[TaskWithWorkTask], error) {
	opt, err := s.buildPageOptionWithMemory(query, page.PageNumber, page.PageSize)
	if err != nil {
		return nil, err
	}
	result, err := s.repo.QueryChildrenTaskPage(ctx, opt)
	if err != nil {
		return nil, err
	}
	s.overlayMemoryStates(result.Data)
	return s.pairWithWorkTasks(ctx, result)
}

// EnrichTaskProgressTreePage 将核心行+领域行成对分页丰富为 TaskProgressTreeDTO 分页
// 批量查询站点名称并注入，同时填充树形结构字段（hasChildren、children、isLeaf）
func (s *Service) EnrichTaskProgressTreePage(ctx context.Context, rawPage *model.Page[TaskWithWorkTask]) (*model.Page[dto.TaskProgressTreeDTO], error) {
	pairs := rawPage.Data
	if len(pairs) == 0 {
		return model.NewPage[dto.TaskProgressTreeDTO](nil, rawPage.DataCount, rawPage.PageNumber, rawPage.PageSize), nil
	}

	// 1. 收集 siteIds（去重）——站点身份在作品任务领域行
	siteIdSet := make(map[int64]struct{})
	for _, pair := range pairs {
		if pair.WorkTask != nil && pair.WorkTask.SiteID.Valid && pair.WorkTask.SiteID.Int64 > 0 {
			siteIdSet[pair.WorkTask.SiteID.Int64] = struct{}{}
		}
	}

	// 2. 批量查询站点名称，构建 id→siteName 映射
	siteNameMap := make(map[int64]string)
	if len(siteIdSet) > 0 {
		siteIds := make([]int64, 0, len(siteIdSet))
		for id := range siteIdSet {
			siteIds = append(siteIds, id)
		}
		sites, err := s.siteSvc.ListByIds(ctx, siteIds)
		if err != nil {
			return nil, err
		}
		for _, site := range sites {
			if site.SiteName.Valid {
				siteNameMap[site.GetID()] = site.SiteName.String
			}
		}
	}

	// 3. 转换并丰富
	data := make([]*dto.TaskProgressTreeDTO, 0, len(pairs))
	for _, pair := range pairs {
		taskDTO := dto.AssembleTaskDTO(pair.Task, pair.WorkTask, nil)
		treeDTO := dto.NewTaskProgressTreeDTO(taskDTO)
		// 注入站点名称
		if pair.WorkTask != nil && pair.WorkTask.SiteID.Valid {
			if siteName, ok := siteNameMap[pair.WorkTask.SiteID.Int64]; ok {
				treeDTO.TaskProgress.SiteName = &siteName
			}
		}
		data = append(data, treeDTO)
	}

	return model.NewPage[dto.TaskProgressTreeDTO](data, rawPage.DataCount, rawPage.PageNumber, rawPage.PageSize), nil
}

// ListSchedule 查询任务进度列表
func (s *Service) ListSchedule(ctx context.Context, ids []int64) ([]*dto.TaskProgressDTO, error) {
	return s.ListStatus(ctx, ids)
}

// CreateTaskByURLRequest 根据URL创建任务的请求
type CreateTaskByURLRequest struct {
	URL string `json:"url" binding:"required"`
	// ChosenPluginPublicId 与 ChosenExtensionId 为交互面显选键：两键联合定位一个扩展点候选，
	// 均空 = 未显选（程序化入口恒为此态）
	ChosenPluginPublicId string `json:"chosenPluginPublicId"`
	ChosenExtensionId    string `json:"chosenExtensionId"`
	// Remember 为真表示本次显选路由成功后把该选择记进粘性记忆（冲突弹窗「记住此选择」
	// 勾选态；缺省 false = 本次不记）。仅携带显选键时有意义
	Remember bool `json:"remember,omitempty"`
}

// CreateTaskByURLResponse 根据URL创建任务的响应
type CreateTaskByURLResponse struct {
	Succeed       bool   `json:"succeed"`
	AddedQuantity int    `json:"addedQuantity"`
	Msg           string `json:"msg"`
	// Conflict 为真表示该 URL 命中了多个候选扩展点且本次触发未显选：未调用任何插件，
	// 由调用方发起选择后带显选键重发；ConflictCandidates 为候选清单，首位即默认选中项
	Conflict           bool                   `json:"conflict"`
	ConflictCandidates []*dto.PluginCandidate `json:"conflictCandidates"`
}

// taskEntry 建任务触发的形态：交互面可在多候选未显选时发起显选，程序化入口无此通道。
type taskEntry int

const (
	// taskEntryProgrammatic 程序化触发（宿主 CreateTask、插件经宿主建任务）：恒不问，按候选全键字典序尝试
	taskEntryProgrammatic taskEntry = iota
	// taskEntryInteractive 交互触发（前端手动建任务）：多候选且未显选时返回冲突载荷，由调用方选择后带键重发
	taskEntryInteractive
)

// taskChoice 交互面的显选键：两键联合定位候选集内的一个扩展点候选；remember 为真时
// 路由成功后把该显选落进粘性记忆（冲突弹窗「记住此选择」勾选态）
type taskChoice struct {
	PluginPublicId string
	ExtensionId    string
	remember       bool
}

// hasSelection 本次触发是否携带显选键（两键均空 = 未显选）
func (c taskChoice) hasSelection() bool {
	return c.PluginPublicId != "" || c.ExtensionId != ""
}

// CreateTaskByURL 根据传入的url创建任务（程序化入口：宿主 CreateTask、插件经宿主建任务）。
// 通过 URL 监听器发现能处理此 URL 的扩展点候选（粒度 = 插件 × extensionId），按候选全键字典序
// 逐个尝试，调用插件的 create 方法创建任务。任一候选出现失败信号（处理器不可用/插件错误返回/
// 零任务且未声明意图信号）即终止并返回原因提示，不再尝试后续候选；监听器缺插件 PublicID 属
// 注册数据缺陷而非插件运行结果，跳过后仍继续。
func (s *Service) CreateTaskByURL(ctx context.Context, url string) (*CreateTaskByURLResponse, error) {
	return s.createTaskByURL(ctx, url, taskEntryProgrammatic, taskChoice{})
}

// CreateTaskByURLWithChoice 交互触发（前端手动建任务）的建任务入口：携带显选键时该扩展点候选置于
// 路由首位；未携带且候选多于一个时先查消歧记忆（命中即等价显选直路由），仍未定则返回冲突载荷
// （Conflict=true + 候选清单）且不调用任何插件。remember 为显选附带「记住此选择」勾选态，
// 仅在显选有效且路由成功时落记忆。
func (s *Service) CreateTaskByURLWithChoice(ctx context.Context, url, chosenPluginPublicId, chosenExtensionId string, remember bool) (*CreateTaskByURLResponse, error) {
	choice := taskChoice{PluginPublicId: chosenPluginPublicId, ExtensionId: chosenExtensionId, remember: remember}
	return s.createTaskByURL(ctx, url, taskEntryInteractive, choice)
}

// createTaskByURL 两入口共用的执行核：发现候选 → 交互面显选校验、消歧记忆命中与冲突收口 →
// 经路由基座按序尝试。
func (s *Service) createTaskByURL(ctx context.Context, url string, entry taskEntry, choice taskChoice) (*CreateTaskByURLResponse, error) {
	listeners := s.urlListener.ListListener(url)
	logger.Log.Infof("[CreateTaskByURL] url=%s 匹配监听器 %d 个", url, len(listeners))
	if len(listeners) == 0 {
		logger.Log.Warnf("[CreateTaskByURL] 无监听器匹配(插件未注册该 URL 类型 或 插件未激活): %s", url)
		return &CreateTaskByURLResponse{
			Succeed:       false,
			AddedQuantity: 0,
			Msg:           fmt.Sprintf("url不受支持，url: %s", url),
		}, nil
	}

	candidates := orderedRoutableCandidates(listeners)

	if entry == taskEntryInteractive {
		switch {
		case choice.hasSelection():
			if !containsCandidate(candidates, choice) {
				return nil, errors.Join(ErrChosenCandidateInvalid,
					fmt.Errorf("plugin=%s extensionId=%s", choice.PluginPublicId, choice.ExtensionId))
			}
		case len(candidates) >= 2:
			// 消歧记忆命中且记住的候选仍在候选集内：等价用户显选该候选，静默直路由，
			// 不返回冲突载荷；未命中或候选不在场（插件停用/卸载）→ 照常冲突载荷交用户显选。
			// 记忆查询只存在于交互分支内——程序化入口不查不写是既定边界
			if remembered, ok := s.recallDisambiguationChoice(ctx, candidates, url); ok {
				choice = remembered
			} else {
				return &CreateTaskByURLResponse{
					Succeed:            false,
					AddedQuantity:      0,
					Msg:                "该链接可由多个插件处理，请选择插件",
					Conflict:           true,
					ConflictCandidates: toPluginCandidates(candidates),
				}, nil
			}
		}
	}

	resp, err := route.Route(ctx, &taskRouteAdapter{service: s, url: url, candidates: candidates, chosen: choice})
	if err != nil {
		if failure, ok := errors.AsType[*candidateFailure](err); ok {
			return failure.resp, nil
		}
		logger.Log.Warnf("[CreateTaskByURL] 无候选可路由 url=%s: %v", url, err)
		return &CreateTaskByURLResponse{
			Succeed:       false,
			AddedQuantity: 0,
			Msg:           fmt.Sprintf("尝试了所有插件均未成功，url: %s", url),
		}, nil
	}
	// 交互面显选且本次路由成功：把显选落进粘性记忆（「记住此选择」勾选态）。显选有效性已由
	// 交互分支的候选集校验保证；程序化入口无显选与勾选通道，条件不成立恒不写。失败的选择
	// 不入记忆——用户下次仍会被问、可改选
	if entry == taskEntryInteractive && choice.hasSelection() && choice.remember && resp.Succeed {
		s.rememberDisambiguationChoice(ctx, candidates, url, choice)
	}
	return resp, nil
}

// recallDisambiguationChoice 查任务 URL 冲突的消歧记忆：站点域求值（候选声明 siteKey 一致
// 取声明值，否则退 URL host 兜底）失败时本轮不查；命中值拆解为候选键后必须仍在当前候选集内
// （候选组合变化或所选候选消失时记忆视为未命中）。命中返回等价显选键。
func (s *Service) recallDisambiguationChoice(ctx context.Context, candidates []*pluginTaskUrlListener.PluginWithExtension, rawURL string) (taskChoice, bool) {
	siteDomain, ok := stickymemory.ResolveTaskSiteDomain(candidateSiteKeys(candidates), rawURL)
	if !ok {
		return taskChoice{}, false
	}
	contextKey := stickymemory.BuildContextKey(siteDomain, candidateFullKeys(candidates))
	remembered, hit := s.disambigMemory.Recall(ctx, entity.DomainTaskURLDisambiguation, contextKey)
	if !hit {
		return taskChoice{}, false
	}
	pluginPublicId, extensionId := stickymemory.SplitCandidateFullKey(remembered)
	choice := taskChoice{PluginPublicId: pluginPublicId, ExtensionId: extensionId}
	if !containsCandidate(candidates, choice) {
		return taskChoice{}, false
	}
	return choice, true
}

// rememberDisambiguationChoice 把交互面显选落进粘性记忆：键与读取点同一构造（站点域 + 候选组合）。
// 站点域求值失败不写；写入失败仅记日志不影响本次结果——记忆是消歧优化，不是正确性依赖
func (s *Service) rememberDisambiguationChoice(ctx context.Context, candidates []*pluginTaskUrlListener.PluginWithExtension, rawURL string, choice taskChoice) {
	siteDomain, ok := stickymemory.ResolveTaskSiteDomain(candidateSiteKeys(candidates), rawURL)
	if !ok {
		return
	}
	contextKey := stickymemory.BuildContextKey(siteDomain, candidateFullKeys(candidates))
	value := stickymemory.CandidateFullKey(choice.PluginPublicId, choice.ExtensionId)
	if err := s.disambigMemory.Remember(ctx, entity.DomainTaskURLDisambiguation, contextKey, value); err != nil {
		logger.Log.Warnf("[CreateTaskByURL] 写入消歧记忆失败: %v", err)
	}
}

// candidateSiteKeys 候选监听条目各自声明的站点域清单（站点域求值输入）
func candidateSiteKeys(candidates []*pluginTaskUrlListener.PluginWithExtension) []string {
	keys := make([]string, len(candidates))
	for i, candidate := range candidates {
		keys[i] = candidate.SiteKey
	}
	return keys
}

// candidateFullKeys 全部候选的全键清单（消歧记忆上下文键编码输入；顺序无关，编码侧排序归一）
func candidateFullKeys(candidates []*pluginTaskUrlListener.PluginWithExtension) []string {
	keys := make([]string, len(candidates))
	for i, candidate := range candidates {
		keys[i] = stickymemory.CandidateFullKey(candidate.PublicID.String, candidate.ExtensionID)
	}
	return keys
}

// orderedRoutableCandidates 筛出可路由候选（扩展点粒度）并按候选全键字典序排列。缺插件 PublicID 的
// 监听器条目无法定位插件与作品拉取，属注册数据缺陷而非插件运行结果，剔除。
// 该序即冲突载荷的默认序，与基座路由序同源（同用 candidateOrderKey）。
func orderedRoutableCandidates(listeners []*pluginTaskUrlListener.PluginWithExtension) []*pluginTaskUrlListener.PluginWithExtension {
	candidates := make([]*pluginTaskUrlListener.PluginWithExtension, 0, len(listeners))
	for _, listener := range listeners {
		if !listener.PublicID.Valid || listener.PublicID.String == "" {
			logger.Log.Warnf("URL监听器缺少插件 PublicID，跳过 (extensionId=%s)", listener.ExtensionID)
			continue
		}
		candidates = append(candidates, listener)
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		return candidateOrderKey(candidates[i].PublicID.String, candidates[i].ExtensionID) <
			candidateOrderKey(candidates[j].PublicID.String, candidates[j].ExtensionID)
	})
	return candidates
}

// candidateOrderKey 候选全键：插件 ID 与扩展点 ID 以 NUL 拼接。NUL 不在标识符取值域内，
// ("a","bc") 与 ("ab","c") 不会撞键。
func candidateOrderKey(pluginPublicId, extensionId string) string {
	return pluginPublicId + "\x00" + extensionId
}

// containsCandidate 显选键是否命中候选集（两键联合匹配一个扩展点候选）
func containsCandidate(candidates []*pluginTaskUrlListener.PluginWithExtension, choice taskChoice) bool {
	for _, candidate := range candidates {
		if candidate.PublicID.String == choice.PluginPublicId && candidate.ExtensionID == choice.ExtensionId {
			return true
		}
	}
	return false
}

// toPluginCandidates 候选清单转为共享 DTO（按候选全键字典序，首位即默认选中项）
func toPluginCandidates(candidates []*pluginTaskUrlListener.PluginWithExtension) []*dto.PluginCandidate {
	result := make([]*dto.PluginCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		result = append(result, &dto.PluginCandidate{
			PluginPublicId: candidate.PublicID.String,
			PluginName:     listenerPluginName(candidate),
			ExtensionId:    candidate.ExtensionID,
		})
	}
	return result
}

// taskRouteAdapter 任务创建面的路由接入：URL 监听器即候选发现，调用插件 create 并消费其返回落库
// （成功后的字段填充与落库链属本消费面内部事务）。该消费面没有协议级不适配信号（正则命中即预期处理），
// 故一切失败皆判为真失败。
type taskRouteAdapter struct {
	service    *Service
	url        string
	candidates []*pluginTaskUrlListener.PluginWithExtension
	chosen     taskChoice
}

func (a *taskRouteAdapter) Candidates(_ context.Context) ([]*pluginTaskUrlListener.PluginWithExtension, error) {
	return a.candidates, nil
}

// OrderKey 候选排序键：显选候选前缀 "0"、其余前缀 "1"，令显选项排在其前。前缀定长且施加于全体候选，
// 组内相对序仍为候选全键字典序。
func (a *taskRouteAdapter) OrderKey(c *pluginTaskUrlListener.PluginWithExtension) string {
	if a.chosen.hasSelection() && c.PublicID.String == a.chosen.PluginPublicId && c.ExtensionID == a.chosen.ExtensionId {
		return "0" + candidateOrderKey(c.PublicID.String, c.ExtensionID)
	}
	return "1" + candidateOrderKey(c.PublicID.String, c.ExtensionID)
}

// Describe 候选点名：插件展示名 + 扩展点 ID，定位一个路由原子
func (a *taskRouteAdapter) Describe(c *pluginTaskUrlListener.PluginWithExtension) string {
	return fmt.Sprintf("%s/%s", listenerPluginName(c), c.ExtensionID)
}

// Invoke 取候选的作品拉取并消费其返回：流与数组两路径统一落库，产出任务的候选即路由终点。
// 处理器不可用、传输层错误、消费失败与零任务（未声明意图信号时）均为真失败，响应文案经
// candidateFailure 原样交回调用方；零任务而结果携带意图信号（转入解析/已取消）为成功收尾。
func (a *taskRouteAdapter) Invoke(ctx context.Context, c *pluginTaskUrlListener.PluginWithExtension) (*CreateTaskByURLResponse, route.Outcome, error) {
	pluginPublicId := c.PublicID.String
	pluginName := listenerPluginName(c)

	// 获取作品拉取：失败即插件不可运行，终止
	workFetcher, err := a.service.workFetchGetter.GetWorkFetcher(pluginPublicId, c.ExtensionID)
	if err != nil {
		logger.Log.Warnf("获取作品拉取失败 (plugin=%s, extensionId=%s): %v", pluginPublicId, c.ExtensionID, err)
		return nil, route.Failed, failedCandidate(fmt.Sprintf("插件 %s 未激活或作品拉取不可用", pluginName))
	}

	// 调用插件的 create 方法。gRPC 层错误代表基础设施故障（进程崩溃/连接中断/传输异常）；
	// 插件业务失败原因经结果对象的 reason 承载，不表现为 err。
	// 调用方 ctx 随接口方法（契约 24 起 Create 带 ctx 首参）直达建流与接收泵：取消即终结
	result, err := workFetcher.Create(ctx, a.url)
	if err != nil {
		logger.Log.Errorf("插件创建任务失败 (plugin=%s): %v", pluginPublicId, err)
		return nil, route.Failed, failedCandidate(fmt.Sprintf("插件 %s 创建任务失败（异常退出或连接中断）：%v", pluginName, err))
	}

	// 处理插件返回，统计成功落库的叶子单元数与失败项数
	var count, failed int
	if result.IsStream() {
		itemCh := result.Items()
		if itemCh == nil {
			// 旧「纯应答 channel」流产物（SDK 保留兼容形态）：逐条适配为 task 块条目
			itemCh = taskItemsFromResponses(result.Stream())
		}
		// 流终态面（result 的意图/失败原因）随传：泵侧在 close(ch) 前写入、消费侧在
		// itemChan 关闭后读取（happens-before 由 channel close 建立）——内联首批面的
		// 未收批回滚判定依赖它（见 handleCreateTaskStreamWithOutcome）
		stats := a.service.ConsumeTaskStream(ctx, c, itemCh, result)
		count, failed = stats.Retained, stats.Failed
		if stats.Unknown {
			return nil, route.Failed, &candidateFailure{resp: &CreateTaskByURLResponse{AddedQuantity: count, Msg: fmt.Sprintf("已确认创建 %d 个任务，部分任务清理失败，结果待确认", count)}}
		}
		if ctx.Err() != nil {
			return nil, route.Failed, failedCandidate(ctx.Err().Error())
		}
		if stats.Err != nil {
			logger.Log.Errorf("处理流式任务失败 (plugin=%s): %v", pluginPublicId, stats.Err)
			if count > 0 && failed == 0 {
				return &CreateTaskByURLResponse{Succeed: true, AddedQuantity: count, Msg: fmt.Sprintf("成功创建 %d 个任务，部分任务未完成（详见日志）", count)}, route.Succeeded, nil
			}
			if count == 0 && failed > 0 {
				return nil, route.Failed, failedCandidate(fmt.Sprintf("插件 %s 创建任务失败：%d 个失败（详见日志）", pluginName, failed))
			}
		}
	} else {
		responses := result.Array()
		if len(responses) > 0 {
			var arrayErr error
			count, failed, arrayErr = a.service.handleCreateTaskArray(ctx, responses, c)
			if arrayErr != nil {
				logger.Log.Errorf("处理插件返回数据失败 (plugin=%s): %v", pluginPublicId, arrayErr)
				return nil, route.Failed, failedCandidate(fmt.Sprintf("插件 %s 创建任务失败：%v", pluginName, arrayErr))
			}
		}
	}

	// reason（插件声明的业务原因）与意图信号均须在流消费完毕（channel close）之后读取
	reason := result.Reason()
	intentKind, intentMsg := result.Intent()

	if count > 0 {
		// 有任务落库即成功；失败数为落库维度、插件报告的原因为业务维度，分层表述
		msg := fmt.Sprintf("成功创建 %d 个任务", count)
		if failed > 0 {
			msg = fmt.Sprintf("成功创建 %d 个任务，%d 个失败（详见日志）", count, failed)
			if reason != "" {
				msg += fmt.Sprintf("；插件报告：%s", reason)
			}
		}
		return &CreateTaskByURLResponse{Succeed: true, AddedQuantity: count, Msg: msg}, route.Succeeded, nil
	}

	// 意图信号收尾（转入解析/已取消）：插件经 Create 流显式声明「本次零任务且非失败」
	//（如本地导入确认后转入解析视图、用户取消），响应成功零任务 + 插件文案
	if intentKind != sdkdto.CreateIntentNone {
		return &CreateTaskByURLResponse{Succeed: true, AddedQuantity: 0, Msg: intentMsg}, route.Succeeded, nil
	}

	if reason != "" {
		return nil, route.Failed, failedCandidate(fmt.Sprintf("插件 %s 未创建任务：%s", pluginName, reason))
	}
	return nil, route.Failed, failedCandidate(fmt.Sprintf("插件 %s 未返回任务，也未说明原因", pluginName))
}

// candidateFailure 候选失败的收口载体：resp 即面向调用方的最终响应（Succeed=false + 文案）。
// 基座把失败原因包进自身的候选点名文案，故须经本类型把响应原样交回，文案不带基座前缀。
type candidateFailure struct{ resp *CreateTaskByURLResponse }

func (e *candidateFailure) Error() string { return e.resp.Msg }

// failedCandidate 以面向调用方的失败文案构造候选失败
func failedCandidate(msg string) *candidateFailure {
	return &candidateFailure{resp: &CreateTaskByURLResponse{Succeed: false, AddedQuantity: 0, Msg: msg}}
}

// listenerPluginName URL 监听器条目的插件展示名，用于提示文案点名插件；插件未设置名时回退 publicId。
func listenerPluginName(listener *pluginTaskUrlListener.PluginWithExtension) string {
	if name := listener.Plugin.Name.String; name != "" {
		return name
	}
	return listener.PublicID.String
}

// createPlan 一个 TaskCreateResponse 经单点判定后的创建计划（成员均为核心行+作品领域行成对载体）。
// leaf 与 parent 互斥：无 Children 时 leaf 非空（独立任务）；有 Children 时 parent+children。
// children 的 Pid 待调用方落盘 parent 后回填。
type createPlan struct {
	leaf     *TaskWithWorkTask
	parent   *TaskWithWorkTask
	children []*TaskWithWorkTask
}

// count 此计划贡献的叶子级任务计数（leaf=1；parent+N=N，parent 容器不计）。
func (p *createPlan) count() int {
	if p.leaf != nil {
		return 1
	}
	return len(p.children)
}

// childToResponse 把子响应适配为 TaskCreateResponse，复用 fillTaskFromResponse 的统一字段映射。
// 子行归属键（契约 19）：子响应自带非空 siteKey 时用子行键——子任务的作品身份落库域转为自身
// 声明（仍受宿主站点表存在性校验）；空=继承父应答的键（既有行为不变）。跨站产出语义见
// doc/plugin-dev-guide.md「作品跨站产出」。
func childToResponse(c *sdkdto.TaskCreateChildResponse, parentSiteKey string) *sdkdto.TaskCreateResponse {
	siteKey := c.SiteKey
	if siteKey == "" {
		siteKey = parentSiteKey
	}
	return &sdkdto.TaskCreateResponse{
		TaskName:      c.TaskName,
		SiteWorkId:    c.SiteWorkId,
		Url:           c.Url,
		SiteName:      c.SiteName,
		SiteKey:       siteKey,
		PluginData:    c.PluginData,
		InvolvedRoles: c.InvolvedRoles,
		ResourceType:  c.ResourceType,
	}
}

// fillTaskFromResponse 把响应字段填入一个成对载体（leaf/parent/child 通用，双路径共用）：
// 控制字段落核心行（task_type=插件下载类型），领域字段落作品任务领域行（主键在落库口绑定核心行 id）。
// pid：父任务 ID（child 传 parent.id；leaf/parent 传 0）。pid=0 写 NULL=根级任务（外键引用 task.id，无 id=0 行）。
// hasChild：是否父任务（容器，不带 SiteWorkID/PluginData）。
// siteCache：站点键→ID 缓存（调用方持有，跨任务复用，避免重复查库）。
// SiteKey 为空时返回 ErrSiteKeyRequired——leaf/parent/child 均须归属站点（child 的键由
// childToResponse 判定：自带非空键用子行键，空继承父应答键）。
func (s *Service) fillTaskFromResponse(ctx context.Context, pair *TaskWithWorkTask, resp *sdkdto.TaskCreateResponse, listener *pluginTaskUrlListener.PluginWithExtension, pid int64, hasChild bool, siteCache map[string]int) error {
	task, wt := pair.Task, pair.WorkTask
	task.TaskName = sql.NullString{String: resp.TaskName, Valid: true}
	task.Status = int(TaskStatusCreated)
	task.HasChild = sql.NullBool{Bool: hasChild, Valid: true}
	task.TaskType = sql.NullString{String: entity.TaskTypePluginDownload, Valid: true}
	// pid=0 → NULL=根级任务（外键引用 task.id，无 id=0 行，写 0 必违约）；child 落盘前由调用方回填父 ID
	task.Pid = sql.NullInt64{Int64: pid, Valid: pid != 0}
	wt.URL = sql.NullString{String: resp.Url, Valid: true}
	wt.PluginPublicID = listener.PublicID
	wt.PluginExtensionID = sql.NullString{String: listener.ExtensionID, Valid: true}

	if resp.SiteKey == "" {
		return errors.Join(ErrSiteKeyRequired, errors.New("siteKey is empty"))
	}
	siteId, ok := siteCache[resp.SiteKey]
	if !ok {
		site, err := s.siteSvc.GetByKey(ctx, resp.SiteKey)
		if err != nil || site == nil {
			return errors.Join(ErrSiteNotFound, errors.New(resp.SiteKey))
		}
		siteId = int(site.ID)
		siteCache[resp.SiteKey] = siteId
	}
	wt.SiteID = sql.NullInt64{Int64: int64(siteId), Valid: true}

	// 身份字段：leaf/child 带 SiteWorkID/PluginData；parent 容器不带
	if !hasChild {
		wt.SiteWorkID = sql.NullString{String: resp.SiteWorkId, Valid: true}
		if resp.PluginData != "" {
			wt.PluginData = sql.NullString{String: resp.PluginData, Valid: true}
		}
	}

	// involvedRoles:创建期声明的涉及板块(universe),逗号join;空=NULL(未确定/默认)
	if len(resp.InvolvedRoles) > 0 {
		wt.InvolvedRoles = sql.NullString{String: strings.Join(resp.InvolvedRoles, ","), Valid: true}
	}

	// resourceType:创建期声明的资源类型(预定义值);空=NULL(未声明);有 children 时由各 child 声明
	if resp.ResourceType != "" {
		wt.ResourceType = sql.NullString{String: resp.ResourceType, Valid: true}
	}

	return nil
}

// planCreateResponse 把一个插件响应单点判定为 leaf 或 parent+children 并填好字段（children 的 Pid 除外）。
// stream 与 array 共用此方法——leaf/parent/child 三态在此唯一实现，消除双路径不对称：
// 无 Children → 独立 leaf（pid=NULL 根级）；有 Children → parent+children，不折叠（Children=[1] 也建 parent+child）。
// 不变量：改此函数须保 leaf(pid=NULL 根级) 路径不被遗漏/折叠，参见 memory leaf-task-regression-hotspot。
// 通信契约详见 doc/plugin-dev-guide.md「Create 返回的任务结构契约」。
func (s *Service) planCreateResponse(ctx context.Context, taskResp *sdkdto.TaskCreateResponse, listener *pluginTaskUrlListener.PluginWithExtension, siteCache map[string]int) (*createPlan, error) {
	// 跨站产出审计①（应答级）：应答创建域 ≠ 条目声明的入口域时留痕（Info 级，见 auditCrossSiteResponse）
	auditCrossSiteResponse(taskResp, listener)
	if len(taskResp.Children) == 0 {
		// 无 Children：独立 leaf（如 local 单文件导入），pid=NULL（根级）、HasChild=false。
		// 领域行主键未绑定（落库口 CreateForTask 覆写为核心行 id），BaseEntity 须显式初始化
		leaf := &TaskWithWorkTask{
			Task:     &entity.Task{BaseEntity: &model.BaseEntity{}},
			WorkTask: &entity.WorkTask{BaseEntity: &model.BaseEntity{}},
		}
		if err := s.fillTaskFromResponse(ctx, leaf, taskResp, listener, 0, false, siteCache); err != nil {
			return nil, err
		}
		return &createPlan{leaf: leaf}, nil
	}

	// 有 Children：parent + 每个 child，不折叠
	parent := &TaskWithWorkTask{
		Task:     &entity.Task{BaseEntity: &model.BaseEntity{}},
		WorkTask: &entity.WorkTask{BaseEntity: &model.BaseEntity{}},
	}
	if err := s.fillTaskFromResponse(ctx, parent, taskResp, listener, 0, true, siteCache); err != nil {
		return nil, err
	}
	children, err := s.planChildrenBatch(ctx, taskResp.SiteKey, taskResp.Children, listener, siteCache)
	if err != nil {
		return nil, err
	}
	return &createPlan{parent: parent, children: children}, nil
}

// planChildrenBatch 把一组子行声明填好字段（Pid 除外，由调用方回填父 ID）。归属键继承基准
// parentSiteKey = 父任务块声明的 SiteKey，子行自带非空键时覆盖（childToResponse 单点判定）；
// 内联子行（task 块 children）与批次子行（children_batch items）共用本填充，两形态字段语义一致。
func (s *Service) planChildrenBatch(ctx context.Context, parentSiteKey string, items []*sdkdto.TaskCreateChildResponse, listener *pluginTaskUrlListener.PluginWithExtension, siteCache map[string]int) ([]*TaskWithWorkTask, error) {
	children := make([]*TaskWithWorkTask, 0, len(items))
	for _, childResp := range items {
		// 跨站产出审计②（子行级）：子行归属域 ≠ 父行创建域时留痕（Info 级，见 auditCrossSiteChild）
		auditCrossSiteChild(parentSiteKey, childResp, listener)
		child := &TaskWithWorkTask{
			Task:     &entity.Task{BaseEntity: &model.BaseEntity{}},
			WorkTask: &entity.WorkTask{BaseEntity: &model.BaseEntity{}},
		}
		if err := s.fillTaskFromResponse(ctx, child, childToResponse(childResp, parentSiteKey), listener, 0, false, siteCache); err != nil {
			return nil, err
		}
		children = append(children, child)
	}
	return children, nil
}

// auditCrossSiteResponse 跨站产出审计①（应答级：入口域 vs 创建域）：应答 SiteKey ≠ 插件监听条目
// 声明的入口域（清单 workFetch[].siteKey，经 listener.SiteKey 携带）→ 记 Info 级结构化日志留痕。
// 捕获整批建到非入口域的形态（如 pixiv 组父行建到别站）。条目未声明入口域（空）时无比较基准，
// 不判。三域模型与准入准则见 doc/plugin-dev-guide.md「作品跨站产出」。
func auditCrossSiteResponse(taskResp *sdkdto.TaskCreateResponse, listener *pluginTaskUrlListener.PluginWithExtension) {
	if listener.SiteKey == "" || taskResp.SiteKey == listener.SiteKey {
		return
	}
	logger.Log.Infow("[Task] 跨站产出（应答级）：插件条目产出非入口域站点任务",
		"plugin", listener.PublicID.String,
		"extensionId", listener.ExtensionID,
		"entrySiteKey", listener.SiteKey,
		"createdSiteKey", taskResp.SiteKey,
		"taskName", taskResp.TaskName,
	)
}

// auditCrossSiteChild 跨站产出审计②（子行级：创建域 vs 归属域）：子行有效站点键（自带非空键，
// 空=继承父键）≠ 父行站点键 → 记 Info 级结构化日志留痕。捕获批次内归属分裂（同一父批次下
// 子任务归属到非创建域站点）。继承态（子行键为空）与同键态不判。内联子行与批次子行
// （children_batch）同受审计，parentSiteKey 均取父任务块声明的 SiteKey。
func auditCrossSiteChild(parentSiteKey string, childResp *sdkdto.TaskCreateChildResponse, listener *pluginTaskUrlListener.PluginWithExtension) {
	if childResp.SiteKey == "" || childResp.SiteKey == parentSiteKey {
		return
	}
	logger.Log.Infow("[Task] 跨站产出（子行级）：批次内子任务归属非创建域站点",
		"plugin", listener.PublicID.String,
		"extensionId", listener.ExtensionID,
		"parentSiteKey", parentSiteKey,
		"childSiteKey", childResp.SiteKey,
		"taskName", childResp.TaskName,
	)
}

// persistPlanPair 事务内成对落库一个计划成员：核心行拿 id → 领域行绑定同值共享主键
func (s *Service) persistPlanPair(ctx context.Context, pair *TaskWithWorkTask) error {
	if err := s.transactor.ExecInTransaction(ctx, func(txCtx context.Context) error {
		if err := s.repo.CreateTask(txCtx, pair.Task); err != nil {
			return err
		}
		return s.repo.CreateWorkTaskForTask(txCtx, pair.Task.GetID(), pair.WorkTask)
	}); err != nil {
		return err
	}
	s.notifyPageMembershipChanged(pair.Task)
	return nil
}

// handleCreateTaskArray 处理插件返回的任务数组。
// 经 planCreateResponse 单点判定：无 Children→独立 leaf；有 Children→parent+children（不折叠）。
// 返回成功落库的叶子级任务计数（leaf=1、parent+N=N，parent 容器不计）与失败项计数
// （字段填充失败或落库失败的响应，按叶子单元口径折算，见 responseLeafUnits）。
func (s *Service) handleCreateTaskArray(ctx context.Context, pluginResponses []*sdkdto.TaskCreateResponse, listener *pluginTaskUrlListener.PluginWithExtension) (int, int, error) {
	if len(pluginResponses) == 0 {
		return 0, 0, nil
	}

	count := 0
	failed := 0
	siteCache := make(map[string]int) // siteKey -> siteId 缓存

	for _, resp := range pluginResponses {
		plan, err := s.planCreateResponse(ctx, resp, listener, siteCache)
		if err != nil {
			// 字段填充失败（如 SiteKey 缺失/未注册）：此响应的全部叶子单元计为失败
			logger.Log.Errorf("[Task] 插件响应字段填充失败，跳过 (plugin=%s, taskName=%s): %v", listener.PublicID.String, resp.TaskName, err)
			failed += responseLeafUnits(resp)
			continue
		}

		if plan.leaf != nil {
			// 独立 leaf：事务内成对落盘
			if err := s.persistPlanPair(ctx, plan.leaf); err != nil {
				logger.Log.Errorf("[Task] 创建独立任务失败 (plugin=%s, taskName=%s): %v", listener.PublicID.String, plan.leaf.Task.TaskName.String, err)
				failed += plan.count()
				continue
			}
			count += plan.count()
			continue
		}

		// parent + children：事务内落盘 parent → 回填 children.Pid → 成对落盘 children
		err = s.transactor.ExecInTransaction(ctx, func(txCtx context.Context) error {
			if err := s.repo.CreateTask(txCtx, plan.parent.Task); err != nil {
				return err
			}
			parentId := plan.parent.Task.GetID()
			if err := s.repo.CreateWorkTaskForTask(txCtx, parentId, plan.parent.WorkTask); err != nil {
				return err
			}
			for _, child := range plan.children {
				child.Task.Pid = sql.NullInt64{Int64: parentId, Valid: true}
				if err := s.repo.CreateTask(txCtx, child.Task); err != nil {
					return err
				}
				if err := s.repo.CreateWorkTaskForTask(txCtx, child.Task.GetID(), child.WorkTask); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			logger.Log.Errorf("[Task] 创建任务组失败: %v", err)
			failed += plan.count()
			continue
		}
		created := make([]*entity.Task, 0, len(plan.children)+1)
		created = append(created, plan.parent.Task)
		for _, child := range plan.children {
			created = append(created, child.Task)
		}
		s.notifyPageMembershipChanged(created...)
		count += plan.count()
	}

	return count, failed, nil
}

// responseLeafUnits 一个插件响应对应的叶子单元数（无 Children 记 1，有 Children 记 len(Children)），
// 与 createPlan.count 口径一致，用于响应整体失败时的失败项折算。
func responseLeafUnits(resp *sdkdto.TaskCreateResponse) int {
	if len(resp.Children) == 0 {
		return 1
	}
	return len(resp.Children)
}

// CreateTaskStreamChan Go 风格的流式任务创建通道
// 用于异步流式处理插件返回的任务
type CreateTaskStreamChan struct {
	Index, Failed, Uncertain int
	Unknown                  bool
	Task                     *entity.Task
	Parent                   *entity.Task // 父任务（如果是子任务的话）
	Error                    error
	// RetractedTaskCount 回滚折减数：未收批统一回滚的父任务，其子行此前已按 Task 项透出、
	// 被消费方计入成功数——行已随父任务删除，消费方须从成功计数折减该数（随本父的
	// 缺末批错误项携带）
	RetractedTaskCount int
}

// 子行批次块（children_batch）在流式聚合中的三类协议违规，均为插件侧协议错误，宿主按流错误
// 收流并报告错误。违规后丢弃剩余块，未提交的树回滚。
// 流结束缺末批按未收批统一回滚处置。
// 异常中断（插件死亡/通道断/读挂起在宿主侧同表现为流结束未收批），父任务与全部已落库子行删除，
// 显式取消的文案由插件意图终态承担；合法末批通过校验后不再回滚。
var (
	// ErrChildrenBatchDanglingParent 悬空引用：批次块指称的父 ID 未出现过（含空 ID）或指向独立叶任务
	ErrChildrenBatchDanglingParent = &pkgerr.BusinessError{Code: 500, Message: "子行批次块引用了未声明的父任务（plugin_task_id 未出现或指向独立叶任务）"}
	// ErrChildrenBatchAfterLastBatch 收批后重复批次：同父的 last 末批已到，其后不再有合法批次块
	ErrChildrenBatchAfterLastBatch = &pkgerr.BusinessError{Code: 500, Message: "子行批次块在末批（last）之后到达"}
	// ErrChildrenBatchMissingLastBatch 流结束缺末批：已开批的父任务至流关闭未收到 last 声明，
	// 触发未收批统一回滚（父行与全部已落库子行删除）
	ErrChildrenBatchMissingLastBatch = &pkgerr.BusinessError{Code: 500, Message: "流结束时子行批次序列缺少末批声明（last），父任务与已落库子行已统一回滚"}
	// ErrTreeCreationAbandoned 收尾未提交的已收批树整树放弃：合法末批已到但其子行写入或收尾
	// 开放执行的事务失败，树保持不可执行并清理，已透出子行经折减数纠偏
	ErrTreeCreationAbandoned = &pkgerr.BusinessError{Code: 500, Message: "任务树创建收尾未提交，已放弃并清理"}
	// ErrTreeCreationUnfinished 手动删除守卫：目标树的所属父任务仍处创建中（流式写入未收尾）
	// 或待清理（已放弃等待清理入口处置），行集不允许经手动删除链变更
	ErrTreeCreationUnfinished = &pkgerr.BusinessError{Code: 400, Message: "任务树尚未创建完成或已放弃待清理，不能删除"}
)

// streamParentState 流式聚合中一个已落库父任务的指称状态：行载体（子行回填 Pid 用）与站点键
// （子行归属键的继承基准，取父任务块声明值，合并续块不改写）。批次进度两标志——开批（收到过
// 批次块）与收批（收到 last=true 末批）；未收批统一回滚（决策4）按双面判定：开批未收批（批次
// 块面），或批次块从未到达而流终态为取消/失败（内联首批面——分帧插件首批随父块内联，见
// inlineBatchUnclosedRollbackFace）。
// emittedChildren 累计该父已按 Task 项透出（并计入消费方成功数）的子行数，回滚时作折减数。
// pendingRows 已入批量缓存、尚未随事务提交的行数（flushBatch 成功后扣减）。
// creationClosed 收尾事务已提交（创建状态已开放执行）——该树保留、可执行。
// writeFailed 该父的子行批量写入失败过一次：必要子行缺失，即使其后收到合法末批也不再收尾，
// 整树放弃（收批不得越过已缺失的必要子行）。
type streamParentState struct {
	index           int
	parent          *TaskWithWorkTask
	siteKey         string
	batchStarted    bool
	batchClosed     bool
	emittedChildren int
	pendingRows     int
	creationClosed  bool
	writeFailed     bool
}

// createStreamFlushBatchSize 流式创建批量落库的每事务行数（flushBatch 的切片容量即事务边界，
// 由 CreateTaskByURL 流式路径传入）。2000 × work_task 14 列 = 28000 绑定参数，仍低于 SQLite
// SQLITE_MAX_VARIABLE_NUMBER（32766，mattn/go-sqlite3 内置 SQLite ≥3.32 的默认值；task 核心
// 行 9 列同限内）——GORM Create 对切片产单条多值 INSERT，2000 行一条语句合法、无须再显式分片。
// 大选择集创建 15 万子行的落库事务从 ~1502 个（100 行/事务）降至 ~76 个
const createStreamFlushBatchSize = 2000

// handleCreateTaskStream 处理插件返回的流式任务（使用 Go channel）。
// 经 planCreateResponse 单点判定（与 array 路径一致）：无 Children→独立 leaf；有 Children→parent+children（不折叠）。
// task 块按 PluginTaskId 指称聚合：同 ID 的多块归入同一 parent（合并），让插件可把一个超大 work
// 拆成多块流式发（如 local 扫描含大量文件的目录：边扫边发、复用同一 PluginTaskId），不同任务的
// 块交错发送也各归其父（不依赖块位置）。子行批次块（children_batch）按 plugin_task_id 挂到既有
// 父，末批校验通过即收批。内联父任务须正常结束才提交。
// 悬空引用与收批后再到均报告错误并丢弃后续块。
// 流结束先完成批量事务，再处置未完成树：未开放执行（缺末批/流取消/协议违规/必要子行写入
// 失败/收尾事务失败）的树逐棵放弃——登记待清理状态后交专用清理入口整树删除；已收批且收尾
// 事务提交的树与独立叶子保留。
// 取消和异常中断遵守相同的收尾规则。
// 调用方 ctx 取消（=通道断）中断消费时同样落入放弃分支，放弃登记与收尾落盘以剥取消信号的
// persistCtx 执行——源 ctx 已取消不致事务失败。
// parent 即时落盘（CreateTask），leaf/child 进批量缓存经 CreateBatch 落盘；通过 channel 返回结果。
func (s *Service) handleCreateTaskStream(ctx context.Context, itemChan <-chan *sdkdto.CreateStreamItem, listener *pluginTaskUrlListener.PluginWithExtension, batchSize int) (<-chan *CreateTaskStreamChan, error) {
	// 无终态面（桩流/旧应答形态适配路径）：内联首批面维持提交语义（见下），批次块面不受影响
	return s.handleCreateTaskStreamWithOutcome(ctx, itemChan, listener, batchSize, nil)
}

// streamOutcomeReader 流终态读取面：泵侧结果对象（*sdkdto.TaskCreateResult）实现——
// 意图块/error 块/流异常原因在条目 channel close 之前写入（同一 goroutine 内顺序执行），
// 消费侧在 itemChan 关闭（range 退出）之后读取，happens-before 由 channel close 建立
type streamOutcomeReader interface {
	Intent() (sdkdto.CreateIntentKind, string)
	Reason() string
}

// inlineBatchUnclosedRollbackFace 内联首批面的未收批回滚判定：父块内联子行（children_batch
// 批次块从未到达、该父从未收到任何 last 收批声明）在流终态为「已取消」意图或失败收尾（error 块
// 或流异常 reason——插件中止/泵空闲超时/通道断均落此面）时，同属决策4 的未收批统一回滚——
// 插件分帧发射的首批即随父块内联（契约 21：大批次父块 children 携带首批），取消/失败落在
// 首个批次块之前时该父的批次两标志均为 false，仅靠批次块判定会漏回滚（B3 实测缺陷 1：
// 取消后父行+首批 2 万子行静默残留、零日志）。干净 EOF 与「转入解析」意图 = 单批原子提交点
// （无批次块=无回滚面——单批全内联的正常完成形态）；nil（无终态面）维持既有提交语义。
func inlineBatchUnclosedRollbackFace(outcome streamOutcomeReader) bool {
	if outcome == nil {
		return false
	}
	if kind, _ := outcome.Intent(); kind == sdkdto.CreateIntentCancelled {
		return true
	}
	return outcome.Reason() != ""
}

// CreationStats 只计已确认的叶子。Parent 表示该提交项仍保留父容器。
type CreationStats struct {
	Retained, Failed, RolledBack int
	Parent, Unknown              bool
	Err                          error
}

func (r *CreationStats) record(e *CreateTaskStreamChan) {
	if e.Task != nil {
		r.Retained++
	}
	if e.Error != nil {
		r.Err = e.Error
	}
	r.Failed += e.Failed
	r.Retained -= e.RetractedTaskCount + e.Uncertain
	r.RolledBack += e.RetractedTaskCount
	r.Unknown = r.Unknown || e.Unknown
}

type StreamStats struct {
	CreationStats
	Items map[int]*CreationStats
}

// Submission 将连接所属插件和清单条目绑定到本次消费。
func (s *Service) Submission(plugin, id, site string) sdkdto.SubmitConsumer {
	owner := &pluginTaskUrlListener.PluginWithExtension{Plugin: &entity.Plugin{PublicID: sql.NullString{String: plugin, Valid: true}}, ExtensionID: id, SiteKey: site}
	return func(ctx context.Context, ch <-chan *sdkdto.CreateStreamItem, end *sdkdto.SubmitOutcome) *sdkdto.SubmitReceipt {
		stats := s.ConsumeTaskStream(context.WithoutCancel(ctx), owner, ch, end)
		receipt := &sdkdto.SubmitReceipt{Retained: int64(stats.Retained), Failed: int64(stats.Failed), RolledBack: int64(stats.RolledBack), Detail: end.Failure}
		if stats.Err != nil && receipt.Detail == "" {
			receipt.Detail = "创建任务失败"
		}
		indexes := make([]int, 0, len(end.IDs))
		for i := range end.IDs {
			indexes = append(indexes, i)
		}
		sort.Ints(indexes)
		incomplete := false
		for _, i := range indexes {
			v := stats.Items[i]
			state := sdkdto.SubmitNone
			switch {
			case v == nil || v.Unknown:
				stats.Unknown = true
				state = sdkdto.SubmitUnknown
			case v.Retained > 0 || v.Parent:
				state = sdkdto.SubmitComplete
				if v.Failed > 0 || v.Err != nil || v.RolledBack > 0 {
					state = sdkdto.SubmitPartial
				}
			}
			if state != sdkdto.SubmitComplete {
				incomplete = true
			}
			receipt.Items = append(receipt.Items, &sdkdto.SubmitItemResult{ItemId: end.IDs[i], State: state})
		}
		switch {
		case stats.Unknown:
			receipt.State = sdkdto.SubmitUnknown
		case end.Cancelled:
			receipt.State = sdkdto.SubmitCancelled
		case incomplete || receipt.Detail != "" || stats.Failed > 0:
			receipt.State = sdkdto.SubmitFailed
			if stats.Retained > 0 {
				receipt.State = sdkdto.SubmitPartial
			}
		default:
			receipt.State = sdkdto.SubmitComplete
		}
		return receipt
	}
}

// ConsumeTaskStream 接收宿主核实的插件、扩展点及站点身份。Items 以首个 task 块序号（从 1 开始）索引。
func (s *Service) ConsumeTaskStream(ctx context.Context, owner *pluginTaskUrlListener.PluginWithExtension, items <-chan *sdkdto.CreateStreamItem, outcome streamOutcomeReader) StreamStats {
	events, err := s.handleCreateTaskStreamWithOutcome(ctx, items, owner, createStreamFlushBatchSize, outcome)
	stats := StreamStats{Items: make(map[int]*CreationStats)}
	if err != nil {
		stats.Err = err
		return stats
	}
	for e := range events {
		stats.record(e)
		if e.Index == 0 {
			continue
		}
		if stats.Items[e.Index] == nil {
			stats.Items[e.Index] = &CreationStats{}
		}
		entry := stats.Items[e.Index]
		entry.record(e)
		if e.Parent != nil {
			entry.Parent = true
		}
		// 整树放弃的两类错误项（缺末批 / 收尾未提交）：该父任务不再保留，消费方的父容器
		// 计数随之撤下（已透出子行经折减数纠偏）
		if errors.Is(e.Error, ErrChildrenBatchMissingLastBatch) || errors.Is(e.Error, ErrTreeCreationAbandoned) {
			entry.Parent = false
		}
	}
	return stats
}

// handleCreateTaskStreamWithOutcome handleCreateTaskStream 的终态面接线条目：outcome 携带
// 泵侧结果对象（流收尾的意图/失败声明），内联首批面的回滚判定消费它；其余语义与
// handleCreateTaskStream 完全一致
func (s *Service) handleCreateTaskStreamWithOutcome(ctx context.Context, itemChan <-chan *sdkdto.CreateStreamItem, listener *pluginTaskUrlListener.PluginWithExtension, batchSize int, outcome streamOutcomeReader) (<-chan *CreateTaskStreamChan, error) {
	outChan := make(chan *CreateTaskStreamChan)

	go func() {
		defer close(outChan)

		// persistCtx 剥取消信号的持久化上下文：ctx 取消（=通道断，决策4 明列形态——外部
		// AI 操作链的请求 ctx 断开、调用方放弃等）后，未收批统一回滚与缓存收尾落盘仍须执行；
		// 回滚删除与批量 flush 改用它——仅剥取消信号、不换连接来源（values 原样保留，
		// dbFromCtx 事务纪律不受影响）
		persistCtx := context.WithoutCancel(ctx)

		siteCache := make(map[string]int)
		type pendingRow struct {
			*TaskWithWorkTask
			index int
			state *streamParentState
		}
		batch := make([]pendingRow, 0, batchSize)
		parents := make(map[string]*streamParentState)

		// 批量保存缓存中的 leaf/child：核心行批量落库拿 id → 领域行批量绑定共享主键 → 已收批
		// 父任务的收尾开放执行，三者同一事务；事务走 persistCtx——ctx 取消后已收批（last 已到）
		// 父任务的待落库子行仍完整收尾（收批=原子提交点，取消不得截断其子行集）。
		// 收尾集合按父任务各自判定：已收批、无写入失败、且其全部待写行都落在本批中的父任务，
		// 才随本事务开放执行——不以整条流的计数推定某棵树已完成；收尾事务失败时该父保持创建中
		//（执行拦截继续生效），交由放弃登记处置
		flushBatch := func() {
			if len(batch) == 0 {
				return
			}
			pending := batch
			rowsByParent := make(map[*streamParentState]int)
			for _, row := range pending {
				if row.state != nil {
					rowsByParent[row.state]++
				}
			}
			closing := make(map[*streamParentState]int64, len(rowsByParent))
			closeIds := make([]int64, 0, len(rowsByParent))
			for state, n := range rowsByParent {
				if state.batchClosed && !state.writeFailed && !state.creationClosed && state.pendingRows == n {
					id := state.parent.Task.GetID()
					closing[state] = id
					closeIds = append(closeIds, id)
				}
			}
			err := s.transactor.ExecInTransaction(persistCtx, func(txCtx context.Context) error {
				coreBatch := make([]*entity.Task, 0, len(pending))
				for _, pair := range pending {
					coreBatch = append(coreBatch, pair.Task)
				}
				if err := s.repo.CreateBatch(txCtx, coreBatch); err != nil {
					return err
				}
				workBatch := make([]*entity.WorkTask, 0, len(pending))
				for _, pair := range pending {
					pair.WorkTask.SetID(pair.Task.GetID())
					workBatch = append(workBatch, pair.WorkTask)
				}
				if err := s.repo.CreateWorkTaskBatch(txCtx, workBatch); err != nil {
					return err
				}
				return s.repo.UpdateCreationStatus(txCtx, closeIds, int(entity.TaskCreationInProgress), int(entity.TaskCreationExecutable))
			})
			if err == nil {
				created := make([]*entity.Task, 0, len(pending))
				for _, row := range pending {
					created = append(created, row.Task)
				}
				s.notifyPageMembershipChanged(created...)
			}
			for _, row := range pending {
				if err != nil {
					if row.state != nil {
						row.state.writeFailed = true
					}
					outChan <- &CreateTaskStreamChan{Index: row.index, Error: err, Failed: 1}
					continue
				}
				if row.state != nil {
					row.state.emittedChildren++
					row.state.pendingRows--
					if _, ok := closing[row.state]; ok {
						row.state.creationClosed = true
					}
				}
				outChan <- &CreateTaskStreamChan{Index: row.index, Task: row.Task}
			}
			batch = batch[:0]
		}

		appendChildren := func(parentId int64, state *streamParentState, children []*TaskWithWorkTask) {
			for _, child := range children {
				child.Task.Pid = sql.NullInt64{Int64: parentId, Valid: true}
				if state != nil {
					state.pendingRows++
				}
				batch = append(batch, pendingRow{child, state.index, state})
				if len(batch) >= batchSize {
					flushBatch()
				}

			}
		}

		streamViolated := false
		ctxCancelled := false
		index := 0
	itemLoop:
		for {
			var item *sdkdto.CreateStreamItem
			var ok bool
			select {
			case <-ctx.Done():
				ctxCancelled = true
				break itemLoop
			case item, ok = <-itemChan:
				if !ok || ctx.Err() != nil {
					ctxCancelled = ctx.Err() != nil
					break itemLoop
				}
			}

			taskResp := item.Task()
			if taskResp != nil {
				index++
				key := index
				if len(taskResp.Children) > 0 {
					if strings.TrimSpace(taskResp.PluginTaskId) == "" {
						outChan <- &CreateTaskStreamChan{Index: key, Failed: len(taskResp.Children), Error: errors.New("流式父任务缺少 PluginTaskId")}
						continue
					}
					if st := parents[taskResp.PluginTaskId]; st != nil {
						key = st.index
						if st.batchClosed {
							outChan <- &CreateTaskStreamChan{Index: key, Failed: len(taskResp.Children), Error: ErrChildrenBatchAfterLastBatch}
							streamViolated = true
							break
						}
					}
				}
				plan, err := s.planCreateResponse(persistCtx, taskResp, listener, siteCache)
				if err != nil {
					outChan <- &CreateTaskStreamChan{Index: key, Failed: responseLeafUnits(taskResp), Error: err}
					continue
				}

				if plan.leaf != nil {
					// 独立 leaf：进批量缓存
					batch = append(batch, pendingRow{plan.leaf, key, nil})
					if len(batch) >= batchSize {
						flushBatch()
					}

					continue
				}

				// parent + children：PluginTaskId 已在指称表则复用既有父行（合并续块），否则建新父并登记
				parent := plan.parent
				var parentState *streamParentState
				if existed, ok := parents[taskResp.PluginTaskId]; ok {
					parent = existed.parent
					parentState = existed
				} else {
					// 流式父任务首写：创建状态=创建中随父行同一事务落库（同一 INSERT），收尾开放
					// 执行前该树不可执行；独立叶子与非流式创建不受此状态约束（默认可执行）
					plan.parent.Task.CreationStatus = int(entity.TaskCreationInProgress)
					if err := s.persistPlanPair(persistCtx, plan.parent); err != nil {
						outChan <- &CreateTaskStreamChan{Index: key, Failed: len(plan.children), Error: err}
						continue
					}
					outChan <- &CreateTaskStreamChan{Index: key, Parent: plan.parent.Task}
					parentState = &streamParentState{index: key, parent: plan.parent, siteKey: taskResp.SiteKey}
					parents[taskResp.PluginTaskId] = parentState

				}
				appendChildren(parent.Task.GetID(), parentState, plan.children)
				continue
			}

			batchBlock := item.ChildrenBatch()
			if batchBlock == nil {
				continue
			}
			state, ok := parents[batchBlock.PluginTaskId]
			if !ok {
				outChan <- &CreateTaskStreamChan{Failed: len(batchBlock.Items), Error: fmt.Errorf("%w（plugin_task_id=%q）", ErrChildrenBatchDanglingParent, batchBlock.PluginTaskId)}
				streamViolated = true
				break
			}
			if state.batchClosed {
				outChan <- &CreateTaskStreamChan{Failed: len(batchBlock.Items), Error: fmt.Errorf("%w（plugin_task_id=%q）", ErrChildrenBatchAfterLastBatch, batchBlock.PluginTaskId)}
				streamViolated = true
				break
			}

			state.batchStarted = true

			children, err := s.planChildrenBatch(persistCtx, state.siteKey, batchBlock.Items, listener, siteCache)
			if err != nil {
				outChan <- &CreateTaskStreamChan{Index: state.index, Failed: len(batchBlock.Items), Error: err}
				continue
			}
			appendChildren(state.parent.Task.GetID(), state, children)
			// 收批标记后置到本批子行全部入队之后：末批子行跨事务落库时（批量缓存中途满批），
			// 前段事务不满足收尾条件，收尾开放执行落在保存最后一批待写子行的事务
			state.batchClosed = batchBlock.Last
		}

		if streamViolated {
			// 违规收流：丢弃流上剩余块直至流关闭（发送侧因此可正常收尾）；调用方 ctx 取消时
			// 提前结束排空——取消=通道断，取消后的收尾不裸退，同样走下方未收批回滚面
		drain:
			for {
				select {
				case _, ok := <-itemChan:
					if !ok {
						break drain
					}
				case <-ctx.Done():
					ctxCancelled = true
					break drain
				}
			}
		}
		flushBatch()

		// 收尾开放执行（无待写行形态）：已收批父任务的待写子行已全部随事务提交（含零行末批——
		// 合法末批只声明收批不携行），用独立短事务开放执行；开放失败保持创建中（仍拦截执行），
		// 交由下方放弃登记处置
		for _, state := range parents {
			if state.batchClosed && !state.writeFailed && !state.creationClosed && state.pendingRows == 0 {
				if err := s.openTreeCreation(persistCtx, state.parent.Task.GetID()); err != nil {
					logger.Log.Errorf("[Task] 父任务 %q 收尾开放执行失败: %v", state.parent.Task.GetID(), err)
					continue
				}
				state.creationClosed = true
			}
		}

		abnormal := ctxCancelled || streamViolated || inlineBatchUnclosedRollbackFace(outcome)

		// 单批内联父任务（children_batch 批次块从未到达）：正常流结束才有资格开放执行——
		// 沿用各入口既有的正常流结束判定（干净 EOF / 转入解析意图为正常，取消意图与失败
		// 收尾为异常）；已发父和子、但异常结束的树仍为未完成，落入放弃登记
		if !abnormal {
			for _, state := range parents {
				if !state.batchStarted && !state.batchClosed && !state.writeFailed && !state.creationClosed {
					if err := s.openTreeCreation(persistCtx, state.parent.Task.GetID()); err != nil {
						logger.Log.Errorf("[Task] 父任务 %q 开放执行失败: %v", state.parent.Task.GetID(), err)
						continue
					}
					state.creationClosed = true
				}
			}
		}

		// 放弃登记与后台清理：未开放执行的树（缺末批、流取消/协议违规、必要子行写入失败、收尾
		// 事务失败）逐棵判定为放弃。先持久化待清理状态（此后执行入口与手动删除均被拒），实际
		// 删除交后台分批清理（creation_cleanup）——登记失败由清理入口按有界退避重试补偿登记。
		abandonedIds := make([]int64, 0, len(parents))
		for _, state := range parents {
			if !state.creationClosed {
				abandonedIds = append(abandonedIds, state.parent.Task.GetID())
			}
		}
		if len(abandonedIds) > 0 {
			if err := s.repo.UpdateCreationStatus(persistCtx, abandonedIds, int(entity.TaskCreationInProgress), int(entity.TaskCreationPendingCleanup)); err != nil {
				logger.Log.Errorf("[Task] 未完成树放弃登记失败（父任务 %v）: %v", abandonedIds, err)
			}
		}
		cleanupGroup := s.enqueueCreationCleanup(abandonedIds)
		// 回执等待：全部放弃树在回执窗口内落定（清理确认或本轮放弃）才继续透出；窗口取
		// 调用方截止时间与回执上限的更早者（源 ctx 已取消时改用剥离面按上限等待——在线取消
		// 的回执最多等清理一个窗口，超时后清理继续在后台运行，重启后由接管续清）
		cleanupGroup.waitSettled(ctx, persistCtx)
		// 缺末批错误项随折减数透出（已透出子行数全数折减）；已收批但收尾未提交的树以放弃
		// 哨兵错误透出——其末批合法，失败面在子行写入或开放执行的事务。回执窗口内未能确认
		// 清零（超时/清理失败）的树按待确认透出，树行保持待清理状态持续拦截执行
		for id, state := range parents {
			if state.creationClosed {
				continue
			}
			cleanupErr, settled := cleanupGroup.resultOf(state.parent.Task.GetID())
			if settled && cleanupErr == nil {
				sentinel := error(ErrChildrenBatchMissingLastBatch)
				if state.batchClosed {
					sentinel = ErrTreeCreationAbandoned
				}
				outChan <- &CreateTaskStreamChan{Index: state.index,
					Error:              fmt.Errorf("%w（plugin_task_id=%q）", sentinel, id),
					RetractedTaskCount: state.emittedChildren,
				}
				continue
			}
			detail := "清理未能在回执窗口内确认，仍在后台进行"
			if settled {
				detail = cleanupErr.Error()
			}
			outChan <- &CreateTaskStreamChan{Index: state.index, Unknown: true, Uncertain: state.emittedChildren, Error: fmt.Errorf("父任务 %q 结果待确认（%s）", id, detail)}
		}

	}()

	return outChan, nil
}

// taskItemsFromResponses 把旧「纯应答 channel」流产物（SDK 保留兼容形态）适配为条目形态：
// 每条应答包装为 task 块条目，源 channel 关闭即关闭条目 channel。条目形态是流式消费的统一入口
// （可携 task 块与子行批次块），旧形态经本适配零改动接入。
func taskItemsFromResponses(respCh <-chan *sdkdto.TaskCreateResponse) <-chan *sdkdto.CreateStreamItem {
	itemCh := make(chan *sdkdto.CreateStreamItem)
	go func() {
		defer close(itemCh)
		for resp := range respCh {
			itemCh <- sdkdto.TaskItem(resp)
		}
	}()
	return itemCh
}
