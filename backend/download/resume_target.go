package download

// 续传目标身份与替换授权的重验：暂停恢复时不沿用「作品存在即替换 / 作品不存在即新建」
// 的假设。初始查重确认的目标（是否替换、目标作品 ID）写入暂存作用域内的锚点文件，
// 恢复时与本次查重结论比对：目标变化或已删除的替换目标不得自动改为新建；确认授权
// 记忆跨重启丢失时经既有确认机制重新确认。

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/library-squirrel/backend/base/logger"
)

// stagingTargetAnchorFile 暂存作用域内的目标锚点文件名（非 role_seq 形态，暂存枚举跳过）
const stagingTargetAnchorFile = ".download_target.json"

// stagingTargetAnchor 初始查重确认的目标快照（仅暂存作用域内，不写业务表）
type stagingTargetAnchor struct {
	Version   int   `json:"version"`
	IsReplace bool  `json:"isReplace"`
	WorkID    int64 `json:"workId"`
}

// writeTargetAnchor 在下载开始前记录本轮目标（暂存目录不存在时不写）。
func (sess *execSession) writeTargetAnchor() {
	workDir := sess.deps.WorkDirProvider.GetWorkDir()
	if workDir == "" {
		return
	}
	dir := sess.deps.StagingPaths.StagingPath(workDir, sess.taskId)
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return
	}
	anchor := stagingTargetAnchor{Version: 1, IsReplace: sess.isReplace}
	if sess.isReplace {
		anchor.WorkID = sess.workId
	}
	data, err := json.Marshal(anchor)
	if err != nil {
		return
	}
	if err := os.WriteFile(filepath.Join(dir, stagingTargetAnchorFile), data, 0o644); err != nil {
		logger.Log.Warnf("[Download] 任务 %d 写续传目标锚点失败（恢复时按查重重验）: %v", sess.taskId, err)
	}
}

// readTargetAnchor 读取目标锚点（不存在/损坏返回 nil，恢复按无锚点的重验路径处理）。
func (sess *execSession) readTargetAnchor() *stagingTargetAnchor {
	workDir := sess.deps.WorkDirProvider.GetWorkDir()
	if workDir == "" {
		return nil
	}
	dir := sess.deps.StagingPaths.StagingPath(workDir, sess.taskId)
	data, err := os.ReadFile(filepath.Join(dir, stagingTargetAnchorFile))
	if err != nil {
		return nil
	}
	var a stagingTargetAnchor
	if err := json.Unmarshal(data, &a); err != nil || a.Version != 1 {
		return nil
	}
	return &a
}

// resolveResumeTarget 恢复时重验目标身份与替换授权。返回 done=true 表示已收口（失败/跳过/
// 中断），调用方直接返回 result。
func (sess *execSession) resolveResumeTarget() (comboResult, bool) {
	anchor := sess.readTargetAnchor()
	if sess.deps.DuplicateChecker == nil {
		// 未注入查重能力（测试桩/独立使用）：只按复合键定位，降级为失败而非自动新建
		if sess.deps.WorkLocator == nil || !sess.workTask.SiteID.Valid || !sess.workTask.SiteWorkID.Valid || sess.workTask.SiteWorkID.String == "" {
			return sess.resumeTargetFail("缺少站点复合键，无法重验续传目标")
		}
		work, err := sess.deps.WorkLocator.GetBySiteAndSiteWorkID(sess.runCtx(), sess.workTask.SiteID.Int64, sess.workTask.SiteWorkID.String)
		if err != nil || work == nil {
			logger.Log.Warnf("[Download] 任务 %d 定位所属作品失败(site=%d siteWorkId=%s): %v",
				sess.taskId, sess.workTask.SiteID.Int64, sess.workTask.SiteWorkID.String, err)
			return sess.resumeTargetFail("原作品已不存在，不能自动改为新建，请重新执行任务")
		}
		sess.workId = work.GetID()
		sess.isReplace = true
		return 0, false
	}

	// 重新查重并核对授权（未授权冲突经既有确认机制重新确认；确认记忆缺失时重问）
	sess.existingWorkId = 0
	skip, interrupted := sess.checkDuplicate()
	if interrupted {
		return comboInterrupted, true
	}
	if skip {
		return comboFinished, true
	}
	if sess.existingWorkId > 0 {
		if anchor != nil && anchor.IsReplace && anchor.WorkID > 0 && anchor.WorkID != sess.existingWorkId {
			return sess.resumeTargetFail(fmt.Sprintf("原替换目标已变化（曾为作品 %d，现为作品 %d），请重新执行任务", anchor.WorkID, sess.existingWorkId))
		}
		sess.workId = sess.existingWorkId
		sess.existingWorkId = 0
		sess.isReplace = true
		return 0, false
	}
	// 未命中已有作品
	if anchor != nil && anchor.IsReplace {
		return sess.resumeTargetFail("原替换目标已不存在，不能自动改为新建，请重新执行任务")
	}
	if !sess.mode.hasWorkInfo() {
		return sess.resumeTargetFail("未找到任务对应的作品，无法重新下载资源")
	}
	// 新作品：提交期才创建作品行
	sess.isReplace = false
	return 0, false
}

// resumeTargetFail 恢复目标身份重验失败：按任务实际模式收口（资源组合失败终态/纯信息
// 携带错误说明的回退态）。
func (sess *execSession) resumeTargetFail(msg string) (comboResult, bool) {
	logger.Log.Errorf("[Download] 任务 %d %s", sess.taskId, msg)
	return sess.comboFail(msg), true
}
