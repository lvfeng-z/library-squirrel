package winfs

// 平台无关的重试编排单测：注入 attempt（单次改名）与 wait（退避等待）断言重试次数、
// 退避序列与让位语义。瞬态 errno 序列注入与真实句柄占用测试在 rename_windows_test.go
// （errno 分类为平台事实，注入序列需构造真 errno）。

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// TestDefaultBackoffContract 默认退避契约：3 次重试 250/500/1000ms（总增时延 ≤1.75s）。
func TestDefaultBackoffContract(t *testing.T) {
	want := []time.Duration{250 * time.Millisecond, 500 * time.Millisecond, 1000 * time.Millisecond}
	if len(defaultTransientBackoff) != len(want) {
		t.Fatalf("默认退避拍数不符: got %d want %d", len(defaultTransientBackoff), len(want))
	}
	for i, d := range want {
		if defaultTransientBackoff[i] != d {
			t.Fatalf("退避[%d]不符: got %v want %v", i, defaultTransientBackoff[i], d)
		}
	}
}

// TestFirstAttemptSuccessZeroWaits 首试成功零等待：不因可能的重试而引入额外开销。
func TestFirstAttemptSuccessZeroWaits(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "a")
	dst := filepath.Join(root, "b")
	waits := make([]time.Duration, 0, 4)
	attempt := func(bool, string, string) error { return nil }
	wait := func(context.Context, time.Duration) error { waits = append(waits, 0); return nil }
	if err := renameWithRetry(t.Context(), src, dst, RenameOptions{}, attempt, wait); err != nil {
		t.Fatalf("首试成功应无错: %v", err)
	}
	if len(waits) != 0 {
		t.Fatalf("成功路径不应有退避等待, waits=%v", waits)
	}
}

// TestNonTransientFailsImmediately 不可重试错误单次有界失败：不等待、不重试、原样透传
// （不包 ErrTransientExhausted，分类语义不被重试包装吞掉）。
func TestNonTransientFailsImmediately(t *testing.T) {
	sentinel := errors.New("真权限拒绝")
	calls := 0
	attempt := func(bool, string, string) error {
		calls++
		return sentinel
	}
	wait := func(context.Context, time.Duration) error {
		t.Fatal("不可重试错误不应进入退避等待")
		return nil
	}
	err := renameWithRetry(t.Context(), "a", "b", RenameOptions{}, attempt, wait)
	if !errors.Is(err, sentinel) {
		t.Fatalf("错误应原样透传(可 errors.Is), got %v", err)
	}
	if errors.Is(err, ErrTransientExhausted) {
		t.Fatalf("不可重试失败不应包重试耗尽哨兵: %v", err)
	}
	if calls != 1 {
		t.Fatalf("不可重试错误不应重试, calls=%d", calls)
	}
}
