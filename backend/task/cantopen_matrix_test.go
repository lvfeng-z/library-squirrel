package task

// TEMP 形态隔离矩阵测试：临时存储内存化后，大批量语句不再依赖宿主 TEMP 目录的
// 临时文件——本矩阵对 TEMP「正常 / 存在但拒写 / 不存在」三形态各跑一遍完整负载
// 并断言成功，作为回归证明（不是失败复现）。
//
// 负载在隔离子进程中运行（本测试二进制经 TestMain 按环境标志分叉）：SQLite 取
// TEMP 目录发生在语句执行时且按进程环境解析，父进程内改环境无法可靠约束子进程
// 连接级行为，故形态切换以子进程为单位。负载三段（语句形态与现场失败面同构）：
// ①2,100 行级 work_task 多值 INSERT…RETURNING 批量写入；②待清理树经后台分批
// 清理链删除（批 2000 短事务）；③资源引用更新大子查询（IN (SELECT…) 物化数千行）
// 直调后整树清理收尾。
//
// 父进程职责：构造三形态（拒写形态经 icacls 对 Everyone 拒写、结束后还原；缺失
// 形态指向不存在路径），驱动子进程对全新临时库执行负载，子进程退出后以只读连接
// 断言产物库最终清理到位（父行、子行、领域行、resource.task_id 引用全零/全 NULL）。
// 子进程同时回报基线测量数据（批事务耗时 / 并发小写入等待 / 进程私有内存峰值），
// TEMP 正常形态即为基线测量现场。非 Windows 跳过（拒写形态依赖 icacls）。

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/library-squirrel/backend/base/logger"
	"github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/base/tempdir"
	"github.com/library-squirrel/backend/database"
	"github.com/library-squirrel/backend/migration"
	"go.uber.org/zap"

	"gorm.io/gorm"
)

// 矩阵环境标志：TestMain 据此分叉父/子进程（值=1 时本进程为矩阵负载子进程）
const (
	matrixChildEnvFlag   = "LIBRARY_SQUIRREL_TASK_MATRIX_CHILD"
	matrixChildEnvDB     = "LIBRARY_SQUIRREL_TASK_MATRIX_DB"     // 子进程产物库文件路径
	matrixChildEnvResult = "LIBRARY_SQUIRREL_TASK_MATRIX_RESULT" // 子进程结果 JSON 路径
)

// 负载规模常量：与现场失败面的语句形态同量级（2,100 行级批量写入、2,500 行级
// 子查询物化、~1KB 行负载）
const (
	matrixTree1Children    = 2100
	matrixTree2Children    = 2500
	matrixWorkPayloadLen   = 1024
	matrixConcurrentBatch  = 2000 // 现有 2,000 行批次基线
	matrixConcurrentHoldMs = 50   // 大批事务内持有窗，保证并发写入方落在事务进行期间
)

// matrixChildResult 子进程负载结果（经 JSON 文件交父进程断言与基线汇总）
type matrixChildResult struct {
	TempDir               string            `json:"tempDir"`               // 子进程 TEMP 目录（启动期探测快照）
	TempWritable          bool              `json:"tempWritable"`          // 探测结果：可创建/关闭/删除临时文件
	TempProbeDetail       string            `json:"tempProbeDetail"`       // 探测详情（拒写/缺失形态含失败原因）
	TempStoreReadback     int64             `json:"tempStoreReadback"`     // 连接 temp_store 读回值（2=内存）
	Phases                []matrixPhaseStat `json:"phases"`                // 负载分段耗时与结果
	CleanupBatches        int               `json:"cleanupBatches"`        // 清理链短事务批次数（口径见 matrixCleanupBatchCount）
	ConcurrentWriteWaitMs float64           `json:"concurrentWriteWaitMs"` // 并发小写入等待时长(ms)
	ConcurrentWriteNote   string            `json:"concurrentWriteNote"`
	MemoryBaselineBytes   uint64            `json:"memoryBaselineBytes"` // 负载前进程私有内存(Private Bytes)
	MemoryPeakBytes       uint64            `json:"memoryPeakBytes"`     // 负载期间进程私有内存峰值
	Error                 string            `json:"error"`               // 非空=负载失败
}

// matrixPhaseStat 单段负载的耗时与结果
type matrixPhaseStat struct {
	Name       string  `json:"name"`
	Rows       int     `json:"rows"`
	DurationMs float64 `json:"durationMs"`
	Error      string  `json:"error"`
}

// matrixMemorySampler 子进程私有内存峰值采样句柄（nil=平台不支持采样）
type matrixMemorySampler interface {
	current() uint64     // 当前私有内存
	stopAndPeak() uint64 // 停止采样并返回过程峰值
}

// TestCantopenMatrixTempForms TEMP 三形态隔离矩阵：三形态下三段大语句负载全部
// 成功，子进程 temp_store 读回=2，产物库经只读连接断言清理到位
func TestCantopenMatrixTempForms(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("TEMP 拒写形态经 icacls 构造，仅 Windows")
	}
	if testing.Short() {
		t.Skip("矩阵子进程负载依赖 CGO SQLite")
	}

	forms := []struct {
		name      string
		setupTemp func(t *testing.T) string
	}{
		{name: "TEMP正常", setupTemp: func(t *testing.T) string { return "" }},
		{name: "TEMP存在但拒写", setupTemp: denyMatrixTempDir},
		{name: "TEMP不存在", setupTemp: func(t *testing.T) string {
			// 目录不创建：GetTempPathW 返回该路径本身不校验存在性，临时文件创建报路径缺失
			return filepath.Join(t.TempDir(), "matrix-missing-temp")
		}},
	}
	for _, form := range forms {
		t.Run(form.name, func(t *testing.T) {
			runMatrixChildAndAssert(t, form.setupTemp(t))
		})
	}
}

// denyMatrixTempDir 构造「目录存在但拒写」TEMP 形态：对 Everyone (S-1-1-0) 拒绝写
// 权限——目录在、其内创建文件被 ACL 拒绝的形态。测试结束还原 ACL（目录本体随
// t.TempDir 清理）
func denyMatrixTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if out, err := exec.Command("icacls", dir, "/deny", "*S-1-1-0:(W)").CombinedOutput(); err != nil {
		t.Fatalf("构造 TEMP 拒写形态失败: %v\nicacls 输出: %s", err, out)
	}
	t.Cleanup(func() {
		if out, err := exec.Command("icacls", dir, "/remove:d", "*S-1-1-0").CombinedOutput(); err != nil {
			t.Logf("还原 TEMP 目录 ACL 失败（目录随测试目录清理）: %v\nicacls 输出: %s", err, out)
		}
	})
	return dir
}

// matrixChildEnv 构造子进程环境：指定形态 TEMP/TMP（空串=保持父进程环境不变）
func matrixChildEnv(tempDir string) []string {
	env := os.Environ()
	if tempDir == "" {
		return env
	}
	filtered := make([]string, 0, len(env)+2)
	for _, kv := range env {
		key, _, ok := strings.Cut(kv, "=")
		if ok && (strings.EqualFold(key, "TEMP") || strings.EqualFold(key, "TMP")) {
			continue
		}
		filtered = append(filtered, kv)
	}
	return append(filtered, "TEMP="+tempDir, "TMP="+tempDir)
}

// runMatrixChildAndAssert 驱动一个矩阵子进程并断言：子进程零退出、结果文件负载
// 全成、temp_store 读回=2，父进程只读连接断言产物库最终清理到位
func runMatrixChildAndAssert(t *testing.T, tempDir string) {
	t.Helper()
	workDir := t.TempDir()
	dbPath := filepath.Join(workDir, "matrix.db")
	resultPath := filepath.Join(workDir, "result.json")

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("定位测试二进制失败: %v", err)
	}
	cmd := exec.Command(exe)
	cmd.Env = append(matrixChildEnv(tempDir),
		matrixChildEnvFlag+"=1",
		matrixChildEnvDB+"="+dbPath,
		matrixChildEnvResult+"="+resultPath,
	)
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	if err := cmd.Run(); err != nil {
		t.Fatalf("矩阵子进程失败: %v\n子进程输出:\n%s", err, output.String())
	}
	raw, err := os.ReadFile(resultPath)
	if err != nil {
		t.Fatalf("读取子进程结果文件失败: %v\n子进程输出:\n%s", err, output.String())
	}
	var res matrixChildResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("解析子进程结果文件失败: %v", err)
	}
	if res.Error != "" {
		t.Fatalf("矩阵子进程负载失败: %s\n子进程输出:\n%s", res.Error, output.String())
	}
	if res.TempStoreReadback != 2 {
		t.Fatalf("子进程连接 temp_store 读回值 %d，非内存模式(2)", res.TempStoreReadback)
	}

	// 父进程只读连接断言（mode=ro：断言只读不写产物库）：任务面（父行+子行）与
	// 领域行全零，资源行本体保留、task_id 引用全 NULL
	ro, err := sql.Open("sqlite3", "file:"+dbPath+"?mode=ro&_busy_timeout=5000")
	if err != nil {
		t.Fatalf("只读连接打开产物库失败: %v", err)
	}
	defer ro.Close()

	var quickCheck string
	if err := ro.QueryRow("PRAGMA quick_check").Scan(&quickCheck); err != nil || quickCheck != "ok" {
		t.Fatalf("产物库完整性检查未通过: check=%q err=%v", quickCheck, err)
	}
	assertMatrixTableCount(t, ro, "task", 0)
	assertMatrixTableCount(t, ro, "work_task", 0)
	assertMatrixTableCount(t, ro, "share_task", 0)
	assertMatrixTableCount(t, ro, "export_task", 0)
	assertMatrixTableCount(t, ro, "import_task", 0)
	assertMatrixTableCount(t, ro, "resource", matrixTree2Children+1)
	var refCount int64
	if err := ro.QueryRow("SELECT COUNT(*) FROM resource WHERE task_id IS NOT NULL").Scan(&refCount); err != nil {
		t.Fatalf("统计 resource.task_id 引用失败: %v", err)
	}
	if refCount != 0 {
		t.Fatalf("resource.task_id 引用应全部置 NULL，残留 %d", refCount)
	}

	// 子进程基线测量数据透出（TEMP 正常形态即基线测量现场）
	t.Logf("TEMP=%s 可写=%v 探测=%s temp_store读回=%d", res.TempDir, res.TempWritable, res.TempProbeDetail, res.TempStoreReadback)
	for _, p := range res.Phases {
		if p.Error != "" {
			t.Fatalf("负载段 %s 失败: %s", p.Name, p.Error)
		}
		t.Logf("阶段[%s] %d 行 %.2fms", p.Name, p.Rows, p.DurationMs)
	}
	t.Logf("清理批次=%d(口径:子行批ceil(子行/2000)+父行终事务) 并发小写入等待=%.2fms 内存基线=%.1fMB 内存峰值=%.1fMB(PrivateBytes,2ms采样)",
		res.CleanupBatches, res.ConcurrentWriteWaitMs,
		float64(res.MemoryBaselineBytes)/(1024*1024), float64(res.MemoryPeakBytes)/(1024*1024))
	t.Logf("并发口径: %s", res.ConcurrentWriteNote)
}

// assertMatrixTableCount 只读连接上的表行数断言
func assertMatrixTableCount(t *testing.T, db *sql.DB, table string, want int64) {
	t.Helper()
	var got int64
	if err := db.QueryRow("SELECT COUNT(*) FROM " + table).Scan(&got); err != nil {
		t.Fatalf("统计 %s 行数失败: %v", table, err)
	}
	if got != want {
		t.Fatalf("%s 行数应为 %d，实际 %d", table, want, got)
	}
}

// matrixCleanupBatchCount 预期清理短事务批次数（口径：子行批 ceil(子行/批大小) +
// 父行终事务 1 个）
func matrixCleanupBatchCount(children int) int {
	return (children+creationCleanupBatchSize-1)/creationCleanupBatchSize + 1
}

// msSince 起点至当前时刻的毫秒数
func msSince(start time.Time) float64 {
	return float64(time.Since(start).Microseconds()) / 1000.0
}

// writeMatrixResult 落盘子进程结果 JSON
func writeMatrixResult(path string, res *matrixChildResult) error {
	if path == "" {
		return errors.New("缺少结果文件路径环境变量")
	}
	raw, err := json.MarshalIndent(res, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, raw, 0o644)
}

// runCantopenMatrixChild 矩阵子进程负载入口（TestMain 分叉调用，os.Exit 收束）：
// 生产初始化链开全新文件库（TEMP 探测、连接钩子、启动读回验证全部在内），依次执行
// 三段大语句负载与并发小写入采样，任一段失败即记入结果并以非零码退出
func runCantopenMatrixChild() int {
	// 子进程日志直出 stderr：诊断现场随父进程失败断言透出
	if zl, zerr := zap.NewDevelopment(); zerr == nil {
		logger.Log = zl.Sugar()
	} else {
		logger.Log = zap.NewNop().Sugar()
	}

	res := &matrixChildResult{}
	exitCode := 1
	defer func() {
		if r := recover(); r != nil {
			res.Error = fmt.Sprintf("子进程 panic: %v", r)
		}
		if werr := writeMatrixResult(os.Getenv(matrixChildEnvResult), res); werr != nil {
			fmt.Fprintf(os.Stderr, "矩阵子进程结果文件写入失败: %v\n", werr)
		}
		os.Exit(exitCode)
	}()

	dbPath := os.Getenv(matrixChildEnvDB)
	if dbPath == "" {
		res.Error = "子进程缺少数据库路径环境变量"
		return exitCode
	}

	// 生产初始化链（TEMP 探测失败非致命，快照随结果回报）
	if err := database.Init(dbPath); err != nil {
		res.Error = "数据库初始化失败: " + err.Error()
		return exitCode
	}
	snap := tempdir.Current()
	res.TempDir = snap.Dir
	res.TempWritable = snap.Writable
	res.TempProbeDetail = snap.Detail
	gdb := database.GetDB()
	var store int64
	if err := gdb.Raw("PRAGMA temp_store").Scan(&store).Error; err != nil {
		res.Error = "读回 temp_store 失败: " + err.Error()
		return exitCode
	}
	res.TempStoreReadback = store

	if err := migration.AutoMigrate(gdb); err != nil {
		res.Error = "测试库迁移失败: " + err.Error()
		return exitCode
	}
	// 作品种子行：resource.work_id 外键防线
	if err := gdb.Exec("INSERT INTO work (id, create_time, update_time, deleted_at) VALUES (1, 0, 0, 0)").Error; err != nil {
		res.Error = "建作品种子行失败: " + err.Error()
		return exitCode
	}

	wtStore := newTestWorkTaskStore(gdb)
	repo := NewRepository(gdb, wtStore, wtStore)
	svc := NewService(repo, &testTransactor{db: gdb}, nil, nil, nil, nil, nil)
	ctx := context.Background()

	sampler := startMatrixMemorySampler()
	if sampler != nil {
		res.MemoryBaselineBytes = sampler.current()
	}

	// ① 批量写入：树1 = 父行 + 2,100 子行，核心行与领域行各一批多值 INSERT…RETURNING
	parent1 := entity.NewTask()
	parent1.TaskName = sql.NullString{String: "矩阵树1-父", Valid: true}
	parent1.CreationStatus = int(entity.TaskCreationInProgress)
	if err := repo.CreateTask(ctx, parent1); err != nil {
		res.Error = "播种树1父行失败: " + err.Error()
		return exitCode
	}
	childTasks := make([]*entity.Task, matrixTree1Children)
	for i := range childTasks {
		tk := entity.NewTask()
		tk.TaskName = sql.NullString{String: fmt.Sprintf("矩阵树1-子%d", i), Valid: true}
		tk.Pid = sql.NullInt64{Int64: parent1.GetID(), Valid: true}
		childTasks[i] = tk
	}
	start := time.Now()
	if err := repo.CreateBatch(ctx, childTasks); err != nil {
		res.Phases = append(res.Phases, matrixPhaseStat{Name: "树1核心行批量写入", Rows: matrixTree1Children, DurationMs: msSince(start), Error: err.Error()})
		res.Error = fmt.Sprintf("树1核心行批量写入失败: %v", err)
		return exitCode
	}
	res.Phases = append(res.Phases, matrixPhaseStat{Name: "树1核心行批量写入", Rows: matrixTree1Children, DurationMs: msSince(start)})
	// 父行领域行随生产创建链先行落库（引用面覆盖父行）
	if err := gdb.Create(entity.NewWorkTask(parent1.GetID())).Error; err != nil {
		res.Error = "播种树1父行领域行失败: " + err.Error()
		return exitCode
	}
	childIds := make([]int64, matrixTree1Children)
	for i, tk := range childTasks {
		childIds[i] = tk.GetID()
	}
	start = time.Now()
	if err := repo.CreateWorkTaskBatch(ctx, matrixWorkTasks(childIds)); err != nil {
		res.Phases = append(res.Phases, matrixPhaseStat{Name: "树1领域行批量写入", Rows: matrixTree1Children, DurationMs: msSince(start), Error: err.Error()})
		res.Error = fmt.Sprintf("树1领域行批量写入(%d 行级多值 INSERT…RETURNING)失败: %v", matrixTree1Children, err)
		return exitCode
	}
	res.Phases = append(res.Phases, matrixPhaseStat{Name: "树1领域行批量写入", Rows: matrixTree1Children, DurationMs: msSince(start)})

	// ② 接管清理批：树1 走后台分批清理链（批 2000 短事务：查批内现存子行 → 清资源
	// 引用 → 删领域行与核心行 → 父行终事务）
	start = time.Now()
	if err := waitMatrixCleanupSettled(svc, []int64{parent1.GetID()}, 60*time.Second); err != nil {
		res.Phases = append(res.Phases, matrixPhaseStat{Name: "树1接管清理", Rows: matrixTree1Children, DurationMs: msSince(start), Error: err.Error()})
		res.Error = fmt.Sprintf("树1接管清理未落定: %v", err)
		return exitCode
	}
	res.Phases = append(res.Phases, matrixPhaseStat{Name: "树1接管清理", Rows: matrixTree1Children, DurationMs: msSince(start)})
	res.CleanupBatches += matrixCleanupBatchCount(matrixTree1Children)

	// ③ 资源引用更新大子查询：树2 = 父行 + 2,500 子行 + 2,501 资源行（task_id 引用
	// 树2 各行），直调 ClearResourceTaskId——语句形态 UPDATE resource SET task_id =
	// NULL WHERE task_id IN (SELECT id FROM task WHERE id IN ? OR pid IN ?)，子查询
	// 物化数千行；随后树2 走同一清理链收尾
	parent2 := entity.NewTask()
	parent2.TaskName = sql.NullString{String: "矩阵树2-父", Valid: true}
	parent2.CreationStatus = int(entity.TaskCreationInProgress)
	if err := repo.CreateTask(ctx, parent2); err != nil {
		res.Error = "播种树2父行失败: " + err.Error()
		return exitCode
	}
	tree2Tasks := make([]*entity.Task, matrixTree2Children)
	for i := range tree2Tasks {
		tk := entity.NewTask()
		tk.TaskName = sql.NullString{String: fmt.Sprintf("矩阵树2-子%d", i), Valid: true}
		tk.Pid = sql.NullInt64{Int64: parent2.GetID(), Valid: true}
		tree2Tasks[i] = tk
	}
	if err := repo.CreateBatch(ctx, tree2Tasks); err != nil {
		res.Error = "播种树2子行失败: " + err.Error()
		return exitCode
	}
	// 父行领域行随生产创建链先行落库（引用面覆盖父行）
	if err := gdb.Create(entity.NewWorkTask(parent2.GetID())).Error; err != nil {
		res.Error = "播种树2父行领域行失败: " + err.Error()
		return exitCode
	}
	tree2Ids := make([]int64, matrixTree2Children)
	for i, tk := range tree2Tasks {
		tree2Ids[i] = tk.GetID()
	}
	if err := matrixSeedWorkTaskRows(repo, tree2Ids); err != nil {
		res.Error = "播种树2领域行失败: " + err.Error()
		return exitCode
	}
	tree2Refs := append([]int64{parent2.GetID()}, tree2Ids...)
	resources := make([]*entity.Resource, len(tree2Refs))
	for i, id := range tree2Refs {
		r := entity.NewResource()
		r.WorkID = 1
		r.ResourceType = "image"
		r.TaskID = sql.NullInt64{Int64: id, Valid: true}
		resources[i] = r
	}
	if err := gdb.Create(&resources).Error; err != nil {
		res.Error = "播种资源行失败: " + err.Error()
		return exitCode
	}
	start = time.Now()
	if err := repo.ClearResourceTaskId(ctx, tree2Refs); err != nil {
		res.Phases = append(res.Phases, matrixPhaseStat{Name: "资源引用更新大子查询", Rows: len(tree2Refs), DurationMs: msSince(start), Error: err.Error()})
		res.Error = fmt.Sprintf("资源引用更新大子查询失败: %v", err)
		return exitCode
	}
	res.Phases = append(res.Phases, matrixPhaseStat{Name: "资源引用更新大子查询", Rows: len(tree2Refs), DurationMs: msSince(start)})
	start = time.Now()
	if err := waitMatrixCleanupSettled(svc, []int64{parent2.GetID()}, 60*time.Second); err != nil {
		res.Phases = append(res.Phases, matrixPhaseStat{Name: "树2接管清理", Rows: matrixTree2Children, DurationMs: msSince(start), Error: err.Error()})
		res.Error = fmt.Sprintf("树2接管清理未落定: %v", err)
		return exitCode
	}
	res.Phases = append(res.Phases, matrixPhaseStat{Name: "树2接管清理", Rows: matrixTree2Children, DurationMs: msSince(start)})
	res.CleanupBatches += matrixCleanupBatchCount(matrixTree2Children)

	// ④ 并发小写入等待采样：大批事务（2,000 行级批量 INSERT + 事务内 50ms 持有窗，
	// 结束按计划回滚不留行）进行期间，第二连接句柄对 task 表发起一次小写入。测量口径：
	// 小写入自发起至完成的墙钟时长，含 WAL 单写者下 SQLite 层 busy 重试等待——重叠
	// 由持有窗保证。生产单连接池下同等场景映射为连接池排队，本值即排队等待的 SQLite 层下界
	parent3 := entity.NewTask()
	parent3.TaskName = sql.NullString{String: "矩阵并发采样-父", Valid: true}
	if err := repo.CreateTask(ctx, parent3); err != nil {
		res.Error = "播种并发采样父行失败: " + err.Error()
		return exitCode
	}
	secondConn, err := sql.Open("sqlite3", dbPath+"?_busy_timeout=5000")
	if err != nil {
		res.Error = "打开并发采样第二连接失败: " + err.Error()
		return exitCode
	}
	defer secondConn.Close()
	batch3 := make([]*entity.Task, matrixConcurrentBatch)
	for i := range batch3 {
		tk := entity.NewTask()
		tk.TaskName = sql.NullString{String: fmt.Sprintf("矩阵并发采样-子%d", i), Valid: true}
		tk.Pid = sql.NullInt64{Int64: parent3.GetID(), Valid: true}
		batch3[i] = tk
	}
	bigDone := make(chan error, 1)
	go func() {
		bigDone <- gdb.Transaction(func(tx *gorm.DB) error {
			if err := tx.Create(batch3).Error; err != nil {
				return err
			}
			time.Sleep(matrixConcurrentHoldMs * time.Millisecond) // 持有窗
			return errors.New("矩阵并发采样事务按计划回滚")
		})
	}()
	time.Sleep(20 * time.Millisecond) // 大批事务先行取得写锁
	wStart := time.Now()
	if _, werr := secondConn.Exec("UPDATE task SET error_message = NULL WHERE id = ?", parent3.GetID()); werr != nil {
		res.Error = fmt.Sprintf("并发小写入失败: %v", werr)
		<-bigDone
		return exitCode
	}
	res.ConcurrentWriteWaitMs = msSince(wStart)
	if bigErr := <-bigDone; bigErr != nil && bigErr.Error() != "矩阵并发采样事务按计划回滚" {
		res.Error = fmt.Sprintf("并发采样大批事务异常结束: %v", bigErr)
		return exitCode
	}
	res.ConcurrentWriteNote = fmt.Sprintf("小写入自发起至完成墙钟时长；重叠由大批事务(%d行INSERT+%dms持有窗)保证",
		matrixConcurrentBatch, matrixConcurrentHoldMs)
	// 采样树回收：子行已随事务回滚不存在，删除链清掉采样父行
	if err := svc.DeleteTask(ctx, []int64{parent3.GetID()}); err != nil {
		res.Error = "回收并发采样父行失败: " + err.Error()
		return exitCode
	}

	// 子进程内自检：任务面与引用面归零（父进程只读连接另行独立断言）
	var taskCount, workTaskCount, refCount int64
	if err := gdb.Model(&entity.Task{}).Count(&taskCount).Error; err != nil {
		res.Error = "自检统计 task 失败: " + err.Error()
		return exitCode
	}
	if err := gdb.Model(&entity.WorkTask{}).Count(&workTaskCount).Error; err != nil {
		res.Error = "自检统计 work_task 失败: " + err.Error()
		return exitCode
	}
	if err := gdb.Model(&entity.Resource{}).Where("task_id IS NOT NULL").Count(&refCount).Error; err != nil {
		res.Error = "自检统计 resource 引用失败: " + err.Error()
		return exitCode
	}
	if taskCount != 0 || workTaskCount != 0 || refCount != 0 {
		res.Error = fmt.Sprintf("子进程自检未归零: task=%d work_task=%d 引用=%d", taskCount, workTaskCount, refCount)
		return exitCode
	}

	if sampler != nil {
		res.MemoryPeakBytes = sampler.stopAndPeak()
	}
	// 干净收尾：连接全部关闭，WAL 收敛落盘，父进程只读连接可直接打开
	if err := database.Close(); err != nil {
		res.Error = "关闭数据库失败: " + err.Error()
		return exitCode
	}
	exitCode = 0
	return exitCode
}

// matrixWorkTasks 以子行 id 集构建领域行（行负载 ~1KB，与现场失败面的行量级一致）
func matrixWorkTasks(ids []int64) []*entity.WorkTask {
	wts := make([]*entity.WorkTask, len(ids))
	payload := strings.Repeat("d", matrixWorkPayloadLen)
	for i, id := range ids {
		wt := entity.NewWorkTask(id)
		wt.PluginData = sql.NullString{String: payload, Valid: true}
		wts[i] = wt
	}
	return wts
}

// matrixSeedWorkTaskRows 领域行按 2,000 行级分片播种：单语句绑定数 = 行数×列数，
// 2,500 行一次语句超过 SQLite 绑定变量上限（32,766），与生产流式批次同粒度分片
func matrixSeedWorkTaskRows(repo *TaskRepository, ids []int64) error {
	for start := 0; start < len(ids); start += matrixConcurrentBatch {
		end := start + matrixConcurrentBatch
		if end > len(ids) {
			end = len(ids)
		}
		if err := repo.CreateWorkTaskBatch(context.Background(), matrixWorkTasks(ids[start:end])); err != nil {
			return err
		}
	}
	return nil
}

// waitMatrixCleanupSettled 等待清理组内全部父任务落定并返回首个失败结果
func waitMatrixCleanupSettled(svc *Service, parentIds []int64, timeout time.Duration) error {
	group := svc.enqueueCreationCleanup(parentIds)
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		allSettled := true
		var firstErr error
		for _, id := range parentIds {
			err, settled := group.resultOf(id)
			if !settled {
				allSettled = false
				break
			}
			if err != nil && firstErr == nil {
				firstErr = err
			}
		}
		if allSettled {
			return firstErr
		}
		time.Sleep(5 * time.Millisecond)
	}
	return fmt.Errorf("等待清理落定超时(%v)", timeout)
}
