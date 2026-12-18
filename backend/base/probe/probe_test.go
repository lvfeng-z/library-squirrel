package probe

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// reinit 白盒重置门控状态：按测试需要设置/清除环境变量并强制下次 On() 重新解析。
// 仅供本包测试使用，生产代码不允许运行期翻转门控。
// 注册 Cleanup 关闭遗留文件句柄——Windows 下打开的 JSONL 会阻塞 TempDir 清理
func reinit(t *testing.T, dir string) {
	t.Helper()
	t.Cleanup(func() {
		mu.Lock()
		if file != nil {
			_ = file.Close()
			file = nil
		}
		mu.Unlock()
	})
	if dir == "" {
		if err := os.Unsetenv(EnvDir); err != nil {
			t.Fatalf("清除环境变量失败: %v", err)
		}
	} else {
		t.Setenv(EnvDir, dir)
	}
	once = sync.Once{}
	enabled.Store(false)
	mu.Lock()
	if file != nil {
		_ = file.Close()
		file = nil
	}
	mu.Unlock()
}

func TestDisabledByDefault(t *testing.T) {
	reinit(t, "")
	if On() {
		t.Fatalf("未设置 %s 时测点不应启用", EnvDir)
	}
	if sp := Start("x", nil); sp != nil {
		t.Fatalf("未启用时 Start 应返回 nil，实际 %v", sp)
	}
	var sp *Span
	sp.End(nil) // nil 接收者必须空安全
	Emit("noop", map[string]any{"k": 1})
}

func TestEnabledJSONLEmit(t *testing.T) {
	out := t.TempDir()
	reinit(t, out)
	if !On() {
		t.Fatalf("设置 %s 后测点应启用", EnvDir)
	}
	Emit("point_event", map[string]any{"task_id": int64(7), "count": 3})
	sp := Start("span_event", map[string]any{"caller": "unit.test"})
	time.Sleep(2 * time.Millisecond)
	sp.End(map[string]any{"err": false})

	entries, err := os.ReadDir(out)
	if err != nil {
		t.Fatalf("读输出目录失败: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("应恰好产生一个 JSONL 文件，实际 %d 个", len(entries))
	}
	name := entries[0].Name()
	if !strings.HasPrefix(name, "probe-") || !strings.HasSuffix(name, ".jsonl") {
		t.Fatalf("文件名形态不符: %s", name)
	}
	b, err := os.ReadFile(filepath.Join(out, name))
	if err != nil {
		t.Fatalf("读事件文件失败: %v", err)
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(lines) != 3 { // probe_meta + point_event + span_event
		t.Fatalf("应 3 行事件（含 probe_meta），实际 %d 行:\n%s", len(lines), string(b))
	}
	type record map[string]any
	events := make([]record, 0, len(lines))
	for i, ln := range lines {
		var rec record
		if err := json.Unmarshal([]byte(ln), &rec); err != nil {
			t.Fatalf("第 %d 行非合法 JSON: %v", i+1, err)
		}
		events = append(events, rec)
	}
	if events[0]["event"] != "probe_meta" {
		t.Fatalf("首行应为 probe_meta，实际 %v", events[0]["event"])
	}
	if events[1]["event"] != "point_event" || events[1]["task_id"] != float64(7) {
		t.Fatalf("点事件字段不符: %v", events[1])
	}
	if events[2]["event"] != "span_event" || events[2]["caller"] != "unit.test" {
		t.Fatalf("段事件固定字段不符: %v", events[2])
	}
	dur, ok := events[2]["dur_ms"].(float64)
	if !ok || dur < 1.5 {
		t.Fatalf("段事件应带 dur_ms≥1.5，实际 %v", events[2]["dur_ms"])
	}
	for i, rec := range events[1:] {
		for _, key := range []string{"seq", "ts", "up_ms", "pid"} {
			if _, ok := rec[key]; !ok {
				t.Fatalf("第 %d 行缺公共字段 %s: %v", i+2, key, rec)
			}
		}
	}
	// seq 必须逐行递增（行序判据）
	for i := 1; i < len(events); i++ {
		if events[i]["seq"].(float64) <= events[i-1]["seq"].(float64) {
			t.Fatalf("seq 应单调递增: 行 %d=%v 行 %d=%v", i, events[i-1]["seq"], i+1, events[i]["seq"])
		}
	}
}

func TestWriteFailureDisablesProbe(t *testing.T) {
	// 指向一个必然创建失败的"目录"（以文件路径当目录），写事件即停用且不再反噬
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatalf("构造阻塞文件失败: %v", err)
	}
	reinit(t, blocker)
	if !On() {
		t.Fatalf("门控应先判启用，实际未启用")
	}
	Emit("boom", nil)
	Emit("boom2", nil) // 停用后必须静默直通，不再报错
	if On() {
		t.Fatalf("写失败后测点应自动停用")
	}
}

func TestCtxCallerAndHelpers(t *testing.T) {
	ctx := WithCaller(context.Background(), "work.applySiteSortOrders")
	if got := CallerOf(ctx); got != "work.applySiteSortOrders" {
		t.Fatalf("调用来源标识往返不符: %q", got)
	}
	if got := CallerOf(context.Background()); got != "" {
		t.Fatalf("未打标 ctx 应返回空串: %q", got)
	}
	if got := Snip("abcdef", 3); got != "abc" {
		t.Fatalf("Snip 截断不符: %q", got)
	}
	if got := Snip("abc", 10); got != "abc" {
		t.Fatalf("Snip 短文本应原样: %q", got)
	}
	ids := []int64{1, 2, 3}
	if got := CutIds(ids, 2); len(got) != 2 || got[1] != 2 {
		t.Fatalf("CutIds 截断不符: %v", got)
	}
	if got := Ms(1500 * time.Microsecond); got != 1.5 {
		t.Fatalf("Ms 换算不符: %v", got)
	}
	if NextConnSeq() <= 0 {
		t.Fatalf("连接序号应为正数")
	}
}
