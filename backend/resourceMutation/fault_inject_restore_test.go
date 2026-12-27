package resourceMutation

// 阶段4 验收 A11「备份恢复失败」注入门定向测试：门控关闭恒 false（零行为差异）；
// 门控开启首次 true、消费后恒 false（一次性）。

import (
	"os"
	"testing"
)

func TestRestoreFaultTakeSemantics(t *testing.T) {
	if err := os.Unsetenv(faultInjectEnvVar); err != nil {
		t.Fatalf("清理注入开关失败: %v", err)
	}
	if restoreFaultTake() {
		t.Fatalf("未设置注入开关应恒 false")
	}
	if err := os.Setenv(faultInjectEnvVar, faultRestoreFailOnce); err != nil {
		t.Fatalf("设置注入开关失败: %v", err)
	}
	t.Cleanup(func() { _ = os.Unsetenv(faultInjectEnvVar) })
	if !restoreFaultTake() {
		t.Fatalf("首次取用应为 true")
	}
	if restoreFaultTake() {
		t.Fatalf("一次性门消费后应恒 false")
	}
}
