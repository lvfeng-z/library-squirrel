package plugin

import (
	"context"

	"github.com/library-squirrel/backend/base/model"
	domain "github.com/library-squirrel/backend/base/model/dto"
	"github.com/library-squirrel/backend/base/model/entity"
)

// Handler 插件 Handler
type Handler struct {
	svc *Service
}

// NewHandler 创建插件 Handler
func NewHandler(svc *Service) *Handler {
	return &Handler{svc: svc}
}

// ========== 增删改操作 ==========

// successOrDegraded 成功响应构造：degraded 非空时 Msg 携带降级文案（操作主体成功、附带环节
// 失败的提醒），空时回落默认成功文案 "success"
func successOrDegraded[T any](data T, degraded string) *model.ApiResponse[T] {
	if degraded != "" {
		return model.SuccessWithMsg(data, degraded)
	}
	return model.Success(data)
}

// InstallFromPath 从插件包路径安装插件。trusted 透传用户知情同意结果（true=用户已确认信任，false=绕过 UI 的异常安装）
func (h *Handler) InstallFromPath(ctx context.Context, packagePath string, trusted bool) *model.ApiResponse[*domain.PluginDTO] {
	result, degraded, err := h.svc.InstallFromPath(ctx, packagePath, trusted)
	if err != nil {
		return model.HandleError[*domain.PluginDTO](err)
	}
	return successOrDegraded(domain.NewPluginDTO(result), degraded)
}

// Reinstall 重新安装插件。信任沿用原记录：bundled 强制已信任，第三方保持修复前的信任状态
// （重装不重写用户对插件的信任声明）
func (h *Handler) Reinstall(ctx context.Context, pluginPublicId string) *model.ApiResponse[*domain.PluginDTO] {
	result, degraded, err := h.svc.Reinstall(ctx, pluginPublicId)
	if err != nil {
		return model.HandleError[*domain.PluginDTO](err)
	}
	return successOrDegraded(domain.NewPluginDTO(result), degraded)
}

// ReinstallFromPath 从指定路径重新安装插件（选择安装包修复）。信任沿用原记录：
// bundled 强制已信任，第三方保持修复前的信任状态（换上新包同样保持）
func (h *Handler) ReinstallFromPath(ctx context.Context, pluginPublicId string, packagePath string) *model.ApiResponse[*domain.PluginDTO] {
	result, degraded, err := h.svc.ReinstallFromPath(ctx, pluginPublicId, packagePath)
	if err != nil {
		return model.HandleError[*domain.PluginDTO](err)
	}
	return successOrDegraded(domain.NewPluginDTO(result), degraded)
}

// ========== 检查更新流 ==========

// GetPendingUpgrades 获取插件更新待办（available 可答复计入红点；forced/error 只读告知）
func (h *Handler) GetPendingUpgrades(ctx context.Context) *model.ApiResponse[[]*domain.PendingUpgradeDTO] {
	return model.Success(h.svc.GetPendingUpgrades(ctx))
}

// ApplyPendingUpgrade 答复「升级」：对 available 待办执行运行期换版（当次会话生效，运行中任务被参与者否决）
func (h *Handler) ApplyPendingUpgrade(ctx context.Context, pluginPublicId string) *model.ApiResponse[*domain.PluginDTO] {
	result, degraded, err := h.svc.ApplyPendingUpgrade(ctx, pluginPublicId)
	if err != nil {
		return model.HandleError[*domain.PluginDTO](err)
	}
	return successOrDegraded(domain.NewPluginDTO(result), degraded)
}

// DeclinePendingUpgrade 答复「跳过此构建」：持久化拒绝标记，下次启动对等值 buildId 静默跳过
func (h *Handler) DeclinePendingUpgrade(ctx context.Context, pluginPublicId string) *model.ApiResponse[*domain.PluginDTO] {
	result, err := h.svc.DeclinePendingUpgrade(ctx, pluginPublicId)
	if err != nil {
		return model.HandleError[*domain.PluginDTO](err)
	}
	return model.Success(domain.NewPluginDTO(result))
}

// RestorePendingUpgrade 「重新提示」：清除拒绝标记并立即重跑检测重建待办（反悔入口）
func (h *Handler) RestorePendingUpgrade(ctx context.Context, pluginPublicId string) *model.ApiResponse[*domain.PluginDTO] {
	result, err := h.svc.RestorePendingUpgrade(ctx, pluginPublicId)
	if err != nil {
		return model.HandleError[*domain.PluginDTO](err)
	}
	return model.Success(domain.NewPluginDTO(result))
}

// Uninstall 卸载插件
func (h *Handler) Uninstall(ctx context.Context, pluginPublicId string) *model.ApiResponse[any] {
	return model.HandleVoid(h.svc.Uninstall(ctx, pluginPublicId))
}

// SetTrusted 设置插件信任状态（手动信任/取消信任）。trusted=true 时后端激活插件；
// trusted=false 即时停用运行时，force=前端确认对话框明示代价后强制停（跳过参与者否决检查）
func (h *Handler) SetTrusted(ctx context.Context, pluginPublicId string, trusted bool, force bool) *model.ApiResponse[*domain.PluginDTO] {
	result, degraded, err := h.svc.SetTrusted(ctx, pluginPublicId, trusted, force)
	if err != nil {
		return model.HandleError[*domain.PluginDTO](err)
	}
	return successOrDegraded(domain.NewPluginDTO(result), degraded)
}

// ActivatePlugin 激活插件（插件管理页「设置」确认流的后端通路）：按 publicId 查实体后走唯一
// 激活入口。状态机内建幂等（已运行直接成功）；未信任插件被信任门控拒绝，原因经 Msg 返回供前端
// 透传展示
func (h *Handler) ActivatePlugin(ctx context.Context, pluginPublicId string) *model.ApiResponse[any] {
	plugin, err := h.svc.GetByPublicId(ctx, pluginPublicId)
	if err != nil {
		return model.HandleError[any](err)
	}
	if plugin == nil {
		return model.HandleError[any](ErrPluginNotFound)
	}
	return model.HandleVoid(h.svc.ActivatePlugin(ctx, plugin))
}

// ========== 查询操作 ==========

// GetById 根据ID获取
func (h *Handler) GetById(ctx context.Context, id int64) *model.ApiResponse[*domain.PluginDTO] {
	result, err := h.svc.GetById(ctx, id)
	if err != nil {
		return model.HandleError[*domain.PluginDTO](err)
	}
	return model.Success(domain.NewPluginDTO(result))
}

// GetByPublicId 根据公开ID获取插件
func (h *Handler) GetByPublicId(ctx context.Context, publicId string) *model.ApiResponse[*domain.PluginDTO] {
	result, err := h.svc.GetByPublicId(ctx, publicId)
	if err != nil {
		return model.HandleError[*domain.PluginDTO](err)
	}
	return model.Success(domain.NewPluginDTO(result))
}

// Page 分页查询
func (h *Handler) Page(ctx context.Context, page *model.Page[domain.PluginDTO], query PluginQueryDTO) *model.ApiResponse[*model.Page[domain.PluginDTO]] {
	if page == nil {
		page = &model.Page[domain.PluginDTO]{}
	}
	entityPage := &model.Page[entity.Plugin]{
		PageNumber: page.PageNumber,
		PageSize:   page.PageSize,
	}
	result, err := h.svc.Page(ctx, entityPage, query)
	if err != nil {
		return model.HandleError[*model.Page[domain.PluginDTO]](err)
	}
	// 转换为 DTO
	data := make([]*domain.PluginDTO, 0, len(result.Data))
	for _, plugin := range result.Data {
		data = append(data, domain.NewPluginDTO(plugin))
	}
	return model.Success(&model.Page[domain.PluginDTO]{
		PageNumber:   result.PageNumber,
		PageSize:     result.PageSize,
		PageCount:    result.PageCount,
		DataCount:    result.DataCount,
		CurrentCount: result.CurrentCount,
		Data:         data,
	})
}

// CheckInstalled 检查插件是否已安装
func (h *Handler) CheckInstalled(ctx context.Context, publicId string) *model.ApiResponse[bool] {
	return model.HandleResult(h.svc.CheckInstalled(ctx, publicId))
}

// GetPluginRoot 获取插件根目录
func (h *Handler) GetPluginRoot() *model.ApiResponse[string] {
	result := h.svc.GetPluginRoot()
	return model.Success(result)
}

// GetPluginStatus 获取插件状态
func (h *Handler) GetPluginStatus(ctx context.Context, pluginPublicId string) *model.ApiResponse[*PluginStatusDTO] {
	result, err := h.svc.GetPluginStatus(ctx, pluginPublicId)
	if err != nil {
		return model.HandleError[*PluginStatusDTO](err)
	}
	return model.Success(result)
}
