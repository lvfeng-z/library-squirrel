//go:build !cgo

package logger

// SQLITE_CANTOPEN 错误增强记录的无 CGO 实现：无 CGO 构建下无 SQLite 驱动，
// CANTOPEN 不可能发生，恒空实现。

import "time"

// logCantOpenDiagnostics 与 CGO 实现同签名，无 CGO 构建下恒空
func logCantOpenDiagnostics(_ string, _ time.Duration, _ error) {}
