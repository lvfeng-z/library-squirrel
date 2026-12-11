package plugin

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	entity "github.com/library-squirrel/backend/base/model/entity"
	pluginsdktransport "github.com/lvfeng-z/library-squirrel-sdk/transport"
)

// 本文件覆盖同一插件两条改动操作交错：先到的操作用可阻塞的备份替身停在安装核心两次
// 写库之间（首次落库之后、备份引用回写之前），再从主协程发起后到的操作。停点到达即证明
// 先到操作已持有操作占位；全程信号握手推进，不用 sleeps 猜时序。

// interleaveOldBackupID 交错用例预置的旧备份清单行 ID（换版直清的断言目标）
const interleaveOldBackupID int64 = 100

// interleaveRepo 交错用例假仓储：内存行表实现升级/修复链触达的读写方法；
// saveCalls/updatesCalls/markUninstalledCalls 记录对应写路径调用计数——被拒的后到操作
// 不得触达写库（计数保持停点处的期望值）
type interleaveRepo struct {
	Repository           // 未实现方法经嵌入的 nil 接口 panic（测试分支不应触达）
	byPublicId           map[string]*entity.Plugin
	saveCalls            int
	updatesCalls         int
	markUninstalledCalls int
}

func (r *interleaveRepo) GetByPublicId(ctx context.Context, publicId string) (*entity.Plugin, error) {
	return r.byPublicId[publicId], nil
}

func (r *interleaveRepo) Save(ctx context.Context, plugin *entity.Plugin) error {
	r.saveCalls++
	r.byPublicId[plugin.PublicID.String] = plugin
	return nil
}

func (r *interleaveRepo) Updates(ctx context.Context, plugin *entity.Plugin) error {
	r.updatesCalls++
	r.byPublicId[plugin.PublicID.String] = plugin
	return nil
}

func (r *interleaveRepo) MarkUninstalledAndClearBackup(ctx context.Context, publicId string, expectedBackupId int64) error {
	r.markUninstalledCalls++
	row := r.byPublicId[publicId]
	if row == nil {
		return ErrPluginNotFound
	}
	row.Uninstalled = sql.NullBool{Bool: true, Valid: true}
	row.BackupID = sql.NullInt64{}
	return nil
}

// blockingBackupProvider 可阻塞的备份替身：CreateBackup 进入时发进入信号并阻塞至放行，
// 把先到的安装类操作停在安装核心两次写库之间；rows 记录在场备份、deleted 记录已删备份、
// resolve 提供备份 ID 到安装包路径的解析（修复入口按行内备份引用解析安装包用）
type blockingBackupProvider struct {
	BackupProvider // 未实现方法经嵌入的 nil 接口 panic（测试分支不应触达）
	entered        chan struct{}
	release        chan struct{}
	nextID         int64
	rows           map[int64]*entity.Backup
	deleted        []int64
	resolve        map[int64]string
}

func (p *blockingBackupProvider) CreateBackup(ctx context.Context, sourcePath string) (*entity.Backup, error) {
	p.entered <- struct{}{}
	<-p.release
	p.nextID++
	row := entity.NewBackup()
	row.SetID(p.nextID)
	row.FileName = sql.NullString{String: sourcePath, Valid: true}
	p.rows[row.GetID()] = row
	return row, nil
}

func (p *blockingBackupProvider) DeleteBackup(ctx context.Context, id int64) error {
	p.deleted = append(p.deleted, id)
	delete(p.rows, id)
	return nil
}

func (p *blockingBackupProvider) ResolveBackupPathById(ctx context.Context, backupId int64) (string, error) {
	return p.resolve[backupId], nil
}

// newInterleaveService 交错用例装配：假仓储 + 可阻塞备份替身 + 预置已装插件（bundled 来源、
// 已信任、旧备份引用、安装目录指向不存在路径——停用链的目录删除对缺失路径仅告警）与
// 指向 targetZip 的 available 升级待办
func newInterleaveService(t *testing.T, publicId, targetZip string) (*Service, *interleaveRepo, *blockingBackupProvider) {
	t.Helper()
	row := entity.NewPlugin()
	row.PublicID = ns(publicId)
	row.Name = ns("交错插件")
	row.Version = ns("1.0.0")
	row.BuildID = ns("old-build")
	row.Source = ns(SourceBundled)
	row.SourceDetail = ns(targetZip)
	row.ContractVersion = sql.NullInt64{Int64: int64(pluginsdktransport.ContractVersion), Valid: true}
	row.Uninstalled = sql.NullBool{Bool: false, Valid: true}
	row.Trusted = sql.NullBool{Bool: true, Valid: true}
	row.BackupID = sql.NullInt64{Int64: interleaveOldBackupID, Valid: true}
	row.RootPath = ns("plugin/package/nonexistent/0.0.0")

	repo := &interleaveRepo{byPublicId: map[string]*entity.Plugin{publicId: row}}
	backup := &blockingBackupProvider{
		entered: make(chan struct{}),
		release: make(chan struct{}),
		rows:    map[int64]*entity.Backup{},
		resolve: map[int64]string{interleaveOldBackupID: targetZip},
	}
	svc := NewService(repo, backup)
	svc.recordPending(&pendingUpgradeEntry{
		PublicID:      publicId,
		PluginName:    "交错插件",
		TargetVersion: "1.1.0",
		TargetBuildID: "new-build",
		Kind:          PendingKindAvailable,
		Source:        SourceBundled,
		PackagePath:   targetZip,
	})
	return svc, repo, backup
}

// assertOpRejected 断言后到的操作被占位拒绝：错误可判定为「插件操作进行中」且文案为
// 「该插件正在{先到操作名}，请等{先到操作名}完成后再试」
func assertOpRejected(t *testing.T, err error, firstOp string) {
	t.Helper()
	if !errors.Is(err, ErrPluginOperationInProgress) {
		t.Fatalf("后到操作应被占位拒绝（ErrPluginOperationInProgress）, got %v", err)
	}
	if !strings.Contains(err.Error(), "该插件正在"+firstOp+"，请等"+firstOp+"完成后再试") {
		t.Fatalf("拒绝文案应为「该插件正在%s，请等%s完成后再试」, got %q", firstOp, firstOp, err.Error())
	}
}

// TestUpgradeUninstallInterleave 升级×卸载：升级停在安装核心两次写库之间，卸载立即被拒
// （未触达卸载标记）；升级完成后记录为未卸载、版本为新版、备份引用指向在场新备份且旧备份被直清
func TestUpgradeUninstallInterleave(t *testing.T) {
	const pid = "com.interleave.uninstall"
	ctx := context.Background()
	zipPath := writePluginZip(t, availableManifest(pid, "new-build"))
	svc, repo, backup := newInterleaveService(t, pid, zipPath)

	done := make(chan error, 1)
	go func() {
		_, _, err := svc.ApplyPendingUpgrade(ctx, pid)
		done <- err
	}()
	waitOpSignal(t, backup.entered, "升级进入备份创建")

	assertOpRejected(t, svc.Uninstall(ctx, pid), opNameUpgrade)
	if repo.markUninstalledCalls != 0 {
		t.Fatalf("被拒的卸载不应触达卸载标记, got %d 次", repo.markUninstalledCalls)
	}
	// 停点位于两次写库之间：首次落库已发生、备份引用回写未发生
	if repo.saveCalls != 1 || repo.updatesCalls != 0 {
		t.Fatalf("停点应位于安装核心两次写库之间, save=%d updates=%d", repo.saveCalls, repo.updatesCalls)
	}

	close(backup.release)
	if err := waitOpResult(t, done, "升级完成"); err != nil {
		t.Fatalf("升级应成功完成: %v", err)
	}

	row := repo.byPublicId[pid]
	if row == nil {
		t.Fatal("升级完成后插件记录应在场")
	}
	if !row.Uninstalled.Valid || row.Uninstalled.Bool {
		t.Fatalf("升级完成后记录应为未卸载, got %+v", row.Uninstalled)
	}
	if !row.Version.Valid || row.Version.String != "1.1.0" {
		t.Fatalf("升级完成后版本应为新版 1.1.0, got %+v", row.Version)
	}
	if !row.BackupID.Valid || row.BackupID.Int64 == 0 {
		t.Fatalf("升级完成后备份引用应有效, got %+v", row.BackupID)
	}
	if _, ok := backup.rows[row.BackupID.Int64]; !ok {
		t.Fatalf("备份引用 %d 应指向在场的备份", row.BackupID.Int64)
	}
	if row.BackupID.Int64 == interleaveOldBackupID {
		t.Fatal("新备份引用不应仍指向旧备份")
	}
	if len(backup.deleted) != 1 || backup.deleted[0] != interleaveOldBackupID {
		t.Fatalf("换版应直清旧备份 %d, got %v", interleaveOldBackupID, backup.deleted)
	}
}

// TestUpgradeUntrustInterleave 升级×取消信任：同一停点，取消信任立即被拒（未触达信任写库）；
// 升级完成后记录仍为已信任
func TestUpgradeUntrustInterleave(t *testing.T) {
	const pid = "com.interleave.untrust"
	ctx := context.Background()
	zipPath := writePluginZip(t, availableManifest(pid, "new-build"))
	svc, repo, backup := newInterleaveService(t, pid, zipPath)

	done := make(chan error, 1)
	go func() {
		_, _, err := svc.ApplyPendingUpgrade(ctx, pid)
		done <- err
	}()
	waitOpSignal(t, backup.entered, "升级进入备份创建")

	_, _, err := svc.SetTrusted(ctx, pid, false, false)
	assertOpRejected(t, err, opNameUpgrade)
	if repo.saveCalls != 1 {
		t.Fatalf("被拒的取消信任不应触达信任写库（停点处仅首次落库）, save=%d", repo.saveCalls)
	}

	close(backup.release)
	if err := waitOpResult(t, done, "升级完成"); err != nil {
		t.Fatalf("升级应成功完成: %v", err)
	}

	row := repo.byPublicId[pid]
	if row == nil || !row.Trusted.Valid || !row.Trusted.Bool {
		t.Fatalf("升级完成后记录应仍为已信任, got %+v", row.Trusted)
	}
}

// TestUpgradeRestoreInterleave 升级×重新提示：同一停点，重新提示立即被拒——拒绝发生在其
// 清拒绝标记与重建待办之前（未触达写库）；升级完成后待办已删、无残留
func TestUpgradeRestoreInterleave(t *testing.T) {
	const pid = "com.interleave.restore"
	ctx := context.Background()
	zipPath := writePluginZip(t, availableManifest(pid, "new-build"))
	svc, repo, backup := newInterleaveService(t, pid, zipPath)

	done := make(chan error, 1)
	go func() {
		_, _, err := svc.ApplyPendingUpgrade(ctx, pid)
		done <- err
	}()
	waitOpSignal(t, backup.entered, "升级进入备份创建")

	_, err := svc.RestorePendingUpgrade(ctx, pid)
	assertOpRejected(t, err, opNameUpgrade)
	if repo.saveCalls != 1 {
		t.Fatalf("被拒的重新提示不应触达清标记写库（停点处仅首次落库）, save=%d", repo.saveCalls)
	}

	close(backup.release)
	if err := waitOpResult(t, done, "升级完成"); err != nil {
		t.Fatalf("升级应成功完成: %v", err)
	}

	// 待办已删、无残留：升级成功消费待办，被拒的重新提示未重建任何条目
	if pending := svc.GetPendingUpgrades(ctx); len(pending) != 0 {
		t.Fatalf("升级完成后待办应已删除且无残留, got %+v", pending)
	}
}

// TestUpgradeReinstallInterleave 升级×修复：同一停点，第二条重装流程（修复）立即被拒；
// 升级完成后写库次数为安装核心的两次（被拒的修复未追加写库）
func TestUpgradeReinstallInterleave(t *testing.T) {
	const pid = "com.interleave.upgraderepair"
	ctx := context.Background()
	zipPath := writePluginZip(t, availableManifest(pid, "new-build"))
	svc, repo, backup := newInterleaveService(t, pid, zipPath)

	done := make(chan error, 1)
	go func() {
		_, _, err := svc.ApplyPendingUpgrade(ctx, pid)
		done <- err
	}()
	waitOpSignal(t, backup.entered, "升级进入备份创建")

	_, _, err := svc.ReinstallFromPath(ctx, pid, zipPath)
	assertOpRejected(t, err, opNameUpgrade)

	close(backup.release)
	if err := waitOpResult(t, done, "升级完成"); err != nil {
		t.Fatalf("升级应成功完成: %v", err)
	}
	if repo.saveCalls != 1 || repo.updatesCalls != 1 {
		t.Fatalf("被拒的修复不应追加写库, save=%d updates=%d", repo.saveCalls, repo.updatesCalls)
	}
}

// TestReinstallReinstallInterleave 修复×修复：第一条重装流程（按行内备份引用解析安装包后
// 换版）停在备份创建处，第二条重装流程立即被拒（文案带「修复」）；第一条完成后正常返回
func TestReinstallReinstallInterleave(t *testing.T) {
	const pid = "com.interleave.repairtwice"
	ctx := context.Background()
	zipPath := writePluginZip(t, availableManifest(pid, "new-build"))
	svc, _, backup := newInterleaveService(t, pid, zipPath)

	done := make(chan error, 1)
	go func() {
		_, _, err := svc.Reinstall(ctx, pid)
		done <- err
	}()
	waitOpSignal(t, backup.entered, "修复进入备份创建")

	_, _, err := svc.ReinstallFromPath(ctx, pid, zipPath)
	assertOpRejected(t, err, opNameRepair)

	close(backup.release)
	if err := waitOpResult(t, done, "修复完成"); err != nil {
		t.Fatalf("修复应成功完成: %v", err)
	}
}
