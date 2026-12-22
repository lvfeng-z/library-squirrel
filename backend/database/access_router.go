// 统一数据库访问代理（方案 2.1/2.2，阶段3）：业务统一 GORM 入口的连接池层代理。
// 以 `gorm.ConnPool` + `gorm.ConnPoolBeginner` 实现，经 `sqlite.Config{Conn: 代理}`
// 注入为统一业务 GORM 入口的连接池；连接选择按统一优先级（方案 2.2）：
//
//	1/2  基础设施显式持有连接（迁移/维护走代理接管前的独立写 GORM 入口，不经代理）
//	3    ctx 携带事务（TxKey）→ 恢复该事务连接（先于一切分类；恢复前先做原生 SQL
//	     边界检查——已绑定事务不能跳过检查，方案 3.1）
//	4/5  新事务经代理 BeginTx：普通写事务固定唯一写连接；短只读事务固定只读池连接
//	     （物理防线 = 读池连接 query_only 钩子，驱动 ReadOnly 选项不被 go-sqlite3 支持）
//	6/7  事务外 GORM 结构化操作：回调标注已知性质直配读/写池，零分类
//	8    事务外性质未知原生 SQL：边界检查 + 完整模板分类缓存（sql_classifier），
//	     读→读池、可能写→写池
//
// 事务实例（*sql.Tx，gorm.TxCommitter）上的操作由 GORM 直接使用事务连接，代理不被
// 咨询——事务内零额外分类；事务实例直达的原生 SQL 边界检查在回调标注层先行落实
//（installRouteMarks）。GORM 自身的保存点命令（嵌套 Transaction）经
// accessRouterDialector 专用受控路径直达事务连接，凭基础设施身份区别于业务原生 SQL。
// 代理不实现 Commit/Rollback（非 TxCommitter），GORM 不会把统一入口误判为已在事务中。
//
// 装配序（方案 2.3）：启动迁移成功后才激活统一入口（ActivateAccessRouter）——迁移
// 与外键舞步走代理接管前的独立写 GORM 入口；激活时先建分类器（装配即分类能力就绪，
// 原型发现①：dialector Initialize 经代理直查 select sqlite_version()），再 Open 统一
// 入口并安装标注回调，最后整体交换包级业务入口。gorm.Open 单入口编译检查 =
// `go test . -run '^$'`。

package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync/atomic"

	pkglogger "github.com/library-squirrel/backend/base/logger"
	"github.com/library-squirrel/backend/base/probe"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// EnvAccessRouter 统一访问代理开关（进程启动期）：阶段7 终验转正后默认启用——
// 显式「关」值（0/false/off/no，大小写不敏感）整批回退冻结的旧分流清单
//（ReadDBFromContext 原行为），编译池与分类缓存零介入；显式「开」值
//（1/true/on/yes，大小写不敏感）与未设置均启用统一入口（方案 2.3 默认启用
// 以完整终验为前提，终验通过后翻默认）
const EnvAccessRouter = "LIBSQ_ACCESS_ROUTER"

// accessRouterEnabled 代理开关解析：默认启用，仅显式「关」值整批回退——回退面
// 收口在 env 显式置 0/false/off/no（与 LIBSQ_POOL_RW 的「默认启用」同口径）
func accessRouterEnabled() bool {
	switch strings.ToLower(os.Getenv(EnvAccessRouter)) {
	case "0", "false", "off", "no":
		return false
	}
	return true
}

// routeKind 单次执行的已知路由性质：回调标注层能确定的读/写，或需语句分类的原生未知
type routeKind uint8

const (
	routeKindUnknown routeKind = iota
	routeKindRead
	routeKindWrite
)

// routeKindKey 回调标注的 context 载体：标注写入该次执行自身的 Statement.Context
// （随执行实例克隆），不落全局共享的 Config/Statement——一次查询选中的路由不会遗留
// 到后续链式查询；标注回调无跨执行状态（原型发现③）
type routeKindKey struct{}

// routeMarkCallbackName 统一标注回调注册名（六条回调链同名注册）
const routeMarkCallbackName = "access_router:route_mark"

func routeKindFromCtx(ctx context.Context) routeKind {
	if v, ok := ctx.Value(routeKindKey{}).(routeKind); ok {
		return v
	}
	return routeKindUnknown
}

// isTxCommitterPool 连接池是否为真实事务连接（*sql.Tx 满足 gorm.TxCommitter）：
// 事务实例直达的操作由 GORM 直接使用事务连接、代理不被咨询，其原生 SQL 边界检查
// 只能在回调标注层先行落实
func isTxCommitterPool(cp gorm.ConnPool) bool {
	if cp == nil {
		return false
	}
	c, ok := cp.(gorm.TxCommitter)
	return ok && c != nil
}

// installRouteMarks 在统一入口回调链头部注册性质标注回调：Create/Update/Delete 链=写，
// 结构化 Query 链=读。Statement.SQL 已预填（Raw/Exec/Row/Rows/Scan/Pluck 的原生形态
// 在链式构造期即写入 Statement.SQL，chainable_api.go:461）的执行一律标未知，由代理按
// SQL 分类决定——原生语句可能经任何回调链执行写入（含 RETURNING），不能按回调种类
// 断性质。事务实例直达（Statement.ConnPool 已是事务连接）的原生 SQL 在此先行边界检查
// （代理不被咨询，方案 3.1：已绑定事务不能跳过检查；GORM 自身保存点命令经
// accessRouterDialector 专用受控路径直达事务连接，不经本检查），拒绝经 AddError 中止
// 执行且不产生任何数据库副作用；classifier 非 nil 时事务路径拒绝同样计入
// BoundaryCount（分类路径拒绝已由 sqlClassifier.Classify 计入）
func installRouteMarks(db *gorm.DB, classifier *sqlClassifier) error {
	// 标注回调不得携带跨执行状态：每次执行的标注从基础性质独立起算
	mark := func(base routeKind) func(tx *gorm.DB) {
		return func(tx *gorm.DB) {
			if tx.Statement == nil || tx.Error != nil {
				return
			}
			kind := base
			if tx.Statement.SQL.Len() > 0 {
				kind = routeKindUnknown
				// 事务实例直达的原生 SQL：代理不会被咨询，边界检查在回调先行落实
				//（不占编译连接、先于执行；拒绝形态 errors.Is ErrNativeSQLRejected）
				if isTxCommitterPool(tx.Statement.ConnPool) {
					if err := checkNativeSQLBoundary(tx.Statement.SQL.String()); err != nil {
						if classifier != nil {
							classifier.boundaryCount.Add(1)
						}
						tx.AddError(err)
						return
					}
				}
			}
			tx.Statement.Context = context.WithValue(tx.Statement.Context, routeKindKey{}, kind)
		}
	}
	steps := []struct {
		name string
		reg  func() error
	}{
		{"create", func() error {
			return db.Callback().Create().Before("gorm:begin_transaction").Register(routeMarkCallbackName, mark(routeKindWrite))
		}},
		{"update", func() error {
			return db.Callback().Update().Before("gorm:begin_transaction").Register(routeMarkCallbackName, mark(routeKindWrite))
		}},
		{"delete", func() error {
			return db.Callback().Delete().Before("gorm:begin_transaction").Register(routeMarkCallbackName, mark(routeKindWrite))
		}},
		{"query", func() error {
			return db.Callback().Query().Before("gorm:query").Register(routeMarkCallbackName, mark(routeKindRead))
		}},
		{"row", func() error {
			return db.Callback().Row().Before("gorm:row").Register(routeMarkCallbackName, mark(routeKindRead))
		}},
		{"raw", func() error {
			return db.Callback().Raw().Before("gorm:raw").Register(routeMarkCallbackName, mark(routeKindUnknown))
		}},
	}
	for _, s := range steps {
		if err := s.reg(); err != nil {
			return fmt.Errorf("注册 %s 路由标注回调失败: %w", s.name, err)
		}
	}
	return nil
}

// accessRouter 统一访问代理：实现 gorm.ConnPool + gorm.ConnPoolBeginner，作为统一
// 业务 GORM 入口的连接池。连接选择见包注释优先级表；BeginTx 落实事务开连接：
// ctx 已携带事务的 Begin 显式拒绝（新事务所有权、提交、回滚必须与实际开启者对应，
// 方案 4.1——绝不能返回旧事务连接由新调用提交原事务；该错误不得是
// gorm.ErrInvalidTransaction，否则 BeginTransaction 回调会吞错并在无事务保护下执行）
type accessRouter struct {
	writeDB    *sql.DB
	readDB     *sql.DB
	classifier *sqlClassifier

	// 路由计数（测试与诊断；原子计数，Stats 快照读取）
	readDispatch  atomic.Int64 // 读池直配/分类读派发次数
	writeDispatch atomic.Int64 // 写池直配/分类写派发次数
	txRecover     atomic.Int64 // ctx 事务恢复次数
	beginWriteTx  atomic.Int64 // 写事务开启次数
	beginReadTx   atomic.Int64 // 短只读事务开启次数
}

// execPool 按统一优先级选出实际执行连接池：事务恢复（先于分类，恢复前先做原生
// SQL 边界检查）→ 回调已知性质直配 → 未知原生语句边界检查+分类。
func (r *accessRouter) execPool(ctx context.Context, query string) (gorm.ConnPool, error) {
	// 优先级3：ctx 携带事务 → 恢复事务连接，与实际 Statement 事务身份天然一致
	//（统一入口克隆的 Statement.ConnPool 仍是代理；代理只在自己身上被咨询，不存在
	// 「Statement 已绑定他事务」的错配形态——GORM 对事务实例不再咨询代理）。
	// 事务已结束由 sql.Tx 返回 ErrTxDone 显式报错。
	if tx, ok := ctx.Value(TxKey).(*gorm.DB); ok && tx != nil {
		cp, ok := tx.Statement.ConnPool.(gorm.ConnPool)
		if !ok {
			return nil, fmt.Errorf("事务恢复失败: ctx 事务连接类型 %T 不支持语句执行", tx.Statement.ConnPool)
		}
		// 已绑定事务不能跳过边界检查（方案 3.1）：纯函数、不占编译连接、拒绝不执行
		if err := checkNativeSQLBoundary(query); err != nil {
			return nil, err
		}
		r.txRecover.Add(1)
		return cp, nil
	}
	// 优先级6/7：回调已知性质直配（结构化 GORM 操作，零分类）
	switch routeKindFromCtx(ctx) {
	case routeKindRead:
		r.readDispatch.Add(1)
		return r.readDB, nil
	case routeKindWrite:
		r.writeDispatch.Add(1)
		return r.writeDB, nil
	}
	// 优先级8：性质未知原生 SQL——边界检查+分类缓存（sql_classifier.Classify 内部
	// 先边界检查再查缓存/编译），失败分别返回（ErrNativeSQLRejected / ErrSQLClassify），
	// 不缓存失败、不重新执行失败语句
	kind, err := r.classifier.Classify(ctx, query)
	if err != nil {
		return nil, err
	}
	if kind == SQLKindRead {
		r.readDispatch.Add(1)
		return r.readDB, nil
	}
	r.writeDispatch.Add(1)
	return r.writeDB, nil
}

func (r *accessRouter) PrepareContext(ctx context.Context, query string) (*sql.Stmt, error) {
	pool, err := r.execPool(ctx, query)
	if err != nil {
		return nil, err
	}
	return pool.PrepareContext(ctx, query)
}

func (r *accessRouter) ExecContext(ctx context.Context, query string, args ...interface{}) (sql.Result, error) {
	pool, err := r.execPool(ctx, query)
	if err != nil {
		return nil, err
	}
	return pool.ExecContext(ctx, query, args...)
}

func (r *accessRouter) QueryContext(ctx context.Context, query string, args ...interface{}) (*sql.Rows, error) {
	pool, err := r.execPool(ctx, query)
	if err != nil {
		return nil, err
	}
	return pool.QueryContext(ctx, query, args...)
}

// QueryRowContext 单行查询：连接选择失败（边界拒绝/分类失败/恢复失败）时只能返回
// 空 *sql.Row（sql.Row 无公开错误构造面），调用方 Scan 得到 sql.ErrNoRows——错误
// 保真缺口与两个生产 Row() 调用位（search GetRecycleStoreMount / reWorkWorkSet 最大
// 排序值查询）已登记阶段4 待修正位（改带 error 的 Rows/Scan 路径）；固定模板两类
// 失败仅出现在冷缓存取消/编译错误等罕见形态，且拒绝不产生任何执行副作用
func (r *accessRouter) QueryRowContext(ctx context.Context, query string, args ...interface{}) *sql.Row {
	pool, err := r.execPool(ctx, query)
	if err != nil {
		return new(sql.Row)
	}
	return pool.QueryRowContext(ctx, query, args...)
}

// BeginTx 事务开连接（优先级4/5）：普通事务固定唯一写连接；短只读事务固定只读池
// 连接（query_only 物理防线，误入的写 fail-fast 暴露）。ctx 已携带事务时显式拒绝
// 统一入口再开新事务（恢复语义见 WithTransactionContext；错误非
// gorm.ErrInvalidTransaction——BeginTransaction 回调对该哨兵会吞错继续执行）。
// 驱动 ReadOnly 选项不被 go-sqlite3 支持（sqlite3_sql.go:41），只读防线由读池连接
// 钩子承担。嵌套/保存点由 GORM 在事务实例上经 accessRouterDialector 受控路径管理，
// 不经代理。
func (r *accessRouter) BeginTx(ctx context.Context, opts *sql.TxOptions) (gorm.ConnPool, error) {
	if _, ok := ctx.Value(TxKey).(*gorm.DB); ok {
		return nil, fmt.Errorf("统一入口 Begin 收到已携带事务的 ctx：事务内嵌套请经事务实例 Transaction（保存点）或 WithTransactionContext 恢复，不得再开新事务")
	}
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

// AccessRouterStats 代理路由计数快照（测试与诊断）
type AccessRouterStats struct {
	ReadDispatch  int64
	WriteDispatch int64
	TxRecover     int64
	BeginWriteTx  int64
	BeginReadTx   int64
}

func (r *accessRouter) Stats() AccessRouterStats {
	return AccessRouterStats{
		ReadDispatch:  r.readDispatch.Load(),
		WriteDispatch: r.writeDispatch.Load(),
		TxRecover:     r.txRecover.Load(),
		BeginWriteTx:  r.beginWriteTx.Load(),
		BeginReadTx:   r.beginReadTx.Load(),
	}
}

// accessRouterState 已激活的统一入口状态：记录初始化阶段的真实物理池引用（方案 2.3：
// 关闭与统计不得经统一入口导出的 DB() 假定其代表全部池——统一入口 DB() 非 *sql.DB）
type accessRouterState struct {
	entry      *gorm.DB       // 统一业务 GORM 入口（激活后 gormDB 指向它）
	router     *accessRouter  // 连接池代理
	classifier *sqlClassifier // SQL 分类服务（含独立编译池）
	writePool  *sql.DB        // 物理写池真实引用（初始化阶段记录）
	readPool   *sql.DB        // 物理读池真实引用（代理开启时必非 nil）
	infraEntry *gorm.DB       // 代理接管前的独立写 GORM 入口（基础设施/迁移入口）
}

// activeAccessRouter 当前激活的统一入口状态；nil = 代理关闭（原路径原事务规则）
var activeAccessRouter atomic.Pointer[accessRouterState]

// accessRouterDialector 统一入口专用 dialector：GORM 自身的保存点命令（嵌套
// Transaction 的 SAVEPOINT / ROLLBACK TO，sqlite dialector 经 tx.Exec 发出）属
// GORM 管理的事务内部命令（方案 3.1：凭基础设施身份区分），经专用受控路径直达事务
// 连接——不经回调链（不进边界检查、不进分类），错误如实返回（上游 dialector 吞错）。
// 业务原生 SQL 的 SAVEPOINT/ROLLBACK 等事务控制命令仍被边界检查正常拒绝。
// 嵌入 *sqlite.Dialector（sqlite.New 的实际返回类型），其余 dialector 方法原样提升
type accessRouterDialector struct {
	*sqlite.Dialector
}

// execOnConnPool 事务连接直达执行（受控路径）：不构建 Statement/回调，仅事务连接
func execOnConnPool(tx *gorm.DB, sqlText string) error {
	if tx == nil || tx.Statement == nil {
		return gorm.ErrInvalidTransaction
	}
	cp, ok := tx.Statement.ConnPool.(gorm.ConnPool)
	if !ok {
		return fmt.Errorf("保存点受控路径失败: 连接类型 %T 不支持语句执行", tx.Statement.ConnPool)
	}
	_, err := cp.ExecContext(tx.Statement.Context, sqlText)
	return err
}

func (d accessRouterDialector) SavePoint(tx *gorm.DB, name string) error {
	return execOnConnPool(tx, "SAVEPOINT "+name)
}

func (d accessRouterDialector) RollbackTo(tx *gorm.DB, name string) error {
	return execOnConnPool(tx, "ROLLBACK TO SAVEPOINT "+name)
}

// openAccessRouterEntry 经代理 Open 统一业务 GORM 入口并安装标注回调。装配顺序保证
// 分类能力先于 dialector 版本探测就绪（Initialize 经 ConnPool 直查
// select sqlite_version()，该次执行产生唯一一次启动期分类）
func openAccessRouterEntry(router *accessRouter) (*gorm.DB, error) {
	base, ok := sqlite.New(sqlite.Config{Conn: router}).(*sqlite.Dialector)
	if !ok {
		return nil, errors.New("统一业务 GORM 入口装配失败: sqlite dialector 具体类型断言失败")
	}
	entry, err := gorm.Open(accessRouterDialector{Dialector: base}, &gorm.Config{
		Logger: pkglogger.NewGormLogger(),
	})
	if err != nil {
		return nil, fmt.Errorf("统一业务 GORM 入口装配失败: %w", err)
	}
	if err := installRouteMarks(entry, router.classifier); err != nil {
		return nil, err
	}
	return entry, nil
}

// buildAccessRouterState 构建统一入口状态：分类器先于统一入口 Open 建立（装配即分类
// 能力就绪，原型发现①）。结构代次无需显式 Invalidate——分类器在启动迁移成功之后
// 才创建，缓存自空起步、不存在旧代次残留（运行期结构变更属维护入口职责）
func buildAccessRouterState(infraEntry *gorm.DB, writePool, readPool *sql.DB, dsn string) (*accessRouterState, error) {
	classifier, err := newSQLClassifier(sqlClassifierConfigFromEnv(dsn))
	if err != nil {
		return nil, err
	}
	router := &accessRouter{
		writeDB:    writePool,
		readDB:     readPool,
		classifier: classifier,
	}
	entry, err := openAccessRouterEntry(router)
	if err != nil {
		_ = classifier.Close()
		return nil, err
	}
	return &accessRouterState{
		entry:      entry,
		router:     router,
		classifier: classifier,
		writePool:  writePool,
		readPool:   readPool,
		infraEntry: infraEntry,
	}, nil
}

// ActivateAccessRouter 激活统一业务访问入口（app 启动迁移成功后调用一次；幂等）：
// 编译池/分类缓存经环境变量配置，测点启用时装入编译池统计源（db_pool_stats 的
// pool:"c" 线）。开关关闭时零动作（原路径原事务规则）；开关开启而旧分流显式关闭为
// 配置冲突（代理需要已配置并成功初始化的业务读写池）——按启动期既有错误规则明确报告。
func ActivateAccessRouter() error {
	if activeAccessRouter.Load() != nil {
		return nil // 幂等：已激活
	}
	if !accessRouterEnabled() {
		return nil
	}
	if !poolRWSplitEnabled() {
		return fmt.Errorf("统一数据库访问代理开关（%s）与旧读写分流显式关闭（%s=%q）冲突：代理需要已配置并成功初始化的业务读写池",
			EnvAccessRouter, EnvPoolRWSplit, os.Getenv(EnvPoolRWSplit))
	}
	if gormDB == nil {
		return errors.New("统一数据库访问代理激活失败: 业务 GORM 入口未初始化（须先 database.Init）")
	}
	if gormReadDB == nil {
		return errors.New("统一数据库访问代理激活失败: 只读池未初始化（代理开启要求读写分流就绪）")
	}
	if initDBPath == "" {
		return errors.New("统一数据库访问代理激活失败: 数据库路径未记录（须先 database.Init）")
	}
	writePool, err := gormDB.DB()
	if err != nil {
		return fmt.Errorf("统一数据库访问代理激活失败: 取写池物理引用: %w", err)
	}
	readPool, err := gormReadDB.DB()
	if err != nil {
		return fmt.Errorf("统一数据库访问代理激活失败: 取读池物理引用: %w", err)
	}
	state, err := buildAccessRouterState(gormDB, writePool, readPool, sqliteDSN(initDBPath))
	if err != nil {
		return err
	}
	// 整体交换业务入口：迁移与基础设施继续持有 state.infraEntry（独立写 GORM 入口）
	gormDB = state.entry
	activeAccessRouter.Store(state)
	if probe.On() {
		probeSetClassStatsSource(state.classifier.CompilePool())
		probe.Emit("db_access_router", map[string]any{
			"enabled":        true,
			"classify_on":    state.classifier.Stats().CacheEnabled,
			"classify_conns": state.classifier.Stats().CompileConns,
		})
	}
	return nil
}
