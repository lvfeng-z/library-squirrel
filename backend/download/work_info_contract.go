package download

// 作品信息应答的同代契约校验（契约 26）。CreateWorkInfo 是作品元数据入库的唯一来源；
// 同代（声明 26）插件返回空作品、身份不符或缺必填字段的应答按插件错误收口——不改用
// Start/Resume 的附带 WorkResponse，也不提前保存不完整作品。

import (
	"errors"
	"fmt"
	"strings"

	"github.com/library-squirrel/backend/base/model/entity"

	sdkdto "github.com/lvfeng-z/library-squirrel-sdk/dto"
)

// ErrWorkInfoContractViolation CreateWorkInfo 应答违反同代插件契约（按插件错误处理）。
var ErrWorkInfoContractViolation = errors.New("插件错误：CreateWorkInfo 应答违反契约")

// ValidateWorkInfoResponse 校验 CreateWorkInfo 应答：作品非空、站点侧作品身份与任务一致、
// 作品名非空。任务身份缺失时只校验应答自身（无任务身份可比对）。
func ValidateWorkInfoResponse(workTask *entity.WorkTask, resp *sdkdto.WorkResponse) error {
	if resp == nil || resp.Work == nil {
		return fmt.Errorf("%w: 应答缺少作品信息", ErrWorkInfoContractViolation)
	}
	work := resp.Work
	if work.SiteWorkId == nil || strings.TrimSpace(*work.SiteWorkId) == "" {
		return fmt.Errorf("%w: 缺少站点侧作品身份", ErrWorkInfoContractViolation)
	}
	if workTask != nil && workTask.SiteWorkID.Valid && workTask.SiteWorkID.String != "" &&
		strings.TrimSpace(*work.SiteWorkId) != strings.TrimSpace(workTask.SiteWorkID.String) {
		return fmt.Errorf("%w: 作品身份 %q 与任务身份 %q 不一致",
			ErrWorkInfoContractViolation, *work.SiteWorkId, workTask.SiteWorkID.String)
	}
	if work.SiteWorkName == nil || strings.TrimSpace(*work.SiteWorkName) == "" {
		return fmt.Errorf("%w: 缺少作品名", ErrWorkInfoContractViolation)
	}
	return nil
}
