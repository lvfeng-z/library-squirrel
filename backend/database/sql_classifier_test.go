package database

// SQL 语句分类服务与缓存测试（方案阶段2 退出标准逐例断言）：真实 SQLite CGO
// 独立编译池（只读钩子驱动，temp_store=MEMORY + query_only=ON 逐连接强制）+
// 临时文件库。覆盖：普通 SELECT、复杂 WITH 查询及写入（WITH 前缀 INSERT.../
// UPDATE...RETURNING 形态）、带 RETURNING 的语句、不同参数及不同模板、字符串/
// 注释内分号、重复末尾或多语句、连接命令、错误 SQL；并发同键一次编译、互异键
// 受池上限约束、取消/失败/失效代次/LRU/大模板边界、缓存关闭对照、分类池重建
// 只读保护、5.1 口径计量点。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	sqlite3 "github.com/mattn/go-sqlite3"
)

// sqlClassFixture 分类测试装配：临时文件库 + 最小业务表（写钩子驱动 setup 连接
// 保持打开，WAL 生效且贴近生产「业务池与编译池并存」形态）；分类编译池 = 只读
// 钩子驱动单连接（实验起点，mutate 可改容量/开关）
type sqlClassFixture struct {
	dbPath     string
	setupDB    *sql.DB
	classifier *sqlClassifier
}

func newSQLClassFixture(t *testing.T, mutate func(cfg *sqlClassifierConfig)) *sqlClassFixture {
	t.Helper()
	if testing.Short() {
		t.Skip("SQLite 驱动依赖 CGO")
	}
	dbPath := filepath.Join(t.TempDir(), "sql-classifier.db")
	setupDB, err := sql.Open(sqliteMemoryTempDriverName, sqliteDSN(dbPath))
	if err != nil {
		t.Fatalf("打开 setup 池失败: %v", err)
	}
	setupDB.SetMaxOpenConns(1)
	setupDB.SetMaxIdleConns(1)
	ctx := context.Background()
	if _, err := setupDB.ExecContext(ctx,
		"CREATE TABLE class_items (id INTEGER PRIMARY KEY, name TEXT NOT NULL, tag TEXT NOT NULL DEFAULT '')"); err != nil {
		t.Fatalf("建分类测试表失败: %v", err)
	}
	if _, err := setupDB.ExecContext(ctx,
		"CREATE INDEX idx_class_items_tag ON class_items (tag)"); err != nil {
		t.Fatalf("建分类测试索引失败: %v", err)
	}

	cfg := sqlClassifierConfig{
		CompileConns:     1,
		CacheEnabled:     true,
		CacheMaxEntries:  64,
		CacheMaxKeyBytes: 1 << 20,
		DriverName:       sqliteClassDriverName,
		DSN:              sqliteDSN(dbPath),
	}
	if mutate != nil {
		mutate(&cfg)
	}
	cl, err := newSQLClassifier(cfg)
	if err != nil {
		_ = setupDB.Close()
		t.Fatalf("分类器建立失败: %v", err)
	}
	t.Cleanup(func() {
		_ = cl.Close()
		_ = setupDB.Close()
	})
	return &sqlClassFixture{dbPath: dbPath, setupDB: setupDB, classifier: cl}
}

// readbackCompileConn 借一条编译池物理连接读回 query_only/temp_store 保护状态
func readbackCompileConn(t *testing.T, pool *sql.DB) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, err := pool.Conn(ctx)
	if err != nil {
		t.Fatalf("借编译池连接失败: %v", err)
	}
	defer conn.Close()
	if err := conn.Raw(func(driverConn any) error {
		sc, ok := driverConn.(*sqlite3.SQLiteConn)
		if !ok {
			return fmt.Errorf("分类连接驱动类型不符: %T", driverConn)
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
		t.Fatalf("编译池连接只读保护读回失败: %v", err)
	}
}

type sqlClassResult struct {
	kind SQLKind
	err  error
}

func waitClassResult(t *testing.T, ch <-chan sqlClassResult, timeout time.Duration) sqlClassResult {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(timeout):
		t.Fatalf("分类调用 %v 内未返回", timeout)
		return sqlClassResult{}
	}
}

func waitForCond(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("%s（等待超时 %v）", msg, timeout)
}

// TestSQLBoundaryCheck 边界检查逐例断言（纯函数，独立于分类编译与缓存——事务
// 执行路径复用面）：白名单关键字/大小写/前后注释、字符串与引号标识符/注释内
// 分号、可选结尾分号、多语句/重复结尾分号/空语句、连接级命令与事务控制、DDL、
// 非关键字开头、引号未闭合
func TestSQLBoundaryCheck(t *testing.T) {
	accept := []string{
		"SELECT 1",
		"select name from class_items where id = ?",
		"  SELECT\n\tname FROM class_items  ",
		"-- 头注释 ; 分号\nSELECT 1",
		"/* 块注释 ; */ SELECT 1",
		"/* 多行 ; * 嵌套斜杠 // */ SELECT 1",
		"WITH t AS (SELECT 1) SELECT * FROM t",
		"WITH RECURSIVE tree(id) AS (SELECT id FROM class_items WHERE id = ? UNION ALL SELECT c.id FROM class_items c JOIN tree x ON c.id = x.id + 1) SELECT id FROM tree",
		"VALUES (1), (2)",
		"INSERT INTO class_items (name) VALUES (?)",
		"update class_items set tag = ? where id = ? returning id",
		"DELETE FROM class_items WHERE id = ?",
		"REPLACE INTO class_items (id, name) VALUES (?, ?)",
		"WITH given AS (SELECT ? AS nm) INSERT INTO class_items (name) SELECT nm FROM given RETURNING id",
		"WITH picked AS (SELECT id FROM class_items) UPDATE class_items SET tag = 'x' WHERE id IN (SELECT id FROM picked) RETURNING id",
		"SELECT ';'",
		"SELECT 'a;b;c' FROM class_items WHERE id = ?",
		"SELECT 'it''s ; ok' FROM class_items",
		`SELECT "col;name" FROM class_items`,
		`SELECT "col""x;y" FROM class_items`,
		"SELECT [col;x] FROM class_items",
		"SELECT `tick;x` FROM class_items",
		"SELECT 1;",
		"SELECT 1 ; ",
		"SELECT ';' -- 尾注释 ; 分号",
		"SELECT 1 /* 行内 ; 注释 */ FROM class_items",
		"SELECT 1; -- 尾分号后仅注释",
		"DELETE FROM class_items WHERE name = 'a;b' RETURNING id",
	}
	reject := []string{
		"", "   ", "\n\t  ", "-- 仅注释", "/* 仅块注释 */",
		"SELECT 1; SELECT 2",
		"SELECT 1;DROP TABLE class_items",
		"SELECT 1;\nINSERT INTO class_items (name) VALUES ('x')",
		"SELECT 1;;",
		"SELECT 1 ; ;",
		"SELECT '未闭合",
		"SELECT /* 未闭合块注释",
		"PRAGMA foreign_keys = OFF",
		"pragma query_only",
		"PRAGMA temp_store = MEMORY;",
		"ATTACH DATABASE 'x.db' AS aux",
		"attach database 'x' AS aux",
		"DETACH DATABASE aux",
		"detach aux",
		"BEGIN",
		"begin transaction",
		"COMMIT;",
		"ROLLBACK",
		"SAVEPOINT sp",
		"RELEASE sp",
		"VACUUM",
		"vacuum;",
		"ANALYZE",
		"REINDEX",
		"CREATE TABLE t (a INT)",
		"DROP TABLE class_items",
		"EXPLAIN SELECT 1",
		"EXPLAIN QUERY PLAN SELECT 1",
		`"SELECT" 1`,
		"(SELECT 1)",
		"?1",
		"/* 头注释 ; */ PRAGMA foreign_keys",
		"-- 行注释\nBEGIN IMMEDIATE",
	}
	for _, sqlText := range accept {
		if err := checkNativeSQLBoundary(sqlText); err != nil {
			t.Fatalf("应接受的语句被拒绝: %q: %v", sqlText, err)
		}
	}
	for _, sqlText := range reject {
		err := checkNativeSQLBoundary(sqlText)
		if err == nil {
			t.Fatalf("应拒绝的语句被接受: %q", sqlText)
		}
		if !errors.Is(err, ErrNativeSQLRejected) {
			t.Fatalf("拒绝错误应为 ErrNativeSQLRejected: %q: %v", sqlText, err)
		}
	}
}

// TestSQLClassifierKindMatrix 分类判定逐例断言（退出标准）：普通 SELECT、复杂
// WITH 查询及写入、带 RETURNING 的语句、不同参数及不同模板、字符串/注释内分号、
// 连接命令、错误 SQL；同模板复用走缓存零重复编译，失败不缓存可重试，借还闭合
func TestSQLClassifierKindMatrix(t *testing.T) {
	f := newSQLClassFixture(t, nil)
	ctx := context.Background()
	cl := f.classifier

	matrix := []struct {
		name string
		sql  string
		want SQLKind
	}{
		{"普通 SELECT", "SELECT name FROM class_items WHERE id = ?", SQLKindRead},
		{"聚合读", "SELECT COUNT(*) FROM class_items WHERE tag = ?", SQLKindRead},
		{"WITH 查询", "WITH target AS (SELECT id, name FROM class_items WHERE tag = ?) SELECT name FROM target", SQLKindRead},
		{"WITH RECURSIVE 查询", "WITH RECURSIVE tree(id) AS (SELECT id FROM class_items WHERE id = ? UNION ALL SELECT c.id FROM class_items c JOIN tree x ON c.id = x.id + 1) SELECT id FROM tree", SQLKindRead},
		{"VALUES 语句", "VALUES (1), (2)", SQLKindRead},
		{"字符串与注释内分号 SELECT", "SELECT ';' /* ; */ FROM class_items WHERE id = ?", SQLKindRead},
		{"INSERT", "INSERT INTO class_items (name) VALUES (?)", SQLKindWrite},
		{"UPDATE RETURNING", "UPDATE class_items SET tag = ? WHERE id = ? RETURNING id", SQLKindWrite},
		{"DELETE RETURNING", "DELETE FROM class_items WHERE id = ? RETURNING id", SQLKindWrite},
		{"REPLACE", "REPLACE INTO class_items (id, name) VALUES (?, ?)", SQLKindWrite},
		{"WITH 前缀 INSERT RETURNING", "WITH given AS (SELECT ? AS nm) INSERT INTO class_items (name) SELECT nm FROM given RETURNING id", SQLKindWrite},
		{"WITH 前缀 UPDATE RETURNING", "WITH picked AS (SELECT id FROM class_items WHERE tag = ?) UPDATE class_items SET tag = 'wx' WHERE id IN (SELECT id FROM picked) RETURNING id", SQLKindWrite},
	}
	for i, c := range matrix {
		kind, err := cl.Classify(ctx, c.sql)
		if err != nil {
			t.Fatalf("第 %d 例 %s 分类失败: %v", i+1, c.name, err)
		}
		if kind != c.want {
			t.Fatalf("第 %d 例 %s 分类不符: 应为 %v，实际 %v", i+1, c.name, c.want, kind)
		}
	}
	if got := cl.Stats(); got.CompileCount != int64(len(matrix)) {
		t.Fatalf("互异模板应逐例编译分类，实际 %d/%d", got.CompileCount, len(matrix))
	}

	// 同模板复执行 → 缓存命中零重复编译（同模板不同绑定值共享分类：绑定参数
	// 与语句文本分离，分类键只有参数化文本本身——决策5）
	before := cl.Stats()
	if kind, err := cl.Classify(ctx, matrix[0].sql); err != nil || kind != SQLKindRead {
		t.Fatalf("缓存命中复分类不符: %v %v", kind, err)
	}
	after := cl.Stats()
	if after.CompileCount != before.CompileCount || after.Cache.Hits != before.Cache.Hits+1 {
		t.Fatalf("同模板应缓存命中（编译 %d→%d 命中 %d→%d）",
			before.CompileCount, after.CompileCount, before.Cache.Hits, after.Cache.Hits)
	}

	// 不同模板分别分类：占位符数量/结构不同即不同键（动态 IN 按长度区分）
	in2 := "SELECT id FROM class_items WHERE tag IN (?, ?)"
	in3 := "SELECT id FROM class_items WHERE tag IN (?, ?, ?)"
	for _, sqlText := range []string{in2, in3} {
		if _, err := cl.Classify(ctx, sqlText); err != nil {
			t.Fatalf("动态 IN 模板分类失败: %v", err)
		}
	}
	got := cl.Stats()
	if got.CompileCount != int64(len(matrix))+2 || got.Cache.Entries != len(matrix)+2 {
		t.Fatalf("不同模板应分别入缓存（编译 %d 缓存条目 %d）", got.CompileCount, got.Cache.Entries)
	}

	// 边界拒绝在分类层先行：连接级命令拒绝且零编译、不进缓存
	statsBefore := cl.Stats()
	if _, err := cl.Classify(ctx, "PRAGMA foreign_keys = OFF"); !errors.Is(err, ErrNativeSQLRejected) {
		t.Fatalf("连接级命令应被边界检查拒绝，实际: %v", err)
	}
	if _, err := cl.Classify(ctx, "SELECT 1; INSERT INTO class_items (name) VALUES ('x')"); !errors.Is(err, ErrNativeSQLRejected) {
		t.Fatalf("多语句应被边界检查拒绝，实际: %v", err)
	}
	statsAfter := cl.Stats()
	if statsAfter.CompileCount != statsBefore.CompileCount ||
		statsAfter.PrepareCount != statsBefore.PrepareCount ||
		statsAfter.Cache.Entries != statsBefore.Cache.Entries {
		t.Fatalf("边界拒绝不得触碰编译与缓存（编译 %d→%d 预编译 %d→%d 条目 %d→%d）",
			statsBefore.CompileCount, statsAfter.CompileCount,
			statsBefore.PrepareCount, statsAfter.PrepareCount,
			statsBefore.Cache.Entries, statsAfter.Cache.Entries)
	}
	if statsAfter.BoundaryCount != statsBefore.BoundaryCount+2 {
		t.Fatalf("边界拒绝应计数 %d→%d", statsBefore.BoundaryCount, statsAfter.BoundaryCount)
	}

	// 错误 SQL：白名单形态但编译失败 → 分类错误与执行失败分别返回、不缓存、
	// 重试重新编译、借还闭合
	badSQL := "SELECT * FROM no_such_table_xyz"
	if _, err := cl.Classify(ctx, badSQL); err == nil {
		t.Fatalf("错误 SQL 分类应报错")
	} else if !errors.Is(err, ErrSQLClassify) {
		t.Fatalf("分类失败错误应为 ErrSQLClassify，实际: %v", err)
	}
	failBefore := cl.Stats()
	if _, err := cl.Classify(ctx, badSQL); err == nil {
		t.Fatalf("失败结果不得入缓存（重试应再次报错）")
	}
	failAfter := cl.Stats()
	// 「重试重新编译」在计量上表现为预编译再尝试（CompileCount 只计成功编译，
	// 失败语句每次都重新走编译连接）
	if failAfter.CompileCount != failBefore.CompileCount || failAfter.PrepareCount != failBefore.PrepareCount+1 {
		t.Fatalf("失败重试应重新预编译（编译 %d→%d 预编译 %d→%d）",
			failBefore.CompileCount, failAfter.CompileCount,
			failBefore.PrepareCount, failAfter.PrepareCount)
	}
	if failAfter.Cache.Entries != failBefore.Cache.Entries {
		t.Fatalf("失败结果不得写入缓存（条目 %d→%d）", failBefore.Cache.Entries, failAfter.Cache.Entries)
	}
	final := cl.Stats()
	if final.CompileConnsInUse != 0 || final.CompileConnsPeak > int64(final.CompileConns) {
		t.Fatalf("编译连接借还应闭合且不超上限（InUse=%d Peak=%d 上限=%d）",
			final.CompileConnsInUse, final.CompileConnsPeak, final.CompileConns)
	}
}

// TestSQLClassifierConcurrentSameKey 并发同键只编译一次：占用编译连接令首个未命中
// 的共享作业悬挂，其余 7 个并发调用全部合并等待同一结果；释放后一次编译完成、
// 全部得到一致判定
func TestSQLClassifierConcurrentSameKey(t *testing.T) {
	f := newSQLClassFixture(t, nil)
	ctx := context.Background()
	key := "WITH target AS (SELECT id FROM class_items WHERE tag = ?) SELECT id FROM target"

	// 占住唯一编译连接：共享作业已登记但借不到连接，等待窗口确定
	holdCtx, releaseHold := context.WithCancel(context.Background())
	defer releaseHold()
	holdConn, err := f.classifier.CompilePool().Conn(holdCtx)
	if err != nil {
		t.Fatalf("占用编译连接失败: %v", err)
	}

	const n = 8
	results := make(chan sqlClassResult, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			kind, err := f.classifier.Classify(ctx, key)
			results <- sqlClassResult{kind, err}
		}()
	}
	// 等待全部调用方登记/入队（作业被连接占用悬挂，不会提前完成）
	waitForCond(t, 2*time.Second, func() bool {
		return f.classifier.Stats().MergeWaits == n-1
	}, "并发调用方未全部合并到共享作业")

	_ = holdConn.Close()
	releaseHold()
	wg.Wait()
	close(results)
	for r := range results {
		if r.err != nil {
			t.Fatalf("并发同键分类失败: %v", r.err)
		}
		if r.kind != SQLKindRead {
			t.Fatalf("并发同键分类结果应为读，实际 %v", r.kind)
		}
	}
	stats := f.classifier.Stats()
	if stats.CompileCount != 1 {
		t.Fatalf("并发同键应只编译一次，实际 %d", stats.CompileCount)
	}
	if stats.MergeWaits != n-1 {
		t.Fatalf("同键合并等待应 %d 个等待者，实际 %d", n-1, stats.MergeWaits)
	}
	if stats.CompileConnsPeak > int64(stats.CompileConns) || stats.CompileConnsInUse != 0 {
		t.Fatalf("编译连接占用应受上限约束且归零（Peak=%d InUse=%d 上限=%d）",
			stats.CompileConnsPeak, stats.CompileConnsInUse, stats.CompileConns)
	}
	// 合并完成后入缓存：再次分类走命中
	before := f.classifier.Stats()
	if _, err := f.classifier.Classify(ctx, key); err != nil {
		t.Fatalf("合并后复分类失败: %v", err)
	}
	after := f.classifier.Stats()
	if after.CompileCount != before.CompileCount || after.Cache.Hits != before.Cache.Hits+1 {
		t.Fatalf("合并后应缓存命中（编译 %d→%d 命中 %d→%d）",
			before.CompileCount, after.CompileCount, before.Cache.Hits, after.Cache.Hits)
	}
}

// TestSQLClassifierDistinctKeysPoolCap 互异键并发受编译池上限约束：单连接下 6 个
// 互异模板并发分类全部成功（串行借还）、峰值占用恰为上限、借还闭合
func TestSQLClassifierDistinctKeysPoolCap(t *testing.T) {
	f := newSQLClassFixture(t, nil)
	ctx := context.Background()

	const n = 6
	results := make(chan sqlClassResult, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(seq int) {
			defer wg.Done()
			q := fmt.Sprintf("UPDATE class_items SET tag = 'k%d' WHERE id = ?", seq)
			kind, err := f.classifier.Classify(ctx, q)
			results <- sqlClassResult{kind, err}
		}(i)
	}
	wg.Wait()
	close(results)
	for r := range results {
		if r.err != nil {
			t.Fatalf("互异键并发分类失败: %v", r.err)
		}
		if r.kind != SQLKindWrite {
			t.Fatalf("互异键并发分类应为写，实际 %v", r.kind)
		}
	}
	stats := f.classifier.Stats()
	if stats.CompileCount != n || stats.ConnWaitCount != n {
		t.Fatalf("互异键应逐键编译（编译 %d 连接等待 %d）", stats.CompileCount, stats.ConnWaitCount)
	}
	if stats.CompileConnsPeak != int64(stats.CompileConns) {
		t.Fatalf("单连接池峰值占用应恰为 1，实际 %d", stats.CompileConnsPeak)
	}
	if stats.CompileConnsInUse != 0 {
		t.Fatalf("编译连接应全部归还，InUse=%d", stats.CompileConnsInUse)
	}
}

// TestSQLClassifierCancelWhileConnHeld 取消传播：编译连接被占用时，等待分类的
// 调用方取消即时返回自身取消错误，不影响共享作业继续排队；作业完成后同键命中
func TestSQLClassifierCancelWhileConnHeld(t *testing.T) {
	f := newSQLClassFixture(t, nil)
	key := "SELECT COUNT(*) FROM class_items WHERE tag = 'cancel-case'"

	holdCtx, releaseHold := context.WithCancel(context.Background())
	defer releaseHold()
	holdConn, err := f.classifier.CompilePool().Conn(holdCtx)
	if err != nil {
		t.Fatalf("占用编译连接失败: %v", err)
	}
	defer func() { _ = holdConn.Close() }()

	ctx1, cancel1 := context.WithCancel(context.Background())
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	res1 := make(chan sqlClassResult, 1)
	res2 := make(chan sqlClassResult, 1)
	go func() {
		kind, err := f.classifier.Classify(ctx1, key)
		res1 <- sqlClassResult{kind, err}
	}()
	go func() {
		kind, err := f.classifier.Classify(ctx2, key)
		res2 <- sqlClassResult{kind, err}
	}()
	time.Sleep(150 * time.Millisecond) // 两个调用完成登记并进入等待

	cancel1()
	r1 := waitClassResult(t, res1, 2*time.Second)
	if r1.err == nil || !errors.Is(r1.err, context.Canceled) || !errors.Is(r1.err, ErrSQLClassify) {
		t.Fatalf("取消的等待者应返回取消错误（ErrSQLClassify+context.Canceled），实际: %v", r1.err)
	}
	cancel2()
	r2 := waitClassResult(t, res2, 2*time.Second)
	if r2.err == nil || !errors.Is(r2.err, context.Canceled) {
		t.Fatalf("第二个等待者取消应同样返回，实际: %v", r2.err)
	}

	// 取消不影响共享作业：释放连接后作业继续完成并写入缓存
	_ = holdConn.Close()
	releaseHold()
	waitForCond(t, 2*time.Second, func() bool {
		return f.classifier.Stats().CompileCount == 1
	}, "释放连接后共享编译作业未完成")
	if kind, err := f.classifier.Classify(context.Background(), key); err != nil || kind != SQLKindRead {
		t.Fatalf("作业完成后同键应缓存命中: %v %v", kind, err)
	}
	stats := f.classifier.Stats()
	if stats.CompileCount != 1 {
		t.Fatalf("取消路径不得产生额外编译，实际 %d", stats.CompileCount)
	}
	if stats.Canceled < 2 || stats.MergeWaits != 1 {
		t.Fatalf("取消/合并计数不符（取消=%d 合并=%d）", stats.Canceled, stats.MergeWaits)
	}
}

// TestSQLClassifierEpochInvalidate 失效代次：Invalidate 后同键重新分类；在途旧
// 代次作业的结果不消费不写入新代次，调用方按新代次重查后重新编译写入
func TestSQLClassifierEpochInvalidate(t *testing.T) {
	f := newSQLClassFixture(t, nil)
	ctx := context.Background()
	key := "SELECT name FROM class_items WHERE tag = 'epoch-case'"

	if kind, err := f.classifier.Classify(ctx, key); err != nil || kind != SQLKindRead {
		t.Fatalf("代次 0 分类失败: %v %v", kind, err)
	}
	if _, err := f.classifier.Classify(ctx, key); err != nil {
		t.Fatalf("代次 0 命中失败: %v", err)
	}

	f.classifier.Invalidate()
	stats := f.classifier.Stats()
	if stats.Generation != 1 || stats.Cache.Entries != 0 {
		t.Fatalf("Invalidate 应换代次并清空缓存（代次 %d 条目 %d）", stats.Generation, stats.Cache.Entries)
	}
	if kind, err := f.classifier.Classify(ctx, key); err != nil || kind != SQLKindRead {
		t.Fatalf("换代次后重分类失败: %v %v", kind, err)
	}
	if got := f.classifier.Stats(); got.CompileCount != 2 {
		t.Fatalf("换代次后同键应重新编译，实际编译 %d", got.CompileCount)
	}

	// 在途旧代次作业：占用唯一编译连接 → 发起 key2 分类（排队）→ 期间换代次 →
	// 释放连接。旧代次作业完成后结果不写入缓存（staleDrops），调用方按新代次
	// 重查并重新编译
	key2 := "SELECT id FROM class_items WHERE tag = 'epoch-case-2'"
	holdCtx, releaseHold := context.WithCancel(context.Background())
	defer releaseHold()
	holdConn, err := f.classifier.CompilePool().Conn(holdCtx)
	if err != nil {
		t.Fatalf("占用编译连接失败: %v", err)
	}
	res := make(chan sqlClassResult, 1)
	go func() {
		kind, err := f.classifier.Classify(ctx, key2)
		res <- sqlClassResult{kind, err}
	}()
	time.Sleep(150 * time.Millisecond)
	f.classifier.Invalidate()
	_ = holdConn.Close()
	releaseHold()

	r := waitClassResult(t, res, 3*time.Second)
	if r.err != nil || r.kind != SQLKindRead {
		t.Fatalf("在途换代次后调用方应按新代次重新分类成功: %v %v", r.kind, r.err)
	}
	final := f.classifier.Stats()
	if final.StaleDrops != 1 {
		t.Fatalf("旧代次作业结果应放弃写入缓存（staleDrops=%d）", final.StaleDrops)
	}
	if final.CompileCount != 4 {
		t.Fatalf("代次隔离下总编译数应为 4（key1×2 + key2×2），实际 %d", final.CompileCount)
	}
	if _, err := f.classifier.Classify(ctx, key2); err != nil {
		t.Fatalf("新代次结果应入缓存命中: %v", err)
	}
	if got := f.classifier.Stats(); got.CompileCount != 4 {
		t.Fatalf("新代次复分类应命中不再编译，实际编译 %d", got.CompileCount)
	}
}

// TestSQLClassifierLRUEviction LRU 容量淘汰：按最近使用时间淘汰，命中刷新顺序
func TestSQLClassifierLRUEviction(t *testing.T) {
	f := newSQLClassFixture(t, func(cfg *sqlClassifierConfig) {
		cfg.CacheMaxEntries = 2
	})
	ctx := context.Background()
	k1 := "SELECT id FROM class_items WHERE tag = 'lru-1'"
	k2 := "SELECT id FROM class_items WHERE tag = 'lru-2'"
	k3 := "SELECT id FROM class_items WHERE tag = 'lru-3'"

	for _, key := range []string{k1, k2, k1} { // k1 命中刷新 → LRU 尾为 k2
		if _, err := f.classifier.Classify(ctx, key); err != nil {
			t.Fatalf("LRU 预热分类失败: %v", err)
		}
	}
	if _, err := f.classifier.Classify(ctx, k3); err != nil { // 超 2 项 → 淘汰 k2
		t.Fatalf("LRU 淘汰触发分类失败: %v", err)
	}
	stats := f.classifier.Stats()
	if stats.Cache.Entries != 2 || stats.Cache.Evictions != 1 {
		t.Fatalf("容量 2 应淘汰 1 条（条目 %d 淘汰 %d）", stats.Cache.Entries, stats.Cache.Evictions)
	}
	before := f.classifier.Stats()
	if _, err := f.classifier.Classify(ctx, k1); err != nil { // k1 未被淘汰 → 命中
		t.Fatalf("最近使用的 k1 应保留: %v", err)
	}
	after := f.classifier.Stats()
	if after.CompileCount != before.CompileCount || after.Cache.Hits != before.Cache.Hits+1 {
		t.Fatalf("k1 应缓存命中（编译 %d→%d）", before.CompileCount, after.CompileCount)
	}
	if _, err := f.classifier.Classify(ctx, k2); err != nil { // k2 已淘汰 → 重新编译
		t.Fatalf("k2 重新分类失败: %v", err)
	}
	if got := f.classifier.Stats(); got.CompileCount != before.CompileCount+1 {
		t.Fatalf("被淘汰的 k2 应重新编译，实际编译 %d→%d", before.CompileCount, got.CompileCount)
	}
}

// TestSQLClassifierOversizeNotCached 大模板边界：单条键超出字节预算时当次分类、
// 执行照常可用，但不加入缓存（超限计数），重复分类重新编译
func TestSQLClassifierOversizeNotCached(t *testing.T) {
	f := newSQLClassFixture(t, func(cfg *sqlClassifierConfig) {
		cfg.CacheMaxEntries = 16
		cfg.CacheMaxKeyBytes = 128
	})
	ctx := context.Background()
	long := "SELECT name FROM class_items WHERE id = ? /* " + strings.Repeat("x", 200) + " */"
	if len(long) <= 128 {
		t.Fatalf("测试模板应超出字节预算，实际 %d", len(long))
	}
	for i := 0; i < 2; i++ {
		kind, err := f.classifier.Classify(ctx, long)
		if err != nil || kind != SQLKindRead {
			t.Fatalf("超限模板第 %d 次分类失败: %v %v", i+1, kind, err)
		}
	}
	stats := f.classifier.Stats()
	if stats.CompileCount != 2 || stats.Cache.Entries != 0 || stats.Cache.OverLimit != 2 {
		t.Fatalf("超限模板应逐次编译不入缓存（编译 %d 条目 %d 超限 %d）",
			stats.CompileCount, stats.Cache.Entries, stats.Cache.OverLimit)
	}
	// 正常尺寸模板不受影响，照常入缓存
	if _, err := f.classifier.Classify(ctx, "SELECT id FROM class_items WHERE id = ?"); err != nil {
		t.Fatalf("正常模板分类失败: %v", err)
	}
	if got := f.classifier.Stats(); got.Cache.Entries != 1 {
		t.Fatalf("正常模板应入缓存，实际条目 %d", got.Cache.Entries)
	}
}

// TestSQLClassifierCacheDisabled 缓存关闭对照：关闭后顺序复分类每次都走真实编译
// 路径（零命中、零缓存条目），并发同键合并等待保留（编译池资源纪律与缓存无关）
func TestSQLClassifierCacheDisabled(t *testing.T) {
	f := newSQLClassFixture(t, func(cfg *sqlClassifierConfig) {
		cfg.CacheEnabled = false
	})
	ctx := context.Background()
	key := "SELECT name FROM class_items WHERE tag = 'cache-off'"

	for i := 0; i < 2; i++ {
		kind, err := f.classifier.Classify(ctx, key)
		if err != nil || kind != SQLKindRead {
			t.Fatalf("缓存关闭第 %d 次分类失败: %v %v", i+1, kind, err)
		}
	}
	stats := f.classifier.Stats()
	if stats.CacheEnabled || stats.CompileCount != 2 || stats.Cache.Entries != 0 || stats.Cache.Hits != 0 {
		t.Fatalf("缓存关闭应走全编译路径（enabled=%v 编译 %d 条目 %d 命中 %d）",
			stats.CacheEnabled, stats.CompileCount, stats.Cache.Entries, stats.Cache.Hits)
	}

	// 并发同键合并仍生效（资源纪律）：缓存关闭下晚到者无法走缓存命中，若首个作业
	// 先于晚到者完成会触发二次编译——占住唯一编译连接令共享作业悬挂，晚到者必然
	// 合并进同一作业（与 TestSQLClassifierConcurrentSameKey 同手法，消除晚到时序
	// 偶然性）
	holdCtx, releaseHold := context.WithCancel(context.Background())
	defer releaseHold()
	holdConn, err := f.classifier.CompilePool().Conn(holdCtx)
	if err != nil {
		t.Fatalf("占用编译连接失败: %v", err)
	}
	const n = 4
	results := make(chan sqlClassResult, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			kind, err := f.classifier.Classify(ctx, key)
			results <- sqlClassResult{kind, err}
		}()
	}
	// 等待全部调用方登记/入队（作业被连接占用悬挂，不会提前完成）
	waitForCond(t, 2*time.Second, func() bool {
		return f.classifier.Stats().MergeWaits == n-1
	}, "并发调用方未全部合并到共享作业")

	_ = holdConn.Close()
	releaseHold()
	wg.Wait()
	close(results)
	for r := range results {
		if r.err != nil || r.kind != SQLKindRead {
			t.Fatalf("缓存关闭并发分类失败: %v %v", r.kind, r.err)
		}
	}
	if got := f.classifier.Stats(); got.CompileCount != 3 || got.MergeWaits != n-1 {
		t.Fatalf("缓存关闭并发同键应合并一次编译（编译 %d 合并 %d）", got.CompileCount, got.MergeWaits)
	}
}

// TestSQLClassifierPoolRebuildProtection 分类池重建只读保护验证：连接钩子逐连接
// 强制 temp_store=MEMORY + query_only=ON；query_only 连接可预编译写语句（WAL 与
// RETURNING 形态兼容）；归还即销毁（MaxIdleConns=0）后重建连接仍带完整保护
func TestSQLClassifierPoolRebuildProtection(t *testing.T) {
	f := newSQLClassFixture(t, nil)
	pool := f.classifier.CompilePool()
	if pool == f.setupDB {
		t.Fatalf("编译池必须独立于业务 setup 池")
	}

	// 只读连接预编译写语句兼容（分类能力的核心前提）
	writeSQL := []string{
		"INSERT INTO class_items (name) VALUES (?)",
		"UPDATE class_items SET tag = ? WHERE id = ? RETURNING id",
		"WITH given AS (SELECT ? AS nm) INSERT INTO class_items (name) SELECT nm FROM given RETURNING id",
	}
	for _, sqlText := range writeSQL {
		kind, err := f.classifier.Classify(context.Background(), sqlText)
		if err != nil || kind != SQLKindWrite {
			t.Fatalf("query_only 连接预编译写语句失败: %q: %v %v", sqlText, kind, err)
		}
	}

	// 池重建保护：归还即销毁后，重建的物理连接经同一钩子恢复只读保护
	pool.SetMaxIdleConns(0) // 连接归还即销毁，下次借出为新建物理连接
	readbackCompileConn(t, pool)
	readbackCompileConn(t, pool)
	// 重建连接上分类能力保持
	kind, err := f.classifier.Classify(context.Background(), "DELETE FROM class_items WHERE id = ? RETURNING id")
	if err != nil || kind != SQLKindWrite {
		t.Fatalf("重建连接上分类失败: %v %v", kind, err)
	}
	stats := f.classifier.Stats()
	if stats.CompileConnsInUse != 0 {
		t.Fatalf("重建验证后编译连接应全部归还，InUse=%d", stats.CompileConnsInUse)
	}
}

// TestSQLClassifierClose 关闭语义：等待中的调用方按关闭错误即时解除等待；关闭后
// 新调用即时失败；重复关闭幂等
func TestSQLClassifierClose(t *testing.T) {
	f := newSQLClassFixture(t, nil)
	key := "SELECT COUNT(*) FROM class_items WHERE tag = 'close-case'"

	holdCtx, releaseHold := context.WithCancel(context.Background())
	defer releaseHold()
	holdConn, err := f.classifier.CompilePool().Conn(holdCtx)
	if err != nil {
		t.Fatalf("占用编译连接失败: %v", err)
	}
	res := make(chan sqlClassResult, 1)
	go func() {
		kind, err := f.classifier.Classify(context.Background(), key)
		res <- sqlClassResult{kind, err}
	}()
	time.Sleep(150 * time.Millisecond)

	if err := f.classifier.Close(); err != nil {
		t.Fatalf("关闭分类器失败: %v", err)
	}
	r := waitClassResult(t, res, 2*time.Second)
	if r.err == nil || !errors.Is(r.err, ErrSQLClassify) {
		t.Fatalf("关闭应解除等待并返回分类错误，实际: %v", r.err)
	}
	if _, err := f.classifier.Classify(context.Background(), key); !errors.Is(err, ErrSQLClassify) {
		t.Fatalf("关闭后新调用应即时失败，实际: %v", err)
	}
	_ = holdConn.Close() // 连接池已关闭，归还错误忽略
	releaseHold()
	if err := f.classifier.Close(); err != nil {
		t.Fatalf("重复关闭应幂等，实际: %v", err)
	}
}

// TestSQLClassifierMetricsSnapshot 计量点（5.1 口径）：分类耗时、取得编译连接
// 等待、预编译、语句释放、端到端、失败/取消/边界计数与缓存统计一致；编译连接
// 等待独立于业务池等待（业务池零等待增量）
func TestSQLClassifierMetricsSnapshot(t *testing.T) {
	f := newSQLClassFixture(t, nil)
	ctx := context.Background()

	businessWaitBaseline := f.setupDB.Stats().WaitCount
	readA := "SELECT name FROM class_items WHERE tag = 'metrics-a'"
	readB := "SELECT name FROM class_items WHERE tag = 'metrics-b'"
	badSQL := "SELECT * FROM no_such_table_metrics"
	// 序列：A 编译 → A 命中 → B 编译 → 边界拒绝 → 错误 SQL 失败 → 预取消 ctx
	if _, err := f.classifier.Classify(ctx, readA); err != nil {
		t.Fatalf("metrics A 分类失败: %v", err)
	}
	if _, err := f.classifier.Classify(ctx, readA); err != nil {
		t.Fatalf("metrics A 命中失败: %v", err)
	}
	if _, err := f.classifier.Classify(ctx, readB); err != nil {
		t.Fatalf("metrics B 分类失败: %v", err)
	}
	if _, err := f.classifier.Classify(ctx, "PRAGMA foreign_keys = OFF"); !errors.Is(err, ErrNativeSQLRejected) {
		t.Fatalf("边界拒绝缺失: %v", err)
	}
	if _, err := f.classifier.Classify(ctx, badSQL); !errors.Is(err, ErrSQLClassify) {
		t.Fatalf("错误 SQL 分类失败缺失: %v", err)
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	// 预取消 ctx 用未缓存模板：缓存命中为瞬时映射操作不看 ctx（设计行为——取消
	// 语义体现在编译连接等待段，命中后由调用方执行段自然失败）
	cancelKey := "SELECT tag FROM class_items WHERE tag = 'metrics-cancel'"
	if _, err := f.classifier.Classify(canceledCtx, cancelKey); !errors.Is(err, context.Canceled) {
		t.Fatalf("预取消 ctx 应即时取消，实际: %v", err)
	}
	// 已登记的共享作业与调用方取消解耦：它以独立 ctx 完成借还（方案 3.2 作业
	// 生命周期），等待其收口后再取快照，避免与后台编译竞态
	waitForCond(t, 2*time.Second, func() bool {
		s := f.classifier.Stats()
		return s.CompileConnsInUse == 0 && s.ConnWaitCount == 4 && s.PrepareCount == 4
	}, "已登记作业未按预期收口（取消调用方的后台编译）")

	stats := f.classifier.Stats()
	if stats.ClassifyCount != 6 {
		t.Fatalf("端到端分类请求数应为 6，实际 %d", stats.ClassifyCount)
	}
	// 计数口径：A/B/cancelKey 成功编译 3 次（cancelKey 的作业在后台完成）、badSQL
	// 预编译失败 1 次；连接等待 4 次（含后台作业）、语句释放 3 次
	if stats.CompileCount != 3 || stats.ConnWaitCount != 4 || stats.PrepareCount != 4 || stats.ReleaseCount != 3 {
		t.Fatalf("编译分段计数不符（编译 %d 连接等待 %d 预编译 %d 释放 %d）",
			stats.CompileCount, stats.ConnWaitCount, stats.PrepareCount, stats.ReleaseCount)
	}
	// 单次快速操作的毫秒读数受时钟粒度量化（本机 Windows 单调钟粒度 ~0.5ms，
	// 实测单次完整分类可在一个跳变内完成）——单次读数断言非负；可计量性由下方
	// 累计口径（批量编译跨时钟跳变）断言
	if stats.ClassifyMs < 0 || stats.PrepareMs < 0 || stats.ConnWaitMs < 0 || stats.ReleaseMs < 0 {
		t.Fatalf("耗时计量不得为负（端到端 %v 预编译 %v 连接等待 %v 释放 %v）",
			stats.ClassifyMs, stats.PrepareMs, stats.ConnWaitMs, stats.ReleaseMs)
	}
	if stats.MergeWaits != 0 || stats.BoundaryCount != 1 || stats.Failures != 1 || stats.Canceled != 1 {
		t.Fatalf("失败/取消/边界/合并计数不符（合并 %d 边界 %d 失败 %d 取消 %d）",
			stats.MergeWaits, stats.BoundaryCount, stats.Failures, stats.Canceled)
	}
	if stats.Generation != 0 || stats.StaleDrops != 0 {
		t.Fatalf("无换代次场景代次/丢弃计数应为零（代次 %d 丢弃 %d）", stats.Generation, stats.StaleDrops)
	}
	if stats.CompileConnsInUse != 0 || stats.CompileConnsPeak != 1 {
		t.Fatalf("编译连接占用应闭合（InUse=%d Peak=%d）", stats.CompileConnsInUse, stats.CompileConnsPeak)
	}
	if !stats.CacheEnabled || stats.Cache.Hits != 1 || stats.Cache.Entries != 3 ||
		stats.Cache.KeyBytes != int64(len(readA)+len(readB)+len(cancelKey)) {
		t.Fatalf("缓存统计不符（命中 %d 条目 %d 字节 %d）",
			stats.Cache.Hits, stats.Cache.Entries, stats.Cache.KeyBytes)
	}
	if got := f.setupDB.Stats().WaitCount; got != businessWaitBaseline {
		t.Fatalf("分类编译连接等待不得计入业务池等待（业务池等待 %d→%d）", businessWaitBaseline, got)
	}

	// 累计口径可计量：批量互异模板编译的累计端到端耗时跨越时钟跳变，读数为正
	//（分段毫秒在本机粒度下可能整批量化为 0——分段以计数为准，见下方 PrepareCount/
	// ReleaseCount 断言；时长归因短板由阶段5 的窗口级墙钟与池级统计承担）
	for i := 0; i < 40; i++ {
		q := fmt.Sprintf("SELECT id FROM class_items WHERE tag = 'metrics-batch-%d'", i)
		if _, err := f.classifier.Classify(ctx, q); err != nil {
			t.Fatalf("批量分类 %d 失败: %v", i, err)
		}
	}
	// Windows 单调钟粒度下，固定 40 次批量仍可能全部落在同一个时钟跳变内（实测累计为 0）。
	// 继续追加互异模板直到读数跨过跳变（上限 3 秒），保持"可计量"的原断言语义而不是放宽为
	// 恒真；正常情况下通常只需追几次。
	batch := f.classifier.Stats()
	deadline := time.Now().Add(3 * time.Second)
	for i := 40; batch.ClassifyMs <= 0 && time.Now().Before(deadline); i++ {
		q := fmt.Sprintf("SELECT id FROM class_items WHERE tag = 'metrics-batch-%d'", i)
		if _, err := f.classifier.Classify(ctx, q); err != nil {
			t.Fatalf("批量分类 %d 失败: %v", i, err)
		}
		batch = f.classifier.Stats()
	}
	if batch.ClassifyMs <= 0 {
		t.Fatalf("批量编译后累计端到端耗时应为正，实际 %v（已追加至 %v）", batch.ClassifyMs, time.Now())
	}
}
