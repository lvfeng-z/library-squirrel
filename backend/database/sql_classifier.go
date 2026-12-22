// SQLite 语句分类服务（方案 3.1/3.2，阶段2）：按完整参数化 SQL 文本为键的一次
// 分类——性质未知的原生 SQL 用 SQLite `Readonly()`（sqlite3_stmt_readonly）在独立
// 编译池上判定只读性；已知性质（GORM 结构化操作）与事务内操作由调用方直接分流，
// 零额外分类（接入在阶段3 统一入口）。
//
// 结构与纪律：
//   - 边界检查独立于分类编译与缓存（checkNativeSQLBoundary 纯函数，事务执行路径
//     可复用、不占用编译连接），且先于缓存查找与分类（原型实证：连接级 PRAGMA 被
//     sqlite3_stmt_readonly 误判只读、多语句仅首条参与编译）；
//   - 独立编译池：仅对未命中语句工作，已编译语句当场关闭、连接当场归还，并发同键
//     合并为一次编译（同键合并等待），互异键并发受池上限限制；
//   - 取消、失败、代次失效传播：编译作业一经登记与单个调用方 ctx 解耦（独立作业
//     goroutine 完成/失败/关闭时解除全部等待登记），所有调用方以自身 ctx 等待与
//     检查取消，一个调用方取消不影响其他等待者与共享作业；失败结果不缓存；旧代次
//     在途结果不消费不写入。
//
// 计量（方案 5.1 口径）：分类耗时、取得编译连接等待、SQLite 预编译耗时、语句释放
// 耗时、请求端到端耗时、失败/取消计数。编译连接等待独立计量，不计入业务读写池
// 等待——本服务仅持有编译池，业务读写池统计在调用方与探针层（pool:"c" 单列）。
// SQLite C 预编译不可中断：取消语义体现在编译连接等待段与调用方 ctx，编译返回后
// 必须释放语句与连接，不宣称底层编译可立即中断（方案 3.1）。

package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"hash/fnv"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/library-squirrel/backend/base/probe"
	sqlite3 "github.com/mattn/go-sqlite3"
)

// 分类缓存与独立编译池的环境变量（阶段6 调优面；显式关值口径与 LIBSQ_POOL_RW 一致）
const (
	// EnvSQLClassCache 分类缓存实验开关：默认启用；明确「关」值（0/false/off/no，
	// 大小写不敏感）关闭——关闭后每次未知 SQL 分类都走真实编译路径（开关关闭对照，
	// 方案 5.2），并发同键的合并等待保留（编译池资源纪律，与缓存开关无关）
	EnvSQLClassCache = "LIBSQ_SQLCLASS_CACHE"
	// EnvSQLClassCacheEntries 缓存最大条数：正整数，非法/非正取默认，超防呆上限截断
	EnvSQLClassCacheEntries = "LIBSQ_SQLCLASS_CACHE_ENTRIES"
	// EnvSQLClassCacheKeyBytes 缓存键文本总字节预算：正整数（字节），同上防呆
	EnvSQLClassCacheKeyBytes = "LIBSQ_SQLCLASS_CACHE_BYTES"
	// EnvSQLClassConns 独立编译池连接上限：正整数，超防呆上限截断（初始 1 为
	// 实验起点；仅发现实际编译池排队时比较 2/4——方案 5.2）
	EnvSQLClassConns = "LIBSQ_SQLCLASS_CONNS"
)

// 容量实验起点（方案自决）：缓存 4096 项 / 8 MiB 键文本、编译连接 1
const (
	defaultSQLClassCacheEntries  = 4096
	defaultSQLClassCacheKeyBytes = int64(8 * 1024 * 1024)
	defaultSQLClassConns         = 1
	// 防呆上限：误填超大值截断，避免缓存/连接无界扇出
	maxSQLClassCacheEntries  = 1 << 20
	maxSQLClassCacheKeyBytes = int64(1) << 30
	maxSQLClassConns         = 8
	// 分类重试上限：结构代次在单次分类期间反复变更的病态保护
	maxClassifyAttempts = 8
)

// SQLKind 原生 SQL 的读写分类结果（方案 3.2：值只有只读/可能写入两态——写判定
// 保守，凡不能证明只读的语句一律按可能写入分流）
type SQLKind uint8

const (
	// SQLKindRead 只读：sqlite3_stmt_readonly 判定语句不能直接修改数据库文件
	SQLKindRead SQLKind = iota
	// SQLKindWrite 可能写入（含 INSERT/UPDATE/DELETE/REPLACE、WITH 前缀写入与
	// RETURNING 形态）
	SQLKindWrite
)

func (k SQLKind) String() string {
	if k == SQLKindRead {
		return "read"
	}
	return "write"
}

var (
	// ErrNativeSQLRejected 原生 SQL 边界拒绝：空语句/多语句/连接级命令等不支持的
	// 业务语句形态（方案 3.1：明确报错、拒绝前不执行任何输入语句、不进缓存）
	ErrNativeSQLRejected = errors.New("原生 SQL 边界检查拒绝")
	// ErrSQLClassify 分类通路失败（编译失败/等待取消/代次冲突/分类器已关闭）——
	// 与实际执行失败分别返回（方案 3.1），调用方经 errors.Is 区分；取消类错误同时
	// 满足 errors.Is(err, context.Canceled/DeadlineExceeded)
	ErrSQLClassify = errors.New("SQL 分类失败")
)

// nativeSQLAllowedFirstKeywords 单条业务数据语句的有效首关键字白名单（方案 3.1）：
// SELECT、WITH、VALUES、INSERT、UPDATE、DELETE、REPLACE。连接级命令（PRAGMA/
// ATTACH/DETACH）、事务控制（BEGIN/COMMIT/ROLLBACK/SAVEPOINT/RELEASE）、VACUUM/
// ANALYZE/REINDEX 及 DDL 一律不在白名单——由维护入口或事务 API 明确处理
var nativeSQLAllowedFirstKeywords = map[string]struct{}{
	"SELECT":  {},
	"WITH":    {},
	"VALUES":  {},
	"INSERT":  {},
	"UPDATE":  {},
	"DELETE":  {},
	"REPLACE": {},
}

// checkNativeSQLBoundary 单条业务数据语句边界检查（独立于分类编译与缓存的纯函数，
// 事务执行路径可直接复用）：以有效首个关键字及引号、注释处理识别单条语句，允许
// 单条语句的可选结尾分号，拒绝空语句和混合多语句；引号字符串、引号标识符与注释
// 内部的分号不构成语句边界（方案 3.1：边界检查必须覆盖带注释、引号内分号及 SQL
// 注释注入等形态）。拒绝形态满足 errors.Is(err, ErrNativeSQLRejected)。
func checkNativeSQLBoundary(sqlText string) error {
	rest, keyword, err := firstNativeSQLKeyword(sqlText)
	if err != nil {
		return err
	}
	if _, ok := nativeSQLAllowedFirstKeywords[keyword]; !ok {
		return fmt.Errorf("%w: 首关键字 %q 不属于单条业务数据语句（SELECT/WITH/VALUES/INSERT/UPDATE/DELETE/REPLACE）", ErrNativeSQLRejected, keyword)
	}
	return ensureSingleSQLStatement(rest)
}

// firstNativeSQLKeyword 跳过前导空白与注释取有效首关键字，返回剩余文本与关键字
// 大写形态。首字符不是裸关键字（引号标识符、参数标记、括号等）或空语句按边界
// 拒绝。
func firstNativeSQLKeyword(sqlText string) (rest string, keyword string, err error) {
	i, err := skipSQLTrivia(sqlText, 0)
	if err != nil {
		return "", "", err
	}
	if i >= len(sqlText) {
		return "", "", fmt.Errorf("%w: 空语句（仅空白或注释）", ErrNativeSQLRejected)
	}
	if !isSQLWordStart(sqlText[i]) {
		return "", "", fmt.Errorf("%w: 语句以 %q 开头，不是业务数据语句关键字", ErrNativeSQLRejected, string(sqlText[i]))
	}
	j := i + 1
	for j < len(sqlText) && isSQLWordChar(sqlText[j]) {
		j++
	}
	return sqlText[j:], strings.ToUpper(sqlText[i:j]), nil
}

// ensureSingleSQLStatement 扫描语句剩余部分：任何顶层分号之后只允许空白与注释
// （单条语句的可选结尾分号——含重复结尾分号在内的其余内容一律按多语句/空语句拒绝）
func ensureSingleSQLStatement(s string) error {
	i, n := 0, len(s)
	for i < n {
		c := s[i]
		switch {
		case c == ';':
			// 顶层分号：其后只允许空白与注释（可选结尾分号）
			j, err := skipSQLTrivia(s, i+1)
			if err != nil {
				return err
			}
			if j < n {
				return fmt.Errorf("%w: 顶层分号后存在后续语句内容（多语句/空语句）", ErrNativeSQLRejected)
			}
			return nil
		case c == '-' && i+1 < n && s[i+1] == '-', c == '/' && i+1 < n && s[i+1] == '*':
			j, err := skipSQLComment(s, i)
			if err != nil {
				return err
			}
			i = j
		case c == '\'' || c == '"' || c == '`' || c == '[':
			j, err := scanSQLQuoted(s, i)
			if err != nil {
				return err
			}
			i = j
		default:
			i++
		}
	}
	return nil
}

// skipSQLTrivia 跳过空白与注释（-- 行注释、/* */ 块注释），返回首个有效字符位置
func skipSQLTrivia(s string, i int) (int, error) {
	for i < len(s) {
		switch {
		case s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r' || s[i] == '\v' || s[i] == '\f':
			i++
		case s[i] == '-' && i+1 < len(s) && s[i+1] == '-', s[i] == '/' && i+1 < len(s) && s[i+1] == '*':
			j, err := skipSQLComment(s, i)
			if err != nil {
				return 0, err
			}
			i = j
		default:
			return i, nil
		}
	}
	return i, nil
}

// skipSQLComment 从 i（已确认 -- 或 /* 开头）跳过一条注释，返回结束位置
func skipSQLComment(s string, i int) (int, error) {
	if s[i] == '-' {
		j := strings.IndexByte(s[i:], '\n')
		if j < 0 {
			return len(s), nil
		}
		return i + j + 1, nil
	}
	j := strings.Index(s[i+2:], "*/")
	if j < 0 {
		return 0, fmt.Errorf("%w: 块注释未闭合", ErrNativeSQLRejected)
	}
	return i + 2 + j + 2, nil
}

// scanSQLQuoted 从 i（引号开字符处）扫描到闭合引号，返回闭合后的位置：单引号
// 字符串与双引号/反引号标识符支持对应成对转义（”、""、“），[ ] 标识符无转义
// （SQLite 方言）。未闭合按边界拒绝。
func scanSQLQuoted(s string, i int) (int, error) {
	open := s[i]
	var closeByte byte
	escapable := false
	switch open {
	case '\'':
		closeByte, escapable = '\'', true
	case '"', '`':
		closeByte, escapable = open, true
	case '[':
		closeByte = ']'
	}
	j := i + 1
	for j < len(s) {
		if s[j] == closeByte {
			if escapable && j+1 < len(s) && s[j+1] == closeByte {
				j += 2
				continue
			}
			return j + 1, nil
		}
		j++
	}
	return 0, fmt.Errorf("%w: %q 未闭合", ErrNativeSQLRejected, open)
}

func isSQLWordStart(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func isSQLWordChar(c byte) bool {
	return isSQLWordStart(c) || c >= '0' && c <= '9' || c == '$'
}

// sqlClassifierConfig 分类器配置：初始容量为实验起点（缓存 4096 项 / 8 MiB、编译
// 连接 1），经环境变量或直接构造可调，供阶段6 调优
type sqlClassifierConfig struct {
	// CompileConns 独立编译池连接上限（互异键并发受此上限限制）
	CompileConns int
	// CacheEnabled 分类缓存开关（false=关闭对照：每次未知 SQL 分类走全编译路径）
	CacheEnabled bool
	// CacheMaxEntries / CacheMaxKeyBytes 缓存容量：最大条数与键文本总字节预算
	CacheMaxEntries  int
	CacheMaxKeyBytes int64
	// DriverName 编译池驱动名：留空按测点门控选择生产驱动（只读钩子驱动——
	// temp_store=MEMORY + query_only=ON 逐连接强制，池重建经连接钩子自动恢复保护）
	DriverName string
	// DSN 编译池打开参数：须与业务库同构（同文件、WAL、busy_timeout、foreign_keys）
	DSN string
}

// sqlClassifierConfigFromEnv 进程启动期配置解析（阶段3 统一入口装配调用；测试直接
// 构造 sqlClassifierConfig）
func sqlClassifierConfigFromEnv(dsn string) sqlClassifierConfig {
	return sqlClassifierConfig{
		CompileConns:     resolveSQLClassConns(),
		CacheEnabled:     resolveSQLClassCacheEnabled(),
		CacheMaxEntries:  resolveSQLClassCacheEntries(),
		CacheMaxKeyBytes: resolveSQLClassCacheKeyBytes(),
		DSN:              dsn,
	}
}

func resolveSQLClassCacheEnabled() bool {
	switch strings.ToLower(os.Getenv(EnvSQLClassCache)) {
	case "0", "false", "off", "no":
		return false
	}
	return true
}

func resolveSQLClassCacheEntries() int {
	return boundedEnvInt(EnvSQLClassCacheEntries, defaultSQLClassCacheEntries, maxSQLClassCacheEntries)
}

func resolveSQLClassCacheKeyBytes() int64 {
	raw := os.Getenv(EnvSQLClassCacheKeyBytes)
	if raw == "" {
		return defaultSQLClassCacheKeyBytes
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 1 {
		return defaultSQLClassCacheKeyBytes
	}
	if n > maxSQLClassCacheKeyBytes {
		return maxSQLClassCacheKeyBytes
	}
	return n
}

func resolveSQLClassConns() int {
	return boundedEnvInt(EnvSQLClassConns, defaultSQLClassConns, maxSQLClassConns)
}

// boundedEnvInt 正整数环境变量解析：未设置/非法/非正取默认，超上限截断
// （与 resolveROConns 同口径）
func boundedEnvInt(name string, def, max int) int {
	raw := os.Getenv(name)
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		return def
	}
	if n > max {
		return max
	}
	return n
}

// sqlClassFlight 一次共享编译作业：同键并发未命中合并等待同一结果。kind/err 由
// 作业执行者在 close(done) 前写定，等待者经 channel 关闭取得 happens-before 可见读
type sqlClassFlight struct {
	done  chan struct{}
	kind  SQLKind
	err   error
	epoch uint64 // 作业登记时的结构代次
}

// sqlClassSeg 单次编译的分段耗时（毫秒，事件/计量用）
type sqlClassSeg struct {
	waitMs    float64 // 取得编译连接等待
	prepareMs float64 // SQLite 预编译
	releaseMs float64 // 语句释放
}

// sqlClassifier 分类服务：完整 SQL 模板 → 只读/可能写入 的一次分类，含独立编译池、
// 有界 LRU 缓存、同键合并与代次管理
type sqlClassifier struct {
	cfg   sqlClassifierConfig
	pool  *sql.DB
	cache *sqlClassCache // nil = 缓存关闭（对照：全编译路径）

	mu       sync.Mutex
	flights  map[string]*sqlClassFlight
	epoch    uint64 // 数据库结构代次（Invalidate 递增）
	closed   bool
	closedCh chan struct{}
	once     sync.Once

	// 计量（5.1 口径；原子计数，快照时读取）
	classifyCount atomic.Int64 // 请求端到端（含命中/拒绝/失败）
	classifyNanos atomic.Int64
	compileCount  atomic.Int64 // 实际编译次数（借到连接后）
	connWaitCount atomic.Int64 // 取得编译连接等待次数
	connWaitNanos atomic.Int64
	prepareCount  atomic.Int64
	prepareNanos  atomic.Int64
	releaseCount  atomic.Int64 // 语句释放次数
	releaseNanos  atomic.Int64
	boundaryCount atomic.Int64 // 边界拒绝计数
	failures      atomic.Int64 // 分类失败计数（不含取消）
	canceled      atomic.Int64 // 取消计数
	staleDrops    atomic.Int64 // 旧代次/已关闭时放弃写入的编译结果数
	mergeWaits    atomic.Int64 // 同键合并等待的等待者数
	connsInUse    atomic.Int64 // 编译连接当前占用
	connsPeak     atomic.Int64 // 编译连接占用峰值（不得超池上限）
}

// maxProbeConnUnwrapDepth 编译池连接解包深度上限：测点包装单层包住物理连接，
// 逐层解包以鸭子类型接口探测收敛，上限仅防未来多层包装时无界循环
const maxProbeConnUnwrapDepth = 8

// classifyPoolSQLiteConn 从编译池物理连接（database/sql.Conn.Raw 交到的 driverConn）
// 解析底层 *sqlite3.SQLiteConn：测点启用时编译池驱动为 probeDriverCName（db.go 注册，
// pool:"c" 标注），Raw 交到的是 *probeConn 包装，经其 Unwrap 解包通道取出真实连接
// 后再断言；生产形态（无测点）零解包直达。异型驱动保持既有错误形态
// （「分类连接驱动类型不符: %T」）——分类器对外契约不变
func classifyPoolSQLiteConn(driverConn any) (*sqlite3.SQLiteConn, error) {
	for depth := 0; depth < maxProbeConnUnwrapDepth; depth++ {
		if sc, ok := driverConn.(*sqlite3.SQLiteConn); ok {
			return sc, nil
		}
		u, ok := driverConn.(interface{ Unwrap() driver.Conn })
		if !ok {
			return nil, fmt.Errorf("分类连接驱动类型不符: %T", driverConn)
		}
		driverConn = u.Unwrap()
	}
	return nil, fmt.Errorf("分类连接驱动类型不符: %T", driverConn)
}

// newSQLClassifier 建立分类服务：打开编译池（首条连接的只读保护由连接钩子逐连接
// 设置并 fail-fast），并在启动面读回验证 query_only——半启用的编译池会让分类证据
// 失真，失败即整体失败
func newSQLClassifier(cfg sqlClassifierConfig) (*sqlClassifier, error) {
	if cfg.CompileConns < 1 {
		cfg.CompileConns = defaultSQLClassConns
	}
	if cfg.CacheMaxEntries < 1 {
		cfg.CacheMaxEntries = defaultSQLClassCacheEntries
	}
	if cfg.CacheMaxKeyBytes < 1 {
		cfg.CacheMaxKeyBytes = defaultSQLClassCacheKeyBytes
	}
	if cfg.DriverName == "" {
		if probe.On() {
			cfg.DriverName = probeDriverCName
		} else {
			cfg.DriverName = sqliteClassDriverName
		}
	}
	pool, err := sql.Open(cfg.DriverName, cfg.DSN)
	if err != nil {
		return nil, fmt.Errorf("打开 SQL 分类编译池失败: %w", err)
	}
	pool.SetMaxOpenConns(cfg.CompileConns)
	pool.SetMaxIdleConns(cfg.CompileConns)

	c := &sqlClassifier{
		cfg:      cfg,
		pool:     pool,
		flights:  make(map[string]*sqlClassFlight),
		closedCh: make(chan struct{}),
	}
	if cfg.CacheEnabled {
		c.cache = newSQLClassCache(cfg.CacheMaxEntries, cfg.CacheMaxKeyBytes)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := pool.Conn(ctx)
	if err != nil {
		_ = pool.Close()
		return nil, fmt.Errorf("SQL 分类编译池首条连接建立失败: %w", err)
	}
	rawErr := conn.Raw(func(driverConn any) error {
		sc, err := classifyPoolSQLiteConn(driverConn)
		if err != nil {
			return err
		}
		ro, err := pragmaReadbackInt64(sc, "PRAGMA query_only")
		if err != nil {
			return err
		}
		if ro != 1 {
			return fmt.Errorf("编译连接 query_only 读回值 %d，非只读模式(1)", ro)
		}
		return nil
	})
	closeErr := conn.Close()
	if rawErr != nil {
		_ = pool.Close()
		return nil, fmt.Errorf("验证 SQL 分类编译池只读保护失败: %w", rawErr)
	}
	if closeErr != nil {
		_ = pool.Close()
		return nil, fmt.Errorf("SQL 分类编译池首条连接归还失败: %w", closeErr)
	}
	return c, nil
}

// Classify 按完整参数化 SQL 文本分类：边界拒绝先行（不进缓存、不占编译连接）；
// 命中缓存零编译返回；未命中合并同键并发为一次编译。错误经 ErrNativeSQLRejected /
// ErrSQLClassify 区分，与实际执行失败分别返回。
func (c *sqlClassifier) Classify(ctx context.Context, sqlText string) (SQLKind, error) {
	start := time.Now()
	c.classifyCount.Add(1)
	kind, seg, path, merged, err := c.classifyInner(ctx, sqlText)
	dur := time.Since(start)
	c.classifyNanos.Add(int64(dur))
	if probe.On() {
		emitSQLClassify(sqlText, kind, path, merged, seg, dur, err)
	}
	return kind, err
}

func (c *sqlClassifier) classifyInner(ctx context.Context, sqlText string) (SQLKind, sqlClassSeg, string, bool, error) {
	// 边界检查先于缓存查找与分类（原型发现④）：拒绝前不执行任何输入语句，
	// 不写入缓存污染模板集
	if err := checkNativeSQLBoundary(sqlText); err != nil {
		c.boundaryCount.Add(1)
		return 0, sqlClassSeg{}, "boundary", false, err
	}
	for attempt := 0; attempt < maxClassifyAttempts; attempt++ {
		kind, seg, path, err, epochMoved := c.classifyOnce(ctx, sqlText)
		if !epochMoved {
			return kind, seg, path, false, err
		}
		// 代次在分类期间变更：旧代次结果不消费，按新代次重新查找
	}
	return 0, sqlClassSeg{}, "compile", false, fmt.Errorf("%w: 结构代次在分类期间反复变更（尝试 %d 次）", ErrSQLClassify, maxClassifyAttempts)
}

// classifyOnce 单轮：缓存查找 → 加入既有作业或登记新作业并等待。epochMoved=true
// 表示本轮基于的代次已失效，结果作废须按新代次重来
func (c *sqlClassifier) classifyOnce(ctx context.Context, sqlText string) (SQLKind, sqlClassSeg, string, error, bool) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return 0, sqlClassSeg{}, "compile", fmt.Errorf("%w: 分类器已关闭", ErrSQLClassify), false
	}
	epoch := c.epoch
	if c.cache != nil {
		// 缓存查找为快速映射操作，分类器锁下进行；编译与连接等待绝不持锁
		if kind, ok := c.cache.get(sqlText, epoch); ok {
			c.mu.Unlock()
			return kind, sqlClassSeg{}, "hit", nil, false
		}
		// 查找期间可能关闭/换代次：重读状态
		if c.closed {
			c.mu.Unlock()
			return 0, sqlClassSeg{}, "compile", fmt.Errorf("%w: 分类器已关闭", ErrSQLClassify), false
		}
		if c.epoch != epoch {
			c.mu.Unlock()
			return 0, sqlClassSeg{}, "compile", nil, true
		}
	}
	if fl, ok := c.flights[sqlText]; ok {
		c.mu.Unlock()
		c.mergeWaits.Add(1)
		return c.waitFlight(ctx, fl, epoch)
	}
	// 首个未命中：登记编译作业并成为发起者（同键并发合并为一次编译）
	fl := &sqlClassFlight{done: make(chan struct{}), epoch: epoch}
	c.flights[sqlText] = fl
	c.mu.Unlock()
	// 作业执行与发起者 ctx 解耦：一经登记必须完成或失败以解除全部等待登记；
	// 发起者自身以普通等待者身份用自身 ctx 等待与检查取消
	go c.runFlight(sqlText, fl)
	return c.waitFlight(ctx, fl, epoch)
}

// runFlight 执行共享编译并收口：结果在代次/关闭校验通过下写入缓存，写定后关闭
// done 解除全部等待登记（含登记期间新到者共享同一结果），随后解除作业登记
func (c *sqlClassifier) runFlight(sqlText string, fl *sqlClassFlight) {
	kind, _, err := c.compileReadonly(context.Background(), sqlText)
	c.mu.Lock()
	current, closed := c.epoch, c.closed
	if err == nil && !closed && fl.epoch == current && c.cache != nil {
		c.cache.store(sqlText, fl.epoch, kind)
	} else if err == nil {
		c.staleDrops.Add(1) // 旧代次/已关闭：结果不写入缓存
	}
	fl.kind, fl.err = kind, err
	close(fl.done)
	if c.flights[sqlText] == fl {
		delete(c.flights, sqlText)
	}
	c.mu.Unlock()
}

// waitFlight 以调用方自身 ctx 等待共享编译作业：一个调用方取消不影响其他等待者与
// 作业本身（方案 3.2）；完成/失败/关闭均解除等待
func (c *sqlClassifier) waitFlight(ctx context.Context, fl *sqlClassFlight, callerEpoch uint64) (SQLKind, sqlClassSeg, string, error, bool) {
	select {
	case <-fl.done:
	case <-c.closedCh:
		return 0, sqlClassSeg{}, "compile", fmt.Errorf("%w: 分类器已关闭", ErrSQLClassify), false
	case <-ctx.Done():
		c.canceled.Add(1)
		return 0, sqlClassSeg{}, "compile", fmt.Errorf("%w: 等待分类: %w", ErrSQLClassify, ctx.Err()), false
	}
	// 作业完成于旧代次：结果不消费，按当前代次重来
	if fl.epoch != callerEpoch || fl.epoch != c.currentEpoch() {
		return 0, sqlClassSeg{}, "compile", nil, true
	}
	return fl.kind, sqlClassSeg{}, "compile", fl.err, false
}

func (c *sqlClassifier) currentEpoch() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.epoch
}

// compileReadonly 借出独立编译池连接做一次 SQLite 预编译 + Readonly() 判定：语句
// 编译后当场关闭、连接当场归还，任何路径借还闭合；取得连接的等待、预编译、语句
// 释放分段计量。分类失败（含语法/绑定形态错误）返回错误且不缓存。
func (c *sqlClassifier) compileReadonly(ctx context.Context, sqlText string) (SQLKind, sqlClassSeg, error) {
	var seg sqlClassSeg
	waitStart := time.Now()
	conn, err := c.pool.Conn(ctx)
	seg.waitMs = probe.Ms(time.Since(waitStart))
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			c.canceled.Add(1)
			return 0, seg, fmt.Errorf("%w: 等待编译连接: %w", ErrSQLClassify, ctxErr)
		}
		c.failures.Add(1)
		return 0, seg, fmt.Errorf("%w: 取得编译连接失败: %w", ErrSQLClassify, err)
	}
	c.connWaitCount.Add(1)
	c.connWaitNanos.Add(int64(time.Since(waitStart)))
	c.noteConnInUse()

	settled := false
	defer func() {
		if !settled {
			settled = true
			_ = c.returnConn(conn)
		}
	}()

	var readonly bool
	rawErr := conn.Raw(func(driverConn any) error {
		sc, err := classifyPoolSQLiteConn(driverConn)
		if err != nil {
			return err
		}
		prepareStart := time.Now()
		stmt, err := sc.Prepare(sqlText)
		c.prepareCount.Add(1)
		c.prepareNanos.Add(int64(time.Since(prepareStart)))
		if err != nil {
			return err
		}
		ss, ok := stmt.(*sqlite3.SQLiteStmt)
		if !ok {
			_ = stmt.Close()
			return fmt.Errorf("分类语句驱动类型不符: %T", stmt)
		}
		readonly = ss.Readonly()
		releaseStart := time.Now()
		closeErr := stmt.Close() // 已编译语句当场关闭
		c.releaseCount.Add(1)
		c.releaseNanos.Add(int64(time.Since(releaseStart)))
		return closeErr
	})
	if rawErr != nil {
		settled = true
		if retErr := c.returnConn(conn); retErr != nil {
			c.failures.Add(1)
			return 0, seg, fmt.Errorf("%w: 归还编译连接失败: %w（编译错误: %v）", ErrSQLClassify, retErr, rawErr)
		}
		c.failures.Add(1)
		return 0, seg, fmt.Errorf("%w: 预编译失败: %w", ErrSQLClassify, rawErr)
	}
	c.compileCount.Add(1)
	settled = true
	if err := c.returnConn(conn); err != nil {
		c.failures.Add(1)
		return 0, seg, fmt.Errorf("%w: 归还编译连接失败: %w", ErrSQLClassify, err)
	}
	if readonly {
		return SQLKindRead, seg, nil
	}
	return SQLKindWrite, seg, nil
}

func (c *sqlClassifier) noteConnInUse() {
	in := c.connsInUse.Add(1)
	for {
		peak := c.connsPeak.Load()
		if in <= peak || c.connsPeak.CompareAndSwap(peak, in) {
			return
		}
	}
}

func (c *sqlClassifier) returnConn(conn *sql.Conn) error {
	c.connsInUse.Add(-1)
	// Close 失败的连接由连接池自行废弃，此处如实上抛不掩盖分类结果
	return conn.Close()
}

// Invalidate 进入新的数据库结构代次：清空缓存、解除旧代次作业登记。旧代次在途
// 分类结果不能写入新代次，在途调用方按新代次重新查找（方案 3.2）
func (c *sqlClassifier) Invalidate() {
	c.mu.Lock()
	c.epoch++
	if c.cache != nil {
		c.cache.reset()
	}
	for key, fl := range c.flights {
		if fl.epoch != c.epoch {
			delete(c.flights, key)
		}
	}
	c.mu.Unlock()
}

// Close 关闭分类服务与编译池：解除全部等待登记（等待者按关闭错误即时返回），
// 在途编译随连接池关闭收尾。幂等。
func (c *sqlClassifier) Close() error {
	var err error
	c.once.Do(func() {
		c.mu.Lock()
		if !c.closed {
			c.closed = true
			close(c.closedCh)
			c.flights = make(map[string]*sqlClassFlight) // 解除登记：新调用即时失败
		}
		c.mu.Unlock()
		err = c.pool.Close()
	})
	return err
}

// CompilePool 编译池 *sql.DB：探针统计源装配用（阶段3 经 probeSetClassStatsSource
// 接入 db_pool_stats 的 pool:"c" 线，编译连接等待与业务读写池等待分开归因）
func (c *sqlClassifier) CompilePool() *sql.DB {
	return c.pool
}

// SQLClassStats 分类服务计量快照（方案 5.1 口径）
type SQLClassStats struct {
	Generation        uint64 // 当前结构代次
	CompileConns      int    // 编译池连接上限（配置）
	CompileConnsInUse int64  // 当前占用
	CompileConnsPeak  int64  // 峰值占用（不得超上限）

	ClassifyCount int64   // 请求端到端次数（含命中/拒绝/失败）
	ClassifyMs    float64 // 请求端到端累计耗时
	CompileCount  int64   // 实际编译次数
	ConnWaitCount int64   // 取得编译连接等待次数（独立于业务读写池等待）
	ConnWaitMs    float64
	PrepareCount  int64 // SQLite 预编译次数
	PrepareMs     float64
	ReleaseCount  int64 // 语句释放次数
	ReleaseMs     float64

	MergeWaits    int64 // 同键合并等待的等待者数
	BoundaryCount int64 // 边界拒绝数
	Failures      int64 // 失败计数
	Canceled      int64 // 取消计数
	StaleDrops    int64 // 旧代次/关闭时放弃写入的编译结果数

	CacheEnabled bool
	Cache        SQLClassCacheStats
}

func (c *sqlClassifier) Stats() SQLClassStats {
	c.mu.Lock()
	generation := c.epoch
	c.mu.Unlock()
	stats := SQLClassStats{
		Generation:        generation,
		CompileConns:      c.cfg.CompileConns,
		CompileConnsInUse: c.connsInUse.Load(),
		CompileConnsPeak:  c.connsPeak.Load(),
		ClassifyCount:     c.classifyCount.Load(),
		ClassifyMs:        probe.Ms(time.Duration(c.classifyNanos.Load())),
		CompileCount:      c.compileCount.Load(),
		ConnWaitCount:     c.connWaitCount.Load(),
		ConnWaitMs:        probe.Ms(time.Duration(c.connWaitNanos.Load())),
		PrepareCount:      c.prepareCount.Load(),
		PrepareMs:         probe.Ms(time.Duration(c.prepareNanos.Load())),
		ReleaseCount:      c.releaseCount.Load(),
		ReleaseMs:         probe.Ms(time.Duration(c.releaseNanos.Load())),
		MergeWaits:        c.mergeWaits.Load(),
		BoundaryCount:     c.boundaryCount.Load(),
		Failures:          c.failures.Load(),
		Canceled:          c.canceled.Load(),
		StaleDrops:        c.staleDrops.Load(),
		CacheEnabled:      c.cache != nil,
	}
	if c.cache != nil {
		stats.Cache = c.cache.stats()
	}
	return stats
}

// emitSQLClassify 单次分类测点（LIBSQ_PROBE_DIR 门控）：指纹取未截断完整模板的
// FNV-1a 64 与字节量，不输出绑定参数或 SQL 文本（方案 5.1）
func emitSQLClassify(sqlText string, kind SQLKind, path string, merged bool, seg sqlClassSeg, total time.Duration, err error) {
	fp := fnv.New64a()
	_, _ = fp.Write([]byte(sqlText))
	fields := map[string]any{
		"fp":         fmt.Sprintf("%016x", fp.Sum64()),
		"bytes":      len(sqlText),
		"path":       path,
		"merged":     merged,
		"total_ms":   probe.Ms(total),
		"wait_ms":    seg.waitMs,
		"prepare_ms": seg.prepareMs,
		"release_ms": seg.releaseMs,
		"err":        err != nil,
	}
	if err == nil {
		fields["kind"] = kind.String()
	} else {
		fields["err_msg"] = err.Error()
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			fields["cancel"] = true
		}
	}
	probe.Emit("sql_classify", fields)
}
