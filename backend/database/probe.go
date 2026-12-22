// 诊断测点的数据库层驱动包装：仅在 LIBSQ_PROBE_DIR 门控启用时由 Init 选用。
// 包装物理连接的三段观测——驱动级逐语句执行时长（取得连接之后的实际执行段）、
// 写事务 BEGIN→COMMIT/ROLLBACK 的独占占用时长、物理连接建立时长——以及连接池
// 排队统计（database/sql WaitCount/WaitDuration 增量，连接等待段的权威口径）。
// 包装只透传调用并记录观测值，不改写任何参数、结果与错误；未启用时业务路径
// 完全不经过本文件（Init 直接选用默认注册驱动）。

package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/library-squirrel/backend/base/probe"
)

// probeStatsSource 连接池统计源：Init 启用测点时装入写池 *sql.DB，包装层每次进入
// 驱动操作前读取统计增量。原子指针承载——Init 先于任何业务查询写入，读侧无阻塞。
// 分流启用时另装只读池源（probeReadStatsSource），两池分别输出 db_pool_stats
var probeStatsSource atomic.Pointer[sql.DB]

// probeReadStatsSource 只读池统计源：分流启用且测点开启时由 Init 装入；nil=分流关闭
var probeReadStatsSource atomic.Pointer[sql.DB]

// probeSplitOn 分流标注开关：Init 装入只读池统计源时置位——写池事件带 pool:"w"，
// 只读池事件带 pool:"r"；关闭时（分流未启用）不置位且读池源为 nil，事件形态与
// 既有基线（5972d5cb）逐字段一致
var probeSplitOn atomic.Bool

// 物理池标识（分流启用时进入 db_pool_stats/db_conn_open/sql_exec/tx_* 事件）
const (
	poolWrite = "w"
	poolRead  = "r"
	// poolClass SQL 分类独立编译池（阶段2/3）：与业务读写池分开归因——编译连接
	// 等待只进 pool:"c" 统计线，不得计入业务读写池等待（方案 5.1）
	poolClass = "c"
)

var (
	probeLastWaitCount atomic.Int64 // 上次快照的累计排队次数（差分出增量）
	probeLastWaitNanos atomic.Int64 // 上次快照的累计排队时长（纳秒，差分出增量）

	probeLastRoWaitCount atomic.Int64 // 只读池同口径增量锚点（分流启用时使用）
	probeLastRoWaitNanos atomic.Int64
)

// probeSetStatsSource 装入写池连接池统计源（Init 在测点启用时调用一次）
func probeSetStatsSource(db *sql.DB) {
	probeStatsSource.Store(db)
	startConnWaitProbe()
}

// probeSetReadStatsSource 装入只读池统计源并置位分流标注（Init 分流启用时调用一次）
func probeSetReadStatsSource(db *sql.DB) {
	probeReadStatsSource.Store(db)
	probeSplitOn.Store(true)
	probeReadPool.Store(db)
}

// probeReadPool 只读池的直取校准源（与统计源独立存储，连接等待诊断用）
var probeReadPool atomic.Pointer[sql.DB]

// probeClassStatsSource 分类编译池统计源：统一入口装配分类器时装入（阶段3）；
// nil=未装配，db_pool_stats 不输出 pool:"c" 线
var probeClassStatsSource atomic.Pointer[sql.DB]

var (
	probeLastClassWaitCount atomic.Int64 // 编译池排队增量锚点
	probeLastClassWaitNanos atomic.Int64
)

// probeSetClassStatsSource 装入分类编译池连接池统计源（统一入口装配时调用）
func probeSetClassStatsSource(db *sql.DB) {
	probeClassStatsSource.Store(db)
}

// connWaitEnv 直取校准的触发间隔环境变量名（毫秒；仅在 LIBSQ_PROBE_DIR 已启用测点时生效）。
// 校准语义：诊断 goroutine 显式从池取得连接测 Conn 获取墙钟后立即归还——取样本身占用一个
// 池名额，属受控独占连接校准，与业务查询路径分离，不改变任何业务连接语义
const connWaitEnv = "LIBSQ_PROBE_CONN_WAIT_MS"

var connWaitOnce sync.Once

// startConnWaitProbe 按环境变量门控启动连接获取直取校准（进程级一次；未设置或非正数不启动）。
// 池级 WaitDuration 是含全部排队方的累计值，无法区分单个请求的连接等待——本校准以显式
// Conn(ctx) 取得为样本，给出「此刻从池拿一个空闲连接要等多久」的直接观测（诊断单列，
// 不并入业务查询的归因口径）
func startConnWaitProbe() {
	connWaitOnce.Do(func() {
		ms := 0
		if v := os.Getenv(connWaitEnv); v != "" {
			if n, err := strconv.Atoi(v); err == nil {
				ms = n
			}
		}
		if ms <= 0 {
			return
		}
		go func() {
			interval := time.Duration(ms) * time.Millisecond
			tick := time.NewTicker(interval)
			defer tick.Stop()
			probe.Emit("db_conn_direct_cfg", map[string]any{"interval_ms": ms, "env": connWaitEnv})
			for range tick.C {
				calibrateConnWait("w")
				if probeReadPool.Load() != nil {
					calibrateConnWait("r")
				}
			}
		}()
	})
}

// calibrateConnWait 单池直取校准：显式取得连接测获取墙钟（含池排队）后立即归还。
// 获取失败如实记录（超时上限 5s），不影响业务连接
func calibrateConnWait(poolLabel string) {
	db := probeStatsSource.Load()
	if poolLabel == "r" {
		db = probeReadPool.Load()
	}
	if db == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	conn, err := db.Conn(ctx)
	fields := map[string]any{
		"pool": poolLabel, "wait_ms": probe.Ms(time.Since(start)), "ok": err == nil,
	}
	if err != nil {
		fields["err_msg"] = err.Error()
	} else {
		fields["in_use"] = db.Stats().InUse
		_ = conn.Close()
	}
	probe.Emit("db_conn_direct", fields)
}

// probeEmitPoolStats 输出自上一次驱动操作以来各物理池的连接池排队增量。WaitDuration
// 是 database/sql 层全部取连接等待的权威累计（含 MaxOpenConns(1) 下所有并发排队方），
// 单语句的排队段由 sql_trace 与 sql_exec 事件的耗时差推导，本事件供窗口级归因；
// 分流启用时写池/只读池各输出一条（分别带 pool:"w"/pool:"r"），等待与执行时间按池
// 独立可归因（方案 :110 口径）
func probeEmitPoolStats() {
	if !probe.On() {
		return
	}
	if db := probeStatsSource.Load(); db != nil {
		label := ""
		if probeSplitOn.Load() {
			label = poolWrite
		}
		probeEmitPoolStatsFor(db, label, &probeLastWaitCount, &probeLastWaitNanos)
	}
	if db := probeReadStatsSource.Load(); db != nil {
		probeEmitPoolStatsFor(db, poolRead, &probeLastRoWaitCount, &probeLastRoWaitNanos)
	}
	if db := probeClassStatsSource.Load(); db != nil {
		probeEmitPoolStatsFor(db, poolClass, &probeLastClassWaitCount, &probeLastClassWaitNanos)
	}
}

// probeEmitPoolStatsFor 单池排队增量输出：poolLabel 非空时附 pool 字段（分流显式关闭时
// 写池事件无该字段，保持既有证据可比性）
func probeEmitPoolStatsFor(db *sql.DB, poolLabel string, lastCount, lastNanos *atomic.Int64) {
	st := db.Stats()
	wcTotal := int64(st.WaitCount)
	wdTotal := int64(st.WaitDuration)
	fields := map[string]any{
		"wait_count_delta": wcTotal - lastCount.Swap(wcTotal),
		"wait_ms_delta":    probe.Ms(time.Duration(wdTotal - lastNanos.Swap(wdTotal))),
		"wait_count_total": wcTotal,
		"wait_ms_total":    probe.Ms(time.Duration(wdTotal)),
		"open":             st.OpenConnections,
		"in_use":           st.InUse,
		"idle":             st.Idle,
	}
	if poolLabel != "" {
		fields["pool"] = poolLabel
	}
	probe.Emit("db_pool_stats", fields)
}

// probeDriver 包装默认 SQLite 驱动：Open 时计时并按需挂接包装连接。pool 为物理池
// 标识（分流启用时写池 "w"/只读池 "r"，随 db_conn_open/sql_exec/tx_* 事件输出）；
// 空串=分流关闭，不输出 pool 字段（事件形态与既有基线一致）
type probeDriver struct {
	inner driver.Driver
	pool  string
}

// Open 建立物理连接（含连接钩子），计时输出 db_conn_open 并返回包装连接。
// 包装连接在驱动接口面与原连接等价——逐接口透传，类型断言失败的接口按原驱动
// 不实现的语义回退，database/sql 的路径选择不因包装而改变
func (d *probeDriver) Open(dsn string) (driver.Conn, error) {
	probeEmitPoolStats()
	start := time.Now()
	conn, err := d.inner.Open(dsn)
	fields := map[string]any{"conn": probe.NextConnSeq(), "err": err != nil, "dur_ms": probe.Ms(time.Since(start))}
	if d.pool != "" {
		fields["pool"] = d.pool
	}
	if err != nil {
		fields["err_msg"] = err.Error()
	}
	probe.Emit("db_conn_open", fields)
	if err != nil {
		return nil, err
	}
	return &probeConn{Conn: conn, seq: fields["conn"].(int64), pool: d.pool}, nil
}

// probeConn 包装物理连接：显式透传 database/sql 会按接口断言的全部能力
// （上下文 Prepare/Exec/Query、BeginTx、Ping），并仅对语句执行与事务边界计时
type probeConn struct {
	driver.Conn // Prepare/Close 等基础方法随内嵌接口透传（无观测必要）
	seq         int64
	pool        string // 非空时随 sql_exec/tx_* 事件输出物理池标识
}

var (
	_ driver.ConnPrepareContext = (*probeConn)(nil)
	_ driver.ExecerContext      = (*probeConn)(nil)
	_ driver.QueryerContext     = (*probeConn)(nil)
	_ driver.ConnBeginTx        = (*probeConn)(nil)
	_ driver.Pinger             = (*probeConn)(nil)
)

// Unwrap 解包通道：暴露包装的底层物理连接（探针包装层唯一的解包出口）。分类编译
// 池等需要直接驱动实例的调用方经 database/sql.Conn.Raw 拿到的是本包装，按鸭子类型
// 接口 interface{ Unwrap() driver.Conn } 解包后再断言具体驱动连接类型。只读暴露、
// 不改写计量语义——对 Open/Exec/Query/BeginTx 的观测均在包装面完成，解包不绕开
func (c *probeConn) Unwrap() driver.Conn {
	return c.Conn
}

// PrepareContext 透传预编译（语句级执行不经本层——go-sqlite3 连接实现
// QueryerContext/ExecerContext，默认路径全部走下方 ExecContext/QueryContext）
func (c *probeConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if p, ok := c.Conn.(driver.ConnPrepareContext); ok {
		return p.PrepareContext(ctx, query)
	}
	return c.Conn.Prepare(query)
}

// ExecContext 计时透传非查询语句：dur_ms = 取得连接之后的实际执行段（排队段不在此内）
func (c *probeConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	probeEmitPoolStats()
	start := time.Now()
	res, err := c.execInner(ctx, query, args)
	fields := map[string]any{
		"conn":   c.seq,
		"dur_ms": probe.Ms(time.Since(start)),
		"err":    err != nil,
		"sql":    probe.Snip(query, 200),
	}
	if c.pool != "" {
		fields["pool"] = c.pool
	}
	if err != nil {
		fields["err_msg"] = err.Error()
	} else if res != nil {
		if n, rerr := res.RowsAffected(); rerr == nil {
			fields["rows_affected"] = n
		}
	}
	probe.Emit("sql_exec", fields)
	return res, err
}

// QueryContext 计时透传查询语句（返回 Rows 后的流式消费不在 dur_ms 内）
func (c *probeConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	probeEmitPoolStats()
	start := time.Now()
	rows, err := c.queryInner(ctx, query, args)
	fields := map[string]any{
		"conn":   c.seq,
		"dur_ms": probe.Ms(time.Since(start)),
		"err":    err != nil,
		"sql":    probe.Snip(query, 200),
	}
	if c.pool != "" {
		fields["pool"] = c.pool
	}
	if err != nil {
		fields["err_msg"] = err.Error()
	}
	probe.Emit("sql_exec", fields)
	return rows, err
}

func (c *probeConn) execInner(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if e, ok := c.Conn.(driver.ExecerContext); ok {
		return e.ExecContext(ctx, query, args)
	}
	return execViaPrepare(c.Conn, ctx, query, args)
}

func (c *probeConn) queryInner(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if q, ok := c.Conn.(driver.QueryerContext); ok {
		return q.QueryContext(ctx, query, args)
	}
	return queryViaPrepare(c.Conn, ctx, query, args)
}

// execViaPrepare/queryViaPrepare 内连接缺上下文执行接口时的旧路径回退
// （保持与 database/sql 对非实现驱动的处理一致；go-sqlite3 两接口均实现，常态不达）
func execViaPrepare(conn driver.Conn, ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	stmt, err := conn.Prepare(query)
	if err != nil {
		return nil, err
	}
	defer stmt.Close()
	if se, ok := stmt.(driver.StmtExecContext); ok {
		return se.ExecContext(ctx, args)
	}
	vals := make([]driver.Value, len(args))
	for i, a := range args {
		vals[i] = a.Value
	}
	return stmt.Exec(vals)
}

func queryViaPrepare(conn driver.Conn, ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	stmt, err := conn.Prepare(query)
	if err != nil {
		return nil, err
	}
	rows := &probePreparedRows{stmt: stmt}
	if qr, ok := stmt.(driver.StmtQueryContext); ok {
		rows.rows, err = qr.QueryContext(ctx, args)
		if err != nil {
			return nil, err
		}
		return rows, nil
	}
	vals := make([]driver.Value, len(args))
	for i, a := range args {
		vals[i] = a.Value
	}
	rows.rows, err = stmt.Query(vals)
	if err != nil {
		return nil, err
	}
	return rows, nil
}

// probePreparedRows 回退路径的行集句柄：Close 时连带释放预编译语句
type probePreparedRows struct {
	stmt driver.Stmt
	rows driver.Rows
}

func (r *probePreparedRows) Columns() []string { return r.rows.Columns() }
func (r *probePreparedRows) Close() error {
	err := r.rows.Close()
	_ = r.stmt.Close()
	return err
}
func (r *probePreparedRows) Next(dest []driver.Value) error { return r.rows.Next(dest) }

// Ping 透传存活探测；内连接不实现 Pinger 时按 database/sql 语义直通成功
func (c *probeConn) Ping(_ context.Context) error {
	if p, ok := c.Conn.(driver.Pinger); ok {
		return p.Ping(context.Background())
	}
	return nil
}

// BeginTx 事务边界观测入口：BEGIN 执行计时（tx_begin）后挂接占用计时的事务句柄，
// 占用时长（写事务持有连接的独占窗口）在该句柄 Commit/Rollback 收口（tx_end）
func (c *probeConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	probeEmitPoolStats()
	start := time.Now()
	var tx driver.Tx
	var err error
	if bt, ok := c.Conn.(driver.ConnBeginTx); ok {
		tx, err = bt.BeginTx(ctx, opts)
	} else {
		tx, err = c.Conn.Begin()
	}
	fields := map[string]any{"conn": c.seq, "err": err != nil, "dur_ms": probe.Ms(time.Since(start))}
	if c.pool != "" {
		fields["pool"] = c.pool
	}
	if err != nil {
		fields["err_msg"] = err.Error()
	}
	probe.Emit("tx_begin", fields)
	if err != nil {
		return nil, err
	}
	return &probeTx{inner: tx, conn: c.seq, pool: c.pool, start: time.Now()}, nil
}

// probeTx 事务句柄包装：Commit/Rollback 收口输出占用时长（自 BEGIN 成功起算）
type probeTx struct {
	inner driver.Tx
	conn  int64
	pool  string // 非空时随 tx_end 事件输出物理池标识
	start time.Time
}

// Commit 提交并输出 tx_end（commit=true）
func (t *probeTx) Commit() error {
	err := t.inner.Commit()
	probe.Emit("tx_end", txEndFields(t, true, err))
	return err
}

// Rollback 回滚并输出 tx_end（commit=false）
func (t *probeTx) Rollback() error {
	err := t.inner.Rollback()
	probe.Emit("tx_end", txEndFields(t, false, err))
	return err
}

func txEndFields(t *probeTx, commit bool, err error) map[string]any {
	fields := map[string]any{
		"conn":   t.conn,
		"commit": commit,
		"dur_ms": probe.Ms(time.Since(t.start)),
		"err":    err != nil,
	}
	if t.pool != "" {
		fields["pool"] = t.pool
	}
	if err != nil {
		fields["err_msg"] = err.Error()
	}
	return fields
}
