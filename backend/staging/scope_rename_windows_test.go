//go:build windows

package staging

// Windows 真实句柄占用 × 真实 winfs 重试链的定名集成测试：占用句柄开在临时作用域目录内的
// scope.json 上（模拟杀软/索引器对新目录内新建文件的扫描占用——17 例瞬态失败的机理本体），
// 定名缝委托真实 winfs.RenameAtomic（默认实现同款参数），验证重试等待、取消让位、耗尽上抛
// 与临时目录清理契约在真机内核行为下的端到端形态。

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/library-squirrel/backend/base/winfs"

	"golang.org/x/sys/windows"
)

// occupyScopeDesc 在定名缝内对临时目录的 scope.json 开不含 FILE_SHARE_DELETE 的句柄，
// 返回句柄（调用方负责按时序关闭）。
func occupyScopeDesc(t *testing.T, tempDir string) windows.Handle {
	t.Helper()
	p, err := windows.UTF16PtrFromString(filepath.Join(tempDir, scopeDescFileName))
	if err != nil {
		t.Fatalf("占用路径转换失败: %v", err)
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ, windows.FILE_SHARE_READ,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatalf("打开占用句柄失败: %v", err)
	}
	return h
}

// TestCreateScopeRealOccupyReleaseSucceeds 真实占用按时序解除：占用期内的重试等待后解除，
// 定名成功落位、描述在位、无临时残留（验收矩阵第 1 项）。
func TestCreateScopeRealOccupyReleaseSucceeds(t *testing.T) {
	workDir := t.TempDir()
	withRenameScopeDir(t, func(ctx context.Context, tempDir, finalDir string) error {
		h := occupyScopeDesc(t, tempDir)
		go func() {
			time.Sleep(300 * time.Millisecond)
			_ = windows.CloseHandle(h)
		}()
		// 真实 helper：attempt1(t≈0) 占用失败 → 退避 250ms → attempt2(t≈250) 仍占用失败
		// → 退避 500ms → attempt3(t≈750) 已解除 → 成功
		return winfs.RenameAtomic(ctx, tempDir, finalDir, winfs.RenameOptions{NoReplace: true})
	})
	start := time.Now()
	dir, err := CreateScope(context.Background(), workDir, OwnerDownload, "88", "files")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("占用解除后创建应成功: %v (elapsed=%v)", err, elapsed)
	}
	if elapsed < 250*time.Millisecond {
		t.Fatalf("未经历重试等待（占用句柄未生效?）: elapsed=%v", elapsed)
	}
	if _, err := readScopeDescription(dir); err != nil {
		t.Fatalf("落位后描述应在位: %v", err)
	}
	assertNoTempResidue(t, workDir, OwnerDownload)
}

// TestCreateScopeRealOccupyExhaustedBounded 持续真实占用：经真实 helper（短退避注入）有界
// 失败，既有文案锚与重试耗尽哨兵穿透「作用域目录定名失败」包装，临时目录清理契约保持
// （验收矩阵第 2、5 项）。
func TestCreateScopeRealOccupyExhaustedBounded(t *testing.T) {
	workDir := t.TempDir()
	withRenameScopeDir(t, func(ctx context.Context, tempDir, finalDir string) error {
		h := occupyScopeDesc(t, tempDir)
		t.Cleanup(func() { _ = windows.CloseHandle(h) })
		// 真实 helper + 短退避注入：占用覆盖全部 4 次尝试后耗尽（helper 返回后再释放，
		// 让 scope.go 的临时目录清理契约可在无外部占用下验证）
		err := winfs.RenameAtomic(ctx, tempDir, finalDir,
			winfs.RenameOptions{NoReplace: true, Backoff: []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}})
		_ = windows.CloseHandle(h)
		return err
	})
	_, err := CreateScope(context.Background(), workDir, OwnerDownload, "89", "files")
	if err == nil {
		t.Fatal("持续占用应有界失败")
	}
	if !strings.Contains(err.Error(), "作用域目录定名失败") {
		t.Fatalf("失败应保持既有文案锚: %v", err)
	}
	if !errors.Is(err, winfs.ErrTransientExhausted) {
		t.Fatalf("耗尽哨兵应穿透包装链: %v", err)
	}
	if !winfs.IsTransientRenameErr(err) {
		t.Fatalf("占用类瞬态分类应保留: %v", err)
	}
	if pathExists(t, filepath.Join(workDir, "staging", "download", "89")) {
		t.Fatal("失败后正式目录不应产生")
	}
	assertNoTempResidue(t, workDir, OwnerDownload)
}

// TestCreateScopeRealCancelDuringBackoff 取消及时性（真机链）：重试退避等待中 ctx 取消
// 立即让位（等待时长被截断，返回延迟有界），context.Canceled 可辨，临时目录照常回收
// （验收矩阵第 3 项）。
func TestCreateScopeRealCancelDuringBackoff(t *testing.T) {
	workDir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	withRenameScopeDir(t, func(callCtx context.Context, tempDir, finalDir string) error {
		h := occupyScopeDesc(t, tempDir)
		t.Cleanup(func() { _ = windows.CloseHandle(h) })
		go func() {
			time.Sleep(100 * time.Millisecond)
			cancel()
		}()
		// 真实 helper + 默认退避：attempt1 失败 → 250ms 等待中被 100ms 时的取消截断；
		// 让位返回后即释放占用，scope.go 的清理契约可在无外部占用下验证
		err := winfs.RenameAtomic(callCtx, tempDir, finalDir, winfs.RenameOptions{NoReplace: true})
		_ = windows.CloseHandle(h)
		return err
	})
	start := time.Now()
	_, err := CreateScope(ctx, workDir, OwnerDownload, "90", "files")
	elapsed := time.Since(start)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("取消应可辨: %v", err)
	}
	if elapsed >= 1200*time.Millisecond {
		t.Fatalf("取消未及时让位（满拍退避未被截断）: elapsed=%v", elapsed)
	}
	assertNoTempResidue(t, workDir, OwnerDownload)
}

// TestRenameScopeDirDefaultNoReplaceLock 默认定名缝的内核级不覆盖锁：既有目标目录在位时
// 返回目标占用分类（ERROR_ALREADY_EXISTS 系），而非覆盖语义下的 ACCESS_DENIED——若有人
// 拿掉 NoReplace（回退 REPLACE_EXISTING），本用例失败（验收矩阵第 4 项）。
func TestRenameScopeDirDefaultNoReplaceLock(t *testing.T) {
	root := t.TempDir()
	src := mkdirAllT(t, root, "sub")
	dst := mkdirAllT(t, root, "final")
	err := renameScopeDir(context.Background(), src, dst)
	if err == nil {
		t.Fatal("既有目标应拒绝")
	}
	if !winfs.IsTargetExistsErr(err) {
		t.Fatalf("期望内核不覆盖的目标占用分类（NoReplace 被拿掉?）: %v", err)
	}
	if winfs.IsTransientRenameErr(err) {
		t.Fatalf("目标占用不得被判为瞬态: %v", err)
	}
}
