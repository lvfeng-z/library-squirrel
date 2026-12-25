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

	"github.com/library-squirrel/backend/base/logger"
)

// faultInjectEnvVar 阶段6 终验故障注入开关环境变量（值=注入点名）
const faultInjectEnvVar = "LIBSQ_TEST_FAULT"

// faultCrashAfterCommit 注入点名：业务事务提交成功后、任务收尾/终态发布前
// （计划 §6.2 矩阵行「业务事务已成功、收尾/终态发布前崩溃」的确定性屏障）
const faultCrashAfterCommit = "crash_after_commit"

// faultExitCode 注入崩溃的进程退出码（非 0/1 约定值，便于与常规失败区分；单测按此断言）
const faultExitCode = 70

// crashPointAfterCommit 阶段6 终验专用注入点（kp3 语义）。仅当
// LIBSQ_TEST_FAULT=crash_after_commit 时生效；未设置环境变量时零行为差异
func crashPointAfterCommit() {
	if os.Getenv(faultInjectEnvVar) != faultCrashAfterCommit {
		return
	}
	logger.Log.Warnw("[Download] 阶段6终验故障注入命中：业务事务已提交、终态发布前进程退出", "point", faultCrashAfterCommit, "exitCode", faultExitCode)
	os.Exit(faultExitCode)
}
