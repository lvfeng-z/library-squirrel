package download

// 阶段6补验专用等锁屏障（K「等待及控制」验收定点取证钩子，修订 R2，用户明示授权产品改动）：
// 提交窗取得完整锁集合（作品锁+文件锁）后、进入提交序列（软删/登记/落位/建行）前轮询
// 屏障文件，出现前保持持锁等待——使同作品后续任务稳定处于「已登记等锁+已释放执行槽位」
// （execution_strategy 提交等待语义，计划 §3.3），供驱动发送暂停并取证（计划 §7.1）。
//
// 与 LIBSQ_TEST_FAULT 分离（本钩子不终止进程）：A 轮任务须正常完成提交，仅延迟持锁段。
// 行为：环境变量 LIBSQ_TEST_LOCK_BARRIER=<屏障文件绝对路径> 设置且屏障文件不存在时，以
// 200ms 间隔轮询，文件出现即继续；超 10 分钟长上限记日志后继续（超时仅保护测试退出——
// 计划 §7「定时器仅作死锁保护」，到点后照常提交）。未设置/空值=零行为差异（一次环境变量
// 读取与空串比较）。仅供阶段6补验使用，生产运行不得设置。
//
// 约束保持（database.md 单写池纪律/§4.2 禁止持锁确认）：屏障等待点位于锁集合取得之后、
// 任何 SQLite 事务之外、用户确认路径之外——持锁不持写连接、不触发确认弹窗。

import (
	"context"
	"os"
	"strconv"
	"time"

	"github.com/library-squirrel/backend/base/logger"
)

// lockBarrierEnvVar 阶段6补验等锁屏障开关环境变量（值=屏障文件绝对路径）
const lockBarrierEnvVar = "LIBSQ_TEST_LOCK_BARRIER"

// commitRightBarrierEnvVar 提交权取得之后的测试屏障文件（值=屏障文件绝对路径）：文件不存在
// 时在「已取得提交权、首次正式变更尚未开始」处轮询等待；文件出现即继续，非空/未设置零影响。
// 用于实机验证提交权取得后停止被拒原文、任务继续完成，以及此时尚无正式业务写的行为。
const commitRightBarrierEnvVar = "LIBSQ_TEST_COMMIT_RIGHT_BARRIER"

// afterRegisterBarrierEnvVar 提交登记完成后的测试屏障文件（值=屏障文件绝对路径）：文件不存在时
// 在 `Register` 成功（pending 记录已落库）之后、任何正式文件/业务变更之前轮询等待。用于实机
// 强杀出「仅登记、无正式改动」的 pending 记录，验证重启恢复先收口该意图再允许人工重试。
const afterRegisterBarrierEnvVar = "LIBSQ_TEST_AFTER_REGISTER_BARRIER"

// preInfoBarrierEnvVar 全部轨道写满关流之后、调用插件 CreateWorkInfo 之前的测试屏障文件
// （值=屏障文件绝对路径）：文件不存在时在该两相间隙轮询等待。用于实机验证「先取流后取
// 信息」顺序（屏障到达=流已完成、信息未取）并在该窗口注入规则变更/插件故障（A4 规则
// 变更三时点）。支持 `.target` 文件限定只拦指定任务（内容=叶任务 ID）。
const preInfoBarrierEnvVar = "LIBSQ_TEST_PRE_INFO_BARRIER"

// 屏障轮询间隔与长上限（超时仅保护测试退出，不改变提交语义——到点记日志后继续照常提交）
const (
	lockBarrierPollInterval = 200 * time.Millisecond
	lockBarrierMaxWait      = 10 * time.Minute
)

// waitLockBarrierForCommitWindowTest 提交窗等锁屏障入口（阶段6补验专用，仅
// LIBSQ_TEST_LOCK_BARRIER 设置时生效）。调用点约束：完整锁集合（作品锁+文件锁）已在持、
// 零 SQLite 写连接、非用户确认路径（persist.go enterCommitWindow conflicts==0 分支，
// 文件互斥取得之后、提交序列开始之前）
func waitLockBarrierForCommitWindowTest(taskIDs ...int64) {
	path := os.Getenv(lockBarrierEnvVar)
	if path == "" {
		return
	}
	var taskID int64
	if len(taskIDs) > 0 {
		taskID = taskIDs[0]
	}
	if target, err := os.ReadFile(path + ".target"); err == nil && string(target) != strconv.FormatInt(taskID, 10) {
		return
	}
	if _, err := os.Stat(path); err == nil {
		return
	}
	if err := os.WriteFile(path+".reached", []byte(strconv.FormatInt(taskID, 10)), 0600); err != nil {
		logger.Log.Warnw("提交屏障观测写入失败", "error", err)
	}
	if waitLockBarrierFile(path, lockBarrierPollInterval, lockBarrierMaxWait) {
		return
	}
	logger.Log.Warnw("[Download] 阶段6补验等锁屏障超时（仅保护测试退出，继续提交）",
		"path", path, "maxWait", lockBarrierMaxWait.String())
}

// waitLockBarrierFile 轮询屏障文件出现（存在即继续），返回是否观察到屏障（false=到达
// 超时上限）。参数化形态供函数级单测直接调用（生产入口固定 200ms/10min）
func waitLockBarrierFile(path string, pollInterval, maxWait time.Duration) bool {
	deadline := time.Now().Add(maxWait)
	for {
		if _, err := os.Stat(path); err == nil {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(pollInterval)
	}
}

// waitPreCommitTestBarrier 在取得作品锁前暂停指定任务，供竞争任务先完成提交。
func waitPreCommitTestBarrier(ctx context.Context, taskID int64) {
	path := os.Getenv("LIBSQ_TEST_PRECOMMIT_BARRIER")
	if path == "" {
		return
	}
	id := strconv.FormatInt(taskID, 10)
	target, err := os.ReadFile(path)
	if err != nil || string(target) != id {
		return
	}
	if err := os.WriteFile(path+".reached", []byte(id), 0600); err != nil {
		return
	}
	timer := time.NewTimer(lockBarrierMaxWait)
	defer timer.Stop()
	ticker := time.NewTicker(lockBarrierPollInterval)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(path + ".release"); err == nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			return
		case <-ticker.C:
		}
	}
}

// waitCommitRightTestBarrier 提交权取得之后的测试屏障入口（仅 LIBSQ_TEST_COMMIT_RIGHT_BARRIER
// 设置时生效）：调用点位于 claimCommitRight 成功之后、commitStaged 的首次正式变更之前。
// 停止请求在提交权取得后不再取消 runCtx，因此这里不受 ctx 取消影响，等待屏障文件出现或
// 10 分钟保护上限后继续。
func waitCommitRightTestBarrier(taskID int64) {
	path := os.Getenv(commitRightBarrierEnvVar)
	if path == "" {
		return
	}
	if err := os.WriteFile(path+".reached", []byte(strconv.FormatInt(taskID, 10)), 0600); err != nil {
		logger.Log.Warnw("提交权屏障观测写入失败", "error", err)
	}
	if waitLockBarrierFile(path, lockBarrierPollInterval, lockBarrierMaxWait) {
		return
	}
	logger.Log.Warnw("[Download] 提交权测试屏障超时（仅保护测试退出，继续提交）",
		"path", path, "maxWait", lockBarrierMaxWait.String())
}

// waitAfterRegisterTestBarrier 登记后的测试屏障入口（仅 LIBSQ_TEST_AFTER_REGISTER_BARRIER 设置
// 时生效）：调用点位于 Register 成功之后、替换软删/入库意图/落位/业务事务之前。
func waitAfterRegisterTestBarrier(taskID int64) {
	path := os.Getenv(afterRegisterBarrierEnvVar)
	if path == "" {
		return
	}
	if err := os.WriteFile(path+".reached", []byte(strconv.FormatInt(taskID, 10)), 0600); err != nil {
		logger.Log.Warnw("登记后屏障观测写入失败", "error", err)
	}
	if waitLockBarrierFile(path, lockBarrierPollInterval, lockBarrierMaxWait) {
		return
	}
	logger.Log.Warnw("[Download] 登记后测试屏障超时（仅保护测试退出，继续提交）",
		"path", path, "maxWait", lockBarrierMaxWait.String())
}

// waitPreInfoTestBarrier 信息前测试屏障入口（仅 LIBSQ_TEST_PRE_INFO_BARRIER 设置时生效）：
// 调用点位于全部轨道写满关流之后、fetchWorkInfo（CreateWorkInfo）之前。等待期间零数据库
// 连接、零正式业务变更；文件出现即继续，10 分钟保护上限后照常继续（仅保护测试退出）。
func waitPreInfoTestBarrier(taskID int64) {
	path := os.Getenv(preInfoBarrierEnvVar)
	if path == "" {
		return
	}
	if target, err := os.ReadFile(path + ".target"); err == nil && string(target) != strconv.FormatInt(taskID, 10) {
		return
	}
	if err := os.WriteFile(path+".reached", []byte(strconv.FormatInt(taskID, 10)), 0600); err != nil {
		logger.Log.Warnw("信息前屏障观测写入失败", "error", err)
	}
	if waitLockBarrierFile(path, lockBarrierPollInterval, lockBarrierMaxWait) {
		return
	}
	logger.Log.Warnw("[Download] 信息前测试屏障超时（仅保护测试退出，继续提交）",
		"path", path, "maxWait", lockBarrierMaxWait.String())
}
