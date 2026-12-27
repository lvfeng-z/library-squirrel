package taskManager

// 阶段4 验收 A11 实机注入（用户明示授权 env 门控测试钩子）：「迟到状态写」探针。与
// download / downloadCommit / resourceMutation 各包 LIBSQ_TEST_FAULT 同名同约定
//（值=注入点名）；未设置/其余取值零行为差异。仅供阶段4 验收实机使用，生产运行不得设置。
//
// stale_terminal_probe_once 注入点名：叶终态即时落盘前，以伪造的「旧轮执行编号」先行
// 尝试一次终态条件写——真实链路按 task+execution 条件更新必然 0 命中拒绝（旧轮迟到
// 写回不得覆盖新一轮状态），探针结果仅记日志，随后真实终态写照常执行。

import (
	"os"
	"sync/atomic"

	"github.com/library-squirrel/backend/base/logger"
	"github.com/library-squirrel/backend/downloadCommit"
)

// staleTerminalProbeFault 注入点名：旧轮执行编号终态条件写探针（一次性）
const staleTerminalProbeFault = "stale_terminal_probe_once"

// staleTerminalProbeUsed 一次性消费标记
var staleTerminalProbeUsed atomic.Bool

// staleTerminalProbeOnce 迟到状态写探针门（仅 LIBSQ_TEST_FAULT=stale_terminal_probe_once
// 生效，一次性消费）：返回探针使用的伪旧轮执行编号（空=门控未命中，调用方跳过探针）。
func staleTerminalProbeOnce() string {
	if os.Getenv("LIBSQ_TEST_FAULT") != staleTerminalProbeFault || staleTerminalProbeUsed.Swap(true) {
		return ""
	}
	stale := "stale-probe-" + downloadCommit.NewExecutionID()
	logger.Log.Warnw("[TaskManager] 注入命中：迟到状态写探针启用", "point", staleTerminalProbeFault, "staleExecID", stale)
	return stale
}
