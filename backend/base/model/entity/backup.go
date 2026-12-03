package entity

import (
	"database/sql"
	"runtime"
	"strings"

	"github.com/library-squirrel/backend/base/model"
)

// Backup 备份保管清单行（纯文件仓库：只记保管位置与时间，不记来源——
// 来源关联由发起方业务行内嵌记录，如 persistent_store.backup_id / plugin.BackupID）
type Backup struct {
	*model.BaseEntity                // 嵌入基础实体
	FileName          sql.NullString `gorm:"column:file_name" json:"fileName"`
	// FilePath 保管文件相对路径（workDir 基准，正斜杠），形如 backup/2026/06/08/文件.mp4
	FilePath sql.NullString `gorm:"column:file_path" json:"filePath"`
	Workdir  sql.NullString `gorm:"column:workdir" json:"workdir"`
	// WorkdirKey / FilePathKey 规范化保管路径键（NormalizeBackupWorkdirKey /
	// NormalizeBackupRelPathKey 生成，唯一索引 idx_backup_path_key 的键列；
	// 创建/路径同步/迁移共用同一规范化函数）。任一分量为空时键为 NULL——
	// 空路径旧行不参与唯一约束
	WorkdirKey  sql.NullString `gorm:"column:workdir_key" json:"workdirKey"`
	FilePathKey sql.NullString `gorm:"column:file_path_key" json:"filePathKey"`
}

// NormalizeBackupWorkdirKey 工作目录的规范化键（备份保管路径唯一索引键列与判重的统一口径）：
// 分隔符统一正斜杠、去尾部斜杠，Windows 上大小写折叠（与 NTFS 大小写不敏感语义对齐）。
// 空串返回空串（键落 NULL，不参与唯一约束）。创建、查询、路径同步与迁移共用本函数
// （定义于实体旁供备份模块与迁移包共同引用，避免测试基建的包间循环）
func NormalizeBackupWorkdirKey(workdir string) string {
	trimmed := strings.TrimRight(strings.ReplaceAll(workdir, "\\", "/"), "/")
	if runtime.GOOS == "windows" {
		return strings.ToLower(trimmed)
	}
	return trimmed
}

// NormalizeBackupRelPathKey 保管相对路径的规范化键（口径同 NormalizeBackupWorkdirKey）。
// 输入为 workDir 相对路径（正斜杠或历史反斜杠形态），不做 Clean——异常形态由
// BackupFilePathAnomaly 判定
func NormalizeBackupRelPathKey(relPath string) string {
	slash := strings.ReplaceAll(relPath, "\\", "/")
	if runtime.GOOS == "windows" {
		return strings.ToLower(slash)
	}
	return slash
}

// BackupFilePathAnomaly 检查保管相对路径的无效形态，返回异常描述（正常返回空串）：
// 空路径、绝对路径形态、含 ".." 上溯段——此类行无法安全定位备份文件，
// 迁移与审计报告为无效路径阻塞项（只读报告，不改写不删除）
func BackupFilePathAnomaly(relPath string) string {
	if relPath == "" {
		return "空路径"
	}
	slash := NormalizeBackupRelPathKey(relPath)
	if strings.HasPrefix(slash, "/") {
		return "绝对路径形态"
	}
	for _, seg := range strings.Split(slash, "/") {
		if seg == ".." {
			return "含 .. 上溯段"
		}
		if strings.HasSuffix(seg, ":") {
			return "含盘符段"
		}
	}
	return ""
}

// NewBackup 创建备份
func NewBackup() *Backup {
	return &Backup{
		BaseEntity: &model.BaseEntity{},
	}
}

// TableName 指定表名
func (Backup) TableName() string {
	return "backup"
}
