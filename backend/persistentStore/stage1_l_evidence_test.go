package persistentStore

// TestStage1LRegressionConcurrentDeleteWithBackup —— 阶段2回归断言（联合治理方案阶段2，
// 前身=阶段1取证测试 TestStage1LEvidenceConcurrentDeleteWithBackup，按阶段1手记 §8.3 改造）。
// 目标：同源并发软删与备份落位在共享互斥（resourceMutation）接入后达到两态不变量——
// 同源移动仅消费一次（其余路受控失败：源文件已不存在）、唯一键错误签名零命中
// （UNIQUE constraint failed: backup…）、软删行 backup_id 指向存在的清单行、在册清单行
// 文件在盘、无悬空引用。场景D 保留为内核原语探测（MoveFileEx 无替换标志同源同目标
// 双成功的事实记录，互斥接入后该形态不再能到达落位层）。两态判定由外部运行环境变量
// 决定（=1 统一入口态走 database.Init+ActivateAccessRouter；=0/未设走原访问规则
// OpenTestDB），两态各以独立 go test 进程运行并留存原始输出。

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/library-squirrel/backend/backup"
	"github.com/library-squirrel/backend/base/logger"
	"github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/database"
	"github.com/library-squirrel/backend/migration"
	"github.com/library-squirrel/backend/resourceMutation"

	"go.uber.org/zap"
	"golang.org/x/sys/windows"
	"gorm.io/gorm"
)

// stage1LRouterOnce 统一入口态进程级引导一次（database.Init 为进程级 once，全测试共享入口库）
var (
	stage1LRouterOnce sync.Once
	stage1LRouterDB   *gorm.DB
	stage1LRouterErr  error
)

// openStage1LDB 按外部运行态打开库：LIBSQ_ACCESS_ROUTER=1 → database.Init + AutoMigrate +
// ActivateAccessRouter（统一入口态，进程内共享）；=0/未设 → migration.OpenTestDB（原访问规则态）。
// 由父测试调用一次，子场景共享同一库
func openStage1LDB(t *testing.T) *gorm.DB {
	t.Helper()
	if strings.ToLower(os.Getenv(database.EnvAccessRouter)) == "1" {
		if testing.Short() {
			t.Skip("统一入口态依赖 CGO SQLite")
		}
		stage1LRouterOnce.Do(func() {
			dbPath := filepath.Join(t.TempDir(), "stage1-l-evidence.db")
			if err := database.Init(dbPath); err != nil {
				stage1LRouterErr = fmt.Errorf("初始化统一入口底层库失败: %w", err)
				return
			}
			if err := migration.AutoMigrate(database.GetDB()); err != nil {
				stage1LRouterErr = fmt.Errorf("测试库迁移失败: %w", err)
				return
			}
			if err := database.ActivateAccessRouter(); err != nil {
				stage1LRouterErr = fmt.Errorf("激活统一访问代理失败: %w", err)
			}
			stage1LRouterDB = database.GetDB()
		})
		if stage1LRouterErr != nil {
			t.Fatalf("%v", stage1LRouterErr)
		}
		t.Cleanup(func() { _ = database.Close() })
		return stage1LRouterDB
	}
	db, err := migration.OpenTestDB()
	if err != nil {
		t.Skipf("环境无 CGO SQLite，跳过: %v", err)
	}
	return db
}

// stage1LFixture 单场景独立库根（t.TempDir）：真实 backup.Service 作为 FileMover，
// persistentStore.Service 走生产构造（NewService）
type stage1LFixture struct {
	db         *gorm.DB
	workDir    string
	svc        *Service
	backupSvc  *backup.Service
	psRepo     *PersistentStoreRepository
	backupRepo *backup.BackupRepository
}

func newStage1LFixture(t *testing.T, db *gorm.DB) *stage1LFixture {
	t.Helper()
	workDir := t.TempDir()
	backupRepo := backup.NewRepository(db)
	backupSvc := backup.NewService(backupRepo, func() string { return workDir })
	// 阶段2回归：backup 落位接入共享互斥（同源落位串行）——生产装配同款（app.go 注入
	// 进程内单例；本夹具按场景独立实例，隔离性等价）
	backupSvc.SetMutationLocker(resourceMutation.NewMutex())
	psRepo := NewRepository(db)
	return &stage1LFixture{
		db:         db,
		workDir:    workDir,
		svc:        NewService(psRepo, backupSvc, func() string { return workDir }),
		backupSvc:  backupSvc,
		psRepo:     psRepo,
		backupRepo: backupRepo,
	}
}

// stage1LNullString 非空字符串构造 sql.NullString
func stage1LNullString(s string) sql.NullString {
	return sql.NullString{String: s, Valid: true}
}

// seedVictimStore 播种一条已完成活行 store（真实文件在位），返回行 ID 与文件绝对路径
func (f *stage1LFixture) seedVictimStore(t *testing.T, content []byte, relPath string) (int64, string) {
	t.Helper()
	absPath := filepath.Join(f.workDir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(absPath), 0o755); err != nil {
		t.Fatalf("创建受害文件目录失败: %v", err)
	}
	if err := os.WriteFile(absPath, content, 0o644); err != nil {
		t.Fatalf("写入受害文件失败: %v", err)
	}
	row := entity.NewPersistentStore()
	row.FilePath = stage1LNullString(relPath)
	row.FileName = stage1LNullString(filepath.Base(relPath))
	row.FilenameExtension = stage1LNullString(filepath.Ext(relPath))
	row.CompletedAt = 1700000000000
	if err := f.psRepo.Create(context.Background(), row); err != nil {
		t.Fatalf("播种 store 行失败: %v", err)
	}
	return row.GetID(), absPath
}

// stage1LBarrierMover FileMover 屏障包装：委派前先经 rendezvous 汇合/等待放行——
// 用于把两路调用钉在「同源已读、移动/清单写入同窗」或「他路已收口、本路放行」的交错点
type stage1LBarrierMover struct {
	delegate   FileMover // 委派真实移动能力
	rendezvouz func()    // 非nil：进入委派前调用（屏障汇合/放行点）
}

// readJournalShared 以 FILE_SHARE_DELETE 共享模式读取账本文件（普通 os.ReadFile 的共享
// 模式不含 DELETE，会与并发账本改名的 MOVEFILE_REPLACE_EXISTING 撞 sharing violation）
func readJournalShared(path string) ([]byte, error) {
	path16, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(path16, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(h)
	var buf [2048]byte
	var read uint32
	if err := windows.ReadFile(h, buf[:], &read, nil); err != nil {
		return nil, err
	}
	return buf[:read], nil
}

func (m *stage1LBarrierMover) MoveToBackup(ctx context.Context, absFilePath string) (int64, error) {
	if m.rendezvouz != nil {
		m.rendezvouz()
	}
	return m.delegate.MoveToBackup(ctx, absFilePath)
}

// stage1LRendezvous 两路屏障：每路调用先报到，随后全部在开闸处同时放行
func stage1LRendezvous(readyWg *sync.WaitGroup, gateOnce *sync.Once, openGate chan struct{}) func() {
	return func() {
		readyWg.Done()
		gateOnce.Do(func() {
			readyWg.Wait()
			close(openGate)
		})
		<-openGate
	}
}

// snapshotStoreRow 输出 persistent_store 行快照（Unscoped 含已删行）
func snapshotStoreRow(t *testing.T, db *gorm.DB, id int64) {
	t.Helper()
	var row entity.PersistentStore
	if err := db.Unscoped().First(&row, id).Error; err != nil {
		t.Logf("[stage1-L][快照] store 行 id=%d 查询失败: %v", id, err)
		return
	}
	backupRef := "NULL"
	if row.BackupID.Valid {
		backupRef = fmt.Sprintf("%d", row.BackupID.Int64)
	}
	t.Logf("[stage1-L][快照] store 行 id=%d deleted_at=%d backup_id=%s file_path=%s",
		row.GetID(), row.DeletedAt, backupRef, row.FilePath.String)
}

// snapshotBackupRows 输出本库根的 backup 清单快照与逐行文件实测（存在性 + SHA256 + 大小）
func snapshotBackupRows(t *testing.T, f *stage1LFixture) {
	t.Helper()
	rows, err := f.backupRepo.ListAllInWorkDir(context.Background(), f.workDir)
	if err != nil {
		t.Logf("[stage1-L][快照] backup 清单查询失败: %v", err)
		return
	}
	if len(rows) == 0 {
		t.Logf("[stage1-L][快照] backup 清单（本库根）：0 行")
		return
	}
	for _, r := range rows {
		line := fmt.Sprintf("[stage1-L][快照] backup 行 id=%d file_path=%s", r.GetID(), r.FilePath.String)
		if r.FilePath.Valid && r.FilePath.String != "" {
			abs := filepath.Join(f.workDir, filepath.FromSlash(r.FilePath.String))
			if data, err := os.ReadFile(abs); err == nil {
				sum := sha256.Sum256(data)
				line += fmt.Sprintf(" 文件在盘 size=%d sha256=%s", len(data), hex.EncodeToString(sum[:]))
			} else {
				line += fmt.Sprintf(" 文件缺失 err=%v", err)
			}
		}
		t.Log(line)
	}
}

// snapshotSourceFile 输出源路径实测
func snapshotSourceFile(t *testing.T, absPath string) {
	t.Helper()
	data, err := os.ReadFile(absPath)
	if err == nil {
		sum := sha256.Sum256(data)
		t.Logf("[stage1-L][快照] 源路径在盘 size=%d sha256=%s path=%s", len(data), hex.EncodeToString(sum[:]), absPath)
		return
	}
	if os.IsNotExist(err) {
		t.Logf("[stage1-L][快照] 源路径已不存在 path=%s", absPath)
		return
	}
	t.Logf("[stage1-L][快照] 源路径读取失败 path=%s err=%v", absPath, err)
}

// snapshotBackupDirFiles 列出本库根 backup/ 目录在盘文件（终局文件面快照）
func snapshotBackupDirFiles(t *testing.T, f *stage1LFixture) {
	t.Helper()
	root := filepath.Join(f.workDir, "backup")
	var walk func(dir string)
	walk = func(dir string) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, e := range entries {
			p := filepath.Join(dir, e.Name())
			if e.IsDir() {
				walk(p)
				continue
			}
			if info, err := e.Info(); err == nil {
				t.Logf("[stage1-L][快照] backup 磁盘文件 size=%d path=%s", info.Size(), p)
			}
		}
	}
	walk(root)
}

// stage1LCallResult 单路调用结果
type stage1LCallResult struct {
	tag      string
	backupID int64
	err      error
}

// reportCallResults 统一记录各路调用结果，并标注是否出现备份清单唯一键错误签名
func reportCallResults(t *testing.T, results []stage1LCallResult) {
	t.Helper()
	for _, r := range results {
		if r.err == nil {
			t.Logf("[stage1-L][结果] %s 成功 backupId=%d", r.tag, r.backupID)
			continue
		}
		marker := ""
		if strings.Contains(r.err.Error(), "UNIQUE constraint failed: backup") {
			marker = " ←命中备份清单唯一键错误签名"
		}
		t.Logf("[stage1-L][结果] %s 失败 err=%v%s", r.tag, r.err, marker)
	}
}

// assertNoUniqueKeySignature 回归断言：唯一键错误签名零命中（阶段1取证缺陷的原始形态，
// 互斥接入后任何路都不应再出现）
func assertNoUniqueKeySignature(t *testing.T, results []stage1LCallResult) {
	t.Helper()
	for _, r := range results {
		if r.err != nil && strings.Contains(r.err.Error(), "UNIQUE constraint failed: backup") {
			t.Errorf("%s 命中唯一键错误签名（阶段1缺陷回归）: %v", r.tag, r.err)
		}
	}
}

// assertSingleConsumer 回归断言：同源并发软删仅一路真实消费（backupID>0 的成功恰一路）。
// 其余路允许两种受控终局：失败（源文件已被先路消费）或无备份幂等成功（行已被先路软删，
// 读取未命中返回 0）
func assertSingleConsumer(t *testing.T, results []stage1LCallResult) {
	t.Helper()
	consumers := 0
	for _, r := range results {
		if r.err == nil && r.backupID > 0 {
			consumers++
			continue
		}
		if r.err != nil && !strings.Contains(r.err.Error(), "源文件不存在") {
			t.Errorf("%s 的失败应为受控失败（源文件不存在），实际: %v", r.tag, r.err)
		}
	}
	if consumers != 1 {
		t.Errorf("同源并发应恰有一路真实消费（backupID>0），实际 %d 路", consumers)
	}
}

// checkStage1LInvariants 终局不变量核查（审计口径）：软删行 backup_id 指向存在的清单行；
// 本库根在册清单行文件在盘。违例记录为取证发现并返回 false（由调用方计入汇总判定）
func checkStage1LInvariants(t *testing.T, f *stage1LFixture, storeId int64) bool {
	t.Helper()
	ok := true
	if storeId > 0 {
		var row entity.PersistentStore
		if err := f.db.Unscoped().First(&row, storeId).Error; err != nil {
			t.Logf("[stage1-L][发现] store 行 id=%d 终局查询失败: %v", storeId, err)
			return false
		}
		if row.DeletedAt > 0 && row.BackupID.Valid && row.BackupID.Int64 > 0 {
			var bk entity.Backup
			if err := f.db.Unscoped().First(&bk, row.BackupID.Int64).Error; err != nil {
				t.Logf("[stage1-L][发现] 不变量破坏：软删行 backup_id=%d 指向不存在的清单行: %v", row.BackupID.Int64, err)
				ok = false
			} else if bk.FilePath.Valid && bk.FilePath.String != "" {
				abs := filepath.Join(f.workDir, filepath.FromSlash(bk.FilePath.String))
				if _, err := os.Stat(abs); err != nil {
					t.Logf("[stage1-L][发现] 不变量破坏：软删行引用的清单行 id=%d 保管文件缺失 path=%s（备份副本实际丢失）", bk.GetID(), bk.FilePath.String)
					ok = false
				}
			}
		}
	}
	rows, err := f.backupRepo.ListAllInWorkDir(context.Background(), f.workDir)
	if err != nil {
		t.Logf("[stage1-L][发现] 终局清单查询失败: %v", err)
		return false
	}
	for _, r := range rows {
		abs := filepath.Join(f.workDir, filepath.FromSlash(r.FilePath.String))
		if _, err := os.Stat(abs); err != nil {
			t.Logf("[stage1-L][发现] 不变量破坏：清单行 id=%d 保管文件缺失 path=%s err=%v", r.GetID(), r.FilePath.String, err)
			ok = false
		}
	}
	if ok {
		t.Logf("[stage1-L][裁决] 本轮不变量通过")
	}
	return ok
}

// waitBoth 收集两路结果（15s 死锁护栏）
func waitBoth(t *testing.T, chA, chB <-chan stage1LCallResult) []stage1LCallResult {
	t.Helper()
	collect := func(tag string) stage1LCallResult {
		select {
		case r := <-chA:
			return r
		case r := <-chB:
			return r
		case <-time.After(15 * time.Second):
			t.Fatalf("%s 15s 未收口（疑似死锁）", tag)
		}
		return stage1LCallResult{}
	}
	r1 := collect("第一路")
	r2 := collect("第二路")
	return []stage1LCallResult{r1, r2}
}

func TestStage1LRegressionConcurrentDeleteWithBackup(t *testing.T) {
	logger.Log = zap.NewNop().Sugar() // 测试进程无 logger.Init，置 nop 防账本推进失败分支日志调用 panic
	envVal := os.Getenv(database.EnvAccessRouter)
	if envVal == "" {
		envVal = "(未设=基线态)"
	}
	t.Logf("[stage1-L][态] LIBSQ_ACCESS_ROUTER=%s", envVal)
	db := openStage1LDB(t)

	// 场景A 落位层同源并发：两路直入真实 backup.Service.MoveToBackup 同一源文件，
	// 屏障钉住同窗进入——共享互斥接入后同源串行：仅一路真实消费，另一路受控失败
	t.Run("场景A_落位层同源并发移动与清单写入", func(t *testing.T) {
		f := newStage1LFixture(t, db)
		content := []byte("stage1-l-placement-victim")
		_, srcAbs := f.seedVictimStore(t, content, "store/work/stage1l/a/victim.jpg")

		var readyWg sync.WaitGroup
		var gateOnce sync.Once
		openGate := make(chan struct{})
		readyWg.Add(2)
		barrier := stage1LRendezvous(&readyWg, &gateOnce, openGate)

		chA := make(chan stage1LCallResult, 1)
		chB := make(chan stage1LCallResult, 1)
		run := func(tag string, ch chan<- stage1LCallResult) {
			barrier()
			backupID, err := f.backupSvc.MoveToBackup(context.Background(), srcAbs)
			ch <- stage1LCallResult{tag: tag, backupID: backupID, err: err}
		}
		go run("A-1", chA)
		go run("A-2", chB)
		results := waitBoth(t, chA, chB)
		reportCallResults(t, results)
		assertSingleConsumer(t, results)
		assertNoUniqueKeySignature(t, results)
		snapshotSourceFile(t, srcAbs)
		snapshotBackupRows(t, f)
		snapshotBackupDirFiles(t, f)
		if !checkStage1LInvariants(t, f, 0) {
			t.Errorf("场景A 终局不变量违例（见上方[发现]记录）")
		}
	})

	// 场景B 业务链入口屏障并发软删（多轮迭代采样交错分布）：两路 DeleteWithBackup 同窗进入
	// MoveToBackup + 各自收口 SoftDeleteWithBackup。共享互斥接入后同源串行：逐轮裁决
	// 单一消费者与受控失败，唯一键错误签名零命中、终局不变量通过；竞速期间轮询恢复账本
	// 目录记录相位时间线（place_pending → published → record_committed），供微观交错定位
	t.Run("场景B_业务链入口屏障并发软删", func(t *testing.T) {
		const rounds = 10
		invariantViolations := 0
		for i := 1; i <= rounds; i++ {
			f := newStage1LFixture(t, db)
			content := []byte(fmt.Sprintf("stage1-l-chain-victim-%02d", i))
			relPath := fmt.Sprintf("store/work/stage1l/b%02d/victim.jpg", i)
			storeId, srcAbs := f.seedVictimStore(t, content, relPath)

			// 恢复账本轮询观察器：竞速期间每 2ms 扫描 recovery/ 下账本，相位变化即记录。
			// 读取经 FILE_SHARE_DELETE 共享打开，避免与 writeJournal 的改名落位互相干扰
			stopWatch := make(chan struct{})
			watchDone := make(chan struct{})
			seen := make(map[string]string)
			var seenMu sync.Mutex
			go func() {
				defer close(watchDone)
				recDir := filepath.Join(f.workDir, "backup", "recovery")
				for {
					select {
					case <-stopWatch:
						return
					default:
					}
					entries, err := os.ReadDir(recDir)
					if err == nil {
						for _, e := range entries {
							name := e.Name()
							if e.IsDir() || !strings.HasSuffix(name, ".json") || strings.HasPrefix(name, ".") {
								continue
							}
							data, err := readJournalShared(filepath.Join(recDir, name))
							if err != nil {
								continue
							}
							var probe struct {
								OpID  string `json:"opId"`
								Phase string `json:"phase"`
							}
							if json.Unmarshal(data, &probe) != nil {
								continue
							}
							seenMu.Lock()
							key := probe.OpID
							prev, ok := seen[key]
							if !ok || prev != probe.Phase {
								seen[key] = probe.Phase
								t.Logf("[stage1-L][账本] opId=%s phase=%s（%s）", probe.OpID, probe.Phase, name)
							}
							seenMu.Unlock()
						}
					}
					time.Sleep(2 * time.Millisecond)
				}
			}()

			var readyWg sync.WaitGroup
			var gateOnce sync.Once
			openGate := make(chan struct{})
			readyWg.Add(2)
			barrier := stage1LRendezvous(&readyWg, &gateOnce, openGate)

			mover := &stage1LBarrierMover{delegate: f.backupSvc, rendezvouz: barrier}
			chained := NewService(f.psRepo, mover, func() string { return f.workDir })

			chA := make(chan stage1LCallResult, 1)
			chB := make(chan stage1LCallResult, 1)
			run := func(tag string, ch chan<- stage1LCallResult) {
				backupID, err := chained.DeleteWithBackup(context.Background(), storeId)
				ch <- stage1LCallResult{tag: tag, backupID: backupID, err: err}
			}
			go run(fmt.Sprintf("B%02d-1", i), chA)
			go run(fmt.Sprintf("B%02d-2", i), chB)
			results := waitBoth(t, chA, chB)
			close(stopWatch)
			<-watchDone
			t.Logf("[stage1-L][轮次] 第 %02d 轮结果：", i)
			reportCallResults(t, results)
			assertSingleConsumer(t, results)
			assertNoUniqueKeySignature(t, results)
			snapshotSourceFile(t, srcAbs)
			snapshotStoreRow(t, f.db, storeId)
			snapshotBackupRows(t, f)
			if !checkStage1LInvariants(t, f, storeId) {
				invariantViolations++
			}
		}
		t.Logf("[stage1-L][汇总] 场景B 共 %d 轮：不变量违例 %d 轮", rounds, invariantViolations)
		if invariantViolations > 0 {
			t.Errorf("场景B 终局不变量违例 %d 轮（备份引用一致性破坏，见逐轮[发现]记录）", invariantViolations)
		}
	})

	// 场景C 移动完成后软删写库窗口：C-1 先走完整 DeleteWithBackup（移动+清单+软删）；
	// C-2 已完成行读取与源存在性检查，其 MoveToBackup 被 hold 至 C-1 全链返回后放行——
	// 钉住「文件已被他路消费、本路源文件不存在/软删更新零行」的窗口
	t.Run("场景C_移动完成后软删写库窗口", func(t *testing.T) {
		f := newStage1LFixture(t, db)
		content := []byte("stage1-l-cas-victim")
		storeId, srcAbs := f.seedVictimStore(t, content, "store/work/stage1l/c/victim.jpg")

		release := make(chan struct{})
		moverC2 := &stage1LBarrierMover{
			delegate: f.backupSvc,
			rendezvouz: func() {
				<-release
			},
		}
		chainedC2 := NewService(f.psRepo, moverC2, func() string { return f.workDir })

		chC1 := make(chan stage1LCallResult, 1)
		chC2 := make(chan stage1LCallResult, 1)
		go func() {
			backupID, err := f.svc.DeleteWithBackup(context.Background(), storeId)
			chC1 <- stage1LCallResult{tag: "C-1", backupID: backupID, err: err}
			close(release) // C-1 全链收口后放行 C-2
		}()
		go func() {
			backupID, err := chainedC2.DeleteWithBackup(context.Background(), storeId)
			chC2 <- stage1LCallResult{tag: "C-2", backupID: backupID, err: err}
		}()
		results := waitBoth(t, chC1, chC2)
		reportCallResults(t, results)
		assertNoUniqueKeySignature(t, results)
		snapshotSourceFile(t, srcAbs)
		snapshotStoreRow(t, f.db, storeId)
		snapshotBackupRows(t, f)
		if !checkStage1LInvariants(t, f, storeId) {
			t.Errorf("场景C 终局不变量违例（见上方[发现]记录）")
		}
	})

	// 场景D 移动原语双成功探测（事实记录保留）：裸 MoveFileEx（不带替换标志，与
	// moveNoReplace 同参）对同一源+目标的屏障并发——该内核形态即阶段1取证的微观成因；
	// 共享互斥接入后同源落位串行，此形态不再能到达落位层。本场景只记录原语行为，不做断言
	t.Run("场景D_移动原语双成功探测", func(t *testing.T) {
		if testing.Short() {
			t.Skip("依赖 CGO")
		}
		dir := t.TempDir()
		src := filepath.Join(dir, "probe-src.jpg")
		tgt := filepath.Join(dir, "probe-tgt.jpg")
		if err := os.WriteFile(src, []byte("stage1-l-move-probe"), 0o644); err != nil {
			t.Fatalf("写探测源文件失败: %v", err)
		}
		type probeResult struct {
			tag   string
			errno uint32
			desc  string
		}
		out := make(chan probeResult, 2)
		var readyWg sync.WaitGroup
		var gateOnce sync.Once
		openGate := make(chan struct{})
		readyWg.Add(2)
		barrier := stage1LRendezvous(&readyWg, &gateOnce, openGate)
		run := func(tag string) {
			go func() {
				barrier()
				from, err1 := windows.UTF16PtrFromString(src)
				to, err2 := windows.UTF16PtrFromString(tgt)
				if err1 != nil || err2 != nil {
					out <- probeResult{tag: tag, desc: fmt.Sprintf("路径转换失败 %v %v", err1, err2)}
					return
				}
				err := windows.MoveFileEx(from, to, windows.MOVEFILE_WRITE_THROUGH)
				r := probeResult{tag: tag}
				if err == nil {
					r.desc = "成功"
				} else {
					r.errno = uint32(err.(windows.Errno))
					r.desc = fmt.Sprintf("失败 errno=%d (%v)", uint32(err.(windows.Errno)), err)
				}
				out <- r
			}()
		}
		run("D-1")
		run("D-2")
		var rs []probeResult
		for n := 0; n < 2; n++ {
			select {
			case r := <-out:
				rs = append(rs, r)
			case <-time.After(10 * time.Second):
				t.Fatalf("场景D 10s 未收口")
			}
		}
		successCount := 0
		for _, r := range rs {
			t.Logf("[stage1-L][探测] %s %s", r.tag, r.desc)
			if r.desc == "成功" {
				successCount++
			}
		}
		t.Logf("[stage1-L][探测] 双成功判定：%d/2 路成功（源在盘=%v 目标在盘=%v）",
			successCount, func() bool { _, err := os.Stat(src); return err == nil }(),
			func() bool { _, err := os.Stat(tgt); return err == nil }())
	})
}
