package download

// 阶段6 终验专用确定性故障注入（修订 R1，用户明示授权「建立可复现的屏障或故障注入点」）：
// 真实进程终止（os.Exit），非返回错误——计划 §7.3「强杀验证……不能以单纯返回错误替代进程
// 退出」。kp3（事务提交后强杀）原依赖真实时序窗口轮询，窗口过窄不可复现；本注入点把
// 「业务事务已成功、收尾/终态发布前崩溃」变为确定性屏障。
//
// 触发方式：环境变量 LIBSQ_TEST_FAULT=crash_after_commit。未设置该环境变量时代码路径零
// 行为差异（一次环境变量读取与字符串比较）。仅供阶段6 终验使用，生产运行不得设置。

import (
	"os"
	"sync/atomic"

	"github.com/library-squirrel/backend/base/logger"
)

// faultInjectEnvVar 阶段6 终验故障注入开关环境变量（值=注入点名）
const faultInjectEnvVar = "LIBSQ_TEST_FAULT"

// 注入点名（阶段4 验收 A9/A10 补齐强杀点，用户明示授权 env 门控测试钩子）：
//   - crash_after_commit：业务事务提交成功后、任务收尾/终态发布前（计划 §6.2 矩阵行
//     「业务事务已成功、收尾/终态发布前崩溃」的确定性屏障）
//   - crash_after_old_moved：替换场景旧文件移走（软删+备份移动）成功后、入库意图登记前
//     （计划 §6.2 矩阵行「旧文件移走」的确定性屏障，仅替换路径命中）
//   - crash_after_placed：新文件落位（暂存→最终路径 rename）成功后、业务事务开启前
//     （计划 §6.2 矩阵行「新文件落位后」的确定性屏障）
const (
	faultCrashAfterCommit   = "crash_after_commit"
	faultCrashAfterOldMoved = "crash_after_old_moved"
	faultCrashAfterPlaced   = "crash_after_placed"
	// crash_after_recompute：完整度重算已补、叶终态发布之前（计划 A10「完整度重算后」
	// 强杀点的确定性屏障；仅混合/含资源模式命中——纯信息无完整度重算段）
	faultCrashAfterRecompute = "crash_after_recompute"
	// tx_unknown_committed_once / tx_unknown_skip_once：A11「事务返回结果不明」两个分支的
	// 一次性注入（只伪造返回边界，不伪造持久状态——事务真实提交/真实回滚）：
	//   - tx_unknown_committed_once：业务事务已实际提交后把返回值伪造成错误，驱动
	//     「按执行编号复核→已提交→继续成功收口」分支（同进程内不撤回文件不重复入库）。
	//   - tx_unknown_skip_once：业务事务真实失败返回错误 + 首次复核查询一并失败——
	//     结果未知 → Skip 收口保留记录交启动恢复核实（不重复提交、不误撤回）。
	faultTxUnknownCommittedOnce = "tx_unknown_committed_once"
	faultTxUnknownSkipOnce      = "tx_unknown_skip_once"
	// tx_fail_after_placed_once：A2「文件落位后事务失败」一次性注入（已知失败分支）——
	// 新文件已落位（PlaceIngest 成功）后业务事务真实失败（混合模式时作品信息行已在事务内
	// 写入，失败整体回滚；替换链软删受害者随失败收口由控制面 setFailed 同步复活），随后
	// 按登记声明撤回落位文件并销记本轮提交记录。与 tx_unknown_* 的差别：不伪造返回边界、
	// 复核查询照常执行（记录仍 pending → 已知未提交 → 走既有撤回+失败收口路径）。
	faultTxFailAfterPlacedOnce = "tx_fail_after_placed_once"
)

// faultExitCode 注入崩溃的进程退出码（非 0/1 约定值，便于与常规失败区分；单测按此断言）
const faultExitCode = 70

// crashPointAfterCommit 阶段6 终验专用注入点（kp3 语义）。仅当
// LIBSQ_TEST_FAULT=crash_after_commit 时生效；未设置环境变量时零行为差异
func crashPointAfterCommit() {
	crashPoint(faultCrashAfterCommit)
}

// crashPoint 阶段4 验收通用注入点入口（仅 LIBSQ_TEST_FAULT 等于指定点名时生效）：
// 未设置/其余取值零行为差异（一次环境变量读取与字符串比较）。真实进程终止语义与
// crashPointAfterCommit 一致（os.Exit(70)，计划 §7.3）
func crashPoint(name string) {
	if os.Getenv(faultInjectEnvVar) != name {
		return
	}
	logger.Log.Warnw("[Download] 阶段终验故障注入命中：进程退出", "point", name, "exitCode", faultExitCode)
	os.Exit(faultExitCode)
}

// faultGateOnce 一次性消费故障门（阶段4 验收 A11 注入，仅测试门控）：环境取值等于
// 注入点名且尚未消费时返回 true 并标记消费；未设置/其余取值/已消费均返回 false
// （每次判定一次环境变量读取与原子交换，生产零行为差异）
type faultGateOnce struct {
	name string
	used atomic.Bool
}

func (g *faultGateOnce) take() bool {
	if os.Getenv(faultInjectEnvVar) != g.name {
		return false
	}
	return !g.used.Swap(true)
}

// 注入门实例（包级单例：每进程各消费一次）
var (
	txUnknownCommittedGate = faultGateOnce{name: faultTxUnknownCommittedOnce}
	txUnknownSkipTxGate    = faultGateOnce{name: faultTxUnknownSkipOnce}
	txUnknownSkipRecheck   = faultGateOnce{name: faultTxUnknownSkipOnce}
	txFailAfterPlacedGate  = faultGateOnce{name: faultTxFailAfterPlacedOnce}
)
