package main

import (
	"errors"
	"path/filepath"
	"testing"
)

// TestDbOwnerLockExclusive 同库独占锁的进程内互斥：首取成功、二取被拒（含同进程的第二
// 句柄——锁按文件对象生效，与跨进程语义一致）、释放后可重取。
func TestDbOwnerLockExclusive(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "database", "database.db")

	first, err := AcquireDbOwnerLock(dbPath)
	if err != nil {
		t.Fatalf("首取独占锁应成功，得到 %v", err)
	}
	second, err := AcquireDbOwnerLock(dbPath)
	if !errors.Is(err, errDataDirOwnedByAnotherInstance) {
		t.Fatalf("二取独占锁应被拒绝（同库已持有），得到 %v", err)
	}
	if second != nil {
		second.release()
		t.Fatalf("被拒绝的加锁不应返回句柄")
	}

	first.release()
	third, err := AcquireDbOwnerLock(dbPath)
	if err != nil {
		t.Fatalf("释放后重取应成功，得到 %v", err)
	}
	third.release()
}

// TestDbOwnerLockNormalizesPath 同一数据目录的不同路径书写形态（冗余段、目录大小写）收敛
// 到同一把锁：后到书写形态的加锁同样被拒。
func TestDbOwnerLockNormalizesPath(t *testing.T) {
	dir := t.TempDir()
	firstPath := filepath.Join(dir, "database", "database.db")
	secondPath := filepath.Join(dir, "database", ".", "database.db")

	first, err := AcquireDbOwnerLock(firstPath)
	if err != nil {
		t.Fatalf("首取独占锁应成功，得到 %v", err)
	}
	defer first.release()

	second, err := AcquireDbOwnerLock(secondPath)
	if !errors.Is(err, errDataDirOwnedByAnotherInstance) {
		t.Fatalf("冗余段书写形态的同库加锁应被拒绝，得到 %v", err)
	}
	if second != nil {
		second.release()
	}
}

// TestDbOwnerLockDistinctDirs 不同数据目录互不排斥：各自加锁均成功（多库多开的并存语义）。
func TestDbOwnerLockDistinctDirs(t *testing.T) {
	first, err := AcquireDbOwnerLock(filepath.Join(t.TempDir(), "database", "database.db"))
	if err != nil {
		t.Fatalf("第一个数据目录加锁应成功，得到 %v", err)
	}
	defer first.release()
	second, err := AcquireDbOwnerLock(filepath.Join(t.TempDir(), "database", "database.db"))
	if err != nil {
		t.Fatalf("第二个数据目录加锁应成功，得到 %v", err)
	}
	second.release()
}
