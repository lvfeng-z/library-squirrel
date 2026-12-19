//go:build !windows

// 非 Windows 平台直通：句柄占用型瞬态为 Windows 特有暴露面，本平台不做内核级不覆盖与
// 瞬态重试，行为与修复前完全一致。
package winfs

import "os"

// renameOnce 单次改名尝试：直通 os.Rename（POSIX rename(2) 语义，目标存在即替换）。
func renameOnce(noReplace bool, oldPath, newPath string) error {
	return os.Rename(oldPath, newPath)
}

// IsTransientRenameErr 非 Windows 无瞬态占用分类：任何失败都不重试（有界=单次）。
func IsTransientRenameErr(err error) bool {
	return false
}

// IsTargetExistsErr 非 Windows 无 errno 目标占用分类（os.Rename 直接替换目标）。
func IsTargetExistsErr(err error) bool {
	return false
}
