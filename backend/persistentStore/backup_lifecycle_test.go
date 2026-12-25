package persistentStore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/library-squirrel/backend/backup"
	"github.com/library-squirrel/backend/base/logger"
	domain "github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/database"
	"github.com/library-squirrel/backend/migration"
	"github.com/library-squirrel/backend/resourceMutation"

	"go.uber.org/zap"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// mockFileMover FileMover 测试替身：把源文件移到临时保管目录并返回递增清单行 ID；
// failNext=true 时下一次调用报错（模拟移动失败，验证软删不被触发）
type mockFileMover struct {
	failNext bool
	nextId   int64
	keepDir  string
	db       *gorm.DB
}

func (m *mockFileMover) MoveToBackup(ctx context.Context, absFilePath string) (int64, error) {
	if m.failNext {
		return 0, fmt.Errorf("模拟移动失败")
	}
	m.nextId++
	if err := os.Rename(absFilePath, filepath.Join(m.keepDir, fmt.Sprintf("keep_%d", m.nextId))); err != nil {
		return 0, err
	}
	// 落真实备份清单行（persistent_store.backup_id 外键防线——返回的引用须指向存在行）
	if err := m.db.Exec("INSERT INTO backup (id, create_time, update_time) VALUES (?, 0, 0)", m.nextId).Error; err != nil {
		return 0, err
	}
	return m.nextId, nil
}

// newLifecycleTestService 内存库 + 真实仓储 + mock FileMover 的 Service
func newLifecycleTestService(t *testing.T) (*Service, string) {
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
	repo := NewRepository(db)
	svc := NewService(repo, &mockFileMover{keepDir: t.TempDir(), db: db}, func() string { return workDir })
	return svc, workDir
}

func insertStoreRow(t *testing.T, svc *Service, relPath string) *domain.PersistentStore {
	t.Helper()
	row := domain.NewPersistentStore()
	row.FilePath = sql.NullString{String: relPath, Valid: true}
	row.CompletedAt = 1
	if err := svc.repo.Create(context.Background(), row); err != nil {
		t.Fatalf("插入行失败: %v", err)
	}
	return row
}

func getRowById(t *testing.T, svc *Service, id int64) *domain.PersistentStore {
	t.Helper()
	rows, err := svc.repo.List(context.Background(), &database.QueryOption{
		Conditions:     []clause.Expression{clause.Eq{Column: "id", Value: id}},
		IncludeDeleted: true,
	})
	if err != nil || len(rows) != 1 {
		t.Fatalf("查询行 %d 失败: %v, rows=%d", id, err, len(rows))
	}
	return rows[0]
}

// TestDeleteWithBackupLifecycle 同生共死不变量：移动成功 → 行软删且 backup_id 写入；
// 移动失败 → 返回错误且行保持活行（不软删不写列）；复原 → 双列同清
func TestDeleteWithBackupLifecycle(t *testing.T) {
	svc, workDir := newLifecycleTestService(t)
	ctx := context.Background()
	row := insertStoreRow(t, svc, "store/work/a.mp4")
	if err := os.WriteFile(filepath.Join(workDir, "store/work/a.mp4"), []byte("x"), 0o644); err != nil {
		t.Fatalf("造源文件失败: %v", err)
	}

	// 移动失败：中断且行保持活行
	svc.fileMover.(*mockFileMover).failNext = true
	if _, err := svc.DeleteWithBackup(ctx, row.GetID()); err == nil {
		t.Fatalf("移动失败时期望返回错误")
	}
	if got := getRowById(t, svc, row.GetID()); got.DeletedAt > 0 || got.BackupID.Valid {
		t.Fatalf("移动失败后行须保持活行（deleted_at=0, backup_id=NULL），实际 deleted_at=%d backup_id=%+v", got.DeletedAt, got.BackupID)
	}

	// 移动成功：行软删且 backup_id 写入（同生共死）
	svc.fileMover.(*mockFileMover).failNext = false
	backupId, err := svc.DeleteWithBackup(ctx, row.GetID())
	if err != nil || backupId <= 0 {
		t.Fatalf("DeleteWithBackup 成功路径失败: %v, backupId=%d", err, backupId)
	}
	if got := getRowById(t, svc, row.GetID()); got.DeletedAt == 0 || !got.BackupID.Valid || got.BackupID.Int64 != backupId {
		t.Fatalf("成功后行须 deleted_at>0 且 backup_id=%d，实际 deleted_at=%d backup_id=%+v", backupId, got.DeletedAt, got.BackupID)
	}

	// 复原：双列同清（deleted_at=0 且 backup_id=NULL）
	if err := svc.repo.RestoreByIds(ctx, []int64{row.GetID()}); err != nil {
		t.Fatalf("复原失败: %v", err)
	}
	if got := getRowById(t, svc, row.GetID()); got.DeletedAt != 0 || got.BackupID.Valid {
		t.Fatalf("复原后须双列同清，实际 deleted_at=%d backup_id=%+v", got.DeletedAt, got.BackupID)
	}
}

// TestResolveFileStateGenerationOrder /store/ 状态路由代次：活行优先返回活行引用；
// 全删时取最新删代（deleted_at DESC）
func TestResolveFileStateGenerationOrder(t *testing.T) {
	svc, _ := newLifecycleTestService(t)
	ctx := context.Background()
	const relPath = "store/work/gen.mp4"

	// 逐代「插入→软删」构造两死一活（部分唯一索引约束活行路径唯一，多活行同路径不可直插）。
	// 死代引用的备份清单行须真实存在（persistent_store.backup_id 外键防线）
	if err := svc.repo.(*PersistentStoreRepository).GORM().Exec("INSERT INTO backup (id, create_time, update_time) VALUES (101, 0, 0), (102, 0, 0)").Error; err != nil {
		t.Fatalf("建备份种子失败: %v", err)
	}
	oldRow := insertStoreRow(t, svc, relPath)
	if err := svc.repo.SoftDeleteWithBackup(ctx, oldRow.GetID(), 101); err != nil {
		t.Fatalf("软删旧行失败: %v", err)
	}
	time.Sleep(2 * time.Millisecond) // 相邻软删垫 2ms：同毫秒死代令 deleted_at DESC 排序不稳
	newRow := insertStoreRow(t, svc, relPath)
	if err := svc.repo.SoftDeleteWithBackup(ctx, newRow.GetID(), 102); err != nil {
		t.Fatalf("软删新行失败: %v", err)
	}
	liveRow := insertStoreRow(t, svc, relPath)

	// 活行存在：活行优先（backup_id=0，活行不持有备份引用）
	completed, deleted, backupId := svc.ResolveFileState(ctx, relPath)
	if completed != true || deleted != false || backupId != 0 {
		t.Fatalf("有活行时期望 (true,false,0)，实际 (%v,%v,%d)", completed, deleted, backupId)
	}

	// 活行消失：取最新删代（deleted_at 更大的行，backup_id=102）
	if err := svc.repo.DeleteUnscoped(ctx, liveRow.GetID()); err != nil {
		t.Fatalf("物理删活行失败: %v", err)
	}
	completed, deleted, backupId = svc.ResolveFileState(ctx, relPath)
	if completed != true || deleted != true || backupId != 102 {
		t.Fatalf("全删行时期望最新删代 (true,true,102)，实际 (%v,%v,%d)", completed, deleted, backupId)
	}
}

// ========== 阶段3：软删所有权闭环定点测试（真实 backup 能力 + 互斥 + 操作记录 + 事务） ==========

// hookMover 真实 backup.Service 的钩子包装（实现 FileMover + SourceLockedMover + BackupClaimer）：
// afterMove 在委派返回后运行（构造「移动完成而软删未完成」的窗口），failNext 模拟移动失败
type hookMover struct {
	delegate  *backup.Service
	failNext  bool
	afterMove func(backupID int64)
}

func (m *hookMover) MoveToBackup(ctx context.Context, absFilePath string) (int64, error) {
	return m.delegate.MoveToBackup(ctx, absFilePath)
}

func (m *hookMover) MoveToBackupSourceLocked(ctx context.Context, opID string, absFilePath string) (int64, error) {
	if m.failNext {
		return 0, fmt.Errorf("模拟移动失败")
	}
	id, err := m.delegate.MoveToBackupSourceLocked(ctx, opID, absFilePath)
	if err != nil {
		return 0, err
	}
	if m.afterMove != nil {
		m.afterMove(id)
	}
	return id, nil
}

func (m *hookMover) ClaimBackupByOperation(ctx context.Context, opID string) (int64, error) {
	return m.delegate.ClaimBackupByOperation(ctx, opID)
}

func (m *hookMover) RestoreBackupByIdIfTargetFree(ctx context.Context, id int64, targetAbs string) (bool, error) {
	return m.delegate.RestoreBackupByIdIfTargetFree(ctx, id, targetAbs)
}

func (m *hookMover) DeleteBackup(ctx context.Context, id int64) error {
	return m.delegate.DeleteBackup(ctx, id)
}

// journaledTransactor 与生产 dbTransactorAdapter 同构的事务执行器
type journaledTransactor struct {
	db *gorm.DB
}

func (a *journaledTransactor) ExecInTransaction(ctx context.Context, fn func(ctx context.Context) error) error {
	return database.WithTransactionContext(ctx, a.db, func(tx *gorm.DB) error {
		return fn(context.WithValue(ctx, database.TxKey, tx))
	})
}

// failingTransactor 事务执行失败替身（模拟业务事务开启失败——软删 CAS 与提交标记都不执行）
type failingTransactor struct {
	err error
}

func (a *failingTransactor) ExecInTransaction(ctx context.Context, fn func(ctx context.Context) error) error {
	return a.err
}

// newJournaledFixture 真实装配夹具：完整迁移内存库 + 独立库根 + 互斥/事务/操作记录全注入
type journaledFixture struct {
	svc         *Service
	psRepo      *PersistentStoreRepository
	backupSvc   *backup.Service
	journal     *resourceMutation.JournalService
	journalRepo *resourceMutation.JournalRepository
	backupRepo  *backup.BackupRepository
	mover       *hookMover
	db          *gorm.DB
	workDir     string
}

func newJournaledFixture(t *testing.T) *journaledFixture {
	t.Helper()
	if testing.Short() {
		t.Skip("内存 SQLite 依赖 CGO")
	}
	logger.Log = zap.NewNop().Sugar()
	db, err := migration.OpenTestDB()
	if err != nil {
		t.Skipf("环境无 CGO SQLite，跳过: %v", err)
	}
	workDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workDir, "store", "work"), 0o755); err != nil {
		t.Fatalf("建 store 目录失败: %v", err)
	}
	backupRepo := backup.NewRepository(db)
	backupSvc := backup.NewService(backupRepo, func() string { return workDir })
	backupSvc.SetMutationLocker(resourceMutation.NewMutex())
	psRepo := NewRepository(db)
	mover := &hookMover{delegate: backupSvc}
	svc := NewService(psRepo, mover, func() string { return workDir })
	svc.SetMutationLocker(resourceMutation.NewMutex())
	svc.SetTransactor(&journaledTransactor{db: db})
	journalRepo := resourceMutation.NewJournalRepository(db)
	journalSvc := resourceMutation.NewJournalService(journalRepo, func() string { return workDir })
	journalSvc.SetBackupClaims(backupSvc)
	journalSvc.SetStoreRows(svc)
	svc.SetMutationJournal(journalSvc)
	return &journaledFixture{
		svc:         svc,
		psRepo:      psRepo,
		backupSvc:   backupSvc,
		journal:     journalSvc,
		journalRepo: journalRepo,
		backupRepo:  backupRepo,
		mover:       mover,
		db:          db,
		workDir:     workDir,
	}
}

// seedJournaledStore 播种一条已完成活行 store（内容文件真实在位）
func seedJournaledStore(t *testing.T, f *journaledFixture, relPath, content string) (int64, string) {
	t.Helper()
	absPath := filepath.Join(f.workDir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(absPath), 0o755); err != nil {
		t.Fatalf("创建受害文件目录失败: %v", err)
	}
	if err := os.WriteFile(absPath, []byte(content), 0o644); err != nil {
		t.Fatalf("写入受害文件失败: %v", err)
	}
	row := domain.NewPersistentStore()
	row.FilePath = sql.NullString{String: relPath, Valid: true}
	row.CompletedAt = 1
	if err := f.psRepo.Create(context.Background(), row); err != nil {
		t.Fatalf("播种 store 行失败: %v", err)
	}
	return row.GetID(), absPath
}

// allJournalRows 全量列出操作记录行
func allJournalRows(t *testing.T, f *journaledFixture) []*domain.ResourceMutationJournal {
	t.Helper()
	rows, err := f.journalRepo.List(context.Background(), &database.QueryOption{})
	if err != nil {
		t.Fatalf("查询操作记录失败: %v", err)
	}
	return rows
}

// manifestByID 按 ID 取清单行（不存在返回 nil）
func manifestByID(t *testing.T, f *journaledFixture, id int64) *domain.Backup {
	t.Helper()
	row, err := f.backupRepo.GetById(context.Background(), id)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		t.Fatalf("查询备份清单行失败: %v", err)
	}
	return row
}

// TestDeleteWithBackupJournaledLifecycle 所有权闭环主路径：登记 → 移动 → CAS+提交标记
// 同事务 → committed；已删行重复调用幂等返回「本次未执行」且不产生新记录
func TestDeleteWithBackupJournaledLifecycle(t *testing.T) {
	f := newJournaledFixture(t)
	ctx := context.Background()
	storeID, absPath := seedJournaledStore(t, f, "store/work/j.mp4", "journaled")

	backupID, err := f.svc.DeleteWithBackup(ctx, storeID)
	if err != nil || backupID <= 0 {
		t.Fatalf("闭环软删失败: backupId=%d err=%v", backupID, err)
	}
	if got := getRowById(t, f.svc, storeID); got.DeletedAt == 0 || !got.BackupID.Valid || got.BackupID.Int64 != backupID {
		t.Fatalf("行应软删且引用写入: deleted_at=%d backup_id=%+v", got.DeletedAt, got.BackupID)
	}
	if _, err := os.Stat(absPath); !os.IsNotExist(err) {
		t.Fatalf("源文件应已移出: stat err=%v", err)
	}
	if present, err := f.backupSvc.BackupFilePresentById(ctx, backupID); err != nil || !present {
		t.Fatalf("备份文件应在位: present=%v err=%v", present, err)
	}
	rows := allJournalRows(t, f)
	if len(rows) != 1 {
		t.Fatalf("应恰一条操作记录: %d", len(rows))
	}
	if rows[0].Stage != string(domain.StageMutationCommitted) || rows[0].CommittedAt <= 0 {
		t.Fatalf("记录应 committed 且带提交标记: stage=%s committed_at=%d", rows[0].Stage, rows[0].CommittedAt)
	}
	if confirmed := rows[0].ConfirmedBackupIds; !containsJSONID(confirmed, backupID) {
		t.Fatalf("确认集应含清单行 %d: %s", backupID, confirmed)
	}

	// 已删行重复调用：幂等「本次未执行」，不产生新清单行/记录
	again, err := f.svc.DeleteWithBackup(ctx, storeID)
	if err != nil || again != 0 {
		t.Fatalf("已删行幂等应返回 (0,nil): backupId=%d err=%v", again, err)
	}
	if len(allJournalRows(t, f)) != 1 {
		t.Fatalf("重复调用不得新增操作记录")
	}
}

// containsJSONID 判断 JSON ID 数组文本是否含指定 ID
func containsJSONID(s string, id int64) bool {
	var ids []int64
	if err := json.Unmarshal([]byte(s), &ids); err != nil {
		return false
	}
	for _, v := range ids {
		if v == id {
			return true
		}
	}
	return false
}

// TestCompleteSoftDeleteForRecoveryGuard 恢复自动收口 CAS 路径守卫（修订 R1）：行活+路径
// 一致才写（软删+引用+提交标记同事务）；已删行重入与路径漂移守卫拒绝（未写入，调用方
// 保全待决）；备份引用须真实存在（外键防线——经真实移动产出清单行）
func TestCompleteSoftDeleteForRecoveryGuard(t *testing.T) {
	f := newJournaledFixture(t)
	ctx := context.Background()
	// 真实移动产出合法清单行 ID（persistent_store.backup_id 外键防线）
	donorID, donorAbs := seedJournaledStore(t, f, "store/work/donor.mp4", "donor")
	backupID, err := f.svc.DeleteWithBackup(ctx, donorID)
	if err != nil || backupID <= 0 {
		t.Fatalf("产出真实清单行失败: backupId=%d err=%v", backupID, err)
	}
	_ = donorAbs
	storeID, _ := seedJournaledStore(t, f, "store/work/guard.mp4", "guard")
	// 登记操作记录（真实链路形态：原操作移动前已登记，恢复按同一 opID 收口）
	if err := f.journal.BeginStoreSoftDelete(ctx, "op-guard", f.workDir, storeID, "store/work/guard.mp4"); err != nil {
		t.Fatalf("登记操作记录失败: %v", err)
	}

	// 活行+路径一致：写入成功（软删+引用+提交标记同事务）
	ok, err := f.svc.CompleteSoftDeleteForRecovery(ctx, "op-guard", storeID, "store/work/guard.mp4", backupID)
	if err != nil || !ok {
		t.Fatalf("恢复软删应写入: ok=%v err=%v", ok, err)
	}
	if got := getRowById(t, f.svc, storeID); got.DeletedAt == 0 || !got.BackupID.Valid || got.BackupID.Int64 != backupID {
		t.Fatalf("行应软删且引用写入: deleted_at=%d backup_id=%+v", got.DeletedAt, got.BackupID)
	}
	var guardRow *domain.ResourceMutationJournal
	for _, r := range allJournalRows(t, f) {
		if r.OpID == "op-guard" {
			guardRow = r
		}
	}
	if guardRow == nil || guardRow.Stage != string(domain.StageMutationCommitted) || guardRow.CommittedAt <= 0 {
		t.Fatalf("操作记录应 committed 且带提交标记: %+v", guardRow)
	}

	// 已删行重入：CAS 零行=未写入（幂等，不报错）
	ok, err = f.svc.CompleteSoftDeleteForRecovery(ctx, "op-guard", storeID, "store/work/guard.mp4", backupID)
	if err != nil || ok {
		t.Fatalf("已删行重入应未写入: ok=%v err=%v", ok, err)
	}

	// 路径漂移：守卫拒绝，行保持活行
	storeID2, _ := seedJournaledStore(t, f, "store/work/guard2.mp4", "guard2")
	if err := f.journal.BeginStoreSoftDelete(ctx, "op-guard2", f.workDir, storeID2, "store/work/guard2.mp4"); err != nil {
		t.Fatalf("登记操作记录失败: %v", err)
	}
	ok, err = f.svc.CompleteSoftDeleteForRecovery(ctx, "op-guard2", storeID2, "store/work/wrong.mp4", backupID)
	if err != nil || ok {
		t.Fatalf("路径漂移应守卫拒绝: ok=%v err=%v", ok, err)
	}
	if got := getRowById(t, f.svc, storeID2); got.DeletedAt != 0 || got.BackupID.Valid {
		t.Fatalf("守卫未命中行应保持活行: deleted_at=%d backup_id=%+v", got.DeletedAt, got.BackupID)
	}
}

// TestDeleteWithBackupCASZeroRowKeepsBackupPending CAS 零行（§5.1）：移动成功后行被他方
// 完成软删——备份按操作身份保留待处理副本（引用保护），返回「本次未执行」0
func TestDeleteWithBackupCASZeroRowKeepsBackupPending(t *testing.T) {
	f := newJournaledFixture(t)
	ctx := context.Background()
	storeID, _ := seedJournaledStore(t, f, "store/work/z.mp4", "zero-row")

	var takenManifestID int64
	var hookErr error
	f.mover.afterMove = func(backupID int64) {
		takenManifestID = backupID
		// 模拟他方（非持锁入口）在移动成功后、CAS 前完成行软删（backup_id=NULL 形态）
		if err := f.psRepo.SoftDeleteWithBackup(ctx, storeID, 0); err != nil {
			hookErr = err
		}
	}
	backupID, err := f.svc.DeleteWithBackup(ctx, storeID)
	if hookErr != nil {
		t.Fatalf("注入钩子失败: %v", hookErr)
	}
	if err != nil || backupID != 0 {
		t.Fatalf("CAS 零行应返回「本次未执行」(0,nil): backupId=%d err=%v", backupID, err)
	}
	if got := getRowById(t, f.svc, storeID); got.DeletedAt == 0 || got.BackupID.Valid {
		t.Fatalf("行应保持他方软删形态（backup_id=NULL）: deleted_at=%d backup_id=%+v", got.DeletedAt, got.BackupID)
	}
	if takenManifestID <= 0 || manifestByID(t, f, takenManifestID) == nil {
		t.Fatalf("本操作备份清单行应保留: %d", takenManifestID)
	}
	rows := allJournalRows(t, f)
	if len(rows) != 1 {
		t.Fatalf("应恰一条操作记录: %d", len(rows))
	}
	if rows[0].Stage != string(domain.StageMutationVerifyPending) {
		t.Fatalf("记录应转待核验: %s", rows[0].Stage)
	}
	if !containsJSONID(rows[0].ConfirmedBackupIds, takenManifestID) {
		t.Fatalf("待核验记录应钉住备份引用: %s", rows[0].ConfirmedBackupIds)
	}
	ids, err := f.journal.ListReferencedBackupIDs(ctx)
	if err != nil || len(ids) != 1 || ids[0] != takenManifestID {
		t.Fatalf("引用保护应覆盖在途备份: ids=%v err=%v", ids, err)
	}
}

// TestDeleteWithBackupTxFailureRestoresSource 事务失败（§6.2 软删部分完成行）：软删未发生、
// 文件已入备份——明确的失败执行复原回源位并消费备份，记录收口为失败终态保留留痕
func TestDeleteWithBackupTxFailureRestoresSource(t *testing.T) {
	f := newJournaledFixture(t)
	f.svc.SetTransactor(&failingTransactor{err: fmt.Errorf("模拟软删事务失败")})
	ctx := context.Background()
	const content = "tx-failure"
	storeID, absPath := seedJournaledStore(t, f, "store/work/t.mp4", content)

	_, err := f.svc.DeleteWithBackup(ctx, storeID)
	if err == nil {
		t.Fatalf("事务失败应返回错误")
	}
	got, rerr := os.ReadFile(absPath)
	if rerr != nil || string(got) != content {
		t.Fatalf("文件应已复原回源位: read err=%v", rerr)
	}
	if row := getRowById(t, f.svc, storeID); row.DeletedAt != 0 {
		t.Fatalf("软删未发生，行应保持活行: deleted_at=%d", row.DeletedAt)
	}
	rows := allJournalRows(t, f)
	if len(rows) != 1 || rows[0].Stage != string(domain.StageMutationDone) || rows[0].FailReason == "" {
		t.Fatalf("记录应收口失败终态并保留留痕: %v", rows)
	}
}

// TestDeleteWithBackupMoveFailureConcludesJournal 移动失败：无待恢复备份按失败终态收口，
// 返回原错误中断调用方（保全优先），文件与行均保持原状
func TestDeleteWithBackupMoveFailureConcludesJournal(t *testing.T) {
	f := newJournaledFixture(t)
	f.mover.failNext = true
	ctx := context.Background()
	const content = "move-failure"
	storeID, absPath := seedJournaledStore(t, f, "store/work/m.mp4", content)

	_, err := f.svc.DeleteWithBackup(ctx, storeID)
	if err == nil {
		t.Fatalf("移动失败应返回错误")
	}
	got, rerr := os.ReadFile(absPath)
	if rerr != nil || string(got) != content {
		t.Fatalf("文件应保持源位原状: read err=%v", rerr)
	}
	if row := getRowById(t, f.svc, storeID); row.DeletedAt != 0 {
		t.Fatalf("行应保持活行: deleted_at=%d", row.DeletedAt)
	}
	rows := allJournalRows(t, f)
	if len(rows) != 1 || rows[0].Stage != string(domain.StageMutationDone) || !strings.Contains(rows[0].FailReason, "备份移动失败") {
		t.Fatalf("移动失败应按失败终态收口并留痕: %v", rows)
	}
}

// TestDeleteWithBackupConcurrentSameStore 同一资源并发软删（§7.2 首行）：互斥串行下仅一次
// 真实搬移与有效备份，其余调用幂等「本次未执行」；无意外唯一键冲突，软删引用精确
func TestDeleteWithBackupConcurrentSameStore(t *testing.T) {
	f := newJournaledFixture(t)
	ctx := context.Background()
	const content = "concurrent"
	storeID, absPath := seedJournaledStore(t, f, "store/work/c.mp4", content)

	const N = 4
	results := make([]int64, N)
	errs := make([]error, N)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < N; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i], errs[i] = f.svc.DeleteWithBackup(ctx, storeID)
		}(i)
	}
	close(start)
	wg.Wait()

	executed := 0
	var backupID int64
	for i := 0; i < N; i++ {
		if errs[i] != nil {
			t.Fatalf("并发软删不应出错: #%d %v", i, errs[i])
		}
		if results[i] > 0 {
			executed++
			backupID = results[i]
		}
	}
	if executed != 1 || backupID <= 0 {
		t.Fatalf("应恰一次真实软删: executed=%d backupID=%d", executed, backupID)
	}
	manifests, err := f.backupRepo.List(context.Background(), &database.QueryOption{})
	if err != nil || len(manifests) != 1 {
		t.Fatalf("应恰一份保管清单行: n=%d err=%v", len(manifests), err)
	}
	if got := getRowById(t, f.svc, storeID); got.DeletedAt == 0 || !got.BackupID.Valid || got.BackupID.Int64 != backupID {
		t.Fatalf("行软删引用应精确指向本次备份: deleted_at=%d backup_id=%+v", got.DeletedAt, got.BackupID)
	}
	if present, err := f.backupSvc.BackupFilePresentById(ctx, backupID); err != nil || !present {
		t.Fatalf("备份文件应在位: present=%v err=%v", present, err)
	}
	if _, serr := os.Stat(absPath); !os.IsNotExist(serr) {
		t.Fatalf("源文件应已移出: stat err=%v", serr)
	}
	rows := allJournalRows(t, f)
	if len(rows) != 1 || rows[0].Stage != string(domain.StageMutationCommitted) {
		t.Fatalf("仅执行者应留下一条 committed 记录: %v", rows)
	}
}
