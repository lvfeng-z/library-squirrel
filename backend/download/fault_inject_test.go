package download

// 阶段6 终验专用故障注入点测试（修订 R1）：环境变量门控生效路径经子进程自测（真实
// os.Exit 终止进程、退出码 70——计划 §7.3 不能以返回错误替代进程退出）；未设置
// LIBSQ_TEST_FAULT 时零行为差异（父进程调用必须无副作用返回）

import (
	"os"
	"os/exec"
	"testing"

	"go.uber.org/zap"

	"github.com/library-squirrel/backend/base/logger"
)

// faultTestChildEnv 子进程自测标记（与注入开关分离——父进程自身不得设置注入开关）
const faultTestChildEnv = "LIBSQ_TEST_FAULT_CHILD"

func TestCrashPointAfterCommitFaultInjection(t *testing.T) {
	switch os.Getenv(faultTestChildEnv) {
	case "1":
		// 子进程模式：设置注入开关后触发——应真实终止进程（os.Exit），不返回
		logger.Log = zap.NewNop().Sugar()
		if err := os.Setenv(faultInjectEnvVar, faultCrashAfterCommit); err != nil {
			t.Fatalf("设置注入开关失败: %v", err)
		}
		crashPointAfterCommit()
		t.Fatalf("注入点应已终止进程，不应执行到此处")
		return
	case "":
		// 父进程：未设置环境变量时调用必须无副作用返回（零行为差异）
		if err := os.Unsetenv(faultInjectEnvVar); err != nil {
			t.Fatalf("清理注入开关失败: %v", err)
		}
		crashPointAfterCommit()
	default:
		t.Fatalf("未知子进程标记: %q", os.Getenv(faultTestChildEnv))
	}

	// 子进程自测：以本测试二进制重跑自身（仅本测试），注入生效时子进程以约定退出码终止
	cmd := exec.Command(os.Args[0], "-test.run=TestCrashPointAfterCommitFaultInjection", "-test.count=1")
	cmd.Env = append(os.Environ(), faultTestChildEnv+"=1")
	out, err := cmd.CombinedOutput()
	exitErr, ok := err.(*exec.ExitError)
	if !ok {
		t.Fatalf("子进程应以注入退出码终止，实际 err=%v output=%s", err, out)
	}
	if code := exitErr.ExitCode(); code != faultExitCode {
		t.Fatalf("子进程退出码应为 %d，实际 %d（output=%s）", faultExitCode, code, out)
	}
}

// TestCrashPointNamedPointsFaultInjection A9 补齐强杀点（crash_after_old_moved /
// crash_after_placed）注入生效子进程自测与未设置零差异父进程断言。
func TestCrashPointNamedPointsFaultInjection(t *testing.T) {
	points := []string{faultCrashAfterCommit, faultCrashAfterOldMoved, faultCrashAfterPlaced}
	for _, point := range points {
		t.Run(point, func(t *testing.T) {
			// 父进程：未设置环境变量时调用必须无副作用返回（零行为差异）
			if err := os.Unsetenv(faultInjectEnvVar); err != nil {
				t.Fatalf("清理注入开关失败: %v", err)
			}
			crashPoint(point)

			// 子进程自测：注入生效时以约定退出码真实终止
			cmd := exec.Command(os.Args[0], "-test.run=TestCrashPointNamedPointsFaultInjectionChild/"+point, "-test.count=1")
			cmd.Env = append(os.Environ(), faultTestChildEnv+"=1", faultInjectEnvVar+"="+point)
			out, err := cmd.CombinedOutput()
			exitErr, ok := err.(*exec.ExitError)
			if !ok {
				t.Fatalf("子进程应以注入退出码终止，实际 err=%v output=%s", err, out)
			}
			if code := exitErr.ExitCode(); code != faultExitCode {
				t.Fatalf("子进程退出码应为 %d，实际 %d（output=%s）", faultExitCode, code, out)
			}
		})
	}
}

// TestCrashPointNamedPointsFaultInjectionChild 子进程入口（真实 os.Exit，不返回）
func TestCrashPointNamedPointsFaultInjectionChild(t *testing.T) {
	if os.Getenv(faultTestChildEnv) != "1" {
		t.Skip("仅子进程模式执行")
	}
	logger.Log = zap.NewNop().Sugar()
	crashPoint(os.Getenv(faultInjectEnvVar))
	t.Fatalf("注入点应已终止进程，不应执行到此处")
}
