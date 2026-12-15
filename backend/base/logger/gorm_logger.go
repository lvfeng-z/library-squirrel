package logger

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// GormLogger 适配 GORM logger.Interface 到 zap SugaredLogger
type GormLogger struct {
	level logger.LogLevel
}

// NewGormLogger 创建 GORM 日志适配器
func NewGormLogger() *GormLogger {
	return &GormLogger{
		level: logger.Warn, // 默认 Warn 级别：输出 Warn、Error 和慢查询
	}
}

// LogMode 设置日志级别
func (l *GormLogger) LogMode(level logger.LogLevel) logger.Interface {
	newLogger := *l
	newLogger.level = level
	return &newLogger
}

// Info 输出 Info 级别日志
func (l *GormLogger) Info(_ context.Context, msg string, args ...any) {
	if l.level >= logger.Info && Log != nil {
		Log.Infof("[GORM] "+msg, args...)
	}
}

// Warn 输出 Warn 级别日志
func (l *GormLogger) Warn(_ context.Context, msg string, args ...any) {
	if l.level >= logger.Warn && Log != nil {
		Log.Warnf("[GORM] "+msg, args...)
	}
}

// Error 输出 Error 级别日志
func (l *GormLogger) Error(_ context.Context, msg string, args ...any) {
	if l.level >= logger.Error && Log != nil {
		Log.Errorf("[GORM] "+msg, args...)
	}
}

// Trace 输出 SQL 执行日志
func (l *GormLogger) Trace(_ context.Context, begin time.Time, fc func() (sql string, rowsAffected int64), err error) {
	if Log == nil {
		return
	}

	elapsed := time.Since(begin)
	sql, rows := fc()

	switch {
	case err != nil:
		// ErrRecordNotFound 是业务常态(查重未命中、GetById 不存在等),降级 Info 不刷 ERROR
		// (Warn 级别下 Info 不输出,即静默;真错误仍走 Error)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			if l.level >= logger.Info {
				Log.Infof("[GORM] %s | %d rows | %s | %s", elapsed, rows, sql, err)
			}
		} else {
			Log.Errorf("[GORM] %s | %d rows | %s | %s", elapsed, rows, sql, err)
			logCantOpenDiagnostics(sql, elapsed, err)
		}
	case elapsed > 200*time.Millisecond:
		Log.Warnf("[GORM] slow sql >= 200ms | %s | %d rows | %s", elapsed, rows, sql)
	case l.level >= logger.Info:
		Log.Infof("[GORM] %s | %d rows | %s", elapsed, rows, sql)
	}
}

// logCantOpenDiagnostics 的实现随 CGO 开关分文件（gorm_logger_cantopen_cgo.go /
// gorm_logger_cantopen_nocgo.go）：SQLITE_CANTOPEN（主码 14）错误的逐字文案在驱动层
// 取属性路径上会被「文件不存在」类系统错误污染，单凭文案无法判别环境形态——实现内
// 补记 SQLite 主码/扩展码/系统错误码与启动期 TEMP 目录探测快照，非 CANTOPEN 错误
// 静默直通；无 CGO 构建下无 SQLite，恒空实现。

// FormatDuration 格式化持续时间
func FormatDuration(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%.2fms", float64(d.Microseconds())/1000.0)
	}
	return d.String()
}
