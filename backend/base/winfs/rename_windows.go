//go:build windows

// Windows 平台的单次改名与 errno 分类。
package winfs

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

// renameOnce 单次改名尝试：NoReplace 时走 MoveFileEx 不带 REPLACE_EXISTING——内核级不覆盖
// （目标已占用时同一次内核调用内拒绝，无「检查后移动」竞态窗口），错误携路径上下文保日志
// 可 grep 性；非 NoReplace 用 os.Rename（Windows 实现为 MOVEFILE_REPLACE_EXISTING），保持
// 提交点落位的既有覆盖语义（同路径重下覆写）。
func renameOnce(noReplace bool, oldPath, newPath string) error {
	if !noReplace {
		return os.Rename(oldPath, newPath)
	}
	from, err := windows.UTF16PtrFromString(oldPath)
	if err != nil {
		return fmt.Errorf("改名源路径转换失败(%s): %w", oldPath, err)
	}
	to, err := windows.UTF16PtrFromString(newPath)
	if err != nil {
		return fmt.Errorf("改名目标路径转换失败(%s): %w", newPath, err)
	}
	if err := windows.MoveFileEx(from, to, 0); err != nil {
		return fmt.Errorf("rename %s → %s: %w", oldPath, newPath, err)
	}
	return nil
}

// IsTransientRenameErr 瞬态占用类错误判定：ERROR_SHARING_VIOLATION（普通进程占用）与
// ERROR_ACCESS_DENIED（AV 过滤驱动扫描持句柄的常见文案，二者在「新建即改名」场景均按
// 可自愈瞬态处理，见包注释）。其余 errno（真 ACL 拒绝、路径不存在、跨卷等）不重试。
func IsTransientRenameErr(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_ACCESS_DENIED)
}

// IsTargetExistsErr 目标已存在判定（NoReplace 时 MoveFileEx 的占用拒绝，与 backup
// placement_windows.go 的 isTargetOccupiedErr 同款）：重试不得把它误判为瞬态。
func IsTargetExistsErr(err error) bool {
	return errors.Is(err, windows.ERROR_FILE_EXISTS) || errors.Is(err, windows.ERROR_ALREADY_EXISTS)
}
