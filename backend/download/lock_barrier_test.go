package download

// 阶段6补验等锁屏障钩子测试（修订 R2）：函数级直测（临时锁集合持有 + 屏障等待语义——
// 不必起完整应用）与子进程自测（真实进程、真实环境变量门控：屏障出现前持锁等待、出现后
// 继续退出）；未设置 LIBSQ_TEST_LOCK_BARRIER 时零行为差异（立即返回，无副作用）

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/library-squirrel/backend/base/logger"
	"github.com/library-squirrel/backend/resourceMutation"
)

// lockBarrierTestChildEnv 子进程自测标记（与屏障开关分离——父进程自身不得设置屏障开关）
const lockBarrierTestChildEnv = "LIBSQ_TEST_LOCK_BARRIER_CHILD"

// lockBarrierTestReadyEnv 子进程等待标记文件路径（子进程进入屏障等待前落盘，父进程见到
// 该文件才创建屏障——确定性交错，不猜时序）
const lockBarrierTestReadyEnv = "LIBSQ_TEST_LOCK_BARRIER_READY"

// TestLockBarrierUnsetZeroBehavior 未设置屏障开关：调用立即返回（零行为差异）
func TestLockBarrierUnsetZeroBehavior(t *testing.T) {
	t.Setenv(lockBarrierEnvVar, "")
	start := time.Now()
	waitLockBarrierForCommitWindowTest()
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("未设置屏障开关时应立即返回，实际耗时 %v", elapsed)
	}
}

// TestLockBarrierWaitsUntilBarrierAppears 屏障文件缺席时持续等待，文件出现后继续返回
// （等待时长下限证明阻塞发生过、上限证明信号到达即收口）
func TestLockBarrierWaitsUntilBarrierAppears(t *testing.T) {
	barrier := filepath.Join(t.TempDir(), "barrier")
	t.Setenv(lockBarrierEnvVar, barrier)
	go func() {
		time.Sleep(400 * time.Millisecond)
		if err := os.WriteFile(barrier, []byte("go"), 0o644); err != nil {
			t.Errorf("创建屏障文件失败: %v", err)
		}
	}()
	start := time.Now()
	waitLockBarrierForCommitWindowTest()
	elapsed := time.Since(start)
	if elapsed < 300*time.Millisecond {
		t.Fatalf("屏障文件出现前应保持等待，实际仅 %v 即返回", elapsed)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("屏障文件出现后应及时继续，实际等待 %v", elapsed)
	}
}

// TestLockBarrierTimeoutCapContinues 超时长上限保护：屏障一直缺席时到点返回 false（仅保护
// 测试退出，不悬挂——生产入口固定 200ms/10min，此处以小参数直接调用参数化形态验证语义）
func TestLockBarrierTimeoutCapContinues(t *testing.T) {
	barrier := filepath.Join(t.TempDir(), "never-appears")
	start := time.Now()
	if waitLockBarrierFile(barrier, 50*time.Millisecond, 300*time.Millisecond) {
		t.Fatalf("屏障文件始终缺席时不应报告观察到屏障")
	}
	if elapsed := time.Since(start); elapsed < 250*time.Millisecond || elapsed > 5*time.Second {
		t.Fatalf("超时返回时点应在 300ms 上限附近，实际 %v", elapsed)
	}
}

// TestLockBarrierHoldsLocksWhileWaiting 持锁段语义：调用方持有临时锁集合（作品键+文件键，
// 模拟提交窗完整锁集合）进入屏障等待——等待期间同键集不可被他人取得（锁连续在持），屏障
// 出现后钩子返回、释放后同键集可再取得（无泄漏）
func TestLockBarrierHoldsLocksWhileWaiting(t *testing.T) {
	m := resourceMutation.NewMutex()
	workDir := t.TempDir()
	keys := resourceMutation.NormalizeKeys([]string{
		resourceMutation.WorkLockKey("site-x", "work-1"),
		resourceMutation.FileLockKey(workDir, "store/work/a.mp4"),
	})
	guard, err := m.Acquire(context.Background(), keys...)
	if err != nil {
		t.Fatalf("取得临时锁集合失败: %v", err)
	}
	defer guard.Release()

	barrier := filepath.Join(t.TempDir(), "barrier")
	t.Setenv(lockBarrierEnvVar, barrier)
	done := make(chan struct{})
	go func() {
		waitLockBarrierForCommitWindowTest()
		close(done)
	}()

	// 屏障缺席稳定窗口：钩子应仍在等待，锁集合连续被持有
	time.Sleep(500 * time.Millisecond)
	select {
	case <-done:
		t.Fatalf("屏障文件缺席时钩子不应返回")
	default:
	}
	if _, ok := m.TryAcquire(keys...); ok {
		t.Fatalf("屏障等待期间锁集合应仍被持有（同键 TryAcquire 不应成功）")
	}
	// 屏障出现：钩子继续返回
	if err := os.WriteFile(barrier, []byte("go"), 0o644); err != nil {
		t.Fatalf("创建屏障文件失败: %v", err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("屏障出现后钩子应继续返回")
	}
	guard.Release()
	g2, ok := m.TryAcquire(keys...)
	if !ok {
		t.Fatalf("锁释放后同键集应可再取得（无泄漏）")
	}
	g2.Release()
}

// TestLockBarrierSubprocessWaitsAndContinues 子进程自测（真实进程、真实环境变量门控）：
// 子进程设置屏障开关后进入屏障等待（等待标记落盘后阻塞），父进程核实屏障缺席→创建屏障
// 文件→子进程继续并正常退出（退出码 0）
func TestLockBarrierSubprocessWaitsAndContinues(t *testing.T) {
	switch os.Getenv(lockBarrierTestChildEnv) {
	case "1":
		// 子进程模式：屏障开关与等待标记路径已由父进程经 cmd.Env 设置，屏障文件尚不存在
		logger.Log = zap.NewNop().Sugar()
		ready := os.Getenv(lockBarrierTestReadyEnv)
		if ready == "" {
			t.Fatalf("缺少等待标记路径")
		}
		if os.Getenv(lockBarrierEnvVar) == "" {
			t.Fatalf("缺少屏障开关")
		}
		if err := os.WriteFile(ready, []byte("waiting"), 0o644); err != nil {
			t.Fatalf("落等待标记失败: %v", err)
		}
		waitLockBarrierForCommitWindowTest()
		return // 正常返回=继续语义成立（父进程断言退出码 0）
	case "":
	default:
		t.Fatalf("未知子进程标记: %q", os.Getenv(lockBarrierTestChildEnv))
	}

	dir := t.TempDir()
	barrier := filepath.Join(dir, "barrier")
	ready := filepath.Join(dir, "ready")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLockBarrierSubprocessWaitsAndContinues$", "-test.count=1")
	cmd.Env = append(os.Environ(),
		lockBarrierTestChildEnv+"=1",
		lockBarrierTestReadyEnv+"="+ready,
		lockBarrierEnvVar+"="+barrier,
	)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动子进程失败: %v", err)
	}
	// 等子进程进入屏障等待（确定性交错：见到等待标记才继续）
	readyDeadline := time.Now().Add(15 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(readyDeadline) {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatalf("子进程未在期限内进入屏障等待（output=%s）", buf.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	// 子进程已阻塞于屏障：核实屏障文件确实缺席（子进程未误判继续）
	if _, err := os.Stat(barrier); !os.IsNotExist(err) {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("屏障文件应缺席（子进程已在等待），err=%v", err)
	}
	if err := os.WriteFile(barrier, []byte("go"), 0o644); err != nil {
		t.Fatalf("创建屏障文件失败: %v", err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("屏障出现后子进程应正常继续退出，err=%v output=%s", err, buf.String())
	}
}
