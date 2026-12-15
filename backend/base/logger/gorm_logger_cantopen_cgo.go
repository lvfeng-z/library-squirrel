//go:build cgo

package logger

// SQLITE_CANTOPEN 错误增强记录的 CGO 实现：驱动错误类型（sqlite3.Error）仅在 CGO
// 构建下可用，故实现随 CGO 开关分文件。

import (
	"errors"
	"strings"
	"time"

	"github.com/library-squirrel/backend/base/tempdir"
	sqlite3 "github.com/mattn/go-sqlite3"
)

// logCantOpenDiagnostics SQLITE_CANTOPEN（主码 14）错误的增强记录：补记 SQLite 主码/
// 扩展码/系统错误码与启动期 TEMP 目录探测快照——TEMP 目录是 SQLite 临时文件落点，
// 其可写状态直接决定依赖临时文件的大批量语句能否执行。非 CANTOPEN 错误静默直通。
func logCantOpenDiagnostics(sqlText string, elapsed time.Duration, err error) {
	if Log == nil {
		return
	}
	var sqliteErr sqlite3.Error
	if !errors.As(err, &sqliteErr) || sqliteErr.Code != sqlite3.ErrCantOpen {
		return
	}
	snap := tempdir.Current()
	fields := []any{
		"操作阶段", sqlOperationKind(sqlText),
		"耗时", elapsed.String(),
		"SQLite主码", int(sqliteErr.Code),
		"SQLite扩展码", int(sqliteErr.ExtendedCode),
		"系统错误码", int(sqliteErr.SystemErrno),
		"TEMP目录", snap.Dir,
		"TEMP可写", snap.Writable,
		"TEMP探测详情", snap.Detail,
		"语句", truncateSQLText(sqlText),
	}
	if sqliteErr.SystemErrno != 0 {
		fields = append(fields, "系统错误文本", sqliteErr.SystemErrno.Error())
	}
	Log.Errorw("SQLite CANTOPEN：数据库文件打开失败", fields...)
}

// sqlOperationKind 从语句首词归类出错时所处的操作阶段
func sqlOperationKind(sqlText string) string {
	head := sqlText
	if idx := strings.IndexAny(sqlText, " \t\r\n("); idx >= 0 {
		head = sqlText[:idx]
	}
	switch strings.ToUpper(head) {
	case "INSERT":
		return "INSERT 写入"
	case "UPDATE":
		return "UPDATE 更新"
	case "DELETE":
		return "DELETE 删除"
	case "SELECT":
		return "SELECT 查询"
	default:
		return "SQL 执行: " + head
	}
}

// truncateSQLText 截断语句原文，日志只保留定位所需的头部
func truncateSQLText(sqlText string) string {
	const maxLen = 400
	if len(sqlText) <= maxLen {
		return sqlText
	}
	return sqlText[:maxLen] + "…(截断)"
}
