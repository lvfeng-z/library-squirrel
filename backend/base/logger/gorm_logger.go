package logger

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/library-squirrel/backend/base/probe"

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

// Trace 输出 SQL 执行日志。测点启用时补发 sql_trace 事件：dur_ms 为 GORM 记的
// 语句总耗时（自执行起点起算，含取得连接前的排队段）、fmt_ms 为 SQL 文本格式化段
// （fc()）、write_ms 为日志输出段（switch 内各分支落 zap 的耗时）——关闭时除一次
// 门控原子读外零新增开销，日志输出内容与触发条件逐字节不变
func (l *GormLogger) Trace(ctx context.Context, begin time.Time, fc func() (sql string, rowsAffected int64), err error) {
	if Log == nil {
		return
	}

	probeOn := probe.On()
	elapsed := time.Since(begin)
	var fmtStart time.Time
	if probeOn {
		fmtStart = time.Now()
	}
	sql, rows := fc()
	var fmtMs float64
	if probeOn {
		fmtMs = probe.Ms(time.Since(fmtStart))
	}

	var writeStart time.Time
	if probeOn {
		writeStart = time.Now()
	}
	outLevel := ""
	switch {
	case err != nil:
		// ErrRecordNotFound 是业务常态(查重未命中、GetById 不存在等),降级 Info 不刷 ERROR
		// (Warn 级别下 Info 不输出,即静默;真错误仍走 Error)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			outLevel = "info_not_found"
			if l.level >= logger.Info {
				Log.Infof("[GORM] %s | %d rows | %s | %s", elapsed, rows, sql, err)
			}
		} else {
			outLevel = "error"
			Log.Errorf("[GORM] %s | %d rows | %s | %s", elapsed, rows, sql, err)
			logCantOpenDiagnostics(sql, elapsed, err)
		}
	case elapsed > 200*time.Millisecond:
		outLevel = "slow"
		Log.Warnf("[GORM] slow sql >= 200ms | %s | %d rows | %s", elapsed, rows, sql)
	case l.level >= logger.Info:
		outLevel = "info"
		Log.Infof("[GORM] %s | %d rows | %s", elapsed, rows, sql)
	default:
		outLevel = "none"
	}
	var writeMs float64
	if probeOn {
		writeMs = probe.Ms(time.Since(writeStart))
		probe.Emit("sql_trace", map[string]any{
			"dur_ms":   probe.Ms(elapsed),
			"fmt_ms":   fmtMs,
			"write_ms": writeMs,
			"level":    outLevel,
			"rows":     rows,
			"err":      err != nil,
			"sql":      probe.Snip(sql, 200),
			"caller":   probe.CallerOf(ctx),
		})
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
