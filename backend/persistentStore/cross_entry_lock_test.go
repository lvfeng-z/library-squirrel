package persistentStore

// 阶段5 交叉竞争定向测试（计划 §7.1「交叉业务入口」/§7.2「复原及清理交叉竞争」在软删漏斗层
// 的身份级验收）：同路径软删/废弃/置失效共享互斥串行（同源仅消费一次、幂等「本次未执行」）、
// 异键实际并行（屏障重叠锚）、持锁凭据入口与凭据漂移拒绝。互斥为真实 resourceMutation.Mutex
// （生产同款单例形态）；两态（LIBSQ_ACCESS_ROUTER=1 与未设）由阶段验证命令重复运行本文件
// 覆盖。

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	domain "github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/migration"
	"github.com/library-squirrel/backend/resourceMutation"

	"gorm.io/gorm"
)

// crossMover 移动备份替身（MoveToBackup 与持锁落位 SourceLockedMover 同构——互斥在位时
// 漏斗必经持锁入口，替身两侧行为一致）
type crossMover struct {
	keepDir string
	db      *gorm.DB
	nextId  int64
}

func (m *crossMover) moveToKeep(absFilePath string) (int64, error) {
	if err := os.Rename(absFilePath, filepath.Join(m.keepDir, filepath.Base(absFilePath))); err != nil {
		return 0, err
	}
	id := atomic.AddInt64(&m.nextId, 1)
	if m.db != nil {
		// 落真实备份清单行（persistent_store.backup_id 外键防线）
		if err := m.db.Exec("INSERT INTO backup (id, create_time, update_time) VALUES (?, 0, 0)", id).Error; err != nil {
			return 0, err
		}
	}
	return id, nil
}

func (m *crossMover) MoveToBackup(ctx context.Context, absFilePath string) (int64, error) {
	return m.moveToKeep(absFilePath)
}

func (m *crossMover) MoveToBackupSourceLocked(ctx context.Context, opID string, absFilePath string) (int64, error) {
	return m.moveToKeep(absFilePath)
}

// barrierMover 双源并行锚：MoveToBackup 与持锁落位都在屏障汇合（两个 goroutine 同时处于
// 移动窗口）后放行——异键并行的实际重叠证据（同键串行形态下屏障永不放行，测试超时兜底）
type barrierMover struct {
	mu        sync.Mutex
	entered   int
	overlaped chan struct{}
	once      sync.Once
	inner     *crossMover
}

func (m *barrierMover) MoveToBackup(ctx context.Context, absFilePath string) (int64, error) {
	m.mu.Lock()
	m.entered++
	if m.entered == 2 {
		m.once.Do(func() { close(m.overlaped) })
	}
	m.mu.Unlock()
	<-m.overlaped
	return m.inner.moveToKeep(absFilePath)
}

func (m *barrierMover) MoveToBackupSourceLocked(ctx context.Context, opID string, absFilePath string) (int64, error) {
	m.mu.Lock()
	m.entered++
	if m.entered == 2 {
		m.once.Do(func() { close(m.overlaped) })
	}
	m.mu.Unlock()
	<-m.overlaped
	return m.inner.moveToKeep(absFilePath)
}

// newCrossEntryTestService 内存库 + 真实仓储 + 真实互斥 + 注入 mover 的 Service
func newCrossEntryTestService(t *testing.T, mover FileMover) (*Service, *resourceMutation.Mutex, string, *gorm.DB) {
	t.Helper()
	if testing.Short() {
		t.Skip("内存 SQLite 依赖 CGO")
	}
	db, err := migration.OpenTestDB()
	if err != nil {
		t.Skipf("环境无 CGO SQLite，跳过: %v", err)
	}
	if err := db.AutoMigrate(&domain.PersistentStore{}); err != nil {
		t.Fatalf("迁移测试实体失败: %v", err)
	}
	workDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workDir, "store/work"), 0o755); err != nil {
		t.Fatalf("建 store 目录失败: %v", err)
	}
	muts := resourceMutation.NewMutex()
	if mover != nil {
	} else {
		mover = &crossMover{keepDir: t.TempDir(), db: db}
	}
	svc := NewService(NewRepository(db), mover, func() string { return workDir })
	svc.SetMutationLocker(muts)
	return svc, muts, workDir, db
}

// seedCrossSourceFile 预置活行 + 磁盘源文件，返回行 ID
func seedCrossSourceFile(t *testing.T, svc *Service, workDir, relPath, content string) int64 {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(filepath.Join(workDir, filepath.FromSlash(relPath))), 0o755); err != nil {
		t.Fatalf("建目录失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(workDir, filepath.FromSlash(relPath)), []byte(content), 0o644); err != nil {
		t.Fatalf("造源文件失败: %v", err)
	}
	return insertStoreRow(t, svc, relPath).GetID()
}

// TestCrossEntrySamePathSoftDeleteSerializes 同路径并发软删（下载提交窗/作品软删/回收站置换
// 等入口在漏斗层的同一身份竞争）：恰一次真实搬移与备份，其余幂等「本次未执行」（0,nil）；
// 终局行软删、backup_id 指向备份，源文件已离位；互斥无泄漏持有
func TestCrossEntrySamePathSoftDeleteSerializes(t *testing.T) {
	svc, muts, workDir, _ := newCrossEntryTestService(t, nil)
	ctx := context.Background()
	const rel = "store/work/cross/a.mp4"
	rowId := seedCrossSourceFile(t, svc, workDir, rel, "cross")

	const racers = 4
	results := make([]int64, racers)
	errs := make([]error, racers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range racers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			results[idx], errs[idx] = svc.DeleteWithBackup(ctx, rowId)
		}(i)
	}
	close(start)
	wg.Wait()

	realMoves, noOps := 0, 0
	for i := range racers {
		if errs[i] != nil {
			t.Fatalf("并发软删方 %d 失败: %v", i, errs[i])
		}
		if results[i] > 0 {
			realMoves++
		} else {
			noOps++
		}
	}
	if realMoves != 1 || noOps != racers-1 {
		t.Fatalf("同源应恰一次真实软删（其余幂等未执行），实际 moves=%d noOps=%d", realMoves, noOps)
	}
	got := getRowById(t, svc, rowId)
	if got.DeletedAt == 0 || !got.BackupID.Valid {
		t.Fatalf("终局行应软删且 backup_id 指向备份: deleted=%d backup=%+v", got.DeletedAt, got.BackupID)
	}
	if _, err := os.Stat(filepath.Join(workDir, filepath.FromSlash(rel))); !os.IsNotExist(err) {
		t.Fatalf("源文件应已离位")
	}
	// 互斥已归还：任一键可即时取得（无泄漏持有）
	if g, ok := muts.TryAcquire(resourceMutation.FileLockKey(workDir, rel)); !ok {
		t.Fatal("软删完成后同路径互斥应可即时取得（无泄漏持有）")
	} else {
		g.Release()
	}
}

// TestCrossEntryDiffKeysRunParallel 异键并行（计划 §7.2「无退化」：不同实际文件可并行移动）：
// 两路径并发软删在移动窗口屏障汇合（重叠锚），双双成功
func TestCrossEntryDiffKeysRunParallel(t *testing.T) {
	mover := &barrierMover{overlaped: make(chan struct{}), inner: &crossMover{keepDir: t.TempDir(), db: nil}}
	svc, _, workDir, db := newCrossEntryTestService(t, mover)
	mover.inner.db = db
	ctx := context.Background()
	ids := []int64{
		seedCrossSourceFile(t, svc, workDir, "store/work/par/a.mp4", "a"),
		seedCrossSourceFile(t, svc, workDir, "store/work/par/b.mp4", "b"),
	}

	done := make(chan error, 2)
	for _, id := range ids {
		go func(sid int64) {
			_, err := svc.DeleteWithBackup(ctx, sid)
			done <- err
		}(id)
	}
	for range ids {
		if err := <-done; err != nil {
			t.Fatalf("异键并行软删失败: %v", err)
		}
	}
	if mover.entered != 2 {
		t.Fatalf("两路移动应并行进入，实际 entered=%d", mover.entered)
	}
}

// TestCrossEntrySourceLockedCredentialDrift 持锁凭据入口（阶段5 锁凭据传递面）：凭据路径与
// 行路径漂移显式拒绝（不静默无保护软删）；行已删后持锁凭据幂等「本次未执行」
func TestCrossEntrySourceLockedCredentialDrift(t *testing.T) {
	svc, _, workDir, _ := newCrossEntryTestService(t, nil)
	ctx := context.Background()
	const rel = "store/work/drift/a.mp4"
	rowId := seedCrossSourceFile(t, svc, workDir, rel, "d")

	if _, err := svc.DeleteWithBackupSourceLocked(ctx, rowId, "store/work/drift/other.mp4"); err == nil {
		t.Fatal("凭据与行路径漂移应显式拒绝")
	}
	if got := getRowById(t, svc, rowId); got.DeletedAt != 0 {
		t.Fatal("漂移拒绝不应触碰行")
	}
	if _, err := svc.DeleteWithBackup(ctx, rowId); err != nil {
		t.Fatalf("软删失败: %v", err)
	}
	backupId, err := svc.DeleteWithBackupSourceLocked(ctx, rowId, rel)
	if err != nil || backupId != 0 {
		t.Fatalf("已删行持锁凭据应幂等返回本次未执行: backupId=%d err=%v", backupId, err)
	}
}

// TestCrossEntryDiscardAndMarkInvalidIdempotent 共享入口互斥幂等（阶段3 遗留闭合）：废弃软删
// 与置失效对已处置行幂等返回；互斥无泄漏
func TestCrossEntryDiscardAndMarkInvalidIdempotent(t *testing.T) {
	svc, muts, workDir, _ := newCrossEntryTestService(t, nil)
	ctx := context.Background()
	const rel = "store/work/idem/p.mp4"
	rowId := seedCrossSourceFile(t, svc, workDir, rel, "p")

	// 废弃软删（未完成行分支入口）：行软删、文件已删
	if err := svc.SoftDeleteAndDiscardFile(ctx, rowId); err != nil {
		t.Fatalf("废弃软删失败: %v", err)
	}
	if got := getRowById(t, svc, rowId); got.DeletedAt == 0 {
		t.Fatal("废弃软删后行应已删")
	}
	if err := svc.SoftDeleteAndDiscardFileSourceLocked(ctx, rowId, rel); err != nil {
		t.Fatalf("已删行持锁废弃应幂等: %v", err)
	}
	// 置失效对已删行幂等
	if err := svc.MarkInvalid(ctx, rowId); err != nil {
		t.Fatalf("置失效应幂等: %v", err)
	}
	// 互斥归还
	if g, ok := muts.TryAcquire(resourceMutation.FileLockKey(workDir, rel)); !ok {
		t.Fatal("入口完成后同路径互斥应可即时取得")
	} else {
		g.Release()
	}
}
