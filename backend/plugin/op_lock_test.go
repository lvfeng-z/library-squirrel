package plugin

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// waitOpResult 等待协程结果，超过保护时限报错（测试基建的保护窗，不参与时序判定——
// 断言全部由信号握手与终态检查承载）
func waitOpResult(t *testing.T, ch <-chan error, what string) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(30 * time.Second):
		t.Fatalf("等待%s超时（操作未到达预期状态）", what)
		return nil
	}
}

// waitOpSignal 等待信号到达，超过保护时报错（语义同 waitOpResult，供无载荷信号握手）
func waitOpSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(30 * time.Second):
		t.Fatalf("等待%s超时（操作未到达预期状态）", what)
	}
}

// TestOpTableSamePluginSecondAcquireRejected 同插件互斥：首个占位在场时第二次取立即被拒，
// 错误可用 errors.Is 判定且文案为「该插件正在{操作名}，请等{操作名}完成后再试」
func TestOpTableSamePluginSecondAcquireRejected(t *testing.T) {
	table := newOpLockTable()
	const pid = "com.test.plugin"

	if err := table.acquire(pid, opNameUpgrade); err != nil {
		t.Fatalf("首个占位应取得成功: %v", err)
	}
	err := table.acquire(pid, opNameUninstall)
	if !errors.Is(err, ErrPluginOperationInProgress) {
		t.Fatalf("同插件第二次取应返回 ErrPluginOperationInProgress, got %v", err)
	}
	if !strings.Contains(err.Error(), "该插件正在"+opNameUpgrade+"，请等"+opNameUpgrade+"完成后再试") {
		t.Fatalf("拒绝文案应含进行中的操作名与完整提示句, got %q", err.Error())
	}
}

// TestOpTableDifferentPluginsIndependent 异插件不互斥：一个插件的占位不拦另一个插件取占位
func TestOpTableDifferentPluginsIndependent(t *testing.T) {
	table := newOpLockTable()

	if err := table.acquire("com.test.plugin", opNameUpgrade); err != nil {
		t.Fatalf("首插件取占位应成功: %v", err)
	}
	if err := table.acquire("com.test.other", opNameUninstall); err != nil {
		t.Fatalf("另一插件取占位不应被拒: %v", err)
	}
}

// TestOpTableReleaseAllowsReacquire 释放后可再取：同名释放清占位、随后同插件可再取；
// 串名释放不清在场的占位
func TestOpTableReleaseAllowsReacquire(t *testing.T) {
	table := newOpLockTable()
	const pid = "com.test.plugin"

	if err := table.acquire(pid, opNameUpgrade); err != nil {
		t.Fatalf("首个占位应取得成功: %v", err)
	}
	table.release(pid, opNameUpgrade)
	if err := table.acquire(pid, opNameUninstall); err != nil {
		t.Fatalf("释放后应可再取占位: %v", err)
	}

	// 串名释放不生效：占位仍在场，同插件再取仍被拒
	table.release(pid, opNameUpgrade)
	if err := table.acquire(pid, opNameRepair); !errors.Is(err, ErrPluginOperationInProgress) {
		t.Fatalf("串名释放不应清除占位, got %v", err)
	}
}

// TestOpTableWaitIdle 等表清空：空表立即返回成功；占位在场时等待至释放返回成功；
// 等待期上下文结束返回错误并携带仍在进行的操作名
func TestOpTableWaitIdle(t *testing.T) {
	table := newOpLockTable()
	ctx := context.Background()

	// 空表立即成功
	if err := table.waitIdle(ctx); err != nil {
		t.Fatalf("空表 waitIdle 应立即成功: %v", err)
	}

	// 占位在场 + 已结束的上下文：立即返回携带操作名的错误
	if err := table.acquire("com.test.plugin", opNameUpgrade); err != nil {
		t.Fatalf("取占位应成功: %v", err)
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	aborted := make(chan error, 1)
	go func() { aborted <- table.waitIdle(cancelCtx) }()
	err := waitOpResult(t, aborted, "waitIdle 超时错误返回")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("上下文结束应返回可判定的错误, got %v", err)
	}
	if !strings.Contains(err.Error(), opNameUpgrade) {
		t.Fatalf("超时错误应携带仍在进行的操作名, got %q", err.Error())
	}

	// 占位在场时等待：释放后返回成功
	waiting := make(chan error, 1)
	go func() { waiting <- table.waitIdle(ctx) }()
	table.release("com.test.plugin", opNameUpgrade)
	if err := waitOpResult(t, waiting, "waitIdle 空闲返回"); err != nil {
		t.Fatalf("占位释放后 waitIdle 应返回成功: %v", err)
	}
}
