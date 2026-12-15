package main

// 库独占锁的 Windows 实现：LockFileEx 对锁文件首字节做排他字节范围锁。
// 字节范围锁按文件对象生效——同进程的两个独立句柄同样互斥，成败判定与跨进程一致；
// 锁随句柄关闭与进程退出自动释放，崩溃无残留。

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// errLockHeldByOtherProcess 锁已被其他句柄/进程持有（非阻塞加锁立即失败）
var errLockHeldByOtherProcess = errors.New("库锁已被其他进程持有")

// lockFileExclusive 对文件句柄做非阻塞排他字节范围锁；已被持有时返回 errLockHeldByOtherProcess
func lockFileExclusive(f *os.File) error {
	ol := &windows.Overlapped{}
	if err := windows.LockFileEx(windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, ol); err != nil {
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return errLockHeldByOtherProcess
		}
		return err
	}
	return nil
}
