package plugin

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// 本文件覆盖关窗等待（方案第五节）：Service.WaitOperationsIdle 等全部插件改动操作完成
// （操作占位表清空）。停点复用 lifecycle_interleave_test.go 的可阻塞备份替身——升级停在
// 安装核心两次写库之间即操作占位在场；全程信号握手推进，不用 sleeps 猜时序。

// TestWaitOperationsIdleWaitsForOperationsToFinish 有操作进行中发起关窗等待、操作完成后
// 返回：空表立即返回成功；升级完成后（占位释放、表清空）等待返回成功
func TestWaitOperationsIdleWaitsForOperationsToFinish(t *testing.T) {
	const pid = "com.shutdown.wait.finish"
	ctx := context.Background()
	zipPath := writePluginZip(t, availableManifest(pid, "new-build"))
	svc, _, backup := newInterleaveService(t, pid, zipPath)

	// 空表立即成功
	if err := svc.WaitOperationsIdle(ctx); err != nil {
		t.Fatalf("无操作进行中关窗等待应立即成功: %v", err)
	}

	// 升级停在安装核心两次写库之间（操作占位在场）
	done := make(chan error, 1)
	go func() {
		_, _, err := svc.ApplyPendingUpgrade(ctx, pid)
		done <- err
	}()
	waitOpSignal(t, backup.entered, "升级进入备份创建")

	// 关窗等待在操作完成前发起：升级完成后（表清空唤醒等待方）返回成功
	idle := make(chan error, 1)
	go func() { idle <- svc.WaitOperationsIdle(ctx) }()
	close(backup.release)
	if err := waitOpResult(t, done, "升级完成"); err != nil {
		t.Fatalf("升级应成功完成: %v", err)
	}
	if err := waitOpResult(t, idle, "关窗等待返回"); err != nil {
		t.Fatalf("操作完成后关窗等待应返回成功: %v", err)
	}
}

// TestWaitOperationsIdleTimeoutCarriesOperationName 操作进行中等待超时：返回可判定错误且
// 携带仍在进行的操作名（表未清空前等待不得返回成功——超时命中即阻塞成立的证据）
func TestWaitOperationsIdleTimeoutCarriesOperationName(t *testing.T) {
	const pid = "com.shutdown.wait.timeout"
	ctx := context.Background()
	zipPath := writePluginZip(t, availableManifest(pid, "new-build"))
	svc, _, backup := newInterleaveService(t, pid, zipPath)

	done := make(chan error, 1)
	go func() {
		_, _, err := svc.ApplyPendingUpgrade(ctx, pid)
		done <- err
	}()
	waitOpSignal(t, backup.entered, "升级进入备份创建")

	deadlineCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	err := svc.WaitOperationsIdle(deadlineCtx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("操作进行中等待超时应返回可判定错误, got %v", err)
	}
	if !strings.Contains(err.Error(), opNameUpgrade) {
		t.Fatalf("超时错误应携带仍在进行的操作名「升级」, got %q", err.Error())
	}

	// 收尾：放行升级、等操作退出，避免协程泄漏
	close(backup.release)
	if err := waitOpResult(t, done, "升级完成"); err != nil {
		t.Fatalf("升级应成功完成: %v", err)
	}
}
