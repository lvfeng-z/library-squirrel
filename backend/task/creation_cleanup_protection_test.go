package task

// 创建清理链暂存回收的下载提交保护：受保护任务暂存保留、其他任务正常清理；保护范围不确定
// 时全部暂缓。

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

type fakeTaskCommitProtection struct {
	protected map[int64]bool
	global    bool
}

func (f fakeTaskCommitProtection) CheckExecutionAllowed(ctx context.Context, taskID int64) error {
	if f.global {
		return os.ErrInvalid
	}
	return nil
}
func (f fakeTaskCommitProtection) TaskProtected(taskID int64) bool { return f.protected[taskID] }
func (f fakeTaskCommitProtection) GloballyBlocked() bool           { return f.global }

func seedTaskStagingFile(t *testing.T, workDir string, taskID int64) (string, string) {
	t.Helper()
	dir := DownloadStagingPath(workDir, taskID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("创建暂存目录失败: %v", err)
	}
	file := filepath.Join(dir, "image_000.png")
	if err := os.WriteFile(file, []byte("keep"), 0o644); err != nil {
		t.Fatalf("写入暂存文件失败: %v", err)
	}
	return dir, file
}

func TestCreationCleanupStagingSkipsProtectedTasks(t *testing.T) {
	workDir := t.TempDir()
	protectedDir, protectedFile := seedTaskStagingFile(t, workDir, 601)
	normalDir, _ := seedTaskStagingFile(t, workDir, 602)
	svc := &Service{workDirGetter: func() string { return workDir },
		commitProtection: fakeTaskCommitProtection{protected: map[int64]bool{601: true}}}

	svc.cleanupStagingAfterCommit([]int64{601, 602})

	if _, err := os.Stat(protectedFile); err != nil {
		t.Fatalf("受保护任务的暂存文件应保留: %v", err)
	}
	if _, err := os.Stat(normalDir); !os.IsNotExist(err) {
		t.Fatalf("无关任务暂存应正常清理: %v", err)
	}

	// 保护范围不确定：整轮暂缓（normal2 也保留）
	normal2Dir, normal2File := seedTaskStagingFile(t, workDir, 603)
	svc.commitProtection = fakeTaskCommitProtection{global: true}
	svc.cleanupStagingAfterCommit([]int64{603})
	if _, err := os.Stat(normal2File); err != nil {
		t.Fatalf("全局保护时暂存应全部保留: %v", err)
	}
	_ = normal2Dir
	_ = protectedDir
}
