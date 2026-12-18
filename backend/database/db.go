package database

import (
	"database/sql"
	"database/sql/driver"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	pkglogger "github.com/library-squirrel/backend/base/logger"
	"github.com/library-squirrel/backend/base/probe"
	"github.com/library-squirrel/backend/base/tempdir"
	sqlite3 "github.com/mattn/go-sqlite3"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

var (
	gormDB *gorm.DB
	once   sync.Once
)

// sqliteMemoryTempDriverName 自定义 SQLite 驱动注册名：默认驱动挂连接钩子后以独立
// 名称注册，经本包打开的每条物理连接（含连接池重建出的连接）都执行钩子内的
// 临时存储设置
const sqliteMemoryTempDriverName = "sqlite3-memory-temp"

// probeDriverName 诊断测点包装驱动注册名：LIBSQ_PROBE_DIR 门控启用时由 Init 选用，
// 逐语句/事务/连接事件经包装层输出；未启用时业务路径不经此驱动
const probeDriverName = "sqlite3-probe-instrumented"

func init() {
	sql.Register(sqliteMemoryTempDriverName, &sqlite3.SQLiteDriver{
		ConnectHook: applyMemoryTempStore,
	})
	// 测点包装驱动：内层与默认注册同构（同一连接钩子），仅在启用时被选用
	sql.Register(probeDriverName, &probeDriver{
		inner: &sqlite3.SQLiteDriver{ConnectHook: applyMemoryTempStore},
	})
}

// applyMemoryTempStore 单条物理连接的临时存储内存化：SQLite 临时存储默认落宿主
// TEMP 目录，目录存在但不可写时，大批量语句执行中的临时文件创建失败表现为
// SQLITE_CANTOPEN；MEMORY 模式下溢出页与语句日志全程驻留内存，语句执行不再依赖
// TEMP 目录。设置后当场读回验证，非内存模式(2)按连接失败处理——SQLite 按连接
// 生效的参数在连接重建时静默丢失是最高代价形态，此处逐连接 fail-fast
func applyMemoryTempStore(conn *sqlite3.SQLiteConn) error {
	if _, err := conn.Exec("PRAGMA temp_store = MEMORY", nil); err != nil {
		return fmt.Errorf("设置 SQLite temp_store=MEMORY 失败: %w", err)
	}
	rows, err := conn.Query("PRAGMA temp_store", nil)
	if err != nil {
		return fmt.Errorf("读回 SQLite temp_store 失败: %w", err)
	}
	defer rows.Close()
	columns := rows.Columns()
	if len(columns) == 0 {
		return fmt.Errorf("读回 SQLite temp_store 失败: PRAGMA 无结果列")
	}
	dest := make([]driver.Value, len(columns))
	if err := rows.Next(dest); err != nil {
		return fmt.Errorf("读回 SQLite temp_store 失败: %w", err)
	}
	store, ok := dest[0].(int64)
	if !ok {
		return fmt.Errorf("读回 SQLite temp_store 失败: 结果值类型 %T 非整数", dest[0])
	}
	if store != 2 {
		return fmt.Errorf("SQLite temp_store 读回值 %d，非内存模式(2)", store)
	}
	return nil
}

// Init 初始化数据库连接（GORM + mattn/go-sqlite3）
func Init(path string) error {
	// 启动期 TEMP 目录探测：宿主 TEMP 目录是 SQLite 临时文件的落点，其可写状态
	// 决定大批量语句能否正常执行。探测失败非致命——落错误日志继续启动，快照供
	// 运行期 CANTOPEN 错误记录关联。日志器未初始化时（测试进程）静默跳过
	if snap := tempdir.Probe(); snap.Writable {
		if pkglogger.Log != nil {
			pkglogger.Log.Infow("启动期 TEMP 目录探测通过", "TEMP目录", snap.Dir)
		}
	} else if pkglogger.Log != nil {
		pkglogger.Log.Errorw("启动期 TEMP 目录探测失败：SQLite 临时文件可能无法创建", "TEMP目录", snap.Dir, "探测详情", snap.Detail)
	}

	// 确保数据库文件所在目录存在
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return fmt.Errorf("failed to create database directory: %w", err)
	}

	var err error
	once.Do(func() {
		// 打开 SQLite 连接。驱动名按测点门控选择：默认走挂临时存储连接钩子的
		// 原注册名（行为与未加测点时逐字节一致）；启用时走包装驱动（同钩子 +
		// 逐语句/事务/连接观测），经 sqlite.Config.Conn 注入 GORM。
		// _foreign_keys=on：外键强制执行（SQLite 按连接生效，单连接一处覆盖全部操作）
		driverName := sqliteMemoryTempDriverName
		if probe.On() {
			driverName = probeDriverName
		}
		sqlDB, openErr := sql.Open(driverName, path+"?_journal_mode=WAL&_synchronous=NORMAL&_busy_timeout=5000&_foreign_keys=on")
		if openErr != nil {
			err = fmt.Errorf("failed to open database: %w", openErr)
			return
		}
		gormDB, err = gorm.Open(sqlite.New(sqlite.Config{Conn: sqlDB}), &gorm.Config{
			Logger: pkglogger.NewGormLogger(), // GORM SQL 日志输出到 zap
		})
		if err != nil {
			sqlDB.Close()
			err = fmt.Errorf("failed to open database: %w", err)
			return
		}

		// 设置连接池参数
		sqlDB.SetMaxOpenConns(1) // SQLite 单文件数据库仅支持单写者，MaxOpenConns=1 让 Go 连接池做排队
		sqlDB.SetMaxIdleConns(1)

		// 测点启用时装入连接池统计源并记录初始化事件（连接等待段的权威口径来自
		// database/sql 的 WaitCount/WaitDuration 累计；记录的是池参数观测值，非配置）
		if probe.On() {
			probeSetStatsSource(sqlDB)
			probe.Emit("db_init", map[string]any{
				"db_path":        path,
				"driver":         driverName,
				"max_open_conns": 1,
			})
		}

		// 启动读回验证：首条物理连接在 gorm.Open 内建出（连接钩子已逐连接验证并
		// fail-fast），此处经连接池整体读回一次，把临时存储的生效状态写进启动日志
		var store int64
		if scanErr := sqlDB.QueryRow("PRAGMA temp_store").Scan(&store); scanErr != nil {
			err = fmt.Errorf("验证 SQLite temp_store 失败: %w", scanErr)
			return
		}
		if store != 2 {
			err = fmt.Errorf("SQLite temp_store 读回值 %d，非内存模式(2)", store)
			return
		}
	})
	return err
}

// GetDB 获取 GORM 数据库实例
func GetDB() *gorm.DB {
	return gormDB
}

// Close 关闭数据库连接
func Close() error {
	if gormDB != nil {
		sqlDB, err := gormDB.DB()
		if err != nil {
			return err
		}
		return sqlDB.Close()
	}
	return nil
}
