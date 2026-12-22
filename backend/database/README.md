# database 模块说明

## 一句话职责

SQLite 数据库基础设施：物理连接池拓扑（业务写池/只读池/SQL 分类编译池）、统一 GORM 业务入口的装配与连接路由、通用仓储基建（`BaseRepository[T]`）与事务工具（`WithTransaction`/`WithTransactionContext`/`DBFromContext`）。业务仓储只向本包要 `*gorm.DB`，连接选择集中在此，业务方不感知物理池。

## 边界

- 与 **migration**：迁移与连接级维护走代理接管前的独立写 GORM 入口（基础设施显式持有指定连接），先于统一入口激活（app.go 装配序：Init → AutoMigrate → ActivateAccessRouter）。
- 与各业务仓储：仓储一律经 `DBFromContext(ctx, r.db)`/事务工具取 DB；旧式「显式指定读池」分流入口 `ReadDBFromContext` 只承担兼容回退，新增仓储不需要也不应该感知读池。

## 物理连接池拓扑（同一 SQLite WAL 库文件，DSN 统一由 `sqliteDSN` 派生，db.go:93）

| 池 | 连接数 | 物理保护 | 建立时机 |
| --- | --- | --- | --- |
| 业务写池 | 恒 1（单写者） | 连接钩子 temp_store=MEMORY + 外键强制 | `Init`（db.go:177） |
| 业务只读池 | 默认 4（`LIBSQ_RO_CONNS`，防呆上限 16） | 逐连接 `query_only=ON` 读回验证 fail-fast | `Init`，`LIBSQ_POOL_RW` 未显式关闭时 |
| SQL 分类编译池 | 默认 1（`LIBSQ_SQLCLASS_CONNS`，防呆上限 8） | 同只读池钩子（只做预编译判定，不执行业务语句） | `ActivateAccessRouter` 按需建立 |

## 统一访问入口与路由优先级

统一入口 = `gorm.Open(sqlite.New(sqlite.Config{Conn: 代理}))`：代理（access_router.go:165）实现 `gorm.ConnPool` + `ConnPoolBeginner`，在六条 GORM 回调链头部注册读写性质标注（access_router.go:104）。每次执行由 `execPool`（access_router.go:180）按优先级选池：

1. ctx 携带事务（`TxKey`）→ 恢复事务连接（恢复前仍做原生 SQL 边界检查）；
2. 回调已标注性质（结构化 GORM 读写）→ 直配读池/写池，零分类；
3. 性质未知的原生 SQL → 边界检查 + 分类缓存，未命中借编译池预编译判定只读性后落读/写池。

事务经代理 `BeginTx`（access_router.go:265）开启：普通事务固定写池唯一连接，`TxOptions.ReadOnly` 短只读事务固定读池连接；ctx 已带事务再开新事务显式拒绝（嵌套走事务实例保存点语义，见 `WithTransactionContext`）。激活后统一入口的 `DB()` 非 `*sql.DB`——物理池引用由激活态内部持有（关闭与统计不经入口导出面），调用方不得经 `GetDB().DB()` 取物理池。

## 原生 SQL 分类服务与缓存

- **边界检查**（sql_classifier.go:119）：业务原生 SQL 必须是单条普通数据语句（首关键字 SELECT/WITH/VALUES/INSERT/UPDATE/DELETE/REPLACE，允许可选结尾分号）；连接级命令（PRAGMA/ATTACH/事务控制/VACUUM/DDL）与多语句拒绝（`ErrNativeSQLRejected`）——事务内外一律适用、拒绝前不执行任何语句、不进缓存。
- **分类**（sql_classifier.go:481 `Classify`）：借编译池一条连接预编译并读 `sqlite3_stmt_readonly`，写判定保守（不能证明只读一律按可能写入）；分类失败（`ErrSQLClassify`）与实际执行失败分别返回，失败不缓存可重试。
- **缓存**（sql_classification_cache.go）：完整 SQL 文本 → 只读/可能写入 + 结构代次的有界 LRU（默认 4096 项 / 8MiB 键文本）；同键并发合并为一次编译；单条超预算当次分类可用但不入缓存。

## 开关面（进程启动期环境变量）

| 变量 | 语义 |
| --- | --- |
| `LIBSQ_ACCESS_ROUTER` | 统一访问代理开关，**默认启用**（未设置与显式开值 1/true/on/yes 均启用，access_router.go:48,:52）；显式「关」值 0/false/off/no 整批回退——逐位置恢复冻结的旧分流清单与原事务规则，编译池/缓存零介入。开启而 `LIBSQ_POOL_RW` 显式关闭属启动期配置冲突（access_router.go:399） |
| `LIBSQ_POOL_RW` / `LIBSQ_RO_CONNS` | 旧读写分流开关（默认启用）/只读池连接数（read_pool.go:24,:27） |
| `LIBSQ_SQLCLASS_CACHE` / `_ENTRIES` / `_BYTES` / `_CONNS` | 分类缓存开关（默认开）/条数（4096）/键文本字节预算（8MiB）/编译池连接数（1），sql_classifier.go:44-56 |

代理激活（`ActivateAccessRouter`，access_router.go:399，app.go 迁移成功后调用）整体交换业务 GORM 入口，兼容入口 `ReadDBFromContext`（read_pool.go:88）随之返回带 ctx 的统一实例。

## 探针与关闭

- 测点启用（`LIBSQ_PROBE_DIR`）时编译池带 `pool:"c"` 标注（probe.go:42）：`db_pool_stats` 独立输出编译池等待线，不与业务读写池（pool:"w"/"r"）混算；分类事件 `sql_classify` 输出完整模板指纹与分段计量（不落 SQL 文本与绑定参数）。
- `Close`（db.go:318）按 编译池 → 只读池 → 写池 顺序收尾——读连接全部退出后写池最后一条连接完成 WAL/shm 检查点；单池报错不跳过其余收尾（errors.Join 汇总），激活态关闭即停止新业务访问。

## 依赖关系

- 依赖：gorm.io/gorm + gorm.io/driver/sqlite + github.com/mattn/go-sqlite3（只读判定经驱动 `SQLiteStmt.Readonly()`）。本包真实编译与测试必须 CGO 环境（CGO_ENABLED=0 时 go-sqlite3 为 stub）。
- 被依赖：全部业务仓储（BaseRepository 通用封装 + 各模块自定义仓储）、migration（迁移入口）、app.go（启动装配序）。
