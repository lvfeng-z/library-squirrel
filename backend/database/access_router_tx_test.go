package database

// 统一数据库访问代理（阶段3 生产实现）的事务契约与原生边界套件：真实 SQLite CGO +
// 临时文件库（WAL 多池形态，与生产装配同构）。覆盖退出标准的事务各行——物理连接池
// 身份、只读限制、写事务读己之写、提交后新读可见、回滚不泄漏、嵌套保存点、取消、
// 事务连接恢复、已结束事务复用报错、连接重建配置恢复、关闭顺序；事务内/外非法连接级
// 命令与多语句拒绝及拒绝后数据、事务可用性、复用连接配置核对；原生分类错误安全返回
// 且不重复执行。与原型（access_router_test.go 上半部 stub 分类器）互补：本文件全部
// 走生产 accessRouter + sqlClassifier。
//
// 测试隔离：单库（本文件，独享临时文件）与多池测试共享 t.TempDir 独立库文件，互不
// 共享包级状态（不触碰 gormDB/gormReadDB/activeAccessRouter 全局）。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// accessRouterFixture 生产代理 + 分类器 + 真实双池夹具：写池生产口径 MaxOpenConns(1)、
// 只读池 query_only 物理防线、独立编译池 1 连接；结构装配走独立 setup GORM（直连写池，
// 代理尚未接管）。统一入口经 openAccessRouterEntry（与生产 ActivateAccessRouter 同构：
// 分类器先于 gorm.Open 建立，dialector 版本探测恰好产生 1 次启动期分类）
type accessRouterFixture struct {
	unifiedDB  *gorm.DB
	router     *accessRouter
	classifier *sqlClassifier
	writeDB    *sql.DB
	readDB     *sql.DB
}

func newAccessRouterFixture(t *testing.T) *accessRouterFixture {
	t.Helper()
	if testing.Short() {
		t.Skip("SQLite 驱动依赖 CGO")
	}

	dbPath := filepath.Join(t.TempDir(), "access-router-prod.db")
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

	// 结构装配走独立 setup GORM（直连写池，代理尚未接管）
	setup, err := gorm.Open(sqlite.New(sqlite.Config{Conn: writeDB}), &gorm.Config{})
	if err != nil {
		t.Fatalf("setup GORM 装配失败: %v", err)
	}
	if err := setup.AutoMigrate(&protoParent{}, &protoChild{}); err != nil {
		t.Fatalf("实体迁移失败: %v", err)
	}

	classifier, err := newSQLClassifier(sqlClassifierConfigFromEnv(dsn))
	if err != nil {
		_ = readDB.Close()
		_ = writeDB.Close()
		t.Fatalf("建立分类器失败: %v", err)
	}
	t.Cleanup(func() {
		// 先读后写收尾：读连接全部退出后，写池最后关闭的连接完成 WAL 收尾
		_ = readDB.Close()
		_ = classifier.Close()
		_ = writeDB.Close()
	})
	router := &accessRouter{
		writeDB:    writeDB,
		readDB:     readDB,
		classifier: classifier,
	}
	unified, err := openAccessRouterEntry(router)
	if err != nil {
		t.Fatalf("统一入口装配失败: %v", err)
	}

	// 装配即分类能力就绪（原型发现①）：dialector 版本探测（select sqlite_version()）
	// 经代理恰好产生 1 次端到端分类、1 次真实编译
	stats := classifier.Stats()
	if stats.ClassifyCount != 1 || stats.CompileCount != 1 {
		t.Fatalf("启动期 dialector 版本探测应恰好分类并编译各 1 次，实际 classify=%d compile=%d",
			stats.ClassifyCount, stats.CompileCount)
	}
	// 启动探测应落读池（SELECT 性质）且写池零派发
	if rs := router.Stats(); rs.ReadDispatch < 1 || rs.WriteDispatch != 0 {
		t.Fatalf("启动期版本探测应派发读池且零写派发，实际 %v", rs)
	}

	return &accessRouterFixture{
		unifiedDB:  unified,
		router:     router,
		classifier: classifier,
		writeDB:    writeDB,
		readDB:     readDB,
	}
}

// TestAccessRouterTxContract 事务契约逐项断言：物理池身份（写池唯一连接占用 + 直取
// 饿死证物）、事务内零分类零派发、读己之写、ctx 事务恢复先于分类、恢复路径边界检查、
// 提交后新读可见、回滚不泄漏、嵌套保存点、WithTransactionContext 既有事务恢复、
// 统一入口事务 ctx 上再开新事务显式拒绝、短只读事务物理只读、已结束事务复用报错、
// 取消即时返回
func TestAccessRouterTxContract(t *testing.T) {
	if testing.Short() {
		t.Skip("SQLite 驱动依赖 CGO")
	}
	f := newAccessRouterFixture(t)
	ctx := context.Background()

	// ① 写事务固定唯一写连接：InUse=1 物理证据；同窗直取写池连接饿死（200ms 内取
	// 不到连接）反证事务连接确实来自写池
	tx := f.unifiedDB.Begin()
	if tx.Error != nil {
		t.Fatalf("开启事务失败: %v", tx.Error)
	}
	if inUse := f.writeDB.Stats().InUse; inUse != 1 {
		t.Fatalf("事务应持有写池唯一连接，InUse=%d", inUse)
	}
	starveCtx, starveCancel := context.WithTimeout(ctx, 200*time.Millisecond)
	_, starveErr := f.writeDB.ExecContext(starveCtx, "INSERT INTO proto_parents (name) VALUES ('starve')")
	starveCancel()
	if starveErr == nil {
		t.Fatalf("事务持有写池唯一连接期间，直取写池应因池耗尽而失败")
	}
	if rs := f.router.Stats(); rs.BeginWriteTx != 1 || rs.TxRecover != 0 {
		t.Fatalf("Begin 应经代理 BeginTx 恰好 1 次且零恢复，实际 %v", rs)
	}

	// ② 事务内结构化写 + 原生读：全部走事务连接（GORM 事务实例零咨询代理），零分类
	p := &protoParent{Name: "tx-p1", Items: []protoChild{{Name: "c1"}}}
	if err := tx.Create(p).Error; err != nil {
		t.Fatalf("事务内结构化写失败: %v", err)
	}
	if p.ID == 0 {
		t.Fatalf("事务内 Create 主键未回填")
	}
	var inTxName string
	if err := tx.Raw("SELECT name FROM proto_parents WHERE id = ?", p.ID).Scan(&inTxName).Error; err != nil {
		t.Fatalf("事务内原生读失败: %v", err)
	}
	if inTxName != "tx-p1" {
		t.Fatalf("事务内读己之写不符: %q", inTxName)
	}
	if st := f.classifier.Stats(); st.ClassifyCount != 1 {
		t.Fatalf("事务内操作不得分类（事务连接优先），实际分类数 %d", st.ClassifyCount)
	}

	// ③ ctx 事务恢复先于分类：统一入口带事务 ctx 的原生读写落事务连接（可见事务内
	// 未提交行），零分类零读写池派发
	txCtx := context.WithValue(ctx, TxKey, tx)
	recoverBefore := f.router.Stats()
	if err := f.unifiedDB.WithContext(txCtx).Exec(
		"INSERT INTO proto_children (parent_id, name) VALUES (?, ?)", p.ID, "c2").Error; err != nil {
		t.Fatalf("事务恢复路径原生写失败: %v", err)
	}
	var kidCount int64
	if err := f.unifiedDB.WithContext(txCtx).Raw(
		"SELECT COUNT(*) FROM proto_children WHERE parent_id = ?", p.ID).Scan(&kidCount).Error; err != nil {
		t.Fatalf("事务恢复路径原生读失败: %v", err)
	}
	if kidCount != 2 {
		t.Fatalf("事务恢复路径应读写同一事务连接（读己之写 2 行），实际 %d", kidCount)
	}
	if rs := f.router.Stats(); rs.TxRecover != recoverBefore.TxRecover+2 {
		t.Fatalf("事务恢复应恰好发生 2 次，实际 %v", rs)
	}
	if st := f.classifier.Stats(); st.ClassifyCount != 1 {
		t.Fatalf("事务恢复路径不得分类，实际分类数 %d", st.ClassifyCount)
	}
	if inUse := f.writeDB.Stats().InUse; inUse != 1 {
		t.Fatalf("恢复路径不得从写池取新连接，InUse=%d", inUse)
	}

	// ④ 恢复路径边界检查（已绑定事务不能跳过）：非法连接级命令拒绝且不执行，
	// 事务仍可用
	if err := f.unifiedDB.WithContext(txCtx).Exec("PRAGMA foreign_keys = OFF").Error; !errors.Is(err, ErrNativeSQLRejected) {
		t.Fatalf("事务内 PRAGMA 应被边界拒绝，实际: %v", err)
	}
	var still int64
	if err := tx.Raw("SELECT COUNT(*) FROM proto_children").Scan(&still).Error; err != nil {
		t.Fatalf("边界拒绝后事务应仍可用: %v", err)
	}
	if still != 2 {
		t.Fatalf("边界拒绝不得产生副作用，实际子行 %d", still)
	}

	// ⑤ 提交：连接归还 + 新读（读池）可见（WAL 快照推进）
	if err := tx.Commit().Error; err != nil {
		t.Fatalf("提交事务失败: %v", err)
	}
	if inUse := f.writeDB.Stats().InUse; inUse != 0 {
		t.Fatalf("提交后写池连接应归还，InUse=%d", inUse)
	}
	var committed int64
	if err := f.readDB.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM proto_parents WHERE id = ?", p.ID).Scan(&committed); err != nil {
		t.Fatalf("提交后读池查询失败: %v", err)
	}
	if committed != 1 {
		t.Fatalf("提交后读池应见 1 行，实际 %d", committed)
	}

	// ⑥ 已结束事务复用显式报错：恢复路径拿到已提交的 *sql.Tx → ErrTxDone
	if err := f.unifiedDB.WithContext(txCtx).Raw(
		"SELECT COUNT(*) FROM proto_parents").Scan(&committed).Error; err == nil {
		t.Fatalf("已提交事务的恢复复用应报错（ErrTxDone）")
	}

	// ⑦ 回滚不泄漏：业务事务入口 fn 错误自动回滚、无残留行
	txErr := f.unifiedDB.Transaction(func(t2 *gorm.DB) error {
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

	// ⑧ 嵌套保存点：事务实例上嵌套 Transaction → 保存点回滚仅撤销内层，外层提交保留
	outerErr := f.unifiedDB.Transaction(func(outer *gorm.DB) error {
		if err := outer.Exec("INSERT INTO proto_parents (name) VALUES ('sp-outer')").Error; err != nil {
			return err
		}
		innerErr := outer.Transaction(func(inner *gorm.DB) error {
			if err := inner.Exec("INSERT INTO proto_parents (name) VALUES ('sp-inner')").Error; err != nil {
				return err
			}
			return errors.New("内层失败触发保存点回滚")
		})
		if innerErr == nil {
			return errors.New("内层错误应上抛")
		}
		return nil
	})
	if outerErr != nil {
		t.Fatalf("嵌套保存点外层事务失败: %v", outerErr)
	}
	var spCount map[string]int64 = map[string]int64{}
	for _, name := range []string{"sp-outer", "sp-inner"} {
		var n int64
		if err := f.readDB.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM proto_parents WHERE name = ?", name).Scan(&n); err != nil {
			t.Fatalf("保存点核对失败: %v", err)
		}
		spCount[name] = n
	}
	if spCount["sp-outer"] != 1 || spCount["sp-inner"] != 0 {
		t.Fatalf("保存点语义不符：外层应保留 1 行、内层应回滚 0 行，实际 %v", spCount)
	}

	// ⑨ WithTransactionContext 既有事务恢复：ctx 带事务时内层沿用既有事务（保存点），
	// 内层失败回滚保存点、外层提交保留；fn 成功不改变事务所有权
	withTxErr := WithTransactionContext(ctx, f.unifiedDB, func(outerTx *gorm.DB) error {
		txCtx2 := context.WithValue(ctx, TxKey, outerTx)
		innerErr := WithTransactionContext(txCtx2, f.unifiedDB, func(innerTx *gorm.DB) error {
			if err := innerTx.Exec("INSERT INTO proto_parents (name) VALUES ('wtc-inner')").Error; err != nil {
				return err
			}
			return errors.New("WithTransactionContext 内层失败")
		})
		if innerErr == nil {
			return errors.New("WithTransactionContext 内层错误应上抛")
		}
		if inUse := f.writeDB.Stats().InUse; inUse != 1 {
			t.Fatalf("嵌套调用不得开第二个写事务（唯一连接已被外层持有），InUse=%d", inUse)
		}
		return outerTx.Exec("INSERT INTO proto_parents (name) VALUES ('wtc-outer')").Error
	})
	if withTxErr != nil {
		t.Fatalf("WithTransactionContext 嵌套失败: %v", withTxErr)
	}
	var wtcCount map[string]int64 = map[string]int64{}
	for _, name := range []string{"wtc-outer", "wtc-inner"} {
		var n int64
		if err := f.readDB.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM proto_parents WHERE name = ?", name).Scan(&n); err != nil {
			t.Fatalf("WithTransactionContext 核对失败: %v", err)
		}
		wtcCount[name] = n
	}
	if wtcCount["wtc-outer"] != 1 || wtcCount["wtc-inner"] != 0 {
		t.Fatalf("WithTransactionContext 保存点语义不符：外层 1 行、内层 0 行，实际 %v", wtcCount)
	}

	// ⑩ 统一入口在事务 ctx 上再开新事务显式拒绝（非 ErrInvalidTransaction——GORM
	// BeginTransaction 回调会吞该哨兵并在无事务保护下继续执行）；拒绝后事务仍可用
	if rejectErr := WithTransactionContext(ctx, f.unifiedDB, func(outerTx *gorm.DB) error {
		txCtx3 := context.WithValue(ctx, TxKey, outerTx)
		rejectErr := f.unifiedDB.WithContext(txCtx3).Create(&protoParent{Name: "reject-me"}).Error
		if rejectErr == nil {
			return errors.New("统一入口事务 ctx 上开默认写事务应被显式拒绝")
		}
		if errors.Is(rejectErr, gorm.ErrInvalidTransaction) {
			return fmt.Errorf("拒绝错误不得是 ErrInvalidTransaction（会被回调吞错）: %v", rejectErr)
		}
		if !strings.Contains(rejectErr.Error(), "已携带事务") {
			return fmt.Errorf("拒绝错误应说明事务 ctx 形态: %v", rejectErr)
		}
		var n int64
		if err := outerTx.Raw("SELECT COUNT(*) FROM proto_parents WHERE name = 'reject-me'").Scan(&n).Error; err != nil {
			return err
		}
		if n != 0 {
			return fmt.Errorf("拒绝的默认写事务不得落行，实际 %d", n)
		}
		return outerTx.Exec("INSERT INTO proto_parents (name) VALUES ('after-reject')").Error
	}); rejectErr != nil {
		t.Fatalf("事务 ctx 拒绝形态断言失败: %v", rejectErr)
	}
	var afterReject int64
	if err := f.readDB.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM proto_parents WHERE name = 'after-reject'").Scan(&afterReject); err != nil {
		t.Fatalf("拒绝后事务可用性核对失败: %v", err)
	}
	if afterReject != 1 {
		t.Fatalf("拒绝后事务应可继续写入并提交，实际 %d", afterReject)
	}

	// ⑪ 短只读事务固定只读池连接：写入被 query_only 物理拦截；写池零占用
	rtx := f.unifiedDB.Begin(&sql.TxOptions{ReadOnly: true})
	if rtx.Error != nil {
		t.Fatalf("开启只读事务失败: %v", rtx.Error)
	}
	if inUse := f.readDB.Stats().InUse; inUse != 1 {
		t.Fatalf("只读事务应持有读池连接，读池 InUse=%d", inUse)
	}
	if inUse := f.writeDB.Stats().InUse; inUse != 0 {
		t.Fatalf("只读事务不得占用写池，写池 InUse=%d", inUse)
	}
	var roVal int64
	if err := rtx.Raw("SELECT COUNT(*) FROM proto_parents").Scan(&roVal).Error; err != nil {
		t.Fatalf("只读事务内查询失败: %v", err)
	}
	if roVal == 0 {
		t.Fatalf("只读事务应见已提交行")
	}
	if err := rtx.Exec("INSERT INTO proto_parents (name) VALUES ('ro-write')").Error; err == nil {
		t.Fatalf("只读事务内写入应被 query_only 拦截")
	} else if !strings.Contains(err.Error(), "readonly") {
		t.Fatalf("只读拦截错误应含 readonly 语义，实际: %v", err)
	}
	if err := rtx.Rollback().Error; err != nil {
		t.Fatalf("只读事务回滚失败: %v", err)
	}
	if rs := f.router.Stats(); rs.BeginReadTx != 1 {
		t.Fatalf("只读事务应经代理 BeginTx 开启且恰好 1 次，实际 %v", rs)
	}

	// ⑫ 取消即时返回：已取消 ctx 的统一入口查询不得占用连接等待
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	done := make(chan error, 1)
	go func() {
		done <- f.unifiedDB.WithContext(canceled).Raw("SELECT COUNT(*) FROM proto_parents").Scan(&roVal).Error
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatalf("已取消 ctx 的查询应失败")
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("已取消 ctx 的查询未即时返回")
	}

	// 全部操作结束后双池连接均归还
	if inUse := f.writeDB.Stats().InUse; inUse != 0 {
		t.Fatalf("写池连接应全部归还，InUse=%d", inUse)
	}
	if inUse := f.readDB.Stats().InUse; inUse != 0 {
		t.Fatalf("读池连接应全部归还，InUse=%d", inUse)
	}
}

// TestAccessRouterNativeBoundaryMatrix 事务内/外非法语句拒绝矩阵：连接级命令（PRAGMA
// 设置）、ATTACH、显式事务控制、多语句注入逐例拒绝（errors.Is ErrNativeSQLRejected）；
// 拒绝不占编译连接（编译计数零增量）、不执行任何输入语句（业务数据不变）；拒绝后当前
// 事务仍可用、复用连接的只读与外键配置不变；单条语句可选结尾分号与注释内分号放行
func TestAccessRouterNativeBoundaryMatrix(t *testing.T) {
	if testing.Short() {
		t.Skip("SQLite 驱动依赖 CGO")
	}
	f := newAccessRouterFixture(t)
	ctx := context.Background()

	// 种子基线
	seed := &protoParent{Name: "boundary-seed"}
	if err := f.unifiedDB.Create(seed).Error; err != nil {
		t.Fatalf("种子写入失败: %v", err)
	}

	baseline := f.classifier.Stats()
	rejected := []string{
		"PRAGMA foreign_keys = OFF",
		"PRAGMA temp_store = MEMORY;",
		"ATTACH DATABASE 'x.db' AS aux",
		"BEGIN",
		"COMMIT;",
		"SAVEPOINT sp",
		"VACUUM",
		"SELECT 1; INSERT INTO proto_parents (name) VALUES ('injected')",
		"/* 头注释 ; */ PRAGMA query_only = OFF",
		"DELETE FROM proto_parents WHERE id = ?; DROP TABLE proto_children",
	}
	for i, stmt := range rejected {
		// 事务外（参数绑定的语句用占位符形态验证拒绝同样先于绑定展开）
		if err := f.unifiedDB.Exec(stmt, seed.ID).Error; !errors.Is(err, ErrNativeSQLRejected) {
			t.Fatalf("第 %d 例事务外应边界拒绝: %q，实际: %v", i+1, stmt, err)
		}
		// 事务内（事务实例直达 → 回调标注层先行检查）
		tx := f.unifiedDB.Begin()
		if tx.Error != nil {
			t.Fatalf("第 %d 例开启事务失败: %v", i+1, tx.Error)
		}
		if err := tx.Exec(stmt, seed.ID).Error; !errors.Is(err, ErrNativeSQLRejected) {
			t.Fatalf("第 %d 例事务内应边界拒绝: %q，实际: %v", i+1, stmt, err)
		}
		// 拒绝后当前事务仍可用（合法语句照常执行）且回滚收口
		if err := tx.Exec("INSERT INTO proto_parents (name) VALUES ('tx-still-ok')").Error; err != nil {
			t.Fatalf("第 %d 例拒绝后事务应仍可用: %v", i+1, err)
		}
		if err := tx.Rollback().Error; err != nil {
			t.Fatalf("第 %d 例回滚失败: %v", i+1, err)
		}
	}

	// 拒绝全程零编译连接占用（边界检查独立于分类编译）、逐例计入边界拒绝计数
	after := f.classifier.Stats()
	if after.CompileCount != baseline.CompileCount {
		t.Fatalf("边界拒绝不得占用编译连接（编译增量 %d）", after.CompileCount-baseline.CompileCount)
	}
	if delta := after.BoundaryCount - baseline.BoundaryCount; delta != int64(len(rejected))*2 {
		t.Fatalf("边界拒绝计数应为 %d（事务内外各一次），实际增量 %d", len(rejected)*2, delta)
	}

	// 业务数据不变：注入行、事务内临时行均未落库
	var total int64
	if err := f.readDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM proto_parents").Scan(&total); err != nil {
		t.Fatalf("数据核对失败: %v", err)
	}
	if total != 1 {
		t.Fatalf("拒绝矩阵不得改变业务数据（应仅种子 1 行），实际 %d", total)
	}

	// 复用连接配置不变：读池连接 query_only=1/temp_store=2；写池连接 foreign_keys=1
	rConn, err := f.readDB.Conn(ctx)
	if err != nil {
		t.Fatalf("借读池连接失败: %v", err)
	}
	assertRouterConnConfig(t, ctx, rConn, true)
	if err := rConn.Close(); err != nil {
		t.Fatalf("归还读池连接失败: %v", err)
	}
	wConn, err := f.writeDB.Conn(ctx)
	if err != nil {
		t.Fatalf("借写池连接失败: %v", err)
	}
	assertRouterConnConfig(t, ctx, wConn, false)
	if err := wConn.Close(); err != nil {
		t.Fatalf("归还写池连接失败: %v", err)
	}

	// 放行形态：单条语句的可选结尾分号、引号与注释内分号（真语句照常执行）
	if err := f.unifiedDB.Exec("INSERT INTO proto_parents (name) VALUES ('semi ; ok') ;").Error; err != nil {
		t.Fatalf("可选结尾分号应放行: %v", err)
	}
	var semiName string
	if err := f.unifiedDB.Raw("SELECT name FROM proto_parents WHERE name = 'semi ; ok'").Scan(&semiName).Error; err != nil {
		t.Fatalf("分号放行语句读回失败: %v", err)
	}
	if semiName != "semi ; ok" {
		t.Fatalf("分号放行语句结果不符: %q", semiName)
	}
}

// assertRouterConnConfig 连接级配置核对：只读连接 query_only=1，全部连接
// temp_store=MEMORY(2)、foreign_keys=on(1)
func assertRouterConnConfig(t *testing.T, ctx context.Context, conn *sql.Conn, readOnly bool) {
	t.Helper()
	var store, qonly, fk int64
	if err := conn.QueryRowContext(ctx, "PRAGMA temp_store").Scan(&store); err != nil || store != 2 {
		t.Fatalf("连接 temp_store 应为 2，实际 %d（err=%v）", store, err)
	}
	if err := conn.QueryRowContext(ctx, "PRAGMA query_only").Scan(&qonly); err != nil {
		t.Fatalf("读回 query_only 失败: %v", err)
	}
	wantQ := int64(0)
	if readOnly {
		wantQ = 1
	}
	if qonly != wantQ {
		t.Fatalf("连接 query_only 应为 %d，实际 %d", wantQ, qonly)
	}
	if err := conn.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&fk); err != nil || fk != 1 {
		t.Fatalf("连接 foreign_keys 应为 1，实际 %d（err=%v）", fk, err)
	}
}

// TestAccessRouterClassifyErrorSafe 原生分类错误安全返回且不重复执行：语法错误语句
// （白名单合法但编译失败）返回 ErrSQLClassify、不落任何行；失败不缓存——重试重新编译
// 且仍报错（不产生重复执行副作用）；分类成功后 RETURNING 写语句落写池且返回行保真
func TestAccessRouterClassifyErrorSafe(t *testing.T) {
	if testing.Short() {
		t.Skip("SQLite 驱动依赖 CGO")
	}
	f := newAccessRouterFixture(t)
	ctx := context.Background()

	seed := &protoParent{Name: "safe-seed"}
	if err := f.unifiedDB.Create(seed).Error; err != nil {
		t.Fatalf("种子写入失败: %v", err)
	}

	badSQL := "SELECT id FROM proto_parents WHERE id = ? AND" // 首关键字合法、编译必败
	baseline := f.classifier.Stats()
	for attempt := 0; attempt < 2; attempt++ {
		var id int64
		err := f.unifiedDB.Raw(badSQL, seed.ID).Scan(&id).Error
		if !errors.Is(err, ErrSQLClassify) {
			t.Fatalf("第 %d 次语法错误语句应返回 ErrSQLClassify，实际: %v", attempt+1, err)
		}
	}
	after := f.classifier.Stats()
	// 失败结果不得入缓存：两次重试各自真实预编译（PrepareCount 增量 2；CompileCount
	// 只计成功编译，失败计入 Failures）
	if delta := after.PrepareCount - baseline.PrepareCount; delta != 2 {
		t.Fatalf("失败重试应各自真实预编译（失败不入缓存），预编译增量 %d", delta)
	}
	if delta := after.Failures - baseline.Failures; delta != 2 {
		t.Fatalf("两次失败应计入失败计数，实际增量 %d", delta)
	}
	var total int64
	if err := f.readDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM proto_parents").Scan(&total); err != nil {
		t.Fatalf("数据核对失败: %v", err)
	}
	if total != 1 {
		t.Fatalf("分类失败语句不得执行（应仅种子 1 行），实际 %d", total)
	}

	// 分类成功的写语句（UPDATE...RETURNING）落写池且返回行保真；写派发计数 +1
	dispatchBefore := f.router.Stats()
	rows, err := f.unifiedDB.Raw(
		"UPDATE proto_parents SET name = ? WHERE id = ? RETURNING id", "safe-renamed", seed.ID).Rows()
	if err != nil {
		t.Fatalf("UPDATE RETURNING 失败: %v", err)
	}
	returned := 0
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("RETURNING 行扫描失败: %v", err)
		}
		if id != seed.ID {
			t.Fatalf("RETURNING 应返回目标 id %d，实际 %d", seed.ID, id)
		}
		returned++
	}
	rows.Close()
	if returned != 1 {
		t.Fatalf("UPDATE RETURNING 应返回 1 行，实际 %d", returned)
	}
	if rs := f.router.Stats(); rs.WriteDispatch != dispatchBefore.WriteDispatch+1 {
		t.Fatalf("分类写语句应派发写池恰好 1 次，实际 %v", rs)
	}
	if inUse := f.writeDB.Stats().InUse; inUse != 0 {
		t.Fatalf("行集关闭后写池连接应归还，InUse=%d", inUse)
	}
}

// TestAccessRouterConnectionRebuild 连接重建后的逐连接配置恢复：强制淘汰物理连接
// （空闲上限置零，归还即关闭）后，写池/读池重建连接经连接钩子恢复 temp_store、
// query_only 与 foreign_keys——代理路由的物理防线在重建后保持
func TestAccessRouterConnectionRebuild(t *testing.T) {
	if testing.Short() {
		t.Skip("SQLite 驱动依赖 CGO")
	}
	f := newAccessRouterFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 写池重建：钉住首条连接 → 空闲上限置零归还即物理关闭 → 重建连接配置不变
	wFirst, err := f.writeDB.Conn(ctx)
	if err != nil {
		t.Fatalf("钉住写池首条连接失败: %v", err)
	}
	closesBefore := f.writeDB.Stats().MaxIdleClosed
	f.writeDB.SetMaxIdleConns(0)
	if err := wFirst.Close(); err != nil {
		t.Fatalf("归还写池连接失败: %v", err)
	}
	if got := f.writeDB.Stats().MaxIdleClosed - closesBefore; got != 1 {
		t.Fatalf("写池连接应已物理关闭，MaxIdleClosed 增量 %d", got)
	}
	f.writeDB.SetMaxIdleConns(1)
	wRebuilt, err := f.writeDB.Conn(ctx)
	if err != nil {
		t.Fatalf("写池重建连接失败: %v", err)
	}
	assertRouterConnConfig(t, ctx, wRebuilt, false)
	if err := wRebuilt.Close(); err != nil {
		t.Fatalf("归还写池重建连接失败: %v", err)
	}

	// 读池重建：同手法，重建连接恢复只读防线
	rFirst, err := f.readDB.Conn(ctx)
	if err != nil {
		t.Fatalf("钉住读池首条连接失败: %v", err)
	}
	closesBefore = f.readDB.Stats().MaxIdleClosed
	f.readDB.SetMaxIdleConns(0)
	if err := rFirst.Close(); err != nil {
		t.Fatalf("归还读池连接失败: %v", err)
	}
	if got := f.readDB.Stats().MaxIdleClosed - closesBefore; got != 1 {
		t.Fatalf("读池连接应已物理关闭，MaxIdleClosed 增量 %d", got)
	}
	f.readDB.SetMaxIdleConns(2)
	rRebuilt, err := f.readDB.Conn(ctx)
	if err != nil {
		t.Fatalf("读池重建连接失败: %v", err)
	}
	assertRouterConnConfig(t, ctx, rRebuilt, true)
	if err := rRebuilt.Close(); err != nil {
		t.Fatalf("归还读池重建连接失败: %v", err)
	}

	// 重建后统一入口读写照常（分类缓存不受连接重建影响）
	p := &protoParent{Name: "rebuild-seed"}
	if err := f.unifiedDB.Create(p).Error; err != nil {
		t.Fatalf("重建后统一入口写入失败: %v", err)
	}
	var n int64
	if err := f.unifiedDB.Raw("SELECT COUNT(*) FROM proto_parents").Scan(&n).Error; err != nil {
		t.Fatalf("重建后统一入口读取失败: %v", err)
	}
	if n != 1 {
		t.Fatalf("重建后读取应见种子 1 行，实际 %d", n)
	}
}

// TestAccessRouterCloseOrder 关闭顺序与收尾：统一入口状态下 Close 按编译池→读池→
// 写池收尾（读连接先退出、写池最后完成 WAL 收尾），全部池真实关闭（后续查询报错）、
// WAL/shm 文件收尾删除、状态清零（残余调用如实报错）
func TestAccessRouterCloseOrder(t *testing.T) {
	if testing.Short() {
		t.Skip("SQLite 驱动依赖 CGO")
	}
	dbPath := filepath.Join(t.TempDir(), "access-router-close.db")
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
	readDB.SetMaxOpenConns(1)
	readDB.SetMaxIdleConns(1)

	setup, err := gorm.Open(sqlite.New(sqlite.Config{Conn: writeDB}), &gorm.Config{})
	if err != nil {
		t.Fatalf("setup GORM 装配失败: %v", err)
	}
	if err := setup.AutoMigrate(&protoParent{}); err != nil {
		t.Fatalf("实体迁移失败: %v", err)
	}
	classifier, err := newSQLClassifier(sqlClassifierConfigFromEnv(dsn))
	if err != nil {
		t.Fatalf("建立分类器失败: %v", err)
	}
	unified, err := openAccessRouterEntry(&accessRouter{writeDB: writeDB, readDB: readDB, classifier: classifier})
	if err != nil {
		t.Fatalf("统一入口装配失败: %v", err)
	}
	if err := unified.Exec("INSERT INTO proto_parents (name) VALUES ('pre-close')").Error; err != nil {
		t.Fatalf("关闭前写入失败: %v", err)
	}

	// 分类器关闭先行断言：关闭后统一入口未知语句即时按关闭错误返回（不再执行）
	if err := classifier.Close(); err != nil {
		t.Fatalf("关闭分类器失败: %v", err)
	}
	if err := unified.Raw("SELECT COUNT(*) FROM proto_parents").Scan(new(int64)).Error; !errors.Is(err, ErrSQLClassify) {
		t.Fatalf("分类器关闭后未知语句应返回 ErrSQLClassify，实际: %v", err)
	}

	// 读池先关、写池最后：与 Close 收尾顺序同构的手法验证（读连接全部退出后写池
	// 关闭才能完成 WAL 收尾）
	if err := readDB.Close(); err != nil {
		t.Fatalf("关闭读池失败: %v", err)
	}
	if err := writeDB.Close(); err != nil {
		t.Fatalf("关闭写池失败: %v", err)
	}
	if _, err := os.Stat(dbPath + "-wal"); !os.IsNotExist(err) {
		t.Fatalf("WAL 文件应在最后一条连接关闭时收尾删除")
	}
	if _, err := os.Stat(dbPath + "-shm"); !os.IsNotExist(err) {
		t.Fatalf("shm 文件应在最后一条连接关闭时收尾删除")
	}
	if _, err := writeDB.QueryContext(context.Background(), "SELECT 1"); err == nil {
		t.Fatalf("关闭后的写池查询应报错")
	}
}
