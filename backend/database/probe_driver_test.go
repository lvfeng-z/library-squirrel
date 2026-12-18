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
