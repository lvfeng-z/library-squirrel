package database

// 统一数据库访问代理测试。上半部（TestAccessRouterPrototype*）为阶段1 原型验证：
// 在测试内代理类型 + stub 分类器上验证路由接法成立性，生产文件零改动（阶段1 交付
// 形态不变）。下半部（TestAccessRouterProduction*）为阶段3 生产实现测试：真实
// accessRouter + sqlClassifier（阶段2 分类服务）+ 真实双池，覆盖路由矩阵、开关组合
// （新代理×旧分流）下代表性调用面的物理池身份、ActivateAccessRouter 生产装配路径与
// Close 收尾；事务契约与原生边界矩阵在 access_router_tx_test.go。
//
// 真实 SQLite CGO 驱动 + 临时文件库；写池/只读池复用本包已注册的连接钩子驱动（写池
// temp_store=MEMORY，只读池追加 query_only=ON 物理防线）。代理按「回调标注 → 事务
// 恢复 → SQLite 语句分类」三级选择实际执行连接，并验证 RETURNING 行保真、驱动错误
// 透传、事务连接稳定与独立编译连接借还闭合。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sqlite3 "github.com/mattn/go-sqlite3"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// protoRouteKind 原型的单次执行路由性质：回调层能确定的已知性质（读/写），
// 或需 SQLite 语句分类的原生未知性质
type protoRouteKind uint8

const (
	protoRouteUnknown protoRouteKind = iota
	protoRouteRead
	protoRouteWrite
)

// protoRouteKindKey 回调层路由标注的 context 载体。标注回调把每次执行的性质写入该次
// 执行自身的 Statement.Context（随执行实例克隆），不落全局共享的 Config/Statement，
// 一次查询选中的路由不会遗留到后续链式查询
type protoRouteKindKey struct{}

// protoCtxMarkerKey 原型观测用 context 标记：验证业务 ctx 经 WithContext 一路传递到
// 代理的连接选择层
type protoCtxMarkerKey struct{}

// installProtoRouteMarks 在 GORM 回调链头部注册性质标注回调：Create/Update/Delete
// 链=写，结构化 Query 链=读。Statement.SQL 已预填（Raw/Exec/Row/Rows/Scan/Pluck
// 的原生形态在链式构造期即写入 Statement.SQL）的执行一律标未知，由代理按 SQL 分类
// 决定——原生语句可能经任何回调链执行写入（含 RETURNING），不能按回调种类断性质
func installProtoRouteMarks(t *testing.T, db *gorm.DB) {
	t.Helper()
	// 标注回调不得携带跨执行状态：每次执行的标注从基础性质独立起算（闭包捕获值
	// 若被单次执行改写会污染后续所有执行的路由标注）
	mark := func(base protoRouteKind) func(tx *gorm.DB) {
		return func(tx *gorm.DB) {
			if tx.Statement == nil || tx.Error != nil {
				return
			}
			kind := base
			if tx.Statement.SQL.Len() > 0 {
				kind = protoRouteUnknown
			}
			tx.Statement.Context = context.WithValue(tx.Statement.Context, protoRouteKindKey{}, kind)
		}
	}
	steps := []struct {
		name string
		reg  func() error
	}{
		{"create", func() error {
			return db.Callback().Create().Before("gorm:begin_transaction").Register("proto:route_mark", mark(protoRouteWrite))
		}},
		{"update", func() error {
			return db.Callback().Update().Before("gorm:begin_transaction").Register("proto:route_mark", mark(protoRouteWrite))
		}},
		{"delete", func() error {
			return db.Callback().Delete().Before("gorm:begin_transaction").Register("proto:route_mark", mark(protoRouteWrite))
		}},
		{"query", func() error {
			return db.Callback().Query().Before("gorm:query").Register("proto:route_mark", mark(protoRouteRead))
		}},
		{"row", func() error {
			return db.Callback().Row().Before("gorm:row").Register("proto:route_mark", mark(protoRouteRead))
		}},
		{"raw", func() error {
			return db.Callback().Raw().Before("gorm:raw").Register("proto:route_mark", mark(protoRouteUnknown))
		}},
	}
	for _, s := range steps {
		if err := s.reg(); err != nil {
			t.Fatalf("注册 %s 路由标注回调失败: %v", s.name, err)
		}
	}
}

// protoClassifyPool 独立 SQL 编译连接的 stub：借出一条物理连接后经 database/sql.Conn.Raw
// 进入驱动实例做 Prepare + sqlite3_stmt_readonly 判断，语句当场关闭、连接当场归还。
// 借还计数供原型断言（借还必须闭合，不留未归还连接）
type protoClassifyPool struct {
	db       *sql.DB
	borrowed atomic.Int64
	returned atomic.Int64
}

func (p *protoClassifyPool) readonly(ctx context.Context, query string) (bool, error) {
	conn, err := p.db.Conn(ctx)
	if err != nil {
		return false, err
	}
	p.borrowed.Add(1)
	settled := false
	defer func() {
		if !settled {
			// 归还失败路径同样计数闭合；Close 失败的连接由连接池自行废弃
			p.returned.Add(1)
			_ = conn.Close()
		}
	}()
	var readonly bool
	if rawErr := conn.Raw(func(driverConn any) error {
		sc, ok := driverConn.(*sqlite3.SQLiteConn)
		if !ok {
			return fmt.Errorf("分类连接驱动类型不符: %T", driverConn)
		}
		stmt, err := sc.Prepare(query)
		if err != nil {
			return err
		}
		ss, ok := stmt.(*sqlite3.SQLiteStmt)
		if !ok {
			_ = stmt.Close()
			return fmt.Errorf("分类语句驱动类型不符: %T", stmt)
		}
		readonly = ss.Readonly()
		return stmt.Close()
	}); rawErr != nil {
		return false, rawErr
	}
	if err := conn.Close(); err != nil {
		return false, err
	}
	settled = true
	p.returned.Add(1)
	return readonly, nil
}

// protoAccessRouter 统一访问代理原型：实现 gorm.ConnPool + gorm.ConnPoolBeginner，
// 经 sqlite.Config{Conn: router} 注入为统一 GORM 入口的连接池。连接选择顺序：
// ctx 携带事务 → 恢复事务连接（先于语句分类）；回调已知性质 → 直配读/写池；
// 其余未知原生语句 → 完整 SQL 模板分类缓存（未命中走独立编译连接）。
// BeginTx 落实事务开连接：普通事务选唯一写连接，只读事务选只读池（驱动层面
// ReadOnly 选项不被 SQLite 驱动支持，物理防线由只读连接的 query_only 钩子承担）
type protoAccessRouter struct {
	writeDB  *sql.DB
	readDB   *sql.DB
	classify *protoClassifyPool

	mu    sync.Mutex
	cache map[string]protoRouteKind

	// 原型观测计数
	readDispatch  atomic.Int64
	writeDispatch atomic.Int64
	txRecover     atomic.Int64
	beginWriteTx  atomic.Int64
	beginReadTx   atomic.Int64
	classifyCalls atomic.Int64
	cacheHits     atomic.Int64
	lastMarker    atomic.Pointer[string]
}

func protoRouteKindFromCtx(ctx context.Context) protoRouteKind {
	if v, ok := ctx.Value(protoRouteKindKey{}).(protoRouteKind); ok {
		return v
	}
	return protoRouteUnknown
}

// execPool 按路由优先级选出实际执行连接池
func (r *protoAccessRouter) execPool(ctx context.Context, query string) (gorm.ConnPool, error) {
	if m, ok := ctx.Value(protoCtxMarkerKey{}).(string); ok {
		r.lastMarker.Store(&m)
	}
	// ctx 携带事务 → 恢复事务连接；事务内操作不产生分类编译、不再从读写池取连接
	if v, ok := ctx.Value(TxKey).(*gorm.DB); ok && v != nil {
		if cp, ok := v.Statement.ConnPool.(gorm.ConnPool); ok {
			r.txRecover.Add(1)
			return cp, nil
		}
	}
	switch protoRouteKindFromCtx(ctx) {
	case protoRouteRead:
		r.readDispatch.Add(1)
		return r.readDB, nil
	case protoRouteWrite:
		r.writeDispatch.Add(1)
		return r.writeDB, nil
	}
	kind, err := r.classifySQL(ctx, query)
	if err != nil {
		return nil, err
	}
	if kind == protoRouteRead {
		r.readDispatch.Add(1)
		return r.readDB, nil
	}
	r.writeDispatch.Add(1)
	return r.writeDB, nil
}

// classifySQL 完整 SQL 模板 → 只读/可能写入：键为参数位置未展开的完整语句文本
// （GORM 绑定参数与语句文本分离，同模板不同绑定值共享分类）。分类失败不缓存，
// 重试重新编译；并发同键可能重复编译，合并等待属后续正式化范围
func (r *protoAccessRouter) classifySQL(ctx context.Context, query string) (protoRouteKind, error) {
	r.mu.Lock()
	if kind, ok := r.cache[query]; ok {
		r.mu.Unlock()
		r.cacheHits.Add(1)
		return kind, nil
	}
	r.mu.Unlock()

	r.classifyCalls.Add(1)
	readonly, err := r.classify.readonly(ctx, query)
	if err != nil {
		return 0, err
	}
	kind := protoRouteWrite
	if readonly {
		kind = protoRouteRead
	}
	r.mu.Lock()
	r.cache[query] = kind
	r.mu.Unlock()
	return kind, nil
}

func (r *protoAccessRouter) PrepareContext(ctx context.Context, query string) (*sql.Stmt, error) {
	pool, err := r.execPool(ctx, query)
	if err != nil {
		return nil, err
	}
	return pool.PrepareContext(ctx, query)
}

func (r *protoAccessRouter) ExecContext(ctx context.Context, query string, args ...interface{}) (sql.Result, error) {
	pool, err := r.execPool(ctx, query)
	if err != nil {
		return nil, err
	}
	return pool.ExecContext(ctx, query, args...)
}

func (r *protoAccessRouter) QueryContext(ctx context.Context, query string, args ...interface{}) (*sql.Rows, error) {
	pool, err := r.execPool(ctx, query)
	if err != nil {
		return nil, err
	}
	return pool.QueryContext(ctx, query, args...)
}

func (r *protoAccessRouter) QueryRowContext(ctx context.Context, query string, args ...interface{}) *sql.Row {
	pool, err := r.execPool(ctx, query)
	if err != nil {
		row := new(sql.Row)
		return row
	}
	return pool.QueryRowContext(ctx, query, args...)
}

// BeginTx 事务开连接：普通事务固定唯一写连接，只读事务固定只读池连接（写入被
// query_only 物理拦截，误入的写操作 fail-fast 暴露而非静默改道）
func (r *protoAccessRouter) BeginTx(ctx context.Context, opts *sql.TxOptions) (gorm.ConnPool, error) {
	if opts != nil && opts.ReadOnly {
		tx, err := r.readDB.BeginTx(ctx, nil)
		if err == nil {
			r.beginReadTx.Add(1)
		}
		return tx, err
	}
	tx, err := r.writeDB.BeginTx(ctx, nil)
	if err == nil {
		r.beginWriteTx.Add(1)
	}
	return tx, err
}

// protoParent 原型实体：父行 + 一对多子行（Preload/关联保存通路）
type protoParent struct {
	ID    int64 `gorm:"primaryKey"`
	Name  string
	Items []protoChild `gorm:"foreignKey:ParentID"`
}

// protoChild 子行带软删列：软删经 Delete 改写为打时间戳的 UPDATE（写族）
type protoChild struct {
	ID        int64 `gorm:"primaryKey"`
	ParentID  int64
	Name      string
	DeletedAt gorm.DeletedAt `gorm:"index"`
}

type protoRouterFixture struct {
	routerDB   *gorm.DB
	router     *protoAccessRouter
	writeDB    *sql.DB
	readDB     *sql.DB
	classifyDB *sql.DB
}

// newProtoRouterFixture 装配真实双池 + 独立编译连接 + 代理入口：写池单连接
// （MaxOpenConns=1，事务独占期间任何误入写池的新取连接都会超时暴露）、只读池
// query_only 物理只读、编译连接同库单连接（与业务库同结构同 SQLite 版本）
func newProtoRouterFixture(t *testing.T) *protoRouterFixture {
	t.Helper()

	dbPath := filepath.Join(t.TempDir(), "access-router-proto.db")
	dsn := dbPath + "?_journal_mode=WAL&_synchronous=NORMAL&_busy_timeout=5000&_foreign_keys=on"

	writeDB, err := sql.Open(sqliteMemoryTempDriverName, dsn)
	if err != nil {
		t.Fatalf("打开写池失败: %v", err)
	}
	writeDB.SetMaxOpenConns(1)
	writeDB.SetMaxIdleConns(1)

	readDB, err := sql.Open(sqliteRoDriverName, dsn)
	if err != nil {
		t.Fatalf("打开只读池失败: %v", err)
	}
	readDB.SetMaxOpenConns(2)
	readDB.SetMaxIdleConns(2)

	classifyDB, err := sql.Open(sqliteMemoryTempDriverName, dsn)
	if err != nil {
		t.Fatalf("打开编译连接池失败: %v", err)
	}
	classifyDB.SetMaxOpenConns(1)
	classifyDB.SetMaxIdleConns(1)

	t.Cleanup(func() {
		// 先读后写收尾：读连接全部退出后，写池最后关闭的连接完成 WAL 收尾
		_ = readDB.Close()
		_ = classifyDB.Close()
		_ = writeDB.Close()
	})

	// 结构装配走独立 setup GORM（直连写池，代理尚未接管）
	setup, err := gorm.Open(sqlite.New(sqlite.Config{Conn: writeDB}), &gorm.Config{})
	if err != nil {
		t.Fatalf("setup GORM 装配失败: %v", err)
	}
	if err := setup.AutoMigrate(&protoParent{}, &protoChild{}); err != nil {
		t.Fatalf("原型实体迁移失败: %v", err)
	}

	router := &protoAccessRouter{
		writeDB:  writeDB,
		readDB:   readDB,
		classify: &protoClassifyPool{db: classifyDB},
		cache:    map[string]protoRouteKind{},
	}
	routerDB, err := gorm.Open(sqlite.New(sqlite.Config{Conn: router}), &gorm.Config{})
	if err != nil {
		t.Fatalf("统一入口 GORM 装配失败: %v", err)
	}
	installProtoRouteMarks(t, routerDB)

	return &protoRouterFixture{
		routerDB:   routerDB,
		router:     router,
		writeDB:    writeDB,
		readDB:     readDB,
		classifyDB: classifyDB,
	}
}

// TestAccessRouterPrototypeRoutingMatrix 路由覆盖矩阵：已知性质操作（结构化读写、
// 软删、关联、Preload）零分类调用直配读/写池；原生未知形态（Raw SELECT、Raw Exec、
// CTE 查询/写入、UPDATE RETURNING、Row/Pluck）逐例走分类并按性质落池；
// RETURNING 返回行保真；误入只读池的写被 query_only 物理拦截且错误不丢失
func TestAccessRouterPrototypeRoutingMatrix(t *testing.T) {
	if testing.Short() {
		t.Skip("SQLite 驱动依赖 CGO")
	}
	f := newProtoRouterFixture(t)
	ctx := context.Background()
	r := f.router

	// 启动期探针基线：sqlite dialector 在 Initialize 期经 ConnPool 直查
	// select sqlite_version()（gorm.io/driver/sqlite sqlite.go:61），该次执行发生在
	// 回调标注装配之前、ctx 无标注 → 经分类通路判定为读。代理须在 Open 装配时即
	// 具备分类能力；此为启动期唯一一次经代理的额外分类
	startupBaseline := r.classifyCalls.Load()
	if startupBaseline != 1 {
		t.Fatalf("启动期 dialector 版本探测应恰好产生 1 次分类，实际 %d", startupBaseline)
	}

	// 已知性质操作开始前分类计数必须为零
	if n := r.classifyCalls.Load(); n != startupBaseline {
		t.Fatalf("已知性质操作前不得有新分类，实际 %d（基线 %d）", n, startupBaseline)
	}

	// ① 结构化读（Find）→ 回调标注读 → 只读池直配
	var parents []*protoParent
	if err := f.routerDB.WithContext(ctx).Find(&parents).Error; err != nil {
		t.Fatalf("结构化读失败: %v", err)
	}

	// ② 结构化写（Create，默认事务经 ConnPoolBeginner 走写池；RETURNING 回填主键）
	p := &protoParent{Name: "p1", Items: []protoChild{{Name: "c1"}, {Name: "c2"}}}
	if err := f.routerDB.WithContext(ctx).Create(p).Error; err != nil {
		t.Fatalf("结构化写失败: %v", err)
	}
	if p.ID == 0 {
		t.Fatalf("Create 后主键未回填（INSERT RETURNING 查询通路失效）")
	}
	var kidCount int64
	if err := f.readDB.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM proto_children WHERE parent_id = ?", p.ID).Scan(&kidCount); err != nil {
		t.Fatalf("关联子行计数失败: %v", err)
	}
	if kidCount != 2 {
		t.Fatalf("关联保存应落 2 行子行，实际 %d", kidCount)
	}

	// ③ 更新族（Update/Save 既有行）→ 写池直配
	if err := f.routerDB.Model(&protoParent{ID: p.ID}).Update("name", "p1x").Error; err != nil {
		t.Fatalf("Update 失败: %v", err)
	}
	p.Name = "p1y"
	p.Items = nil // 关联已落库，Save 只需更新父行字段
	if err := f.routerDB.Save(p).Error; err != nil {
		t.Fatalf("Save 既有行失败: %v", err)
	}

	// 已知性质操作（读写/软删/关联）至此零分类
	if n := r.classifyCalls.Load(); n != startupBaseline {
		t.Fatalf("已知性质操作不得触发分类，实际分类数 %d（基线 %d）", n, startupBaseline)
	}

	// ④ 原生 SELECT（Scan 形态）→ 分类读；同模板再执行走缓存命中
	var name string
	selSQL := "SELECT name FROM proto_parents WHERE id = ?"
	if err := f.routerDB.Raw(selSQL, p.ID).Scan(&name).Error; err != nil {
		t.Fatalf("原生 SELECT 失败: %v", err)
	}
	if name != "p1y" {
		t.Fatalf("原生 SELECT 结果不符: %q", name)
	}
	if n := r.classifyCalls.Load() - startupBaseline; n != 1 {
		t.Fatalf("首个未知语句应恰好分类 1 次，实际 %d", n)
	}
	if err := f.routerDB.Raw(selSQL, p.ID).Scan(&name).Error; err != nil {
		t.Fatalf("原生 SELECT 复执行失败: %v", err)
	}
	if n, hits := r.classifyCalls.Load()-startupBaseline, r.cacheHits.Load(); n != 1 || hits != 1 {
		t.Fatalf("同模板应缓存命中（分类=%d 命中=%d）", n, hits)
	}

	// ⑤ 原生 INSERT（Exec 形态）→ 分类写
	if err := f.routerDB.Exec("INSERT INTO proto_children (parent_id, name) VALUES (?, ?)",
		p.ID, "c3").Error; err != nil {
		t.Fatalf("原生 INSERT 失败: %v", err)
	}

	// ⑥ CTE 查询（WITH...SELECT）→ 分类读
	var cteName string
	if err := f.routerDB.Raw(
		"WITH target AS (SELECT id, name FROM proto_parents WHERE id = ?) SELECT name FROM target",
		p.ID).Scan(&cteName).Error; err != nil {
		t.Fatalf("CTE 查询失败: %v", err)
	}
	if cteName != "p1y" {
		t.Fatalf("CTE 查询结果不符: %q", cteName)
	}

	// ⑦ CTE 写入（WITH 前缀 INSERT...RETURNING——SQLite 的 CTE 体内不允许数据
	// 修改语句，写入形态为 WITH 先圈定集合再由 INSERT 引用）→ 分类写；返回行保真
	var cteID int64
	if err := f.routerDB.Raw(
		"WITH given AS (SELECT ? AS nm) INSERT INTO proto_parents (name) SELECT nm FROM given RETURNING id",
		"pcte").Scan(&cteID).Error; err != nil {
		t.Fatalf("CTE 写入失败: %v", err)
	}
	if cteID == 0 {
		t.Fatalf("CTE 写入未返回新行 id")
	}

	// ⑧ UPDATE...RETURNING id（行集消费形态）→ 分类写；返回 id 集与目标集一致
	rows, err := f.routerDB.Raw(
		"UPDATE proto_parents SET name = ? WHERE id IN (?, ?) RETURNING id",
		"renamed", cteID, p.ID).Rows()
	if err != nil {
		t.Fatalf("UPDATE RETURNING 失败: %v", err)
	}
	returned := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("RETURNING 行扫描失败: %v", err)
		}
		returned[id] = true
	}
	rows.Close()
	if !returned[cteID] || !returned[p.ID] || len(returned) != 2 {
		t.Fatalf("RETURNING 返回行应恰为两个目标 id，实际 %v", returned)
	}
	if inUse := f.writeDB.Stats().InUse; inUse != 0 {
		t.Fatalf("行集关闭后写池连接应归还，InUse=%d", inUse)
	}

	// ⑨ 单行 Row（原生形态）→ 分类读
	var rowName string
	if err := f.routerDB.Raw(selSQL, p.ID).Row().Scan(&rowName); err != nil {
		t.Fatalf("Row 形态查询失败: %v", err)
	}
	if rowName != "renamed" {
		t.Fatalf("Row 形态结果不符: %q", rowName)
	}

	// ⑩ 原生 Pluck（Query 链但语句已预填）→ 分类读
	var ids []int64
	if err := f.routerDB.Raw(
		"SELECT id FROM proto_parents WHERE name = ?", "renamed").Pluck("id", &ids).Error; err != nil {
		t.Fatalf("Pluck 失败: %v", err)
	}
	if len(ids) != 2 {
		t.Fatalf("Pluck 应取回 2 个 id，实际 %v", ids)
	}

	// ⑪ Preload（结构化读两条 SELECT）→ 读池直配，零分类
	var loaded protoParent
	if err := f.routerDB.Preload("Items").First(&loaded, p.ID).Error; err != nil {
		t.Fatalf("Preload 查询失败: %v", err)
	}
	if len(loaded.Items) != 3 {
		t.Fatalf("Preload 应载入 3 条子行，实际 %d", len(loaded.Items))
	}

	// ⑫ 软删（DELETE 改写为 UPDATE 写族）→ 零分类；后续查询排除已删行
	deadID := loaded.Items[0].ID
	if err := f.routerDB.Delete(&protoChild{}, deadID).Error; err != nil {
		t.Fatalf("软删失败: %v", err)
	}
	var aliveAfter int64
	if err := f.routerDB.Model(&protoChild{}).Where("parent_id = ?", p.ID).Count(&aliveAfter).Error; err != nil {
		t.Fatalf("软删后计数失败: %v", err)
	}
	if aliveAfter != 2 {
		t.Fatalf("软删后应余 2 条子行，实际 %d", aliveAfter)
	}

	// 业务段分类数恰为 6 个未知形态（④⑤⑥⑦⑧⑩；⑨ 与 ④ 同模板走缓存命中），其余全部直配
	if n := r.classifyCalls.Load() - startupBaseline; n != 6 {
		keys := make([]string, 0, len(r.cache))
		for k := range r.cache {
			keys = append(keys, k)
		}
		t.Fatalf("未知语句分类数应为 6，实际 %d（模板: %v）", n, keys)
	}

	// ⑬ 物理防线与错误传递：强制读标注的写语句在只读池 fail-fast，
	// 驱动只读错误原样透出（不静默改道、不吞错误）
	forcedReadCtx := context.WithValue(ctx, protoRouteKindKey{}, protoRouteRead)
	if _, err := f.router.ExecContext(forcedReadCtx,
		"INSERT INTO proto_parents (name) VALUES ('forced')"); err == nil {
		t.Fatalf("误入只读池的写语句应被 query_only 拦截")
	} else if !strings.Contains(err.Error(), "readonly") {
		t.Fatalf("只读拦截错误应含 readonly 语义，实际: %v", err)
	}

	// ⑭ ctx 传递：业务标记经 WithContext 到达代理连接选择层
	marked := context.WithValue(ctx, protoCtxMarkerKey{}, "route-probe")
	var one int64
	if err := f.routerDB.WithContext(marked).Model(&protoParent{}).Count(&one).Error; err != nil {
		t.Fatalf("带标记查询失败: %v", err)
	}
	if m := r.lastMarker.Load(); m == nil || *m != "route-probe" {
		t.Fatalf("业务 ctx 未到达代理连接选择层: %v", r.lastMarker.Load())
	}

	// ⑮ 取消传播：已取消 ctx 的查询即时失败（而非占用连接等待）
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	done := make(chan error, 1)
	go func() {
		done <- f.routerDB.WithContext(canceled).Raw("SELECT COUNT(*) FROM proto_parents").Scan(&one).Error
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatalf("已取消 ctx 的查询应失败")
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("已取消 ctx 的查询未即时返回")
	}

	// 操作全部结束后双池连接均归还
	if inUse := f.readDB.Stats().InUse; inUse != 0 {
		t.Fatalf("读池连接应全部归还，InUse=%d", inUse)
	}
	if inUse := f.writeDB.Stats().InUse; inUse != 0 {
		t.Fatalf("写池连接应全部归还，InUse=%d", inUse)
	}
}

// TestAccessRouterPrototypeTransactionBinding 事务绑定语义：真实事务经代理 BeginTx
// 固定唯一写连接，事务内多操作不切换连接（临时表同连接探针 + 代理派发计数双证）；
// ctx 携带事务时代理恢复事务连接且先于语句分类（事务内零分类）；短只读事务固定
// 只读池连接，写入被 query_only 物理拦截；约束错误回滚无残留
func TestAccessRouterPrototypeTransactionBinding(t *testing.T) {
	if testing.Short() {
		t.Skip("SQLite 驱动依赖 CGO")
	}
	f := newProtoRouterFixture(t)
	ctx := context.Background()
	r := f.router

	tx := f.routerDB.Begin()
	if tx.Error != nil {
		t.Fatalf("开启事务失败: %v", tx.Error)
	}
	if inUse := f.writeDB.Stats().InUse; inUse != 1 {
		t.Fatalf("事务应持有写池唯一连接，InUse=%d", inUse)
	}
	txBeginAt := r.beginWriteTx.Load()
	if txBeginAt != 1 {
		t.Fatalf("统一入口 Begin 应经代理 BeginTx 恰好开启 1 次写事务，实际 %d", txBeginAt)
	}
	classifyBefore := r.classifyCalls.Load()
	txRecoverBefore := r.txRecover.Load()
	readDispatchBefore := r.readDispatch.Load()
	writeDispatchBefore := r.writeDispatch.Load()

	// 事务内多操作全部走事务连接（GORM 开事务后 Statement.ConnPool 已替换为事务
	// 连接，代理不再被咨询）：写、读、原生读写连续执行
	if err := tx.Exec("INSERT INTO proto_parents (name) VALUES ('in-tx')").Error; err != nil {
		t.Fatalf("事务内写入失败: %v", err)
	}
	var inTxName string
	if err := tx.Raw("SELECT name FROM proto_parents WHERE name = 'in-tx'").Scan(&inTxName).Error; err != nil {
		t.Fatalf("事务内原生读失败: %v", err)
	}
	if inTxName != "in-tx" {
		t.Fatalf("事务内读己之写不符: %q", inTxName)
	}

	// 同连接探针：TEMP 表只在本连接可见——事务内创建并读写成功即证明未切换连接
	if err := tx.Exec("CREATE TEMP TABLE tx_probe (v TEXT)").Error; err != nil {
		t.Fatalf("事务内建临时表失败: %v", err)
	}
	if err := tx.Exec("INSERT INTO tx_probe VALUES ('a')").Error; err != nil {
		t.Fatalf("事务内临时表写入失败: %v", err)
	}

	// ctx 携带事务 → 代理恢复事务连接执行原生写（优先于语句分类，事务内零分类）
	txCtx := context.WithValue(ctx, TxKey, tx)
	if err := f.routerDB.WithContext(txCtx).Exec("INSERT INTO tx_probe VALUES ('b')").Error; err != nil {
		t.Fatalf("事务恢复路径原生写失败: %v", err)
	}
	var probeCount int64
	if err := tx.Raw("SELECT COUNT(*) FROM tx_probe").Scan(&probeCount).Error; err != nil {
		t.Fatalf("事务恢复路径读回失败: %v", err)
	}
	if probeCount != 2 {
		t.Fatalf("事务恢复路径应写在同一事务连接（临时表两行），实际 %d 行", probeCount)
	}

	// 事务期间：代理零读写池派发、零分类，仅事务恢复计数 +1
	if r.readDispatch.Load() != readDispatchBefore || r.writeDispatch.Load() != writeDispatchBefore {
		t.Fatalf("事务内不得从读写池取新连接（读=%d 写=%d）",
			r.readDispatch.Load(), r.writeDispatch.Load())
	}
	if r.classifyCalls.Load() != classifyBefore {
		t.Fatalf("事务内语句不得进入分类（事务连接优先），实际分类数 %d", r.classifyCalls.Load())
	}
	if r.txRecover.Load() != txRecoverBefore+1 {
		t.Fatalf("事务恢复应恰好发生 1 次，实际增量 %d", r.txRecover.Load()-txRecoverBefore)
	}
	if got := r.beginWriteTx.Load(); got != txBeginAt {
		t.Fatalf("事务期间不得额外开启写事务（诊断: beginWriteTx=%d txBeginAt=%d txRecover=%d readDispatch=%d/%d writeDispatch=%d/%d classify=%d/%d）",
			got, txBeginAt,
			r.txRecover.Load(),
			r.readDispatch.Load(), readDispatchBefore,
			r.writeDispatch.Load(), writeDispatchBefore,
			r.classifyCalls.Load(), classifyBefore)
	}

	if err := tx.Commit().Error; err != nil {
		t.Fatalf("提交事务失败: %v", err)
	}
	if inUse := f.writeDB.Stats().InUse; inUse != 0 {
		t.Fatalf("提交后写池连接应归还，InUse=%d", inUse)
	}

	// 提交后读池可见（WAL 快照推进）
	var committed int64
	if err := f.readDB.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM proto_parents WHERE name = 'in-tx'").Scan(&committed); err != nil {
		t.Fatalf("提交后读池查询失败: %v", err)
	}
	if committed != 1 {
		t.Fatalf("提交后读池应见 1 行，实际 %d", committed)
	}

	// 短只读事务：代理把只读事务固定到只读池连接；事务内写入被 query_only 物理拦截
	rtx := f.routerDB.Begin(&sql.TxOptions{ReadOnly: true})
	if rtx.Error != nil {
		t.Fatalf("开启只读事务失败: %v", rtx.Error)
	}
	var roVal int64
	if err := rtx.Raw("SELECT COUNT(*) FROM proto_parents").Scan(&roVal).Error; err != nil {
		t.Fatalf("只读事务内查询失败: %v", err)
	}
	if roVal != 1 {
		t.Fatalf("只读事务应见已提交 1 行，实际 %d", roVal)
	}
	if err := rtx.Exec("INSERT INTO proto_parents (name) VALUES ('ro-write')").Error; err == nil {
		t.Fatalf("只读事务内写入应被 query_only 拦截")
	} else if !strings.Contains(err.Error(), "readonly") {
		t.Fatalf("只读事务写入错误应含 readonly 语义，实际: %v", err)
	}
	if err := rtx.Rollback().Error; err != nil {
		t.Fatalf("只读事务回滚失败: %v", err)
	}
	if r.beginReadTx.Load() != 1 {
		t.Fatalf("只读事务应经代理开启且恰好 1 次")
	}

	// 事务失败回滚：业务事务入口（Transaction fn 返回错误）自动回滚、无残留行
	txErr := f.routerDB.Transaction(func(t2 *gorm.DB) error {
		if err := t2.Exec("INSERT INTO proto_parents (name) VALUES ('rolled-back')").Error; err != nil {
			return err
		}
		return errors.New("业务失败触发回滚")
	})
	if txErr == nil {
		t.Fatalf("事务 fn 错误应上抛")
	}
	var rolled int64
	if err := f.readDB.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM proto_parents WHERE name = 'rolled-back'").Scan(&rolled); err != nil {
		t.Fatalf("回滚核对失败: %v", err)
	}
	if rolled != 0 {
		t.Fatalf("回滚后不应有残留行，实际 %d", rolled)
	}

	// 约束错误不中断后续使用：主键冲突错误透传后写池仍健康
	p := &protoParent{Name: "tx-seed"}
	if err := f.routerDB.Create(p).Error; err != nil {
		t.Fatalf("种子写入失败: %v", err)
	}
	if err := f.routerDB.Exec("INSERT INTO proto_parents (id, name) VALUES (?, ?)",
		p.ID, "dup").Error; err == nil {
		t.Fatalf("主键冲突应报错")
	} else if !strings.Contains(err.Error(), "UNIQUE constraint failed") {
		t.Fatalf("驱动约束错误应原样透传，实际: %v", err)
	}
	var healthy int64
	if err := f.readDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM proto_parents").Scan(&healthy); err != nil {
		t.Fatalf("约束错误后池不健康: %v", err)
	}
	if inUse := f.writeDB.Stats().InUse; inUse != 0 {
		t.Fatalf("约束错误后写池连接应归还，InUse=%d", inUse)
	}
}

// TestAccessRouterPrototypeClassifyStub 独立编译连接分类的 stub 语义：读/写/REPLACE/
// CTE 查询与写入逐例判定；同模板缓存命中零重复编译；并发分类借还闭合；
// PRAGMA 与多语句两条已知盲区实证——分类层单独不能替代连接级命令边界检查
func TestAccessRouterPrototypeClassifyStub(t *testing.T) {
	if testing.Short() {
		t.Skip("SQLite 驱动依赖 CGO")
	}
	f := newProtoRouterFixture(t)
	ctx := context.Background()
	r := f.router

	classifyBaseline := r.classifyCalls.Load()

	cases := []struct {
		query string
		want  protoRouteKind
	}{
		{"SELECT * FROM proto_parents", protoRouteRead},
		{"SELECT COUNT(*) FROM proto_children WHERE parent_id = ?", protoRouteRead},
		{"INSERT INTO proto_parents (name) VALUES (?)", protoRouteWrite},
		{"UPDATE proto_parents SET name = ? WHERE id = ? RETURNING id", protoRouteWrite},
		{"DELETE FROM proto_children WHERE id = ?", protoRouteWrite},
		{"REPLACE INTO proto_parents (id, name) VALUES (?, ?)", protoRouteWrite},
		{"WITH t AS (SELECT 1 AS one) SELECT one FROM t", protoRouteRead},
		{"WITH picked AS (SELECT id FROM proto_parents WHERE name = ?) INSERT INTO proto_children (parent_id, name) SELECT id, 'x' FROM picked", protoRouteWrite},
	}
	for i, c := range cases {
		kind, err := r.classifySQL(ctx, c.query)
		if err != nil {
			t.Fatalf("第 %d 例分类失败: %v", i+1, err)
		}
		if kind != c.want {
			t.Fatalf("第 %d 例分类不符: %q 应为 %v，实际 %v", i+1, c.query, c.want, kind)
		}
		if b, ret := r.classify.borrowed.Load(), r.classify.returned.Load(); b != ret {
			t.Fatalf("第 %d 例分类借还不闭合（借=%d 还=%d）", i+1, b, ret)
		}
	}
	if n := r.classifyCalls.Load() - classifyBaseline; n != int64(len(cases)) {
		t.Fatalf("互异模板应逐例编译分类，实际 %d/%d", n, len(cases))
	}

	// 同模板重复分类 → 缓存命中，不再借用编译连接
	before := r.classifyCalls.Load()
	hitsBefore := r.cacheHits.Load()
	if kind, err := r.classifySQL(ctx, cases[0].query); err != nil || kind != protoRouteRead {
		t.Fatalf("缓存命中分类不符: %v %v", kind, err)
	}
	if r.classifyCalls.Load() != before || r.cacheHits.Load() != hitsBefore+1 {
		t.Fatalf("同模板应缓存命中（分类=%d 命中增量=%d）",
			r.classifyCalls.Load()-before, r.cacheHits.Load()-hitsBefore)
	}

	// 失败不缓存：语法错误语句分类报错，重试仍走编译连接（借还闭合、计数再增）
	badSQL := "SELETC 1 FROM nope"
	if _, err := r.classifySQL(ctx, badSQL); err == nil {
		t.Fatalf("语法错误语句分类应报错")
	}
	failBefore := r.classifyCalls.Load()
	if _, err := r.classifySQL(ctx, badSQL); err == nil {
		t.Fatalf("失败结果不得入缓存（重试应再次报错）")
	}
	if r.classifyCalls.Load() != failBefore+1 {
		t.Fatalf("失败重试应重新编译分类")
	}
	if b, ret := r.classify.borrowed.Load(), r.classify.returned.Load(); b != ret {
		t.Fatalf("失败路径借还不闭合（借=%d 还=%d）", b, ret)
	}

	// 并发分类：互异模板并行判定，全部借还闭合、池无滞留连接
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for i := range 4 {
		wg.Add(1)
		go func(seq int) {
			defer wg.Done()
			q := fmt.Sprintf("UPDATE proto_parents SET name = 'cc-%d' WHERE id = 99999", seq)
			kind, err := r.classifySQL(ctx, q)
			if err != nil {
				errs <- err
				return
			}
			if kind != protoRouteWrite {
				errs <- fmt.Errorf("并发分类 %d 应为写", seq)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("并发分类失败: %v", err)
	}
	if b, ret := r.classify.borrowed.Load(), r.classify.returned.Load(); b != ret {
		t.Fatalf("并发分类借还不闭合（借=%d 还=%d）", b, ret)
	}
	if inUse := f.classifyDB.Stats().InUse; inUse != 0 {
		t.Fatalf("编译连接应全部归还，InUse=%d", inUse)
	}

	// 盲区实证一：sqlite3_stmt_readonly 把改连接状态的 PRAGMA 也报只读——分类层
	// 单独会把连接级命令误判为读，边界检查必须先于分类（不写入缓存污染模板集）
	ro, err := f.router.classify.readonly(ctx, "PRAGMA foreign_keys = OFF")
	if err != nil {
		t.Fatalf("PRAGMA 分类失败: %v", err)
	}
	if !ro {
		t.Fatalf("PRAGMA 写命令应实证 readonly 误区（sqlite3_stmt_readonly 返回真）")
	}
	// 盲区实证二：SQLite 仅编译首条语句且驱动不透出剩余文本——多语句注入的第二条
	// 对分类层不可见，边界检查必须覆盖语句边界
	ro2, err := f.router.classify.readonly(ctx,
		"SELECT 1; INSERT INTO proto_parents (name) VALUES ('injected')")
	if err != nil {
		t.Fatalf("多语句分类失败: %v", err)
	}
	if !ro2 {
		t.Fatalf("多语句应实证首条编译盲区（仅首条参与 readonly 判定）")
	}
}

// TestAccessRouterPrototypeErrorAndRelease 错误与连接释放：行集打开期间占用池连接、
// 关闭归还；取消的 ctx 即时返回；驱动约束错误经代理原样透传且池保持健康
func TestAccessRouterPrototypeErrorAndRelease(t *testing.T) {
	if testing.Short() {
		t.Skip("SQLite 驱动依赖 CGO")
	}
	f := newProtoRouterFixture(t)
	ctx := context.Background()

	p := &protoParent{Name: "err-seed"}
	if err := f.routerDB.Create(p).Error; err != nil {
		t.Fatalf("种子写入失败: %v", err)
	}

	// 行集连接占用与归还（读池）
	rows, err := f.routerDB.Raw("SELECT id FROM proto_parents").Rows()
	if err != nil {
		t.Fatalf("行集查询失败: %v", err)
	}
	if inUse := f.readDB.Stats().InUse; inUse != 1 {
		t.Fatalf("行集未关闭应占用 1 条读连接，InUse=%d", inUse)
	}
	rows.Close()
	if inUse := f.readDB.Stats().InUse; inUse != 0 {
		t.Fatalf("行集关闭后读连接应归还，InUse=%d", inUse)
	}

	// 取消的 ctx 原生查询即时失败
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	start := time.Now()
	var v int64
	if err := f.routerDB.WithContext(canceled).Raw("SELECT COUNT(*) FROM proto_parents").Scan(&v).Error; err == nil {
		t.Fatalf("已取消 ctx 的查询应失败")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("取消传播超时（%v）", elapsed)
	}

	// 驱动约束错误原样透传（主键冲突），错误后池保持健康
	err = f.routerDB.Create(&protoParent{ID: p.ID, Name: "dup-create"}).Error
	if err == nil {
		t.Fatalf("重复主键 Create 应报错")
	}
	if !strings.Contains(err.Error(), "UNIQUE constraint failed") {
		t.Fatalf("驱动约束错误应原样透传，实际: %v", err)
	}
	var n int64
	if err := f.routerDB.Model(&protoParent{}).Count(&n).Error; err != nil {
		t.Fatalf("约束错误后查询失败: %v", err)
	}
	if n != 1 {
		t.Fatalf("失败写入不得产生残留行，实际 %d", n)
	}
	if inUse := f.readDB.Stats().InUse; inUse != 0 {
		t.Fatalf("读池连接应归还，InUse=%d", inUse)
	}
	if inUse := f.writeDB.Stats().InUse; inUse != 0 {
		t.Fatalf("写池连接应归还，InUse=%d", inUse)
	}
}

// ==================== 以下为阶段3 生产实现测试（生产 accessRouter + sqlClassifier） ====================

// TestAccessRouterProductionRoutingMatrix 生产路由矩阵：已知性质结构化操作（读/写/
// 软删/关联/Preload）零分类直配读/写池（默认写事务经代理 BeginTx 固定写池）；原生
// 未知形态逐例走真实分类（未命中恰一次编译、同模板缓存命中零重复编译）并按性质落池；
// RETURNING 返回行保真；误入只读池的写被 query_only 物理拦截且错误透传不丢失；
// 操作结束双池连接归还
func TestAccessRouterProductionRoutingMatrix(t *testing.T) {
	if testing.Short() {
		t.Skip("SQLite 驱动依赖 CGO")
	}
	f := newAccessRouterFixture(t)
	ctx := context.Background()

	clsBefore := f.classifier.Stats()
	rsBefore := f.router.Stats()

	// ① 结构化读（Find）→ 读池直配，零分类
	var parents []*protoParent
	if err := f.unifiedDB.WithContext(ctx).Find(&parents).Error; err != nil {
		t.Fatalf("结构化读失败: %v", err)
	}

	// ② 结构化写（Create + 关联保存，默认写事务经代理固定写池；RETURNING 回填主键）
	// → 写池直配，零分类
	p := &protoParent{Name: "prod-p1", Items: []protoChild{{Name: "c1"}, {Name: "c2"}}}
	if err := f.unifiedDB.WithContext(ctx).Create(p).Error; err != nil {
		t.Fatalf("结构化写失败: %v", err)
	}
	if p.ID == 0 {
		t.Fatalf("Create 后主键未回填（INSERT RETURNING 查询通路失效）")
	}
	var kidCount int64
	if err := f.readDB.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM proto_children WHERE parent_id = ?", p.ID).Scan(&kidCount); err != nil {
		t.Fatalf("关联子行计数失败: %v", err)
	}
	if kidCount != 2 {
		t.Fatalf("关联保存应落 2 行子行，实际 %d", kidCount)
	}

	// ③ 更新族（Update / Save 既有行）→ 写池直配，零分类
	if err := f.unifiedDB.Model(&protoParent{ID: p.ID}).Update("name", "prod-p1x").Error; err != nil {
		t.Fatalf("Update 失败: %v", err)
	}
	p.Name = "prod-p1y"
	p.Items = nil
	if err := f.unifiedDB.Save(p).Error; err != nil {
		t.Fatalf("Save 既有行失败: %v", err)
	}

	// ④ Preload（结构化读）→ 读池直配，零分类
	var loaded protoParent
	if err := f.unifiedDB.Preload("Items").First(&loaded, p.ID).Error; err != nil {
		t.Fatalf("Preload 查询失败: %v", err)
	}
	if len(loaded.Items) != 2 {
		t.Fatalf("Preload 应载入 2 条子行，实际 %d", len(loaded.Items))
	}

	// ⑤ 软删（DELETE 改写为打时间戳的 UPDATE 写族）→ 零分类；计数排除已删行
	if err := f.unifiedDB.Delete(&protoChild{}, loaded.Items[0].ID).Error; err != nil {
		t.Fatalf("软删失败: %v", err)
	}
	var alive int64
	if err := f.unifiedDB.Model(&protoChild{}).Where("parent_id = ?", p.ID).Count(&alive).Error; err != nil {
		t.Fatalf("软删后计数失败: %v", err)
	}
	if alive != 1 {
		t.Fatalf("软删后应余 1 条子行，实际 %d", alive)
	}

	// 已知性质操作至此零分类；结构化读派发与默认写事务（经代理 BeginTx 固定写池）
	// 计数成立——结构化写在默认事务内经事务连接执行（零写派发，写派发断言在原生
	// 分类写之后）
	if st := f.classifier.Stats(); st.ClassifyCount != clsBefore.ClassifyCount {
		t.Fatalf("已知性质操作不得触发分类，实际 %d（基线 %d）", st.ClassifyCount, clsBefore.ClassifyCount)
	}
	if rs := f.router.Stats(); rs.ReadDispatch <= rsBefore.ReadDispatch || rs.BeginWriteTx <= rsBefore.BeginWriteTx {
		t.Fatalf("结构化读应经代理派发读池且写经 BeginTx 开默认写事务，实际 %v（基线 %v）", rs, rsBefore)
	}

	// ⑥ 原生 SELECT（Scan 形态）→ 分类读（未命中恰 1 次编译）；同模板再执行缓存命中
	// 零重复编译
	var name string
	selSQL := "SELECT name FROM proto_parents WHERE id = ?"
	if err := f.unifiedDB.Raw(selSQL, p.ID).Scan(&name).Error; err != nil {
		t.Fatalf("原生 SELECT 失败: %v", err)
	}
	if name != "prod-p1y" {
		t.Fatalf("原生 SELECT 结果不符: %q", name)
	}
	if err := f.unifiedDB.Raw(selSQL, p.ID).Scan(&name).Error; err != nil {
		t.Fatalf("原生 SELECT 复执行失败: %v", err)
	}
	if st := f.classifier.Stats(); st.CompileCount != clsBefore.CompileCount+1 {
		t.Fatalf("同模板应恰编译 1 次（第二次缓存命中），实际编译增量 %d", st.CompileCount-clsBefore.CompileCount)
	}

	// ⑦ 原生 INSERT（Exec 形态）→ 分类写
	if err := f.unifiedDB.Exec("INSERT INTO proto_children (parent_id, name) VALUES (?, ?)",
		p.ID, "c3").Error; err != nil {
		t.Fatalf("原生 INSERT 失败: %v", err)
	}

	// ⑧ CTE 查询（WITH...SELECT）→ 分类读
	var cteName string
	if err := f.unifiedDB.Raw(
		"WITH target AS (SELECT id, name FROM proto_parents WHERE id = ?) SELECT name FROM target",
		p.ID).Scan(&cteName).Error; err != nil {
		t.Fatalf("CTE 查询失败: %v", err)
	}
	if cteName != "prod-p1y" {
		t.Fatalf("CTE 查询结果不符: %q", cteName)
	}

	// ⑨ CTE 写入（WITH 前缀 INSERT...RETURNING）→ 分类写；返回行保真
	var cteID int64
	if err := f.unifiedDB.Raw(
		"WITH given AS (SELECT ? AS nm) INSERT INTO proto_parents (name) SELECT nm FROM given RETURNING id",
		"prod-cte").Scan(&cteID).Error; err != nil {
		t.Fatalf("CTE 写入失败: %v", err)
	}
	if cteID == 0 {
		t.Fatalf("CTE 写入未返回新行 id")
	}

	// ⑩ UPDATE...RETURNING id → 分类写；返回行集与目标集一致
	rows, err := f.unifiedDB.Raw(
		"UPDATE proto_parents SET name = ? WHERE id IN (?, ?) RETURNING id",
		"prod-renamed", cteID, p.ID).Rows()
	if err != nil {
		t.Fatalf("UPDATE RETURNING 失败: %v", err)
	}
	returned := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("RETURNING 行扫描失败: %v", err)
		}
		returned[id] = true
	}
	rows.Close()
	if !returned[cteID] || !returned[p.ID] || len(returned) != 2 {
		t.Fatalf("RETURNING 返回行应恰为两个目标 id，实际 %v", returned)
	}

	// ⑪ 单行 Row 形态（缓存命中模板，正常路径返回真行；缓存存性质不存结果，读回
	// ⑩ 更新后的现值）：QueryRowContext 在连接选择失败时的错误保真缺口（空
	// *sql.Row → ErrNoRows）已登记阶段4 待修正位
	var rowName string
	if err := f.unifiedDB.Raw(selSQL, p.ID).Row().Scan(&rowName); err != nil {
		t.Fatalf("Row 形态查询失败: %v", err)
	}
	if rowName != "prod-renamed" {
		t.Fatalf("Row 形态结果不符: %q", rowName)
	}

	// ⑫ 原生 Pluck（Query 链但语句已预填）→ 分类读
	var ids []int64
	if err := f.unifiedDB.Raw(
		"SELECT id FROM proto_parents WHERE name = ?", "prod-renamed").Pluck("id", &ids).Error; err != nil {
		t.Fatalf("Pluck 失败: %v", err)
	}
	if len(ids) != 2 {
		t.Fatalf("Pluck 应取回 2 个 id，实际 %v", ids)
	}

	// 未知形态分类计数恰为 6 个互异模板（⑥⑦⑧⑨⑩⑫；⑥ 二次执行与 ⑪ 走缓存命中）
	if st := f.classifier.Stats(); st.CompileCount != clsBefore.CompileCount+6 {
		t.Fatalf("未知语句应恰新增 6 次编译分类，实际增量 %d", st.CompileCount-clsBefore.CompileCount)
	}
	// 分类写语句（⑦⑨⑩）派发写池恰 3 次
	if rs := f.router.Stats(); rs.WriteDispatch != rsBefore.WriteDispatch+3 {
		t.Fatalf("分类写语句应派发写池恰 3 次，实际 %v（基线 %v）", rs, rsBefore)
	}

	// ⑫ 物理防线与错误透传：强制读标注的写语句在只读池 fail-fast（query_only），
	// 驱动错误原样透出（不静默改道、不吞错误）
	forcedReadCtx := context.WithValue(ctx, routeKindKey{}, routeKindRead)
	if _, err := f.router.ExecContext(forcedReadCtx,
		"INSERT INTO proto_parents (name) VALUES ('forced')"); err == nil {
		t.Fatalf("误入只读池的写语句应被 query_only 拦截")
	} else if !strings.Contains(err.Error(), "readonly") {
		t.Fatalf("只读拦截错误应含 readonly 语义，实际: %v", err)
	}

	// 操作全部结束后双池连接均归还
	if inUse := f.readDB.Stats().InUse; inUse != 0 {
		t.Fatalf("读池连接应归还，InUse=%d", inUse)
	}
	if inUse := f.writeDB.Stats().InUse; inUse != 0 {
		t.Fatalf("写池连接应归还，InUse=%d", inUse)
	}
}

// accessRouterActivationFixture 生产装配路径夹具：按生产驱动名与生产池参数建双池，
// 交换包级全局（gormDB/gormReadDB/initDBPath）后驱动 ActivateAccessRouter/Close 的
// 开关组合矩阵。cleanup 完整还原全局并关闭双池
type accessRouterActivationFixture struct {
	dbPath  string
	writeDB *sql.DB
	readDB  *sql.DB
	gormW   *gorm.DB
	gormR   *gorm.DB
}

func newAccessRouterActivationFixture(t *testing.T) *accessRouterActivationFixture {
	t.Helper()
	if testing.Short() {
		t.Skip("SQLite 驱动依赖 CGO")
	}

	dbPath := filepath.Join(t.TempDir(), "access-router-activate.db")
	dsn := sqliteDSN(dbPath)

	writeDB, err := sql.Open(sqliteMemoryTempDriverName, dsn)
	if err != nil {
		t.Fatalf("打开写池失败: %v", err)
	}
	writeDB.SetMaxOpenConns(1)
	writeDB.SetMaxIdleConns(1)
	readDB, err := sql.Open(sqliteRoDriverName, dsn)
	if err != nil {
		t.Fatalf("打开只读池失败: %v", err)
	}
	readDB.SetMaxOpenConns(2)
	readDB.SetMaxIdleConns(2)

	setup, err := gorm.Open(sqlite.New(sqlite.Config{Conn: writeDB}), &gorm.Config{})
	if err != nil {
		t.Fatalf("setup GORM 装配失败: %v", err)
	}
	if err := setup.AutoMigrate(&protoParent{}, &protoChild{}); err != nil {
		t.Fatalf("实体迁移失败: %v", err)
	}
	gormW, err := gorm.Open(sqlite.New(sqlite.Config{Conn: writeDB}), &gorm.Config{})
	if err != nil {
		t.Fatalf("写池 GORM 装配失败: %v", err)
	}
	gormR, err := gorm.Open(sqlite.New(sqlite.Config{Conn: readDB}), &gorm.Config{})
	if err != nil {
		t.Fatalf("只读池 GORM 装配失败: %v", err)
	}

	prevDB, prevRead, prevPath := gormDB, gormReadDB, initDBPath
	gormDB, gormReadDB, initDBPath = gormW, gormR, dbPath
	t.Cleanup(func() {
		// 状态随带分类器关闭（断言中途失败退出时编译池连接不滞留库文件句柄）
		if st := activeAccessRouter.Swap(nil); st != nil {
			_ = st.classifier.Close()
		}
		probeClassStatsSource.Store(nil)
		gormDB, gormReadDB, initDBPath = prevDB, prevRead, prevPath
		_ = readDB.Close()
		_ = writeDB.Close()
	})

	return &accessRouterActivationFixture{
		dbPath:  dbPath,
		writeDB: writeDB,
		readDB:  readDB,
		gormW:   gormW,
		gormR:   gormR,
	}
}

// TestAccessRouterProductionSwitchCombos 新代理×旧分流开关组合矩阵（验收标准「统一
// 入口与自动路由」行）：代理开启=统一入口整体接管（兼容入口返回带 ctx 统一实例、
// 代表性调用面物理池身份逐个断言、Close 编译→读→写收尾且 WAL/shm 删除）；代理关闭
// ×分流开启=冻结旧分流清单恢复（兼容入口 13 个执行位置语义原样：无事务读池、事务
// 优先，排除清单位置保持写池入口，编译池零介入）；代理关闭×分流关闭=单写池基线；
// 代理开启×分流显式关闭=启动期配置冲突明确报告且入口不交换
func TestAccessRouterProductionSwitchCombos(t *testing.T) {
	if testing.Short() {
		t.Skip("SQLite 驱动依赖 CGO")
	}
	ctx := context.Background()

	t.Run("RouterOn_RWSplitOn_统一入口接管", func(t *testing.T) {
		f := newAccessRouterActivationFixture(t)
		t.Setenv(EnvAccessRouter, "1")
		if err := ActivateAccessRouter(); err != nil {
			t.Fatalf("激活统一入口失败: %v", err)
		}
		st := activeAccessRouter.Load()
		if st == nil {
			t.Fatalf("激活后应记录统一入口状态")
		}
		if gormDB == f.gormW {
			t.Fatalf("激活后包级业务入口应整体交换为统一入口")
		}

		// 兼容入口（ReadDBFromContext）：返回带 ctx 的统一业务实例（ConnPool=代理），
		// 冻结旧分流清单 13 个执行位置经 readDb(ctx) 到达同一入口由代理自动选池
		got := ReadDBFromContext(ctx, f.gormW)
		if got.Statement == nil || got.Statement.ConnPool != gorm.ConnPool(st.router) {
			t.Fatalf("代理开启时兼容入口应返回统一入口（ConnPool=代理）")
		}

		// 代表性普通仓储调用面物理池身份逐个断言：结构化写→默认写事务固定写池；结构化
		// 读→读派发；原生查询→分类读池；事务→写池唯一连接
		rsBefore := st.router.Stats()
		p := &protoParent{Name: "combo-p"}
		if err := gormDB.WithContext(ctx).Create(p).Error; err != nil {
			t.Fatalf("统一入口结构化写失败: %v", err)
		}
		var name string
		if err := gormDB.WithContext(ctx).Raw(
			"SELECT name FROM proto_parents WHERE id = ?", p.ID).Scan(&name).Error; err != nil {
			t.Fatalf("统一入口原生读失败: %v", err)
		}
		var all []*protoParent
		if err := gormDB.WithContext(ctx).Find(&all).Error; err != nil {
			t.Fatalf("统一入口结构化读失败: %v", err)
		}
		if rs := st.router.Stats(); rs.ReadDispatch != rsBefore.ReadDispatch+2 || rs.BeginWriteTx != rsBefore.BeginWriteTx+1 {
			t.Fatalf("统一入口应派发读池且经 BeginTx 固定写池，实际 %v（基线 %v）", rs, rsBefore)
		}
		if st2 := st.classifier.Stats(); st2.ClassifyCount < 1 {
			t.Fatalf("统一入口原生查询应经分类")
		}
		tx := gormDB.Begin()
		if tx.Error != nil {
			t.Fatalf("统一入口开启事务失败: %v", tx.Error)
		}
		if inUse := f.writeDB.Stats().InUse; inUse != 1 {
			t.Fatalf("事务应持有写池唯一连接（物理池身份），InUse=%d", inUse)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatalf("提交失败: %v", err)
		}

		// Close：编译池→读池→写池收尾，全部真实关闭、WAL/shm 删除、状态清零
		if err := Close(); err != nil {
			t.Fatalf("统一入口关闭失败: %v", err)
		}
		t.Logf("关闭后池连接: write open=%d/inUse=%d read open=%d/inUse=%d",
			f.writeDB.Stats().OpenConnections, f.writeDB.Stats().InUse,
			f.readDB.Stats().OpenConnections, f.readDB.Stats().InUse)
		if activeAccessRouter.Load() != nil {
			t.Fatalf("关闭后应清零统一入口状态")
		}
		if _, err := os.Stat(f.dbPath + "-wal"); !os.IsNotExist(err) {
			t.Fatalf("WAL 文件应随最后一条连接关闭收尾删除")
		}
		if _, err := os.Stat(f.dbPath + "-shm"); !os.IsNotExist(err) {
			t.Fatalf("shm 文件应随最后一条连接关闭收尾删除")
		}
	})

	t.Run("RouterOff_RWSplitOn_冻结旧分流清单恢复", func(t *testing.T) {
		f := newAccessRouterActivationFixture(t)
		t.Setenv(EnvAccessRouter, "0")
		if err := ActivateAccessRouter(); err != nil {
			t.Fatalf("代理关闭时激活应为零动作，实际: %v", err)
		}
		if activeAccessRouter.Load() != nil {
			t.Fatalf("代理关闭不得建分类器/编译池")
		}
		if gormDB != f.gormW {
			t.Fatalf("代理关闭时业务入口应保持原独立写入口")
		}
		if probeClassStatsSource.Load() != nil {
			t.Fatalf("代理关闭时编译池统计源不得装入")
		}

		// 冻结旧分流清单 13 个执行位置的兼容入口语义原样恢复：无事务 → 只读池；
		// 事务优先 → 事务实例；排除清单 3 个位置（:618/:680/:701）直用 r.db（=原写
		// 入口）保持写池——入口身份断言（同一 readDb(ctx) 入口覆盖全部 13 位置）
		if got := ReadDBFromContext(ctx, f.gormW); got != f.gormR {
			t.Fatalf("代理关闭×分流开启：无事务读应路由只读池（旧分流行为）")
		}
		tx := f.gormW.Begin()
		if tx.Error != nil {
			t.Fatalf("开启事务失败: %v", tx.Error)
		}
		txCtx := context.WithValue(ctx, TxKey, tx)
		if got := ReadDBFromContext(txCtx, f.gormW); got != tx {
			t.Fatalf("事务优先规则应保持：ctx 带事务路由事务实例")
		}
		if err := tx.Raw("SELECT COUNT(*) FROM proto_parents").Scan(new(int64)).Error; err != nil {
			t.Fatalf("旧路径事务内读取失败: %v", err)
		}
		if err := tx.Commit().Error; err != nil {
			t.Fatalf("提交失败: %v", err)
		}
	})

	t.Run("RouterOff_RWSplitOff_单写池基线恢复", func(t *testing.T) {
		f := newAccessRouterActivationFixture(t)
		t.Setenv(EnvAccessRouter, "0")
		t.Setenv(EnvPoolRWSplit, "0")
		gormReadDB = nil // Init 分流显式关闭形态：不建只读池
		if err := ActivateAccessRouter(); err != nil {
			t.Fatalf("代理关闭时激活应为零动作，实际: %v", err)
		}
		if got := ReadDBFromContext(ctx, f.gormW); got != f.gormW {
			t.Fatalf("旧开关关闭应恢复单写池访问（fallback 原入口）")
		}
		if activeAccessRouter.Load() != nil {
			t.Fatalf("代理关闭不得建分类器")
		}
	})

	t.Run("RouterOn_RWSplitOff_配置冲突明确报告", func(t *testing.T) {
		f := newAccessRouterActivationFixture(t)
		t.Setenv(EnvAccessRouter, "1")
		t.Setenv(EnvPoolRWSplit, "0")
		err := ActivateAccessRouter()
		if err == nil {
			t.Fatalf("代理开启×旧分流显式关闭应启动期明确报告配置冲突")
		}
		if !strings.Contains(err.Error(), "冲突") {
			t.Fatalf("冲突报告应说明冲突语义，实际: %v", err)
		}
		if activeAccessRouter.Load() != nil || gormDB != f.gormW {
			t.Fatalf("冲突时入口不得交换、状态不得建立")
		}
	})
}
