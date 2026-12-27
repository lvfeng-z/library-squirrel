package downloadCommit

// 阶段4 验收 A11「记录查询失败」注入门定向测试：门控关闭恒 false（零行为差异）；
// 门控开启首次 true、消费后恒 false（一次性）。

import (
	"os"
	"testing"
)

func TestCommitQueryFaultTakeSemantics(t *testing.T) {
	if err := os.Unsetenv(outboxFaultEnvVar); err != nil {
		t.Fatalf("清理注入开关失败: %v", err)
	}
	if commitQueryFaultTake() {
		t.Fatalf("未设置注入开关应恒 false")
	}
	if err := os.Setenv(outboxFaultEnvVar, commitQueryFailOnce); err != nil {
		t.Fatalf("设置注入开关失败: %v", err)
	}
	t.Cleanup(func() { _ = os.Unsetenv(outboxFaultEnvVar) })
	if !commitQueryFaultTake() {
		t.Fatalf("首次取用应为 true")
	}
	if commitQueryFaultTake() {
		t.Fatalf("一次性门消费后应恒 false")
	}
}
