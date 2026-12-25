package resourceMutation

// 阶段6补验故障注入取值契约测试（内部包：直测未导出解析函数 recoveryCrashOrdinal）。
// 注入生效路径（真实 os.Exit 退出码与落点状态）见外部测试包 fault_inject_recovery_test.go。

import "testing"

// TestRecoveryCrashOrdinalContract 取值契约：合法形态映射目标序号，其余取值（含其他注入
// 点名、非法/越界序号、前缀变体）一律 0=不命中
func TestRecoveryCrashOrdinalContract(t *testing.T) {
	// 合法：裸点名/:first/空参=1，显式正整数=该序号；非法：未设置、序号 0/负数/非数字、
	// 前缀变体、其他注入点名（crash_after_manifest=lp2、crash_after_commit=kp3）
	cases := []struct {
		value string
		want  int
	}{
		{"", 0},
		{"crash_during_recovery", 1},
		{"crash_during_recovery:first", 1},
		{"crash_during_recovery:", 1},
		{"crash_during_recovery:1", 1},
		{"crash_during_recovery:2", 2},
		{"crash_during_recovery:10", 10},
		{"crash_during_recovery:0", 0},
		{"crash_during_recovery:-1", 0},
		{"crash_during_recovery:abc", 0},
		{"crash_during_recoveryx", 0},
		{"crash_after_manifest", 0},
		{"crash_after_commit", 0},
	}
	for _, tc := range cases {
		if got := recoveryCrashOrdinal(tc.value); got != tc.want {
			t.Fatalf("recoveryCrashOrdinal(%q)=%d，期望 %d", tc.value, got, tc.want)
		}
	}
}
