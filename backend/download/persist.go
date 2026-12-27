package download

// 入库编排（暂存模式）：执行前规划（最终路径解析+暂存写入器打开）与提交点
// （替换软删 → 入库事务：登记意图（撤回处置按轨声明）→ 落位（同卷 rename，操作抑制内置）
// → 业务事务内建行挂载并删登记行；失败按声明撤回）。
// 替换链坍缩到提交窗口——长下载全程零 DB 副作用，失败补偿为撤回+控制面复活。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/library-squirrel/backend/base/logger"
	"github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/base/probe"
	"github.com/library-squirrel/backend/downloadCommit"
	"github.com/library-squirrel/backend/duplicate"
	"github.com/library-squirrel/backend/persistentStore"
	"github.com/library-squirrel/backend/resource"
	"github.com/library-squirrel/backend/resourceMutation"
	"github.com/library-squirrel/backend/taskManager"

	sdkdto "github.com/lvfeng-z/library-squirrel-sdk/dto"
)

// commitWindowProbe 提交窗重验测点标识（进入受保护提交窗口一次）
const commitWindowProbe = "commit_window_revalidate"

// softDeleteReplacedStores 提交窗口首步（替换场景）：软删作品资源下所选角色的活行 store
// （委派 resource 替换能力，显式角色集合语义），完成后把被软删行清单登记进控制面——提交
// 序列此后失败时，Fail 上报经 setFailed 单点按清单复活受害者（同一调用栈内同步完成，
// 不跨会话）；提交成功则 Finish 清空登记（软删行进入被替换终态）。软删中途失败的已软删
// 部分清单同样登记（复活覆盖部分软删行）。任一被重执行的板块，只要该类型 store 在已有
// 作品上存在就软删；已完成行移文件入 backup 并写行内 backup_id，未完成行废弃文件，历史
// 残留死行不动；软删行入回收站文件条目由 TTL 收尾，resource_store 关联保留（复活即挂载回位）。
// 长下载期间不软删——失败/暂停/停止于下载窗口时旧 store 一动不动，无回滚需求
func (sess *execSession) softDeleteReplacedStores() error {
	if sess.deps.ReplaceStoreOps == nil {
		return fmt.Errorf("替换链能力未注入")
	}
	// 提交窗口不随执行 ctx 中断：序列一旦进入须走完（成功提交或同步补偿收口），
	// 软删/建行不受暂停/停止打断留下半提交态。受害者文件互斥已在窗口入口取得时
	// 经持锁原语软删（锁凭据显式传递——锁不可重入，持锁上下文走自取锁原语会自我等待）；
	// 提交窗未启用（CommitLocks 未装配的退化链）走自取锁原语
	roles := sess.replaceSoftDeleteRoles()
	var victims []resource.StoreRef
	var err error
	if sess.commitFileGuard != nil {
		deleted := false
		// 下载提交记录要求在旧文件移动前持久关联本轮替换备份操作：支持预分配标识的
		// 替换链在软删前经回调交出操作标识与受害者路径（旧文件仍未移动）。
		if sess.commitRegistered && sess.deps.DownloadCommits != nil {
			if withOps, ok := sess.deps.ReplaceStoreOps.(interface {
				SoftDeleteWorkStoreRolesLockedWithOps(ctx context.Context, workId int64, roles []string, lockedRelPaths []string, beforeMove func(opIDs []string, victimPaths []string) error) ([]resource.StoreRef, error)
			}); ok {
				victims, err = withOps.SoftDeleteWorkStoreRolesLockedWithOps(context.Background(), sess.workId, roles, sess.commitVictimPaths,
					func(opIDs []string, victimPaths []string) error {
						return sess.deps.DownloadCommits.AttachBackupOperations(context.Background(),
							sess.taskId, sess.handle.ExecutionID(), opIDs, victimPaths)
					})
				deleted = true
			}
		}
		if !deleted {
			victims, err = sess.deps.ReplaceStoreOps.SoftDeleteWorkStoreRolesLocked(context.Background(), sess.workId, roles, sess.commitVictimPaths)
		}
	} else {
		victims, err = sess.deps.ReplaceStoreOps.SoftDeleteWorkStoreRoles(context.Background(), sess.workId, roles)
	}
	if len(victims) > 0 {
		sess.handle.SetTerminalRollback(taskManager.TerminalRollback{Victims: victims})
	}
	if err != nil {
		return fmt.Errorf("替换软删旧资源失败: %w", err)
	}
	return nil
}

// openStagingTracks 执行前规划：为全部 specs 解析最终路径、打开暂存写入器。
// 命名解析时点在 Start/Resume 返回后（specs 已具名）——最终名前置解析，document lazy 轨
// （size<=0）同样在此解析（其 spec 已有 role+seq 与命名身份）；暂存文件名按 role_seq 键，
// 与最终名解耦。stagedOffsets 为各轨预置的（role,seq）→已落盘偏移（全新执行为空 map，
// 续传恢复传入暂存枚举结果——非零偏移轨按续传打开并前缀入哈希；续传打开失败的轨降级
// 全新写并记 Warn 日志）
func (sess *execSession) openStagingTracks(specs []*sdkdto.StoreSpec, baseRelPath string,
	stagedOffsets map[storeIdentity]int64, specSeq map[*sdkdto.StoreSpec]int) ([]*streamController, error) {
	workDir := sess.deps.WorkDirProvider.GetWorkDir()
	stagingDir, err := sess.deps.StagingPaths.EnsureStagingScope(sess.runCtx(), workDir, sess.taskId)
	if err != nil {
		return nil, fmt.Errorf("创建暂存作用域失败: %w", err)
	}

	streams := make([]*streamController, 0, len(specs))
	for _, spec := range specs {
		seq := specSeq[spec]
		relPath, fileName, err := resolveStorePath(spec, baseRelPath, seq)
		if err != nil {
			return nil, err
		}
		stagingName := sess.deps.StagingPaths.StagingFileName(spec.Role, seq, normalizeExt(spec.Format))
		stagingAbs := filepath.Join(stagingDir, stagingName)
		// 打开写入器前核对下载提交保护：本任务受保护或目标/暂存路径落在未收口记录范围时
		// 拒绝写入（保护范围无法确定同样拒绝）。
		if sess.deps.DownloadCommits != nil {
			if perr := sess.deps.DownloadCommits.CheckExecutionAllowed(sess.runCtx(), sess.taskId); perr != nil {
				return nil, fmt.Errorf("暂存写入被下载提交保护阻止: %w", perr)
			}
			if stagingRel, serr := stagingRelPath(workDir, stagingAbs); serr == nil {
				if perr := sess.deps.DownloadCommits.CheckPathsAllowed(sess.runCtx(), stagingRel, relPath); perr != nil {
					return nil, fmt.Errorf("暂存写入被下载提交保护阻止(%s): %w", relPath, perr)
				}
			}
		}
		expected := ""
		if spec.ExpectedSha256 != nil {
			expected = *spec.ExpectedSha256
		}
		var writer *stagingWriter
		if staged, ok := stagedOffsets[storeIdentity{role: spec.Role, seq: seq}]; ok && staged > 0 &&
			spec.Generation == entity.GenerationDownloaded {
			// 续传打开：插件指定写入偏移优先（插件对续传位置有确切认知），否则用暂存已落盘大小
			writeOffset := staged
			if spec.ResumeWriteOffset != nil && *spec.ResumeWriteOffset >= 0 {
				writeOffset = *spec.ResumeWriteOffset
			}
			// 暂存残留超过声明大小（清单/内容变更过的旧暂存）：截断重下（share 暂存同构处置）
			if spec.Size > 0 && writeOffset > spec.Size {
				writeOffset = 0
			}
			writer, err = newStagingWriterResume(stagingAbs, writeOffset, expected)
			if err == nil {
				sc := newStreamController(spec, seq, writer, stagingAbs, relPath, fileName)
				sc.written = writeOffset
				sc.initialOffset = writeOffset
				logger.Log.Infof("[StagingMount] taskId=%d role=%s seq=%d mode=resume writeOffset=%d staged=%d",
					sess.taskId, spec.Role, seq, writeOffset, staged)
				streams = append(streams, sc)
				continue
			}
			// 续传打开失败：该轨降级全新写（截断覆盖既有暂存），失败原因与打开目标留痕
			logger.Log.Warnf("[Download] 任务 %d 续传打开暂存失败，降级全新重写(role=%s seq=%d file=%s 期望写入偏移=%d): %v",
				sess.taskId, spec.Role, seq, stagingName, writeOffset, err)
		}
		writer, err = newStagingWriterFresh(stagingAbs, expected)
		if err != nil {
			return nil, err
		}
		logger.Log.Infof("[StagingMount] taskId=%d role=%s seq=%d mode=fresh", sess.taskId, spec.Role, seq)
		streams = append(streams, newStreamController(spec, seq, writer, stagingAbs, relPath, fileName))
	}

	return streams, nil
}

// startDownload 为每个 spec 打开暂存写入器、进入多流下载循环，全部写满后执行提交点
func (sess *execSession) startDownload(specs []*sdkdto.StoreSpec) comboResult {
	// 解析作品落盘目录（站点复合键身份派生，详见 resolveStoreDir）
	baseRelPath, err := sess.resolveStoreDir(sess.runCtx())
	if err != nil {
		logger.Log.Errorf("[Download] 任务 %d 解析落盘目录失败: %v", sess.taskId, err)
		if sess.runAborted() {
			return comboInterrupted
		}
		return sess.comboFail(fmt.Sprintf("解析落盘目录失败: %v", err))
	}
	// 同 role 内 seq 按 specs 顺序分配（Start 全量返回，specs 内重计即全局序）
	roleCounters := make(map[string]int, len(specs))
	specSeq := make(map[*sdkdto.StoreSpec]int, len(specs))
	for _, spec := range specs {
		specSeq[spec] = roleCounters[spec.Role]
		roleCounters[spec.Role]++
	}

	streams, err := sess.openStagingTracks(specs, baseRelPath, nil, specSeq)
	if err != nil {
		logger.Log.Errorf("[Download] 任务 %d 打开暂存失败: %v", sess.taskId, err)
		if sess.runAborted() {
			return comboInterrupted
		}
		return sess.comboFail(fmt.Sprintf("创建暂存失败: %v", err))
	}

	// setup 阶段暂停在暂存打开后命中:关闭句柄返回暂停,避免带着已取消的 ctx 进入 downloadLoop
	if sess.runAborted() {
		for _, s := range streams {
			s.closeWriter()
			if s.reader != nil {
				s.reader.Close()
			}
		}
		return comboInterrupted
	}

	sess.streams = streams
	sess.writeTargetAnchor()
	switch sess.downloadLoop() {
	case loopDone:
		// 失败终态已在循环内上报；成功转提交点（提交点内部完成收口）
		if sess.allStreamsCompleted() {
			return sess.finishDownloadedTracks()
		}
		return comboFinished
	default:
		return comboInterrupted
	}
}

// finishDownloadedTracks 全部轨道写满并关流后的公共提交前入口（新下载与续传共用）：
// 需要作品信息的交给 CreateWorkInfo（元数据只留在会话内存），随后进入提交窗。
func (sess *execSession) finishDownloadedTracks() comboResult {
	// 阶段4 验收 A4 实机屏障（仅 LIBSQ_TEST_PRE_INFO_BARRIER 设置时生效，未设置零行为
	// 差异）：全部轨道写满关流之后、调用插件 CreateWorkInfo 之前暂停——「先取流后取
	// 信息」顺序的确定性观测点，供驱动在该窗口变更规则或注入插件故障。
	waitPreInfoTestBarrier(sess.taskId)
	if sess.mode.hasWorkInfo() {
		if err := sess.fetchWorkInfo(); err != nil {
			if sess.runAborted() {
				return comboInterrupted
			}
			return sess.comboFail(err.Error())
		}
	}
	return sess.commitAndFinish()
}

// allStreamsCompleted 全部流写满收尾（提交点的前置判定；失败路径的流为 failed 态）
func (sess *execSession) allStreamsCompleted() bool {
	for _, s := range sess.streams {
		if streamState(s.state.Load()) != streamCompleted {
			return false
		}
	}
	return true
}

// commitAndFinish 提交点+成功收口：提交窗保护先行（阶段4 K——作品互斥+锁内重验+授权重验，
// 见 enterCommitWindow），通过后执行提交序列（commitStaged），随后重算资源完整度、上报成功
// 终态（成功即软删受害者进入被替换终态，Finish 清回滚登记）。提交失败按任务失败收口：已落
// 位文件由撤回按登记声明收口（可续传轨退回暂存），软删受害者经 Fail 上报由控制面 setFailed
// 单点复活（同步触发，与失败收口同一调用栈完成）——补偿全程仍在提交窗内（互斥与槽位到
// exitCommitWindow 才释放，计划 §4.3「补偿完成或持久化待恢复状态协调终态发布」）
func (sess *execSession) commitAndFinish() comboResult {
	if !sess.enterCommitWindow() {
		return sess.windowExit
	}
	defer sess.exitCommitWindow()
	if err := sess.commitStaged(); err != nil {
		logger.Log.Errorf("[Download] 任务 %d 提交资源失败: %v", sess.taskId, err)
		var unknown *commitOutcomeUnknownError
		if errors.As(err, &unknown) {
			logger.Log.Warnf("[Download] 任务 %d 提交结果未知，保留提交记录与文件交启动恢复核实: %v", sess.taskId, err)
			sess.handle.Skip(fmt.Sprintf("提交结果待恢复核实: %v", err))
			return comboFinished
		}
		return sess.failCommitAndDiscard(fmt.Sprintf("提交资源失败: %v", err))
	}
	sess.publishCommitOutbox()
	// 阶段6 终验专用确定性故障注入（kp3 语义：业务事务〔含 CommitIngest 建行删登记〕已提交
	// 成功、任务收尾/终态发布〔完整度重算+Finish〕之前崩溃）。仅 LIBSQ_TEST_FAULT 设置时生效，
	// 未设置环境变量时本行零行为差异
	crashPointAfterCommit()
	sess.markResourceComplete(sess.runCtx(), sess.currentResourceId)
	// 阶段4 验收 A10 强杀点（仅 LIBSQ_TEST_FAULT=crash_after_recompute 生效，未设置
	// 环境变量零行为差异）：完整度重算已补、叶终态发布（Finish→控制面终态事务）之前。
	crashPoint(faultCrashAfterRecompute)
	sess.handle.Finish()
	return comboFinished
}

// commitOutcomeUnknownError 业务事务返回错误且提交记录按新查询复核失败：结果未知，禁止
// 直接撤回文件或销记记录（保留记录交启动恢复按持久状态核实与收口）。
type commitOutcomeUnknownError struct{ err error }

func (e *commitOutcomeUnknownError) Error() string {
	return fmt.Sprintf("提交事务结果未知（未能按执行编号核实持久状态）: %v", e.err)
}
func (e *commitOutcomeUnknownError) Unwrap() error { return e.err }

// publishCommitOutbox 提交成功后投递待发事件（失败保留待发项，下次启动重放；接收端唯一键去重）。
func (sess *execSession) publishCommitOutbox() {
	if !sess.commitRegistered || sess.deps.DownloadCommits == nil {
		return
	}
	report := sess.deps.DownloadCommits.PublishOutbox(context.Background())
	if report.Failed > 0 {
		logger.Log.Warnf("[Download] 任务 %d 待发事件投递未全部完成（待发项保留，稍后重放）: 失败 %d", sess.taskId, report.Failed)
	}
}

// failCommitAndDiscard 提交权已取得后的失败收口：按实际错误报终态（暂停/停止的取消不再
// 命中中断分支），并在补偿完成后销记仍 pending 的本轮提交记录。记录若已提交（事务结果
// 实际成功）不会在此出现——commitStaged 已按记录复核为成功。
func (sess *execSession) failCommitAndDiscard(errMsg string) comboResult {
	sess.closeStreamWriters()
	if sess.mode.storeScope.coversStores() {
		sess.failTerminal(errMsg)
	} else {
		sess.handle.Skip(errMsg)
	}
	if !sess.commitRegistered || sess.deps.DownloadCommits == nil {
		return comboFinished
	}
	// 补偿未完成（入库撤回失败或替换复原失败）：不得销记 pending 记录，保留记录与保护范围交
	// 启动恢复重试补偿。控制面 setFailed 已同步触发替换复原；这里读其失败结果。
	var rollbackErr error
	if reporter, ok := sess.handle.(interface{ TerminalRollbackError() error }); ok {
		rollbackErr = reporter.TerminalRollbackError()
	}
	if sess.ingestAbortErr != nil || rollbackErr != nil {
		logger.Log.Warnf("[Download] 任务 %d 补偿未完成，保留待提交记录待启动恢复补偿（撤回=%v 复原=%v）",
			sess.taskId, sess.ingestAbortErr, rollbackErr)
		return comboFinished
	}
	if derr := sess.deps.DownloadCommits.DiscardPendingAfterCompensation(context.Background(), sess.taskId, sess.handle.ExecutionID()); derr != nil {
		logger.Log.Warnf("[Download] 任务 %d 失败后销记待提交记录失败（记录保留待恢复）: %v", sess.taskId, derr)
	}
	return comboFinished
}

// enterCommitWindow 进入受保护提交窗口（计划 §4.1/§4.2，图点 ✚1/✚2/✚3）：
// 取得作品互斥（冲突时经提交等待流程释放槽位，不占执行槽位）→ 锁内重新查重并核对授权
// （新增未授权冲突才确认；查重/待恢复查询错误可判定失败）→ 新增冲突释放锁、经既有确认
// 机制展示（等待期间其他任务可推进）→ 替换答复重新取锁再次重验（授权并集只增不减）；
// 跳过按决策3清理暂存、回执行前状态并取消该次执行。持锁阶段尚无资源库变更。
// 返回是否继续提交；false 时 sess.windowExit 已置（comboFinished=跳过/失败已收口、
// comboInterrupted=中断交控制面）
func (sess *execSession) enterCommitWindow() bool {
	if sess.deps.CommitLocks == nil {
		// 未装配提交窗保护（测试/独立使用退化）：按原链路提交，生产装配必须注入
		if !sess.claimCommitRight() {
			sess.abandonForStop()
			sess.windowExit = comboInterrupted
			return false
		}
		return true
	}
	workKey := sess.commitWorkKey()
	waitPreCommitTestBarrier(sess.runCtx(), sess.taskId)
	for {
		guard, err := sess.acquireWindowLock(workKey)
		if err != nil {
			if errors.Is(err, taskManager.ErrCommitWaitCanceled) || errors.Is(err, context.Canceled) {
				// 提交互斥等待被取消（暂停/停止）：交控制面接管，零资源库变更
				sess.windowExit = comboInterrupted
				return false
			}
			return sess.failWindowExit(fmt.Errorf("提交互斥获取失败: %w", err))
		}
		sess.commitWorkGuard = guard
		conflicts, workGone, rerr := sess.revalidateCommitWindow()
		if rerr == nil && workGone {
			rerr = fmt.Errorf("作品已删除，无法继续替换提交（可重新执行走新建）")
		}
		if rerr != nil {
			sess.exitCommitWindow()
			return sess.failWindowExit(rerr)
		}
		if len(conflicts) == 0 {
			// 阶段5 受害者键连续覆盖：文件互斥（目标+受害者）在软删之前整体取得——
			// 受害者预读派生锁键，软删经持锁原语衔接（原形态「软删自取锁→释放→再取
			// 受害者键」存在软删后~取锁前的空窗，他方可插入同路径复原/置换）。文件锁
			// 获取失败时重验可判定失败（此刻仍零资源库变更）
			if err := sess.acquireWindowFileLocks(); err != nil {
				sess.exitCommitWindow()
				if sess.runCtx().Err() != nil {
					sess.windowExit = comboInterrupted
					return false
				}
				return sess.failWindowExit(err)
			}
			// 阶段6补验专用等锁屏障（K「等待及控制」定点取证，修订 R2，仅
			// LIBSQ_TEST_LOCK_BARRIER 设置时生效）：完整锁集合（作品锁+文件锁）已在持、
			// 零 SQLite 写连接（重验读取已收束、提交序列未开事务）、非用户确认路径
			// （conflicts==0 分支）——屏障文件出现前保持持锁等待，使同作品任务稳定处于
			// 「已登记等锁+已释放执行槽位」（提交等待语义）供驱动发送暂停并取证；未设置
			// 环境变量时本行零行为差异
			waitLockBarrierForCommitWindowTest(sess.taskId)
			// 首次正式变更前原子判定停止权与提交权：停止先取得执行权则撤销等待、清理
			// 本轮暂存，不写正式作品；提交权取得后到达的停止不生效。
			if !sess.claimCommitRight() {
				sess.exitCommitWindow()
				sess.abandonForStop()
				sess.windowExit = comboInterrupted
				return false
			}
			// 提交权已取得：此时停止请求不再生效（由控制面回拒绝原文）；仅供实机测试以屏障
			// 文件暂停于首次正式变更之前观察该边界，未设置环境变量时零行为差异。
			waitCommitRightTestBarrier(sess.taskId)
			return true
		}
		// 新增未授权冲突：释放锁（图点 ✚2 前置）并经既有确认机制展示当前新增冲突——
		// 确认等待期间其他任务可推进（WaitReplaceConfirm 内释放槽位）
		sess.exitCommitWindow()
		span := probe.Start(commitWindowProbe, map[string]any{
			"task_id": sess.taskId, "conflict_works": len(conflicts),
		})
		decision, canceled := sess.handle.WaitReplaceConfirm(conflicts)
		if span != nil {
			span.End(map[string]any{"canceled": canceled, "skip": decision == taskManager.ReplaceDecisionSkip})
		}
		if canceled {
			sess.windowExit = comboInterrupted
			return false
		}
		if decision == taskManager.ReplaceDecisionSkip {
			// 二次确认跳过（图点 ✚3）：清理本任务暂存并核对、回执行前状态、释放槽位、
			// 取消该次执行（Skip 内完成）——资源/挂载/备份零变更
			sess.skipAfterWindowConfirm()
			sess.windowExit = comboFinished
			return false
		}
		// 替换答复：授权已并入记忆（WaitReplaceConfirm 并集只增不减），重新取锁再次重验。
		// 窗口重验的替换授权与下载前查重路径同权（replace-reverify4 缺口修复）：回填会话
		// 替换位（目标=冲突作品 ID），使提交走替换链（先软删目标旧 store 并备份）——不回填
		// 时提交按新建链路落位，被同路径占用核查以「跨作品同路径越权」拒绝，该侧「替换」
		// 操作不可达
		if len(conflicts) > 0 && conflicts[0].WorkID > 0 {
			sess.workId = conflicts[0].WorkID
			sess.isReplace = true
			sess.existingWorkId = 0
		}
	}
}

// failWindowExit 提交窗重验可判定失败收口（零资源库变更——软删尚未发生）：失败终态 +
// 同步回滚登记（此刻为空，复活为无操作），返回 false 交 commitAndFinish 提前返回
func (sess *execSession) failWindowExit(err error) bool {
	logger.Log.Errorf("[Download] 任务 %d 提交窗重验失败: %v", sess.taskId, err)
	sess.windowExit = sess.comboFail(fmt.Sprintf("提交资源失败: %v", err))
	return false
}

// exitCommitWindow 释放提交窗互斥（先文件后作品；幂等——未持有即跳过）。失败补偿在
// comboFail 内同步完成后才走到本释放（补偿全程在窗内）
func (sess *execSession) exitCommitWindow() {
	if sess.commitFileGuard != nil {
		sess.commitFileGuard.Release()
		sess.commitFileGuard = nil
	}
	if sess.commitWorkGuard != nil {
		sess.commitWorkGuard.Release()
		sess.commitWorkGuard = nil
	}
}

// claimCommitRight 在首次正式变更前取得提交权（与停止请求同一原子状态竞争）。句柄未实现
// 提交权能力（测试桩）时视为允许提交。
func (sess *execSession) claimCommitRight() bool {
	if gate, ok := sess.handle.(taskManager.CommitGateHandle); ok {
		if !gate.TryAcquireCommitRight() {
			return false
		}
	}
	sess.commitRightHeld = true
	return true
}

// abandonForStop 停止先取得执行权：本轮尚未写任何正式结果，清理本任务暂存后按中断交
// 控制面（停止终态由控制面收口）。清理失败仅留日志——暂存不是正式业务数据。
func (sess *execSession) abandonForStop() {
	workDir := sess.deps.WorkDirProvider.GetWorkDir()
	if workDir == "" {
		return
	}
	stagingDir := sess.deps.StagingPaths.StagingPath(workDir, sess.taskId)
	sess.cleanupStagingDir(workDir, stagingDir)
}

// cleanupStagingDir 清理本轮暂存目录并复查；失败时持久登记清理凭据供启动幂等重试（清理
// 失败不影响已提交业务；凭据独立于提交记录与任务行保留）。
func (sess *execSession) cleanupStagingDir(workDir, stagingDir string) {
	err := removeStagingDir(stagingDir)
	if err == nil {
		if _, statErr := os.Stat(stagingDir); statErr == nil {
			err = fmt.Errorf("暂存目录仍存在")
		} else if !os.IsNotExist(statErr) {
			err = statErr
		}
	}
	if err == nil {
		return
	}
	logger.Log.Warnf("[Download] 任务 %d 清理暂存目录失败（登记持久清理凭据待重试）: dir=%s err=%v", sess.taskId, stagingDir, err)
	if sess.deps.DownloadCommits == nil {
		return
	}
	stagingRel, rerr := stagingRelPath(workDir, stagingDir)
	if rerr != nil {
		logger.Log.Warnf("[Download] 任务 %d 暂存清理凭据登记失败（路径派生失败）: %v", sess.taskId, rerr)
		return
	}
	if cerr := sess.deps.DownloadCommits.EnqueueStagingCleanup(context.Background(), sess.taskId, stagingRel, err.Error()); cerr != nil {
		logger.Log.Warnf("[Download] 任务 %d 暂存清理凭据登记失败（残留暂存待下次启动清扫）: %v", sess.taskId, cerr)
	}
}

// acquireWindowLock 取得作品互斥（一把键）：生产句柄走提交窗等待（冲突时登记等待资格、
// 释放槽位转「等待中」、事件驱动唤醒）；测试柄等未实现 CommitWindowWaiter 的句柄回退
// 直连互斥的阻塞获取（runCtx 可取消——锁等待期间不持数据库连接）。空键集返回 nil 凭据
// （无稳定锁身份，无作品维度竞争面）
func (sess *execSession) acquireWindowLock(workKey string) (CommitLockGuard, error) {
	if workKey == "" {
		return nil, nil
	}
	if w, ok := sess.handle.(taskManager.CommitWindowWaiter); ok {
		return w.WaitCommitWindow([]string{workKey})
	}
	guard, err := sess.deps.CommitLocks.Acquire(sess.runCtx(), workKey)
	if err != nil {
		return nil, err
	}
	return guard, nil
}

// commitWorkKey 作品复合锁键（阶段1手记 §2：复合键为权威身份，WorkLockKey）；复合键缺失
// 或站点键解析失败返回空串（无作品锁——阶段1手记 §2.4 无稳定身份不进入替换链）
func (sess *execSession) commitWorkKey() string {
	if !sess.workTask.SiteID.Valid || !sess.workTask.SiteWorkID.Valid || sess.workTask.SiteWorkID.String == "" {
		return ""
	}
	siteKey, ok := sess.resolveSiteKey(sess.runCtx(), sess.workTask.SiteID.Int64)
	if !ok {
		return ""
	}
	return resourceMutation.WorkLockKey(siteKey, sess.workTask.SiteWorkID.String)
}

// revalidateCommitWindow 锁内重验（§4.2）：重新读取作品活性（查重命中分类内含活行集合）、
// 角色交集与待恢复操作，依据实际现状确定旧文件受害者清单（软删链锁内自读）。返回需确认
// 的新增未授权冲突（空=允许提交）；workGone=替换目标作品已删除（受控失败，不以已删 ID
// 继续挂载）；错误为可判定失败（查重/待恢复查询错误不得误当无冲突继续覆写）
func (sess *execSession) revalidateCommitWindow() (conflicts []taskManager.ConflictInfo, workGone bool, err error) {
	if !sess.mode.storeScope.coversStores() || sess.deps.DuplicateChecker == nil ||
		!sess.workTask.SiteID.Valid || !sess.workTask.SiteWorkID.Valid || sess.workTask.SiteWorkID.String == "" {
		// 无资源板块/无查重能力/无复合键：无冲突可判定面（复合键缺失本就不进入替换链，
		// 阶段1手记 §2.4）
		return nil, false, nil
	}
	siteKey, err := sess.resolveSiteKeyStrict()
	if err != nil {
		return nil, false, err
	}
	// 待恢复操作重验（自决：失败恢复尚未完成的身份暂缓后续修改——按目标文件路径命中）
	if sess.deps.PendingMutationReader != nil {
		pending, perr := sess.deps.PendingMutationReader.HasPendingMutationForPaths(sess.runCtx(), sess.commitTargetRelPaths())
		if perr != nil {
			return nil, false, fmt.Errorf("查询未收口操作记录失败: %w", perr)
		}
		if pending {
			return nil, false, fmt.Errorf("同身份存在未收口的失败恢复操作，暂缓本次修改（待恢复完成后重试）")
		}
	}
	results, err := sess.deps.DuplicateChecker.Check(sess.runCtx(), []duplicate.DuplicateCheckItem{{
		SiteKey: siteKey, SiteWorkID: sess.workTask.SiteWorkID.String, Roles: sess.mode.storeScope.roles,
	}})
	if err != nil || len(results) != 1 {
		// 查重查询错误可判定失败（§4.2：不能误当无冲突并继续覆写）
		if err == nil {
			err = fmt.Errorf("查重结果缺失(%d)", len(results))
		}
		return nil, false, fmt.Errorf("提交窗查重失败: %w", err)
	}
	res := results[0]
	switch res.Class {
	case duplicate.DuplicateMiss:
		// 作品不存在：替换目标已删除（等待/确认期间被删）——受控中断，不以已删 ID 挂载；
		// 全新执行（isReplace=false）的未命中是正常形态
		return nil, sess.isReplace, nil
	case duplicate.DuplicateHitNoConflict:
		return nil, false, nil
	case duplicate.DuplicateHitConflict:
		// 授权核对（§4.2）：只对未授权的新增冲突确认；已授权板块的代次变化沿用原授权
		conflicts = []taskManager.ConflictInfo{{
			WorkID:        res.WorkID,
			WorkName:      res.WorkName,
			ConflictRoles: res.ConflictRoles,
		}}
		return sess.handle.ConfirmMemo().UnauthorizedConflicts(conflicts), false, nil
	default:
		return nil, false, fmt.Errorf("查重分类不可判定(%d)", res.Class)
	}
}

// resolveSiteKeyStrict 站点键严格解析（提交窗重验用）：站点行查询失败可判定失败（区别于
// 下载前查重的未命中降级——重验错误不得吞成无冲突）
func (sess *execSession) resolveSiteKeyStrict() (string, error) {
	if sess.deps.SiteKeyResolver == nil {
		return "", fmt.Errorf("站点键解析能力未注入")
	}
	sites, err := sess.deps.SiteKeyResolver.ListByIds(sess.runCtx(), []int64{sess.workTask.SiteID.Int64})
	if err != nil {
		return "", fmt.Errorf("查询站点行失败: %w", err)
	}
	if len(sites) == 0 || sites[0].SiteKey == "" {
		return "", fmt.Errorf("站点行缺失(siteId=%d)，无法核验作品身份", sess.workTask.SiteID.Int64)
	}
	return sites[0].SiteKey, nil
}

// commitTargetRelPaths 提交窗目标文件路径集（流最终落盘路径，relPath 域正斜杠；
// 待恢复操作重验的命中面）
func (sess *execSession) commitTargetRelPaths() []string {
	paths := make([]string, 0, len(sess.streams))
	for _, s := range sess.streams {
		paths = append(paths, s.finalRel)
	}
	return paths
}

// skipAfterWindowConfirm 二次确认跳过收口（决策3，图点 ✚3）：持锁阶段尚无资源库变更；
// 清理本任务暂存目录并核对结果（staging.RemoveScope 锚点，staging.go:82——下载经暂存基建
// 接口取路径后同址回收），回执行前状态（首次通常 Created）、释放执行槽位、取消该次执行
// （Skip 上报内完成）。清理失败可诊断并留可重试记录：暂存作用域留存即重试清理记录，
// 下一次执行必须丢弃该批暂存（全新写入器逐轨截断覆盖 + 提交点整目录回收），重新查重重下
func (sess *execSession) skipAfterWindowConfirm() {
	sess.closeStreamWriters()
	workDir := sess.deps.WorkDirProvider.GetWorkDir()
	stagingDir := sess.deps.StagingPaths.StagingPath(workDir, sess.taskId)
	sess.cleanupStagingDir(workDir, stagingDir)
	sess.handle.Skip("")
}

// commitStaged 提交期序列（提交权已取得）：登记本轮待提交记录 → 替换软删（旧文件移动前持久
// 关联备份操作）→ 登记入库意图并关联（新文件落位前）→ 落位 → 单业务事务（作品信息保存/
// 资源/挂载 + 仅用本次解析 ID + 条件提交标记）→ 事务提交后副作用（入库事件/异步同步）→
// 暂存回收。纯作品信息走独立短事务。失败按声明撤回并销记本轮待提交记录。
func (sess *execSession) commitStaged() error {
	if sess.mode.storeScope.coversStores() && sess.deps.StoreIngestor == nil {
		return fmt.Errorf("提交点入库事务能力未注入")
	}
	workDir := sess.deps.WorkDirProvider.GetWorkDir()
	execID := sess.handle.ExecutionID()

	// 取得提交权后、首次正式变更前登记本轮待提交记录（短事务立即提交）。登记失败不得继续。
	if sess.deps.DownloadCommits != nil {
		if err := sess.registerCommitRecord(workDir); err != nil {
			return err
		}
	}
	// 仅供实机测试：在 pending 记录已登记、任何正式变更之前暂停，便于强杀出「仅登记」记录
	// 验证重启恢复优先；未设置环境变量时零行为差异。
	if sess.commitRegistered {
		waitAfterRegisterTestBarrier(sess.taskId)
	}

	// 纯作品信息：独立短事务（保存作品 + 条件提交标记同事务），无文件/资源/挂载变更。
	if !sess.mode.storeScope.coversStores() {
		return sess.commitWorkInfoTxOnly()
	}

	// 替换场景首步：软删所选板块旧 store（旧文件移动前已持久关联替换备份操作）
	if sess.isReplace {
		if err := sess.softDeleteReplacedStores(); err != nil {
			return err
		}
		// 阶段4 验收 A9 强杀点（仅 LIBSQ_TEST_FAULT=crash_after_old_moved 生效，未设置
		// 环境变量零行为差异）：旧文件已移走（软删+备份移动完成）、入库意图尚未登记。
		crashPoint(faultCrashAfterOldMoved)
	}

	// 登记入库意图前的同路径占用核查（跨作品同路径越权拒绝）
	for _, s := range sess.streams {
		holder, herr := sess.deps.StoreIngestor.GetByFilePath(context.Background(), s.finalRel)
		if herr != nil {
			return fmt.Errorf("提交窗目标占用核查失败(%s): %w", s.finalRel, herr)
		}
		if holder != nil {
			return fmt.Errorf("目标路径 %s 已被其他资源活行(storeId=%d)占用（跨作品同路径越权），拒绝覆盖", s.finalRel, holder.GetID())
		}
	}
	items := make([]persistentStore.IngestItem, 0, len(sess.streams))
	for _, s := range sess.streams {
		s.closeWriter() // 防御：Windows 句柄未关会令 rename 失败（正常路径 finalize 已关）
		stagingRel, serr := stagingRelPath(workDir, s.stagingAbs)
		if serr != nil {
			return serr
		}
		items = append(items, persistentStore.IngestItem{
			FilePath:    s.finalRel,
			StagingPath: stagingRel,
			AbortAction: s.ingestAbortAction(),
		})
	}
	intentIds, err := sess.deps.StoreIngestor.PrepareIngest(context.Background(), items)
	if err != nil {
		return fmt.Errorf("登记入库意图失败: %w", err)
	}

	// 新文件落位前关联全部入库意图（与提交记录同落库，崩溃后据此撤回）
	if sess.commitRegistered {
		if aerr := sess.deps.DownloadCommits.AttachIngestIntents(context.Background(), sess.taskId, execID, intentIds, sess.ingestProtectPaths(workDir)); aerr != nil {
			return sess.abortIngested(intentIds, fmt.Errorf("关联入库意图失败: %w", aerr))
		}
	}

	// 落位：暂存（staging/，白名单外零登记）→ 最终路径（store/ 白名单内）
	if err := sess.deps.StoreIngestor.PlaceIngest(context.Background(), intentIds); err != nil {
		return sess.abortIngested(intentIds, fmt.Errorf("暂存落位失败: %w", err))
	}
	// 阶段4 验收 A9 强杀点（仅 LIBSQ_TEST_FAULT=crash_after_placed 生效，未设置环境变量
	// 零行为差异）：新文件已落位、业务事务尚未开启（入库意图行仍在，崩溃后可按声明撤回）。
	crashPoint(faultCrashAfterPlaced)

	// 业务事务：作品信息（混合）+ 建行删登记 + 资源 + 挂载 + 条件提交标记同事务
	var resourceId int64
	var actualWorkID int64
	var savedWorkID int64
	txErr := sess.inTransaction(func(txCtx context.Context) error {
		// 阶段4 验收 A11 注入（仅 LIBSQ_TEST_FAULT=tx_unknown_skip_once 生效，一次性）：
		// 业务事务真实失败返回错误（行全回滚、登记删除一并撤销——持久状态不变），
		// 配合复核查询一并失败构造「结果未知」分支。
		if txUnknownSkipTxGate.take() {
			logger.Log.Warnf("[Download] 任务 %d 注入命中：业务事务真实失败（结果未知分支）", sess.taskId)
			return fmt.Errorf("注入：业务事务失败（结果未知分支）")
		}
		workIDForResource := sess.workId
		if sess.mode.hasWorkInfo() {
			id, werr := sess.saveWorkInfoInTx(txCtx)
			if werr != nil {
				return werr
			}
			if sess.isReplace && sess.workId > 0 && id != sess.workId {
				return fmt.Errorf("作品身份变化：本次解析作品 %d 与保存结果 %d 不一致，拒绝覆盖", sess.workId, id)
			}
			savedWorkID = id
			actualWorkID = id
			workIDForResource = id
		} else {
			actualWorkID = sess.workId
		}
		// 阶段4 验收 A2 注入（仅 LIBSQ_TEST_FAULT=tx_fail_after_placed_once 生效，一次性）：
		// 新文件已落位（PlaceIngest 成功）、混合模式作品信息行已在事务内写入后业务事务真实
		// 失败——行全回滚（原子性，含已写作品信息行），随后按声明撤回落位文件并经失败收口
		// 销记本轮提交记录（替换链软删受害者由控制面 setFailed 同步复活）。已知失败分支：
		// 复核查询照常执行，记录仍 pending → 未提交 → 撤回 + 失败收口，不进结果未知分支。
		if txFailAfterPlacedGate.take() {
			logger.Log.Warnf("[Download] 任务 %d 注入命中：文件已落位后业务事务失败（已知失败分支）", sess.taskId)
			return fmt.Errorf("注入：业务事务失败（文件已落位）")
		}
		mounts := make([]pendingMount, 0, len(sess.streams))
		for i, s := range sess.streams {
			expectedSha := sql.NullString{}
			if s.expectedSha != "" {
				expectedSha = sql.NullString{String: s.expectedSha, Valid: true}
			}
			actualSha := sql.NullString{}
			if s.actualSha != "" {
				actualSha = sql.NullString{String: s.actualSha, Valid: true}
			}
			storeId, err := sess.deps.StoreIngestor.CommitIngest(txCtx, intentIds[i], s.finalRel, s.finalName, expectedSha, actualSha)
			if err != nil {
				return fmt.Errorf("建 store 行失败(%s): %w", s.finalRel, err)
			}
			mounts = append(mounts, pendingMount{role: s.role, generation: s.generation, storeId: storeId})
		}
		rid, resourceErr := sess.saveResource(txCtx, workIDForResource, mounts)
		if resourceErr != nil {
			return resourceErr
		}
		resourceId = rid
		if sess.commitRegistered {
			if merr := sess.deps.DownloadCommits.MarkCommitted(txCtx, downloadCommit.CommitParams{
				TaskID: sess.taskId, ExecutionID: execID, ActualWorkID: actualWorkID,
				ResourceID: &resourceId, TargetStatus: int(taskManager.TaskStateFinished),
			}); merr != nil {
				return fmt.Errorf("写入提交标记失败: %w", merr)
			}
			if sess.mode.hasWorkInfo() && actualWorkID > 0 {
				if oerr := sess.enqueueWorkIngestOutbox(txCtx, execID, actualWorkID); oerr != nil {
					return oerr
				}
			}
		}
		return nil
	})
	// 阶段4 验收 A11 注入（仅 LIBSQ_TEST_FAULT=tx_unknown_committed_once 生效，一次性）：
	// 业务事务已实际提交成功（无真实错误），此处把返回值伪造成错误——驱动「事务返回不明→
	// 按执行编号复核→已提交→继续成功收口」分支（同进程不撤回文件、不重复入库、记录正常销记）。
	if txUnknownCommittedGate.take() {
		logger.Log.Warnf("[Download] 任务 %d 注入命中：事务已提交、返回值伪造成错误（复核分支）", sess.taskId)
		txErr = fmt.Errorf("注入：提交事务返回错误（实际已提交）")
	}
	if txErr != nil {
		// 事务结果未知时先按编号复核持久状态：已提交则按记录继续成功收口，不得撤回文件。
		rec, committed, verifyErr := sess.recheckCommittedAfterTxError(execID)
		if committed {
			actualWorkID = rec.ActualWorkID
			resourceId = rec.ResourceID.Int64
			savedWorkID = actualWorkID
			txErr = nil
		} else if verifyErr != nil {
			return &commitOutcomeUnknownError{err: fmt.Errorf("原错误: %v；复核: %w", txErr, verifyErr)}
		}
	}
	if txErr != nil {
		// 建行段由事务原子性兜底（行全回滚，登记行删除一并撤销）；文件段按声明撤回
		return sess.abortIngested(intentIds, txErr)
	}
	if savedWorkID > 0 {
		sess.workId = savedWorkID
	}
	sess.currentResourceId = resourceId
	// 事务成功后才发入库事件/异步同步（提交后副作用）
	if sess.mode.hasWorkInfo() && sess.deps.WorkInfoTx != nil && sess.workResp != nil {
		sess.deps.WorkInfoTx.AfterWorkInfoCommit(sess.workTask, sess.workResp, actualWorkID)
	}

	// 暂存目录收尾：全部轨道已落位消费，目录（含未被认领的残留文件）一并回收
	stagingDir := sess.deps.StagingPaths.StagingPath(workDir, sess.taskId)
	sess.cleanupStagingDir(workDir, stagingDir)
	return nil
}

// enqueueWorkIngestOutbox 在业务事务内登记作品入库待发事件：稳定事件键由执行编号、事件类型
// 与作品 ID 构成；payload 与既有入库账行摘要形态一致。提交成功后由 PublishOutbox 投递。
func (sess *execSession) enqueueWorkIngestOutbox(ctx context.Context, execID string, workID int64) error {
	if !sess.commitRegistered || sess.deps.DownloadCommits == nil || workID <= 0 {
		return nil
	}
	title := ""
	if sess.workResp != nil && sess.workResp.Work != nil && sess.workResp.Work.SiteWorkName != nil {
		title = *sess.workResp.Work.SiteWorkName
	}
	payload, err := json.Marshal(map[string]any{"workId": workID, "title": title, "source": "plugin_download"})
	if err != nil {
		return fmt.Errorf("待发事件载荷序列化失败: %w", err)
	}
	const eventType = "work_ingested"
	eventKey := fmt.Sprintf("%s:%s:%d", execID, eventType, workID)
	if err := sess.deps.DownloadCommits.EnqueueOutbox(ctx, downloadCommit.OutboxParams{
		EventKey: eventKey, ExecutionID: execID, TaskID: sess.taskId,
		EventType: eventType, SubjectID: workID, Payload: string(payload),
	}); err != nil {
		return fmt.Errorf("登记提交后待发事件失败: %w", err)
	}
	return nil
}

// registerCommitRecord 登记本轮待提交记录（短事务）：执行编号来自任务控制面本轮编号，
// 站点作品复合键缺失/解析失败时拒绝登记（不得绕过发布互斥）。保护范围含最终路径、
// 暂存路径与预读的受害者路径。
func (sess *execSession) registerCommitRecord(workDir string) error {
	if sess.deps.DownloadCommits == nil {
		return nil
	}
	siteKey, err := sess.resolveSiteKeyStrict()
	if err != nil {
		return fmt.Errorf("登记下载提交记录失败: %w", err)
	}
	if !sess.workTask.SiteWorkID.Valid || sess.workTask.SiteWorkID.String == "" {
		return fmt.Errorf("登记下载提交记录失败: 站点侧作品身份缺失")
	}
	targetWorkID := int64(0)
	if sess.isReplace && sess.workId > 0 {
		targetWorkID = sess.workId
	}
	paths := make([]string, 0, len(sess.streams)*2+len(sess.commitVictimPaths))
	paths = append(paths, sess.ingestProtectPaths(workDir)...)
	paths = append(paths, sess.commitVictimPaths...)
	if _, err := sess.deps.DownloadCommits.Register(sess.runCtx(), downloadCommit.RegisterParams{
		ExecutionID:  sess.handle.ExecutionID(),
		TaskID:       sess.taskId,
		SiteKey:      siteKey,
		SiteWorkID:   sess.workTask.SiteWorkID.String,
		Mode:         sess.commitMode(),
		TargetWorkID: targetWorkID,
		ProtectPaths: paths,
	}); err != nil {
		return fmt.Errorf("登记下载提交记录失败: %w", err)
	}
	sess.commitRegistered = true
	return nil
}

// commitMode 本轮提交模式
func (sess *execSession) commitMode() entity.DownloadCommitMode {
	switch {
	case sess.mode.hasWorkInfo() && sess.mode.storeScope.coversStores():
		return entity.DownloadCommitModeMixed
	case sess.mode.hasWorkInfo():
		return entity.DownloadCommitModeWorkInfoOnly
	default:
		return entity.DownloadCommitModeResourceOnly
	}
}

// ingestProtectPaths 本轮文件保护范围（最终路径 + 暂存路径，relPath 域正斜杠）
func (sess *execSession) ingestProtectPaths(workDir string) []string {
	paths := make([]string, 0, len(sess.streams)*2)
	for _, s := range sess.streams {
		if s.finalRel != "" {
			paths = append(paths, s.finalRel)
		}
		if rel, err := stagingRelPath(workDir, s.stagingAbs); err == nil {
			paths = append(paths, rel)
		}
	}
	return paths
}

// saveWorkInfoInTx 保存本次解析得到的作品信息（调用方事务内）。生产经 WorkInfoTx 只做
// 事务内写入（不发事件/异步同步）；测试桩退化到 WorkInfoSaver。
func (sess *execSession) saveWorkInfoInTx(ctx context.Context) (int64, error) {
	if sess.workResp == nil {
		return 0, fmt.Errorf("缺少本次解析的作品信息")
	}
	if sess.deps.WorkInfoTx != nil {
		id, err := sess.deps.WorkInfoTx.SaveWorkInfoTx(ctx, sess.task, sess.workTask, sess.workResp)
		if err != nil {
			return 0, fmt.Errorf("保存作品信息失败: %w", err)
		}
		return id, nil
	}
	if sess.deps.WorkInfoSaver == nil {
		return 0, fmt.Errorf("作品信息保存能力未注入")
	}
	id, err := sess.deps.WorkInfoSaver.SaveWorkInfo(ctx, sess.task, sess.workTask, sess.workResp)
	if err != nil {
		return 0, fmt.Errorf("保存作品信息失败: %w", err)
	}
	return id, nil
}

// inTransaction 调用业务事务；测试桩未注入事务执行器时直接执行（无事务退化）。
func (sess *execSession) inTransaction(fn func(ctx context.Context) error) error {
	if sess.deps.Transactor == nil {
		return fn(context.Background())
	}
	return sess.deps.Transactor.ExecInTransaction(context.Background(), fn)
}

// commitWorkInfoTxOnly 纯作品信息独立短事务：保存作品 + 条件提交标记（目标终态 0=沿用
// Skip 收口不写任务行）同事务，成功后才发布提交后副作用。
func (sess *execSession) commitWorkInfoTxOnly() error {
	execID := sess.handle.ExecutionID()
	var savedID int64
	txErr := sess.inTransaction(func(txCtx context.Context) error {
		id, err := sess.saveWorkInfoInTx(txCtx)
		if err != nil {
			return err
		}
		savedID = id
		if sess.commitRegistered {
			if merr := sess.deps.DownloadCommits.MarkCommitted(txCtx, downloadCommit.CommitParams{
				TaskID: sess.taskId, ExecutionID: execID, ActualWorkID: savedID, TargetStatus: 0,
			}); merr != nil {
				return fmt.Errorf("写入提交标记失败: %w", merr)
			}
			if savedID > 0 {
				if oerr := sess.enqueueWorkIngestOutbox(txCtx, execID, savedID); oerr != nil {
					return oerr
				}
			}
		}
		return nil
	})
	if txErr != nil {
		rec, committed, verifyErr := sess.recheckCommittedAfterTxError(execID)
		if committed {
			savedID = rec.ActualWorkID
			txErr = nil
		} else if verifyErr != nil {
			return &commitOutcomeUnknownError{err: fmt.Errorf("原错误: %v；复核: %w", txErr, verifyErr)}
		}
	}
	if txErr != nil {
		return txErr
	}
	// 阶段4 验收 A10 纯信息模式强杀点（仅 LIBSQ_TEST_FAULT=crash_after_commit 生效，未设置
	// 环境变量零行为差异）：纯作品信息业务事务已提交、提交后副作用/终态收口之前。
	crashPointAfterCommit()
	sess.workId = savedID
	if sess.deps.WorkInfoTx != nil && sess.workResp != nil {
		sess.deps.WorkInfoTx.AfterWorkInfoCommit(sess.workTask, sess.workResp, savedID)
	}
	return nil
}

// recheckCommittedAfterTxError 事务返回错误后按 task + execution 复核持久状态（新查询）：
// 不复用失败事务上下文，走默认连接池的独立查询（新连接），避免把未提交事务内旧视图当
// 结果。返回 (记录, 是否已提交, 复核错误)；复核错误表示结果未知，禁止后续文件撤回。
func (sess *execSession) recheckCommittedAfterTxError(execID string) (*entity.DownloadCommitJournal, bool, error) {
	if !sess.commitRegistered || sess.deps.DownloadCommits == nil {
		return nil, false, nil
	}
	// 阶段4 验收 A11 注入（仅 LIBSQ_TEST_FAULT=tx_unknown_skip_once 生效，一次性）：复核
	// 查询失败——事务返回错误 + 复核失败 = 结果未知，保留记录交启动恢复核实。
	if txUnknownSkipRecheck.take() {
		logger.Log.Warnf("[Download] 任务 %d 注入命中：提交记录复核查询失败（结果未知分支）", sess.taskId)
		return nil, false, fmt.Errorf("注入：提交记录复核失败（结果未知分支）")
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		rec, err := sess.deps.DownloadCommits.Inspect(context.Background(), sess.taskId, execID)
		if err == nil {
			if entity.DownloadCommitState(rec.State) == entity.DownloadCommitCommitted {
				return rec, true, nil
			}
			return rec, false, nil
		}
		lastErr = err
		if !errors.Is(err, downloadCommit.ErrRecordNotFound) {
			time.Sleep(10 * time.Millisecond)
		}
	}
	logger.Log.Warnf("[Download] 任务 %d 提交事务结果复核失败（结果未知，保留记录待恢复）: %v", sess.taskId, lastErr)
	return nil, false, lastErr
}

// commitInfoOnly 纯作品信息提交：进入提交窗（作品锁/提交权判定）后走独立短事务，成功后
// 沿用原 Skip 空说明收口并销记已提交记录（目标终态 0 不写任务行）。
func (sess *execSession) commitInfoOnly() comboResult {
	if !sess.enterCommitWindow() {
		return sess.windowExit
	}
	defer sess.exitCommitWindow()
	if err := sess.commitStaged(); err != nil {
		logger.Log.Errorf("[Download] 任务 %d 提交作品信息失败: %v", sess.taskId, err)
		var unknown *commitOutcomeUnknownError
		if errors.As(err, &unknown) {
			logger.Log.Warnf("[Download] 任务 %d 提交结果未知，保留提交记录与文件交启动恢复核实: %v", sess.taskId, err)
			sess.handle.Skip(fmt.Sprintf("提交结果待恢复核实: %v", err))
			return comboFinished
		}
		return sess.failCommitAndDiscard(fmt.Sprintf("提交作品信息失败: %v", err))
	}
	sess.publishCommitOutbox()
	sess.handle.Skip("")
	if sess.commitRegistered && sess.deps.DownloadCommits != nil {
		if cerr := sess.deps.DownloadCommits.CloseCommittedWithoutTerminal(context.Background(), sess.taskId, sess.handle.ExecutionID()); cerr != nil {
			logger.Log.Warnf("[Download] 任务 %d 纯信息提交记录销记失败（保留待启动恢复）: %v", sess.taskId, cerr)
		}
	}
	return comboFinished
}

// ingestAbortAction 撤回处置声明（唯一判据=该轨的可续传标记，插件声明、derived 恒不可续传）：
// 可续传轨退回暂存后恢复会话可经插件 Resume 认领直达提交点（保住已下载字节），derived 等
// 一次性轨与插件未声明可续传的轨恢复时整轨重产并截断旧暂存前缀，退回无收益
func (s *streamController) ingestAbortAction() entity.IngestAbortAction {
	if s.continuable {
		return entity.AbortActionReturnToStaging
	}
	return entity.AbortActionDiscard
}

// acquireWindowFileLocks 提交窗文件互斥（阶段4 K 建面，阶段5 前移）：目标路径（流最终
// 落盘路径）+ 受害者路径（替换软删受害者预读，撤回复活目标与软删保护对象）经
// resourceMutation.FileLockKey 规范化构造后整体获取（NormalizeKeys 排序去重防死锁）。
// 在重验通过之后、软删之前取得——受害者文件互斥连续覆盖「预读→软删→落位→建行→撤回
// 复活」全窗口，消除软删链自取自放造成的空窗。受害者预读与锁获取用 runCtx（可取消；
// 取消按中断收口——此刻仍零资源库变更）；提交窗未启用（CommitLocks 未装配）时为无操作
func (sess *execSession) acquireWindowFileLocks() error {
	if sess.deps.CommitLocks == nil {
		return nil
	}
	workDir := sess.deps.WorkDirProvider.GetWorkDir()
	keys := make([]string, 0, len(sess.streams)+8)
	for _, s := range sess.streams {
		keys = append(keys, resourceMutation.FileLockKey(workDir, s.finalRel))
	}
	sess.commitVictimPaths = nil
	if sess.isReplace && sess.mode.storeScope.coversStores() && sess.deps.ReplaceStoreOps != nil {
		victims, verr := sess.deps.ReplaceStoreOps.PlanReplaceVictims(sess.runCtx(), sess.workId, sess.replaceSoftDeleteRoles())
		if verr != nil {
			return fmt.Errorf("提交窗受害者预读失败: %w", verr)
		}
		// 受害者文件路径记录（软删衔接的锁凭据 + 撤回复活目标）
		for _, v := range victims {
			if v.FilePath == "" {
				continue
			}
			sess.commitVictimPaths = append(sess.commitVictimPaths, v.FilePath)
			keys = append(keys, resourceMutation.FileLockKey(workDir, v.FilePath))
		}
	}
	if len(resourceMutation.NormalizeKeys(keys)) == 0 {
		return nil
	}
	guard, err := sess.deps.CommitLocks.Acquire(sess.runCtx(), keys...)
	if err != nil {
		return fmt.Errorf("提交窗文件互斥获取失败: %w", err)
	}
	sess.commitFileGuard = guard
	return nil
}

// stagingRelPath 暂存文件的 workDir 相对路径（relPath 域，正斜杠）：暂存绝对路径由
// EnsureStagingScope 以 workDir 为基派生，此处按前缀剥离还原相对形（跨模块收参边界
// ToSlash 规范化一次），前缀不匹配（路径派生异常）显式报错不兜底
func stagingRelPath(workDir, stagingAbs string) (string, error) {
	absSlash := filepath.ToSlash(stagingAbs)
	rootSlash := strings.TrimSuffix(filepath.ToSlash(workDir), "/")
	if workDir == "" || !strings.HasPrefix(absSlash, rootSlash+"/") {
		return "", fmt.Errorf("暂存路径未落在工作目录下(%s)", stagingAbs)
	}
	return strings.TrimPrefix(absSlash, rootSlash+"/"), nil
}

// abortIngested 提交点失败撤回：按各行登记时声明的处置把已落位文件撤出最终路径（可续传轨
// 退回暂存、一次性轨删文件）并收口登记行，幂等；撤回自身失败仅记日志——失败行登记行保留，
// 由启动恢复收口，触发撤回的失败原因照常上抛
func (sess *execSession) abortIngested(intentIds []int64, cause error) error {
	if err := sess.deps.StoreIngestor.AbortIngest(context.Background(), intentIds); err != nil {
		sess.ingestAbortErr = err
		logger.Log.Errorf("[Download] 任务 %d 撤回入库失败（登记行保留，启动恢复收口）: %v", sess.taskId, err)
	}
	return cause
}

// pendingMount saveResource 挂载单个 store 的中间结构
type pendingMount struct {
	role       string
	generation string
	storeId    int64
}

// saveResource 保存 Resource(事务内调用)并挂 resource_store 行。
// 始终按 workId 查找已有 Resource:找到则更新(避免频繁启停暂停后恢复导致重复创建),
// 未找到则创建新 Resource。isReplace 标志仅用于组合执行的备份决策,不影响此处。
// store 关联只写 resource_store 行
func (sess *execSession) saveResource(ctx context.Context, workId int64, mounts []pendingMount) (int64, error) {
	var resourceId int64

	// 始终查找已有 Resource(不依赖 isReplace),防止重复创建
	existing := sess.findReplaceResource(ctx, workId)
	if existing != nil {
		existing.ResourceComplete = sql.NullInt64{Int64: 0, Valid: true}
		if err := sess.deps.ResourceUpdater.Updates(ctx, existing); err != nil {
			return 0, fmt.Errorf("更新 Resource 失败: %w", err)
		}
		resourceId = existing.GetID()
	}

	if resourceId == 0 {
		// 无已有 Resource:创建新 Resource
		resource := entity.NewResource()
		resource.WorkID = workId
		resource.TaskID = sql.NullInt64{Int64: sess.task.GetID(), Valid: true}
		resource.ResourceComplete = sql.NullInt64{Int64: 0, Valid: true} // 下载未完成
		// 创建期声明的资源类型;严格识别——空值或非预定义值在写入前抛错,不兜底
		resourceType := sess.workTask.ResourceType.String
		if err := entity.ValidateResourceType(resourceType); err != nil {
			return 0, fmt.Errorf("资源类型声明无效: %w", err)
		}
		resource.ResourceType = resourceType

		var err error
		resourceId, err = sess.deps.ResourceSaver.Save(ctx, resource)
		if err != nil {
			return 0, fmt.Errorf("保存资源到数据库失败: %w", err)
		}
	}

	// 挂 resource_store 行:先清同 role 旧关联,再插入本次产出
	if err := sess.mountResourceStores(ctx, resourceId, mounts); err != nil {
		return 0, fmt.Errorf("挂载 resource_store 失败: %w", err)
	}

	return resourceId, nil
}

// findReplaceResource 替换场景定位已有 Resource(按 workId 查询,取首个)
func (sess *execSession) findReplaceResource(ctx context.Context, workId int64) *entity.Resource {
	resources, queryErr := sess.deps.ResourceReader.ListByWorkId(ctx, workId)
	if queryErr != nil {
		logger.Log.Warnf("[Download] 查询作品 %d 资源失败: %v", workId, queryErr)
		return nil
	}
	if len(resources) > 0 {
		return resources[0]
	}
	return nil
}

// mountResourceStores 写入 resource_store 行(替换本次产出 role 的旧关联后再插入)
func (sess *execSession) mountResourceStores(ctx context.Context, resourceId int64, mounts []pendingMount) error {
	if sess.deps.ResourceStoreWriter == nil {
		return nil
	}
	roles := uniqueRoles(mounts)
	if err := sess.deps.ResourceStoreWriter.DeleteByResourceIdAndTypes(ctx, resourceId, roles); err != nil {
		return err
	}
	if len(mounts) == 0 {
		return nil
	}
	stores := make([]*entity.ResourceStore, 0, len(mounts))
	roleSeq := make(map[string]int, len(mounts)) // 同 role 内序号:store 稳定身份(与暂存键/续传配对同维度)
	for _, mt := range mounts {
		// 严格识别 store_type:非预定义角色抛错,不兜底
		if err := entity.ValidateStoreType(mt.role); err != nil {
			return fmt.Errorf("store_type 非法(%s): %w", mt.role, err)
		}
		s := entity.NewResourceStore()
		s.ResourceID = resourceId
		s.StoreType = mt.role
		s.Generation = mt.generation
		s.StoreID = mt.storeId
		s.StoreSeq = roleSeq[mt.role]
		roleSeq[mt.role]++
		stores = append(stores, s)
	}
	return sess.deps.ResourceStoreWriter.CreateBatch(ctx, stores)
}

// closeStreamWriters 关闭全部流的写入句柄（失败收口前调用，释放文件句柄——Windows 文件锁
// 会阻碍控制面回滚物理删文件；各流自身收尾路径已关闭的为幂等兜底）
func (sess *execSession) closeStreamWriters() {
	for _, s := range sess.streams {
		s.closeWriter()
	}
}

// uniqueRoles 提取 mounts 中去重后的 role 列表
func uniqueRoles(mounts []pendingMount) []string {
	seen := make(map[string]struct{}, len(mounts))
	roles := make([]string, 0, len(mounts))
	for _, mt := range mounts {
		if _, ok := seen[mt.role]; ok {
			continue
		}
		seen[mt.role] = struct{}{}
		roles = append(roles, mt.role)
	}
	return roles
}
