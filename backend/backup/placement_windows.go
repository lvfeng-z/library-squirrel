//go:build windows

package backup

import (
	"errors"
	"fmt"

	"golang.org/x/sys/windows"
)

// moveNoReplace Windows 禁止覆盖移动：MoveFileEx 不带 MOVEFILE_REPLACE_EXISTING，
// 目标已占用时内核直接拒绝（同一内核调用内完成「检查占用 + 移动」，无检查后移动的竞态窗口），
// 跨卷时报 ERROR_NOT_SAME_DEVICE，由落位编排转跨卷复制流。WRITE_THROUGH 要求移动元数据落盘
func moveNoReplace(oldPath, newPath string) error {
	from, err := windows.UTF16PtrFromString(oldPath)
	if err != nil {
		return fmt.Errorf("移动源路径转换失败: %w", err)
	}
	to, err := windows.UTF16PtrFromString(newPath)
	if err != nil {
		return fmt.Errorf("移动目标路径转换失败: %w", err)
	}
	return windows.MoveFileEx(from, to, windows.MOVEFILE_WRITE_THROUGH)
}

// isTargetOccupiedErr 目标已占用（MoveFileEx 未带替换标志时的占用拒绝）
func isTargetOccupiedErr(err error) bool {
	return errors.Is(err, windows.ERROR_FILE_EXISTS) || errors.Is(err, windows.ERROR_ALREADY_EXISTS)
}

// isCrossVolumeErr 跨卷移动（未带 COPY_ALLOWED 时的不同卷拒绝）
func isCrossVolumeErr(err error) bool {
	return errors.Is(err, windows.ERROR_NOT_SAME_DEVICE)
}
