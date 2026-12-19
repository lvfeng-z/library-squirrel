//go:build windows

package persistentStore

// Windows 真实句柄占用下的落位链路集成测试：对暂存文件开不含 FILE_SHARE_DELETE 的句柄
// （模拟杀软/索引器扫描占用），验证 PlaceIngest 的瞬态重试等待（按时序解除→成功落位）与
// 持续占用的有界失败（既有文案锚 + 耗尽哨兵穿透、登记行保留语义不受影响）。
// 提交序列不可中断：重试等待不挂执行 ctx（Background），落位照常完成。

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	domain "github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/base/winfs"

	"golang.org/x/sys/windows"
)

// occupyStagedFile 对暂存文件开不含 FILE_SHARE_DELETE 的句柄（调用方负责关闭）。
func occupyStagedFile(t *testing.T, absPath string) windows.Handle {
	t.Helper()
	p, err := windows.UTF16PtrFromString(absPath)
	if err != nil {
		t.Fatalf("占用路径转换失败: %v", err)
	}
	h, err := windows.CreateFile(p, windows.GENERIC_READ, windows.FILE_SHARE_READ,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatalf("打开占用句柄失败(%s): %v", absPath, err)
	}
	return h
}

// TestPlaceIngestRealOccupyReleaseSucceeds 真实占用按时序解除：占用期内的重试等待后解除，
// 落位成功（验收矩阵第 1 项在落位链路的对应面）。
func TestPlaceIngestRealOccupyReleaseSucceeds(t *testing.T) {
	svc, workDir, _ := newIngestTxTestService(t)
	ctx := t.Context()

	ids, err := svc.PrepareIngest(ctx, []IngestItem{{
		FilePath: "store/work/a/occupied.bin", StagingPath: "staging/download/10/occupied.bin",
		AbortAction: domain.AbortActionReturnToStaging,
	}})
	if err != nil {
		t.Fatalf("登记失败: %v", err)
	}
	stagedAbs := filepath.Join(workDir, "staging", "download", "10", "occupied.bin")
	writeFileAt(t, workDir, "staging/download/10/occupied.bin", "occupied-content")

	h := occupyStagedFile(t, stagedAbs)
	go func() {
		time.Sleep(300 * time.Millisecond)
		_ = windows.CloseHandle(h)
	}()
	// 真实 helper 默认退避：attempt1(t≈0) 占用失败 → 250ms → attempt2 仍占用失败
	// → 500ms → attempt3(t≈750) 已解除 → 成功
	start := time.Now()
	if err := svc.PlaceIngest(ctx, ids); err != nil {
		t.Fatalf("占用解除后落位应成功: %v (elapsed=%v)", err, time.Since(start))
	}
	if elapsed := time.Since(start); elapsed < 250*time.Millisecond {
		t.Fatalf("未经历重试等待（占用句柄未生效?）: elapsed=%v", elapsed)
	}
	assertFileContent(t, workDir, "store/work/a/occupied.bin", "occupied-content")
	assertFileGone(t, workDir, "staging/download/10/occupied.bin")
}

// TestPlaceIngestRealOccupyExhaustedBounded 持续真实占用：重试预算内有界失败，既有文案锚
// 与耗尽哨兵穿透「暂存移入最终路径失败」包装；登记行保留（下次启动恢复收口语义与现状
// 一致——验收矩阵第 5 项）。
func TestPlaceIngestRealOccupyExhaustedBounded(t *testing.T) {
	svc, workDir, _ := newIngestTxTestService(t)
	ctx := t.Context()

	ids, err := svc.PrepareIngest(ctx, []IngestItem{{
		FilePath: "store/work/a/stuck.bin", StagingPath: "staging/download/11/stuck.bin",
		AbortAction: domain.AbortActionDiscard,
	}})
	if err != nil {
		t.Fatalf("登记失败: %v", err)
	}
	stagedAbs := filepath.Join(workDir, "staging", "download", "11", "stuck.bin")
	writeFileAt(t, workDir, "staging/download/11/stuck.bin", "stuck-content")

	h := occupyStagedFile(t, stagedAbs)
	t.Cleanup(func() { _ = windows.CloseHandle(h) })
	start := time.Now()
	err = svc.PlaceIngest(ctx, ids)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("持续占用应有界失败")
	}
	if !strings.Contains(err.Error(), "暂存移入最终路径失败") {
		t.Fatalf("失败应保持既有文案锚: %v", err)
	}
	if !errors.Is(err, winfs.ErrTransientExhausted) {
		t.Fatalf("耗尽哨兵应穿透包装链: %v", err)
	}
	if !winfs.IsTransientRenameErr(err) {
		t.Fatalf("占用类瞬态分类应保留: %v", err)
	}
	if elapsed < 1500*time.Millisecond || elapsed > 6*time.Second {
		t.Fatalf("耗尽时序越界（应含满 1.75s 退避）: elapsed=%v", elapsed)
	}
	// 登记行保留 + 暂存文件原位：启动恢复语义与现状一致
	if journalByFilePath(t, svc, "store/work/a/stuck.bin") == nil {
		t.Fatal("落位失败后登记行应保留")
	}
	assertFileContent(t, workDir, "staging/download/11/stuck.bin", "stuck-content")
}
