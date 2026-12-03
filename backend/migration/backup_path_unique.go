package migration

import (
	"fmt"

	"github.com/library-squirrel/backend/base/logger"
	"github.com/library-squirrel/backend/base/model/entity"

	"gorm.io/gorm"
)

// 备份保管路径唯一索引安装（显式可重跑的命名迁移）：
// 为规范化保管路径键（workdir_key, file_path_key）建组合唯一索引，使数据库拒绝重复的
// 有效备份路径。旧库升级分两步收敛——先回填键列（无论是否装索引都执行，消费守卫依赖键列），
// 再按存量实况决定装索引：存在同键多行的历史重复组时阻塞安装（归属未核对不猜不并，报告
// 阻塞组供逐组核对，核对完成后重启触发同一幂等迁移补装）；无效路径行（空路径/绝对形态/
// 含 .. 上溯）不参与唯一性，仅报告。规范化的口径单一来源为 backup 实体的
// NormalizeBackupWorkdirKey / NormalizeBackupRelPathKey——创建、查询、路径同步与迁移共用。

// 唯一索引名（幂等标记：在册即视为本库迁移完成，二次启动直接跳过）
const backupPathUniqueIndexName = "idx_backup_path_key"

// BackupPathBlock 路径阻塞项：duplicate=同键多行的历史重复组（阻塞索引安装）；
// empty_path/invalid_path=无效路径行（只报告，不阻塞索引）
type BackupPathBlock struct {
	Kind        string
	WorkdirKey  string
	FilePathKey string
	ManifestIDs []int64
}

// MigrateBackupPathUnique 安装备份保管路径唯一组合索引，返回阻塞项清单（空=迁移完成，
// 索引实际生效）。幂等：索引在册直接返回；键列回填以当前平台口径重算，一致的行不动。
// 回填与建索引在同一事务内——安装失败即整体回滚本轮数据库变更，不留半成品
func MigrateBackupPathUnique(db *gorm.DB) ([]BackupPathBlock, error) {
	installed, err := backupPathIndexInstalled(db)
	if err != nil {
		return nil, err
	}
	if installed {
		// 索引在册：数据库已强制唯一，重复组不可能存在，迁移完成
		return nil, nil
	}

	// 1. 全表读出后按当前平台口径重算键列（迁移共用 backup 模块的规范化函数），
	//    与键列不一致的行批量回填；键无法建立（缺工作目录/缺路径）的行键置 NULL——
	//    空路径旧行不参与唯一约束，保留原样待核对
	var rows []struct {
		ID          int64
		Workdir     *string
		FilePath    *string
		WorkdirKey  *string
		FilePathKey *string
	}
	if err := db.Raw(`SELECT id, workdir, file_path, workdir_key, file_path_key FROM backup`).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("迁移读取 backup 清单行失败: %w", err)
	}
	type keyPatch struct {
		id          int64
		workdirKey  any
		filePathKey any
	}
	patches := make([]keyPatch, 0, len(rows))
	for _, r := range rows {
		wantWorkdirKey := any(nil)
		wantFilePathKey := any(nil)
		if r.Workdir != nil && *r.Workdir != "" && r.FilePath != nil && *r.FilePath != "" {
			wantWorkdirKey = entity.NormalizeBackupWorkdirKey(*r.Workdir)
			wantFilePathKey = entity.NormalizeBackupRelPathKey(*r.FilePath)
		}
		curWorkdirKey := any(nil)
		if r.WorkdirKey != nil && *r.WorkdirKey != "" {
			curWorkdirKey = *r.WorkdirKey
		}
		curFilePathKey := any(nil)
		if r.FilePathKey != nil && *r.FilePathKey != "" {
			curFilePathKey = *r.FilePathKey
		}
		if curWorkdirKey != wantWorkdirKey || curFilePathKey != wantFilePathKey {
			patches = append(patches, keyPatch{id: r.ID, workdirKey: wantWorkdirKey, filePathKey: wantFilePathKey})
		}
	}

	// 2. 阻塞项盘点：同键多行的重复组（按回填后的键分组，NULL 键不参与）；无效路径行
	//    （空路径/异常形态）单列报告
	blocks := make([]BackupPathBlock, 0)
	keyRows := make(map[string][]int64)
	keyMeta := make(map[string]BackupPathBlock)
	for _, r := range rows {
		if r.FilePath == nil || *r.FilePath == "" {
			blocks = append(blocks, BackupPathBlock{Kind: "empty_path", ManifestIDs: []int64{r.ID}})
			continue
		}
		if anomaly := entity.BackupFilePathAnomaly(*r.FilePath); anomaly != "" {
			blocks = append(blocks, BackupPathBlock{Kind: "invalid_path", ManifestIDs: []int64{r.ID}})
			continue
		}
		if r.Workdir == nil || *r.Workdir == "" {
			blocks = append(blocks, BackupPathBlock{Kind: "empty_path", ManifestIDs: []int64{r.ID}})
			continue
		}
		key := entity.NormalizeBackupWorkdirKey(*r.Workdir) + "\x00" + entity.NormalizeBackupRelPathKey(*r.FilePath)
		keyRows[key] = append(keyRows[key], r.ID)
		if _, ok := keyMeta[key]; !ok {
			keyMeta[key] = BackupPathBlock{
				Kind:        "duplicate",
				WorkdirKey:  entity.NormalizeBackupWorkdirKey(*r.Workdir),
				FilePathKey: entity.NormalizeBackupRelPathKey(*r.FilePath),
			}
		}
	}
	duplicates := make([]BackupPathBlock, 0)
	for key, ids := range keyRows {
		if len(ids) > 1 {
			b := keyMeta[key]
			b.ManifestIDs = ids
			duplicates = append(duplicates, b)
		}
	}
	blocks = append(blocks, duplicates...)
	if len(duplicates) > 0 {
		// 历史重复组未核对：不装索引、不改任何行（回填也不执行——重复组的行保持升级前
		// 原样，核对由用户按审计清单主导），库照常启动使用受保护的写入与确认链路
		return blocks, nil
	}

	// 3. 无重复：回填键列 + 建唯一索引同事务提交，失败整体回滚
	if err := db.Transaction(func(tx *gorm.DB) error {
		for _, p := range patches {
			if err := tx.Exec(`UPDATE backup SET workdir_key = ?, file_path_key = ? WHERE id = ?`, p.workdirKey, p.filePathKey, p.id).Error; err != nil {
				return fmt.Errorf("迁移回填 backup 规范化路径键失败 (id=%d): %w", p.id, err)
			}
		}
		if err := tx.Exec(fmt.Sprintf(`CREATE UNIQUE INDEX %s ON backup(workdir_key, file_path_key)`, backupPathUniqueIndexName)).Error; err != nil {
			return fmt.Errorf("迁移创建 backup 路径唯一索引失败: %w", err)
		}
		return nil
	}); err != nil {
		return nil, err
	}

	// 4. 索引实际生效才视为迁移完成：在册 + 唯一属性 + 键列恰为 (workdir_key, file_path_key)
	installed, err = backupPathIndexInstalled(db)
	if err != nil {
		return nil, err
	}
	if !installed {
		return nil, fmt.Errorf("迁移校验失败：backup 路径唯一索引 %s 建立后未在册生效", backupPathUniqueIndexName)
	}
	return blocks, nil
}

// backupPathIndexInstalled 校验唯一索引实际生效：sqlite_master 在册 + pragma 唯一属性 +
// 键列恰为 (workdir_key, file_path_key)
func backupPathIndexInstalled(db *gorm.DB) (bool, error) {
	var cnt int64
	if err := db.Raw(
		"SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND tbl_name = 'backup' AND name = ?",
		backupPathUniqueIndexName,
	).Scan(&cnt).Error; err != nil {
		return false, fmt.Errorf("迁移检查 backup 唯一索引在册失败: %w", err)
	}
	if cnt == 0 {
		return false, nil
	}
	var idxRows []struct {
		Seq     int64
		Name    string
		Unique  int64
		Origin  string
		Partial int64
	}
	if err := db.Raw("PRAGMA index_list('backup')").Scan(&idxRows).Error; err != nil {
		return false, fmt.Errorf("迁移读取 backup 索引清单失败: %w", err)
	}
	unique := false
	for _, r := range idxRows {
		if r.Name == backupPathUniqueIndexName && r.Unique == 1 {
			unique = true
		}
	}
	if !unique {
		return false, fmt.Errorf("迁移校验失败：索引 %s 在册但非唯一属性", backupPathUniqueIndexName)
	}
	var keyCols []string
	if err := db.Raw(fmt.Sprintf("SELECT name FROM pragma_index_info('%s') ORDER BY seqno", backupPathUniqueIndexName)).Scan(&keyCols).Error; err != nil {
		return false, fmt.Errorf("迁移读取 backup 唯一索引键列失败: %w", err)
	}
	if len(keyCols) != 2 || keyCols[0] != "workdir_key" || keyCols[1] != "file_path_key" {
		return false, fmt.Errorf("迁移校验失败：索引 %s 键列为 %v，期望 [workdir_key file_path_key]", backupPathUniqueIndexName, keyCols)
	}
	return true, nil
}

// logBackupPathBlocks 启动日志列出阻塞组及清单 ID（阻塞项不阻塞启动使用）
func logBackupPathBlocks(blocks []BackupPathBlock) {
	for _, b := range blocks {
		logger.Log.Warnw("备份保管路径核对阻塞项（文件与记录已保全，待逐组核对）",
			"kind", b.Kind,
			"workdirKey", b.WorkdirKey,
			"filePathKey", b.FilePathKey,
			"manifestIds", b.ManifestIDs,
		)
	}
}
