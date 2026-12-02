package task

import (
	"context"

	"github.com/library-squirrel/backend/base/model"
	dto2 "github.com/library-squirrel/backend/base/model/dto"
	entity2 "github.com/library-squirrel/backend/base/model/entity"
	sdkdto "github.com/lvfeng-z/library-squirrel-sdk/dto"
)

// Handler 任务 Handler
type Handler struct {
	svc *Service
}

// NewHandler 创建任务 Handler
func NewHandler(svc *Service) *Handler {
	return &Handler{svc: svc}
}

// ========== 增删改操作 ==========

// Save 保存任务（核心行 + 作品任务领域行成对创建）
func (h *Handler) Save(ctx context.Context, task *sdkdto.TaskDTO) *model.ApiResponse[int64] {
	domainTask := dto2.ToTaskEntity(task)
	domainWorkTask := dto2.ToWorkTaskEntity(task)

	if err := h.svc.Save(ctx, domainTask, domainWorkTask); err != nil {
		return model.HandleError[int64](err)
	}
	return model.Success(domainTask.GetID())
}

// Update 更新任务（核心行部分更新；作品任务领域行全字段 UPSERT）
func (h *Handler) Update(ctx context.Context, task *sdkdto.TaskDTO) *model.ApiResponse[any] {
	domainTask := dto2.ToTaskEntity(task)
	domainWorkTask := dto2.ToWorkTaskEntity(task)

	if err := h.svc.Update(ctx, domainTask, domainWorkTask); err != nil {
		return model.HandleError[any](err)
	}
	return model.Success[any](nil)
}

// RefreshStatus 刷新父任务状态（按子任务状态聚合重算；叶子/独立任务无子行，无操作）
func (h *Handler) RefreshStatus(ctx context.Context, taskId int64) *model.ApiResponse[int64] {
	return model.HandleResult(h.svc.RefreshTaskStatus(ctx, taskId))
}

// SetTreeStatus 设置任务树状态
func (h *Handler) SetTreeStatus(ctx context.Context, taskIds []int64, status int, includeStatus []int) *model.ApiResponse[int64] {
	// 转换status
	taskStatus := TaskStatusEnum(status)
	// 转换includeStatus
	var incStatus []TaskStatusEnum
	for _, s := range includeStatus {
		incStatus = append(incStatus, TaskStatusEnum(s))
	}

	result, err := h.svc.SetTreeStatus(ctx, taskIds, taskStatus, incStatus...)
	if err != nil {
		return model.HandleError[int64](err)
	}
	return model.Success(result)
}

// CreateTask 创建任务
func (h *Handler) CreateTask(ctx context.Context, req *dto2.CreateTaskRequest) *model.ApiResponse[int64] {
	result, err := h.svc.CreateTask(ctx, req)
	if err != nil {
		return model.HandleError[int64](err)
	}
	return model.Success(result.GetID())
}

// DeleteTask 删除任务（包含子任务）- 批量删除
func (h *Handler) DeleteTask(ctx context.Context, ids []int64) *model.ApiResponse[any] {
	return model.HandleVoid(h.svc.DeleteTask(ctx, ids))
}

// CreateTaskByURL 根据传入的url创建任务（交互面：请求携带显选键时该扩展点候选置于路由首位；
// 命中多个候选且未显选时先查消歧记忆，命中直路由，否则响应为冲突载荷且未调用任何插件，
// 由前端选择后带键重发；Remember 为显选附带「记住此选择」勾选态，路由成功后落记忆）
func (h *Handler) CreateTaskByURL(ctx context.Context, req *CreateTaskByURLRequest) *model.ApiResponse[*CreateTaskByURLResponse] {
	return model.HandleResult(h.svc.CreateTaskByURLWithChoice(ctx, req.URL, req.ChosenPluginPublicId, req.ChosenExtensionId, req.Remember))
}

// ========== 查询操作 ==========

// ListParentSummaries 按子任务汇总指定父任务的状态与完成数。
func (h *Handler) ListParentSummaries(ctx context.Context, ids []int64) *model.ApiResponse[[]ParentTaskSummary] {
	return model.HandleResult(h.svc.ListParentSummaries(ctx, ids))
}

// GetById 根据ID获取（核心行 + 作品任务领域行组装）
func (h *Handler) GetById(ctx context.Context, id int64) *model.ApiResponse[*sdkdto.TaskDTO] {
	task, workTask, err := h.svc.GetById(ctx, id)
	if err != nil {
		return model.HandleError[*sdkdto.TaskDTO](err)
	}
	return model.Success(dto2.AssembleTaskDTO(task, workTask, nil))
}

// QueryPage 分页查询
func (h *Handler) QueryPage(ctx context.Context, page *model.Page[sdkdto.TaskDTO], query TaskQueryDTO) *model.ApiResponse[*model.Page[sdkdto.TaskDTO]] {
	if page == nil {
		page = &model.Page[sdkdto.TaskDTO]{}
	}
	entityPage := &model.Page[entity2.Task]{
		PageNumber: page.PageNumber,
		PageSize:   page.PageSize,
	}
	result, err := h.svc.Page(ctx, entityPage, query)
	if err != nil {
		return model.HandleError[*model.Page[sdkdto.TaskDTO]](err)
	}
	// 转换为 DTO
	data := make([]*sdkdto.TaskDTO, 0, len(result.Data))
	for _, pair := range result.Data {
		data = append(data, dto2.AssembleTaskDTO(pair.Task, pair.WorkTask, nil))
	}
	return model.Success(&model.Page[sdkdto.TaskDTO]{
		PageNumber:   result.PageNumber,
		PageSize:     result.PageSize,
		PageCount:    result.PageCount,
		DataCount:    result.DataCount,
		CurrentCount: result.CurrentCount,
		Data:         data,
	})
}

// QueryParentPage 分页查询父任务（返回带站点名称的 TaskProgressTreeDTO）
func (h *Handler) QueryParentPage(ctx context.Context, page *model.Page[dto2.TaskProgressTreeDTO], query TaskQueryDTO) *model.ApiResponse[*model.Page[dto2.TaskProgressTreeDTO]] {
	if page == nil {
		page = &model.Page[dto2.TaskProgressTreeDTO]{}
	}
	entityPage := &model.Page[entity2.Task]{
		PageNumber: page.PageNumber,
		PageSize:   page.PageSize,
	}
	result, err := h.svc.QueryParentPage(ctx, entityPage, query)
	if err != nil {
		return model.HandleError[*model.Page[dto2.TaskProgressTreeDTO]](err)
	}
	enriched, err := h.svc.EnrichTaskProgressTreePage(ctx, result)
	if err != nil {
		return model.HandleError[*model.Page[dto2.TaskProgressTreeDTO]](err)
	}
	return model.Success(enriched)
}

// QueryChildrenTaskPage 查询子任务分页（返回带站点名称的 TaskProgressTreeDTO）
func (h *Handler) QueryChildrenTaskPage(ctx context.Context, page *model.Page[dto2.TaskProgressTreeDTO], query TaskQueryDTO) *model.ApiResponse[*model.Page[dto2.TaskProgressTreeDTO]] {
	if page == nil {
		page = &model.Page[dto2.TaskProgressTreeDTO]{}
	}
	entityPage := &model.Page[entity2.Task]{
		PageNumber: page.PageNumber,
		PageSize:   page.PageSize,
	}
	result, err := h.svc.QueryChildrenTaskPage(ctx, entityPage, query)
	if err != nil {
		return model.HandleError[*model.Page[dto2.TaskProgressTreeDTO]](err)
	}
	enriched, err := h.svc.EnrichTaskProgressTreePage(ctx, result)
	if err != nil {
		return model.HandleError[*model.Page[dto2.TaskProgressTreeDTO]](err)
	}
	return model.Success(enriched)
}

// ListChildrenTask 查询子任务列表
func (h *Handler) ListChildrenTask(ctx context.Context, pid int64) *model.ApiResponse[[]*sdkdto.TaskDTO] {
	pairs, err := h.svc.ListChildrenTask(ctx, pid)
	if err != nil {
		return model.HandleError[[]*sdkdto.TaskDTO](err)
	}
	// 转换为 DTO
	resultDTOs := make([]*sdkdto.TaskDTO, len(pairs))
	for i, pair := range pairs {
		resultDTOs[i] = dto2.AssembleTaskDTO(pair.Task, pair.WorkTask, nil)
	}
	return model.Success(resultDTOs)
}

// ListTasksBySiteAndSiteWorkID 根据站点和站点作品ID查询关联任务列表（供前端选择板块执行的任务）
func (h *Handler) ListTasksBySiteAndSiteWorkID(ctx context.Context, siteId int64, siteWorkId string) *model.ApiResponse[[]*sdkdto.TaskDTO] {
	pairs, err := h.svc.ListBySiteAndSiteWorkID(ctx, siteId, siteWorkId)
	if err != nil {
		return model.HandleError[[]*sdkdto.TaskDTO](err)
	}
	resultDTOs := make([]*sdkdto.TaskDTO, len(pairs))
	for i, pair := range pairs {
		resultDTOs[i] = dto2.AssembleTaskDTO(pair.Task, pair.WorkTask, nil)
	}
	return model.Success(resultDTOs)
}

// QueryTreeDataPage 查询任务树数据分页
func (h *Handler) QueryTreeDataPage(ctx context.Context, page *model.Page[sdkdto.TaskDTO], query TaskQueryDTO) *model.ApiResponse[*dto2.TreeDataPageDTO] {
	return model.HandleResult(h.svc.QueryTreeDataPage(ctx, page.PageNumber, page.PageSize, &query))
}

// ListTaskTree 获取任务树列表（核心行 + 领域行双查组装）
func (h *Handler) ListTaskTree(ctx context.Context, taskIds []int64, includeStatus ...int) *model.ApiResponse[[]*sdkdto.TaskDTO] {
	// 转换 includeStatus
	var statusEnums []TaskStatusEnum
	for _, s := range includeStatus {
		statusEnums = append(statusEnums, TaskStatusEnum(s))
	}
	rows, err := h.svc.ListTaskTree(ctx, taskIds, statusEnums...)
	if err != nil {
		return model.HandleError[[]*sdkdto.TaskDTO](err)
	}
	// 转换为 DTO：按共享主键关联各类领域行统一组装
	resultDTOs := make([]*sdkdto.TaskDTO, len(rows.Tasks))
	for i, t := range rows.Tasks {
		resultDTOs[i] = dto2.AssembleTaskDTO(t, rows.WorkTasks[t.GetID()], rows.ShareTasks[t.GetID()])
	}
	return model.Success(resultDTOs)
}

// ListStatus 查询状态列表
func (h *Handler) ListStatus(ctx context.Context, ids []int64) *model.ApiResponse[[]*dto2.TaskProgressDTO] {
	return model.HandleResult(h.svc.ListStatus(ctx, ids))
}

// ListSchedule 查询任务进度列表
func (h *Handler) ListSchedule(ctx context.Context, ids []int64) *model.ApiResponse[[]*dto2.TaskProgressDTO] {
	return model.HandleResult(h.svc.ListSchedule(ctx, ids))
}
