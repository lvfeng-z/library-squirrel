package resourceMutation_test

// 业务操作恢复记录（resource_mutation_journal）阶段3 定点测试：迁移两起点、启动恢复两步
// 状态机、治理引用保护与幂等重入。夹具为真实 backup.Service / persistentStore.Service 装配
// （生产同构：互斥、事务执行器、恢复依赖全注入），文件与数据库均为真实操作。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/library-squirrel/backend/backup"
	"github.com/library-squirrel/backend/backupGovernance"
	"github.com/library-squirrel/backend/base/logger"
	"github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/database"
	"github.com/library-squirrel/backend/downloadCommit"
	"github.com/library-squirrel/backend/migration"
	"github.com/library-squirrel/backend/persistentStore"
	"github.com/library-squirrel/backend/resourceMutation"

	"go.uber.org/zap"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

// journalTestTransactor 与生产 dbTransactorAdapter 同构的事务执行器（事务 DB 经 ctx 传递）
type journalTestTransactor struct {
	db *gorm.DB
}

func (a *journalTestTransactor) ExecInTransaction(ctx context.Context, fn func(ctx context.Context) error) error {
	return database.WithTransactionContext(ctx, a.db, func(tx *gorm.DB) error {
		return fn(context.WithValue(ctx, database.TxKey, tx))
	})
}

// journalRetentionStub 保留期提供者（治理正向清理判定用）
type journalRetentionStub struct {
	days int
}

func (s *journalRetentionStub) GetBackupGovernanceRetentionDays() int {
	return s.days
}

// journalFixture 真实装配夹具：内存库（完整迁移）+ 独立库根 + 全链注入
type journalFixture struct {
	db          *gorm.DB
	workDir     string
	backupSvc   *backup.Service
	psSvc       *persistentStore.Service
	journal     *resourceMutation.JournalService
	journalRepo *resourceMutation.JournalRepository
	psRepo      *persistentStore.PersistentStoreRepository
	backupRepo  *backup.BackupRepository
}

func newJournalFixture(t *testing.T) *journalFixture {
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
	psRepo := persistentStore.NewRepository(db)
	psSvc := persistentStore.NewService(psRepo, backupSvc, func() string { return workDir })
	psSvc.SetMutationLocker(resourceMutation.NewMutex())
	psSvc.SetTransactor(&journalTestTransactor{db: db})
	journalRepo := resourceMutation.NewJournalRepository(db)
	journalSvc := resourceMutation.NewJournalService(journalRepo, func() string { return workDir })
	journalSvc.SetBackupClaims(backupSvc)
	journalSvc.SetStoreRows(psSvc)
	psSvc.SetMutationJournal(journalSvc)
	return &journalFixture{
		db:          db,
		workDir:     workDir,
		backupSvc:   backupSvc,
		psSvc:       psSvc,
		journal:     journalSvc,
		journalRepo: journalRepo,
		psRepo:      psRepo,
		backupRepo:  backupRepo,
	}
}

// seedStoreRow 播种一条已完成活行 store（内容文件真实在位），返回行 ID 与绝对路径
func (f *journalFixture) seedStoreRow(t *testing.T, content []byte, relPath string) (int64, string) {
	t.Helper()
	absPath := filepath.Join(f.workDir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(absPath), 0o755); err != nil {
		t.Fatalf("创建受害文件目录失败: %v", err)
	}
	if err := os.WriteFile(absPath, content, 0o644); err != nil {
		t.Fatalf("写入受害文件失败: %v", err)
	}
	row := entity.NewPersistentStore()
	row.FilePath = sqlNullString(relPath)
	row.FileName = sqlNullString(filepath.Base(relPath))
	row.CompletedAt = 1700000000000
	if err := f.psRepo.Create(context.Background(), row); err != nil {
		t.Fatalf("播种 store 行失败: %v", err)
	}
	return row.GetID(), absPath
}

// journalRow 按 opID 取操作记录（不存在返回 nil）
func (f *journalFixture) journalRow(t *testing.T, opID string) *entity.ResourceMutationJournal {
	t.Helper()
	row, err := f.journalRepo.GetByOperationID(context.Background(), opID)
	if err != nil {
		t.Fatalf("查询操作记录失败: %v", err)
	}
	return row
}

// manifestRow 按 ID 取备份清单行（不存在返回 nil）
func (f *journalFixture) manifestRow(t *testing.T, id int64) *entity.Backup {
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

// insertJournalRow 直插指定阶段的操作记录（构造恢复现场用，不经服务层）
func (f *journalFixture) insertJournalRow(t *testing.T, opID string, stage entity.ResourceMutationStage,
	storeID int64, victimPath string, workdir string, confirmed []int64, failReason string, committedAt int64) {
	t.Helper()
	row := entity.NewResourceMutationJournal()
	row.OpID = opID
	row.Kind = string(entity.KindStoreSoftDelete)
	row.Workdir = workdir
	row.VictimStoreIds = mustJSON([]int64{storeID})
	row.VictimFilePaths = mustJSON([]string{victimPath})
	if confirmed != nil {
		row.ConfirmedBackupIds = mustJSON(confirmed)
	}
	row.FailReason = failReason
	row.CommittedAt = committedAt
	row.Stage = string(stage)
	if err := f.journalRepo.Create(context.Background(), row); err != nil {
		t.Fatalf("插入操作记录失败: %v", err)
	}
}

// realMoveWithOperation 用真实 backup 能力完成带标识移动（构造「清单已提交、账本可认领」现场）
func (f *journalFixture) realMoveWithOperation(t *testing.T, opID string, absPath string) int64 {
	t.Helper()
	id, err := f.backupSvc.MoveToBackupWithOperation(context.Background(), opID, absPath)
	if err != nil {
		t.Fatalf("真实移动备份失败: %v", err)
	}
	if id <= 0 {
		t.Fatalf("真实移动备份返回非法清单行 ID: %d", id)
	}
	return id
}

// assertFileAt 断言库根下 relPath 文件存在且内容一致
func (f *journalFixture) assertFileAt(t *testing.T, relPath, want string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(f.workDir, filepath.FromSlash(relPath)))
	if err != nil {
		t.Fatalf("文件应在位且可读(%s): %v", relPath, err)
	}
	if string(got) != want {
		t.Fatalf("文件内容不符(%s): 期望 %q 实际 %q", relPath, want, string(got))
	}
}

// assertFileGone 断言库根下 relPath 文件不存在
func (f *journalFixture) assertFileGone(t *testing.T, relPath string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(f.workDir, filepath.FromSlash(relPath))); !os.IsNotExist(err) {
		t.Fatalf("文件应不存在(%s): stat err=%v", relPath, err)
	}
}

func sqlNullString(s string) sql.NullString {
	return sql.NullString{String: s, Valid: true}
}

func mustJSON(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(data)
}

// TestResourceMutationJournalMigration 新增表迁移两起点（退出标准原文）：全新库直接建表、
// 已有数据库副本升级建表且存量数据原样；op_id 唯一索引在册生效；迁移幂等（二次执行无副作用）
func TestResourceMutationJournalMigration(t *testing.T) {
	if testing.Short() {
		t.Skip("文件 SQLite 依赖 CGO")
	}
	logger.Log = zap.NewNop().Sugar()

	// 起点1：全新库
	freshPath := filepath.Join(t.TempDir(), "fresh.db")
	freshDB, err := gorm.Open(sqlite.Open(freshPath))
	if err != nil {
		t.Fatalf("打开全新库失败: %v", err)
	}
	if err := migration.AutoMigrate(freshDB); err != nil {
		t.Fatalf("全新库迁移失败: %v", err)
	}
	assertJournalSchema(t, freshDB)
	// 幂等：二次全量迁移无副作用
	if err := migration.AutoMigrate(freshDB); err != nil {
		t.Fatalf("全新库二次迁移失败: %v", err)
	}
	closeTestDB(t, freshDB)

	// 起点2：已有数据库副本升级（旧模型子集 + 存量数据 → 全量迁移）
	copyPath := filepath.Join(t.TempDir(), "existing.db")
	copyDB, err := gorm.Open(sqlite.Open(copyPath))
	if err != nil {
		t.Fatalf("打开已有库副本失败: %v", err)
	}
	// 升级前形态：journal 实体尚未登记的历史模型子集
	legacyModels := []any{
		&entity.Backup{},
		entity.NewPersistentStore(),
		entity.NewStoreIngestJournal(),
	}
	if err := copyDB.AutoMigrate(legacyModels...); err != nil {
		t.Fatalf("构造旧形态库失败: %v", err)
	}
	store := entity.NewPersistentStore()
	store.FilePath = sqlNullString("store/work/legacy.mp4")
	store.CompletedAt = 1
	if err := copyDB.Create(store).Error; err != nil {
		t.Fatalf("播种存量 store 行失败: %v", err)
	}
	if err := migration.AutoMigrate(copyDB); err != nil {
		t.Fatalf("已有库副本升级迁移失败: %v", err)
	}
	assertJournalSchema(t, copyDB)
	var count int64
	if err := copyDB.Model(&entity.PersistentStore{}).Count(&count).Error; err != nil || count != 1 {
		t.Fatalf("升级后存量数据应原样保留: count=%d err=%v", count, err)
	}
	closeTestDB(t, copyDB)
}

// closeTestDB 关闭底层连接池（文件库须显式关闭，否则 TempDir 清理撞文件占用）
func closeTestDB(t *testing.T, db *gorm.DB) {
	t.Helper()
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("获取底层连接池失败: %v", err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatalf("关闭连接池失败: %v", err)
	}
}

// assertJournalSchema 断言 resource_mutation_journal 表与 op_id 唯一索引在册且生效
func assertJournalSchema(t *testing.T, db *gorm.DB) {
	t.Helper()
	if !db.Migrator().HasTable(&entity.ResourceMutationJournal{}) {
		t.Fatalf("resource_mutation_journal 表应存在")
	}
	if !db.Migrator().HasIndex(&entity.ResourceMutationJournal{}, "idx_resource_mutation_journal_op_id") {
		t.Fatalf("op_id 唯一索引应在册")
	}
	row := entity.NewResourceMutationJournal()
	row.OpID = "dup-op"
	row.Kind = string(entity.KindStoreSoftDelete)
	row.Workdir = "w"
	row.Stage = string(entity.StageMutationDone)
	if err := db.Create(row).Error; err != nil {
		t.Fatalf("写入操作记录失败: %v", err)
	}
	dup := entity.NewResourceMutationJournal()
	dup.OpID = "dup-op"
	dup.Kind = string(entity.KindStoreSoftDelete)
	dup.Workdir = "w"
	dup.Stage = string(entity.StageMutationDone)
	if err := db.Create(dup).Error; err == nil {
		t.Fatalf("同 op_id 重复写入应被唯一索引拒绝")
	}
}

// TestJournalOperationIDConventions 操作标识口径：账本文件名安全字符集校验与生成唯一性
func TestJournalOperationIDConventions(t *testing.T) {
	if err := resourceMutation.ValidateOperationID(resourceMutation.NewOperationID()); err != nil {
		t.Fatalf("生成的操作标识应通过校验: %v", err)
	}
	if err := resourceMutation.ValidateOperationID("a/b"); err == nil {
		t.Fatalf("含路径分隔符的标识应被拒绝")
	}
	if err := resourceMutation.ValidateOperationID("a..b"); err == nil {
		t.Fatalf("含相对路径片段的标识应被拒绝")
	}
	if err := resourceMutation.ValidateOperationID(""); err == nil {
		t.Fatalf("空标识应被拒绝")
	}
	seen := make(map[string]struct{})
	for i := 0; i < 64; i++ {
		id := resourceMutation.NewOperationID()
		if _, dup := seen[id]; dup {
			t.Fatalf("操作标识生成重复: %s", id)
		}
		seen[id] = struct{}{}
	}
}

// TestJournalReferencerProjection 引用方投影：非终态记录的确认集即保护面；committed/done
// 不投影（committed 引用由业务行承接）；悬空清列按集移除
func TestJournalReferencerProjection(t *testing.T) {
	f := newJournalFixture(t)
	ctx := context.Background()

	f.insertJournalRow(t, "op-pending", entity.StageMutationPlaced, 11, "store/work/a.mp4", f.workDir, []int64{101, 102}, "", 0)
	f.insertJournalRow(t, "op-committed", entity.StageMutationCommitted, 12, "store/work/b.mp4", f.workDir, []int64{201}, "", 1700000000000)
	f.insertJournalRow(t, "op-done", entity.StageMutationDone, 13, "store/work/c.mp4", f.workDir, []int64{301}, "失败留痕", 0)

	ids, err := f.journal.ListReferencedBackupIDs(ctx)
	if err != nil {
		t.Fatalf("投影引用集失败: %v", err)
	}
	got := map[int64]bool{}
	for _, id := range ids {
		got[id] = true
	}
	if !got[101] || !got[102] {
		t.Fatalf("非终态记录的确认集应被投影: %v", ids)
	}
	if got[201] || got[301] {
		t.Fatalf("终态记录不应投影（committed 引用由业务行承接）: %v", ids)
	}

	if err := f.journal.ClearBackupRefsByBackupIDs(ctx, []int64{102}); err != nil {
		t.Fatalf("悬空清列失败: %v", err)
	}
	row := f.journalRow(t, "op-pending")
	confirmed := parseIDs(t, row.ConfirmedBackupIds)
	if len(confirmed) != 1 || confirmed[0] != 101 {
		t.Fatalf("清列后确认集应为 [101]: %v", confirmed)
	}
}

// TestJournalClaimPendingOperationBackups 恢复第一步：清单已提交的未收口记录先认领钉住引用；
// placing/intent 推进 placed；清单未提交的记录不动
func TestJournalClaimPendingOperationBackups(t *testing.T) {
	f := newJournalFixture(t)
	ctx := context.Background()

	storeID, absPath := f.seedStoreRow(t, []byte("victim-a"), "store/work/a.mp4")
	manifestID := f.realMoveWithOperation(t, "op-claim", absPath)
	f.insertJournalRow(t, "op-claim", entity.StageMutationPlacing, storeID, "store/work/a.mp4", f.workDir, nil, "", 0)
	// 清单未提交的记录（无账本）：认领跳过
	f.insertJournalRow(t, "op-noleger", entity.StageMutationIntent, storeID, "store/work/a.mp4", f.workDir, nil, "", 0)

	claimed, err := f.journal.ClaimPendingOperationBackups(ctx)
	if err != nil {
		t.Fatalf("认领失败: %v", err)
	}
	if claimed != 1 {
		t.Fatalf("应认领 1 条（无账本记录不动），实际 %d", claimed)
	}
	row := f.journalRow(t, "op-claim")
	if row.Stage != string(entity.StageMutationPlaced) {
		t.Fatalf("认领成功应推进 placed，实际 %s", row.Stage)
	}
	confirmed := parseIDs(t, row.ConfirmedBackupIds)
	if len(confirmed) != 1 || confirmed[0] != manifestID {
		t.Fatalf("确认集应钉住清单行 %d: %v", manifestID, confirmed)
	}
	// 幂等：重复认领不产生新引用
	claimed2, err := f.journal.ClaimPendingOperationBackups(ctx)
	if err != nil || claimed2 != 0 {
		t.Fatalf("重复认领应为无操作: claimed=%d err=%v", claimed2, err)
	}
	if row2 := f.journalRow(t, "op-claim"); row2.Stage != string(entity.StageMutationPlaced) {
		t.Fatalf("重复认领不应改变阶段: %s", row2.Stage)
	}
}

// TestJournalResolvePendingOperations 恢复第二步逐场景（计划 §6.2 故障矩阵落点，修订 R1）：
// placed 行活+归属可确定=自动完成软删收口；placed/verify_pending 行已删未挂引用+备份在位=
// 补写收口；行已按本操作备份软删=提交标记补记；归属不可确定（路径漂移/引用已有主/备份
// 缺失）=保全待决；compensating=复原回源后消费备份收口；目标占用=两边保留待决；committed=跳过
func TestJournalResolvePendingOperations(t *testing.T) {
	t.Run("placed 行活且备份在位=归属核验通过自动完成软删收口", func(t *testing.T) {
		f := newJournalFixture(t)
		ctx := context.Background()
		storeID, absPath := f.seedStoreRow(t, []byte("victim"), "store/work/v.mp4")
		manifestID := f.realMoveWithOperation(t, "op-placed", absPath)
		f.insertJournalRow(t, "op-placed", entity.StageMutationPlaced, storeID, "store/work/v.mp4", f.workDir, []int64{manifestID}, "", 0)

		closed, err := f.journal.ResolvePendingOperations(ctx)
		if err != nil {
			t.Fatalf("收口执行失败: %v", err)
		}
		if closed != 1 {
			t.Fatalf("行活+归属可确定应收口 1 条，实际 %d", closed)
		}
		// 行：软删且行内引用指向本操作备份（完成已能确认的软删）
		found, deleted, rowBackupID, rowPath, err := f.psSvc.DeletedStoreRowState(ctx, storeID)
		if err != nil || !found || !deleted || rowBackupID != manifestID || rowPath != "store/work/v.mp4" {
			t.Fatalf("行应软删且引用本操作备份: found=%v deleted=%v backup=%d path=%q err=%v", found, deleted, rowBackupID, rowPath, err)
		}
		// 记录：committed 终态 + 业务提交标记落盘
		row := f.journalRow(t, "op-placed")
		if row.Stage != string(entity.StageMutationCommitted) || row.CommittedAt <= 0 {
			t.Fatalf("记录应 committed 且带提交标记: stage=%s committed_at=%d", row.Stage, row.CommittedAt)
		}
		// 备份：清单行保留（业务行持有引用）+ 文件在位；源位文件应已随软删移出
		if f.manifestRow(t, manifestID) == nil {
			t.Fatalf("收口后清单行应保留（业务行持有引用）")
		}
		if present, err := f.backupSvc.BackupFilePresentById(ctx, manifestID); err != nil || !present {
			t.Fatalf("备份文件应在位: present=%v err=%v", present, err)
		}
		f.assertFileGone(t, "store/work/v.mp4")

		// 幂等重入：重复恢复不再变化（无新收口、终态保持）
		closed2, err := f.journal.ResolvePendingOperations(ctx)
		if err != nil || closed2 != 0 {
			t.Fatalf("重复恢复应无收口: closed=%d err=%v", closed2, err)
		}
		if row2 := f.journalRow(t, "op-placed"); row2.Stage != string(entity.StageMutationCommitted) || row2.CommittedAt != row.CommittedAt {
			t.Fatalf("重复恢复不得改动终态记录: stage=%s committed_at=%d", row2.Stage, row2.CommittedAt)
		}
	})

	t.Run("placed 行活但路径漂移换代=保全待决", func(t *testing.T) {
		f := newJournalFixture(t)
		ctx := context.Background()
		storeID, absPath := f.seedStoreRow(t, []byte("victim"), "store/work/v.mp4")
		manifestID := f.realMoveWithOperation(t, "op-drift", absPath)
		f.insertJournalRow(t, "op-drift", entity.StageMutationPlaced, storeID, "store/work/v.mp4", f.workDir, []int64{manifestID}, "", 0)
		// 模拟行身份被更新换代替换：行内路径漂移（修复改名等）
		mut := entity.NewPersistentStore()
		mut.SetID(storeID)
		mut.FilePath = sqlNullString("store/work/renamed.mp4")
		if err := f.psRepo.Updates(ctx, mut); err != nil {
			t.Fatalf("模拟路径漂移失败: %v", err)
		}

		closed, err := f.journal.ResolvePendingOperations(ctx)
		if err != nil {
			t.Fatalf("收口执行失败: %v", err)
		}
		if closed != 0 {
			t.Fatalf("路径漂移应保全待决，实际收口 %d", closed)
		}
		if row := f.journalRow(t, "op-drift"); row.Stage != string(entity.StageMutationPlaced) && row.Stage != string(entity.StageMutationVerifyPending) {
			t.Fatalf("待决记录阶段应保持 placed/verify_pending，实际 %s", row.Stage)
		}
		if f.manifestRow(t, manifestID) == nil {
			t.Fatalf("待决期间清单行必须保留（引用保护）")
		}
	})

	t.Run("placed 行已被他方软删且引用已有主=保全待决", func(t *testing.T) {
		f := newJournalFixture(t)
		ctx := context.Background()
		storeID, absPath := f.seedStoreRow(t, []byte("victim"), "store/work/v.mp4")
		manifestID := f.realMoveWithOperation(t, "op-own", absPath)
		// 他方权威完成软删且引用其自己的备份清单行（真实移动另一文件产出他方清单行）
		otherID, otherAbs := f.seedStoreRow(t, []byte("other"), "store/work/o.mp4")
		foreignManifest := f.realMoveWithOperation(t, "op-foreign", otherAbs)
		if err := f.psRepo.SoftDeleteWithBackup(ctx, storeID, foreignManifest); err != nil {
			t.Fatalf("模拟他方软删失败: %v", err)
		}
		f.insertJournalRow(t, "op-own", entity.StageMutationPlaced, storeID, "store/work/v.mp4", f.workDir, []int64{manifestID}, "", 0)

		closed, err := f.journal.ResolvePendingOperations(ctx)
		if err != nil {
			t.Fatalf("收口执行失败: %v", err)
		}
		if closed != 0 {
			t.Fatalf("引用已有主应保全待决，实际收口 %d", closed)
		}
		if row := f.journalRow(t, "op-own"); row.Stage != string(entity.StageMutationPlaced) && row.Stage != string(entity.StageMutationVerifyPending) {
			t.Fatalf("待决记录阶段应保持 placed/verify_pending，实际 %s", row.Stage)
		}
		if _, deleted, rowBackupID, _, err := f.psSvc.DeletedStoreRowState(ctx, storeID); err != nil || !deleted || rowBackupID != foreignManifest {
			t.Fatalf("他方软删形态不得被改写: deleted=%v backup=%d err=%v", deleted, rowBackupID, err)
		}
		_ = otherID // 他方行 ID 仅用于播种真实移动现场
	})

	t.Run("placed 行活但备份文件缺失=保全待决", func(t *testing.T) {
		f := newJournalFixture(t)
		ctx := context.Background()
		storeID, absPath := f.seedStoreRow(t, []byte("victim"), "store/work/v.mp4")
		manifestID := f.realMoveWithOperation(t, "op-missing", absPath)
		f.insertJournalRow(t, "op-missing", entity.StageMutationPlaced, storeID, "store/work/v.mp4", f.workDir, []int64{manifestID}, "", 0)
		// 删除备份磁盘文件（清单行仍在）→ 完成软删不可安全进行（落死引用）、复原亦无源
		manifest := f.manifestRow(t, manifestID)
		if manifest == nil {
			t.Fatalf("清单行应存在")
		}
		if err := os.Remove(filepath.Join(f.workDir, filepath.FromSlash(manifest.FilePath.String))); err != nil {
			t.Fatalf("删除备份文件失败: %v", err)
		}

		closed, err := f.journal.ResolvePendingOperations(ctx)
		if err != nil {
			t.Fatalf("收口执行失败: %v", err)
		}
		if closed != 0 {
			t.Fatalf("备份文件缺失应保全待决，实际收口 %d", closed)
		}
		if row := f.journalRow(t, "op-missing"); row.Stage != string(entity.StageMutationPlaced) && row.Stage != string(entity.StageMutationVerifyPending) {
			t.Fatalf("待决记录阶段应保持 placed/verify_pending，实际 %s", row.Stage)
		}
		if _, deleted, _, _, err := f.psSvc.DeletedStoreRowState(ctx, storeID); err != nil || deleted {
			t.Fatalf("备份缺失不得落死引用，行应保持活行: deleted=%v err=%v", deleted, err)
		}
		if f.manifestRow(t, manifestID) == nil {
			t.Fatalf("待决期间清单行必须保留（引用保护）")
		}
	})

	t.Run("placed 行已按本操作备份软删=提交标记补记收口", func(t *testing.T) {
		f := newJournalFixture(t)
		ctx := context.Background()
		storeID, absPath := f.seedStoreRow(t, []byte("victim"), "store/work/v.mp4")
		manifestID := f.realMoveWithOperation(t, "op-catchup", absPath)
		f.insertJournalRow(t, "op-catchup", entity.StageMutationPlaced, storeID, "store/work/v.mp4", f.workDir, []int64{manifestID}, "", 0)
		// 模拟软删已完成而提交标记未及落盘（退化装配中间态）
		if err := f.psRepo.SoftDeleteWithBackup(ctx, storeID, manifestID); err != nil {
			t.Fatalf("模拟已删行失败: %v", err)
		}

		closed, err := f.journal.ResolvePendingOperations(ctx)
		if err != nil {
			t.Fatalf("收口执行失败: %v", err)
		}
		if closed != 1 {
			t.Fatalf("提交标记补记应收口 1 条，实际 %d", closed)
		}
		row := f.journalRow(t, "op-catchup")
		if row.Stage != string(entity.StageMutationCommitted) || row.CommittedAt <= 0 {
			t.Fatalf("记录应补记 committed 且带提交标记: stage=%s committed_at=%d", row.Stage, row.CommittedAt)
		}
		if _, deleted, rowBackupID, _, err := f.psSvc.DeletedStoreRowState(ctx, storeID); err != nil || !deleted || rowBackupID != manifestID {
			t.Fatalf("补记不得改动行: deleted=%v backup=%d err=%v", deleted, rowBackupID, err)
		}
		// 幂等重入：重复恢复不再变化
		closed2, err := f.journal.ResolvePendingOperations(ctx)
		if err != nil || closed2 != 0 {
			t.Fatalf("重复恢复应无收口: closed=%d err=%v", closed2, err)
		}
	})

	t.Run("placed 行已删未挂引用补写收口", func(t *testing.T) {
		f := newJournalFixture(t)
		ctx := context.Background()
		storeID, absPath := f.seedStoreRow(t, []byte("victim"), "store/work/v.mp4")
		manifestID := f.realMoveWithOperation(t, "op-link", absPath)
		f.insertJournalRow(t, "op-link", entity.StageMutationPlaced, storeID, "store/work/v.mp4", f.workDir, []int64{manifestID}, "", 0)
		// 模拟行已被其他权威方软删且引用为空（如 fsmonitor 裁决）
		if err := f.psRepo.SoftDeleteWithBackup(ctx, storeID, 0); err != nil {
			t.Fatalf("播种已删行失败: %v", err)
		}

		closed, err := f.journal.ResolvePendingOperations(ctx)
		if err != nil {
			t.Fatalf("收口执行失败: %v", err)
		}
		if closed != 1 {
			t.Fatalf("应补写收口 1 条，实际 %d", closed)
		}
		found, deleted, rowBackupID, rowPath, err := f.psSvc.DeletedStoreRowState(ctx, storeID)
		if err != nil || !found || !deleted || rowBackupID != manifestID || rowPath != "store/work/v.mp4" {
			t.Fatalf("已删行应补写引用: found=%v deleted=%v backup=%d path=%q err=%v", found, deleted, rowBackupID, rowPath, err)
		}
		if row := f.journalRow(t, "op-link"); row.Stage != string(entity.StageMutationDone) {
			t.Fatalf("记录应收口 done，实际 %s", row.Stage)
		}
		if f.manifestRow(t, manifestID) == nil {
			t.Fatalf("补写后清单行应保留（业务行持有引用）")
		}
		// 幂等：重复执行无副作用
		closed2, err := f.journal.ResolvePendingOperations(ctx)
		if err != nil || closed2 != 0 {
			t.Fatalf("重复恢复应无收口: closed=%d err=%v", closed2, err)
		}
	})

	t.Run("compensating 复原回源后消费备份收口", func(t *testing.T) {
		f := newJournalFixture(t)
		ctx := context.Background()
		storeID, absPath := f.seedStoreRow(t, []byte("victim"), "store/work/v.mp4")
		manifestID := f.realMoveWithOperation(t, "op-comp", absPath)
		f.insertJournalRow(t, "op-comp", entity.StageMutationCompensating, storeID, "store/work/v.mp4", f.workDir, []int64{manifestID}, "软删更新事务失败: 模拟", 0)
		f.assertFileGone(t, "store/work/v.mp4")

		closed, err := f.journal.ResolvePendingOperations(ctx)
		if err != nil {
			t.Fatalf("收口执行失败: %v", err)
		}
		if closed != 1 {
			t.Fatalf("补偿应收口 1 条，实际 %d", closed)
		}
		f.assertFileAt(t, "store/work/v.mp4", "victim")
		if f.manifestRow(t, manifestID) != nil {
			t.Fatalf("复原后备份清单行应被消费删除")
		}
		row := f.journalRow(t, "op-comp")
		if row.Stage != string(entity.StageMutationDone) || row.FailReason == "" {
			t.Fatalf("失败终态应保留 fail_reason: stage=%s reason=%q", row.Stage, row.FailReason)
		}
		if _, deleted, _, _, err := f.psSvc.DeletedStoreRowState(ctx, storeID); err != nil || deleted {
			t.Fatalf("补偿不复活不软删：行应保持活行 err=%v", err)
		}
	})

	t.Run("compensating 目标位占用两边保留待决", func(t *testing.T) {
		f := newJournalFixture(t)
		ctx := context.Background()
		storeID, absPath := f.seedStoreRow(t, []byte("victim"), "store/work/v.mp4")
		manifestID := f.realMoveWithOperation(t, "op-occ", absPath)
		f.insertJournalRow(t, "op-occ", entity.StageMutationCompensating, storeID, "store/work/v.mp4", f.workDir, []int64{manifestID}, "软删更新事务失败: 模拟", 0)
		// 目标位被新文件占用（他方新代）——禁止覆盖，两边保留
		if err := os.WriteFile(absPath, []byte("new-generation"), 0o644); err != nil {
			t.Fatalf("占用目标位失败: %v", err)
		}

		closed, err := f.journal.ResolvePendingOperations(ctx)
		if err != nil {
			t.Fatalf("收口执行失败: %v", err)
		}
		if closed != 0 {
			t.Fatalf("目标占用应保全待决，实际收口 %d", closed)
		}
		f.assertFileAt(t, "store/work/v.mp4", "new-generation")
		if f.manifestRow(t, manifestID) == nil {
			t.Fatalf("待决期间清单行必须保留")
		}
		if row := f.journalRow(t, "op-occ"); row.Stage != string(entity.StageMutationVerifyPending) {
			t.Fatalf("目标占用应转待核验，实际 %s", row.Stage)
		}
	})

	t.Run("committed 已提交跳过且源位无文件现场不明待决", func(t *testing.T) {
		f := newJournalFixture(t)
		ctx := context.Background()
		storeID, absPath := f.seedStoreRow(t, []byte("victim"), "store/work/v.mp4")
		f.insertJournalRow(t, "op-committed", entity.StageMutationCommitted, storeID, "store/work/v.mp4", f.workDir, []int64{999}, "", 1700000000000)
		// 意图不明且无备份可认领、源位文件已消失：现场不明待决
		f.insertJournalRow(t, "op-unknown", entity.StageMutationPlaced, storeID, "store/work/v.mp4", f.workDir, nil, "", 0)
		if err := os.Remove(absPath); err != nil {
			t.Fatalf("移除源位文件失败: %v", err)
		}

		closed, err := f.journal.ResolvePendingOperations(ctx)
		if err != nil {
			t.Fatalf("收口执行失败: %v", err)
		}
		if closed != 0 {
			t.Fatalf("committed 应跳过、现场不明应待决，实际收口 %d", closed)
		}
		if row := f.journalRow(t, "op-committed"); row.Stage != string(entity.StageMutationCommitted) {
			t.Fatalf("committed 记录不应被改动: %s", row.Stage)
		}
		if row := f.journalRow(t, "op-unknown"); row.Stage != string(entity.StageMutationVerifyPending) {
			t.Fatalf("现场不明应转待核验，实际 %s", row.Stage)
		}
	})

	t.Run("库根不匹配保留与intent未产生遗留收口", func(t *testing.T) {
		f := newJournalFixture(t)
		ctx := context.Background()
		storeID, _ := f.seedStoreRow(t, []byte("victim"), "store/work/v.mp4")
		f.insertJournalRow(t, "op-otherdir", entity.StageMutationPlaced, storeID, "store/work/v.mp4", filepath.Join(t.TempDir(), "other"), []int64{888}, "", 0)
		// intent + 无账本 + 文件在源位 + 行活 = 操作未产生遗留，按未完成收口
		f.insertJournalRow(t, "op-noop", entity.StageMutationIntent, storeID, "store/work/v.mp4", f.workDir, nil, "", 0)

		closed, err := f.journal.ResolvePendingOperations(ctx)
		if err != nil {
			t.Fatalf("收口执行失败: %v", err)
		}
		if closed != 1 {
			t.Fatalf("intent 未产生遗留应收口 1 条（库根不匹配保留），实际 %d", closed)
		}
		if row := f.journalRow(t, "op-otherdir"); row.Stage != string(entity.StageMutationPlaced) {
			t.Fatalf("库根不匹配记录应保留原状: %s", row.Stage)
		}
		if row := f.journalRow(t, "op-noop"); row.Stage != string(entity.StageMutationDone) {
			t.Fatalf("未产生遗留应收口 done，实际 %s", row.Stage)
		}
	})
}

// TestJournalGovernanceProtection 待处理备份引用不被治理 TTL 误删（§7.2 崩溃恢复行）：
// 非终态记录确认的清单行即使超保留期也保留；记录收口后引用释放，交既有无主治理
func TestJournalGovernanceProtection(t *testing.T) {
	f := newJournalFixture(t)
	ctx := context.Background()

	storeID, absPath := f.seedStoreRow(t, []byte("victim"), "store/work/v.mp4")
	manifestID := f.realMoveWithOperation(t, "op-protected", absPath)
	f.insertJournalRow(t, "op-protected", entity.StageMutationPlaced, storeID, "store/work/v.mp4", f.workDir, []int64{manifestID}, "", 0)
	// 清单行做成超保留期候选（create_time 回拨 2 天）
	past := 1750000000000
	if err := f.db.Exec("UPDATE backup SET create_time = ?", past).Error; err != nil {
		t.Fatalf("回拨清单行创建时刻失败: %v", err)
	}

	gov := backupGovernance.NewService(f.backupSvc, []backupGovernance.BackupReferencer{f.journal}, &journalRetentionStub{days: 1})
	result := gov.RunOnce(ctx)
	if result.OrphansCleaned != 0 {
		t.Fatalf("受保护清单行不得被 TTL 清理: %+v", result)
	}
	if f.manifestRow(t, manifestID) == nil {
		t.Fatalf("待处理引用的清单行应保留")
	}

	// 记录收口（done）：引用释放 → 既有无主治理按保留期清理
	if err := f.journal.AdvanceStoreSoftDelete(ctx, "op-protected", entity.StageMutationDone, "", 0, 0); err != nil {
		t.Fatalf("收口记录失败: %v", err)
	}
	result = gov.RunOnce(ctx)
	if result.OrphansCleaned != 1 {
		t.Fatalf("引用释放后清单行应被无主治理清理: %+v", result)
	}
	if f.manifestRow(t, manifestID) != nil {
		t.Fatalf("清理后清单行应不存在")
	}
}

// TestJournalPrepareCommitCompensation 下载提交记录关联的替换操作转入补偿：未终态记录
// 转 compensating 后由既有复原协议收口；已 committed/done/缺失的记录拒绝（调用方保留保护）。
func TestJournalPrepareCommitCompensation(t *testing.T) {
	f := newJournalFixture(t)
	ctx := context.Background()
	for _, tc := range []struct {
		opID  string
		stage entity.ResourceMutationStage
	}{
		{"op-placed", entity.StageMutationPlaced},
		{"op-verify", entity.StageMutationVerifyPending},
		{"op-intent", entity.StageMutationIntent},
		{"op-placing", entity.StageMutationPlacing},
	} {
		f.insertJournalRow(t, tc.opID, tc.stage, 1, "store/work/"+tc.opID+".png", f.workDir, nil, "", 0)
	}
	if err := f.journal.PrepareCommitCompensation(ctx, []string{"op-placed", "op-verify", "op-intent", "op-placing"}); err != nil {
		t.Fatalf("未终态操作应可转入补偿: %v", err)
	}
	for _, opID := range []string{"op-placed", "op-verify", "op-intent", "op-placing"} {
		if row := f.journalRow(t, opID); row.Stage != string(entity.StageMutationCompensating) {
			t.Fatalf("操作 %s 应转 compensating，实际 %s", opID, row.Stage)
		}
		stage, found, err := f.journal.OperationStage(ctx, opID)
		if err != nil || !found || stage != string(entity.StageMutationCompensating) {
			t.Fatalf("OperationStage 应返回 compensating，实际 stage=%s found=%v err=%v", stage, found, err)
		}
	}
	// 已转入补偿的重复调用幂等
	if err := f.journal.PrepareCommitCompensation(ctx, []string{"op-placed"}); err != nil {
		t.Fatalf("重复转入补偿应幂等: %v", err)
	}

	f.insertJournalRow(t, "op-committed", entity.StageMutationCommitted, 1, "store/work/op-committed.png", f.workDir, nil, "", 1)
	f.insertJournalRow(t, "op-done", entity.StageMutationDone, 1, "store/work/op-done.png", f.workDir, nil, "", 1)
	for _, opID := range []string{"op-committed", "op-done", "op-missing"} {
		if err := f.journal.PrepareCommitCompensation(ctx, []string{opID}); err == nil {
			t.Fatalf("操作 %s 不应可转入补偿（已终态/缺失须报错保留保护）", opID)
		}
	}
	stage, found, err := f.journal.OperationStage(ctx, "op-missing")
	if err != nil || found || stage != "" {
		t.Fatalf("缺失操作应 found=false，实际 stage=%q found=%v err=%v", stage, found, err)
	}
}

// TestDownloadCommitPendingRollsBackPlacedReplacementInOrder 启动顺序联调：待提交下载记录
// 关联的已落位替换操作（旧文件已入备份、行仍活）经 PrepareCommitCompensation 转补偿后由
// 既有复原协议恢复旧文件（不把未提交的软删前向收口），再收口提交记录写中断失败终态销记。
func TestDownloadCommitPendingRollsBackPlacedReplacementInOrder(t *testing.T) {
	f := newJournalFixture(t)
	ctx := context.Background()
	storeID, absPath := f.seedStoreRow(t, []byte("old-generation"), "store/work/v.mp4")
	manifestID := f.realMoveWithOperation(t, "op-dc-order", absPath)
	f.insertJournalRow(t, "op-dc-order", entity.StageMutationPlaced, storeID, "store/work/v.mp4", f.workDir, []int64{manifestID}, "", 0)
	f.assertFileGone(t, "store/work/v.mp4")

	taskRow := entity.NewTask()
	taskRow.SetID(777)
	taskRow.TaskName = sqlNullString("待提交下载任务")
	taskRow.Status = 0
	if err := f.db.Create(taskRow).Error; err != nil {
		t.Fatalf("播种任务行失败: %v", err)
	}
	dc := downloadCommit.NewService(downloadCommit.NewRepository(f.db), func() string { return f.workDir })
	dc.SetMutationRecovery(f.journal)
	const execID = "exec-dc-order"
	if _, err := dc.Register(ctx, downloadCommit.RegisterParams{
		ExecutionID: execID, TaskID: 777, SiteKey: "pixiv", SiteWorkID: "7007",
		Mode: entity.DownloadCommitModeMixed, ProtectPaths: []string{"store/work/v.mp4"},
	}); err != nil {
		t.Fatalf("登记下载提交记录失败: %v", err)
	}
	if err := dc.AttachBackupOperations(ctx, 777, execID, []string{"op-dc-order"}, []string{"store/work/v.mp4"}); err != nil {
		t.Fatalf("关联替换操作失败: %v", err)
	}

	// 启动顺序：先加载保护、再认领备份、备份账本收敛（本用例无未决账本）、转补偿、操作记录收口
	if _, err := dc.LoadProtection(ctx); err != nil {
		t.Fatalf("加载保护范围失败: %v", err)
	}
	if _, err := f.journal.ClaimPendingOperationBackups(ctx); err != nil {
		t.Fatalf("认领备份失败: %v", err)
	}
	if prepared, err := dc.PreparePendingCompensation(ctx); err != nil || prepared != 1 {
		t.Fatalf("关联操作转补偿失败: prepared=%d err=%v", prepared, err)
	}
	if row := f.journalRow(t, "op-dc-order"); row.Stage != string(entity.StageMutationCompensating) {
		t.Fatalf("通用收口前关联操作应已转 compensating，实际 %s", row.Stage)
	}
	closed, err := f.journal.ResolvePendingOperations(ctx)
	if err != nil || closed != 1 {
		t.Fatalf("既有复原协议应收口 1 条: closed=%d err=%v", closed, err)
	}
	f.assertFileAt(t, "store/work/v.mp4", "old-generation")
	if f.manifestRow(t, manifestID) != nil {
		t.Fatalf("复原后备份清单行应被消费删除")
	}
	if row := f.journalRow(t, "op-dc-order"); row.Stage != string(entity.StageMutationDone) {
		t.Fatalf("复原后操作记录应为 done，实际 %s", row.Stage)
	}
	if _, deleted, _, _, err := f.psSvc.DeletedStoreRowState(ctx, storeID); err != nil || deleted {
		t.Fatalf("未提交轮次不得完成软删：行应保持活行 err=%v", err)
	}

	report, err := dc.RecoverStartup(ctx)
	if err != nil || report.Scanned != 1 || report.Closed != 1 || report.Failed != 0 {
		t.Fatalf("提交记录应收口 1 条: %+v err=%v", report, err)
	}
	var got struct {
		Status       int
		ErrorMessage sql.NullString
	}
	if err := f.db.Raw("SELECT status, error_message FROM task WHERE id = ?", 777).Scan(&got).Error; err != nil {
		t.Fatalf("查询任务行失败: %v", err)
	}
	if got.Status != 7 || !got.ErrorMessage.Valid || got.ErrorMessage.String != downloadCommit.InterruptedBeforeCommitMessage {
		t.Fatalf("待提交轮次应写中断失败终态，实际 %+v", got)
	}
	if _, err := downloadCommit.NewRepository(f.db).GetByTaskID(ctx, 777); !errors.Is(err, downloadCommit.ErrRecordNotFound) {
		t.Fatalf("收口后提交记录应删除: %v", err)
	}
}

// parseIDs 解析 JSON ID 数组（测试断言用）
func parseIDs(t *testing.T, s string) []int64 {
	t.Helper()
	var ids []int64
	if err := json.Unmarshal([]byte(s), &ids); err != nil {
		t.Fatalf("解析确认集失败: %v", err)
	}
	return ids
}

// TestJournalPrepareCommitCompensationForPendingRecordAllowsCommitted 下载提交记录仍 pending
// 时关联的替换操作即使是 committed（局部软删已落库）仍须转入补偿（整笔业务事务未提交）；
// done 仍拒绝。
func TestJournalPrepareCommitCompensationForPendingRecordAllowsCommitted(t *testing.T) {
	f := newJournalFixture(t)
	ctx := context.Background()
	f.insertJournalRow(t, "op-committed-pending", entity.StageMutationCommitted, 1, "store/work/x.png", f.workDir, nil, "", 1)
	if err := f.journal.PrepareCommitCompensationForPendingRecord(ctx, []string{"op-committed-pending"}); err != nil {
		t.Fatalf("pending 下载记录关联的 committed 替换操作应可转入补偿: %v", err)
	}
	if row := f.journalRow(t, "op-committed-pending"); row.Stage != string(entity.StageMutationCompensating) {
		t.Fatalf("committed 操作应转 compensating，实际 %s", row.Stage)
	}
	f.insertJournalRow(t, "op-done-pending", entity.StageMutationDone, 1, "store/work/y.png", f.workDir, nil, "", 1)
	if err := f.journal.PrepareCommitCompensationForPendingRecord(ctx, []string{"op-done-pending"}); err == nil {
		t.Fatal("done 操作仍应拒绝转入补偿")
	}
}
