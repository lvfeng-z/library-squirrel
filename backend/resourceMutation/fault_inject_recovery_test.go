package resourceMutation_test

// 阶段6补验故障注入生效路径测试（L-B 恢复中二次强杀定点，修订 R2）：环境变量
// LIBSQ_TEST_FAULT=crash_during_recovery[:first|:<n>] 时，启动恢复 ResolvePendingOperations
// 在待恢复清单加载完成后、目标序号记录解析动作执行前真实终止进程（os.Exit，退出码 70）。
// 外部测试包 + 桩实现（BackupRecoveryClaims/MutationStoreRows 为导出接口）隔离恢复依赖，
// 经子进程自测断言退出码与落点状态：
//   - 裸值（=first）：首个记录解析前终止——记录保持 placed 原态、解析动作零执行；
//   - :2：恢复已开始（前置记录已被解析动作推进 verify_pending、解析动作恰执行一次），
//     目标序号记录尚未完成（保持 placed）——「恢复逻辑已开始、目标操作尚未完成」的落点证据。

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/library-squirrel/backend/base/logger"
	"github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/database"
	"github.com/library-squirrel/backend/migration"
	"github.com/library-squirrel/backend/resourceMutation"

	"go.uber.org/zap"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// faultTestChildEnv 子进程自测标记（与注入开关分离——父进程自身不得设置注入开关）
const faultTestChildEnv = "LIBSQ_TEST_FAULT_CHILD"

// recoveryChildRootEnv 子进程夹具根目录传递（父进程建库播种，子进程按同一根恢复）
const recoveryChildRootEnv = "LIBSQ_TEST_RECOVERY_ROOT"

// recoveryChildMarkerEnv 子进程解析动作标记文件路径（storeRows 桩每次解析动作追加一行）
const recoveryChildMarkerEnv = "LIBSQ_TEST_RECOVERY_MARKER"

// recoveryFaultEnv 注入开关环境变量名（resourceMutation 包内常量为未导出，此处按契约复述）
const recoveryFaultEnv = "LIBSQ_TEST_FAULT"

// recoveryVictimPath 播种记录的受害路径（relPath 域正斜杠；源文件刻意不存在——桩链走
// 「不可认领+现场不明→verify_pending」确定性分支）
const recoveryVictimPath = "store/work/v.mp4"

// TestCrashDuringRecoveryFaultInjection 注入生效路径：两个场景均以注入退出码真实终止，
// 父进程核验退出码与落点状态
func TestCrashDuringRecoveryFaultInjection(t *testing.T) {
	if testing.Short() {
		t.Skip("文件 SQLite 依赖 CGO")
	}
	switch os.Getenv(faultTestChildEnv) {
	case "1":
		runRecoveryChildFixture(t) // 子进程模式：恢复执行中命中注入点——应终止进程不返回
		return
	case "":
	default:
		t.Fatalf("未知子进程标记: %q", os.Getenv(faultTestChildEnv))
	}

	// 场景A：裸值（=first）——恢复清单已加载、首个记录解析动作执行前终止
	rootA := t.TempDir()
	workDirA := filepath.Join(rootA, "workdir")
	dbA := openRecoveryDB(t, filepath.Join(rootA, "recovery.db"))
	seedRecoveryPendingRow(t, dbA, workDirA, "op-single", 101)
	closeRecoveryDB(t, dbA)
	markerA := filepath.Join(rootA, "marker")
	code := runRecoveryChild(t, "crash_during_recovery", rootA, markerA)
	if code != resourceMutationFaultExitCode {
		t.Fatalf("场景A 子进程退出码应为 %d，实际 %d", resourceMutationFaultExitCode, code)
	}
	dbA = openRecoveryDB(t, filepath.Join(rootA, "recovery.db"))
	rowA := recoveryRowByOpID(t, dbA, "op-single")
	closeRecoveryDB(t, dbA)
	if rowA.Stage != string(entity.StageMutationPlaced) || rowA.CommittedAt != 0 {
		t.Fatalf("场景A 目标记录应保持 placed 原态（解析动作未执行），实际 stage=%q committed_at=%d",
			rowA.Stage, rowA.CommittedAt)
	}
	if _, err := os.Stat(markerA); !os.IsNotExist(err) {
		t.Fatalf("场景A 解析动作标记不应存在（首个记录解析前终止），err=%v", err)
	}

	// 场景B：目标序号 2——前置记录被解析动作推进（恢复已开始），目标记录尚未完成
	rootB := t.TempDir()
	workDirB := filepath.Join(rootB, "workdir")
	dbB := openRecoveryDB(t, filepath.Join(rootB, "recovery.db"))
	seedRecoveryPendingRow(t, dbB, workDirB, "op-a", 201)
	seedRecoveryPendingRow(t, dbB, workDirB, "op-b", 202)
	closeRecoveryDB(t, dbB)
	markerB := filepath.Join(rootB, "marker")
	code = runRecoveryChild(t, "crash_during_recovery:2", rootB, markerB)
	if code != resourceMutationFaultExitCode {
		t.Fatalf("场景B 子进程退出码应为 %d，实际 %d", resourceMutationFaultExitCode, code)
	}
	dbB = openRecoveryDB(t, filepath.Join(rootB, "recovery.db"))
	rows := listRecoveryRows(t, dbB)
	closeRecoveryDB(t, dbB)
	// 与 ListPending 返回次序无关的落点不变量：恰一条记录被解析动作推进 verify_pending
	// （恢复逻辑已开始的证据），恰一条记录保持 placed 原态 committed_at=0（目标序号记录
	// 尚未完成——终止点在其解析动作之前），解析动作恰执行一次
	processed, untouched := 0, 0
	for _, r := range rows {
		switch r.Stage {
		case string(entity.StageMutationPlaced):
			untouched++
			if r.CommittedAt != 0 {
				t.Fatalf("场景B 未完成记录不应带业务提交标记，实际 committed_at=%d", r.CommittedAt)
			}
		case string(entity.StageMutationVerifyPending):
			processed++
		default:
			t.Fatalf("场景B 不应出现其他阶段记录，实际 %q", r.Stage)
		}
	}
	if processed != 1 || untouched != 1 {
		t.Fatalf("场景B 应恰有 1 条被推进（恢复已开始）+1 条保持原态（目标未完成），实际 processed=%d untouched=%d", processed, untouched)
	}
	if got := countRecoveryMarker(t, markerB); got != 1 {
		t.Fatalf("场景B 解析动作应恰执行一次（仅前置记录），实际 %d 次", got)
	}
}

// resourceMutationFaultExitCode 注入崩溃约定退出码（与包内常量同值，按契约复述）
const resourceMutationFaultExitCode = 70

// runRecoveryChildFixture 子进程夹具：文件 SQLite + 真实 journal 仓储/服务 + 桩恢复依赖
// （认领恒不可认领、行实况恒「在位未删无引用」、解析动作追加标记）——执行启动恢复第二
// 步骤，应命中注入点（进程退出，不返回）
func runRecoveryChildFixture(t *testing.T) {
	logger.Log = zap.NewNop().Sugar()
	root := os.Getenv(recoveryChildRootEnv)
	if root == "" {
		t.Fatalf("缺少夹具根目录")
	}
	db, err := gorm.Open(sqlite.Open(filepath.Join(root, "recovery.db")), &gorm.Config{})
	if err != nil {
		t.Fatalf("打开文件库失败: %v", err)
	}
	if err := migration.AutoMigrate(db); err != nil {
		t.Fatalf("迁移测试库失败: %v", err)
	}
	workDir := filepath.Join(root, "workdir")
	journalSvc := resourceMutation.NewJournalService(resourceMutation.NewJournalRepository(db), func() string { return workDir })
	journalSvc.SetBackupClaims(&recoveryClaimStub{})
	journalSvc.SetStoreRows(&recoveryStoreRowsStub{markerPath: os.Getenv(recoveryChildMarkerEnv)})

	// 启动恢复第二步骤：应于目标序号记录解析动作前命中注入点（进程退出 70），不应返回
	if _, err := journalSvc.ResolvePendingOperations(context.Background()); err != nil {
		t.Fatalf("恢复应已命中注入点终止进程，实际返回错误: %v", err)
	}
	t.Fatalf("注入点应已终止进程，不应执行到此处")
}

// recoveryClaimStub 认领能力替身：备份账本恒不存在（未知操作标识）→ 走「不可认领」恢复分支
type recoveryClaimStub struct{}

func (s *recoveryClaimStub) ClaimBackupByOperation(ctx context.Context, opID string) (int64, error) {
	return 0, resourceMutation.ErrClaimOperationUnknown
}

func (s *recoveryClaimStub) RestoreBackupByIdIfTargetFree(ctx context.Context, id int64, targetAbs string) (bool, error) {
	return false, nil
}

func (s *recoveryClaimStub) DeleteBackup(ctx context.Context, id int64) error {
	return nil
}

func (s *recoveryClaimStub) BackupFilePresentById(ctx context.Context, id int64) (bool, error) {
	return false, nil
}

// recoveryStoreRowsStub store 行能力替身：行实况恒「在位、未删、无备份引用」；每次
// DeletedStoreRowState 向标记文件追加一行（父进程据此断言解析动作执行次数——落点证据）
type recoveryStoreRowsStub struct {
	markerPath string
}

func (s *recoveryStoreRowsStub) DeletedStoreRowState(ctx context.Context, storeID int64) (bool, bool, int64, string, error) {
	s.mark()
	return true, false, 0, "", nil
}

func (s *recoveryStoreRowsStub) LinkBackupToDeletedRow(ctx context.Context, storeID int64, filePath string, backupID int64) (bool, error) {
	return false, nil
}

func (s *recoveryStoreRowsStub) CompleteSoftDeleteForRecovery(ctx context.Context, opID string, storeID int64, filePath string, backupID int64) (bool, error) {
	return false, nil
}

func (s *recoveryStoreRowsStub) ReviveCompensatedRow(ctx context.Context, storeID int64, filePath string, backupID int64) (bool, error) {
	return false, nil
}

func (s *recoveryStoreRowsStub) mark() {
	if s.markerPath == "" {
		return
	}
	f, err := os.OpenFile(s.markerPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	_, _ = f.WriteString("deleted-state\n")
	_ = f.Close()
}

// openRecoveryDB 打开夹具文件库并迁移（幂等；父进程播种/断言用，子进程自行打开同一文件）
func openRecoveryDB(t *testing.T, path string) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{})
	if err != nil {
		t.Fatalf("打开文件库失败: %v", err)
	}
	if err := migration.AutoMigrate(db); err != nil {
		t.Fatalf("迁移测试库失败: %v", err)
	}
	return db
}

// closeRecoveryDB 关闭文件库句柄（Windows 下子进程打开前、父进程重开前必须已关）
func closeRecoveryDB(t *testing.T, db *gorm.DB) {
	t.Helper()
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("取底层连接失败: %v", err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatalf("关闭文件库失败: %v", err)
	}
}

// seedRecoveryPendingRow 播种一条 stage=placed 的待恢复记录（恢复现场：文件已移清单已提交、
// 行软删更新未完成的中断态；受害源文件刻意不存在，桩链走确定性 verify_pending 分支）
func seedRecoveryPendingRow(t *testing.T, db *gorm.DB, workDir, opID string, storeID int64) {
	t.Helper()
	repo := resourceMutation.NewJournalRepository(db)
	row := entity.NewResourceMutationJournal()
	row.OpID = opID
	row.Kind = string(entity.KindStoreSoftDelete)
	row.Workdir = workDir
	row.VictimStoreIds = mustRecoveryJSON([]int64{storeID})
	row.VictimFilePaths = mustRecoveryJSON([]string{recoveryVictimPath})
	row.Stage = string(entity.StageMutationPlaced)
	if err := repo.Create(context.Background(), row); err != nil {
		t.Fatalf("播种待恢复记录失败: %v", err)
	}
}

// recoveryRowByOpID 按操作标识取记录（缺失即失败）
func recoveryRowByOpID(t *testing.T, db *gorm.DB, opID string) *entity.ResourceMutationJournal {
	t.Helper()
	repo := resourceMutation.NewJournalRepository(db)
	row, err := repo.GetByOperationID(context.Background(), opID)
	if err != nil || row == nil {
		t.Fatalf("查询操作记录 %s 失败: %v", opID, err)
	}
	return row
}

// listRecoveryRows 取全部操作记录（场景B 落点不变量用）
func listRecoveryRows(t *testing.T, db *gorm.DB) []*entity.ResourceMutationJournal {
	t.Helper()
	repo := resourceMutation.NewJournalRepository(db)
	rows, err := repo.List(context.Background(), &database.QueryOption{})
	if err != nil {
		t.Fatalf("查询操作记录失败: %v", err)
	}
	return rows
}

// runRecoveryChild 以本测试二进制重跑子进程（仅本测试，注入开关与夹具参数经环境传递），
// 返回子进程退出码
func runRecoveryChild(t *testing.T, faultValue, root, marker string) int {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestCrashDuringRecoveryFaultInjection$", "-test.count=1")
	cmd.Env = append(os.Environ(),
		faultTestChildEnv+"=1",
		recoveryChildRootEnv+"="+root,
		recoveryChildMarkerEnv+"="+marker,
		recoveryFaultEnv+"="+faultValue,
	)
	out, err := cmd.CombinedOutput()
	exitErr, ok := err.(*exec.ExitError)
	if !ok {
		t.Fatalf("子进程应以注入退出码终止，实际 err=%v output=%s", err, out)
	}
	return exitErr.ExitCode()
}

// countRecoveryMarker 统计解析动作标记行数
func countRecoveryMarker(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读取解析动作标记失败: %v", err)
	}
	return strings.Count(string(data), "deleted-state")
}

// mustRecoveryJSON 序列化 JSON（实体集合列格式）
func mustRecoveryJSON(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(data)
}
