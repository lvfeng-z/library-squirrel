package download

// 入库编排（暂存模式）：执行前规划（最终路径解析+暂存写入器打开）与提交点
// （替换软删 → 入库事务：登记意图（撤回处置按轨声明）→ 落位（同卷 rename，操作抑制内置）
// → 业务事务内建行挂载并删登记行；失败按声明撤回）。
// 替换链坍缩到提交窗口——长下载全程零 DB 副作用，失败补偿为撤回+控制面复活。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/library-squirrel/backend/base/logger"
	"github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/base/probe"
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
		victims, err = sess.deps.ReplaceStoreOps.SoftDeleteWorkStoreRolesLocked(context.Background(), sess.workId, roles, sess.commitVictimPaths)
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
	switch sess.downloadLoop() {
	case loopDone:
		// 失败终态已在循环内上报；成功转提交点（提交点内部完成收口）
		if sess.allStreamsCompleted() {
			return sess.commitAndFinish()
		}
		return comboFinished
	default:
		return comboInterrupted
	}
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
		return sess.comboFail(fmt.Sprintf("提交资源失败: %v", err))
	}
	// 阶段6 终验专用确定性故障注入（kp3 语义：业务事务〔含 CommitIngest 建行删登记〕已提交
	// 成功、任务收尾/终态发布〔完整度重算+Finish〕之前崩溃）。仅 LIBSQ_TEST_FAULT 设置时生效，
	// 未设置环境变量时本行零行为差异
	crashPointAfterCommit()
	sess.markResourceComplete(sess.runCtx(), sess.currentResourceId)
	sess.handle.Finish()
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
		// 替换答复：授权已并入记忆（WaitReplaceConfirm 并集只增不减），重新取锁再次重验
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
	if err := os.RemoveAll(stagingDir); err != nil {
		logger.Log.Errorf("[Download] 任务 %d 二次跳过清理暂存失败（暂存保留可重试，下次执行整批丢弃重下）: dir=%s err=%v",
			sess.taskId, stagingDir, err)
	} else if _, statErr := os.Stat(stagingDir); !os.IsNotExist(statErr) {
		logger.Log.Errorf("[Download] 任务 %d 二次跳过清理核对失败：暂存目录仍存在 dir=%s", sess.taskId, stagingDir)
	}
	sess.handle.Skip("")
}

// commitStaged 提交点序列：替换软删（首步，腾空落位目标并登记回滚清单）→ 登记入库意图
// （每文件一行独立事务立即提交，撤回处置按轨声明）→ 落位（暂存同卷 rename 进最终路径，
// store/ 白名单内文件操作，操作抑制由落位内置登记——rename→建行窗口内 fsmonitor 收 Create
// 事件不落入外部变更误裁决）→ 业务事务内建 persistent_store 行 + 删登记行（同事务）+
// resource_store 挂载 + Resource Save（find-or-create）→ 暂存目录回收。替换场景 rename 目标
// 已无活文件——软删分流保证（已完成行移入 backup、未完成行废弃）；非替换场景同键活行不存在
// ——查重确认环保证。
// 失败补偿=按声明撤回（可续传轨退回暂存保住已下载字节、一次性轨删文件；建行段由事务原子性
// 兜底）+ 软删受害者复活经 Fail 上报由 setFailed 单点同步触发，同步完成不跨会话；撤回失败的
// 登记行保留，由启动恢复收口。序列不随执行 ctx 中断——暂停/停止落进窗口时序列走完，
// 不留半提交态
func (sess *execSession) commitStaged() error {
	if sess.deps.StoreIngestor == nil {
		return fmt.Errorf("提交点入库事务能力未注入")
	}
	workDir := sess.deps.WorkDirProvider.GetWorkDir()

	// 替换场景首步：软删所选板块对应的旧 store（下载窗口零 DB 副作用的坍缩落点——
	// 软删延后至此，全部暂存写满、提交开始才触碰旧 store）。受害者文件互斥已在窗口
	// 入口整体取得（阶段5 连续覆盖），软删经持锁原语衔接不再重复取锁
	if sess.isReplace && sess.mode.storeScope.coversStores() {
		if err := sess.softDeleteReplacedStores(); err != nil {
			return err
		}
	}

	// 登记入库意图：崩溃后据此收口（文件已落位而行未建时按声明退回/丢弃）
	// 跨作品同路径占用识别（计划 §4.2）：替换场景受害者已软删、新建场景确认环保证同键
	// 无活行——此刻目标路径上任何活行都不属于本操作（相同路径不同作品的真实占用），
	// 按越权覆盖拒绝（持久层同路径活行复用会把他方行改写并越权挂载），保留现场交既有
	// 冲突处理。文件互斥在持（窗内检查无 TOCTOU）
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

	// 落位：暂存（staging/，白名单外零登记）→ 最终路径（store/ 白名单内）
	if err := sess.deps.StoreIngestor.PlaceIngest(context.Background(), intentIds); err != nil {
		return sess.abortIngested(intentIds, fmt.Errorf("暂存落位失败: %w", err))
	}

	// 业务事务：建行 + 删登记行 + 挂载 + Resource Save（事务内 repository 方法经 dbFromCtx
	// 走事务连接，见 database 规则）
	var resourceId int64
	txErr := sess.deps.Transactor.ExecInTransaction(context.Background(), func(txCtx context.Context) error {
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

		// 保存 Resource(替换场景更新 / 新建场景创建) + 挂 resource_store
		rid, resourceErr := sess.saveResource(txCtx, sess.workId, mounts)
		if resourceErr != nil {
			return resourceErr
		}
		resourceId = rid
		return nil
	})
	if txErr != nil {
		// 建行段由事务原子性兜底（行全回滚，登记行删除一并撤销）；文件段按声明撤回
		return sess.abortIngested(intentIds, txErr)
	}
	sess.currentResourceId = resourceId

	// 暂存目录收尾：全部轨道已落位消费，目录（含未被认领的残留文件）一并回收
	stagingDir := sess.deps.StagingPaths.StagingPath(workDir, sess.taskId)
	if err := os.RemoveAll(stagingDir); err != nil {
		logger.Log.Warnf("[Download] 任务 %d 清理暂存目录失败: %v", sess.taskId, err)
	}
	return nil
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
