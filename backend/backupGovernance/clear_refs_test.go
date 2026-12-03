package backupGovernance

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/library-squirrel/backend/backup"
	domain "github.com/library-squirrel/backend/base/model/entity"
	"github.com/library-squirrel/backend/database"
	"github.com/library-squirrel/backend/migration"
	"github.com/library-squirrel/backend/persistentStore"
	"github.com/library-squirrel/backend/plugin"

	"gorm.io/gorm"
)

// recordingReferencer 记录清列调用的引用方替身（failOnce 非空时首调失败一次，模拟任一引用方清理失败）
type recordingReferencer struct {
	name     string
	cleared  [][]int64
	failOnce error
}

func (r *recordingReferencer) Name() string { return r.name }
func (r *recordingReferencer) ListReferencedBackupIDs(ctx context.Context) ([]int64, error) {
	return nil, nil
}
func (r *recordingReferencer) ClearBackupRefsByBackupIDs(ctx context.Context, ids []int64) error {
	if r.failOnce != nil {
		err := r.failOnce
		r.failOnce = nil
		return err
	}
	r.cleared = append(r.cleared, ids)
	return nil
}

// newConfirmTestEnv 缺失确认链测试环境：内存库 + 真实 backup/persistentStore/plugin 服务 +
// 治理服务（引用方 = 真实作品存储与插件 + 注入替身，事务执行器为生产同构的 ctx 传 tx 适配）。
// 真实插件仓储清列已走 ctx 事务句柄，单连接内存库上并入确认事务不自锁
func newConfirmTestEnv(t *testing.T, extra ...BackupReferencer) (*Service, *backup.Service, *persistentStore.Service, *plugin.Service, *gorm.DB, string) {
	t.Helper()
	if testing.Short() {
		t.Skip("内存 SQLite 依赖 CGO")
	}
	db, err := migration.OpenTestDB()
	if err != nil {
		t.Skipf("环境无 CGO SQLite，跳过: %v", err)
	}
	if err := db.AutoMigrate(&domain.Backup{}, &domain.PersistentStore{}, &domain.Plugin{}); err != nil {
		t.Fatalf("迁移测试实体失败: %v", err)
	}
	workDir := t.TempDir()
	backupSvc := backup.NewService(backup.NewRepository(db), func() string { return workDir })
	psSvc := persistentStore.NewService(persistentStore.NewRepository(db), backupSvc, func() string { return workDir })
	pluginSvc := plugin.NewService(plugin.NewRepository(db), nil)
	svc := NewService(
		backupSvc,
		append([]BackupReferencer{psSvc, pluginSvc}, extra...),
		&stubRetention{days: 7},
	)
	svc.SetMissingConfirmTx(&ctxTxAdapter{db: db})
	return svc, backupSvc, psSvc, pluginSvc, db, workDir
}

// ctxTxAdapter 与生产 dbTransactorAdapter 同构的事务执行器：事务 DB 经 ctx 传递
type ctxTxAdapter struct {
	db *gorm.DB
}

func (a *ctxTxAdapter) ExecInTransaction(ctx context.Context, fn func(ctx context.Context) error) error {
	return a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return fn(context.WithValue(ctx, database.TxKey, tx))
	})
}

// deleteBackupFileOnDisk 直接删除备份文件（模拟外部真实缺失——不经 backup.Service，
// 保持清单行与引用不动）
func deleteBackupFileOnDisk(t *testing.T, backupSvc *backup.Service, row *domain.Backup) {
	t.Helper()
	if err := os.Remove(backupSvc.GetBackupPath(row)); err != nil {
		t.Fatalf("删除备份文件失败: %v", err)
	}
}

// TestConfirmMissingTrueMissingMultiRef 真实缺失 + 多业务引用（真实作品存储与插件引用方）：
// 确认后引用双清、清单行删除
func TestConfirmMissingTrueMissingMultiRef(t *testing.T) {
	svc, backupSvc, _, _, db, workDir := newConfirmTestEnv(t)
	ctx := context.Background()

	row := makeBackup(t, backupSvc, db, workDir, 0)
	store := makeStoreRow(t, db, "store/work/confirm.mp4")
	softDeleteStoreWithRef(t, db, store.GetID(), row.GetID())
	pRow := makePluginRow(t, db, row.GetID(), false)
	deleteBackupFileOnDisk(t, backupSvc, row)

	if err := svc.ConfirmMissingBackup(ctx, row.GetID()); err != nil {
		t.Fatalf("确认缺失失败: %v", err)
	}
	if backupExists(t, db, row.GetID()) {
		t.Fatal("真实缺失确认后清单行应已删除")
	}
	if got := readStoreRow(t, db, store.GetID()).BackupID; got.Valid {
		t.Fatalf("作品存储引用未清: backup_id=%+v", got)
	}
	if got := readPluginRow(t, db, pRow.GetID()).BackupID; got.Valid {
		t.Fatalf("插件引用未清: backup_id=%+v", got)
	}
}

// TestConfirmMissingTxRollbackKeepsPluginRef 事务回滚引用还原锁死断言：排在失败引用方之前的
// 真实插件引用方已在事务内清列，回滚后必须还原原值（清列实现不走 ctx 事务句柄时此断言必红）
func TestConfirmMissingTxRollbackKeepsPluginRef(t *testing.T) {
	fake := &recordingReferencer{name: "替身业务", failOnce: fmt.Errorf("FOREIGN KEY constraint failed")}
	svc, backupSvc, _, _, db, workDir := newConfirmTestEnv(t, fake)
	ctx := context.Background()

	row := makeBackup(t, backupSvc, db, workDir, 0)
	pRow := makePluginRow(t, db, row.GetID(), false)
	deleteBackupFileOnDisk(t, backupSvc, row)

	if err := svc.ConfirmMissingBackup(ctx, row.GetID()); err == nil {
		t.Fatal("替身引用方失败应返回错误")
	}
	if got := readPluginRow(t, db, pRow.GetID()).BackupID; !got.Valid || got.Int64 != row.GetID() {
		t.Fatalf("事务回滚后插件引用应还原原值 %d，实际 %+v", row.GetID(), got)
	}
	if !backupExists(t, db, row.GetID()) {
		t.Fatal("事务回滚后清单行应保留")
	}

	// 失败项重新确认：整链成功后插件引用清空
	if err := svc.ConfirmMissingBackup(ctx, row.GetID()); err != nil {
		t.Fatalf("重新确认应成功: %v", err)
	}
	if got := readPluginRow(t, db, pRow.GetID()).BackupID; got.Valid {
		t.Fatalf("重新确认成功后插件引用应清空: backup_id=%+v", got)
	}
}

// TestConfirmMissingFalseAlarmKeepsFile 误报守卫：文件在位的缺失确认不删记录、不清引用、
// 不动磁盘文件，按幂等成功结束提示
func TestConfirmMissingFalseAlarmKeepsFile(t *testing.T) {
	svc, backupSvc, _, _, db, workDir := newConfirmTestEnv(t)
	ctx := context.Background()

	row := makeBackup(t, backupSvc, db, workDir, 0)
	store := makeStoreRow(t, db, "store/work/false-alarm.mp4")
	softDeleteStoreWithRef(t, db, store.GetID(), row.GetID())
	pRow := makePluginRow(t, db, row.GetID(), false)
	// 文件保持原始内容在位（makeBackup 复制入 backup/）

	if err := svc.ConfirmMissingBackup(ctx, row.GetID()); err != nil {
		t.Fatalf("文件在位的确认应幂等成功（结束误报提示）: %v", err)
	}
	if !backupExists(t, db, row.GetID()) {
		t.Fatal("文件在位时清单行不得删除")
	}
	absPath := backupSvc.GetBackupPath(row)
	if _, err := os.Stat(absPath); err != nil {
		t.Fatalf("确认链不得触碰磁盘文件，文件应仍在 %s: %v", absPath, err)
	}
	if got := readStoreRow(t, db, store.GetID()).BackupID; !got.Valid || got.Int64 != row.GetID() {
		t.Fatalf("文件在位时引用不得清除: backup_id=%+v", got)
	}
	if got := readPluginRow(t, db, pRow.GetID()).BackupID; !got.Valid || got.Int64 != row.GetID() {
		t.Fatalf("文件在位时插件引用不得清除: backup_id=%+v", got)
	}
}

// TestConfirmMissingIdempotentAndRepeat 清单行不存在的确认幂等成功；同一行重复确认（第二次
// 行已删）同样幂等成功
func TestConfirmMissingIdempotentAndRepeat(t *testing.T) {
	svc, backupSvc, _, _, db, workDir := newConfirmTestEnv(t)
	ctx := context.Background()

	if err := svc.ConfirmMissingBackup(ctx, 424242); err != nil {
		t.Fatalf("不存在的清单行确认应幂等成功: %v", err)
	}
	row := makeBackup(t, backupSvc, db, workDir, 0)
	deleteBackupFileOnDisk(t, backupSvc, row)
	if err := svc.ConfirmMissingBackup(ctx, row.GetID()); err != nil {
		t.Fatalf("首次确认失败: %v", err)
	}
	if err := svc.ConfirmMissingBackup(ctx, row.GetID()); err != nil {
		t.Fatalf("重复确认（行已删）应幂等成功: %v", err)
	}
}

// TestConfirmMissingTxRollbackReferencerFailure 事务中途失败：替身引用方清理失败 → 整体回滚，
// 清单行保留、作品存储引用还原，重新确认可成功（失败项可重试语义）
func TestConfirmMissingTxRollbackReferencerFailure(t *testing.T) {
	fake := &recordingReferencer{name: "替身业务", failOnce: fmt.Errorf("FOREIGN KEY constraint failed")}
	svc, backupSvc, _, _, db, workDir := newConfirmTestEnv(t, fake)
	ctx := context.Background()

	row := makeBackup(t, backupSvc, db, workDir, 0)
	store := makeStoreRow(t, db, "store/work/rollback.mp4")
	softDeleteStoreWithRef(t, db, store.GetID(), row.GetID())
	deleteBackupFileOnDisk(t, backupSvc, row)

	err := svc.ConfirmMissingBackup(ctx, row.GetID())
	if err == nil {
		t.Fatal("引用方清理失败应返回错误")
	}
	if !strings.Contains(err.Error(), "FOREIGN KEY constraint failed") {
		t.Fatalf("错误应携带引用方失败原因，实际 %v", err)
	}
	if !backupExists(t, db, row.GetID()) {
		t.Fatal("事务回滚后清单行应保留")
	}
	if got := readStoreRow(t, db, store.GetID()).BackupID; !got.Valid || got.Int64 != row.GetID() {
		t.Fatalf("事务回滚后作品存储引用应还原: backup_id=%+v", got)
	}

	// 失败项重新确认：替身恢复后整链成功
	if err := svc.ConfirmMissingBackup(ctx, row.GetID()); err != nil {
		t.Fatalf("重新确认应成功: %v", err)
	}
	if backupExists(t, db, row.GetID()) {
		t.Fatal("重新确认成功后清单行应删除")
	}
	if got := readStoreRow(t, db, store.GetID()).BackupID; got.Valid {
		t.Fatalf("重新确认成功后引用应清除: backup_id=%+v", got)
	}
}

// TestConfirmMissingUnverifiableKeepsRecord 无法核验（保管路径非法致 Stat 报非缺失错误）：
// 保留记录并返回诊断错误，不触达引用方
func TestConfirmMissingUnverifiableKeepsRecord(t *testing.T) {
	svc, backupSvc, _, _, db, workDir := newConfirmTestEnv(t)
	ctx := context.Background()

	row := makeBackup(t, backupSvc, db, workDir, 0)
	// 篡改保管路径为含 NUL 的非法路径：Stat 报路径非法（非缺失），核验三态落入「无法核验」
	if err := db.Exec("UPDATE backup SET file_path = ? WHERE id = ?", "backup/2026/12/03/bad\x00name.mp4", row.GetID()).Error; err != nil {
		t.Fatalf("篡改保管路径失败: %v", err)
	}

	err := svc.ConfirmMissingBackup(ctx, row.GetID())
	if err == nil {
		t.Fatal("无法核验应返回诊断错误")
	}
	if strings.Contains(err.Error(), "重新确认") {
		t.Fatalf("无法核验的错误不应是并发改动语义，实际 %v", err)
	}
	if !backupExists(t, db, row.GetID()) {
		t.Fatal("无法核验时清单行必须保留")
	}
}

// TestConfirmMissingPathChangedBySync 确认与核验之间的路径更新防护：清单行路径已被移动同步
// 指向新位置（文件在位）时，按旧路径核验不误清新记录——确认按最新路径核验为在位，幂等成功保留
func TestConfirmMissingPathChangedBySync(t *testing.T) {
	svc, backupSvc, _, _, db, workDir := newConfirmTestEnv(t)
	ctx := context.Background()

	row := makeBackup(t, backupSvc, db, workDir, 0)
	oldPath := row.FilePath.String
	// 模拟移动同步：文件被移回新位置且行路径跟随更新（旧路径已空，删除事件按旧路径上报）
	newRel := filepath.ToSlash(filepath.Join(filepath.Dir(oldPath), "synced.mp4"))
	if err := os.Rename(backupSvc.GetBackupPath(row), filepath.Join(workDir, filepath.FromSlash(newRel))); err != nil {
		t.Fatalf("移动备份文件失败: %v", err)
	}
	if err := db.Exec("UPDATE backup SET file_path = ? WHERE id = ?", newRel, row.GetID()).Error; err != nil {
		t.Fatalf("同步清单行路径失败: %v", err)
	}

	if err := svc.ConfirmMissingBackup(ctx, row.GetID()); err != nil {
		t.Fatalf("按最新路径核验为在位应幂等成功: %v", err)
	}
	if !backupExists(t, db, row.GetID()) {
		t.Fatal("路径已同步更新的有效清单行不得按旧路径核验误清")
	}
}

// TestConfirmMissingInTxPathChangedGuard 事务内段并发守卫（白盒）：核验时点与事务开启之间
// 清单行路径被并发改动时拒绝删除并要求重新确认
func TestConfirmMissingInTxPathChangedGuard(t *testing.T) {
	svc, backupSvc, _, _, db, workDir := newConfirmTestEnv(t)
	ctx := context.Background()

	row := makeBackup(t, backupSvc, db, workDir, 0)
	deleteBackupFileOnDisk(t, backupSvc, row)
	verified := *row
	// 模拟并发改动：核验后、事务内重读前，行路径被更新
	if err := db.Exec("UPDATE backup SET file_path = ? WHERE id = ?", "backup/2026/12/03/moved-by-other.mp4", row.GetID()).Error; err != nil {
		t.Fatalf("模拟并发改动失败: %v", err)
	}

	if err := svc.confirmMissingInTx(ctx, row.GetID(), &verified); err == nil {
		t.Fatal("清单行核验后被并发改动应拒绝删除")
	}
	if !backupExists(t, db, row.GetID()) {
		t.Fatal("并发改动守卫应保留清单行")
	}
}
