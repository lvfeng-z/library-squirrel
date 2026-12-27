package download

// 阶段4 验收第五轮新增门控的定向测试（A4/A10/A11）：
//   - 信息前屏障（LIBSQ_TEST_PRE_INFO_BARRIER）：观测写入 + `.target` 限定 + 文件出现即继续
//     的参数化形态（与等锁屏障同构，不经真实提交链）；
//   - 一次性故障门（faultGateOnce）：环境取值匹配消费一次、其余取值/已消费恒 false；
//   - crash_after_recompute 注入点名子进程自测（真实 os.Exit(70)）。

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/library-squirrel/backend/base/logger"
)

func TestPreInfoTestBarrierTargetFilterAndReached(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pre-info-barrier")
	if err := os.Unsetenv(preInfoBarrierEnvVar); err != nil {
		t.Fatalf("清理屏障开关失败: %v", err)
	}
	// 未设置开关：零行为差异（不写 .reached、立即返回）
	waitPreInfoTestBarrier(7)
	if _, err := os.Stat(path + ".reached"); !os.IsNotExist(err) {
		t.Fatalf("未设置开关不应写观测文件")
	}

	// 开关 + .target 限定其他任务：不拦本任务、不写观测
	if err := os.Setenv(preInfoBarrierEnvVar, path); err != nil {
		t.Fatalf("设置屏障开关失败: %v", err)
	}
	t.Cleanup(func() { _ = os.Unsetenv(preInfoBarrierEnvVar) })
	if err := os.WriteFile(path+".target", []byte("99"), 0600); err != nil {
		t.Fatalf("写 .target 失败: %v", err)
	}
	waitPreInfoTestBarrier(7)
	if _, err := os.Stat(path + ".reached"); !os.IsNotExist(err) {
		t.Fatalf(".target 不匹配不应写观测文件")
	}

	// 命中目标：写观测后等待屏障文件出现即继续（后台放行）
	if err := os.WriteFile(path+".target", []byte("7"), 0600); err != nil {
		t.Fatalf("写 .target 失败: %v", err)
	}
	go func() {
		time.Sleep(150 * time.Millisecond)
		_ = os.WriteFile(path, []byte("release"), 0600)
	}()
	done := make(chan struct{})
	go func() {
		waitPreInfoTestBarrier(7)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("屏障文件出现后应继续返回")
	}
	got, err := os.ReadFile(path + ".reached")
	if err != nil || string(got) != "7" {
		t.Fatalf(".reached 应记录命中任务 ID=7，实际 %q err=%v", string(got), err)
	}
}

func TestFaultGateOnceConsumeSemantics(t *testing.T) {
	if err := os.Unsetenv(faultInjectEnvVar); err != nil {
		t.Fatalf("清理注入开关失败: %v", err)
	}
	gate := faultGateOnce{name: "gate_under_test"}
	if gate.take() {
		t.Fatalf("未设置注入开关应恒 false")
	}
	if err := os.Setenv(faultInjectEnvVar, "gate_under_test"); err != nil {
		t.Fatalf("设置注入开关失败: %v", err)
	}
	t.Cleanup(func() { _ = os.Unsetenv(faultInjectEnvVar) })
	other := faultGateOnce{name: "crash_after_commit"}
	if other.take() {
		t.Fatalf("注入点名不匹配应恒 false")
	}
	if !gate.take() {
		t.Fatalf("首次取用应为 true")
	}
	if gate.take() {
		t.Fatalf("一次性门消费后应恒 false")
	}
}

// TestTxFailAfterPlacedGateWiring 阶段4 验收 A2「文件落位后事务失败」注入门定向测试：
// 包级门实例须绑定 tx_fail_after_placed_once 点名（接线防呆），与其余注入点名互不串扰；
// 未设置环境变量时零行为差异（恒 false）。消费语义（一次性）由 TestFaultGateOnceConsumeSemantics
// 以同构门覆盖，此处不动包级门状态（包级门在实机进程内消费）。
func TestTxFailAfterPlacedGateWiring(t *testing.T) {
	if txFailAfterPlacedGate.name != faultTxFailAfterPlacedOnce {
		t.Fatalf("包级注入门应绑定点名 %q，实际 %q", faultTxFailAfterPlacedOnce, txFailAfterPlacedGate.name)
	}
	if faultTxFailAfterPlacedOnce == faultTxUnknownCommittedOnce || faultTxFailAfterPlacedOnce == faultTxUnknownSkipOnce {
		t.Fatalf("tx_fail_after_placed_once 点名不得与其余注入点名重合")
	}
	if err := os.Unsetenv(faultInjectEnvVar); err != nil {
		t.Fatalf("清理注入开关失败: %v", err)
	}
	local := faultGateOnce{name: faultTxFailAfterPlacedOnce}
	if local.take() {
		t.Fatalf("未设置注入开关应恒 false（零行为差异）")
	}
	if err := os.Setenv(faultInjectEnvVar, faultTxFailAfterPlacedOnce); err != nil {
		t.Fatalf("设置注入开关失败: %v", err)
	}
	t.Cleanup(func() { _ = os.Unsetenv(faultInjectEnvVar) })
	if !local.take() {
		t.Fatalf("点名匹配首次取用应为 true")
	}
	if local.take() {
		t.Fatalf("一次性门消费后应恒 false")
	}
}

func TestCrashAfterRecomputeFaultInjection(t *testing.T) {
	switch os.Getenv(faultTestChildEnv) {
	case "1":
		logger.Log = zap.NewNop().Sugar()
		if err := os.Setenv(faultInjectEnvVar, faultCrashAfterRecompute); err != nil {
			t.Fatalf("设置注入开关失败: %v", err)
		}
		crashPoint(faultCrashAfterRecompute)
		t.Fatalf("注入点应已终止进程，不应执行到此处")
		return
	case "":
		if err := os.Unsetenv(faultInjectEnvVar); err != nil {
			t.Fatalf("清理注入开关失败: %v", err)
		}
		crashPoint(faultCrashAfterRecompute)
	default:
		t.Fatalf("未知子进程标记: %q", os.Getenv(faultTestChildEnv))
	}

	cmd := exec.Command(os.Args[0], "-test.run=TestCrashAfterRecomputeFaultInjection", "-test.count=1")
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
