package database

// 测点启用路径的运行时冒烟：包装驱动真实执行建表/写入/查询/事务并产出事件流，
// 同时复核语句结果与未启用时一致（行为不变）。不经 Init 的门控选择——Init 的
// once 进程级一次性，测试间会竞争；此处直接以包装驱动名建独立 *sql.DB 验证包装链。

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/library-squirrel/backend/base/probe"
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
