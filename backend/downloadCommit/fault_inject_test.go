package downloadCommit

// 阶段4 验收 A11 故障注入点测试：outbox_crash_after_deliver（接收端消费成功后、发送方
// 确认前）注入生效经子进程自测（真实 os.Exit(70)——计划 §7.3 不能以返回错误替代进程退出）；
// 未设置 LIBSQ_TEST_FAULT 时零行为差异（父进程调用必须无副作用返回）。

import (
	"os"
	"os/exec"
	"testing"

	"go.uber.org/zap"

	"github.com/library-squirrel/backend/base/logger"
)

// outboxFaultTestChildEnv 子进程自测标记（与注入开关分离——父进程自身不得设置注入开关）
const outboxFaultTestChildEnv = "LIBSQ_TEST_OUTBOX_FAULT_CHILD"

func TestCrashPointAfterOutboxDeliverFaultInjection(t *testing.T) {
	switch os.Getenv(outboxFaultTestChildEnv) {
	case "1":
		// 子进程模式：设置注入开关后触发——应真实终止进程（os.Exit），不返回
		logger.Log = zap.NewNop().Sugar()
		if err := os.Setenv(outboxFaultEnvVar, outboxCrashAfterDeliver); err != nil {
			t.Fatalf("设置注入开关失败: %v", err)
		}
		crashPointAfterOutboxDeliver("exec:work_ingested:1")
		t.Fatalf("注入点应已终止进程，不应执行到此处")
		return
	case "":
		// 父进程：未设置环境变量时调用必须无副作用返回（零行为差异）
		if err := os.Unsetenv(outboxFaultEnvVar); err != nil {
			t.Fatalf("清理注入开关失败: %v", err)
		}
		crashPointAfterOutboxDeliver("exec:work_ingested:1")
	default:
		t.Fatalf("未知子进程标记: %q", os.Getenv(outboxFaultTestChildEnv))
	}

	// 子进程自测：以本测试二进制重跑自身（仅本测试），注入生效时子进程以约定退出码终止
	cmd := exec.Command(os.Args[0], "-test.run=TestCrashPointAfterOutboxDeliverFaultInjection", "-test.count=1")
	cmd.Env = append(os.Environ(), outboxFaultTestChildEnv+"=1")
	out, err := cmd.CombinedOutput()
	exitErr, ok := err.(*exec.ExitError)
	if !ok {
		t.Fatalf("子进程应以注入退出码终止，实际 err=%v output=%s", err, out)
	}
	if code := exitErr.ExitCode(); code != outboxFaultExitCode {
		t.Fatalf("子进程退出码应为 %d，实际 %d（output=%s）", outboxFaultExitCode, code, out)
	}
}
