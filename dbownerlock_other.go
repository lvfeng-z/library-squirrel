//go:build !windows

package main

// 库独占锁的非 Windows 实现：flock 对锁文件做排他文件锁。
// 锁按打开文件描述生效，随描述关闭与进程退出自动释放，崩溃无残留。

import (
	"errors"
	"os"
	"syscall"
)

// errLockHeldByOtherProcess 锁已被其他句柄/进程持有（非阻塞加锁立即失败）
var errLockHeldByOtherProcess = errors.New("库锁已被其他进程持有")

// lockFileExclusive 对文件句柄做非阻塞排他文件锁；已被持有时返回 errLockHeldByOtherProcess
func lockFileExclusive(f *os.File) error {
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return errLockHeldByOtherProcess
		}
		return err
	}
	return nil
}
