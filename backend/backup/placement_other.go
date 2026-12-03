//go:build !windows

package backup

import (
	"errors"
	"os"
	"syscall"
)

// moveNoReplace 非 Windows 禁止覆盖移动：先以 link（内核原子检查占用，目标已存在即
// EEXIST）在目标名建立同一文件的第二个名字，成功后摘除源名。两步之间进程崩溃时文件
// 同时存在于两个名字（同一 inode），恢复状态机按「源在且目标身份一致」收口为摘除源名。
// 跨文件系统 link 报 EXDEV，由落位编排转跨卷复制流
func moveNoReplace(oldPath, newPath string) error {
	if err := os.Link(oldPath, newPath); err != nil {
		return err
	}
	return os.Remove(oldPath)
}

// isTargetOccupiedErr 目标已占用（link 的存在性拒绝）
func isTargetOccupiedErr(err error) bool {
	return errors.Is(err, os.ErrExist)
}

// isCrossVolumeErr 跨文件系统（link 无法跨卷建立名字）
func isCrossVolumeErr(err error) bool {
	return errors.Is(err, syscall.EXDEV)
}
