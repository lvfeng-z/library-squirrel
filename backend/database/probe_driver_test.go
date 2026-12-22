package database

// 测点启用路径的运行时冒烟：包装驱动真实执行建表/写入/查询/事务并产出事件流，
// 同时复核语句结果与未启用时一致（行为不变）。不经 Init 的门控选择——Init 的
// once 进程级一次性，测试间会竞争；此处直接以包装驱动名建独立 *sql.DB 验证包装链。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/library-squirrel/backend/base/probe"
	sqlite3 "github.com/mattn/go-sqlite3"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestProbeDriverInstrumentedPath(t *testing.T) {
	if testing.Short() {
		t.Skip("SQLite 驱动依赖 CGO")
	}
	outDir := t.TempDir()
	probe.ResetForTest(outDir)
	t.Cleanup(func() { probe.ResetForTest("") })

	dbPath := filepath.Join(t.TempDir(), "probe-smoke.db")
	sqlDB, err := sql.Open(probeDriverName, dbPath+"?_journal_mode=WAL&_synchronous=NORMAL&_busy_timeout=5000")
	if err != nil {
		t.Fatalf("打开包装驱动失败: %v", err)
	}
	defer sqlDB.Close()
	probeSetStatsSource(sqlDB)
	t.Cleanup(func() { probeStatsSource.Store(nil) })

	// 语句链：建表 / 参数化写入 / 参数化查询
	if _, err := sqlDB.Exec("CREATE TABLE probe_t (id INTEGER PRIMARY KEY, v TEXT)"); err != nil {
		t.Fatalf("建表失败: %v", err)
	}
	if _, err := sqlDB.Exec("INSERT INTO probe_t (v) VALUES (?)", "hello"); err != nil {
		t.Fatalf("写入失败: %v", err)
	}
	var v string
	if err := sqlDB.QueryRow("SELECT v FROM probe_t WHERE id = ?", int64(1)).Scan(&v); err != nil {
		t.Fatalf("查询失败: %v", err)
	}
	if v != "hello" {
		t.Fatalf("语句结果与预期不符: %q", v)
	}

	// 事务链：BEGIN..写..COMMIT，占用计时收口于 Commit
	tx, err := sqlDB.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatalf("开启事务失败: %v", err)
	}
	if _, err := tx.Exec("INSERT INTO probe_t (v) VALUES (?)", "world"); err != nil {
		t.Fatalf("事务内写入失败: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("提交事务失败: %v", err)
	}
	var n int
	if err := sqlDB.QueryRow("SELECT COUNT(*) FROM probe_t").Scan(&n); err != nil {
		t.Fatalf("计数查询失败: %v", err)
	}
	if n != 2 {
		t.Fatalf("事务提交后应有 2 行，实际 %d", n)
	}

	// 事件流复核：JSONL 逐行合法且含预期事件类型
	entries, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatalf("读事件目录失败: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("应恰好一个事件文件，实际 %d 个", len(entries))
	}
	b, err := os.ReadFile(filepath.Join(outDir, entries[0].Name()))
	if err != nil {
		t.Fatalf("读事件文件失败: %v", err)
	}
	seen := map[string]int{}
	lastSeq := float64(0)
	for i, ln := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
		var rec map[string]any
		if err := json.Unmarshal([]byte(ln), &rec); err != nil {
			t.Fatalf("第 %d 行非合法 JSON: %v", i+1, err)
		}
		if s, ok := rec["seq"].(float64); !ok || s <= lastSeq {
			t.Fatalf("seq 应单调递增: 行 %d seq=%v", i+1, rec["seq"])
		}
		lastSeq = rec["seq"].(float64)
		// 非分流包装驱动的事件不得携带 pool 字段（阶段1/2 证据可比性锚点：
		// 事件形态与基线 5972d5cb 逐字段一致）
		if _, has := rec["pool"]; has {
			t.Fatalf("非分流驱动事件不应携带 pool 字段: 行 %d", i+1)
		}
		if ev, ok := rec["event"].(string); ok {
			seen[ev]++
		}
	}
	for _, ev := range []string{"probe_meta", "db_conn_open", "sql_exec", "db_pool_stats", "tx_begin", "tx_end"} {
		if seen[ev] == 0 {
			t.Fatalf("事件流缺 %s（实际分布 %v）\n%s", ev, seen, string(b))
		}
	}
	if seen["sql_exec"] < 4 {
		t.Fatalf("至少 4 条语句事件（建表/写入/查询/计数），实际 %d", seen["sql_exec"])
	}
}

// TestPoolSplitEnvResolution 分流门控与只读池容量解析：LIBSQ_POOL_RW 默认启用、
// 明确「关」值（0/false/off/no，大小写不敏感）显式关闭（其余取值一律启用），
// LIBSQ_RO_CONNS 非法/非正回退默认、超上限截断
func TestPoolSplitEnvResolution(t *testing.T) {
	cases := []struct {
		rw   string
		want bool
	}{
		{"", true}, // 未设置 → 默认启用
		{"1", true},
		{"true", true}, // 非关值一律启用
		{"yes", true},
		{"0", false}, // 明确关值显式关闭
		{"false", false},
		{"OFF", false}, // 关值大小写不敏感
		{"No", false},
	}
	for _, c := range cases {
		t.Setenv(EnvPoolRWSplit, c.rw)
		if got := poolRWSplitEnabled(); got != c.want {
			t.Fatalf("LIBSQ_POOL_RW=%q 门控应得 %v，实际 %v", c.rw, c.want, got)
		}
	}

	conns := []struct {
		raw  string
		want int
	}{
		{"", defaultROConns},
		{"3", 3},
		{"0", defaultROConns},
		{"-2", defaultROConns},
		{"abc", defaultROConns},
		{"999", maxROConns},
	}
	for _, c := range conns {
		t.Setenv(EnvROConns, c.raw)
		if got := resolveROConns(); got != c.want {
			t.Fatalf("LIBSQ_RO_CONNS=%q 解析应得 %d，实际 %d", c.raw, c.want, got)
		}
	}
}

// TestPoolRWSplitSmoke 连接池读写分流启用链路冒烟（分流默认启用；不经 Init 门控，
// 直接双池装配与生产启用态同形态）：
// 写池单连接承接写入与事务、只读池承接读且物理只读（query_only 写入 fail-fast）、
// ctx 带事务时读路由到事务连接（读己之写）、提交后读池可见、Close 先读后写双池
// 关闭、事件按池标注。不经 Init——once 进程级一次性会与 temp_store_test 竞争；
// 直接以分流驱动名建双池并装配包级路由状态验证整链
func TestPoolRWSplitSmoke(t *testing.T) {
	if testing.Short() {
		t.Skip("SQLite 驱动依赖 CGO")
	}
	outDir := t.TempDir()
	probe.ResetForTest(outDir)
	t.Cleanup(func() { probe.ResetForTest("") })

	dbPath := filepath.Join(t.TempDir(), "pool-split-smoke.db")
	dsn := dbPath + "?_journal_mode=WAL&_synchronous=NORMAL&_busy_timeout=5000&_foreign_keys=on"

	// 双池：写池生产口径 MaxOpenConns(1)；读池 2 连接（>1 才证明多读连接形态）
	wDB, err := sql.Open(probeDriverWName, dsn)
	if err != nil {
		t.Fatalf("打开写池失败: %v", err)
	}
	wDB.SetMaxOpenConns(1)
	wDB.SetMaxIdleConns(1)
	rDB, err := sql.Open(probeDriverRName, dsn)
	if err != nil {
		t.Fatalf("打开只读池失败: %v", err)
	}
	rDB.SetMaxOpenConns(2)
	rDB.SetMaxIdleConns(2)

	// 建表走写池
	if _, err := wDB.Exec("CREATE TABLE split_t (id INTEGER PRIMARY KEY, v TEXT)"); err != nil {
		t.Fatalf("写池建表失败: %v", err)
	}

	// 只读物理防线：读池写入被 query_only 连接钩子拦截 fail-fast
	if _, err := rDB.Exec("INSERT INTO split_t (v) VALUES (?)", "must-fail"); err == nil {
		t.Fatalf("只读池写入应被 query_only 拦截")
	} else if !strings.Contains(err.Error(), "readonly") {
		t.Fatalf("只读池写入失败原因应为 readonly，实际: %v", err)
	}

	// GORM 装配（与 Init 同构）+ 包级路由状态；cleanup 复位全局防污染后续测试
	gormW, err := gorm.Open(sqlite.New(sqlite.Config{Conn: wDB}), &gorm.Config{})
	if err != nil {
		t.Fatalf("写池 GORM 装配失败: %v", err)
	}
	gormR, err := gorm.Open(sqlite.New(sqlite.Config{Conn: rDB}), &gorm.Config{})
	if err != nil {
		t.Fatalf("只读池 GORM 装配失败: %v", err)
	}
	gormReadDB = gormR
	gormDB = gormW
	t.Cleanup(func() { gormReadDB = nil; gormDB = nil })
	probeSetStatsSource(wDB)
	probeSetReadStatsSource(rDB)
	t.Cleanup(func() {
		probeStatsSource.Store(nil)
		probeReadStatsSource.Store(nil)
		probeSplitOn.Store(false)
	})

	// 路由①：无事务 → 只读池
	if got := ReadDBFromContext(context.Background(), gormW); got != gormR {
		t.Fatalf("无事务路由应指向只读池")
	}
	// 路由②：分流关闭（读池为 nil）→ 回退 fallback（基线行为）
	gormReadDB = nil
	if got := ReadDBFromContext(context.Background(), gormW); got != gormW {
		t.Fatalf("分流关闭时路由应回退 fallback")
	}
	gormReadDB = gormR

	// 路由③：ctx 带事务 → 事务连接优先，且事务内读经事务连接读己之写
	tx := gormW.Begin()
	if tx.Error != nil {
		t.Fatalf("开启事务失败: %v", tx.Error)
	}
	ctxTx := context.WithValue(context.Background(), TxKey, tx)
	if got := ReadDBFromContext(ctxTx, gormW); got != tx {
		t.Fatalf("事务内读必须路由到事务连接，不得改道只读池")
	}
	if err := tx.Exec("INSERT INTO split_t (v) VALUES (?)", "in-tx").Error; err != nil {
		t.Fatalf("事务内写入失败: %v", err)
	}
	var cntInTx int64
	if err := ReadDBFromContext(ctxTx, gormW).Raw("SELECT COUNT(*) FROM split_t").Scan(&cntInTx).Error; err != nil {
		t.Fatalf("事务内读失败: %v", err)
	}
	if cntInTx != 1 {
		t.Fatalf("事务内读应经事务连接读己之写（可见 1 行），实际 %d", cntInTx)
	}
	if err := tx.Commit().Error; err != nil {
		t.Fatalf("提交事务失败: %v", err)
	}

	// 提交后只读池可见（WAL 读快照随提交推进）
	var cntRo int64
	if err := gormR.Raw("SELECT COUNT(*) FROM split_t").Scan(&cntRo).Error; err != nil {
		t.Fatalf("只读池读失败: %v", err)
	}
	if cntRo != 1 {
		t.Fatalf("提交后只读池应见 1 行，实际 %d", cntRo)
	}

	// 超时取消：已取消的 ctx 在只读池同样即时生效（上下文经包装层逐层透传，
	// 与写池同构，不因分流改变取消语义）
	ctxCancel, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := rDB.QueryContext(ctxCancel, "SELECT 1"); err == nil {
		t.Fatalf("取消后的只读池查询应即时失败")
	}

	// 双池关闭：包级状态装配后走真 Close（先读后写），两池都不可再用
	if err := Close(); err != nil {
		t.Fatalf("双池关闭失败: %v", err)
	}
	if gormReadDB != nil {
		t.Fatalf("Close 后只读池引用应复位")
	}
	if _, err := rDB.Query("SELECT 1"); err == nil {
		t.Fatalf("只读池应已关闭")
	}
	if _, err := wDB.Query("SELECT 1"); err == nil {
		t.Fatalf("写池应已关闭")
	}

	// 事件流复核：分流启用时 db_conn_open/sql_exec/db_pool_stats/tx_* 按池标注
	entries, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatalf("读事件目录失败: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("应恰好一个事件文件，实际 %d 个", len(entries))
	}
	b, err := os.ReadFile(filepath.Join(outDir, entries[0].Name()))
	if err != nil {
		t.Fatalf("读事件文件失败: %v", err)
	}
	poolEvent := map[string]map[string]bool{} // event -> pool 集合
	poolErrR := false                         // 读池上 err=true 的语句事件（只读拦截证据）
	lastSeq := float64(0)
	for i, ln := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
		var rec map[string]any
		if err := json.Unmarshal([]byte(ln), &rec); err != nil {
			t.Fatalf("第 %d 行非合法 JSON: %v", i+1, err)
		}
		if s, ok := rec["seq"].(float64); !ok || s <= lastSeq {
			t.Fatalf("seq 应单调递增: 行 %d seq=%v", i+1, rec["seq"])
		}
		lastSeq = rec["seq"].(float64)
		ev, _ := rec["event"].(string)
		pl, _ := rec["pool"].(string)
		if pl != "" {
			if poolEvent[ev] == nil {
				poolEvent[ev] = map[string]bool{}
			}
			poolEvent[ev][pl] = true
		}
		if ev == "sql_exec" && pl == poolRead {
			if e, ok := rec["err"].(bool); ok && e {
				poolErrR = true
			}
		}
	}
	for _, ev := range []string{"db_conn_open", "sql_exec", "db_pool_stats"} {
		if !poolEvent[ev][poolWrite] || !poolEvent[ev][poolRead] {
			t.Fatalf("%s 事件应同时覆盖 pool=w 与 pool=r（实际 %v）", ev, poolEvent[ev])
		}
	}
	if !poolEvent["tx_begin"][poolWrite] || !poolEvent["tx_end"][poolWrite] {
		t.Fatalf("事务事件应带 pool=w（实际 %v）", poolEvent["tx_begin"])
	}
	if !poolErrR {
		t.Fatalf("事件流应含只读池 err=true 的拦截证据\n%s", string(b))
	}
}

// TestSQLClassProbeRouterPath「统一访问代理开 + 测点开」的启动/分类路径回归（阶段5
// 实机 RC1a 缺陷：测点包装连接 *database.probeConn 未解包直接断言 *sqlite3.SQLiteConn，
// 分类编译池启动 FATAL「分类连接驱动类型不符」）：按生产装配形态（DriverName 留空，
// newSQLClassifier 按 probe.On() 门控选 probeDriverCName）断言启动验证通过、探针
// 包装连接上编译判定读写正确、边界契约不变、pool:"c"/sql_classify 计量事件齐备
func TestSQLClassProbeRouterPath(t *testing.T) {
	if testing.Short() {
		t.Skip("SQLite 驱动依赖 CGO")
	}
	outDir := t.TempDir()
	probe.ResetForTest(outDir)
	t.Cleanup(func() { probe.ResetForTest("") })

	// 生产装配形态（统一入口 sqlClassifierConfigFromEnv）：DriverName 留空由门控选择
	fixture := newSQLClassFixture(t, func(cfg *sqlClassifierConfig) { cfg.DriverName = "" })
	if fixture.classifier.cfg.DriverName != probeDriverCName {
		t.Fatalf("测点启用时编译池驱动应为 %s，实际 %s", probeDriverCName, fixture.classifier.cfg.DriverName)
	}
	// 统一入口装配同款（ActivateAccessRouter 测点分支）：装入编译池统计源
	probeSetClassStatsSource(fixture.classifier.CompilePool())
	t.Cleanup(func() { probeClassStatsSource.Store(nil) })

	// 启动面读回：探针包装连接经解包后逐连接只读保护生效（钩子强制不受包装影响）
	ctxRB, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	poolConn, err := fixture.classifier.CompilePool().Conn(ctxRB)
	if err != nil {
		t.Fatalf("借编译池连接失败: %v", err)
	}
	if err := poolConn.Raw(func(driverConn any) error {
		sc, err := classifyPoolSQLiteConn(driverConn)
		if err != nil {
			return err
		}
		ro, err := pragmaReadbackInt64(sc, "PRAGMA query_only")
		if err != nil {
			return err
		}
		if ro != 1 {
			return fmt.Errorf("query_only 读回值 %d，非只读模式(1)", ro)
		}
		store, err := pragmaReadbackInt64(sc, "PRAGMA temp_store")
		if err != nil {
			return err
		}
		if store != 2 {
			return fmt.Errorf("temp_store 读回值 %d，非内存模式(2)", store)
		}
		return nil
	}); err != nil {
		t.Fatalf("探针包装连接解包读回失败: %v", err)
	}
	_ = poolConn.Close()

	classify := func(sqlText string) (SQLKind, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return fixture.classifier.Classify(ctx, sqlText)
	}

	// 编译判定：探针包装连接上预编译判定读写正确（互异模板未命中缓存均走真实编译段）
	kind, err := classify("SELECT name FROM class_items WHERE id = ?")
	if err != nil || kind != SQLKindRead {
		t.Fatalf("SELECT 应判定只读，实际 kind=%v err=%v", kind, err)
	}
	kind, err = classify("INSERT INTO class_items (name) VALUES (?)")
	if err != nil || kind != SQLKindWrite {
		t.Fatalf("INSERT 应判定可能写入，实际 kind=%v err=%v", kind, err)
	}
	kind, err = classify("WITH given AS (SELECT ? AS nm) INSERT INTO class_items (name) SELECT nm FROM given RETURNING id")
	if err != nil || kind != SQLKindWrite {
		t.Fatalf("WITH 写入应判定可能写入，实际 kind=%v err=%v", kind, err)
	}

	// 对外契约不变：边界拒绝形态保持（错误分类不受测点包装影响）
	if _, err := classify("PRAGMA query_only"); !errors.Is(err, ErrNativeSQLRejected) {
		t.Fatalf("PRAGMA 应边界拒绝 ErrNativeSQLRejected，实际 %v", err)
	}

	// 计量面：包装层 pool:"c" 连接事件与 sql_classify 分类事件齐备（计量语义不变）
	entries, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatalf("读事件目录失败: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("应恰好一个事件文件，实际 %d 个", len(entries))
	}
	b, err := os.ReadFile(filepath.Join(outDir, entries[0].Name()))
	if err != nil {
		t.Fatalf("读事件文件失败: %v", err)
	}
	connOpenC := false
	classifyKinds := map[string]bool{}
	boundaryReject := false
	lastSeq := float64(0)
	for i, ln := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
		var rec map[string]any
		if err := json.Unmarshal([]byte(ln), &rec); err != nil {
			t.Fatalf("第 %d 行非合法 JSON: %v", i+1, err)
		}
		s, ok := rec["seq"].(float64)
		if !ok || s <= lastSeq {
			t.Fatalf("seq 应单调递增: 行 %d seq=%v", i+1, rec["seq"])
		}
		lastSeq = s
		switch rec["event"] {
		case "db_conn_open":
			if rec["pool"] == poolClass {
				connOpenC = true
			}
		case "sql_classify":
			if k, ok := rec["kind"].(string); ok {
				classifyKinds[k] = true
			}
			if e, ok := rec["err"].(bool); ok && e {
				if msg, ok := rec["err_msg"].(string); ok && strings.Contains(msg, "边界") {
					boundaryReject = true
				}
			}
		}
	}
	if !connOpenC {
		t.Fatalf("事件流应含 pool=%s 的 db_conn_open（编译池计量线）\n%s", poolClass, string(b))
	}
	if !classifyKinds["read"] || !classifyKinds["write"] {
		t.Fatalf("sql_classify 事件应覆盖 read/write（实际 %v）\n%s", classifyKinds, string(b))
	}
	if !boundaryReject {
		t.Fatalf("边界拒绝应产生 err=true 的 sql_classify 事件\n%s", string(b))
	}
}

// TestClassifyPoolSQLiteConnUnwrap 解包通道契约单元断言：真实连接零解包直达、
// 探针包装连接逐层解包到同一底层连接、异型驱动保持既有错误形态（分类器错误分类不变）
func TestClassifyPoolSQLiteConnUnwrap(t *testing.T) {
	if testing.Short() {
		t.Skip("SQLite 驱动依赖 CGO")
	}
	db, err := sql.Open(sqliteMemoryTempDriverName, sqliteDSN(filepath.Join(t.TempDir(), "unwrap.db")))
	if err != nil {
		t.Fatalf("打开真实连接池失败: %v", err)
	}
	defer db.Close()
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatalf("借真实连接失败: %v", err)
	}
	defer conn.Close()
	var real *sqlite3.SQLiteConn
	if err := conn.Raw(func(driverConn any) error {
		sc, err := classifyPoolSQLiteConn(driverConn)
		real = sc
		return err
	}); err != nil {
		t.Fatalf("真实连接零解包应直达: %v", err)
	}
	if real == nil {
		t.Fatalf("真实连接应解析出 *sqlite3.SQLiteConn")
	}

	// 探针包装一层/多层：均解包到同一底层连接
	wrapped := &probeConn{Conn: real, pool: poolClass}
	if got, err := classifyPoolSQLiteConn(wrapped); err != nil || got != real {
		t.Fatalf("探针包装连接应解包到同一底层连接，实际 %v err=%v", got, err)
	}
	nested := &probeConn{Conn: wrapped}
	if got, err := classifyPoolSQLiteConn(nested); err != nil || got != real {
		t.Fatalf("多层包装应逐层解包到同一底层连接，实际 %v err=%v", got, err)
	}

	// 异型驱动：保持既有错误形态
	if _, err := classifyPoolSQLiteConn(struct{}{}); err == nil || !strings.Contains(err.Error(), "分类连接驱动类型不符") {
		t.Fatalf("异型连接应报分类连接驱动类型不符，实际 %v", err)
	}
}
