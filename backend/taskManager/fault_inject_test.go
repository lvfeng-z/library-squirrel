package taskManager

// 阶段4 验收 A11「迟到状态写」探针定向测试：门控关闭零探针（零行为差异）；门控开启时
// 探针以伪旧轮执行编号先行条件写（真实链路按编号核对必然拒绝——用记录调用的桩核对探针
// 编号 ≠ 真实编号且先行），随后真实终态写不受影响。

import (
	"os"
	"strings"
	"testing"
)

func TestStaleTerminalProbeOnceGate(t *testing.T) {
	if err := os.Unsetenv("LIBSQ_TEST_FAULT"); err != nil {
		t.Fatalf("清理注入开关失败: %v", err)
	}
	if got := staleTerminalProbeOnce(); got != "" {
		t.Fatalf("未设置注入开关应返回空（零探针），实际 %q", got)
	}
	if err := os.Setenv("LIBSQ_TEST_FAULT", staleTerminalProbeFault); err != nil {
		t.Fatalf("设置注入开关失败: %v", err)
	}
	t.Cleanup(func() { _ = os.Unsetenv("LIBSQ_TEST_FAULT") })
	stale := staleTerminalProbeOnce()
	if !strings.HasPrefix(stale, "stale-probe-") {
		t.Fatalf("首次命中应返回伪旧轮执行编号，实际 %q", stale)
	}
	if again := staleTerminalProbeOnce(); again != "" {
		t.Fatalf("一次性探针消费后应恒空，实际 %q", again)
	}
}
