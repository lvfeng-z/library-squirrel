package resourceMutation

// 阶段6补验专用确定性故障注入（L-B「恢复过程中再次强杀」定点，修订 R2，用户明示授权产品改动）：
// 启动恢复第二步骤 ResolvePendingOperations 在待恢复清单加载完成后、目标序号记录的解析动作
// 执行前真实进程终止（os.Exit，非返回错误——计划 §7.3）。与 crash_after_manifest（在线软删链
// 首次中断，恢复尚未开始）区分：本点命中时恢复逻辑已开始——启动顺序中认领步骤
// （ClaimPendingOperationBackups）已先行完成、待恢复清单（ListPending）已加载——而目标操作
// 尚未完成收口（Codex 复核要求「恢复逻辑已开始、目标操作尚未完成时终止」）。
//
// 单一落点选择说明（recovery 内更细阶段对比）：取认领步骤之前=恢复无法判定为已开始（与
// 「恢复从未运行」不可区分）；取首个解析动作之后=目标序号之前的前置记录可能已完成收口
// （违背「目标操作尚未完成」）；本点（清单加载后、逐记录解析动作前）为两约束同时成立的
// 唯一紧点。
//
// 触发方式：环境变量 LIBSQ_TEST_FAULT=crash_during_recovery（裸值或 :first=首个待恢复记录）
// 或 crash_during_recovery:<n>（n 为 1 基序号，指 ListPending 返回顺序中第 n 条待恢复记录，
// 含他库根行——逐行到达时判定）。目标序号超出清单长度时本点不命中（无目标操作可终止）。
// 其余取值（含 crash_after_commit / crash_after_manifest）不触发本点。未设置环境变量时零
// 行为差异（一次环境变量读取与前缀解析）。仅供阶段6补验使用，生产运行不得设置。

import (
	"os"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/library-squirrel/backend/base/logger"
)

// faultInjectEnvVar 阶段6补验故障注入开关环境变量（值=注入点名；与 download/persistentStore
// 各注入点共用同一环境变量，按注入点名区分）
const faultInjectEnvVar = "LIBSQ_TEST_FAULT"

// faultCrashDuringRecovery 注入点名：恢复逻辑已开始、目标操作尚未完成
const faultCrashDuringRecovery = "crash_during_recovery"

// recoveryFaultParamFirst 序号参数字面量：首个待恢复记录
const recoveryFaultParamFirst = "first"

// faultExitCode 注入崩溃的进程退出码（非 0/1 约定值，便于与常规失败区分；单测按此断言）
const faultExitCode = 70

// recoveryCrashOrdinal 解析注入取值：返回应在第几条（1 基）待恢复记录解析动作前终止，
// 0=不命中。合法形态：裸点名/":first"/空参=1；":<正整数>"=该序号；其余（含其他注入
// 点名、负数与非法序号）=0
func recoveryCrashOrdinal(value string) int {
	rest, ok := strings.CutPrefix(value, faultCrashDuringRecovery)
	if !ok {
		return 0
	}
	if rest == "" {
		return 1
	}
	if !strings.HasPrefix(rest, ":") {
		return 0
	}
	switch param := strings.TrimPrefix(rest, ":"); param {
	case "", recoveryFaultParamFirst:
		return 1
	default:
		n, err := strconv.Atoi(param)
		if err != nil || n <= 0 {
			return 0
		}
		return n
	}
}

// crashPointDuringRecovery 恢复中注入点（阶段6补验专用）：ResolvePendingOperations 逐记录
// 循环内、该记录解析动作执行前调用（ordinal=1 基到达序号）。仅当环境取值解析出的目标序号
// 与之相等时生效；未设置/其他取值/序号不匹配时零行为差异
func crashPointDuringRecovery(ordinal int) {
	if ordinal <= 0 || recoveryCrashOrdinal(os.Getenv(faultInjectEnvVar)) != ordinal {
		return
	}
	logger.Log.Warnw("[ResourceMutation] 阶段6补验故障注入命中：恢复已开始、目标操作收口前进程退出",
		"point", faultCrashDuringRecovery, "ordinal", ordinal, "exitCode", faultExitCode)
	os.Exit(faultExitCode)
}

// faultRestoreFailOnce 注入点名（阶段4 验收 A11「备份恢复失败」）：补偿复原动作失败一次
// （记录保留继续保护，文件与备份不动），下次启动（未注入）重试复原收敛。
const faultRestoreFailOnce = "restore_fail_once"

// restoreFailUsed 一次性消费标记
var restoreFailUsed atomic.Bool

// restoreFaultTake 备份复原失败注入门（仅 LIBSQ_TEST_FAULT=restore_fail_once 生效，
// 一次性消费）：true=本次复原动作应失败返回。未设置/其余取值/已消费返回 false。
func restoreFaultTake() bool {
	if os.Getenv(faultInjectEnvVar) != faultRestoreFailOnce {
		return false
	}
	return !restoreFailUsed.Swap(true)
}
