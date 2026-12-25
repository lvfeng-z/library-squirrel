package persistentStore

// 阶段6补验专用故障注入点测试（修订 R2，lp2 定点）：
//   1. 环境变量门控生效路径经子进程自测（真实 os.Exit 终止进程、退出码 70——计划 §7.3
//      不能以返回错误替代进程退出）；未设置 LIBSQ_TEST_FAULT 时零行为差异（父进程调用
//      必须无副作用返回）；
//   2. 落点定位子进程自测：真实软删链（带所有权闭环，生产同构装配）命中注入点后，父进程
//      核验崩溃落点恰为「清单已提交、软删 CAS 未执行」——行活、操作记录 stage=placed 且
//      确认集钉住备份、committed_at=0、源文件已移入保管（恢复自动收口前提：行活+文件已移+
//      归属可确定，修订 R1 路径从此点可自动收口）。

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/library-squirrel/backend/base/logger"
	domain "github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/migration"
	"github.com/library-squirrel/backend/resourceMutation"

	"go.uber.org/zap"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// faultTestChildEnv 子进程自测标记（与注入开关分离——父进程自身不得设置注入开关）
const faultTestChildEnv = "LIBSQ_TEST_FAULT_CHILD"

// lp2ChildRootEnv 子进程夹具根目录传递（父进程创建，子进程按同一根建库与目录）
const lp2ChildRootEnv = "LIBSQ_TEST_LP2_ROOT"

// TestCrashPointAfterManifestFaultInjection 注入开关门控：子进程设置开关后调用注入点应以
// 约定退出码真实终止；父进程未设置开关时调用无副作用返回
func TestCrashPointAfterManifestFaultInjection(t *testing.T) {
	switch os.Getenv(faultTestChildEnv) {
	case "1":
		// 子进程模式：设置注入开关后触发——应真实终止进程（os.Exit），不返回
		logger.Log = zap.NewNop().Sugar()
		if err := os.Setenv(faultInjectEnvVar, faultCrashAfterManifest); err != nil {
			t.Fatalf("设置注入开关失败: %v", err)
		}
		crashPointAfterManifest()
		t.Fatalf("注入点应已终止进程，不应执行到此处")
		return
	case "":
		// 父进程：未设置环境变量时调用必须无副作用返回（零行为差异）
		if err := os.Unsetenv(faultInjectEnvVar); err != nil {
			t.Fatalf("清理注入开关失败: %v", err)
		}
		crashPointAfterManifest()
	default:
		t.Fatalf("未知子进程标记: %q", os.Getenv(faultTestChildEnv))
	}

	// 子进程自测：以本测试二进制重跑自身（仅本测试），注入生效时子进程以约定退出码终止
	cmd := exec.Command(os.Args[0], "-test.run=^TestCrashPointAfterManifestFaultInjection$", "-test.count=1")
	cmd.Env = append(os.Environ(), faultTestChildEnv+"=1")
	out, err := cmd.CombinedOutput()
	exitErr, ok := err.(*exec.ExitError)
	if !ok {
		t.Fatalf("子进程应以注入退出码终止，实际 err=%v output=%s", err, out)
	}
	if code := exitErr.ExitCode(); code != faultExitCode {
		t.Fatalf("子进程退出码应为 %d，实际 %d（output=%s）", faultExitCode, code, out)
	}
}

// TestCrashPointAfterManifestHitsInSoftDeleteChain 落点定位：真实软删链（DeleteWithBackup
// 带所有权闭环）在 LIBSQ_TEST_FAULT=crash_after_manifest 下应于「清单提交后、软删 CAS 前」
// 以退出码 70 终止；父进程随后核验崩溃落点状态
func TestCrashPointAfterManifestHitsInSoftDeleteChain(t *testing.T) {
	if testing.Short() {
		t.Skip("文件 SQLite 依赖 CGO")
	}
	switch os.Getenv(faultTestChildEnv) {
	case "1":
		runLp2ChildFixture(t) // 子进程模式：真实软删链命中注入点——应终止进程不返回
		return
	case "":
		if err := os.Unsetenv(faultInjectEnvVar); err != nil {
			t.Fatalf("清理注入开关失败: %v", err)
		}
	default:
		t.Fatalf("未知子进程标记: %q", os.Getenv(faultTestChildEnv))
	}

	root := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestCrashPointAfterManifestHitsInSoftDeleteChain$", "-test.count=1")
	cmd.Env = append(os.Environ(),
		faultTestChildEnv+"=1",
		faultInjectEnvVar+"="+faultCrashAfterManifest,
		lp2ChildRootEnv+"="+root,
	)
	out, err := cmd.CombinedOutput()
	exitErr, ok := err.(*exec.ExitError)
	if !ok {
		t.Fatalf("软删链应命中注入点以注入退出码终止，实际 err=%v output=%s", err, out)
	}
	if code := exitErr.ExitCode(); code != faultExitCode {
		t.Fatalf("子进程退出码应为 %d，实际 %d（output=%s）", faultExitCode, code, out)
	}
	assertLp2CrashState(t, root)
}

// runLp2ChildFixture 子进程夹具：文件 SQLite + 真实仓储 + mock 移动 + 真实操作记录服务
// （与生产同构：软删带所有权闭环、确认集钉住备份）——对真实 DeleteWithBackup 链命中
// 注入点（崩溃于清单提交后、软删 CAS 前，不返回）
func runLp2ChildFixture(t *testing.T) {
	logger.Log = zap.NewNop().Sugar()
	root := os.Getenv(lp2ChildRootEnv)
	if root == "" {
		t.Fatalf("缺少夹具根目录")
	}
	dbPath := filepath.Join(root, "lp2.db")
	workDir := filepath.Join(root, "workdir")
	keepDir := filepath.Join(root, "keep")
	for _, dir := range []string{filepath.Join(workDir, "store", "work"), keepDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("建目录失败: %v", err)
		}
	}
	db, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{})
	if err != nil {
		t.Fatalf("打开文件库失败: %v", err)
	}
	if err := migration.AutoMigrate(db); err != nil {
		t.Fatalf("迁移测试库失败: %v", err)
	}
	repo := NewRepository(db)
	svc := NewService(repo, &mockFileMover{keepDir: keepDir, db: db}, func() string { return workDir })
	svc.mutationJournal = resourceMutation.NewJournalService(resourceMutation.NewJournalRepository(db), func() string { return workDir })

	relPath := "store/work/a.mp4"
	row := domain.NewPersistentStore()
	row.FilePath = sql.NullString{String: relPath, Valid: true}
	row.CompletedAt = 1
	if err := svc.repo.Create(context.Background(), row); err != nil {
		t.Fatalf("插入行失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(workDir, filepath.FromSlash(relPath)), []byte("victim"), 0o644); err != nil {
		t.Fatalf("造源文件失败: %v", err)
	}

	// 真实软删链：应命中 lp2 注入点（进程退出 70），不应返回
	if _, err := svc.DeleteWithBackup(context.Background(), row.GetID()); err != nil {
		t.Fatalf("软删链应在注入点终止进程，实际返回错误: %v", err)
	}
	t.Fatalf("注入点应已终止进程，不应执行到此处")
}

// assertLp2CrashState 父进程核验子进程崩溃落点：恰为「清单已提交、软删 CAS 未执行」——
// 行活（deleted_at=0、backup_id NULL）、操作记录 stage=placed 且确认集钉住备份、
// committed_at=0（CAS 未执行）、源文件已移入保管目录。该落点满足恢复自动收口三元
// （行活+文件已移+归属可确定）
func assertLp2CrashState(t *testing.T, root string) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(root, "lp2.db")), &gorm.Config{})
	if err != nil {
		t.Fatalf("重开文件库失败: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("取底层连接失败: %v", err)
	}
	defer sqlDB.Close() // 释放文件句柄（Windows 下 t.TempDir 清理需句柄已关）
	var rows []domain.PersistentStore
	if err := db.Find(&rows).Error; err != nil {
		t.Fatalf("查询 store 行失败: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("应恰有 1 条 store 行，实际 %d", len(rows))
	}
	if rows[0].DeletedAt != 0 || rows[0].BackupID.Valid {
		t.Fatalf("软删 CAS 不应已执行：deleted_at=%d backup_id=%+v", rows[0].DeletedAt, rows[0].BackupID)
	}
	var journals []domain.ResourceMutationJournal
	if err := db.Find(&journals).Error; err != nil {
		t.Fatalf("查询操作记录失败: %v", err)
	}
	if len(journals) != 1 {
		t.Fatalf("应恰有 1 条操作记录，实际 %d", len(journals))
	}
	j := journals[0]
	if j.Stage != string(domain.StageMutationPlaced) {
		t.Fatalf("操作记录应推进至 placed，实际 %q", j.Stage)
	}
	if j.CommittedAt != 0 {
		t.Fatalf("业务提交标记不应已写入（CAS 未执行）：committed_at=%d", j.CommittedAt)
	}
	if ids := jsonIDList(t, j.ConfirmedBackupIds); len(ids) != 1 || ids[0] <= 0 {
		t.Fatalf("placed 记录应已钉住备份确认集，实际 %q", j.ConfirmedBackupIds)
	}
	if ids := jsonIDList(t, j.VictimStoreIds); len(ids) != 1 || ids[0] != rows[0].GetID() {
		t.Fatalf("操作记录应钉住受害行身份（归属可确定），实际 %q 行 id=%d", j.VictimStoreIds, rows[0].GetID())
	}
	// 文件已移：源文件不在原位、保管目录恰有一份备份文件
	if _, err := os.Stat(filepath.Join(root, "workdir", "store", "work", "a.mp4")); !os.IsNotExist(err) {
		t.Fatalf("源文件应已移动出原位，err=%v", err)
	}
	entries, err := os.ReadDir(filepath.Join(root, "keep"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("保管目录应恰有 1 份备份文件: err=%v entries=%d", err, len(entries))
	}
}

// jsonIDList 解析 JSON 数组文本 ID 集（实体集合列格式）
func jsonIDList(t *testing.T, raw string) []int64 {
	t.Helper()
	var ids []int64
	if err := json.Unmarshal([]byte(raw), &ids); err != nil {
		t.Fatalf("解析 ID 集 %q 失败: %v", raw, err)
	}
	return ids
}
