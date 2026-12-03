package fsmonitor

import (
	"context"
	"os"

	"github.com/library-squirrel/backend/base/logger"
	"github.com/library-squirrel/backend/storeRegistry"
)

// ChangeDomain 变更所属的监控域：store 域（persistent_store 资源文件）与 backup 域
// （backup 保管清单行文件）分立关联与修复策略，共用事件源/确认流/修复队列
type ChangeDomain int

const (
	// DomainStore persistent_store 资源文件域（默认零值，既有全部语义变更的所属域）
	DomainStore ChangeDomain = iota
	// DomainBackup backup 保管清单行文件域
	DomainBackup
)

// BackupRecord backup 保管清单行的精简视图（由 BackupReader 返回，避免关联层依赖 domain 实体）
type BackupRecord struct {
	ID       int64
	FilePath string // 相对 workDir 正斜杠（backup/ 子树下）
}

// BackupReader backup 保管清单读取能力（由 backup.Service 经 app 装配适配注入，nil = backup 域降级）。
// 各查询均以当前工作目录为界——工作目录迁移前的旧行不在监控树内
type BackupReader interface {
	// GetByFilePath 按保管路径精确查清单行，无命中返回 nil
	GetByFilePath(ctx context.Context, filePath string) (*BackupRecord, error)
	// ListByPathPrefix 按路径前缀查清单行（目录 Remove 圈定受影响行；含多级下级）
	ListByPathPrefix(ctx context.Context, prefix string) ([]BackupRecord, error)
	// ListAllInWorkDir 全量投影当前工作目录中保管路径有效的清单行（离线对账数据源）
	ListAllInWorkDir(ctx context.Context) ([]BackupRecord, error)
}

// BackupRepairer backup 保管清单移动同步能力（由 backup.Service 经 app 装配适配注入，nil =
// backup 移动修复不可用）。缺失确认不经此接口——走 BackupMissingConfirmer（治理模块事务链，
// 只影响数据库；删行能力在确认链外的消费面由治理正向清理经 BackupCatalog.DeleteBackup 承担）
type BackupRepairer interface {
	// UpdateFilePath 更新清单行保管路径（移动同步：行路径跟随文件新位置）
	UpdateFilePath(ctx context.Context, id int64, newFilePath string) error
}

// BackupMissingConfirmer backup 域缺失确认能力（backupGovernance.Service 实现，app.go 注入）：
// 按清单行 ID 完整执行一次缺失确认——重读记录与最新保管路径、核验文件在位（在位属误报，
// 跳过且不改动）、确定缺失才在单事务内先清各业务引用再删清单行（只影响数据库）。
// 手动确认与自动修复共用此链路；实现返回的错误为用户可读原因，原样上抛
type BackupMissingConfirmer interface {
	// ConfirmMissingBackup 确认缺失：清单行不存在幂等成功；文件在位结束提示；
	// 失败返回错误且清单行保留，可重新确认
	ConfirmMissingBackup(ctx context.Context, backupId int64) error
}

// BackupFileRestorer backup 域文件复原能力（backup.Service 实现，app.go 注入，nil = 复原降级）：
// 文件监听「复原」动作统一经备份模块执行——歧义路径拒绝、禁止覆盖移回清单行记录的保管位置。
// 移动语义由模块内决定：目标被占用返回冲突错误，两边文件保留
type BackupFileRestorer interface {
	// RestoreBackupFile 把备份文件从当前位置移回清单行记录的保管位置。
	// currentRelPath 为文件当前位置（workDir 相对正斜杠路径）；目标取清单行当前记录。
	// 清单行不存在幂等成功；失败返回用户可读原因
	RestoreBackupFile(ctx context.Context, backupId int64, currentRelPath string) error
}

// backupWatcher backup 域关联层：消费 backup 子树的 FileChange，按路径/前缀对照保管清单行，
// 产出 backup 域语义变更。与 store 域 Correlator 分立——保管清单无内容指纹列，
// 运行时不做指纹配对（外部改名降级为 Delete 报告）；仅 USN ChangeMove（携带旧→新路径配对）
// 能产出 Move。Create 事件不消费：外部文件落入 backup/ 不影响清单行真性
type backupWatcher struct {
	reader        BackupReader
	workDirGetter func() string
}

// newBackupWatcher 创建 backup 域关联器（reader 为 nil 时不构造，上层整体降级）
func newBackupWatcher(reader BackupReader, workDirGetter func() string) *backupWatcher {
	return &backupWatcher{reader: reader, workDirGetter: workDirGetter}
}

// Process 将一个 backup 子树 FileChange 关联为语义变更集合（返回空 = 无需报告）
func (w *backupWatcher) Process(ctx context.Context, ev FileChange) []*SemanticChange {
	switch ev.Kind {
	case ChangeRemove:
		return w.processRemove(ctx, ev)
	case ChangeMove:
		return w.processMove(ctx, ev)
	default:
		// ChangeCreate 不消费：无指纹配对能力，外部新增不构成清单行变更
		return nil
	}
}

// processRemove 处理 backup 子树文件/目录消失：按路径查行命中即 Delete；
// 目录消失按前缀圈行，逐行 stat 复核文件确实不在（目录可能是子树内改名，
// 行已失真但须排除窗口内瞬态）后逐行产出 Delete
func (w *backupWatcher) processRemove(ctx context.Context, ev FileChange) []*SemanticChange {
	now := ev.DetectedAt
	if ev.IsDir {
		rows, err := w.reader.ListByPathPrefix(ctx, ev.Path)
		if err != nil {
			logger.Log.Warnf("[fsmonitor] backup 域按前缀查清单行失败: %v", err)
			return nil
		}
		result := make([]*SemanticChange, 0, len(rows))
		for _, row := range rows {
			if row.FilePath == "" {
				continue
			}
			if fileExists(joinWorkDir(w.workDirGetter(), row.FilePath)) {
				continue // 文件在位（目录消失事件与文件移回并发等瞬态），该行不失真
			}
			result = append(result, &SemanticChange{
				Domain:     DomainBackup,
				Kind:       SemanticDelete,
				FromPath:   row.FilePath,
				BackupID:   row.ID,
				DetectedAt: now,
			})
		}
		return result
	}
	row, err := w.reader.GetByFilePath(ctx, ev.Path)
	if err != nil {
		logger.Log.Warnf("[fsmonitor] backup 域按路径查清单行失败: %v", err)
		return nil
	}
	if row == nil {
		// 无清单行的外部文件消失，不报告
		return nil
	}
	// 上报前核验清单行当前所指路径：文件在位即跳过（覆盖/改名等瞬态误报——事件发生时
	// 文件曾被短暂移走，上报时已回到位）；确定不存在才上报；无法核验（权限/设备/路径错误）
	// 保留记录报诊断错误，不入缺失队列
	workDir := w.workDirGetter()
	if workDir == "" {
		return nil // 工作目录未配置：路径无法定位，保守不报
	}
	_, statErr := os.Stat(joinWorkDir(workDir, ev.Path))
	if statErr == nil {
		return nil
	}
	if !os.IsNotExist(statErr) {
		logger.Log.Warnw("[fsmonitor] backup 域核验文件状态失败（保留记录，不入缺失队列）", "path", ev.Path, "error", statErr)
		return nil
	}
	return []*SemanticChange{{
		Domain:     DomainBackup,
		Kind:       SemanticDelete,
		FromPath:   row.FilePath,
		BackupID:   row.ID,
		DetectedAt: now,
	}}
}

// processMove 处理已配对的移动/重命名（ChangeMove，USN 离线段产出）：旧路径查清单行，
// 命中且新路径仍在 backup 子树内即 Move（sync 可行）；新路径移出 backup 子树视为
// 文件被取走，产 Delete（保管语义已不成立，行不该跟随到外部路径）
func (w *backupWatcher) processMove(ctx context.Context, ev FileChange) []*SemanticChange {
	if ev.IsDir {
		return nil
	}
	row, err := w.reader.GetByFilePath(ctx, ev.Path)
	if err != nil {
		logger.Log.Warnf("[fsmonitor] backup 域移动按路径查清单行失败: %v", err)
		return nil
	}
	if row == nil {
		return nil
	}
	if !storeRegistry.InBackupDir(ev.ToPath) {
		return []*SemanticChange{{
			Domain:     DomainBackup,
			Kind:       SemanticDelete,
			FromPath:   row.FilePath,
			BackupID:   row.ID,
			DetectedAt: ev.DetectedAt,
		}}
	}
	return []*SemanticChange{{
		Domain:     DomainBackup,
		Kind:       SemanticMove,
		FromPath:   row.FilePath,
		ToPath:     ev.ToPath,
		BackupID:   row.ID,
		DetectedAt: ev.DetectedAt,
	}}
}

// fileExists 路径存在性检查（文件或目录皆真）
func fileExists(absPath string) bool {
	_, err := os.Stat(absPath)
	return err == nil
}
