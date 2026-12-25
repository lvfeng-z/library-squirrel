package persistentStore

// 阶段6补验专用确定性故障注入（L「清单提交后、资源软删更新前」定点 lp2，修订 R2，用户
// 明示授权产品改动）：真实进程终止（os.Exit），非返回错误——计划 §6.2 矩阵行「文件移动
// 或清单提交完成、资源软删更新未完成」与 §7.3「强杀验证……不能以单纯返回错误替代进程
// 退出」。
//
// 注入点位于带所有权闭环的软删链（deleteWithBackupJournaled）：备份文件已移动且保管清单/
// 账本已提交（MoveToBackup 完成）、操作记录已推进 placed（确认集钉住 backupId）之后、
// 资源行软删 CAS 更新（execSoftDeleteCommitted：deleted_at+backup_id 同写）之前。此点
// 崩溃的落点状态为「行活+文件已移+归属可确定」，由启动恢复确定性自动收口：resourceMutation
// journal resolvePlacedLike 判定归属（操作标识认领备份+行活路径一致+备份在位）→
// completeOwnedSoftDelete → persistentStore.CompleteSoftDeleteForRecovery（修订 R1 同事务
// 收口路径）。
//
// 触发方式：环境变量 LIBSQ_TEST_FAULT=crash_after_manifest（与 download 包 crash_after_commit
// 共用同一开关变量，按注入点名区分）。未设置该环境变量时代码路径零行为差异（一次环境变量
// 读取与字符串比较）。仅供阶段6补验使用，生产运行不得设置。

import (
	"os"

	"github.com/library-squirrel/backend/base/logger"
)

// faultInjectEnvVar 阶段6补验故障注入开关环境变量（值=注入点名）
const faultInjectEnvVar = "LIBSQ_TEST_FAULT"

// faultCrashAfterManifest 注入点名：备份清单/账本已提交、资源行软删 CAS 未执行
const faultCrashAfterManifest = "crash_after_manifest"

// faultExitCode 注入崩溃的进程退出码（非 0/1 约定值，便于与常规失败区分；单测按此断言）
const faultExitCode = 70

// crashPointAfterManifest 阶段6补验专用注入点（lp2 语义）。仅当
// LIBSQ_TEST_FAULT=crash_after_manifest 时生效；未设置环境变量时零行为差异
func crashPointAfterManifest() {
	if os.Getenv(faultInjectEnvVar) != faultCrashAfterManifest {
		return
	}
	logger.Log.Warnw("[PersistentStore] 阶段6补验故障注入命中：备份清单已提交、资源行软删 CAS 前进程退出",
		"point", faultCrashAfterManifest, "exitCode", faultExitCode)
	os.Exit(faultExitCode)
}
