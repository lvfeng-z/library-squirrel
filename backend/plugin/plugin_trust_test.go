package plugin

import (
	"context"
	"database/sql"
	"testing"

	entity "github.com/library-squirrel/backend/base/model/entity"
	pluginsdktransport "github.com/lvfeng-z/library-squirrel-sdk/transport"
)

// 本文件覆盖修复保持原信任状态（方案第四节）：重装时信任取原插件记录的值——已信任/未信任
// 的第三方插件经「自动修复」（Reinstall）与「选择安装包修复」（ReinstallFromPath）重装后
// 信任状态与修复前相同；捆绑来源强制已信任（现规则不变）；全新安装不经本文件（仍用调用方
// 传来的知情同意结果）。

// trustOldBackupID 信任矩阵用例预置的旧备份清单行 ID（Reinstall 按行内引用解析安装包）
const trustOldBackupID int64 = 300

// trustBackupProvider 信任矩阵用例的备份替身：同步创建/删除/解析，无阻塞接缝
// （阻塞接缝属 lifecycle_interleave_test.go 的交错用例）
type trustBackupProvider struct {
	BackupProvider // 未实现方法经嵌入的 nil 接口 panic（测试分支不应触达）
	nextID         int64
	deleted        []int64
	resolve        map[int64]string
}

func (p *trustBackupProvider) CreateBackup(ctx context.Context, sourcePath string) (*entity.Backup, error) {
	p.nextID++
	row := entity.NewBackup()
	row.SetID(p.nextID)
	p.resolve[row.GetID()] = sourcePath
	return row, nil
}

func (p *trustBackupProvider) DeleteBackup(ctx context.Context, id int64) error {
	p.deleted = append(p.deleted, id)
	delete(p.resolve, id)
	return nil
}

func (p *trustBackupProvider) ResolveBackupPathById(ctx context.Context, backupId int64) (string, error) {
	return p.resolve[backupId], nil
}

// newTrustService 信任矩阵用例装配：假仓储（复用交错用例的内存行表）+ 同步备份替身 +
// 预置指定来源与信任值的已装插件（旧备份引用指向 targetZip，安装目录指向不存在路径——
// 停用链的目录删除对缺失路径仅告警）
func newTrustService(t *testing.T, publicId, source string, trusted bool, targetZip string) (*Service, *interleaveRepo) {
	t.Helper()
	row := entity.NewPlugin()
	row.PublicID = ns(publicId)
	row.Name = ns("信任矩阵插件")
	row.Version = ns("1.0.0")
	row.Source = ns(source)
	row.SourceDetail = ns(targetZip)
	row.ContractVersion = sql.NullInt64{Int64: int64(pluginsdktransport.ContractVersion), Valid: true}
	row.Uninstalled = sql.NullBool{Bool: false, Valid: true}
	row.Trusted = sql.NullBool{Bool: trusted, Valid: true}
	row.BackupID = sql.NullInt64{Int64: trustOldBackupID, Valid: true}
	row.RootPath = ns("plugin/package/nonexistent/0.0.0")

	repo := &interleaveRepo{byPublicId: map[string]*entity.Plugin{publicId: row}}
	backup := &trustBackupProvider{resolve: map[int64]string{trustOldBackupID: targetZip}}
	return NewService(repo, backup), repo
}

// TestResolveReinstallContext 重装上下文解析：来源沿用原插件记录（NULL 兜底 local），
// 信任取原记录的值（bundled 强制信任，第三方沿用原记录值）
func TestResolveReinstallContext(t *testing.T) {
	tests := []struct {
		name        string
		source      sql.NullString
		trusted     bool
		wantSource  string
		wantTrusted bool
	}{
		{"bundled 原记录未信任仍强制信任", sql.NullString{String: SourceBundled, Valid: true}, false, SourceBundled, true},
		{"bundled 原记录已信任仍信任", sql.NullString{String: SourceBundled, Valid: true}, true, SourceBundled, true},
		{"local 沿用原记录已信任", sql.NullString{String: SourceLocal, Valid: true}, true, SourceLocal, true},
		{"local 沿用原记录未信任", sql.NullString{String: SourceLocal, Valid: true}, false, SourceLocal, false},
		{"NULL 来源兜底 local + 原记录未信任", sql.NullString{}, false, SourceLocal, false},
		{"url 来源沿用 + 原记录已信任", sql.NullString{String: SourceURL, Valid: true}, true, SourceURL, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := resolveReinstallContext(tt.source, tt.trusted)
			if got.Source != tt.wantSource || got.Trusted != tt.wantTrusted {
				t.Errorf("resolveReinstallContext(%+v, %v) = {Source:%s, Trusted:%v}, want {Source:%s, Trusted:%v}",
					tt.source, tt.trusted, got.Source, got.Trusted, tt.wantSource, tt.wantTrusted)
			}
		})
	}
}

// TestReinstallPreservesTrust 自动修复（Reinstall）保持原信任状态：第三方已信任/未信任重装后
// 信任与修复前相同，捆绑来源强制已信任；重装实际发生（版本换到新包版本、备份引用更新）
func TestReinstallPreservesTrust(t *testing.T) {
	tests := []struct {
		name        string
		source      string
		trusted     bool
		wantTrusted bool
	}{
		{"第三方已信任修复后仍已信任", SourceLocal, true, true},
		{"第三方未信任修复后仍未信任", SourceLocal, false, false},
		{"捆绑来源强制已信任", SourceBundled, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			const pid = "com.trust.reinstall"
			ctx := context.Background()
			zipPath := writePluginZip(t, availableManifest(pid, "trust-build"))
			svc, repo := newTrustService(t, pid, tt.source, tt.trusted, zipPath)

			_, degraded, err := svc.Reinstall(ctx, pid)
			if err != nil {
				t.Fatalf("重装应成功: %v", err)
			}
			if degraded != "" {
				t.Fatalf("信任保持用例不应出现激活降级文案: %q", degraded)
			}

			row := repo.byPublicId[pid]
			if row == nil {
				t.Fatal("重装后插件记录应在场")
			}
			if !row.Trusted.Valid || row.Trusted.Bool != tt.wantTrusted {
				t.Fatalf("修复后信任状态应为 %v, got %+v", tt.wantTrusted, row.Trusted)
			}
			// 重装确实发生：版本换到新包版本、备份引用不再指向旧备份
			if !row.Version.Valid || row.Version.String != "1.1.0" {
				t.Fatalf("重装后版本应为新包版本 1.1.0, got %+v", row.Version)
			}
			if row.BackupID.Valid && row.BackupID.Int64 == trustOldBackupID {
				t.Fatal("重装后备份引用不应仍指向旧备份")
			}
		})
	}
}

// TestReinstallFromPathPreservesTrust 选择安装包修复（ReinstallFromPath）保持原信任状态：
// 换上新安装包重装，第三方已信任/未信任修复后信任与修复前相同，捆绑来源强制已信任
func TestReinstallFromPathPreservesTrust(t *testing.T) {
	tests := []struct {
		name        string
		source      string
		trusted     bool
		wantTrusted bool
	}{
		{"第三方已信任修复后仍已信任", SourceLocal, true, true},
		{"第三方未信任修复后仍未信任", SourceLocal, false, false},
		{"捆绑来源强制已信任", SourceBundled, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			const pid = "com.trust.reinstallfrompath"
			ctx := context.Background()
			zipPath := writePluginZip(t, availableManifest(pid, "trust-build"))
			svc, repo := newTrustService(t, pid, tt.source, tt.trusted, zipPath)

			_, degraded, err := svc.ReinstallFromPath(ctx, pid, zipPath)
			if err != nil {
				t.Fatalf("重装应成功: %v", err)
			}
			if degraded != "" {
				t.Fatalf("信任保持用例不应出现激活降级文案: %q", degraded)
			}

			row := repo.byPublicId[pid]
			if row == nil {
				t.Fatal("重装后插件记录应在场")
			}
			if !row.Trusted.Valid || row.Trusted.Bool != tt.wantTrusted {
				t.Fatalf("修复后信任状态应为 %v, got %+v", tt.wantTrusted, row.Trusted)
			}
			if !row.Version.Valid || row.Version.String != "1.1.0" {
				t.Fatalf("重装后版本应为新包版本 1.1.0, got %+v", row.Version)
			}
		})
	}
}
