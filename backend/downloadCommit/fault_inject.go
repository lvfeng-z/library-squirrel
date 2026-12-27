package downloadCommit

// 阶段4 验收 A11 专用确定性故障注入（用户明示授权 env 门控测试钩子）：事件消费提交后、
// 发送方确认（删除待发行）前真实进程终止（os.Exit，非返回错误——计划 §7.3）。与 download
// 包 LIBSQ_TEST_FAULT 同名同约定（值=注入点名）；未设置/其余取值零行为差异（一次环境变量
// 读取与字符串比较）。仅供阶段4 验收实机使用，生产运行不得设置。
//
// outboxCrashAfterDeliver 注入点名：PublishOutbox 内 DeliverOnce（接收端唯一键去重追加）
// 成功之后、删除待发行之前。强杀后重启由启动重放再次投递，接收端唯一键去重应保证重复
// 投递只产生一次业务效果（A11「事件消费提交后发送方确认前强杀只一次业务效果」）。
//
// 触发方式：环境变量 LIBSQ_TEST_FAULT=outbox_crash_after_deliver。

import (
	"os"
	"sync/atomic"

	"github.com/library-squirrel/backend/base/logger"
)

// outboxFaultEnvVar 注入开关环境变量（与 download 包同名约定，两包各自独立判定）
const outboxFaultEnvVar = "LIBSQ_TEST_FAULT"

// outboxCrashAfterDeliver 注入点名：接收端消费成功后、发送方确认（删待发行）前
const outboxCrashAfterDeliver = "outbox_crash_after_deliver"

// outboxFaultExitCode 注入崩溃的进程退出码（与 download 包 faultExitCode 同一约定值）
const outboxFaultExitCode = 70

// crashPointAfterOutboxDeliver 阶段4 验收专用注入点。仅当
// LIBSQ_TEST_FAULT=outbox_crash_after_deliver 时生效；未设置环境变量时零行为差异
func crashPointAfterOutboxDeliver(eventKey string) {
	if os.Getenv(outboxFaultEnvVar) != outboxCrashAfterDeliver {
		return
	}
	logger.Log.Warnw("[DownloadCommit] 阶段4验收故障注入命中：事件已消费、待发行删除前进程退出",
		"point", outboxCrashAfterDeliver, "eventKey", eventKey, "exitCode", outboxFaultExitCode)
	os.Exit(outboxFaultExitCode)
}

// commitQueryFailOnce 注入点名（阶段4 验收 A11「记录查询失败」）：启动恢复的记录清单
// 查询失败一次——记录保留、继续保护，下次启动（未注入）重试恢复。
const commitQueryFailOnce = "commit_query_fail_once"

// commitQueryFailUsed 一次性消费标记
var commitQueryFailUsed atomic.Bool

// commitQueryFaultTake 记录查询失败注入门（仅 LIBSQ_TEST_FAULT=commit_query_fail_once
// 生效，一次性消费）：true=本次应返回查询失败。未设置/其余取值/已消费返回 false。
func commitQueryFaultTake() bool {
	if os.Getenv(outboxFaultEnvVar) != commitQueryFailOnce {
		return false
	}
	return !commitQueryFailUsed.Swap(true)
}
