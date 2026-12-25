package main

import (
	"errors"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestWorkDirOwnerLockExclusive 库根独占锁的进程内互斥：首取成功、二取被拒（同库根的
// 第二次取得——锁按物理文件生效，与跨进程语义一致）、释放后可重取
func TestWorkDirOwnerLockExclusive(t *testing.T) {
	dir := t.TempDir()

	first, err := AcquireWorkDirOwnerLock(dir)
	if err != nil {
		t.Fatalf("首取库根独占锁应成功，得到 %v", err)
	}
	second, err := AcquireWorkDirOwnerLock(dir)
	if !errors.Is(err, errWorkDirOwnedByAnotherInstance) {
		t.Fatalf("二取库根独占锁应被拒绝（同库根已持有），得到 %v", err)
	}
	if second != nil {
		second.release()
		t.Fatalf("被拒绝的加锁不应返回句柄")
	}

	first.release()
	third, err := AcquireWorkDirOwnerLock(dir)
	if err != nil {
		t.Fatalf("释放后重取应成功，得到 %v", err)
	}
	third.release()
}

// TestWorkDirOwnerLockSpellingVariantsConverge 同一库根的不同书写形态（尾部分隔符、
// Windows 大小写）收敛到同一把锁：锁文件固定于库根内，同指目录天然同锁
func TestWorkDirOwnerLockSpellingVariantsConverge(t *testing.T) {
	dir := t.TempDir()
	variant := dir + string(filepath.Separator) // 尾部分隔符形态（各平台同指）
	if runtime.GOOS == "windows" {
		variant = strings.ToUpper(variant) // 大小写变体（NTFS 大小写不敏感同指）
	}

	first, err := AcquireWorkDirOwnerLock(dir)
	if err != nil {
		t.Fatalf("首取库根独占锁应成功，得到 %v", err)
	}
	defer first.release()

	second, err := AcquireWorkDirOwnerLock(variant)
	if !errors.Is(err, errWorkDirOwnedByAnotherInstance) {
		t.Fatalf("同库根变体书写形态的加锁应被拒绝，得到 %v", err)
	}
	if second != nil {
		second.release()
	}
}

// TestWorkDirOwnerLockDistinctDirs 不同库根互不排斥：各自加锁均成功
func TestWorkDirOwnerLockDistinctDirs(t *testing.T) {
	first, err := AcquireWorkDirOwnerLock(t.TempDir())
	if err != nil {
		t.Fatalf("第一个库根加锁应成功，得到 %v", err)
	}
	defer first.release()
	second, err := AcquireWorkDirOwnerLock(t.TempDir())
	if err != nil {
		t.Fatalf("第二个库根加锁应成功，得到 %v", err)
	}
	second.release()
}

// TestWorkDirOwnerLockEmptyDir 空库根拒绝加锁
func TestWorkDirOwnerLockEmptyDir(t *testing.T) {
	if _, err := AcquireWorkDirOwnerLock(""); err == nil {
		t.Fatal("空库根加锁应报错")
	}
}

// TestSameWorkDirPath 同指判定：分隔符/尾斜杠/大小写（Windows）变体同指；不同目录异指
func TestSameWorkDirPath(t *testing.T) {
	if !sameWorkDirPath(`E:\Lib\Root`, `E:/Lib/Root/`) {
		t.Fatal("分隔符/尾斜杠变体应同指")
	}
	if !sameWorkDirPath("", "") {
		t.Fatal("双空串（同未配置态）应同指")
	}
	if sameWorkDirPath("", `E:\Lib`) || sameWorkDirPath(`E:\Lib`, "") {
		t.Fatal("空与非空不应同指")
	}
	if sameWorkDirPath(`E:\Lib`, `E:\Lib2`) {
		t.Fatal("不同目录不应同指")
	}
}
