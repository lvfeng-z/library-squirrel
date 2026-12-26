package download

// PluginDownloadStrategy 插件下载任务的执行面策略（task_type = "plugin-download"）：
// 板块组合执行 + 多轨下载/续传 + 替换链的领域主体，经 StrategyHandle 上报终态/进度/覆盖确认/跳过收口。
// 暂停/停止命令处理时的插件 RPC 转发经 InterruptNotifier 提供（控制面对策略按类型断言调用）。

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/library-squirrel/backend/base/logger"
	"github.com/library-squirrel/backend/base/model/dto"
	"github.com/library-squirrel/backend/base/probe"
	"github.com/library-squirrel/backend/taskManager"

	sdkdto "github.com/lvfeng-z/library-squirrel-sdk/dto"
)

// PluginDownloadStrategy 插件下载执行面策略。每次 Execute 自建执行会话（work_task 行快照/
// 流集合/软暂停信号消费等会话态），无跨执行可变状态
type PluginDownloadStrategy struct {
	deps *Deps
}

// NewPluginDownloadStrategy 构造插件下载执行面策略
func NewPluginDownloadStrategy(deps *Deps) *PluginDownloadStrategy {
	return &PluginDownloadStrategy{deps: deps}
}

// Execute 插件下载任务主体执行入口：按 taskId 查作品任务领域行（行缺失即失败收口），
// 按领域行的插件身份取执行器，据恢复信号分叉——恢复且暂存目录有轨道文件时走跨重启续传
// （暂存枚举推导偏移；暂存为空/作品定位失败时续传主体内部降级完整重新执行），其余走板块
// 组合执行（重走查重/板块选择/替换链）。中断（暂停/停止）不上报终态交控制面接管
func (s *PluginDownloadStrategy) Execute(handle taskManager.StrategyHandle) {
	task := handle.Task()
	var taskId int64
	if task != nil {
		taskId = task.GetID()
	}
	// 测点：单任务执行面全程分段。outcome 路径取值：combo=全新组合执行、resume=跨重启续传、
	// fail_no_domain_row=领域行缺失/非取消类查询错误收口、fail_no_executor=执行器获取失败、
	// paused_interrupted=首查被 RunCtx 取消中断——未做业务判定、未上报终态，直接让位控制面按
	// 暂停/停止语义收口（实机断言「取消型不再落 fail_no_domain_row」即以此值为据）
	probeOutcome := "combo"
	// 测点补充：GetById 原始错误分类——ctx_canceled=err 包裹链含 context.Canceled（取消型
	// 查询失败）、other=非取消类查询错误、none=查询成功（wt==nil 的行缺失也归 none）。仅观测
	// 字段，不参与任何业务分支
	probeErrKind := "none"
	probeSpan := probe.Start("task_exec", nil)
	if probeSpan != nil {
		defer func() {
			probeSpan.End(map[string]any{"task_id": taskId, "outcome": probeOutcome, "err_kind": probeErrKind})
		}()
	}
	wt, err := s.deps.WorkTasks.GetById(handle.RunCtx(), taskId)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			// 取消型查询失败（err 包裹链含 context.Canceled）：暂停/停止命令的即时 runCancel
			// 命中「入口 gate（model.go:535）→ 本首查」竞态窗口时，GetById 携带已取消的 RunCtx
			// 返回 ctx 错误。按中断契约（RunCtx 取消→尽快返回且不上报终态，状态由控制面接管）
			// 不做业务判定直接让位——不落 Failed、不报「缺少领域数据」。控制面对「未上报终态且
			// RunCtx 已取消」按中断收口（runStrategy → runResultPaused），与 handlePauseCmd 既有
			// 收尾合流：暂停→Pausing→Paused（恢复新轮重建 runCtx 重新首查，未完成工作正常推进、
			// 不重复执行——中断先于执行器获取，无任何已产副作用），停止→handleStopCmd 置
			// Failed("任务被用户停止")。
			// 归类安全性：GetById 的 err 来自注入的 RunCtx（GORM WithContext 直通 database/sql），
			// errors.Is 命中 context.Canceled 即 RunCtx 已取消且取消态粘滞，控制面复查 runCtx.Err()
			// 必非空——本返回不会落入「未上报终态」契约违约防御分支。
			probeOutcome = "paused_interrupted"
			probeErrKind = "ctx_canceled"
			logger.Log.Infof("[Download] 任务 %d 首查领域行被取消（暂停/停止中断），让位控制面收尾: %v", taskId, err)
			return
		}
		// 非取消类查询错误（DB 真实错误）：维持现状语义——现状对一切 err 与行缺失同分支同文案
		// 收口，本修复只分流取消型，此类不越界改动（含 context.DeadlineExceeded：RunCtx 由
		// WithCancel 派生恒无 deadline，驱动自身超时包裹的错误属 DB 真实错误，按现状收口）。
		probeOutcome = "fail_no_domain_row"
		probeErrKind = "other"
		logger.Log.Warnf("[Download] 任务 %d 查询作品任务领域行失败（按领域数据缺失收口）: %v", taskId, err)
		handle.Fail("任务缺少作品领域数据")
		return
	}
	if wt == nil {
		// 领域行真实缺失（err==nil，建树链异常窗口遗留）：既有业务缺失语义逐字节保持
		probeOutcome = "fail_no_domain_row"
		handle.Fail("任务缺少作品领域数据")
		return
	}
	exec, execErr := s.deps.PluginExecFactory.Executor(wt.PluginPublicID.String)
	if execErr != nil {
		probeOutcome = "fail_no_executor"
		handle.Fail(fmt.Sprintf("获取插件执行器失败: %v", execErr))
		return
	}
	sess := newExecSession(s.deps, handle, wt)
	sess.pluginExec = exec
	sess.mode = runModeFromTask(wt)
	if handle.ResumeRequested() && sess.stagingHasFiles() {
		probeOutcome = "resume"
		sess.resumeFromPersistedState()
		return
	}
	if !sess.prepareFreshExecution() {
		return
	}
	sess.runSectionCombo()
}

// removeStagingDir 暂存清理入口（测试替换注入清理失败；生产为 os.RemoveAll）
var removeStagingDir = os.RemoveAll

// prepareFreshExecution 全新执行（含失败重试与重启后重试）前核对：执行入口保护判定 →
// 清空本任务上一轮暂存并复查（清理失败阻止写入）→ 再核保护。暂停恢复不走此处。
func (sess *execSession) prepareFreshExecution() bool {
	if sess.deps.DownloadCommits != nil {
		if err := sess.deps.DownloadCommits.CheckExecutionAllowed(sess.runCtx(), sess.taskId); err != nil {
			sess.freshExecutionFail(fmt.Sprintf("任务受下载提交保护或保护范围不确定，已阻止执行: %v", err))
			return false
		}
	}
	workDir := sess.deps.WorkDirProvider.GetWorkDir()
	if workDir == "" {
		return true // 工作目录未配置由板块组合入口按原语义收口
	}
	stagingDir := sess.deps.StagingPaths.StagingPath(workDir, sess.taskId)
	if err := removeStagingDir(stagingDir); err != nil {
		sess.freshExecutionFail(fmt.Sprintf("清理任务上一轮暂存失败，已阻止本轮写入: %v", err))
		return false
	}
	if _, statErr := os.Stat(stagingDir); !os.IsNotExist(statErr) {
		sess.freshExecutionFail("清理任务上一轮暂存失败（暂存目录仍存在），已阻止本轮写入")
		return false
	}
	if sess.deps.DownloadCommits != nil {
		if err := sess.deps.DownloadCommits.CheckExecutionAllowed(sess.runCtx(), sess.taskId); err != nil {
			sess.freshExecutionFail(fmt.Sprintf("清理后复查下载提交保护失败，已阻止执行: %v", err))
			return false
		}
		if rel, rerr := stagingRelPath(workDir, stagingDir); rerr == nil {
			if perr := sess.deps.DownloadCommits.CheckPathsAllowed(sess.runCtx(), rel); perr != nil {
				sess.freshExecutionFail(fmt.Sprintf("暂存路径受下载提交保护，已阻止写入: %v", perr))
				return false
			}
		}
	}
	return true
}

// freshExecutionFail 全新执行前核对失败收口（不写正式结果）。
func (sess *execSession) freshExecutionFail(msg string) {
	logger.Log.Errorf("[Download] 任务 %d %s", sess.taskId, msg)
	sess.comboFail(msg)
}

// NotifyInterrupt 暂停/停止命令处理时的插件 RPC 转发：自查任务核心行与作品任务领域行组装
// 参数，stop=true 走 Stop（放弃语义）、否则走 Pause（保留已落盘字节供续传）。RPC 失败仅
// 告警——中断的主体信号是运行 ctx 取消，插件侧通知为尽力而为
func (s *PluginDownloadStrategy) NotifyInterrupt(ctx context.Context, taskID int64, stop bool) {
	if s.deps == nil || s.deps.TaskCoreReader == nil || s.deps.WorkTasks == nil || s.deps.PluginExecFactory == nil {
		return
	}
	// 测点：通知分段计时（任务核心行查询、领域行查询、执行器获取、插件 RPC 各自墙钟与次数；
	// 控制面 interrupt_notify 事件为 actor 侧总段，本事件为其分段拆解）
	probeOn := probe.On()
	var coreMs, wtMs, execMs, rpcMs float64
	var rpcErr error
	rpcKind := "pause"
	if stop {
		rpcKind = "stop"
	}
	t0 := probeNow(probeOn)
	task, err := s.deps.TaskCoreReader.GetById(ctx, taskID)
	coreMs = probeSince(probeOn, t0)
	if err != nil || task == nil {
		logger.Log.Warnf("[Download] 任务 %d 中断通知组装失败: 查询任务核心行失败 %v", taskID, err)
		probeEmitNotify(probeOn, taskID, stop, rpcKind, coreMs, wtMs, execMs, rpcMs, "query_core", err)
		return
	}
	t0 = probeNow(probeOn)
	wt, err := s.deps.WorkTasks.GetById(ctx, taskID)
	wtMs = probeSince(probeOn, t0)
	if err != nil || wt == nil {
		logger.Log.Warnf("[Download] 任务 %d 中断通知组装失败: 查询作品任务领域行失败 %v", taskID, err)
		probeEmitNotify(probeOn, taskID, stop, rpcKind, coreMs, wtMs, execMs, rpcMs, "query_work_task", err)
		return
	}
	t0 = probeNow(probeOn)
	exec, err := s.deps.PluginExecFactory.Executor(wt.PluginPublicID.String)
	execMs = probeSince(probeOn, t0)
	if err != nil {
		logger.Log.Warnf("[Download] 任务 %d 中断通知获取执行器失败: %v", taskID, err)
		probeEmitNotify(probeOn, taskID, stop, rpcKind, coreMs, wtMs, execMs, rpcMs, "executor", err)
		return
	}
	param := &sdkdto.TaskResParam{
		Task: dto.AssembleTaskDTO(task, wt, nil),
	}
	t0 = probeNow(probeOn)
	if stop {
		rpcErr = exec.Stop(ctx, param)
		if rpcErr != nil {
			logger.Log.Errorf("[Download] 任务 %d 插件 Stop 失败: %v", taskID, rpcErr)
		}
	} else {
		rpcErr = exec.Pause(ctx, param)
		if rpcErr != nil {
			logger.Log.Warnf("[Download] 任务 %d 插件 Pause 失败: %v", taskID, rpcErr)
		}
	}
	rpcMs = probeSince(probeOn, t0)
	probeEmitNotify(probeOn, taskID, stop, rpcKind, coreMs, wtMs, execMs, rpcMs, "rpc", rpcErr)
}

// probeNow/probeSince/probeEmitNotify 通知分段计时的测点辅助：测点关闭时 probeNow 返回零值、
// probeSince 恒零（不产生 time.Since 调用），事件只读观测不参与业务分支
func probeNow(on bool) time.Time {
	if !on {
		return time.Time{}
	}
	return time.Now()
}

func probeSince(on bool, t time.Time) float64 {
	if !on || t.IsZero() {
		return 0
	}
	return probe.Ms(time.Since(t))
}

func probeEmitNotify(on bool, taskID int64, stop bool, rpcKind string, coreMs, wtMs, execMs, rpcMs float64, stage string, err error) {
	if !on {
		return
	}
	probe.Emit("notify_interrupt", map[string]any{
		"task_id": taskID, "stop": stop, "rpc_kind": rpcKind,
		"query_core_ms": coreMs, "query_work_task_ms": wtMs, "executor_ms": execMs, "rpc_ms": rpcMs,
		"stage": stage, "err": err != nil,
	})
}

// 编译期接口断言：暂停/停止命令处理的执行面通知能力（控制面按类型断言调用）
var _ taskManager.InterruptNotifier = (*PluginDownloadStrategy)(nil)
