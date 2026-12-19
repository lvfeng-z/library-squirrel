//go:build windows

package winfs

// Windows 真相单测：errno 分类表、注入 rename 错误序列（占用→解除→成功 / 持续占用→有界
// 失败 / 目标存在→不覆盖）、取消及时让位、真实句柄占用（os 层 CreateFile 不共享删除权，
// 模拟杀软/索引器扫描持句柄的机理本体）。

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// mkRenameErr 构造与生产形态一致的包装错误（renameOnce 的 fmt.Errorf %w 链）。
func mkRenameErr(errno error) error {
	return fmt.Errorf("rename a → b: %w", errno)
}

// recordWaits 记录退避序列的 wait 注入。
func recordWaits(waits *[]time.Duration) func(context.Context, time.Duration) error {
	return func(_ context.Context, d time.Duration) error {
		*waits = append(*waits, d)
		return nil
	}
}

// TestErrnoClassification errno 分类表：sharing-violation/access-denied 类瞬态 vs
// 目标已占用与其余失败（真权限拒绝、路径不存在、跨卷）语义可辨。
func TestErrnoClassification(t *testing.T) {
	cases := []struct {
		name         string
		err          error
		transient    bool
		targetExists bool
	}{
		{"sharing violation", mkRenameErr(windows.ERROR_SHARING_VIOLATION), true, false},
		{"access denied", mkRenameErr(windows.ERROR_ACCESS_DENIED), true, false},
		{"already exists", mkRenameErr(windows.ERROR_ALREADY_EXISTS), false, true},
		{"file exists", mkRenameErr(windows.ERROR_FILE_EXISTS), false, true},
		{"file not found", mkRenameErr(windows.ERROR_FILE_NOT_FOUND), false, false},
		{"not same device", mkRenameErr(windows.ERROR_NOT_SAME_DEVICE), false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsTransientRenameErr(tc.err); got != tc.transient {
				t.Fatalf("IsTransientRenameErr=%v want %v", got, tc.transient)
			}
			if got := IsTargetExistsErr(tc.err); got != tc.targetExists {
				t.Fatalf("IsTargetExistsErr=%v want %v", got, tc.targetExists)
			}
		})
	}
}

// TestRetrySequencesInjected 故障注入三序列：占用→解除→成功；持续占用→有界失败
// （attempts 留证 + 分类保留）；目标存在→不重试不覆盖语义。
func TestRetrySequencesInjected(t *testing.T) {
	transientErr := func() error { return mkRenameErr(windows.ERROR_SHARING_VIOLATION) }

	t.Run("占用解除后成功", func(t *testing.T) {
		calls := 0
		attempt := func(bool, string, string) error {
			calls++
			if calls <= 2 {
				return transientErr()
			}
			return nil
		}
		var waits []time.Duration
		if err := renameWithRetry(t.Context(), "a", "b", RenameOptions{}, attempt, recordWaits(&waits)); err != nil {
			t.Fatalf("占用解除后应成功: %v", err)
		}
		if calls != 3 {
			t.Fatalf("期望第 3 次成功, calls=%d", calls)
		}
		if len(waits) != 2 || waits[0] != 250*time.Millisecond || waits[1] != 500*time.Millisecond {
			t.Fatalf("退避序列不符: %v", waits)
		}
	})

	t.Run("持续占用有界失败", func(t *testing.T) {
		attempt := func(bool, string, string) error { return mkRenameErr(windows.ERROR_ACCESS_DENIED) }
		var waits []time.Duration
		err := renameWithRetry(t.Context(), "a", "b", RenameOptions{}, attempt, recordWaits(&waits))
		if !errors.Is(err, ErrTransientExhausted) {
			t.Fatalf("应返回重试耗尽哨兵: %v", err)
		}
		// 分类保留：耗尽包装链内仍可辨「占用类瞬态」与具体 errno
		if !IsTransientRenameErr(err) {
			t.Fatalf("耗尽错误应保留瞬态分类: %v", err)
		}
		if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			t.Fatalf("底层 errno 应保留: %v", err)
		}
		if !strings.Contains(err.Error(), "attempts=4") {
			t.Fatalf("错误应携尝试数留证: %v", err)
		}
		if len(waits) != 3 || waits[2] != 1000*time.Millisecond {
			t.Fatalf("退避序列不符: %v", waits)
		}
	})

	t.Run("目标存在不重试", func(t *testing.T) {
		calls := 0
		attempt := func(bool, string, string) error {
			calls++
			return mkRenameErr(windows.ERROR_ALREADY_EXISTS)
		}
		var waits []time.Duration
		err := renameWithRetry(t.Context(), "a", "b", RenameOptions{NoReplace: true}, attempt, recordWaits(&waits))
		if err == nil {
			t.Fatal("目标存在应失败")
		}
		if calls != 1 || len(waits) != 0 {
			t.Fatalf("目标存在不得重试: calls=%d waits=%v", calls, waits)
		}
		if !IsTargetExistsErr(err) || IsTransientRenameErr(err) {
			t.Fatalf("目标占用分类不符: transient=%v exists=%v", IsTransientRenameErr(err), IsTargetExistsErr(err))
		}
		if errors.Is(err, ErrTransientExhausted) {
			t.Fatalf("目标冲突不得包重试耗尽哨兵: %v", err)
		}
	})
}

// TestCancelYieldsDuringBackoff 取消及时性：重试等待中 ctx 取消立即让位返回（不傻等满拍），
// 错误可辨 context.Canceled。
func TestCancelYieldsDuringBackoff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		time.Sleep(80 * time.Millisecond)
		cancel()
	}()
	attempt := func(bool, string, string) error { return mkRenameErr(windows.ERROR_SHARING_VIOLATION) }
	start := time.Now()
	err := renameWithRetry(ctx, "a", "b",
		RenameOptions{Backoff: []time.Duration{3 * time.Second, 3 * time.Second, 3 * time.Second}},
		attempt, waitFor)
	elapsed := time.Since(start)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("取消应可辨 context.Canceled: %v", err)
	}
	if errors.Is(err, ErrTransientExhausted) {
		t.Fatalf("取消让位不得误报重试耗尽: %v", err)
	}
	if elapsed >= 1500*time.Millisecond {
		t.Fatalf("取消未及时让位（第一拍 3s 未被截断）: elapsed=%v", elapsed)
	}
}

// occupyFileHandle 打开不含 FILE_SHARE_DELETE 的文件句柄（模拟杀软/索引器扫描占用：
// 持有期内父目录 rename 与该文件自身 rename 均被内核拒绝）。
func occupyFileHandle(t *testing.T, path string) windows.Handle {
	t.Helper()
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatalf("占用路径转换失败: %v", err)
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ, windows.FILE_SHARE_READ,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatalf("打开占用句柄失败(%s): %v", path, err)
	}
	return h
}

// makeSrcDir 建源目录（含一个内容文件）。
func makeSrcDir(t *testing.T, root, name string) string {
	t.Helper()
	src := filepath.Join(root, name)
	if err := os.Mkdir(src, 0o755); err != nil {
		t.Fatalf("建源目录失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(src, "scope.json"), []byte(`{"k":"v"}`), 0o644); err != nil {
		t.Fatalf("写内容文件失败: %v", err)
	}
	return src
}

// TestRealHandleReleaseAllowsRename 真实句柄占用按时序解除：占用期内的重试等待后，
// 解除即成功落位（证明等待真实生效而非碰运气首试成功）。
func TestRealHandleReleaseAllowsRename(t *testing.T) {
	root := t.TempDir()
	src := makeSrcDir(t, root, "sub")
	dst := filepath.Join(root, "final")
	h := occupyFileHandle(t, filepath.Join(src, "scope.json"))
	go func() {
		time.Sleep(600 * time.Millisecond)
		_ = windows.CloseHandle(h)
	}()
	start := time.Now()
	err := RenameAtomic(context.Background(), src, dst, RenameOptions{NoReplace: true})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("占用解除后应成功: %v (elapsed=%v)", err, elapsed)
	}
	if elapsed < 550*time.Millisecond {
		t.Fatalf("未经历重试等待即成功（占用句柄未生效?）: elapsed=%v", elapsed)
	}
	if _, err := os.Stat(filepath.Join(dst, "scope.json")); err != nil {
		t.Fatalf("落位后内容应在: %v", err)
	}
}

// TestRealHandlePersistentOccupyBoundedFailure 持续真实占用：重试预算内有界失败，
// 分类语义保留，目标不产生。
func TestRealHandlePersistentOccupyBoundedFailure(t *testing.T) {
	root := t.TempDir()
	src := makeSrcDir(t, root, "sub")
	dst := filepath.Join(root, "final")
	h := occupyFileHandle(t, filepath.Join(src, "scope.json"))
	t.Cleanup(func() { _ = windows.CloseHandle(h) })
	start := time.Now()
	err := RenameAtomic(context.Background(), src, dst, RenameOptions{NoReplace: true})
	elapsed := time.Since(start)
	if !errors.Is(err, ErrTransientExhausted) {
		t.Fatalf("持续占用应有界失败于重试耗尽: %v", err)
	}
	if !IsTransientRenameErr(err) {
		t.Fatalf("耗尽错误应保留瞬态分类: %v", err)
	}
	if elapsed < 1500*time.Millisecond || elapsed > 6*time.Second {
		t.Fatalf("耗尽时序越界（应含满 1.75s 退避）: elapsed=%v", elapsed)
	}
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Fatalf("失败后目标不应产生: %v", err)
	}
	if _, err := os.Stat(src); err != nil {
		t.Fatalf("失败后源应原位: %v", err)
	}
}

// TestRealTargetExistsNoOverwrite 真实目标冲突：NoReplace 内核拒绝 + 不重试，目标内容
// 完好、源原位（重试不得把目标已存在误判为瞬态而覆盖）。
func TestRealTargetExistsNoOverwrite(t *testing.T) {
	root := t.TempDir()
	src := makeSrcDir(t, root, "sub")
	dst := filepath.Join(root, "final")
	if err := os.Mkdir(dst, 0o755); err != nil {
		t.Fatalf("建既有目标失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dst, "scope.json"), []byte("existing"), 0o644); err != nil {
		t.Fatalf("写目标标记失败: %v", err)
	}
	start := time.Now()
	err := RenameAtomic(context.Background(), src, dst, RenameOptions{NoReplace: true})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("目标已存在应失败")
	}
	if !IsTargetExistsErr(err) || IsTransientRenameErr(err) {
		t.Fatalf("目标占用分类不符: transient=%v exists=%v err=%v", IsTransientRenameErr(err), IsTargetExistsErr(err), err)
	}
	if errors.Is(err, ErrTransientExhausted) {
		t.Fatalf("目标冲突不得报重试耗尽: %v", err)
	}
	if elapsed >= 200*time.Millisecond {
		t.Fatalf("目标冲突应立即失败不重试: elapsed=%v", elapsed)
	}
	got, rerr := os.ReadFile(filepath.Join(dst, "scope.json"))
	if rerr != nil || string(got) != "existing" {
		t.Fatalf("既有目标内容被覆盖: got=%q err=%v", string(got), rerr)
	}
	if _, serr := os.Stat(src); serr != nil {
		t.Fatalf("源应原位: %v", serr)
	}
}

// TestReplaceModeKeepsOverwriteSemantic 非 NoReplace 保持 os.Rename 既有覆盖语义
// （提交点落位的同路径重下覆写），NoReplace 则保护既有文件目标。
func TestReplaceModeKeepsOverwriteSemantic(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "new.txt")
	dst := filepath.Join(root, "old.txt")
	if err := os.WriteFile(src, []byte("v2"), 0o644); err != nil {
		t.Fatalf("写源失败: %v", err)
	}
	if err := os.WriteFile(dst, []byte("v1"), 0o644); err != nil {
		t.Fatalf("写目标失败: %v", err)
	}
	if err := RenameAtomic(context.Background(), src, dst, RenameOptions{}); err != nil {
		t.Fatalf("覆盖模式应成功: %v", err)
	}
	got, _ := os.ReadFile(dst)
	if string(got) != "v2" {
		t.Fatalf("覆盖语义被改变: got=%q", string(got))
	}
	// 同场景换 NoReplace：既有文件目标受保护
	if err := os.WriteFile(src, []byte("v3"), 0o644); err != nil {
		t.Fatalf("重写源失败: %v", err)
	}
	if err := RenameAtomic(context.Background(), src, dst, RenameOptions{NoReplace: true}); !IsTargetExistsErr(err) {
		t.Fatalf("NoReplace 应拒绝既有文件目标: %v", err)
	}
	got, _ = os.ReadFile(dst)
	if string(got) != "v2" {
		t.Fatalf("NoReplace 下目标被覆盖: got=%q", string(got))
	}
}
