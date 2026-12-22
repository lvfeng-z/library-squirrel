package database

import (
	"database/sql"
	"database/sql/driver"
	"errors"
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

// initDBPath Init 记录的数据库文件路径：统一入口激活时按其派生分类编译池 DSN
// （与业务库同文件同构，见 sqliteDSN）；测试可直接赋值驱动 ActivateAccessRouter
var initDBPath string

// sqliteMemoryTempDriverName 自定义 SQLite 驱动注册名：默认驱动挂连接钩子后以独立
// 名称注册，经本包打开的每条物理连接（含连接池重建出的连接）都执行钩子内的
// 临时存储设置
const sqliteMemoryTempDriverName = "sqlite3-memory-temp"

// probeDriverName 诊断测点包装驱动注册名：LIBSQ_PROBE_DIR 门控启用时由 Init 选用，
// 逐语句/事务/连接事件经包装层输出；未启用时业务路径不经此驱动
const probeDriverName = "sqlite3-probe-instrumented"

// 连接池读写分流的驱动注册名（分流启用时由 Init 选用——默认启用，LIBSQ_POOL_RW 取
// 明确关值显式关闭时不选用）：带 pool 标注的
// 测点包装驱动按写池/只读池分名注册（pool 字段进入 db_conn_open/sql_exec/tx_* 事件），
// 只读池驱动挂 query_only 连接钩子（物理上禁止写入，见 applyReadOnlyMode）
const (
	probeDriverWName   = "sqlite3-probe-instrumented-w"
	probeDriverRName   = "sqlite3-probe-instrumented-r"
	sqliteRoDriverName = "sqlite3-ro-memory-temp"
)

// SQL 语句分类独立编译池的驱动注册名（阶段3 统一入口装配时选用）：连接钩子与
// 只读池同构（temp_store=MEMORY + query_only=ON 逐连接强制并读回验证）——编译池
// 连接只做语句预编译与只读性判定，物理只读防线保证任何误用该连接的执行都会
// fail-fast 暴露；连接池重建出的新连接经同一钩子自动恢复保护
const sqliteClassDriverName = "sqlite3-class-memory-temp"

// probeDriverCName 编译池带标注的测点包装驱动名：分类事件带 pool:"c"，与业务
// 读写池（pool:"w"/"r"）分开归因（方案 5.1：编译连接等待不得计入业务读写池等待）
const probeDriverCName = "sqlite3-probe-instrumented-c"

func init() {
	sql.Register(sqliteMemoryTempDriverName, &sqlite3.SQLiteDriver{
		ConnectHook: applyMemoryTempStore,
	})
	// 测点包装驱动：内层与默认注册同构（同一连接钩子），仅在启用时被选用
	sql.Register(probeDriverName, &probeDriver{
		inner: &sqlite3.SQLiteDriver{ConnectHook: applyMemoryTempStore},
	})
	// 分流候选驱动：写池带 pool:"w" 标注（钩子同默认），只读池带 pool:"r" 标注且钩子
	// 追加 query_only（分流显式关闭时两个名字都不被选用，事件形态与基线逐字段一致）
	sql.Register(probeDriverWName, &probeDriver{
		inner: &sqlite3.SQLiteDriver{ConnectHook: applyMemoryTempStore},
		pool:  poolWrite,
	})
	sql.Register(probeDriverRName, &probeDriver{
		inner: &sqlite3.SQLiteDriver{ConnectHook: applyReadOnlyMode},
		pool:  poolRead,
	})
	sql.Register(sqliteRoDriverName, &sqlite3.SQLiteDriver{
		ConnectHook: applyReadOnlyMode,
	})
	// SQL 分类独立编译池驱动：裸驱动（无测点）与带 pool:"c" 标注的测点包装驱动
	//（LIBSQ_PROBE_DIR 启用时由分类器按门控选用），连接钩子均为只读强制
	sql.Register(sqliteClassDriverName, &sqlite3.SQLiteDriver{
		ConnectHook: applyReadOnlyMode,
	})
	sql.Register(probeDriverCName, &probeDriver{
		inner: &sqlite3.SQLiteDriver{ConnectHook: applyReadOnlyMode},
		pool:  poolClass,
	})
}

// sqliteDSN 生产 SQLite 连接 DSN：业务写池/只读池/SQL 分类编译池共用同一形态——
// WAL、NORMAL 同步、5s 忙等待、外键强制（外键按连接生效，DSN 级设置天然全池
// 覆盖；DSN 参数在连接钩子之前执行，不受 query_only 影响）
func sqliteDSN(path string) string {
	return path + "?_journal_mode=WAL&_synchronous=NORMAL&_busy_timeout=5000&_foreign_keys=on"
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

// applyReadOnlyMode 只读池每条物理连接的只读强制：temp_store=MEMORY 之上追加
// PRAGMA query_only=ON 并读回验证——query_only 使任何写入语句（INSERT/UPDATE/
// DELETE/DDL）在该连接上直接报错，误路由到只读池的写操作 fail-fast 暴露而非静默
// 改道，是「分配清单正确性」的物理防线。DSN 参数（journal_mode/busy_timeout/
// foreign_keys）由驱动在连接钩子之前逐连接执行，顺序在先不受本 PRAGMA 影响；
// query_only 仅拦截数据库写入，PRAGMA 设置与读操作不受限
func applyReadOnlyMode(conn *sqlite3.SQLiteConn) error {
	if err := applyMemoryTempStore(conn); err != nil {
		return err
	}
	if _, err := conn.Exec("PRAGMA query_only = ON", nil); err != nil {
		return fmt.Errorf("设置 SQLite query_only=ON 失败: %w", err)
	}
	ro, err := pragmaReadbackInt64(conn, "PRAGMA query_only")
	if err != nil {
		return fmt.Errorf("读回 SQLite query_only 失败: %w", err)
	}
	if ro != 1 {
		return fmt.Errorf("SQLite query_only 读回值 %d，非只读模式(1)", ro)
	}
	return nil
}

// pragmaReadbackInt64 读回单整数结果 PRAGMA 的通用段（temp_store/query_only 共用）：
// 无结果列、无行、类型非整数均按连接失败处理——按连接生效的参数在连接重建时静默
// 丢失是最高代价形态，此处逐连接 fail-fast
func pragmaReadbackInt64(conn *sqlite3.SQLiteConn, query string) (int64, error) {
	rows, err := conn.Query(query, nil)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	columns := rows.Columns()
	if len(columns) == 0 {
		return 0, fmt.Errorf("PRAGMA %q 无结果列", query)
	}
	dest := make([]driver.Value, len(columns))
	if err := rows.Next(dest); err != nil {
		return 0, err
	}
	v, ok := dest[0].(int64)
	if !ok {
		return 0, fmt.Errorf("PRAGMA %q 结果值类型 %T 非整数", query, dest[0])
	}
	return v, nil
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
		// 记录库文件路径：统一入口激活（ActivateAccessRouter）按其派生分类编译池 DSN
		initDBPath = path
		// 连接池读写分流门控（方案阶段3实验二/三引入；阶段4 终验通过并经用户批准
		// 默认启用）：写池保持单连接（SetMaxOpenConns(1) 不变），另开有限只读池承接
		// 分配清单内的独立读语义调用（路由见 ReadDBFromContext；只读连接数
		// LIBSQ_RO_CONNS，默认 4）。LIBSQ_POOL_RW 取明确关值（0/false/off/no）显式
		// 关闭时，下方逻辑与基线（5972d5cb）逐字节一致
		rwSplit := poolRWSplitEnabled()
		roConns := resolveROConns()

		// 打开 SQLite 连接。驱动名按测点门控选择：默认走挂临时存储连接钩子的
		// 原注册名（行为与未加测点时逐字节一致）；启用时走包装驱动（同钩子 +
		// 逐语句/事务/连接观测），经 sqlite.Config.Conn 注入 GORM。
		// _foreign_keys=on：外键强制执行（SQLite 按连接生效，单连接一处覆盖全部操作）
		driverName := sqliteMemoryTempDriverName
		if probe.On() {
			driverName = probeDriverName
			if rwSplit {
				// 分流启用时写池改用带 pool:"w" 标注的包装驱动（事件形态仅多 pool 字段）
				driverName = probeDriverWName
			}
		}
		sqlDB, openErr := sql.Open(driverName, sqliteDSN(path))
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
			initFields := map[string]any{
				"db_path":        path,
				"driver":         driverName,
				"max_open_conns": 1,
			}
			if rwSplit {
				// 分流启用时补充读池参数（显式关闭时事件无这两个字段，保持证据可比性）
				initFields["pool_rw_split"] = true
				initFields["ro_max_open_conns"] = roConns
			}
			probe.Emit("db_init", initFields)
		}

		// 分流候选：打开只读池（同一 SQLite 文件，WAL 多连接读）。连接钩子逐连接
		// 设置并验证 temp_store=MEMORY 与 query_only=ON（物理只读防线），首条连接
		// 建出即验证、失败 fail-fast 整个 Init——半启用的分流会让实测证据失真。
		// 读池只可能执行读语句，外键与忙等待仍由 DSN 参数逐连接生效保持同构
		if rwSplit {
			roDriverName := sqliteRoDriverName
			if probe.On() {
				roDriverName = probeDriverRName
			}
			roSQLDB, roOpenErr := sql.Open(roDriverName, sqliteDSN(path))
			if roOpenErr != nil {
				err = fmt.Errorf("failed to open read-only database pool: %w", roOpenErr)
				return
			}
			gormReadDB, err = gorm.Open(sqlite.New(sqlite.Config{Conn: roSQLDB}), &gorm.Config{
				Logger: pkglogger.NewGormLogger(),
			})
			if err != nil {
				roSQLDB.Close()
				err = fmt.Errorf("failed to open read-only database pool: %w", err)
				return
			}
			roSQLDB.SetMaxOpenConns(roConns)
			roSQLDB.SetMaxIdleConns(roConns)
			// 只读池启动读回验证：与写池同构，把读池临时存储的生效状态写进启动错误面
			var roStore int64
			if scanErr := roSQLDB.QueryRow("PRAGMA temp_store").Scan(&roStore); scanErr != nil {
				err = fmt.Errorf("验证只读池 SQLite temp_store 失败: %w", scanErr)
				return
			}
			if roStore != 2 {
				err = fmt.Errorf("只读池 SQLite temp_store 读回值 %d，非内存模式(2)", roStore)
				return
			}
			if probe.On() {
				probeSetReadStatsSource(roSQLDB)
			}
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

// Close 关闭数据库连接。统一入口激活时按方案 2.3 顺序收尾：先关分类编译池，再关
// 只读池，最后关写池——读连接全部退出后，写池最后一条关闭的连接才是进程内最后一条
// SQLite 连接，SQLite 在其上完成收尾 checkpoint 并清理 WAL/shm——顺序颠倒会让收尾
// 检查点因残余读者跳过，留下未合并的 WAL 文件待下次启动合并。即使某池关闭报错也
// 尝试完成其他池的收尾并汇总错误（errors.Join）。统一入口关闭即停止新业务访问
// （activeAccessRouter 清零，残余调用拿到已关闭池如实报错）
func Close() error {
	var errs []error
	if st := activeAccessRouter.Load(); st != nil {
		activeAccessRouter.Store(nil)
		if err := st.classifier.Close(); err != nil {
			errs = append(errs, err)
		}
		if st.readPool != nil {
			if err := st.readPool.Close(); err != nil {
				errs = append(errs, err)
			}
		}
		if st.writePool != nil {
			if err := st.writePool.Close(); err != nil {
				errs = append(errs, err)
			}
		}
		gormReadDB = nil // 关闭后兼容入口回退 fallback 语义，防残余调用拿到已关闭池
		return errors.Join(errs...)
	}
	// 代理未激活：原两池路径（只读池先关、写池最后），同样不因单池报错跳过其余收尾
	if gormReadDB != nil {
		roSQLDB, roErr := gormReadDB.DB()
		if roErr != nil {
			return roErr
		}
		if roErr := roSQLDB.Close(); roErr != nil {
			errs = append(errs, roErr)
		}
		gormReadDB = nil // 关闭后路由立即回退写池语义，防残余调用拿到已关闭池
	}
	if gormDB != nil {
		sqlDB, err := gormDB.DB()
		if err != nil {
			return errors.Join(append(errs, err)...)
		}
		if err := sqlDB.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
